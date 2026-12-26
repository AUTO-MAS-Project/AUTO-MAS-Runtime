package handoff

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/AUTO-MAS-Project/AUTO-MAS-Runtime/internal/config"
	"github.com/AUTO-MAS-Project/AUTO-MAS-Runtime/internal/filesystem"
	"github.com/AUTO-MAS-Project/AUTO-MAS-Runtime/internal/oparchive"
	"github.com/AUTO-MAS-Project/AUTO-MAS-Runtime/internal/protocol"
)

// 插件发现和配置加载也可能早于迁移写盘。停稳后以同批三目录的实际水位为准。
func retainCurrent(ctx context.Context, l *config.Layout, root string, m manifest, a filesystem.Auditor, result map[string]any) (map[string]any, error) {
	id := m.OperationID
	result["recoveryResult"] = "retained_current"
	result["dataRestored"] = false
	// 生命周期模式的停稳摘要描述拆卸后的数据，不能用来决定是否恢复原归档。
	err := oparchive.VerifyRecovery(ctx, root, id, m.Backup)
	if err != nil {
		return nil, fail("RESTORE_FAILED", true, err)
	}
	if err = oparchive.Restore(ctx, l, root, id, m.Backup, a); err != nil {
		var pending *oparchive.CleanupPending
		if !errors.As(err, &pending) {
			return nil, fail("RESTORE_FAILED", true, err)
		}
		result["cleanupPending"] = true
	}
	result["dataRestored"] = true
	if m.Kind == "full_upgrade" {
		result["recoveryResult"] = "retained_new_sdk_restored_data"
	}
	return result, nil
}

func historyRecord(ctx context.Context, l *config.Layout, id string) (manifest, error) {
	var m manifest
	if !protocol.ValidOperationID(id) {
		return m, errors.New("invalid history id")
	}
	path := filepath.Join(l.OperationsDir(), "history", id+".json")
	data, err := filesystem.ReadExternalFile(ctx, path, filesystem.MaxStateFileBytes)
	if err != nil {
		return m, err
	}
	if json.Unmarshal(data, &m) != nil || m.OperationID != id || m.SchemaVersion != 1 || m.HandoffProtocol != 1 || m.Writer != "electron" {
		return m, errors.New("invalid operation history")
	}
	return m, nil
}

// 只允许用户确认的那份历史归档。预览到执行之间若发生替换或损坏，不能悄悄换成另一份。
func historicalBackup(ctx context.Context, l *config.Layout, root string, m manifest, action string, a filesystem.Auditor) (map[string]any, error) {
	if m.Stage != "verifying_boot" || m.Status != "needs_repair" || (m.Kind != "first_run" && m.Kind != "existing_install_repair") {
		return nil, fail("INVALID_STAGE", false, errors.New("not a startup repair"))
	}
	entries, err := os.ReadDir(filepath.Join(l.OperationsDir(), "history"))
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	type historyItem struct {
		when   time.Time
		backup oparchive.Record
	}
	var items []historyItem
	for _, entry := range entries {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		id, ok := strings.CutSuffix(entry.Name(), ".json")
		if !ok || !entry.Type().IsRegular() || id == m.OperationID {
			continue
		}
		prior, e := historyRecord(ctx, l, id)
		if e != nil || prior.Stage != "completed" || (prior.Status != "ready" && prior.Status != "rolled_back") {
			continue
		}
		r := prior.Backup
		when, e := time.Parse(time.RFC3339Nano, r.CompletedAt)
		if e == nil && r.BackupID == id && r.VerifiedAtStop != "pending" {
			items = append(items, historyItem{when, r})
		}
	}
	sort.SliceStable(items, func(i, j int) bool { return items[i].when.After(items[j].when) })
	result := map[string]any{"oldBackendExited": true}
	var best oparchive.Record
	for _, item := range items {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if oparchive.Verify(root, item.backup.BackupID, item.backup) != nil {
			continue
		}
		best = item.backup
		result["backup"] = best
		break
	}
	if action == "latest-backup" {
		return result, nil
	}
	if best.BackupID == "" || m.RestoreBackupID != best.BackupID || m.RestoreBackupSHA256 != best.ArchiveSHA256 {
		return nil, fail("BACKUP_INVALID", false, errors.New("backup unavailable or changed"))
	}
	maps.Copy(result, rotateBackups(ctx, l, root, m))
	if err := oparchive.Restore(ctx, l, root, best.BackupID, best, a); err != nil {
		var pending *oparchive.CleanupPending
		if !errors.As(err, &pending) {
			return nil, fail("RESTORE_FAILED", true, err)
		}
		result["cleanupPending"] = true
	}
	result["dataRestored"] = true
	return result, nil
}
