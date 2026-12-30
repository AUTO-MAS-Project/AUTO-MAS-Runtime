package mirror

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"
)

// fakeRankerProber 按 key 返回预设吞吐，记录被探测的次数与目标；不碰网络。
type fakeRankerProber struct {
	mu      sync.Mutex // 保护 calls 与 targets
	calls   int
	targets []ProbeTarget
	speeds  map[string]int64
	err     error
}

func (f *fakeRankerProber) Probe(ctx context.Context, plan Plan, target ProbeTarget, report func(ProbeResult)) ([]ProbeResult, error) {
	f.mu.Lock()
	f.calls++
	f.targets = append(f.targets, target)
	f.mu.Unlock()
	if f.err != nil {
		return nil, f.err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	results := make([]ProbeResult, 0, len(plan.sources))
	for _, source := range plan.sources {
		speed, ok := f.speeds[source.Key()]
		result := ProbeResult{Source: source, OK: ok, BytesPerSecond: speed, TTFB: 10 * time.Millisecond, AcceptRanges: ok}
		if !ok {
			result.Err = errors.New("probe failed")
		}
		if report != nil {
			report(result)
		}
		results = append(results, result)
	}
	return results, nil
}

func (f *fakeRankerProber) probeCalls() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls
}

func rankerTestPolicy(t *testing.T, spec PolicySpec) Policy {
	t.Helper()
	if spec.Preferred == nil {
		spec.Preferred = map[Kind]string{}
	}
	policy, err := NewPolicy(spec)
	if err != nil {
		t.Fatalf("NewPolicy() error = %v", err)
	}
	return policy
}

func rankerTestCatalog(t *testing.T) *Catalog {
	t.Helper()
	catalog, err := DefaultCatalog()
	if err != nil {
		t.Fatalf("DefaultCatalog() error = %v", err)
	}
	return catalog
}

func planKeys(plan Plan) string {
	keys := make([]string, 0, len(plan.sources))
	for _, source := range plan.sources {
		keys = append(keys, source.Key())
	}
	return strings.Join(keys, ",")
}

func TestRanker_PackageArtifacts(t *testing.T) {
	t.Parallel()
	p := &fakeRankerProber{speeds: map[string]int64{"pypi": 10000, "tsinghua": 900000, "aliyun": 300000}}
	r, err := NewRanker(mustDefaultCatalog(t), withRankerSourceProber(p))
	if err != nil {
		t.Fatal(err)
	}
	target := ProbeTarget{Kind: KindPackageIndex, Path: "a/b/demo.whl", WindowBytes: 256 << 10}
	r.SetTarget(KindPackageIndex, target)
	offline := rankerTestPolicy(t, PolicySpec{Offline: true})
	if plan, err := r.Plan(t.Context(), offline, KindPackageIndex); err != nil || !plan.Offline() || p.probeCalls() != 0 {
		t.Fatalf("offline got %v %v probes=%d", plan, err, p.probeCalls())
	}
	policy := rankerTestPolicy(t, PolicySpec{})
	checkMetadata := func() {
		t.Helper()
		if got, err := r.Plan(t.Context(), policy, KindPackageIndex); err != nil || got.Sources()[0].Key() != "pypi" {
			t.Errorf("metadata used artifact target or cache: %s, %v", planKeys(got), err)
		}
	}
	checkMetadata()
	if p.probeCalls() != 0 {
		t.Fatal("SetTarget caused the index planner to probe")
	}
	var wg sync.WaitGroup
	start := make(chan struct{})
	for range 8 {
		wg.Go(func() {
			<-start
			plans, err := r.ProbePackages(t.Context(), PackageHistory{Policy: policy}, target.Path)
			if err != nil || planKeys(plans.Artifacts) != "tsinghua,aliyun,pypi,tencent,ustc,huawei" {
				t.Errorf("artifact order = %s err=%v, want throughput order", planKeys(plans.Artifacts), err)
			}
		})
	}
	close(start)
	wg.Wait()
	checkMetadata()
	if p.probeCalls() != 1 || p.targets[0] != target || len(r.Results(KindPackageIndex, policy)) != 6 {
		t.Fatalf("probes=%d targets=%v, want one shared probe", p.probeCalls(), p.targets)
	}
}

