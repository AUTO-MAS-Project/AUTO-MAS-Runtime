package filesystem

import (
	"context"
	"errors"
	"os"

	"github.com/AUTO-MAS-Project/AUTO-MAS-Runtime/internal/config"
)

// GuardInstallation 联合检查安装标记与系统锁。共存的 Runtime 子命令共享安装锁，
// Electron 的 operation lease 另持独占操作锁。安装器退出或崩溃都不会清除未完成标记。
func GuardInstallation(ctx context.Context, l *config.Layout, createLock bool) (*os.File, error) {
	// 无安装器的源码工作区不凭空创建安装锁，由启动租约或托管监督器建立首把锁。
	if !createLock {
		if _, err := os.Lstat(l.InstallLockFile()); errors.Is(err, os.ErrNotExist) {
			return nil, checkInstallationMarker(l)
		}
	}
	root, err := OpenManagedDirectory(ctx, l, l.AppRoot())
	if err != nil {
		return nil, err
	}
	if err := checkInstallationMarker(l); err != nil {
		return nil, errors.Join(err, root.Close())
	}
	file, lockErr := sharedInstallLock(l.InstallLockFile())
	err = errors.Join(lockErr, root.Close())
	if err == nil {
		// 首次检查与拿锁之间可能有安装器写出标记后崩溃。
		err = checkInstallationMarker(l)
	}
	if err != nil && file != nil {
		return nil, errors.Join(err, file.Close())
	}
	return file, err
}

func checkInstallationMarker(l *config.Layout) error {
	_, err := os.Lstat(l.InstallingMarker())
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	return errors.New("unfinished installation")
}
