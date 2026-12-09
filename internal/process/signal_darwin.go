package process

import (
	"errors"
	"os"

	"golang.org/x/sys/unix"
)

// probeSessionSignaling 在启动后代前验证当前进程可查询 session ID。
func probeSessionSignaling() error {
	_, err := unix.Getsid(os.Getpid())
	return err
}

// signalSessionMember 复核目标 PID 仍属于指定 session 后发送 SIGKILL。
func signalSessionMember(pid, session int) error {
	sid, err := unix.Getsid(pid)
	if errors.Is(err, unix.ESRCH) {
		return nil
	}
	if err != nil {
		return err
	}
	if sid != session {
		return nil
	}
	err = unix.Kill(pid, unix.SIGKILL)
	if errors.Is(err, unix.ESRCH) {
		return nil
	}
	return err
}
