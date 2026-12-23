//go:build !darwin

package gitrepo

import (
	"context"
	"errors"
	"os"
	"sync"

	"github.com/AUTO-MAS-Project/AUTO-MAS-Runtime/internal/config"
	"github.com/AUTO-MAS-Project/AUTO-MAS-Runtime/internal/filesystem"
)

func restoreFilesFor(ctx context.Context, _ gitFiles, layout *config.Layout) (sourceRestoreFiles, error) {
	reader, err := filesystem.NewManagedSourceReader(ctx, layout)
	if err != nil {
		return sourceRestoreFiles{}, err
	}
	var closeOnce sync.Once
	var closeErr error
	closeReader := func() error {
		closeOnce.Do(func() { closeErr = reader.Close() })
		return closeErr
	}
	return sourceRestoreFiles{
		read: func(ctx context.Context, path string, limit int64) (sourceFileSnapshot, error) {
			data, err := reader.Read(ctx, path, limit)
			if errors.Is(err, os.ErrNotExist) {
				return sourceFileSnapshot{}, nil
			}
			return sourceFileSnapshot{data: data, exists: err == nil}, err
		},
		verify: func(ctx context.Context, path string, limit int64) (sourceFileSnapshot, error) {
			data, err := filesystem.ReadManagedFile(ctx, layout, path, limit)
			if errors.Is(err, os.ErrNotExist) {
				return sourceFileSnapshot{}, nil
			}
			return sourceFileSnapshot{data: data, exists: err == nil}, err
		},
		replace: func(ctx context.Context, target sourceRestore) (filesystem.PublishResult, error) {
			err := filesystem.ReplaceManagedFile(ctx, layout, target.path, target.payload)
			return filesystem.PublishResult{Published: err == nil}, err
		},
		close: closeReader,
	}, nil
}
