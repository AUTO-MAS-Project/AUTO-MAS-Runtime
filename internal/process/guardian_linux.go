package process

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"sync"
	"syscall"
	"time"

	"github.com/AUTO-MAS-Project/AUTO-MAS-Runtime/internal/state"
	"golang.org/x/sys/unix"
)

func killGuardianSession() {
	// 自身 PID 固定 session 身份，清理期间不会把复用的 PID 当作受管边界。
	sid := os.Getpid()
	deadline := time.NewTimer(3 * time.Second)
	defer deadline.Stop()
	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	for {
		members, err := sessionMembers(sid)
		if err == nil && len(members) == 0 {
			return
		}
		for _, member := range members {
			if current, e := unix.Getsid(int(member.PID)); e == nil && current == sid {
				_ = unix.Kill(int(member.PID), unix.SIGKILL)
			}
		}
		select {
		case <-deadline.C:
			// 守护进程自身仍锚定主进程组；最后一次组终止同时回收本组中新建的后代。
			_ = unix.Kill(-sid, unix.SIGKILL)
			return
		case <-ticker.C:
		}
	}
}

type posixManagedJob struct {
	guardian *exec.Cmd
	life     *os.File
	session  int
	identity string
	done     chan struct{}
	once     sync.Once
	closeErr error
	mu       sync.Mutex
	waitErr  error
}

func (*posixManagedJob) Assign(uint32) error             { return ErrUnsupported }
func (*posixManagedJob) assignProcess(*os.Process) error { return ErrUnsupported }
func (j *posixManagedJob) snapshot() ([]Info, error) {
	probe := state.NewSystemPIDProbe()
	alive, err := probe.Alive(context.Background(), uint32(j.session))
	if err != nil {
		return nil, err
	}
	if alive {
		identity, err := probe.Identity(context.Background(), uint32(j.session))
		if err != nil {
			return nil, err
		}
		if identity != j.identity {
			return nil, errors.New("guardian process identity changed")
		}
	}
	return sessionMembers(j.session)
}
func (j *posixManagedJob) Terminate(uint32) error {
	var result error
	deadline := time.NewTimer(time.Second)
	defer deadline.Stop()
	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	for {
		members, err := j.snapshot()
		if err != nil {
			return errors.Join(result, err)
		}
		if len(members) == 0 {
			return result
		}
		for _, member := range members {
			sid, e := unix.Getsid(int(member.PID))
			if errors.Is(e, unix.ESRCH) {
				continue
			}
			if e != nil {
				result = errors.Join(result, e)
				continue
			}
			if sid != j.session {
				continue
			}
			e = unix.Kill(int(member.PID), unix.SIGKILL)
			if !errors.Is(e, unix.ESRCH) {
				result = errors.Join(result, e)
			}
		}
		select {
		case <-deadline.C:
			return errors.Join(result, errors.New("managed process session did not empty"))
		case <-ticker.C:
		}
	}
}
func (j *posixManagedJob) waitEmpty(ctx context.Context) error {
	timer := time.NewTicker(10 * time.Millisecond)
	defer timer.Stop()
	for {
		members, err := j.snapshot()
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
func (j *posixManagedJob) Close() error {
	j.once.Do(func() {
		j.closeErr = j.life.Close()
		select {
		case <-j.done:
			j.mu.Lock()
			j.closeErr = errors.Join(j.closeErr, j.waitErr)
			j.mu.Unlock()
			ctx, cancel := context.WithTimeout(context.Background(), time.Second)
			defer cancel()
			j.closeErr = errors.Join(j.closeErr, j.Terminate(1), j.waitEmpty(ctx))
		case <-time.After(5 * time.Second):
			j.closeErr = errors.Join(j.closeErr, errors.New("guardian cleanup timed out"))
		}
	})
	return j.closeErr
}

func startGuardian(ctx context.Context, executable string, life *os.File, pipes []*os.File) (managedJob, error) {
	cmd := exec.CommandContext(context.WithoutCancel(ctx), executable, guardianArgument)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	cmd.ExtraFiles = pipes
	// 不继承入口的标准流；后端日志只写专用管道。
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	j := &posixManagedJob{guardian: cmd, life: life, session: cmd.Process.Pid, done: make(chan struct{})}
	var err error
	j.identity, err = state.NewSystemPIDProbe().Identity(ctx, uint32(j.session))
	go func() {
		err := cmd.Wait()
		j.mu.Lock()
		j.waitErr = err
		j.mu.Unlock()
		close(j.done)
		if err != nil {
			_ = j.Terminate(1)
		}
	}()
	if err != nil {
		return nil, errors.Join(err, j.Close())
	}
	return j, nil
}
func RunInternalGuardian() (bool, int) {
	if len(os.Args) != 2 || os.Args[1] != guardianArgument {
		return false, 0
	}
	life := os.NewFile(3, "guardian-life")
	status := os.NewFile(4, "guardian-status")
	stdout := os.NewFile(5, "backend-stdout")
	stderr := os.NewFile(6, "backend-stderr")
	for _, file := range []*os.File{life, status, stdout, stderr} {
		if file == nil {
			return true, 125
		}
		info, err := file.Stat()
		if err != nil || info.Mode()&os.ModeNamedPipe == 0 {
			return true, 125
		}
	}
	for _, file := range []*os.File{life, status, stdout, stderr} {
		unix.CloseOnExec(int(file.Fd()))
	}
	defer life.Close()
	defer status.Close()
	defer stdout.Close()
	defer stderr.Close()
	return true, runGuardian(life, status, stdout, stderr, killGuardianSession)
}
