package mirror

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"os"
	"path/filepath"
	"sort"
	"time"

	"github.com/AUTO-MAS-Project/AUTO-MAS-Runtime/internal/config"
	"github.com/AUTO-MAS-Project/AUTO-MAS-Runtime/internal/filesystem"
)

// RouteMode 表示镜像打分所面向的下载场景。
type RouteMode string

const (
	RouteModeRangeZIP  RouteMode = "range_zip"
	RouteModeFluxDown  RouteMode = "fluxdown"
	RouteModeHTTPXFull RouteMode = "httpx_full"
)

// Valid 报告 RouteMode 是否在受支持枚举集合内。
func (m RouteMode) Valid() bool {
	switch m {
	case RouteModeRangeZIP, RouteModeFluxDown, RouteModeHTTPXFull:
		return true
	default:
		return false
	}
}

const (
	// MirrorHealthSchemaVersion 与 MAS 后端 MirrorHealthStore 共享同一份版本 1 JSON 结构。
	MirrorHealthSchemaVersion = 1
	// DefaultMirrorHealthTTL 是默认主动测速缓存新鲜度阈值（30 分钟）。
	DefaultMirrorHealthTTL = 30 * time.Minute
	// DefaultMirrorHealthPersistTTL 是落盘记录的过期裁剪周期（24 小时）。
	DefaultMirrorHealthPersistTTL = 24 * time.Hour

	// maxHealthStoreBytes 复用受管状态文件上限，避免在 Linux 上超出 ReadExternalFile 的大小限制。
	maxHealthStoreBytes = filesystem.MaxStateFileBytes

	defaultHealthLockWait  = 500 * time.Millisecond
	healthLockPollInterval = 10 * time.Millisecond
)

var (
	errHealthNoPath             = errors.New("mirror health store path is empty")
	errHealthLockBusy           = errors.New("mirror health store lock busy")
	errHealthUnsupportedVersion = errors.New("mirror health store schema version unsupported")
)

// HealthMetric 记录单个镜像源在特定网络指纹下的 EWMA 指标与分级熔断器状态。
// JSON 字段名与 MAS 后端 app/core/download/mirrors.py 的 MirrorMetric 保持 1:1 一致。
type HealthMetric struct {
	MirrorID            string   `json:"mirror_id"`
	TTFBMs              *float64 `json:"ttfb_ms"`
	EWMABwBps           *float64 `json:"ewma_bw_bps"`
	SupportsRange       *bool    `json:"supports_range"`
	MultiConnOK         *bool    `json:"multi_conn_ok"`
	SuccessCount        int      `json:"success_count"`
	FailureCount        int      `json:"failure_count"`
	ConsecutiveFailures int      `json:"consecutive_failures"`
	CircuitOpenUntil    float64  `json:"circuit_open_until"`
	LastReason          string   `json:"last_reason"`
	UpdatedAt           float64  `json:"updated_at"`
}

// SuccessRate 返回该镜像的历史成功率；尚无样本时按中性基线 0.75 计算。
func (m HealthMetric) SuccessRate() float64 {
	total := m.SuccessCount + m.FailureCount
	if total <= 0 {
		return 0.75
	}
	return float64(m.SuccessCount) / float64(total)
}

// IsCircuitOpen 报告在 nowUnix 时刻熔断器是否处于开启状态。
func (m HealthMetric) IsCircuitOpen(nowUnix float64) bool {
	return m.CircuitOpenUntil > nowUnix
}

// IsStale 报告记录是否缺失或已超出新鲜度窗口。
func (m HealthMetric) IsStale(ttlSeconds float64, nowUnix float64) bool {
	return m.UpdatedAt <= 0 || (nowUnix-m.UpdatedAt) > ttlSeconds
}

type mirrorHealthPayload struct {
	Version      int                                `json:"version"`
	Fingerprints map[string]map[string]HealthMetric `json:"fingerprints"`
}

// HealthStore 是按网络指纹隔离的持久化镜像健康表（EWMA + 分级熔断器 + 跨进程文件锁）。
// 既支持挂载 Layout 的受管路径，也支持仅在测试或自定义路径下直接落盘到指定文件。
type HealthStore struct {
	Layout   *config.Layout
	Path     string
	Clock    func() time.Time
	LockWait time.Duration
}

func (s *HealthStore) now() time.Time {
	if s != nil && s.Clock != nil {
		return s.Clock()
	}
	return time.Now()
}

func (s *HealthStore) filePath() string {
	if s == nil {
		return ""
	}
	if s.Path != "" {
		return s.Path
	}
	if s.Layout != nil {
		return s.Layout.MirrorHealthFile()
	}
	return ""
}