func TestRanker_PackageConcurrentPolicies(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		started, release := make(chan struct{}), make(chan struct{})
		p := &fakeRankerProber{speeds: map[string]int64{"pypi": 8000000, "tencent": 2000000}}
		r, err := NewRanker(mustDefaultCatalog(t), WithRankerProbeFunc(func(ctx context.Context, plan Plan, target ProbeTarget, report func(ProbeResult)) ([]ProbeResult, error) {
			if target.Path == "first.whl" {
				close(started)
				<-release
			}
			return p.Probe(ctx, plan, target, report)
		}))
		if err != nil {
			t.Fatal(err)
		}
		first := PackageHistory{Policy: rankerTestPolicy(t, PolicySpec{})}
		only := PackageHistory{Policy: rankerTestPolicy(t, PolicySpec{MirrorOnly: true})}
		var wg sync.WaitGroup
		check := func(h PackageHistory, path, want string) {
			plans, err := r.ProbePackages(t.Context(), h, path)
			if err != nil || planKeys(plans.Artifacts) != want {
				t.Errorf("%s got %s, %v, want %s", path, planKeys(plans.Artifacts), err, want)
			}
		}
		wg.Go(func() { check(first, "first.whl", "pypi,tencent,aliyun,tsinghua,ustc,huawei") })
		<-started
		for range 4 {
			wg.Go(func() { check(first, "waiter.whl", "pypi,tencent,aliyun,tsinghua,ustc,huawei") })
			wg.Go(func() { check(only, "second.whl", "tencent,aliyun,tsinghua,ustc,huawei") })
		}
		synctest.Wait()
		close(release)
		wg.Wait()
		if len(r.Results(KindPackageIndex, first.Policy)) != 6 || len(r.Results(KindPackageIndex, only.Policy)) != 5 {
			t.Fatal("one policy displaced the other policy's diagnostics")
		}
		check(only, "again.whl", "tencent,aliyun,tsinghua,ustc,huawei")
		check(first, "again.whl", "pypi,tencent,aliyun,tsinghua,ustc,huawei")
		if p.probeCalls() != 2 {
			t.Fatalf("got %d probes, want one per distinct policy", p.probeCalls())
		}
	})
}

func TestRanker_PackageCacheRetainsResults(t *testing.T) {
	p := &fakeRankerProber{speeds: map[string]int64{"tencent": 2000000, "pypi": 300000}}
	cache := NewProbeCache(nil, DefaultProbeCacheTTL)
	for i := range 2 {
		r, err := NewRanker(mustDefaultCatalog(t), WithRankerCache(cache), withRankerSourceProber(p))
		if err != nil {
			t.Fatal(err)
		}
		h := testPackageHistory(t)
		if results := r.Results(KindPackageIndex, h.Policy); results != nil {
			t.Fatalf("unused ranker inherited %d diagnostics from another operation", len(results))
		}
		plans, err := r.ProbePackages(t.Context(), h, "shared.whl")
		if err != nil {
			t.Fatal(err)
		}
		results := r.Results(KindPackageIndex, h.Policy)
		if len(results) != 6 || !results[0].AcceptRanges || plans.State["tencent"].BytesPerSecond != 2000000 || p.probeCalls() != 1 {
			t.Fatalf("ranker %d lost cached Range or timing data: %d results, state=%+v, probes=%d", i, len(results), plans.State, p.probeCalls())
		}
	}
}

