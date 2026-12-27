package filesystem

import (
	"errors"
	"os"

	"golang.org/x/sys/windows"
)

// TryLockFile 非阻塞独占一个固定的锁文件，关闭句柄即解锁。调用方负责校验父目录。
func TryLockFile(path string) (*os.File, error) {
	return openOrdinaryFile(path, windows.GENERIC_READ|windows.GENERIC_WRITE, 0, windows.OPEN_ALWAYS)
}

// sharedInstallLock 与 Rust File::try_lock、卸载器的独占锁覆盖同一字节。
// 不共享删除，禁止占用期间把路径替换为另一把锁。
func sharedInstallLock(path string) (*os.File, error) {
	f, err := openOrdinaryFile(path, windows.GENERIC_READ, windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE, windows.OPEN_ALWAYS)
	if err != nil {
		return nil, err
	}
	if err := windows.LockFileEx(windows.Handle(f.Fd()), windows.LOCKFILE_FAIL_IMMEDIATELY, 0, 1, 0, &windows.Overlapped{}); err != nil {
		return nil, errors.Join(err, f.Close())
	}
	return f, nil
}

// PinReadOnlyFile 在调用方已固定的父目录内打开现有普通文件，阻止校验至消费期间的写入和替换。
func PinReadOnlyFile(path string) (*os.File, error) {
	return openOrdinaryFile(path, windows.GENERIC_READ, windows.FILE_SHARE_READ, windows.OPEN_EXISTING)
}

func openOrdinaryFile(path string, access, share, creation uint32) (*os.File, error) {
	name, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return nil, err
	}
	h, err := windows.CreateFile(name, access, share, nil, creation, windows.FILE_FLAG_OPEN_REPARSE_POINT, 0)
	if err != nil {
		return nil, err
	}
	var info windows.ByHandleFileInformation
	err = windows.GetFileInformationByHandle(h, &info)
	if err != nil || info.NumberOfLinks != 1 || info.FileAttributes&(windows.FILE_ATTRIBUTE_REPARSE_POINT|windows.FILE_ATTRIBUTE_DIRECTORY) != 0 {
		windows.CloseHandle(h)
		return nil, os.ErrInvalid
	}
	return os.NewFile(uintptr(h), path), nil
}