func emptyHealthPayload() mirrorHealthPayload {
	return mirrorHealthPayload{
		Version:      MirrorHealthSchemaVersion,
		Fingerprints: make(map[string]map[string]HealthMetric),
	}
}

func (s *HealthStore) readUnlocked(ctx context.Context) (mirrorHealthPayload, bool, error) {
	path := s.filePath()
	if path == "" {
		return emptyHealthPayload(), false, errHealthNoPath
	}
	var (
		data []byte
		err  error
	)
	if s.Layout != nil && s.Path == "" {
		info, inspectErr := filesystem.InspectManagedFile(ctx, s.Layout, path)
		if inspectErr != nil {
			return emptyHealthPayload(), false, inspectErr
		}
		if !info.Exists {
			return emptyHealthPayload(), true, nil
		}
		data, err = filesystem.ReadExternalFile(ctx, path, maxHealthStoreBytes)
	} else {
		data, err = os.ReadFile(path)
		if errors.Is(err, os.ErrNotExist) {
			return emptyHealthPayload(), true, nil
		}
	}
	if err != nil {
		// 文件已存在但读取失败时禁止覆盖磁盘，避免破坏仍在使用的跨进程健康记录。
		return emptyHealthPayload(), false, err
	}
	if len(data) == 0 {
		return emptyHealthPayload(), true, nil
	}
	var raw mirrorHealthPayload
	if err := json.Unmarshal(data, &raw); err != nil {
		// 损坏的 JSON 可在持锁后以干净结构重写恢复。
		return emptyHealthPayload(), true, nil
	}
	if raw.Version != 0 && raw.Version != MirrorHealthSchemaVersion {
		return emptyHealthPayload(), false, errHealthUnsupportedVersion
	}
	if raw.Version != MirrorHealthSchemaVersion {
		return emptyHealthPayload(), true, nil
	}
	nowUnix := float64(s.now().UnixNano()) / 1e9
	persistTTL := DefaultMirrorHealthPersistTTL.Seconds()
	cleaned := emptyHealthPayload()
	for fp, entries := range raw.Fingerprints {
		bucket := make(map[string]HealthMetric, len(entries))
		for mid, metric := range entries {
			if metric.UpdatedAt > 0 && (nowUnix-metric.UpdatedAt) > persistTTL {
				continue
			}
			if metric.MirrorID == "" {
				metric.MirrorID = mid
			}
			bucket[mid] = metric
		}
		if len(bucket) > 0 {
			cleaned.Fingerprints[fp] = bucket
		}
	}
	return cleaned, true, nil
}

func (s *HealthStore) writeUnlocked(ctx context.Context, payload mirrorHealthPayload) error {
	path := s.filePath()
	if path == "" {
		return nil
	}
	data, err := json.MarshalIndent(payload, "", "  ")
	if err != nil {
		return err
	}
	if s.Layout != nil && s.Path == "" {
		parent, dirErr := filesystem.EnsureManagedDirectory(ctx, s.Layout, s.Layout.StateDir())
		if dirErr != nil {
			return dirErr
		}
		_ = parent.Close()
		return filesystem.WriteManagedFile(ctx, s.Layout, path, data)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), "mirror-health.*.tmp")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpName)
		return err
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpName)
		return err
	}
	if err := os.Rename(tmpName, path); err != nil {
		_ = os.Remove(tmpName)
		return err
	}
	return nil
}

func (s *HealthStore) lockWaitBudget() time.Duration {
	if s != nil && s.LockWait > 0 {
		return s.LockWait
	}
	return defaultHealthLockWait
}

func (s *HealthStore) withLock(ctx context.Context, fn func() error) error {
	path := s.filePath()
	if path == "" {
		return errHealthNoPath
	}
	var parent *filesystem.DirectoryLease
	if s.Layout != nil && s.Path == "" {
		// 首次并发写入时多个调用方可能同时创建 StateDir；命中已存在竞态时复开一次即可。
		var err error
		for attempt := 0; attempt < 3; attempt++ {
			parent, err = filesystem.EnsureManagedDirectory(ctx, s.Layout, s.Layout.StateDir())
			if err == nil {
				break
			}
			if !errors.Is(err, os.ErrExist) {
				return err
			}
		}
		if err != nil {
			return err
		}
		defer func() { _ = parent.Close() }()
	} else if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	lockPath := path + ".lock"
	waitCtx, cancel := context.WithTimeout(ctx, s.lockWaitBudget())
	defer cancel()

	var lock *os.File
	for {
		var err error
		lock, err = filesystem.TryLockFile(lockPath)
		if err == nil {
			break
		}
		timer := time.NewTimer(healthLockPollInterval)
		select {
		case <-timer.C:
		case <-waitCtx.Done():
			timer.Stop()
			if ctx.Err() != nil {
				return ctx.Err()
			}
			return errors.Join(errHealthLockBusy, err)
		}
	}
	defer func() { _ = lock.Close() }()
	return fn()
}

