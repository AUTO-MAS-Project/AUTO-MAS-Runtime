package gitrepo

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"

	"github.com/AUTO-MAS-Project/AUTO-MAS-Runtime/internal/config"
	"github.com/AUTO-MAS-Project/AUTO-MAS-Runtime/internal/filesystem"
)

// skippedCommits reads the same rollback ledger used by the desktop hot-update planner.
func skippedCommits(ctx context.Context, layout *config.Layout) (map[string]bool, error) {
	const maxLedgerSize = 256 * 1024
	path := filepath.Join(layout.AppRoot(), "runtime-state", "operations", "skipped-commits.json")
	raw, err := filesystem.ReadExternalFile(ctx, path, maxLedgerSize)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, serviceCheckReadError(err)
	}
	var ledger struct {
		SchemaVersion int      `json:"schemaVersion"`
		Commits       []string `json:"commits"`
	}
	if err := json.Unmarshal(raw, &ledger); err != nil || ledger.SchemaVersion != 1 || ledger.Commits == nil {
		return nil, serviceCheckReadError(errors.Join(errors.New("invalid hot-update rollback ledger"), err))
	}
	skipped := make(map[string]bool, len(ledger.Commits))
	for _, commit := range ledger.Commits {
		if !validCommit(commit) {
			return nil, serviceCheckReadError(errors.New("invalid hot-update rollback commit"))
		}
		skipped[commit] = true
	}
	return skipped, nil
}
