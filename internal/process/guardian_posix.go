//go:build linux || darwin

package process

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"time"
)

type posixJob struct{}

func (posixJob) Assign(uint32) error             { return ErrUnsupported }
func (posixJob) assignProcess(*os.Process) error { return ErrUnsupported }

type guardianSpec struct {
	Executable string
	Args       []string
	Dir        string
	Env        []string
}
type guardianEvent struct {
	PID      int
	ExitCode int
	Error    string
}

func runGuardian(life, status, stdout, stderr *os.File, cleanup func()) int {
	var spec guardianSpec
	if err := json.NewDecoder(io.LimitReader(life, 1<<20)).Decode(&spec); err != nil {
		return 125
	}
	encoder := json.NewEncoder(status)
	cmd := exec.CommandContext(context.Background(), spec.Executable, spec.Args...)
	cmd.Dir = spec.Dir
	cmd.Env = spec.Env
	cmd.Stdout = stdout
	cmd.Stderr = stderr
	if err := cmd.Start(); err != nil {
		_ = encoder.Encode(guardianEvent{Error: err.Error()})
		return 125
	}
	_ = stdout.Close()
	_ = stderr.Close()
	if err := encoder.Encode(guardianEvent{PID: cmd.Process.Pid}); err != nil {
		cleanup()
		return 125
	}
	lost := make(chan struct{})
	go func() { _, _ = io.Copy(io.Discard, life); close(lost) }()
	exited := make(chan error, 1)
	go func() { exited <- cmd.Wait() }()
	select {
	case <-exited:
	case <-lost:
		// 通过仍归本 guard 所有的子进程句柄终止根进程，报告实际 wait 结果。
		_ = cmd.Process.Kill()
		<-exited
	}
	_ = encoder.Encode(guardianEvent{PID: cmd.Process.Pid, ExitCode: cmd.ProcessState.ExitCode()})
	<-lost
	cleanup()
	return 0
}

// StartManaged 先启动平台守护进程，再经专用管道交付后端启动参数。
func StartManaged(ctx context.Context, spec StartSpec) (*ManagedProcess, error) {
	if ctx == nil || !filepath.IsAbs(spec.Executable) || !filepath.IsAbs(spec.Dir) || spec.Env == nil || (spec.Sink != nil && spec.ReadStream != nil) {
		return nil, errors.New("managed process arguments are invalid")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	executable, err := os.Executable()
	if err != nil {
		return nil, err
	}
	var resources []*os.File
	pipe := func() (*os.File, *os.File, error) {
		r, w, e := os.Pipe()
		if e == nil {
			resources = append(resources, r, w)
		}
		return r, w, e
	}
	cleanup := func() {
		for _, file := range resources {
			_ = file.Close()
		}
	}
	lifeR, lifeW, err := pipe()
	if err != nil {
		return nil, err
	}
	statusR, statusW, err := pipe()
	if err != nil {
		cleanup()
		return nil, err
	}
	outR, outW, err := pipe()
	if err != nil {
		cleanup()
		return nil, err
	}
	errR, errW, err := pipe()
	if err != nil {
		cleanup()
		return nil, err
	}
	j, err := startGuardian(ctx, executable, lifeW, []*os.File{lifeR, statusW, outW, errW})
	if err != nil {
		cleanup()
		return nil, err
	}
	for _, file := range []*os.File{lifeR, statusW, outW, errW} {
		_ = file.Close()
	}
	fail := func(err error) (*ManagedProcess, error) {
		_ = statusR.Close()
		_ = outR.Close()
		_ = errR.Close()
		return nil, errors.Join(err, j.Close())
	}
	stopCancelledStart := context.AfterFunc(ctx, func() { _ = lifeW.Close(); _ = statusR.Close() })
	defer stopCancelledStart()
	_ = lifeW.SetWriteDeadline(time.Now().Add(10 * time.Second))
	_ = statusR.SetReadDeadline(time.Now().Add(10 * time.Second))
	if err = json.NewEncoder(lifeW).Encode(guardianSpec{Executable: spec.Executable, Args: spec.Args, Dir: spec.Dir, Env: spec.Env}); err != nil {
		return fail(err)
	}
	decoder := json.NewDecoder(statusR)
	var started guardianEvent
	if err = decoder.Decode(&started); err != nil {
		return fail(err)
	}
	if started.PID <= 0 || started.Error != "" {
		return fail(errors.New("guardian could not start backend: " + started.Error))
	}
	if err := ctx.Err(); err != nil {
		return fail(err)
	}
	_ = lifeW.SetWriteDeadline(time.Time{})
	_ = statusR.SetReadDeadline(time.Time{})
	p := &ManagedProcess{job: j, pid: uint32(started.PID), exited: make(chan struct{}), waitDone: make(chan struct{}), closed: make(chan struct{})}
	sinkCtx, cancelSink := context.WithCancel(context.WithoutCancel(ctx))
	var readers sync.WaitGroup
	readersDone := make(chan struct{})
	readers.Add(2)
	sink := p.guardedSink(spec.Sink)
	drain := func(name string, file *os.File) {
		defer readers.Done()
		if spec.ReadStream != nil {
			if err := spec.ReadStream(sinkCtx, name, file); err != nil && !errors.Is(err, os.ErrClosed) {
				p.recordSinkError(err)
			}
		} else {
			drainStream(sinkCtx, name, file, sink, func(err error) {
				if !errors.Is(err, os.ErrClosed) {
					p.recordSinkError(err)
				}
			})
		}
		_ = file.Close()
	}
	go drain(StreamStdout, outR)
	go drain(StreamStderr, errR)
	go func() { readers.Wait(); close(readersDone) }()
	var stop sync.Once
	p.stopReaders = func() {
		stop.Do(func() {
			timer := time.NewTimer(managedSinkShutdownTimeout)
			defer timer.Stop()
			select {
			case <-readersDone:
				return
			case <-timer.C:
			}
			cancelSink()
			_ = outR.Close()
			_ = errR.Close()
		})
	}
	go func() {
		var exited guardianEvent
		err := decoder.Decode(&exited)
		_ = statusR.Close()
		p.mu.Lock()
		if err != nil {
			exited.ExitCode = -1
		}
		p.result = ExitResult{ExitCode: exited.ExitCode}
		p.waitErr = err
		p.mu.Unlock()
		close(p.exited)
		readers.Wait()
		close(p.waitDone)
	}()
	// 取消和 Close 都有明确退出路径，根进程退出不提前丢失后代监督。
	go func() {
		select {
		case <-ctx.Done():
			p.recordCancellation(ctx.Err())
			_ = p.Terminate(130)
			p.stopReaders()
		case <-p.closed:
			p.stopReaders()
		}
	}()
	return p, nil
}

// ResumeSuspended 在 POSIX 上无需恢复；进程组在 exec 前由内核设置。
func ResumeSuspended(*os.Process) error { return nil }

func waitEmptySnapshot(ctx context.Context, snapshot func() ([]Info, error)) error {
	timer := time.NewTicker(10 * time.Millisecond)
	defer timer.Stop()
	for {
		members, err := snapshot()
		if err != nil {
			return err
		}
		if len(members) == 0 {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-timer.C:
		}
	}
}
