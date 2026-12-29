package mirror

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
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

const maxSourceRecordBytes = 16 << 10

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
	h.withLock(ctx, func() { record = h.readLocked(ctx) })
	return record
}

func (h PackageHistory) readLocked(ctx context.Context) PackageSnapshot {
	path := h.Layout.PyPISourceFile()
	if info, err := filesystem.InspectManagedFile(ctx, h.Layout, path); err != nil || !info.Exists {
		return emptySnapshot()
	}
	file, err := os.Open(path)
	if err != nil {
		return emptySnapshot()
	}
	defer file.Close()
	data, err := io.ReadAll(io.LimitReader(file, maxSourceRecordBytes+1))
	var record PackageSnapshot
	if err != nil || len(data) > maxSourceRecordBytes || json.Unmarshal(data, &record) != nil {
		return emptySnapshot()
	}
	if record.SchemaVersion != 0 && record.SchemaVersion != 1 && record.SchemaVersion != 2 {
		return emptySnapshot()
	}
	catalog, err := DefaultCatalog()
	if err != nil {
		return emptySnapshot()
	}
	clean := emptySnapshot()
	if _, ok := catalog.Source(KindPackageIndex, record.LastSuccessfulSource); ok {
		clean.LastSuccessfulSource = record.LastSuccessfulSource
	}
	if record.SchemaVersion == 2 {
		for key, state := range record.Sources {
			if _, ok := catalog.Source(KindPackageIndex, key); !ok || state.TTFBMs < 0 || state.BytesPerSecond < 0 {
				continue
			}
			if state.LastFailureKind == "" || cooldownFor(state.LastFailureKind) > 0 {
				clean.Sources[key] = state
			}
		}
	}
	return clean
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
		return 5 * time.Minute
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

// PackageHTTPFailure 只对限流和服务端故障冷却，单个制品未同步不能推断整个索引不可用。
func PackageHTTPFailure(status int) string {
	switch {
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

// RecordProbe 一轮只写一次。仅采信内置目录本身的测量，不将探测当作业务成功。
func (h PackageHistory) RecordProbe(ctx context.Context, probes []ProbeResult) {
	if len(probes) == 0 || h.Policy.Offline() || h.Layout == nil || ctx.Err() != nil {
		return
	}
	catalog, err := DefaultCatalog()
	if err != nil {
		return
	}
	now := h.now()
	h.update(ctx, func(record *PackageSnapshot) bool {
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
	})
}

// update 只在非阻塞锁内合并本地记录，所有网络操作先于此调用结束。
func (h PackageHistory) update(ctx context.Context, change func(*PackageSnapshot) bool) {
	h.withLock(ctx, func() {
		record := h.readLocked(ctx)
		if !change(&record) {
			return
		}
		data, err := json.Marshal(record)
		if err == nil {
			// 健康缓存只提供排序参考，写失败不应改变操作终态。
			_ = filesystem.WriteManagedFile(ctx, h.Layout, h.Layout.PyPISourceFile(), data)
		}
	})
}