// SnapshotBucket 读取指定网络指纹下的全部镜像健康指标快照（只读、不创建文件）。
func (s *HealthStore) SnapshotBucket(ctx context.Context, fingerprint string) map[string]HealthMetric {
	payload, _, _ := s.readUnlocked(ctx)
	bucket := payload.Fingerprints[fingerprint]
	out := make(map[string]HealthMetric, len(bucket))
	for k, v := range bucket {
		out[k] = v
	}
	return out
}

// HealthUpdate 描述一次成功或失败观测对健康表的增量更新。
type HealthUpdate struct {
	MirrorID      string
	OK            bool
	TTFBMs        *float64
	BwBps         *float64
	SupportsRange *bool
	MultiConnOK   *bool
	Poisoned      bool
	Reason        string
}

// HealthApplyResult 报告一次批量更新的合并结果与是否实际持久化落盘。
type HealthApplyResult struct {
	Bucket    map[string]HealthMetric
	Persisted bool
	Err       error
}

// ApplyUpdatesResult 在跨进程文件锁内批量应用观测，并返回最新内存快照与真实落盘状态。
// 当锁超时或磁盘不可写时仍返回合并后的本轮内存结果，并标记 Persisted=false，避免将健康写失败放大为下载业务失败。
func (s *HealthStore) ApplyUpdatesResult(
	ctx context.Context,
	fingerprint string,
	updates []HealthUpdate,
) HealthApplyResult {
	if len(updates) == 0 {
		return HealthApplyResult{
			Bucket:    s.SnapshotBucket(ctx, fingerprint),
			Persisted: true,
		}
	}
	nowUnix := float64(s.now().UnixNano()) / 1e9
	var updatedBucket map[string]HealthMetric
	apply := func(payload *mirrorHealthPayload) {
		bucket := payload.Fingerprints[fingerprint]
		if bucket == nil {
			bucket = make(map[string]HealthMetric)
		}
		for _, upd := range updates {
			if upd.MirrorID == "" {
				continue
			}
			metric := bucket[upd.MirrorID]
			if metric.MirrorID == "" {
				metric.MirrorID = upd.MirrorID
			}
			applySingleUpdate(&metric, upd, nowUnix)
			bucket[upd.MirrorID] = metric
		}
		payload.Fingerprints[fingerprint] = bucket
		updatedBucket = make(map[string]HealthMetric, len(bucket))
		for k, v := range bucket {
			updatedBucket[k] = v
		}
	}

	persisted := false
	persistErr := s.withLock(ctx, func() error {
		payload, writable, readErr := s.readUnlocked(ctx)
		apply(&payload)
		if !writable {
			if readErr != nil {
				return readErr
			}
			return errHealthNoPath
		}
		if err := s.writeUnlocked(ctx, payload); err != nil {
			return err
		}
		persisted = true
		return nil
	})
	if updatedBucket == nil {
		payload, _, _ := s.readUnlocked(ctx)
		apply(&payload)
	}
	return HealthApplyResult{
		Bucket:    updatedBucket,
		Persisted: persisted,
		Err:       persistErr,
	}
}

// ApplyUpdates 在单次文件锁内批量应用测速或下载反馈，返回合并后的最新分桶快照。
func (s *HealthStore) ApplyUpdates(
	ctx context.Context,
	fingerprint string,
	updates []HealthUpdate,
) map[string]HealthMetric {
	return s.ApplyUpdatesResult(ctx, fingerprint, updates).Bucket
}