func TestRanker_DiagnosticsFollowCachedMeasurements(t *testing.T) {
	clock := newFakeProbeClock()
	p := &fakeRankerProber{speeds: map[string]int64{"aliyun": 2 << 20}}
	cache := NewProbeCache(clock.Now, DefaultProbeCacheTTL)
	r, err := NewRanker(mustDefaultCatalog(t), withRankerSourceProber(p), WithRankerCache(cache))
	if err != nil {
		t.Fatal(err)
	}
	h := PackageHistory{Policy: rankerTestPolicy(t, PolicySpec{})}
	if _, err := r.ProbePackages(t.Context(), h, "demo.whl"); err != nil {
		t.Fatal(err)
	}
	// 长时间运行的命令仍可报告本轮测量，取诊断本身不触发缓存过期。
	clock.Advance(DefaultProbeCacheTTL)
	got := r.Results(KindPackageIndex, h.Policy)
	if len(got) != 6 {
		t.Fatalf("diagnostics lost before cache refresh: %v", got)
	}
	got[0].BytesPerSecond = 0
	if again := r.Results(KindPackageIndex, h.Policy); len(again) != 6 || again[0].BytesPerSecond != 2<<20 {
		t.Fatalf("caller changed cached measurements: %v", again)
	}
	if _, err := r.CachedPackages(t.Context(), h); err != nil {
		t.Fatal(err)
	}
	if stale := r.Results(KindPackageIndex, h.Policy); stale != nil {
		t.Fatalf("diagnostics retained %d evicted measurements", len(stale))
	}
	// 另一轮操作复用相同策略并重新测速，不能把结果归入之前的操作。
	other, err := NewRanker(mustDefaultCatalog(t), withRankerSourceProber(p), WithRankerCache(cache))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := other.ProbePackages(t.Context(), h, "new.whl"); err != nil {
		t.Fatal(err)
	}
	if stale := r.Results(KindPackageIndex, h.Policy); stale != nil {
		t.Fatalf("diagnostics attributed %d measurements to the previous operation", len(stale))
	}
}

func TestRanker_PackageCacheOwnsClock(t *testing.T) {
	clock := newFakeProbeClock()
	p := &fakeRankerProber{speeds: map[string]int64{"aliyun": 2 << 20}}
	r, err := NewRanker(mustDefaultCatalog(t), withRankerSourceProber(p),
		WithRankerCache(NewProbeCache(clock.Now, DefaultProbeCacheTTL)))
	if err != nil {
		t.Fatal(err)
	}
	// 测量、持久化和复读用同一时基，避免调用方墙钟偏移导致刚测出的记录被判为未来或过期。
	h := testPackageHistory(t)
	h.Clock = func() time.Time { return clock.Now().Add(-time.Hour) }
	ahead := h
	ahead.Clock = func() time.Time { return clock.Now().Add(time.Hour) }
	for i, history := range []PackageHistory{h, {}, ahead, {}} {
		plans, err := r.ProbePackages(t.Context(), history, "demo.whl")
		if err != nil || plans.Artifacts.Sources()[0].Key() != "aliyun" || p.probeCalls() != 1 {
			t.Fatalf("caller %d changed process cache, probes=%d, want 1, err=%v", i, p.probeCalls(), err)
		}
		if !plans.HasRecentProbe || !plans.State["aliyun"].ProbedAt.Equal(clock.Now()) {
			t.Errorf("caller %d invalidated a fresh measurement: %+v", i, plans.State["aliyun"])
		}
	}
	cached, err := r.CachedPackages(t.Context(), h)
	if err != nil || !cached.HasRecentProbe || !cached.State["aliyun"].ProbedAt.Equal(clock.Now()) {
		t.Fatalf("cached history used caller clock: %+v, err=%v", cached.State["aliyun"], err)
	}
	clock.Advance(DefaultProbeCacheTTL)
	if _, err := r.ProbePackages(t.Context(), h, "demo.whl"); err != nil || p.probeCalls() != 2 {
		t.Fatalf("cache TTL ignored, probes=%d, want 2, err=%v", p.probeCalls(), err)
	}
}

