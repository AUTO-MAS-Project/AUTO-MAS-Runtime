package process

import (
	"errors"
	"golang.org/x/sys/unix"
	"testing"
)

func TestLinuxProcess_SignalPinsMember(t *testing.T) {
	for _, tc := range []struct {
		name       string
		sid        int
		sendErr    error
		wantSignal bool
	}{
		{name: "member", sid: 77, wantSignal: true},
		{name: "pid reused outside session", sid: 88},
		{name: "exited pinned process", sid: 77, sendErr: unix.ESRCH, wantSignal: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			opened, closed, signalled := false, false, false
			api := sessionSignalAPI{
				open: func(pid int, flags int) (int, error) {
					if pid != 123 || flags != 0 {
						t.Fatalf("got pid=%d flags=%d", pid, flags)
					}
					opened = true
					return 99, nil
				},
				session: func(pid int) (int, error) {
					if !opened || pid != 123 {
						t.Fatal("session checked before pin")
					}
					return tc.sid, nil
				},
				signal: func(fd int, sig unix.Signal, info *unix.Siginfo, flags int) error {
					if fd != 99 || sig != unix.SIGKILL || info != nil || flags != 0 {
						t.Fatalf("got fd=%d sig=%v, want pinned signal", fd, sig)
					}
					signalled = true
					return tc.sendErr
				},
				close: func(fd int) error { closed = fd == 99; return nil },
			}
			if err := signalSessionMemberWith(123, 77, api); err != nil {
				t.Fatal(err)
			}
			if !closed || signalled != tc.wantSignal {
				t.Fatalf("got closed=%v signal=%v", closed, signalled)
			}
		})
	}
}

func TestLinuxProcess_SignalFailsClosedWithoutPidfd(t *testing.T) {
	api := sessionSignalAPI{open: func(int, int) (int, error) { return -1, unix.ENOSYS }}
	if err := signalSessionMemberWith(123, 77, api); !errors.Is(err, unix.ENOSYS) {
		t.Fatalf("got %v, want pidfd unsupported", err)
	}
}
