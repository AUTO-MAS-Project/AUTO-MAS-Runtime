package filesystem

import (
	"context"
	"errors"
	"golang.org/x/sys/unix"
	"io"
	"path/filepath"
)

// ReadExternalFile 固定调用方显式选择的完整目录链，有界读取普通文件并拒绝链接。
func ReadExternalFile(ctx context.Context, path string, limit int64) ([]byte, error) {
	if ctx == nil || limit <= 0 || limit > MaxStateFileBytes {
		return nil, ErrInvalidArgument
	}
	c, err := openPOSIXDirectory(ctx, filepath.Dir(path), false)
	if err != nil {
		return nil, err
	}
	f, err := openPOSIXFile(c, filepath.Base(path), unix.O_RDONLY)
	if err != nil {
		return nil, errors.Join(err, c.close())
	}
	data, err := io.ReadAll(io.LimitReader(f, limit+1))
	if int64(len(data)) > limit {
		err = ErrStateFileTooLarge
	}
	err = errors.Join(err, c.verify(ctx), f.Close(), c.close())
	if err != nil {
		return nil, err
	}
	return data, nil
}