func TestRanker_PackageCacheKeepsViewsSeparate(t *testing.T) {
	h := testPackageHistory(t)
	now := time.Date(2026, 12, 29, 7, 0, 0, 0, time.UTC)
	h.Clock = func() time.Time { return now }
	p := &fakeRankerProber{speeds: map[string]int64{"pypi": 500000, "tencent": 2000000, "aliyun": 1000000}}
	// 进程缓存与磁盘摘要分别按同一时钟计算各自的有效期。
	r, err := NewRanker(mustDefaultCatalog(t), withRankerSourceProber(p),
		WithRankerCache(NewProbeCache(h.Clock, DefaultProbeCacheTTL)))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.ProbePackages(t.Context(), h, "first.whl"); err != nil {
		t.Fatal(err)
	}
	if at := h.Snapshot(t.Context()).Sources["tencent"].ProbedAt; !at.Equal(now) {
		t.Fatalf("probe clock %s, want %s", at, now)
	}
	h.Remember(t.Context(), "pypi", "")
	// 进程内吞吐排序仍有效，索引不应被已过期的健康摘要或制品顺序重排。
	now = now.Add(16 * time.Minute)
	plans, err := r.ProbePackages(t.Context(), h, "second.whl")
	if err != nil {
		t.Fatal(err)
	}
	if plans.Metadata.Sources()[1].Key() != "aliyun" || plans.Artifacts.Sources()[0].Key() != "tencent" || !plans.AcceptRanges["tencent"] || p.probeCalls() != 1 {
		t.Fatalf("stale metadata inherited artifact order: %s / %s, probes=%d", planKeys(plans.Metadata), planKeys(plans.Artifacts), p.probeCalls())
	}
	h.RecordFailure(t.Context(), "tencent", "", "slow")
	plans, err = r.CachedPackages(t.Context(), h)
	if err != nil || plans.Artifacts.Sources()[0].Key() != "aliyun" || p.probeCalls() != 1 {
		t.Fatalf("cooldown lost live runner-up: %s, probes=%d err=%v", planKeys(plans.Artifacts), p.probeCalls(), err)
	}
	if !plans.AcceptRanges["tencent"] {
		t.Fatal("cooldown erased the live probe's Range capability")
	}
	now = now.Add(14 * time.Minute)
	plans, err = r.CachedPackages(t.Context(), h)
	if err != nil || len(plans.AcceptRanges) != 0 || plans.Artifacts.Sources()[0].Key() != "pypi" {
		t.Fatalf("expired measurements displaced history: %s, err=%v", planKeys(plans.Artifacts), err)
	}
}

func TestRanker_ExplicitFirstSourceHasOwnCache(t *testing.T) {
	for _, kind := range []Kind{KindGit, KindUV, KindPython} {
		t.Run(kind.String(), func(t *testing.T) {
			base := mustOnlinePlan(t, kind).Sources()
			first, fast := base[0].Key(), base[1].Key()
			p := &fakeRankerProber{speeds: map[string]int64{first: 1, fast: 100}}
			r, err := NewRanker(mustDefaultCatalog(t), withRankerSourceProber(p))
			if err != nil {
				t.Fatal(err)
			}
			r.SetTarget(kind, ProbeTarget{Kind: kind, Path: "artifact"})
			unpinned := rankerTestPolicy(t, PolicySpec{})
			pinned := rankerTestPolicy(t, PolicySpec{Preferred: map[Kind]string{kind: first}})
			for i, policy := range []Policy{unpinned, pinned, unpinned, pinned} {
				want := []string{fast, first}[i%2]
				got, err := r.Plan(t.Context(), policy, kind)
				if err != nil || got.Sources()[0].Key() != want {
					t.Fatalf("call %d got %s, %v, want %s first", i, planKeys(got), err, want)
				}
			}
			if p.probeCalls() != 2 {
				t.Fatalf("probed %d times, want one per policy", p.probeCalls())
			}
		})
	}
}

