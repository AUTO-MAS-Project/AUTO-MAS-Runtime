package handoff

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/AUTO-MAS-Project/AUTO-MAS-Runtime/internal/config"
	"github.com/AUTO-MAS-Project/AUTO-MAS-Runtime/internal/oparchive"
)

// 交接锁保护下按归档完成时间保留两个可用恢复点。只遍历仍有 ZIP 的操作，
// 不删除历史记录，也不让已回滚但缺少停稳水印的备份挤掉有效恢复点。
func rotateBackups(ctx context.Context, l *config.Layout, root string, active manifest) map[string]any {
	result := map[string]any{}
	entries, err := os.ReadDir(filepath.Join(root, "backup"))
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			result["rotationFailed"] = true
		}
		return result
	}
	type item struct {
		when     time.Time
		backup   oparchive.Record
		eligible bool
	}
	var items []item
	for _, entry := range entries {
		if ctx.Err() != nil {
			return result
		}
		name, ok := strings.CutPrefix(entry.Name(), "AUTO-MAS-op-")
		if !ok || !entry.Type().IsRegular() {
			continue
		}
		id, ok := strings.CutSuffix(name, ".zip")
		if !ok || id == active.RestoreBackupID || slices.Contains(active.RetainedOperations, id) {
			continue
		}
		m := active
		if id != active.OperationID {
			m, err = historyRecord(ctx, l, id)
			if err != nil {
				continue
			}
		}
		if m.Stage != "completed" || m.ActivationPending && id != active.OperationID || m.Backup.BackupID != id {
			continue
		}
		if m.Status != "ready" && m.Status != "rolled_back" && m.Status != "cancelled" {
			continue
		}
		when, err := time.Parse(time.RFC3339Nano, m.Backup.CompletedAt)
		if err != nil {
			continue
		}
		eligible := m.Status != "cancelled" && m.Backup.VerifiedAtStop != "pending"
		items = append(items, item{when: when, backup: m.Backup, eligible: eligible})
	}
	if len(items) <= 2 {
		return result
	}
	slices.SortStableFunc(items, func(a, b item) int {
		if a.eligible != b.eligible {
			if a.eligible {
				return -1
			}
			return 1
		}
		return b.when.Compare(a.when)
	})
	kept, removed := 0, 0
	for _, it := range items {
		if ctx.Err() != nil {
			break
		}
		r := it.backup
		if kept < 2 {
			if it.eligible && oparchive.VerifyRetained(ctx, root, r) == nil {
				kept++
			}
			continue
		}
		if r.BackupID == active.OperationID {
			continue
		}
		if err := oparchive.RemoveExpired(ctx, root, r); err != nil {
			result["rotationFailed"] = true
			continue
		}
		removed++
	}
	result["removedBackups"] = removed
	return result
}
