package oparchive

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/AUTO-MAS-Project/AUTO-MAS-Runtime/internal/config"
	"github.com/AUTO-MAS-Project/AUTO-MAS-Runtime/internal/filesystem"
)

// CleanupPending identifies a successful restore with displaced or staged files left over.
type CleanupPending struct{ Cause error }

func (e *CleanupPending) Error() string { return "data restored, cleanup pending: " + e.Cause.Error() }
func (e *CleanupPending) Unwrap() error { return e.Cause }

// Restore 每次重试都重放整批已校验数据，即使上次在两次改名之间中断。
func Restore(ctx context.Context, layout *config.Layout, root, id string, r Record, auditor filesystem.Auditor) (err error) {
	root = filepath.Clean(root)
	if _, err := archiveDir(root, id, false); err != nil {
		return err
	}
	if err := checkRecord(id, r); err != nil {
		return err
	}
	operator, err := filesystem.New(ctx, layout, auditor)
	if err != nil {
		return err
	}
	dataLayout, err := config.NewLayout(root, root)
	if err != nil {
		return err
	}
	workspace := restoreWorkspace{dataLayout, operator, id}
	staged, clean, err := workspace.temporaryDirectory(ctx, ".operation-restore-"+id+"-")
	if err != nil {
		return err
	}
	defer func() {
		if e := clean(); e != nil {
			if err == nil {
				err = &CleanupPending{Cause: e}
			} else {
				err = errors.Join(err, e)
			}
		}
	}()
	if _, _, err := inspect(filepath.Join(root, r.ArchivePath), r.ArchiveSHA256, staged); err != nil {
		return err
	}
	return workspace.install(ctx, staged, os.Rename)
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
		_, err := w.operator.RemoveTree(ctx, filesystem.DeleteRequest{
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

func (w restoreWorkspace) install(ctx context.Context, staged string, rename func(string, string) error) error {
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

// CleanPendingRestore removes leftover restore/displaced temp dirs for id under root.
func CleanPendingRestore(ctx context.Context, layout *config.Layout, root, id string, auditor filesystem.Auditor) (bool, error) {
	root = filepath.Clean(root)
	entries, err := os.ReadDir(root)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	prefixes := []string{".operation-restore-" + id + "-", ".operation-displaced-" + id + "-"}
	var targets []string
	for _, entry := range entries {
		name := entry.Name()
		for _, prefix := range prefixes {
			if strings.HasPrefix(name, prefix) {
				targets = append(targets, filepath.Join(root, name))
				break
			}
		}
	}
	if len(targets) == 0 {
		return false, nil
	}
	operator, err := filesystem.New(ctx, layout, auditor)
	if err != nil {
		return false, err
	}
	dataLayout, err := config.NewLayout(root, root)
	if err != nil {
		return false, err
	}
	pending := false
	for _, dir := range targets {
		info, err := filesystem.InspectManagedDirectory(ctx, dataLayout, dir)
		if err != nil {
			pending = true
			continue
		}
		if !info.Exists || info.Identity == nil {
			continue
		}
		deleted, err := operator.RemoveTree(ctx, filesystem.DeleteRequest{
			Kind:             filesystem.DeleteOperationRestore,
			Target:           dir,
			OperationID:      id,
			Reason:           "clean pending operation restore workspace",
			RestoreDataRoot:  root,
			ExpectedIdentity: info.Identity,
		})
		if err != nil || deleted.Partial || !deleted.AuditCompleted {
			pending = true
		}
	}
	return pending, nil
}
