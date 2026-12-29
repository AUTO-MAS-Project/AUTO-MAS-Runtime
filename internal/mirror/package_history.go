package mirror

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"github.com/AUTO-MAS-Project/AUTO-MAS-Runtime/internal/config"
	"github.com/AUTO-MAS-Project/AUTO-MAS-Runtime/internal/filesystem"
)

// PackageHistory 只保存内置包源键。读取失败或未知键不影响原尝试计划。
type PackageHistory struct {
	Layout *config.Layout
	Policy Policy
	Clock  func() time.Time
}

// PackageSourceState 仅包含可跨进程复用的计时、吞吐和短期故障摘要。
type PackageSourceState struct {
	TTFBMs          int64     `json:"ttfbMs,omitempty"`
	BytesPerSecond  int64     `json:"bytesPerSecond,omitempty"`
	ProbedAt        time.Time `json:"probedAt,omitzero"`
	CooldownUntil   time.Time `json:"cooldownUntil,omitzero"`
	LastFailureKind string    `json:"lastFailureKind,omitempty"`
}

// PackageSnapshot 是过滤后的独立副本，调用方修改不会影响其他请求。
type PackageSnapshot struct {
	Sources              map[string]PackageSourceState `json:"sources"`
	SchemaVersion        int                           `json:"schemaVersion"`
	LastSuccessfulSource string                        `json:"lastSuccessfulSource,omitempty"`
}

const (
	maxSourceRecordBytes = 16 << 10
	maxSourceCooldown    = 5 * time.Minute
)

// withLock 避免锁住将被原子替换的 JSON。竞争时放弃本次缓存操作，不等待。
func (h PackageHistory) withLock(ctx context.Context, fn func()) {
	if h.Layout == nil || h.Policy.Offline() || ctx.Err() != nil {
		return
	}
	parent, err := filesystem.EnsureManagedDirectory(ctx, h.Layout, h.Layout.StateDir())
	if err != nil {
		return
	}
	defer parent.Close()
	lock, err := filesystem.TryLockFile(h.Layout.PyPISourceLockFile())
	if err != nil {
		return
	}
	defer lock.Close()
	// T14.15 的旧进程只认 .json.lock，升级交叠期间同样不能覆盖其读改写。
	legacy, err := filesystem.TryLockFile(h.Layout.PyPISourceFile() + ".lock")
	if err != nil {
		return
	}
	defer legacy.Close()
	fn()
}

func emptySnapshot() PackageSnapshot {
	return PackageSnapshot{SchemaVersion: 2, Sources: make(map[string]PackageSourceState)}
}

// Snapshot 不创建缺失的状态目录。缓存损坏或有其他实例正在更新时直接使用空快照。
func (h PackageHistory) Snapshot(ctx context.Context) PackageSnapshot {
	record := emptySnapshot()
	if h.Layout == nil || h.Policy.Offline() || ctx.Err() != nil {
		return record
	}
	if info, err := filesystem.InspectManagedFile(ctx, h.Layout, h.Layout.PyPISourceFile()); err != nil || !info.Exists {
		return record
	}
	h.withLock(ctx, func() { record, _ = h.readLocked(ctx) })
	return record
}

