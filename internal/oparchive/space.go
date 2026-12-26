package oparchive

import (
	"archive/zip"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"math"
	"path/filepath"

	"github.com/AUTO-MAS-Project/AUTO-MAS-Runtime/internal/doctor"
)

// ErrInsufficientSpace 表示当前数据卷无法同时容纳操作归档和恢复副本。
var ErrInsufficientSpace = errors.New("数据目录所在磁盘空间不足")

var diskFree = doctor.ProductionProbes().DiskFree

// 每项预留一个文件系统块，覆盖小文件对齐、目录项和 ZIP 头开销。
type footprint uint64

func (s *footprint) add(n uint64) error {
	const limit = math.MaxInt64 / 3
	if n > limit-4096 || uint64(*s) > limit-4096-n {
		return errors.New("操作归档展开大小超出范围")
	}
	*s += footprint(n + 4096)
	return nil
}

func (s footprint) check(ctx context.Context, root string, copies uint64) error {
	free, err := diskFree(ctx, root)
	if err != nil {
		return fmt.Errorf("无法检查数据目录可用空间: %w", err)
	}
	required := copies*uint64(s) + max(512<<20, uint64(s)/20)
	if required > free {
		return fmt.Errorf("%w，预计需要 %.2f GiB，当前可用 %.2f GiB，请释放空间后重试", ErrInsufficientSpace, float64(required)/(1<<30), float64(free)/(1<<30))
	}
	return nil
}

func checkBackupSpace(ctx context.Context, root string) error {
	var size footprint
	for _, dir := range directories {
		base := filepath.Join(root, dir)
		err := filepath.WalkDir(base, func(path string, entry fs.DirEntry, err error) error {
			if err != nil {
				if path == base && errors.Is(err, fs.ErrNotExist) {
					return nil
				}
				return err
			}
			if err := ctx.Err(); err != nil {
				return err
			}
			if entry.IsDir() {
				return size.add(0)
			}
			info, err := entry.Info()
			if err != nil {
				return err
			}
			return size.add(uint64(info.Size()))
		})
		if err != nil {
			return err
		}
	}
	return size.check(ctx, root, 2)
}

func checkRestoreSpace(ctx context.Context, root string, z *zip.Reader) error {
	var size footprint
	for _, f := range z.File {
		if err := size.add(f.UncompressedSize64); err != nil {
			return err
		}
	}
	return size.check(ctx, root, 1)
}
