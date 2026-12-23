package state

import (
	"errors"
	"time"

	"golang.org/x/sys/unix"
)

const darwinProcZombie = 5 // SZOMB

func posixCreatedAt(pid uint32) (time.Time, error) {
	info, err := unix.SysctlKinfoProc("kern.proc.pid", int(pid))
	if err != nil {
		return time.Time{}, err
	}
	return time.Unix(info.Proc.P_starttime.Sec, int64(info.Proc.P_starttime.Usec)*1000).UTC(), nil
}

// posixIdentityToken 返回当前启动周期内基于进程 P_starttime 的身份令牌。
// 如需跨重启严格比对，后续可追加 kern.bootsessionuuid。
func posixIdentityToken(pid uint32) (string, error) {
	created, err := posixCreatedAt(pid)
	if err != nil {
		return "", err
	}
	return created.Format(time.RFC3339Nano), nil
}

func posixRunning(pid uint32) (bool, error) {
	info, err := unix.SysctlKinfoProc("kern.proc.pid", int(pid))
	if errors.Is(err, unix.ESRCH) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return info.Proc.P_stat != darwinProcZombie, nil
}
