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

// skippedCommits 读取桌面端落盘的热更回退列表。
func skippedCommits(ctx context.Context, layout *config.Layout) (map[string]bool, error) {
	path := filepath.Join(layout.OperationsDir(), "skipped-commits.json")
	raw, err := filesystem.ReadExternalFile(ctx, path, filesystem.MaxStateFileBytes)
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
	// 读满上限的前缀可能是合法 JSON，不能据此认定回退列表完整。
	if int64(len(raw)) >= filesystem.MaxStateFileBytes {
		return nil, serviceCheckReadError(errors.New("hot-update rollback ledger exceeds the read limit"))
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