// readLocked 的第二个返回值表示能否合并写入。文件正在被写入、身份无法确认
// 或由新版 Runtime 管理时，只做本轮默认排序，不能把读取失败当成缓存缺失。
func (h PackageHistory) readLocked(ctx context.Context) (PackageSnapshot, bool) {
	path := h.Layout.PyPISourceFile()
	info, err := filesystem.InspectManagedFile(ctx, h.Layout, path)
	if err != nil || !info.Exists {
		return emptySnapshot(), err == nil
	}
	// ReadManagedFile 在 Windows 和 macOS 仅允许 repo。状态目录已由 withLock
	// 固定，再用同一受保护句柄校验并读取叶子，避免检查路径后重新按名称打开。
	data, err := filesystem.ReadExternalFile(ctx, path, maxSourceRecordBytes+1)
	if err != nil {
		return emptySnapshot(), errors.Is(err, filesystem.ErrStateFileTooLarge)
	}
	// 先读版本，再解释字段。新版即使改变了 sources 的结构，也不能当作损坏的 v2 覆写。
	var header struct {
		SchemaVersion int `json:"schemaVersion"`
	}
	if len(data) > maxSourceRecordBytes || json.Unmarshal(data, &header) != nil {
		return emptySnapshot(), true
	}
	if header.SchemaVersion != 0 && header.SchemaVersion != 1 && header.SchemaVersion != 2 {
		return emptySnapshot(), false
	}
	var record struct {
		LastSuccessfulSource string                     `json:"lastSuccessfulSource"`
		Sources              map[string]json.RawMessage `json:"sources"`
	}
	if json.Unmarshal(data, &record) != nil {
		return emptySnapshot(), true
	}
	catalog, err := DefaultCatalog()
	if err != nil {
		return emptySnapshot(), false
	}
	clean := emptySnapshot()
	if _, ok := catalog.Source(KindPackageIndex, record.LastSuccessfulSource); ok {
		clean.LastSuccessfulSource = record.LastSuccessfulSource
	}
	if header.SchemaVersion == 2 {
		now := h.now()
		for key, raw := range record.Sources {
			if _, ok := catalog.Source(KindPackageIndex, key); !ok {
				continue
			}
			var state PackageSourceState
			if json.Unmarshal(raw, &state) != nil || state.TTFBMs < 0 || state.BytesPerSecond < 0 {
				continue
			}
			// 机器时钟回拨或时间损坏时，不能让未来的测量挡住后续实测或延长冷却。
			if state.ProbedAt.After(now) {
				state.ProbedAt, state.TTFBMs, state.BytesPerSecond = time.Time{}, 0, 0
			}
			if state.LastFailureKind != "" && cooldownFor(state.LastFailureKind) == 0 {
				continue
			}
			if state.CooldownUntil.After(now.Add(maxSourceCooldown)) {
				state.CooldownUntil, state.LastFailureKind = time.Time{}, ""
			}
			clean.Sources[key] = state
		}
	}
	return clean, true
}

func builtinPackageSource(key, indexURL string) bool {
	catalog, err := DefaultCatalog()
	if err != nil {
		return false
	}
	source, ok := catalog.Source(KindPackageIndex, key)
	return ok && (indexURL == "" || strings.TrimRight(indexURL, "/") == strings.TrimRight(source.BaseURL(), "/"))
}

// Preferred 只调整本轮允许的源，显式指定优先于历史。
func (h PackageHistory) Preferred(ctx context.Context) string {
	if key, ok := h.Policy.Preferred(KindPackageIndex); ok {
		return key
	}
	state := h.Snapshot(ctx)
	key := state.LastSuccessfulSource
	if h.now().Before(state.Sources[key].CooldownUntil) || (key == "pypi" && h.Policy.MirrorOnly()) {
		return ""
	}
	return key
}

func (h PackageHistory) now() time.Time {
	if h.Clock != nil {
		return h.Clock().UTC()
	}
	return time.Now().UTC()
}

// Order 保留旧调用方按下载偏好排序的入口。
func (h PackageHistory) Order(ctx context.Context, plan Plan) Plan {
	return h.OrderArtifacts(ctx, plan)
}

// Remember 只在有效响应或整文件校验通过后记录，不能把私有索引或低速兜底固化为首选。
func (h PackageHistory) Remember(ctx context.Context, key, indexURL string) {
	if !builtinPackageSource(key, indexURL) {
		return
	}
	h.update(ctx, func(record *PackageSnapshot) bool {
		if record.LastSuccessfulSource == key || h.now().Before(record.Sources[key].CooldownUntil) {
			return false
		}
		record.LastSuccessfulSource = key
		return true
	})
}

func cooldownFor(kind string) time.Duration {
	switch kind {
	case "slow":
		return maxSourceCooldown
	case "connection", "timeout", "http_429", "http_5xx":
		return 2 * time.Minute
	default:
		return 0
	}
}

