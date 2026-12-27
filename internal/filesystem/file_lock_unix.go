//go:build !windows

package filesystem

import (
	"os"

	"golang.org/x/sys/unix"
)

// TryLockFile 非阻塞独占一个固定的锁文件，关闭句柄即解锁。调用方负责校验父目录。
func TryLockFile(path string) (*os.File, error) {
	return tryFlock(path, os.O_RDWR|os.O_CREATE, unix.LOCK_EX)
}

func sharedInstallLock(path string) (*os.File, error) {
	return tryFlock(path, os.O_RDONLY|os.O_CREATE, unix.LOCK_SH)
}

// PinReadOnlyFile 仅打开已存在的普通文件，共享 flock 排斥协作写者。
func PinReadOnlyFile(path string) (*os.File, error) {
	return tryFlock(path, os.O_RDONLY, unix.LOCK_SH)
}

func tryFlock(path string, flags, mode int) (*os.File, error) {
	file, err := os.OpenFile(path, flags|unix.O_NOFOLLOW|unix.O_NONBLOCK, 0600)
	if err != nil {
		return nil, err
	}
	st, err := file.Stat()
	if err != nil || !st.Mode().IsRegular() {
		file.Close()
		return nil, os.ErrInvalid
	}
	if err = unix.Flock(int(file.Fd()), mode|unix.LOCK_NB); err != nil {
		file.Close()
		return nil, err
	}
	return file, nil
}