func TestRanker_PackagePinSurvivesCache(t *testing.T) {
	p := &fakeRankerProber{speeds: map[string]int64{"pypi": 10000, "tencent": 800000}}
	r, err := NewRanker(mustDefaultCatalog(t), withRankerSourceProber(p))
	if err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"", "pypi", ""} {
		spec := PolicySpec{}
		want := "tencent"
		if key != "" {
			spec.Preferred = map[Kind]string{KindPackageIndex: key}
			want = key
		}
		plans, err := r.ProbePackages(t.Context(), PackageHistory{Policy: rankerTestPolicy(t, spec)}, "a/demo.whl")
		if err != nil || plans.Artifacts.Sources()[0].Key() != want {
			t.Fatalf("pin %q: got %s, %v, want first %s", key, planKeys(plans.Artifacts), err, want)
		}
	}
	if p.probeCalls() != 2 {
		t.Fatalf("probed %d times, want one per policy", p.probeCalls())
	}
}

func TestRanker_PackagePlans(t *testing.T) {
	h := testPackageHistory(t)
	p := &fakeRankerProber{speeds: map[string]int64{"pypi": 100000, "tencent": 3000000}}
	r, err := NewRanker(mustDefaultCatalog(t), withRankerSourceProber(p))
	if err != nil {
		t.Fatal(err)
	}
	plans, err := r.ProbePackages(t.Context(), h, "")
	if err != nil {
		t.Fatal(err)
	}
	if p.probeCalls() != 1 || p.targets[0].WindowBytes != 256<<10 || !validProbePath(p.targets[0].Path) || !strings.HasSuffix(p.targets[0].Path, ".whl") {
		t.Fatalf("no-lock probe target = %+v", p.targets)
	}
	if plans.Artifacts.Sources()[0].Key() != "tencent" || plans.Metadata.Sources()[0].Key() != "pypi" || h.Snapshot(t.Context()).Sources["tencent"].BytesPerSecond != 3000000 {
		t.Fatalf("unexpected orders: %s / %s, state=%v", planKeys(plans.Metadata), planKeys(plans.Artifacts), plans.State)
	}
}

// TestRanker_PlanFuncRanksAndCaches 锁定 Ranker：首次调用探测并按吞吐排序（官方源可赢），
// 报告回调按源逐个触发，第二次调用命中缓存不再探测。
func TestRanker_PlanFuncRanksAndCaches(t *testing.T) {
	t.Parallel()

	prober := &fakeRankerProber{speeds: map[string]int64{
		"agentsmirror": 200_000, "gh-proxy": 3_000_000, "cdn-gh-proxy": 900_000, "edgeone-gh-proxy": 50_000, "github": 8_000_000,
	}}
	var mu sync.Mutex
	reports := make([]string, 0, 5)
	ranker, err := NewRanker(rankerTestCatalog(t),
		withRankerSourceProber(prober),
		WithRankerReport(func(kind Kind, result ProbeResult, completed, total int) error {
			mu.Lock()
			defer mu.Unlock()
			if kind != KindUV || total != 5 || completed != len(reports)+1 {
				t.Errorf("report kind=%s completed=%d total=%d", kind, completed, total)
			}
			reports = append(reports, result.Source.Key())
			return nil
		}),
	)
	if err != nil {
		t.Fatalf("NewRanker() error = %v", err)
	}
	target := ProbeTarget{Kind: KindUV, Path: "0.12.3/uv-x86_64-pc-windows-msvc.zip", WindowBytes: DefaultProbeWindowBytes}
	ranker.SetTarget(KindUV, target)
	policy := rankerTestPolicy(t, PolicySpec{})

	plan, err := ranker.PlanFunc()(context.Background(), policy, KindUV)
	if err != nil {
		t.Fatalf("PlanFunc() error = %v", err)
	}
	if got := planKeys(plan); got != "github,gh-proxy,cdn-gh-proxy,agentsmirror,edgeone-gh-proxy" {
		t.Fatalf("ranked order = %s", got)
	}
	if len(reports) != 5 || prober.probeCalls() != 1 || prober.targets[0] != target {
		t.Fatalf("reports = %v, probes = %d, targets = %+v", reports, prober.probeCalls(), prober.targets)
	}
	results := ranker.Results(KindUV, policy)
	if len(results) != 5 || results[0].Source.Key() != "github" || results[0].BytesPerSecond != 8_000_000 {
		t.Fatalf("Results() = %+v, want github first", results)
	}

	again, err := ranker.PlanFunc()(context.Background(), policy, KindUV)
	if err != nil {
		t.Fatalf("second PlanFunc() error = %v", err)
	}
	if again.Seal() != plan.Seal() || prober.probeCalls() != 1 {
		t.Fatalf("second call re-probed: probes = %d", prober.probeCalls())
	}
}

