package filesystem

import (
	"context"
	"errors"
	"io"

	"github.com/AUTO-MAS-Project/AUTO-MAS-Runtime/internal/config"
	"golang.org/x/sys/windows"
)

// OpenOperationCoordinator 持有不允许共享访问、删除或继承的文件句柄。
func OpenOperationCoordinator(ctx context.Context, layout *config.Layout) (io.Closer, error) {
	if layout == nil {
		return nil, ErrInvalidArgument
	}
	directory, err := EnsureManagedDirectory(ctx, layout, layout.OperationsDir())
	if err != nil {
		return nil, err
	}
	target, err := Canonicalize(layout.OperationCoordinatorFile())
	if err != nil {
		return nil, errors.Join(err, directory.Close())
	}
	handle, err := openPathWindows(target.Native(), openSpec{
		access:   windows.GENERIC_READ | windows.GENERIC_WRITE,
		creation: windows.OPEN_ALWAYS,
		options:  windows.FILE_FLAG_OPEN_REPARSE_POINT,
	})
	if err != nil {
		if errors.Is(err, windows.ERROR_SHARING_VIOLATION) {
			err = ErrOperationCoordinatorBusy
		}
		return nil, errors.Join(err, directory.Close())
	}
	closeLease := func() error { return errors.Join(windows.CloseHandle(handle), directory.Close()) }

	var info windows.ByHandleFileInformation
	if err := windows.GetFileInformationByHandle(handle, &info); err != nil {
		return nil, errors.Join(err, closeLease())
	}
	if info.FileAttributes&(windows.FILE_ATTRIBUTE_REPARSE_POINT|windows.FILE_ATTRIBUTE_DIRECTORY) != 0 ||
		info.NumberOfLinks != 1 || info.FileSizeHigh != 0 || info.FileSizeLow != 0 {
		return nil, errors.Join(ErrIdentityChanged, closeLease())
	}
	if err := ctx.Err(); err != nil {
		return nil, errors.Join(err, closeLease())
	}
	return newDirectoryLease(directory.Path(), closeLease), nil
}
