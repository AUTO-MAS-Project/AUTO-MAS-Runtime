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
	AcceptRanges   map[string]bool // 逐源确认的制品 Range 能力，与是否需要整组补测无关。
	State          map[string]PackageSourceState
	HasRecentProbe bool
}

// Plans 对策略已允许的包源分别排序，绝不从缓存补入被排除的源。
func (h PackageHistory) Plans(ctx context.Context, base Plan) PackagePlans {
	if base.kind != KindPackageIndex || base.offline {
		return PackagePlans{Metadata: base, Artifacts: base, State: make(map[string]PackageSourceState)}
	}
	return h.packagePlans(base, h.Snapshot(ctx), Plan{}, nil)
}

// 索引只参考短期磁盘摘要。进程内已有制品实测排名时，只需将仍在冷却的源移到末尾。
func (h PackageHistory) packagePlans(base Plan, snapshot PackageSnapshot, ranked Plan, probes []ProbeResult) PackagePlans {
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
		// 冷却只调整优先级。常驻中继到期时不会重新装载 Range 能力。
		healthy = healthy || !now.Before(state.CooldownUntil)
		plans.AcceptRanges[src.key] = *state.AcceptRanges
	}
	plans.HasRecentProbe = covered && healthy
	// 与实测排序配套的进程探测优先于磁盘摘要，失败或不支持时也要覆盖旧值。
	for _, probe := range probes {
		key := probe.Source.Key()
		plans.AcceptRanges[key] = probe.OK && probe.AcceptRanges
	}
	plans.Metadata = orderPackages(base, snapshot, now, pin, true)
	if len(probes) == 0 {
		plans.Artifacts = orderPackages(base, snapshot, now, pin, false)
	} else {
		// RankPlan 已按显式首选、吞吐和首字节排好序。保持该轮实测的原始精度与有效期。
		plans.Artifacts = ranked
		var ready, cooling []Source
		for _, src := range ranked.sources {
			if src.key != pin && now.Before(snapshot.Sources[src.key].CooldownUntil) {
				cooling = append(cooling, src)
			} else {
				ready = append(ready, src)
			}
		}
		if len(cooling) > 0 {
			plans.Artifacts = newPlan(base.kind, append(ready, cooling...))
		}
	}
	return plans
}

func orderPackages(base Plan, snapshot PackageSnapshot, now time.Time, pin string, metadata bool) Plan {
	sources := base.Sources()
	slices.SortStableFunc(sources, packageComparator(snapshot, now, pin, metadata))
	return newPlan(base.kind, sources)
}

// UpstreamOrder 在请求开始时只更新冷却。两条路由保留各自的实测顺序，
// 后台测速必须连同 Range 能力一起通过 SetUpstreams 更新制品队列。
func (h PackageHistory) UpstreamOrder(ctx context.Context, metadata bool, slow []string) func(a, b string) int {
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
	}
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
	return h.order(ctx, base, true)
}

// OrderArtifacts 排列制品下载顺序。
func (h PackageHistory) OrderArtifacts(ctx context.Context, base Plan) Plan {
	return h.order(ctx, base, false)
}

func (h PackageHistory) order(ctx context.Context, base Plan, metadata bool) Plan {
	if base.kind != KindPackageIndex || base.offline {
		return base
	}
	pin, _ := h.Policy.Preferred(KindPackageIndex)
	return orderPackages(base, h.Snapshot(ctx), h.now(), pin, metadata)
}