// TestRanker_WithoutTargetFallsBackToCatalogOrder 锁定没有探针目标的 Kind 按目录顺序返回、不探测。
func TestRanker_WithoutTargetFallsBackToCatalogOrder(t *testing.T) {
	t.Parallel()

	prober := &fakeRankerProber{speeds: map[string]int64{"github": 1}}
	ranker, err := NewRanker(rankerTestCatalog(t), withRankerSourceProber(prober))
	if err != nil {
		t.Fatalf("NewRanker() error = %v", err)
	}
	policy := rankerTestPolicy(t, PolicySpec{})
	plan, err := ranker.PlanFunc()(context.Background(), policy, KindGit)
	if err != nil {
		t.Fatalf("PlanFunc() error = %v", err)
	}
	want, err := BuildPlan(rankerTestCatalog(t), policy, KindGit)
	if err != nil {
		t.Fatalf("BuildPlan() error = %v", err)
	}
	if plan.Seal() != want.Seal() || prober.probeCalls() != 0 {
		t.Fatalf("plan without target = %s (probes %d), want catalog order", planKeys(plan), prober.probeCalls())
	}
	if results := ranker.Results(KindGit, policy); results != nil {
		t.Fatalf("Results() = %+v, want nil without probing", results)
	}
}

// TestRanker_ProbeFailuresNeverFail 锁定探针全部失败或探针器出错时仍返回目录顺序；报告回调错误则上抛。
func TestRanker_ProbeFailuresNeverFail(t *testing.T) {
	t.Parallel()

	policy := rankerTestPolicy(t, PolicySpec{})
	target := ProbeTarget{Kind: KindPython, Path: "20260807/x.tar.gz", WindowBytes: DefaultProbeWindowBytes}
	want, err := BuildPlan(rankerTestCatalog(t), policy, KindPython)
	if err != nil {
		t.Fatalf("BuildPlan() error = %v", err)
	}

	allFailed := &fakeRankerProber{speeds: map[string]int64{}}
	ranker, err := NewRanker(rankerTestCatalog(t), withRankerSourceProber(allFailed))
	if err != nil {
		t.Fatalf("NewRanker() error = %v", err)
	}
	ranker.SetTarget(KindPython, target)
	plan, err := ranker.PlanFunc()(context.Background(), policy, KindPython)
	if err != nil {
		t.Fatalf("PlanFunc() error = %v", err)
	}
	if plan.Seal() != want.Seal() {
		t.Fatalf("plan after total probe failure = %s, want catalog order %s", planKeys(plan), planKeys(want))
	}
	for _, result := range ranker.Results(KindPython, policy) {
		if result.OK {
			t.Fatalf("result %+v OK, want failed", result)
		}
	}

	broken := &fakeRankerProber{err: errors.New("prober exploded")}
	ranker, err = NewRanker(rankerTestCatalog(t), withRankerSourceProber(broken))
	if err != nil {
		t.Fatalf("NewRanker() error = %v", err)
	}
	ranker.SetTarget(KindPython, target)
	plan, err = ranker.PlanFunc()(context.Background(), policy, KindPython)
	if err != nil || plan.Seal() != want.Seal() {
		t.Fatalf("plan after prober error = %s, err = %v, want catalog order", planKeys(plan), err)
	}

	reportErr := errors.New("stdout closed")
	reporting, err := NewRanker(rankerTestCatalog(t),
		withRankerSourceProber(&fakeRankerProber{speeds: map[string]int64{"github": 1}}),
		WithRankerReport(func(Kind, ProbeResult, int, int) error { return reportErr }),
	)
	if err != nil {
		t.Fatalf("NewRanker() error = %v", err)
	}
	reporting.SetTarget(KindPython, target)
	if _, err := reporting.PlanFunc()(context.Background(), policy, KindPython); !errors.Is(err, reportErr) {
		t.Fatalf("PlanFunc() error = %v, want report error", err)
	}
}

