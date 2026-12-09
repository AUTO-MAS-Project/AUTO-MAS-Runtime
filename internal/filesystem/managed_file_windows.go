//go:build windows

package filesystem

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"golang.org/x/sys/windows"

	"github.com/AUTO-MAS-Project/AUTO-MAS-Runtime/internal/config"
)

func inspectManagedFile(
	ctx context.Context,
	layout *config.Layout,
	path string,
) (FileInspection, error) {
	if ctx == nil || layout == nil || path == "" {
		return FileInspection{}, fmt.Errorf("%w: invalid managed-file input", ErrInvalidArgument)
	}
	if err := ctx.Err(); err != nil {
		return FileInspection{}, err
	}
	api := newProductionPathAPI()
	target, err := canonicalizeContextWith(ctx, path, api)
	if err != nil {
		return FileInspection{}, err
	}
	attributes, attributesErr := api.attributes(target.Native())
	if attributesErr != nil {
		if !isWindowsNotFound(attributesErr) {
			return FileInspection{}, &FileError{Operation: "attributes", Path: target.String(), Err: attributesErr}
		}
		if err := validateExistingLayoutPathWith(ctx, layout, path, api); err != nil {
			return FileInspection{}, err
		}
		if err := rejectMissingReparseChain(ctx, target, api); err != nil {
			return FileInspection{}, err
		}
		return FileInspection{Exists: false}, nil
	}
	if attributes&windows.FILE_ATTRIBUTE_DIRECTORY != 0 {
		return FileInspection{}, &FileError{Operation: "type", Path: target.String(), Err: ErrIdentityChanged}
	}
	root, err := canonicalizeContextWith(ctx, layout.AppRoot(), api)
	if err != nil {
		return FileInspection{}, err
	}
	if !root.Contains(target) {
		return FileInspection{}, outsidePathError("inspect-managed-file-root", target.String(), ErrIdentityChanged)
	}
	rootParent, err := canonicalizeContextWith(ctx, filepath.Dir(root.String()), api)
	if err != nil {
		return FileInspection{}, err
	}
	chain, err := openPinnedChainWith(ctx, rootParent, target, managedFilePinSpec(), api)
	if err != nil {
		return FileInspection{}, err
	}
	if err := ctx.Err(); err != nil {
		return FileInspection{}, errors.Join(err, chain.close())
	}
	if err := chain.close(); err != nil {
		return FileInspection{}, err
	}
	return FileInspection{Exists: true}, nil
}

func managedFilePinSpec() openSpec {
	return openSpec{
		access:    windows.FILE_READ_ATTRIBUTES | windows.SYNCHRONIZE,
		share:     windows.FILE_SHARE_READ | windows.FILE_SHARE_WRITE,
		creation:  windows.OPEN_EXISTING,
		options:   windows.FILE_FLAG_OPEN_REPARSE_POINT,
		directory: false,
	}
}

func writeManagedFile(
	ctx context.Context,
	layout *config.Layout,
	path string,
	data []byte,
) (returnErr error) {
	if ctx == nil || layout == nil || path == "" {
		return ErrInvalidArgument
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	root, err := Canonicalize(layout.AppRoot())
	if err != nil {
		return err
	}
	target, err := Canonicalize(path)
	if err != nil {
		return err
	}
	if !root.Contains(target) {
		return outsidePathError("write-managed-file", target.String(), ErrIdentityChanged)
	}
	parent, err := EnsureManagedDirectory(ctx, layout, filepath.Dir(path))
	if err != nil {
		return err
	}
	defer func() { returnErr = errors.Join(returnErr, parent.Close()) }()
	if _, err := InspectManagedFile(ctx, layout, path); err != nil {
		return err
	}
	temporary, err := os.CreateTemp(parent.Path(), ".runtime-write-*")
	if err != nil {
		return fmt.Errorf("create managed temporary: %w", err)
	}
	name := temporary.Name()
	closed := false
	defer func() {
		if !closed {
			returnErr = errors.Join(returnErr, temporary.Close())
		}
		if err := os.Remove(name); err != nil && !errors.Is(err, os.ErrNotExist) {
			returnErr = errors.Join(returnErr, err)
		}
	}()
	if _, err := temporary.Write(data); err != nil {
		return err
	}
	if err := temporary.Sync(); err != nil {
		return err
	}
	err = temporary.Close()
	closed = true
	if err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	// 父目录租约禁止路径替换；rename 替换叶子本身，不跟随其链接目标。
	if _, err := InspectManagedFile(ctx, layout, path); err != nil {
		return err
	}
	if err := os.Rename(name, path); err != nil {
		return fmt.Errorf("replace managed file: %w", err)
	}
	return nil
}