// RecordFailure 只记录可恢复的网络故障。校验失败由中继在会话内处理。
func (h PackageHistory) RecordFailure(ctx context.Context, key, indexURL, kind string) {
	if cooldownFor(kind) == 0 || !builtinPackageSource(key, indexURL) {
		return
	}
	h.update(ctx, func(record *PackageSnapshot) bool {
		s := record.Sources[key]
		if !s.coolDown(h.now(), kind) {
			return false
		}
		record.Sources[key] = s
		return true
	})
}

func (s *PackageSourceState) coolDown(now time.Time, kind string) bool {
	delay := cooldownFor(kind)
	until := now.Add(delay)
	if delay == 0 || !until.After(s.CooldownUntil) {
		return false
	}
	s.LastFailureKind, s.CooldownUntil = kind, until
	return true
}

// PackageHTTPFailure 只对请求超时、限流和服务端故障冷却，单个制品未同步不能推断整个索引不可用。
func PackageHTTPFailure(status int) string {
	switch {
	case status == 408:
		return "timeout"
	case status == 429:
		return "http_429"
	case status >= 500 && status < 600:
		return "http_5xx"
	default:
		return ""
	}
}

func (p ProbeResult) packageFailure() string {
	switch {
	case p.httpStatus != 0:
		return PackageHTTPFailure(p.httpStatus)
	case errors.Is(p.Err, errProbeBudgetExceeded), errors.Is(p.Err, context.DeadlineExceeded):
		return "timeout"
	case p.Err != nil && !errors.Is(p.Err, context.Canceled):
		return "connection"
	default:
		return ""
	}
}

// RecordProbe 返回与本轮测量一致的快照，一轮只写一次。探测不等于业务成功。
// 缓存不可用时仅合并到本次调用的空快照，不丢弃刚取得的测量。
func (h PackageHistory) RecordProbe(ctx context.Context, probes []ProbeResult) PackageSnapshot {
	if len(probes) == 0 || h.Policy.Offline() || ctx.Err() != nil {
		return h.Snapshot(ctx)
	}
	catalog, err := DefaultCatalog()
	if err != nil {
		return emptySnapshot()
	}
	now := h.now()
	merge := func(record *PackageSnapshot) bool {
		changed := false
		for _, p := range probes {
			key := p.Source.Key()
			src, ok := catalog.Source(KindPackageIndex, key)
			if !ok || src != p.Source || (src.Official() && h.Policy.MirrorOnly()) {
				continue
			}
			state := record.Sources[key]
			at := p.probedAt
			if at.IsZero() {
				at = now
			}
			if !at.After(state.ProbedAt) {
				continue
			}
			state.ProbedAt = at
			if p.OK {
				state.TTFBMs = p.TTFB.Milliseconds()
				state.BytesPerSecond = p.BytesPerSecond
			} else {
				state.TTFBMs, state.BytesPerSecond = 0, 0
				state.coolDown(at, p.packageFailure())
			}
			record.Sources[key] = state
			changed = true
		}
		return changed
	}
	snapshot := h.update(ctx, merge)
	if snapshot.Sources == nil {
		snapshot = emptySnapshot()
		merge(&snapshot)
	}
	return snapshot
}

// update 只在非阻塞锁内合并本地记录。未取得锁时返回零值，锁内不做网络操作。
func (h PackageHistory) update(ctx context.Context, change func(*PackageSnapshot) bool) PackageSnapshot {
	var record PackageSnapshot
	h.withLock(ctx, func() {
		current, writable := h.readLocked(ctx)
		if !writable {
			return
		}
		record = current
		if !change(&record) {
			return
		}
		data, err := json.Marshal(record)
		if err == nil {
			// 健康缓存只提供排序参考，写失败不应改变操作终态。
			_ = filesystem.WriteManagedFile(ctx, h.Layout, h.Layout.PyPISourceFile(), data)
		}
	})
	return record
}