// TestRanker_PinnedPreferredStaysFirst 锁定显式首选不被实测结果挪动，离线策略不探测。
func TestRanker_PinnedPreferredStaysFirst(t *testing.T) {
	t.Parallel()

	prober := &fakeRankerProber{speeds: map[string]int64{"cnb": 10, "github": 1_000_000}}
	ranker, err := NewRanker(rankerTestCatalog(t), withRankerSourceProber(prober))
	if err != nil {
		t.Fatalf("NewRanker() error = %v", err)
	}
	ranker.SetTarget(KindGit, ProbeTarget{Kind: KindGit, Path: "info/refs?service=git-upload-pack"})
	pinned := rankerTestPolicy(t, PolicySpec{Preferred: map[Kind]string{KindGit: "cnb"}})
	plan, err := ranker.PlanFunc()(context.Background(), pinned, KindGit)
	if err != nil {
		t.Fatalf("PlanFunc() error = %v", err)
	}
	if got := planKeys(plan); got != "cnb,github" {
		t.Fatalf("pinned order = %s, want cnb,github", got)
	}

	offline, err := NewPolicy(PolicySpec{Offline: true})
	if err != nil {
		t.Fatalf("NewPolicy(offline) error = %v", err)
	}
	offlinePlan, err := ranker.PlanFunc()(context.Background(), offline, KindGit)
	if err != nil || !offlinePlan.Offline() || prober.probeCalls() != 1 {
		t.Fatalf("offline plan = %+v, err = %v, probes = %d; want offline without probing", offlinePlan, err, prober.probeCalls())
	}
}

// TestRanker_WarmProbesRequestedKinds 锁定 Warm 只探测有目标的 Kind，并对同一 Kind 只探一次。
func TestRanker_WarmProbesRequestedKinds(t *testing.T) {
	t.Parallel()

	prober := &fakeRankerProber{speeds: map[string]int64{"github": 1}}
	ranker, err := NewRanker(rankerTestCatalog(t), withRankerSourceProber(prober))
	if err != nil {
		t.Fatalf("NewRanker() error = %v", err)
	}
	ranker.SetTarget(KindUV, ProbeTarget{Kind: KindUV, Path: "0.12.3/uv.zip", WindowBytes: 1024})
	ranker.SetTarget(KindGit, ProbeTarget{Kind: KindGit, Path: "info/refs?service=git-upload-pack"})
	policy := rankerTestPolicy(t, PolicySpec{})
	if err := ranker.Warm(context.Background(), policy, KindUV, KindGit, KindPython); err != nil {
		t.Fatalf("Warm() error = %v", err)
	}
	if prober.probeCalls() != 2 {
		t.Fatalf("probes after Warm = %d, want 2 (python has no target)", prober.probeCalls())
	}
	if err := ranker.Warm(context.Background(), policy, KindUV); err != nil || prober.probeCalls() != 2 {
		t.Fatalf("second Warm re-probed: err = %v, probes = %d", err, prober.probeCalls())
	}

	rankedKinds := make([]Kind, 0, 2)
	rankedErr := errors.New("ranked callback failed")
	observed, err := NewRanker(rankerTestCatalog(t),
		withRankerSourceProber(&fakeRankerProber{speeds: map[string]int64{"github": 1}}),
		WithRankerRanked(func(kind Kind, ranked Plan, results []ProbeResult) error {
			rankedKinds = append(rankedKinds, kind)
			if len(results) != len(ranked.Sources()) {
				t.Errorf("ranked callback results = %d, want %d", len(results), len(ranked.Sources()))
			}
			if kind == KindGit {
				return rankedErr
			}
			return nil
		}),
	)
	if err != nil {
		t.Fatalf("NewRanker() error = %v", err)
	}
	observed.SetTarget(KindUV, ProbeTarget{Kind: KindUV, Path: "0.12.3/uv.zip", WindowBytes: 1024})
	observed.SetTarget(KindGit, ProbeTarget{Kind: KindGit, Path: "info/refs?service=git-upload-pack"})
	if err := observed.Warm(context.Background(), policy, KindUV, KindUV); err != nil || len(rankedKinds) != 1 {
		t.Fatalf("ranked callback: err = %v, kinds = %v, want one uv callback", err, rankedKinds)
	}
	if err := observed.Warm(context.Background(), policy, KindGit); !errors.Is(err, rankedErr) {
		t.Fatalf("ranked callback error = %v, want propagated", err)
	}
	if _, err := NewRanker(nil); err == nil {
		t.Fatal("NewRanker(nil) error = nil, want error")
	}
	if _, err := NewRanker(rankerTestCatalog(t), WithRankerProber(nil)); err == nil {
		t.Fatal("WithRankerProber(nil) error = nil, want error")
	}
}

