package oparchive

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
)

// VerifyRetained 仅供已停稳的历史记录使用。相同 SHA-256 绑定已验证过的归档字节。
func VerifyRetained(ctx context.Context, root string, r Record) error {
	return verify(ctx, root, r.BackupID, r, nil)
}

// RemoveExpired 仅在固定备份目录移除与结案记录匹配的单个归档。
func RemoveExpired(ctx context.Context, root string, r Record) error {
	dir, err := archiveDir(root, r.BackupID, false)
	if err != nil {
		return err
	}
	if err := checkRecord(r.BackupID, r); err != nil {
		return err
	}
	backups, err := os.OpenRoot(dir)
	if err != nil {
		return err
	}
	defer backups.Close()
	name := filepath.Base(r.ArchivePath)
	before, err := backups.Lstat(name)
	if err != nil {
		return err
	}
	if !before.Mode().IsRegular() {
		return errors.New("invalid backup file")
	}
	file, err := backups.Open(name)
	if err != nil {
		return err
	}
	info, statErr := file.Stat()
	if statErr != nil || !os.SameFile(before, info) {
		return errors.Join(fs.ErrInvalid, statErr, file.Close())
	}
	sum, readErr := digest(cancelReader{ctx.Err, file})
	if err := errors.Join(readErr, file.Close(), ctx.Err()); err != nil {
		return err
	}
	after, err := backups.Lstat(name)
	if err != nil {
		return err
	}
	if sum != r.ArchiveSHA256 || !os.SameFile(info, after) || info.Size() != after.Size() || !info.ModTime().Equal(after.ModTime()) {
		return errors.New("operation backup changed")
	}
	return backups.Remove(name)
}
