package mirror

import (
	"cmp"
	"context"
	"maps"
	"slices"
	"time"
)

const packageProbeTTL = 15 * time.Minute

// PackagePlans 让索引、下载和诊断使用同一个健康快照，避免读到不同轮次的状态。
type PackagePlans struct {
	Metadata       Plan
	Artifacts      Plan
	AcceptRanges   map[string]bool // 逐源确认的制品 Range 能力，与是否需要整组补测无关。
	State          map[string]PackageSourceState
	HasRecentProbe bool
}

// Plans 对策略已允许的包源分别排序，绝不从缓存补入被排除的源。
func (h PackageHistory) Plans(ctx context.Context, base Plan) PackagePlans {
	if base.kind != KindPackageIndex || base.offline {
		return PackagePlans{Metadata: base, Artifacts: base, State: make(map[string]PackageSourceState)}
	}
	return h.packagePlans(base, h.Snapshot(ctx), nil)
}

// 索引只参考短期磁盘摘要。制品还可使用进程内的实测结果。
func (h PackageHistory) packagePlans(base Plan, snapshot PackageSnapshot, probes []ProbeResult) PackagePlans {
	plans := PackagePlans{State: make(map[string]PackageSourceState), AcceptRanges: make(map[string]bool)}
	now := h.now()
	pin, _ := h.Policy.Preferred(KindPackageIndex)
	// 失败源也算已测。成功记录需区分旧版未知与明确不支持 Range。
	covered, healthy := true, false
	for _, src := range base.sources {
		state, ok := snapshot.Sources[src.key]
		if ok {
			plans.State[src.key] = state
		}
		if !state.recent(now) {
			covered = false
			continue
		}
		if state.BytesPerSecond <= 0 {
			continue
		}
		if state.AcceptRanges == nil {
			covered = false
			continue
		}
		// 冷却期间保留能力。常驻中继到期时不会重新装载 Range 能力。
		healthy = healthy || !now.Before(state.CooldownUntil)
		plans.AcceptRanges[src.key] = *state.AcceptRanges
	}
	plans.HasRecentProbe = covered && healthy
	plans.Metadata = orderPackages(base, snapshot, now, pin, true)
	// 进程测量只覆盖本次制品排序，不延长磁盘摘要或改变索引顺序。
	if len(probes) != 0 {
		snapshot.Sources = maps.Clone(snapshot.Sources)
		for _, p := range probes {
			key := p.Source.Key()
			state := snapshot.Sources[key]
			if !p.appliesTo(state) {
				// 同轮进程缓存比磁盘摘要有效期长。仅复用同刻的磁盘值，不覆盖它或给索引续期。
				if p.cachedAt.Equal(state.ProbedAt) && p.OK && state.BytesPerSecond > 0 && state.AcceptRanges != nil {
					state.ProbedAt = now
					snapshot.Sources[key] = state
					plans.AcceptRanges[key] = *state.AcceptRanges
				}
				continue
			}
			state.ProbedAt, state.TTFBMs, state.BytesPerSecond = now, 0, 0
			if p.OK {
				state.TTFBMs, state.BytesPerSecond = p.TTFB.Milliseconds(), p.BytesPerSecond
			}
			snapshot.Sources[key] = state
			plans.AcceptRanges[key] = p.OK && p.AcceptRanges
		}
	}
	plans.Artifacts = orderPackages(base, snapshot, now, pin, false)
	return plans
}

func orderPackages(base Plan, snapshot PackageSnapshot, now time.Time, pin string, metadata bool) Plan {
	sources := base.Sources()
	slices.SortStableFunc(sources, packageComparator(snapshot, now, pin, metadata))
	return newPlan(base.kind, sources)
}

// UpstreamOrder 在请求开始时只更新冷却。两条路由保留各自的实测顺序，
// 后台测速必须连同 Range 能力一起通过 SetUpstreams 更新制品队列。
func (h PackageHistory) UpstreamOrder(ctx context.Context, metadata bool, slow []string) (func(a, b string) int, func(string) bool) {
	snapshot := h.Snapshot(ctx)
	now := h.now()
	pin, _ := h.Policy.Preferred(KindPackageIndex)
	ready := func(key string) bool {
		return !now.Before(snapshot.Sources[key].CooldownUntil) && !slices.Contains(slow, key)
	}
	// 官方索引即使在启动时仍处于冷却中，到期后也要重新取得优先级。
	official := ""
	if metadata {
		if catalog, err := DefaultCatalog(); err == nil {
			for _, src := range catalog.sources[KindPackageIndex] {
				if src.official {
					official = src.key
					break
				}
			}
		}
	}
	return func(a, b string) int {
		return cmp.Or(
			prefer(a == pin, b == pin),
			prefer(ready(a), ready(b)),
			prefer(a == official, b == official),
		)
	}, ready
}

func packageComparator(snapshot PackageSnapshot, now time.Time, pin string, metadata bool) func(a, b Source) int {
	if metadata {
		snapshot.LastSuccessfulSource = ""
	}
	return func(a, b Source) int {
		sa, sb := snapshot.Sources[a.key], snapshot.Sources[b.key]
		if d := cmp.Or(
			prefer(a.key == pin, b.key == pin),
			prefer(!now.Before(sa.CooldownUntil), !now.Before(sb.CooldownUntil)),
			prefer(metadata && a.official, metadata && b.official),
		); d != 0 {
			return d
		}
		// 过期探测不参与比较。探测文件缺失只影响制品顺序，不下调元数据。
		if !sa.recent(now) {
			sa = PackageSourceState{}
		}
		if !sb.recent(now) {
			sb = PackageSourceState{}
		}
		if d := prefer(sa.BytesPerSecond > 0, sb.BytesPerSecond > 0); d != 0 {
			return d
		}
		if !metadata && sa.BytesPerSecond == 0 {
			if d := prefer(sa.ProbedAt.IsZero(), sb.ProbedAt.IsZero()); d != 0 {
				return d
			}
		}
		if metadata && sa.TTFBMs != sb.TTFBMs {
			return cmp.Compare(sa.TTFBMs, sb.TTFBMs)
		}
		return cmp.Or(
			cmp.Compare(sb.BytesPerSecond, sa.BytesPerSecond),
			cmp.Compare(sa.TTFBMs, sb.TTFBMs),
			prefer(a.key == snapshot.LastSuccessfulSource, b.key == snapshot.LastSuccessfulSource),
		)
	}
}

func (s PackageSourceState) recent(now time.Time) bool {
	return !s.ProbedAt.IsZero() && !s.ProbedAt.After(now) && now.Sub(s.ProbedAt) <= packageProbeTTL
}

func prefer(a, b bool) int {
	if a == b {
		return 0
	}
	if a {
		return -1
	}
	return 1
}

// OrderMetadata 排列索引与求解的单源查询顺序。
func (h PackageHistory) OrderMetadata(ctx context.Context, base Plan) Plan {
	return h.Plans(ctx, base).Metadata
}
