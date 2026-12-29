package mirror

import (
	"cmp"
	"context"
	"slices"
	"time"
)

const packageProbeTTL = 15 * time.Minute

// PackagePlans 让索引、下载和诊断使用同一个健康快照，避免读到不同轮次的状态。
type PackagePlans struct {
	Metadata       Plan
	Artifacts      Plan
	Probes         []ProbeResult // 与本轮顺序配对的制品探测结果，仅供中继读取 Range 能力。
	State          map[string]PackageSourceState
	HasRecentProbe bool
}

// Plans 对策略已允许的包源分别排序，绝不从缓存补入被排除的源。
func (h PackageHistory) Plans(ctx context.Context, base Plan) PackagePlans {
	if base.kind != KindPackageIndex || base.offline {
		return PackagePlans{Metadata: base, Artifacts: base, State: make(map[string]PackageSourceState)}
	}
	return h.packagePlans(base, base, h.Snapshot(ctx))
}

// 索引从策略目录起排，制品从本轮测速顺序起排。两者的有效期和稳定排序基准不同。
func (h PackageHistory) packagePlans(base, artifacts Plan, snapshot PackageSnapshot) PackagePlans {
	plans := PackagePlans{State: make(map[string]PackageSourceState)}
	now := h.now()
	pin, _ := h.Policy.Preferred(KindPackageIndex)
	for _, src := range base.sources {
		if state, ok := snapshot.Sources[src.key]; ok {
			plans.State[src.key] = state
			if state.recent(now) && state.BytesPerSecond > 0 && !now.Before(state.CooldownUntil) {
				plans.HasRecentProbe = true
			}
		}
	}
	order := func(input Plan, metadata bool) Plan {
		sources := input.Sources()
		slices.SortStableFunc(sources, packageComparator(snapshot, now, pin, metadata))
		return newPlan(base.kind, sources)
	}
	plans.Metadata = order(base, true)
	plans.Artifacts = order(artifacts, false)
	return plans
}

// UpstreamOrder 供常驻中继在请求开始时重读健康状态。相同条件保留各路由自己的
// 现有排名，避免一条路由刚完成的请求改变另一条路由的顺序。
func (h PackageHistory) UpstreamOrder(ctx context.Context, metadata bool) func(a, b string) int {
	snapshot := h.Snapshot(ctx)
	snapshot.LastSuccessfulSource = ""
	if metadata {
		// 后端的 HTTPS 列表在 spawn 时已确定。索引只跟随冷却与恢复，
		// 后台取样得到的 TTFB 和吞吐留给下次规划，不能在本次监督中改排索引。
		for key, state := range snapshot.Sources {
			snapshot.Sources[key] = PackageSourceState{CooldownUntil: state.CooldownUntil}
		}
	}
	pin, _ := h.Policy.Preferred(KindPackageIndex)
	compare := packageComparator(snapshot, h.now(), pin, metadata)
	catalog, err := DefaultCatalog()
	if err != nil {
		return func(a, b string) int { return 0 }
	}
	lookup := func(key string) Source {
		if src, ok := catalog.Source(KindPackageIndex, key); ok {
			return src
		}
		return Source{key: key}
	}
	return func(a, b string) int {
		return compare(lookup(a), lookup(b))
	}
}

func packageComparator(snapshot PackageSnapshot, now time.Time, pin string, metadata bool) func(a, b Source) int {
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

// OrderArtifacts 排列制品下载顺序。
func (h PackageHistory) OrderArtifacts(ctx context.Context, base Plan) Plan {
	return h.Plans(ctx, base).Artifacts
}
