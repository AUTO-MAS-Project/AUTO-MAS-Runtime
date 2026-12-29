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
	State          map[string]PackageSourceState
	HasRecentProbe bool
}

// Plans 对策略已允许的包源分别排序，绝不从缓存补入被排除的源。
func (h PackageHistory) Plans(ctx context.Context, base Plan) PackagePlans {
	plans := PackagePlans{Metadata: base, Artifacts: base, State: make(map[string]PackageSourceState)}
	if base.kind != KindPackageIndex || base.offline {
		return plans
	}
	snapshot := h.Snapshot(ctx)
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
	order := func(metadata bool) Plan {
		sources := base.Sources()
		slices.SortStableFunc(sources, func(a, b Source) int {
			sa, sb := plans.State[a.key], plans.State[b.key]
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
		})
		return newPlan(base.kind, sources)
	}
	plans.Metadata = order(true)
	plans.Artifacts = order(false)
	return plans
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
