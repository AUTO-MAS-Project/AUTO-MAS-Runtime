package oparchive

import (
	"archive/zip"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"

	"github.com/AUTO-MAS-Project/AUTO-MAS-Runtime/internal/config"
	"github.com/AUTO-MAS-Project/AUTO-MAS-Runtime/internal/filesystem"
)

// CleanupPending identifies a successful restore with displaced or staged files left over.
type CleanupPending struct{ Cause error }

func (e *CleanupPending) Error() string { return "data restored, cleanup pending: " + e.Cause.Error() }
func (e *CleanupPending) Unwrap() error { return e.Cause }

// Restore 每次重试都重放整批已校验数据，即使上次在两次改名之间中断。
func Restore(ctx context.Context, layout *config.Layout, root, id string, r Record, auditor filesystem.Auditor) (err error) {
	staged, err := StageRestore(ctx, layout, root, id, r, auditor)
	if err != nil {
		return err
	}
	defer func() { err = staged.Finish(err) }()
	return staged.Install(ctx)
}

// ErrRestoreWorkspace 标记暂存目录或文件写入失败，调用方根据具体原因决定能否重试。
var ErrRestoreWorkspace = errors.New("restore workspace unavailable")

// StagedRestore 在环境回退和数据换入之间保留同一份已校验的展开数据。
type StagedRestore struct {
	workspace   restoreWorkspace
	directories []string
	path        string
	clean       func() error
}

func (s *StagedRestore) Install(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	return s.workspace.install(ctx, s.path, s.directories, os.Rename)
}

// Finish 合并清理错误。只有安装成功后才可报告 CleanupPending。
func (s *StagedRestore) Finish(err error) error {
	if cleanup := s.clean(); cleanup != nil {
		if err == nil {
			return &CleanupPending{Cause: cleanup}
		}
		return errors.Join(err, cleanup)
	}
	return err
}

// StageRestore 在改动任何现役目录前完成摘要、空间、路径和解压校验。
func StageRestore(ctx context.Context, layout *config.Layout, root, id string, r Record, auditor filesystem.Auditor) (*StagedRestore, error) {
	root = filepath.Clean(root)
	if _, err := archiveDir(root, id, false); err != nil {
		return nil, err
	}
	if err := checkRecord(id, r); err != nil {
		return nil, err
	}
	operator, err := filesystem.New(ctx, layout, auditor)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrRestoreWorkspace, err)
	}
	dataLayout, err := config.NewLayout(root, root)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrRestoreWorkspace, err)
	}
	workspace := restoreWorkspace{dataLayout, operator, id}
	staged, clean, err := workspace.temporaryDirectory(ctx, ".operation-restore-"+id+"-")
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrRestoreWorkspace, err)
	}
	plan := &StagedRestore{workspace: workspace, directories: slices.Clone(r.Directories), path: staged, clean: clean}
	if _, _, err := checkArchive(ctx, filepath.Join(root, r.ArchivePath), r.ArchiveSHA256, r.Directories, func(z *zip.Reader) error {
		if err := checkRestoreSpace(ctx, root, z); err != nil {
			return err
		}
		err := visit(ctx, z, staged)
		var pathErr *os.PathError
		if errors.As(err, &pathErr) {
			return fmt.Errorf("%w: %w", ErrRestoreWorkspace, err)
		}
		return err
	}); err != nil {
		return nil, plan.Finish(err)
	}
	return plan, nil
}

type restoreWorkspace struct {
	dataLayout *config.Layout
	operator   *filesystem.Operator
	id         string
}

func (w restoreWorkspace) temporaryDirectory(ctx context.Context, prefix string) (string, func() error, error) {
	root := w.dataLayout.AppRoot()
	dir, err := os.MkdirTemp(root, prefix)
	if err != nil {
		return "", nil, err
	}
	info, err := filesystem.InspectManagedDirectory(ctx, w.dataLayout, dir)
	if err != nil {
		return "", nil, err
	}
	if !info.Exists || info.Identity == nil {
		return "", nil, fmt.Errorf("inspect restore directory %q: %w", dir, filesystem.ErrIdentityChanged)
	}
	return dir, func() error {
		_, err := w.operator.RemoveTree(context.WithoutCancel(ctx), filesystem.DeleteRequest{
			Kind:             filesystem.DeleteOperationRestore,
			Target:           dir,
			OperationID:      w.id,
			Reason:           "clean operation restore workspace",
			RestoreDataRoot:  root,
			ExpectedIdentity: info.Identity,
		})
		return err
	}, nil
}

func (w restoreWorkspace) install(ctx context.Context, staged string, directories []string, rename func(string, string) error) error {
	root := w.dataLayout.AppRoot()
	old, clean, err := w.temporaryDirectory(ctx, ".operation-displaced-"+w.id+"-")
	if err != nil {
		return err
	}
	var displaced, installed []string
	for _, name := range directories {
		live := filepath.Join(root, name)
		info, statErr := os.Lstat(live)
		switch {
		case statErr == nil:
			if !info.IsDir() || info.Mode()&(fs.ModeSymlink|fs.ModeIrregular) != 0 {
				err = fmt.Errorf("invalid live directory %s", live)
				break
			}
			err = rename(live, filepath.Join(old, name))
			if err == nil {
				displaced = append(displaced, name)
			}
		case !errors.Is(statErr, fs.ErrNotExist):
			err = statErr
		}
		if err != nil {
			break
		}
		err = rename(filepath.Join(staged, name), live)
		if err != nil {
			break
		}
		installed = append(installed, name)
	}
	if err != nil {
		var rollback error
		for i := len(installed) - 1; i >= 0; i-- {
			name := installed[i]
			rollback = errors.Join(rollback, rename(filepath.Join(root, name), filepath.Join(staged, name)))
		}
		for i := len(displaced) - 1; i >= 0; i-- {
			name := displaced[i]
			rollback = errors.Join(rollback, rename(filepath.Join(old, name), filepath.Join(root, name)))
		}
		if rollback != nil {
			return errors.Join(err, fmt.Errorf("displaced roots retained at %s: %w", old, rollback))
		}
	}
	cleanErr := clean()
	if err == nil && cleanErr != nil {
		return &CleanupPending{Cause: cleanErr}
	}
	return errors.Join(err, cleanErr)
}
