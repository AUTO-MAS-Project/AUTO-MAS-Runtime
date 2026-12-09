package process

import (
	"errors"
	"os"

	"golang.org/x/sys/unix"
)

// probeSessionSignaling 在启动任何后代前证明 pidfd 可用，避免回退到无身份校验的裸 Kill。
func probeSessionSignaling() error {
	probeFD, err := unix.PidfdOpen(os.Getpid(), 0)
	if err != nil {
		return err
	}
	return unix.Close(probeFD)
}

// sessionSignalAPI 注入内核进程身份边界，测试可确定性复现 PID 校验期间的消亡。
type sessionSignalAPI struct {
	open    func(int, int) (int, error)
	session func(int) (int, error)
	signal  func(int, unix.Signal, *unix.Siginfo, int) error
	close   func(int) error
}

func signalSessionMember(pid, session int) error {
	return signalSessionMemberWith(pid, session, sessionSignalAPI{open: unix.PidfdOpen, session: unix.Getsid, signal: unix.PidfdSendSignal, close: unix.Close})
}

func signalSessionMemberWith(pid, session int, api sessionSignalAPI) (returnErr error) {
	fd, err := api.open(pid, 0)
	if errors.Is(err, unix.ESRCH) {
		return nil
	}
	if err != nil {
		return err
	}
	defer func() { returnErr = errors.Join(returnErr, api.close(fd)) }()
	sid, err := api.session(pid)
	if errors.Is(err, unix.ESRCH) {
		return nil
	}
	if err != nil {
		return err
	}
	if sid != session {
		return nil
	}
	// pidfd 始终指向同一内核进程；PID 在 session 校验后复用不会改变信号目标。
	err = api.signal(fd, unix.SIGKILL, nil, 0)
	if errors.Is(err, unix.ESRCH) {
		return nil
	}
	return err
}
