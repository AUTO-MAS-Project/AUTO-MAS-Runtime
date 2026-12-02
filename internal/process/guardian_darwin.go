package process

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"sync"
	"time"

	"golang.org/x/sys/unix"
)

const launchdGuard = "--internal-launchd-guardian-v1"
const handshakeTimeout = 30 * time.Second

// peerPID 使用内核凭据验证本机用户，PID 不从进程参数或请求正文取得。
func peerPID(conn *net.UnixConn) (int, error) {
	raw, err := conn.SyscallConn()
	if err != nil {
		return 0, err
	}
	var pid int
	var peerErr error
	err = raw.Control(func(fd uintptr) {
		cred, e := unix.GetsockoptXucred(int(fd), unix.SOL_LOCAL, unix.LOCAL_PEERCRED)
		if e != nil {
			peerErr = e
			return
		}
		if cred.Uid != uint32(os.Getuid()) {
			peerErr = errors.New("guardian peer uid mismatch")
			return
		}
		pid, peerErr = unix.GetsockoptInt(int(fd), unix.SOL_LOCAL, unix.LOCAL_PEERPID)
	})
	return pid, errors.Join(err, peerErr)
}

// RunInternalGuardian 在 launchd 分配的独立进程组内接收一次性的管道能力。
func RunInternalGuardian() (bool, int) {
	if len(os.Args) != 5 || os.Args[1] != launchdGuard {
		return false, 0
	}
	if os.Getppid() != 1 || unix.Getpgrp() != os.Getpid() {
		return true, 125
	}
	address, nonce := os.Args[2], os.Args[3]
	owner, err := strconv.Atoi(os.Args[4])
	if err != nil {
		return true, 125
	}
	conn, err := net.DialUnix("unix", nil, &net.UnixAddr{Name: address, Net: "unix"})
	if err != nil {
		return true, 125
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(handshakeTimeout))
	pid, err := peerPID(conn)
	if err != nil || pid != owner {
		return true, 125
	}
	if _, err = io.WriteString(conn, nonce); err != nil {
		return true, 125
	}
	var payload [1]byte
	control := make([]byte, unix.CmsgSpace(4*4))
	n, oob, flags, _, err := conn.ReadMsgUnix(payload[:], control)
	if err != nil || n != 1 || flags&unix.MSG_CTRUNC != 0 {
		return true, 125
	}
	msgs, err := unix.ParseSocketControlMessage(control[:oob])
	if err != nil || len(msgs) != 1 {
		return true, 125
	}
	fds, err := unix.ParseUnixRights(&msgs[0])
	if err != nil || len(fds) != 4 {
		return true, 125
	}
	files := make([]*os.File, len(fds))
	for i, fd := range fds {
		unix.CloseOnExec(fd)
		files[i] = os.NewFile(uintptr(fd), "guardian-pipe")
		defer files[i].Close()
	}
	_ = conn.Close()
	// guard 退出时由 launchd 回收同组后代，含 guard 被 SIGKILL 的路径。
	return true, runGuardian(files[0], files[1], files[2], files[3], func() {})
}

func guardPlist(label string, args []string) []byte {
	var b bytes.Buffer
	b.WriteString(`<plist version="1.0"><dict><key>Label</key><string>` + label + `</string><key>LimitLoadToSessionType</key><string>Background</string><key>ProcessType</key><string>Interactive</string><key>RunAtLoad</key><true/><key>LaunchOnlyOnce</key><true/><key>AbandonProcessGroup</key><false/><key>ProgramArguments</key><array>`)
	for _, arg := range args {
		b.WriteString("<string>")
		_ = xml.EscapeText(&b, []byte(arg))
		b.WriteString("</string>")
	}
	b.WriteString("</array></dict></plist>")
	return b.Bytes()
}

func startGuardian(ctx context.Context, executable string, life *os.File, pipes []*os.File) (_ managedJob, returnErr error) {
	ctx, cancel := context.WithTimeout(ctx, handshakeTimeout)
	defer cancel()
	var generation [16]byte
	if _, err := rand.Read(generation[:]); err != nil {
		return nil, err
	}
	nonce := hex.EncodeToString(generation[:])
	// Darwin 的 Unix socket 有路径长度限制。仅在本次独占的 0700 目录放置临时入口。
	dir, err := os.MkdirTemp("/private/tmp", "auto-mas-guard-")
	if err != nil {
		return nil, err
	}
	defer os.Remove(dir)
	address := filepath.Join(dir, "owner.sock")
	listener, err := net.ListenUnix("unix", &net.UnixAddr{Name: address, Net: "unix"})
	if err != nil {
		return nil, err
	}
	defer listener.Close()
	if err = os.Chmod(address, 0600); err != nil {
		return nil, err
	}
	deadline, _ := ctx.Deadline()
	_ = listener.SetDeadline(deadline)
	stop := context.AfterFunc(ctx, func() { _ = listener.Close() })
	defer stop()
	domain := "user/" + strconv.Itoa(os.Getuid())
	label := "org.auto-mas.runtime.guard." + nonce
	plist := filepath.Join(dir, "job.plist")
	args := []string{executable, launchdGuard, address, nonce, strconv.Itoa(os.Getpid())}
	if err = os.WriteFile(plist, guardPlist(label, args), 0600); err != nil {
		return nil, err
	}
	defer os.Remove(plist)
	// bootstrap 已投递但握手未完成时（例如 macOS 在载入文件时等待授权），
	// guard 还无法监测 life 管道。按本次独占标签撤销可能已注册的作业。
	defer func() {
		if returnErr != nil {
			cleanup, stop := context.WithTimeout(context.Background(), 5*time.Second)
			defer stop()
			_ = exec.CommandContext(cleanup, "/bin/launchctl", "bootout", domain+"/"+label).Run()
		}
	}()
	if out, err := exec.CommandContext(ctx, "/bin/launchctl", "bootstrap", domain, plist).CombinedOutput(); err != nil {
		return nil, fmt.Errorf("bootstrap launchd guard: %w: %s", err, out)
	}
	conn, err := listener.AcceptUnix()
	if err != nil {
		return nil, err
	}
	defer conn.Close()
	_ = conn.SetDeadline(deadline)
	pid, err := peerPID(conn)
	if err != nil {
		return nil, err
	}
	var handshake [32]byte
	if _, err = io.ReadFull(conn, handshake[:]); err != nil {
		return nil, err
	}
	group, err := unix.Getpgid(pid)
	if err != nil || group != pid || string(handshake[:]) != nonce {
		return nil, errors.New("invalid launchd guardian identity")
	}
	rights := unix.UnixRights(int(pipes[0].Fd()), int(pipes[1].Fd()), int(pipes[2].Fd()), int(pipes[3].Fd()))
	if _, _, err = conn.WriteMsgUnix([]byte{1}, rights, nil); err != nil {
		return nil, err
	}
	return &launchdJob{life: life, group: pid}, nil
}

type launchdJob struct {
	life  *os.File
	group int
	once  sync.Once
	err   error
}

func (*launchdJob) Assign(uint32) error             { return ErrUnsupported }
func (*launchdJob) assignProcess(*os.Process) error { return ErrUnsupported }
func (j *launchdJob) snapshot() ([]Info, error)     { return processGroupMembers(j.group) }
func (j *launchdJob) Terminate(uint32) error {
	j.once.Do(func() { j.err = j.life.Close() })
	return j.err
}
func (j *launchdJob) waitEmpty(ctx context.Context) error {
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
func (j *launchdJob) Close() error {
	err := j.Terminate(1)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	return errors.Join(err, j.waitEmpty(ctx))
}
