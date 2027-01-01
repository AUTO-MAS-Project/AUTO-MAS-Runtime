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

// PackageSourceState 仅包含可跨进程复用的计时、吞吐、Range 能力和短期故障摘要。
type PackageSourceState struct {
	TTFBMs          int64     `json:"ttfbMs,omitempty"`
	BytesPerSecond  int64     `json:"bytesPerSecond,omitempty"`
	AcceptRanges    *bool     `json:"acceptRanges,omitempty"` // 旧摘要未确认时为 nil。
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
	// PackageSlowCooldown 同时约束中继内与跨进程的低速降级时长。
	PackageSlowCooldown = 5 * time.Minute
)

// withLock 避免锁住将被原子替换的 JSON。竞争时放弃本次写入，不等待。
func (h PackageHistory) withLock(ctx context.Context, fn func()) {
	if h.Layout == nil || h.Policy.Offline() || ctx.Err() != nil {
		return
	}
	parent, err := filesystem.EnsureManagedDirectory(ctx, h.Layout, h.Layout.StateDir())
	if err != nil {
		return
	}
	defer parent.Close()
	// 沿用 T14.15 的独立锁文件，让不同版本的写入者互斥。
	lock, err := filesystem.TryLockFile(h.Layout.PyPISourceFile() + ".lock")
	if err != nil {
		return
	}
	defer lock.Close()
	fn()
}

func emptySnapshot() PackageSnapshot {
	return PackageSnapshot{SchemaVersion: 2, Sources: make(map[string]PackageSourceState)}
}

// Snapshot 读取原子替换前或替换后的完整文件，不建目录、不占写锁。
func (h PackageHistory) Snapshot(ctx context.Context) PackageSnapshot {
	if h.Layout == nil || h.Policy.Offline() || ctx.Err() != nil {
		return emptySnapshot()
	}
	record, _ := h.readSnapshot(ctx)
	return record
}

// readSnapshot 的第二个返回值表示能否合并写入。文件正在被写入、身份无法确认
// 或由新版 Runtime 管理时，只做本轮默认排序，不能把读取失败当成缓存缺失。
func (h PackageHistory) readSnapshot(ctx context.Context) (PackageSnapshot, bool) {
	path := h.Layout.PyPISourceFile()
	info, err := filesystem.InspectManagedFile(ctx, h.Layout, path)
	if err != nil || !info.Exists {
		return emptySnapshot(), err == nil
	}
	// ReadManagedFile 在 Windows 和 macOS 仅允许 repo。ReadExternalFile 重新固定
	// 完整路径链，拒绝链接或正在写入的 Windows 文件，使用同一受保护句柄读取。
	data, err := filesystem.ReadExternalFile(ctx, path, maxSourceRecordBytes+1)
	if err != nil {
		return emptySnapshot(), errors.Is(err, filesystem.ErrStateFileTooLarge)
	}
	if len(data) > maxSourceRecordBytes {
		return emptySnapshot(), true
	}
	// 只解析一次顶层。先识别版本，再判断已知字段的格式，避免覆盖结构变化的新版记录。
	var record struct {
		SchemaVersion        int             `json:"schemaVersion"`
		LastSuccessfulSource string          `json:"lastSuccessfulSource"`
		Sources              json.RawMessage `json:"sources"`
	}
	err = json.Unmarshal(data, &record)
	if record.SchemaVersion != 0 && record.SchemaVersion != 1 && record.SchemaVersion != 2 {
		return emptySnapshot(), false
	}
	if err != nil {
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
	if record.SchemaVersion == 2 && record.Sources != nil {
		// 按源单独校验，避免一个损坏的时间戳使其他源的测量失效。
		var sources map[string]json.RawMessage
		if json.Unmarshal(record.Sources, &sources) != nil {
			return emptySnapshot(), true
		}
		now := h.now()
		for key, raw := range sources {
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
				state.AcceptRanges = nil
			}
			state.cleanFailure(now)
			if state != (PackageSourceState{}) {
				clean.Sources[key] = state
			}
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

func (h PackageHistory) now() time.Time {
	if h.Clock != nil {
		return h.Clock().UTC()
	}
	return time.Now().UTC()
}

// Remember 仅在制品下载校验成功后调用，不把私有索引或低速兜底固化为首选。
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
	case "poisoned":
		return time.Hour
	case "slow":
		return PackageSlowCooldown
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

// cleanFailure 清理失效冷却，不因新版本增加故障类型而丢弃已知的测量值。
func (s *PackageSourceState) cleanFailure(now time.Time) {
	maxWindow := PackageSlowCooldown
	if s.LastFailureKind == "poisoned" {
		maxWindow = time.Hour
	}
	if !s.CooldownUntil.After(now) || s.CooldownUntil.After(now.Add(maxWindow)) {
		s.CooldownUntil = time.Time{}
		s.LastFailureKind = ""
	} else if cooldownFor(s.LastFailureKind) == 0 {
		s.LastFailureKind = ""
	}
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
	case p.Poisoned || errors.Is(p.Err, errProbePoisoned):
		return "poisoned"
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

// 单件缺失不否定整源吞吐，缓存回放也不能覆盖同刻或更新的测量。
func (p ProbeResult) appliesTo(state PackageSourceState) bool {
	return (p.cachedAt.IsZero() || p.cachedAt.After(state.ProbedAt)) &&
		(p.OK || p.httpStatus != 404 || state.BytesPerSecond == 0)
}

// RecordProbe 返回与本轮测量一致的快照，一轮只写一次。探测不等于业务成功。
// 缓存不可写时只合并到本次调用的快照，保留仍可读的冷却记录和本轮测量。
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
			if !p.appliesTo(state) {
				continue
			}
			at := p.cachedAt
			if at.IsZero() {
				at = now
			}
			// 只有上次失败探针本身设置的冷却可由新探针解除。索引和制品可能在不同主机。
			kind := state.LastFailureKind
			if p.OK && p.cachedAt.IsZero() && kind != "" && kind != "slow" && state.BytesPerSecond == 0 &&
				state.ProbedAt.Add(cooldownFor(kind)).Equal(state.CooldownUntil) {
				state.LastFailureKind, state.CooldownUntil = "", time.Time{}
			}
			state.ProbedAt = at
			if p.OK {
				state.TTFBMs = p.TTFB.Milliseconds()
				state.BytesPerSecond = p.BytesPerSecond
				state.AcceptRanges = new(p.AcceptRanges)
			} else {
				state.TTFBMs, state.BytesPerSecond, state.AcceptRanges = 0, 0, nil
				state.coolDown(at, p.packageFailure())
				state.cleanFailure(now)
			}
			record.Sources[key] = state
			changed = true
		}
		return changed
	}
	snapshot := h.update(ctx, merge)
	if snapshot.Sources == nil {
		snapshot = h.Snapshot(ctx)
		merge(&snapshot)
	}
	return snapshot
}

// update 只在非阻塞锁内合并本地记录。未取得锁时返回零值，锁内不做网络操作。
func (h PackageHistory) update(ctx context.Context, change func(*PackageSnapshot) bool) PackageSnapshot {
	var record PackageSnapshot
	h.withLock(ctx, func() {
		current, writable := h.readSnapshot(ctx)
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