func applySingleUpdate(metric *HealthMetric, upd HealthUpdate, nowUnix float64) {
	metric.UpdatedAt = nowUnix
	if upd.SupportsRange != nil {
		v := *upd.SupportsRange
		metric.SupportsRange = &v
	}
	if upd.MultiConnOK != nil {
		v := *upd.MultiConnOK
		metric.MultiConnOK = &v
	}
	if upd.OK {
		metric.SuccessCount++
		metric.ConsecutiveFailures = 0
		metric.CircuitOpenUntil = 0
		metric.LastReason = ""
		if upd.TTFBMs != nil && *upd.TTFBMs >= 0 {
			next := *upd.TTFBMs
			if metric.TTFBMs != nil {
				next = 0.7*next + 0.3*(*metric.TTFBMs)
			}
			metric.TTFBMs = &next
		}
		if upd.BwBps != nil && *upd.BwBps > 0 {
			next := *upd.BwBps
			if metric.EWMABwBps != nil {
				next = 0.7*next + 0.3*(*metric.EWMABwBps)
			}
			metric.EWMABwBps = &next
		}
		return
	}

	metric.FailureCount++
	metric.ConsecutiveFailures++
	reason := upd.Reason
	if len(reason) > 160 {
		reason = reason[:160]
	}
	metric.LastReason = reason
	if upd.Poisoned {
		// HTML 脏页 / 校验篡改：长熔断 60 分钟
		metric.CircuitOpenUntil = nowUnix + 3600.0
	} else if metric.ConsecutiveFailures >= 2 {
		// 指数短熔断：2m -> 4m -> 8m -> 15m 封顶
		cooldown := 120.0 * math.Pow(2, float64(metric.ConsecutiveFailures-2))
		if cooldown > 900.0 {
			cooldown = 900.0
		}
		metric.CircuitOpenUntil = nowUnix + cooldown
	}
}

// ScoreForMode 按不同下载模式计算综合评分（0~100+）；触发熔断或不满足硬门槛返回 -1。
func ScoreForMode(metric HealthMetric, mode RouteMode, bias float64, nowUnix float64) float64 {
	if metric.IsCircuitOpen(nowUnix) {
		return -1.0
	}
	if mode == RouteModeRangeZIP && metric.SupportsRange != nil && !*metric.SupportsRange {
		return -1.0
	}
	if mode == RouteModeFluxDown &&
		((metric.SupportsRange != nil && !*metric.SupportsRange) ||
			(metric.MultiConnOK != nil && !*metric.MultiConnOK)) {
		return -1.0
	}

	ttfb := 600.0
	if metric.TTFBMs != nil {
		ttfb = *metric.TTFBMs
	}
	bwBps := 512.0 * 1024.0
	if metric.EWMABwBps != nil && *metric.EWMABwBps > 0 {
		bwBps = *metric.EWMABwBps
	}
	bwMBps := bwBps / (1024.0 * 1024.0)

	clampedTTFB := ttfb
	if clampedTTFB > 2000.0 {
		clampedTTFB = 2000.0
	}
	ttfbScore := 100.0 - clampedTTFB/20.0
	if ttfbScore < 0 {
		ttfbScore = 0
	}
	bwScore := bwMBps * 10.0
	if bwScore > 100.0 {
		bwScore = 100.0
	}
	srScore := metric.SuccessRate() * 100.0

	var base float64
	switch mode {
	case RouteModeRangeZIP:
		base = 0.45*ttfbScore + 0.35*bwScore + 0.20*srScore
	case RouteModeFluxDown:
		base = 0.60*bwScore + 0.25*srScore + 0.15*ttfbScore
	default:
		base = 0.55*bwScore + 0.30*srScore + 0.15*ttfbScore
	}
	return math.Round((base+bias)*100) / 100
}

// RankArtifactCandidates 按指定场景过滤熔断与不满足硬门槛的候选源，并按得分降序稳定排序。
func RankArtifactCandidates(
	candidates []ArtifactCandidate,
	bucket map[string]HealthMetric,
	registry *ArtifactRegistry,
	mode RouteMode,
	nowUnix float64,
) []ArtifactCandidate {
	ranked := make([]ArtifactCandidate, 0, len(candidates))
	for _, candidate := range candidates {
		metric := bucket[candidate.MirrorID]
		if metric.MirrorID == "" {
			metric.MirrorID = candidate.MirrorID
		}
		bias := 0.0
		if registry != nil {
			if def, ok := registry.Get(candidate.MirrorID); ok {
				bias = def.PriorityBias
			}
		}
		score := ScoreForMode(metric, mode, bias, nowUnix)
		if score < 0 {
			continue
		}
		ranked = append(ranked, ArtifactCandidate{
			MirrorID:      candidate.MirrorID,
			Name:          candidate.Name,
			Category:      candidate.Category,
			URL:           candidate.URL,
			Score:         score,
			TTFBMs:        metric.TTFBMs,
			EWMABwBps:     metric.EWMABwBps,
			SupportsRange: metric.SupportsRange,
		})
	}
	sort.SliceStable(ranked, func(i, j int) bool {
		return ranked[i].Score > ranked[j].Score
	})
	return ranked
}