func TestRanker_RetryFailedPackageProbe(t *testing.T) {
	h := testPackageHistory(t)
	h.Remember(t.Context(), "tencent", "")
	p := &fakeRankerProber{err: errors.New("probe unavailable")}
	r, err := NewRanker(mustDefaultCatalog(t), withRankerSourceProber(p))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.ProbePackages(t.Context(), h, ""); err != nil {
		t.Fatal(err)
	}
	p.err = nil
	plans, err := r.ProbePackages(t.Context(), h, "")
	if err != nil || p.probeCalls() != 2 || plans.Artifacts.Sources()[0].Key() != "tencent" {
		t.Fatalf("calls=%d order=%s err=%v", p.probeCalls(), planKeys(plans.Artifacts), err)
	}
}

func TestRanker_PackageProbePrecedence(t *testing.T) {
	for _, missing := range []bool{true, false} {
		h := testPackageHistory(t)
		now := time.Unix(100, 0)
		h.Clock = func() time.Time { return now }
		catalog := mustDefaultCatalog(t)
		src, _ := catalog.Source(KindPackageIndex, "tencent")
		success := []ProbeResult{{Source: src, OK: true, BytesPerSecond: 8 << 20, AcceptRanges: true}}
		if missing {
			h.RecordProbe(t.Context(), success)
		}
		now = now.Add(time.Minute)
		var reported string
		r, err := NewRanker(catalog, WithRankerCache(NewProbeCache(h.Clock, DefaultProbeCacheTTL)),
			WithRankerProbeFunc(func(_ context.Context, base Plan, _ ProbeTarget, _ func(ProbeResult)) ([]ProbeResult, error) {
				var results []ProbeResult
				for _, s := range base.Sources() {
					p := ProbeResult{Source: s, OK: true, BytesPerSecond: 1 << 20}
					if s == src {
						p = ProbeResult{Source: s, Err: context.DeadlineExceeded}
						if missing {
							p.Err, p.httpStatus = errProbeHTTPStatus, 404
						}
					}
					results = append(results, p)
				}
				return results, nil
			}), WithRankerRanked(func(_ Kind, plan Plan, _ []ProbeResult) error { reported = planKeys(plan); return nil }))
		if err != nil {
			t.Fatal(err)
		}
		check := func(plans PackagePlans, err error) {
			t.Helper()
			if err != nil || plans.Artifacts.Sources()[0] != src || !plans.AcceptRanges[src.Key()] {
				t.Errorf("404=%t: order=%s Range=%v err=%v", missing, planKeys(plans.Artifacts), plans.AcceptRanges, err)
			}
		}
		first, err := r.ProbePackages(t.Context(), h, "first.whl")
		if err != nil {
			t.Fatal(err)
		}
		if missing {
			check(first, err)
			if reported != planKeys(first.Artifacts) || !strings.HasPrefix(reported, "tencent,") {
				t.Errorf("reported %s", reported)
			}
		} else {
			now = now.Add(4 * time.Minute)
			h.RecordProbe(t.Context(), success)
		}
		check(r.CachedPackages(t.Context(), h))
		check(r.ProbePackages(t.Context(), h, "other.whl"))
	}
}
