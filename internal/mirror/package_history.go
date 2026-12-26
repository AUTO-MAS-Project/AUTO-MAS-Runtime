package mirror

import (
	"context"
	"encoding/json"
	"io"
	"os"
	"strings"

	"github.com/AUTO-MAS-Project/AUTO-MAS-Runtime/internal/config"
	"github.com/AUTO-MAS-Project/AUTO-MAS-Runtime/internal/filesystem"
)

// PackageHistory 只保存内置包源键。读取失败或未知键不影响原尝试计划。
type PackageHistory struct {
	Layout *config.Layout
	Policy Policy
}

type sourceRecord struct {
	LastSuccessfulSource string `json:"lastSuccessfulSource"`
}

func (h PackageHistory) read(ctx context.Context) string {
	if h.Layout == nil {
		return ""
	}
	path := h.Layout.PyPISourceFile()
	if info, err := filesystem.InspectManagedFile(ctx, h.Layout, path); err != nil || !info.Exists {
		return ""
	}
	file, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer file.Close()
	data, err := io.ReadAll(io.LimitReader(file, 1025))
	var record sourceRecord
	if err != nil || len(data) > 1024 || json.Unmarshal(data, &record) != nil {
		return ""
	}
	return record.LastSuccessfulSource
}

// Preferred 只调整本轮允许的源，显式指定优先于历史。
func (h PackageHistory) Preferred(ctx context.Context) string {
	if key, ok := h.Policy.Preferred(KindPackageIndex); ok {
		return key
	}
	return h.read(ctx)
}

// Order 在构造快照时重新读取共享记录，不更改锁或已固定的候选源。
func (h PackageHistory) Order(ctx context.Context, plan Plan) Plan {
	if plan.kind != KindPackageIndex || plan.offline {
		return plan
	}
	key := h.Preferred(ctx)
	for i, s := range plan.sources {
		if i > 0 && s.Key() == key {
			sources := plan.Sources()
			copy(sources[1:i+1], sources[:i])
			sources[0] = s
			plan.sources = sources
			plan.seal = planSeal(plan.kind, sources, false)
			break
		}
	}
	return plan
}

// Remember 在完成请求校验后尽力原子写入，私有索引不会成为全局默认源。
func (h PackageHistory) Remember(ctx context.Context, key, indexURL string) {
	if h.Layout == nil || h.Policy.Offline() || ctx.Err() != nil || key == "" {
		return
	}
	catalog, err := DefaultCatalog()
	if err != nil {
		return
	}
	source, ok := catalog.Source(KindPackageIndex, key)
	if !ok || (indexURL != "" && strings.TrimRight(indexURL, "/") != strings.TrimRight(source.BaseURL(), "/")) || h.read(ctx) == key {
		return
	}
	data, err := json.Marshal(sourceRecord{LastSuccessfulSource: key})
	if err == nil {
		_ = filesystem.WriteManagedFile(ctx, h.Layout, h.Layout.PyPISourceFile(), data)
	}
}
