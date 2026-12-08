package oparchive

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
)

// Restore replays the entire verified batch on every retry. No receipt is needed
// after a crash between the two renames of any one root.
func Restore(root, id string, r Record) error {
	if _, err := archiveDir(root, id, false); err != nil {
		return err
	}
	if err := checkRecord(id, r); err != nil {
		return err
	}
	staged, err := os.MkdirTemp(root, ".operation-restore-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(staged)
	if _, _, err := inspect(filepath.Join(root, r.ArchivePath), r.ArchiveSHA256, staged); err != nil {
		return err
	}
	return install(root, staged, os.Rename)
}

func install(root, staged string, rename func(string, string) error) error {
	old, err := os.MkdirTemp(root, ".operation-displaced-")
	if err != nil {
		return err
	}
	var displaced, installed []string
	for _, name := range directories {
		live := filepath.Join(root, name)
		info, statErr := os.Lstat(live)
		switch {
		case statErr == nil:
			if !info.IsDir() {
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
	return errors.Join(err, os.RemoveAll(old))
}
