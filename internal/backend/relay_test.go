package backend

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/AUTO-MAS-Project/AUTO-MAS-Runtime/internal/mirror"
	"github.com/AUTO-MAS-Project/AUTO-MAS-Runtime/internal/relay"
)

// fakeRelaySession 记录监督器交给中继的配置与顺序更新，不监听端口。
type fakeRelaySession struct {
	mu       sync.Mutex // 保护 updates 与 closed
	baseURL  string
	config   relay.Config
	updates  map[relay.Route][]relay.Upstream
	closed   int
	updated  chan struct{}
	closeErr error
}

func (f *fakeRelaySession) BaseURL() string { return f.baseURL }

func (f *fakeRelaySession) SetUpstreams(route relay.Route, upstreams []relay.Upstream) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.updates == nil {
		f.updates = make(map[relay.Route][]relay.Upstream)
	}
	f.updates[route] = append([]relay.Upstream(nil), upstreams...)
	if f.updated != nil {
		close(f.updated)
		f.updated = nil
	}
	return nil
}

func (f *fakeRelaySession) Close() error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.closed++
	return f.closeErr
}

func fakeRelayStarter(session *fakeRelaySession, err error) (RelayStarter, *int) {
	starts := 0
	return func(_ context.Context, cfg relay.Config, _ relay.Deps) (RelaySession, error) {
		starts++
		if err != nil {
			return nil, err
		}
		session.config = cfg
		return session, nil
	}, &starts
}

// TestBackendSupervise_InjectsRelayAsFirstMirror 锁定增补 2 C17 第 8 条：中继起来后两份列表以回环首项开头，
// 三条路由的上游按目录顺序交给中继，监督结束时中继被关闭。
func TestBackendSupervise_InjectsRelayAsFirstMirror(t *testing.T) {
	f := newBackendFixture(t)
	f.uv.checkErr = nil
	f.proc.keepAlive = true
	session := &fakeRelaySession{baseURL: "http://127.0.0.1:39170"}
	starter, starts := fakeRelayStarter(session, nil)
	f.relay = starter

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- f.supervisor().Supervise(ctx, f.request()) }()
	waitFor(t, f.emitter.running)
	cancel()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatalf("Supervise() error = %v, want context.Canceled", err)
	}

	if *starts != 1 || session.closed != 1 {
		t.Fatalf("relay starts = %d, closes = %d, want 1/1", *starts, session.closed)
	}
	infrastructure := f.uv.options.Infrastructure
	if infrastructure.RelayBaseURL != "http://127.0.0.1:39170" {
		t.Fatalf("RelayBaseURL = %q", infrastructure.RelayBaseURL)
	}
	if len(infrastructure.PackageIndexSources) == 0 || infrastructure.PackageIndexSources[0] != "https://pypi.org/simple/" {
		t.Fatalf("package index sources = %v, want catalog order after the relay entry", infrastructure.PackageIndexSources)
	}
	for _, route := range []relay.Route{relay.RoutePackages, relay.RouteSimple, relay.RoutePython} {
		if len(session.config.Upstreams[route]) == 0 {
			t.Errorf("relay config has no upstreams for %s", route)
		}
	}
	if simple := session.config.Upstreams[relay.RouteSimple]; simple[0].RewriteFrom != "https://files.pythonhosted.org/packages/" {
		t.Errorf("simple upstream rewrite = %+v", simple[0])
	}
	if !strings.HasSuffix(session.config.StagingDir, filepath.Join("downloads", "relay")) {
		t.Errorf("relay staging dir = %q", session.config.StagingDir)
	}
}

// superviseRelayConfig 跑一次监督并返回交给中继的配置。
func superviseRelayConfig(t *testing.T, f *backendFixture, request Request) relay.Config {
	t.Helper()
	f.uv.checkErr = nil
	f.proc.keepAlive = true
	session := &fakeRelaySession{baseURL: "http://127.0.0.1:39170"}
	f.relay, _ = fakeRelayStarter(session, nil)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- f.supervisor().Supervise(ctx, request) }()
	waitFor(t, f.emitter.running)
	cancel()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatalf("Supervise() error = %v, want context.Canceled", err)
	}
	return session.config
}

// TestBackendSupervise_RelayReusesClientCache 锁定增补 2 C17 第 10 条：常驻中继允许客户端缓存，
// 并避开受监督后端自己的端口。
func TestBackendSupervise_RelayReusesClientCache(t *testing.T) {
	f := newBackendFixture(t)
	config := superviseRelayConfig(t, f, f.request())
	if !config.ClientCache {
		t.Error("relay ClientCache = false, want true for the supervised relay")
	}
	want := supervisedRelayPorts(f.layout.IdentityKey(), 0)
	if !slices.Equal(config.Ports, want) {
		t.Fatalf("relay ports = %v, want %v", config.Ports, want)
	}

	again := newBackendFixture(t)
	again.layout = f.layout
	request := again.request()
	request.Port = want[0]
	if got := superviseRelayConfig(t, again, request).Ports; len(got) == 0 || slices.Contains(got, want[0]) {
		t.Fatalf("relay ports with backend on %d = %v, want other candidates", want[0], got)
	}
}

func TestSupervisedRelayPorts(t *testing.T) {
	first := supervisedRelayPorts(`d:\auto-mas`, 0)
	if len(first) != 4 {
		t.Fatalf("ports = %v, want 4 candidates", first)
	}
	for _, port := range first {
		if port < 40000 || port > 46999 {
			t.Errorf("port %d is outside 40000-46999", port)
		}
	}
	if again := supervisedRelayPorts(`d:\auto-mas`, 0); !slices.Equal(first, again) {
		t.Errorf("ports for one root changed: %v then %v", first, again)
	}
	if other := supervisedRelayPorts(`d:\auto-mas-dev`, 0); slices.Equal(first, other) {
		t.Errorf("two roots share ports %v", first)
	}
}

// TestBackendSupervise_RelayStartFailureUsesPlainLists 锁定中继起不来时按今天的直连列表注入且监督照常。
func TestBackendSupervise_RelayStartFailureUsesPlainLists(t *testing.T) {
	f := newBackendFixture(t)
	f.uv.checkErr = nil
	f.proc.keepAlive = true
	starter, starts := fakeRelayStarter(nil, errors.New("bind failed"))
	f.relay = starter

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- f.supervisor().Supervise(ctx, f.request()) }()
	waitFor(t, f.emitter.running)
	cancel()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatalf("Supervise() error = %v, want context.Canceled", err)
	}
	if *starts != 1 {
		t.Fatalf("relay starts = %d, want 1", *starts)
	}
	if got := f.uv.options.Infrastructure.RelayBaseURL; got != "" {
		t.Fatalf("RelayBaseURL = %q, want empty without a relay", got)
	}
	if got := f.uv.options.Infrastructure.PackageIndexSources[0]; got != "https://pypi.org/simple/" {
		t.Fatalf("first package index source = %q, want plain catalog order", got)
	}
}

func TestBackendSupervise_AsyncArtifactProbe(t *testing.T) {
	f := newBackendFixture(t)
	f.mirrorPolicy = testMirrorPolicy(t, mirror.PolicySpec{})
	f.proc.keepAlive = true
	writeBackendTestLock(t, f)
	history := mirror.PackageHistory{Layout: f.layout, Policy: f.mirrorPolicy, Clock: func() time.Time { return time.Unix(0, 0) }}
	history.Remember(t.Context(), "tsinghua", "")
	updated := make(chan struct{})
	session := &fakeRelaySession{baseURL: "http://127.0.0.1:41170", updated: updated}
	f.relay, _ = fakeRelayStarter(session, nil)
	entered, release := make(chan struct{}), make(chan struct{})
	catalog, err := mirror.DefaultCatalog()
	if err != nil {
		t.Fatal(err)
	}
	// 上次只测过一个源，不能使其他源跳过本次后台探测。
	src, _ := catalog.Source(mirror.KindPackageIndex, "tsinghua")
	history.RecordProbe(t.Context(), []mirror.ProbeResult{{Source: src, OK: true, BytesPerSecond: 1 << 20, AcceptRanges: true}})
	history.Clock = func() time.Time { return time.Unix(1, 0) }
	var target mirror.ProbeTarget
	only := testMirrorPolicy(t, mirror.PolicySpec{MirrorOnly: true})
	cache := mirror.NewProbeCache(history.Clock, mirror.DefaultProbeCacheTTL)
	f.ranker, err = mirror.NewRanker(catalog, mirror.WithRankerCache(cache), mirror.WithRankerProbeFunc(func(ctx context.Context, base mirror.Plan, probe mirror.ProbeTarget, _ func(mirror.ProbeResult)) ([]mirror.ProbeResult, error) {
		if probe.Kind != mirror.KindPackageIndex {
			t.Errorf("supervision unexpectedly waited on %s probe", probe.Kind)
			return nil, nil
		}
		if probe.Path == "other.whl" {
			return nil, nil
		}
		target = probe
		close(entered)
		select {
		case <-release:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
		var results []mirror.ProbeResult
		for _, source := range base.Sources() {
			rate := int64(512 << 10)
			if source.Key() == "aliyun" {
				rate = 8 << 20
			}
			results = append(results, mirror.ProbeResult{Source: source, OK: true, BytesPerSecond: rate, AcceptRanges: true})
		}
		return results, nil
	}), mirror.WithRankerRanked(func(_ mirror.Kind, plan mirror.Plan, _ []mirror.ProbeResult) error {
		// 在监督器更新中继前插入另一轮探测。原顺序和 Range 能力仍应成对交付。
		if len(plan.Sources()) == 6 {
			_, err := f.ranker.ProbePackages(t.Context(), mirror.PackageHistory{Policy: only}, "other.whl")
			return err
		}
		return nil
	}))
	if err != nil {
		t.Fatal(err)
	}
	// 共享测速器可能在安装阶段登记了 Python，监督启动不得同步等待。
	f.ranker.SetTarget(mirror.KindPython, mirror.ProbeTarget{Kind: mirror.KindPython, Path: "python.tar.gz"})
	supervisor := f.supervisor()
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- supervisor.Supervise(ctx, f.request()) }()
	defer func() {
		cancel()
		select {
		case err := <-done:
			if !errors.Is(err, context.Canceled) {
				t.Errorf("supervision returned %v", err)
			}
		case <-time.After(5 * time.Second):
			t.Error("supervision did not stop")
		}
	}()
	waitFor(t, entered)
	waitFor(t, f.emitter.running)
	if target.Kind != mirror.KindPackageIndex || target.Path != "38/fc/certifi-2025.1.31-py3-none-any.whl" || target.WindowBytes != 256<<10 {
		t.Fatalf("probe target = %+v", target)
	}
	infrastructure := f.uv.options.Infrastructure
	simple, packages := session.config.Upstreams[relay.RouteSimple], session.config.Upstreams[relay.RoutePackages]
	if len(simple) != 6 || simple[0].Key != "pypi" || len(packages) != 6 || packages[0].Key != "tsinghua" || !packages[0].AcceptRange || !session.config.ClientCache {
		t.Fatalf("initial routes=%+v", session.config.Upstreams)
	}
	if infrastructure.RelayBaseURL != session.baseURL || len(infrastructure.PackageIndexSources) != len(simple) {
		t.Fatalf("spawn infrastructure=%+v", infrastructure)
	}
	for i, s := range simple {
		if infrastructure.PackageIndexSources[i] != s.Base || !strings.HasPrefix(s.Base, "https://") || s.AcceptRange {
			t.Fatalf("index %d = %+v, environment=%v", i, s, infrastructure.PackageIndexSources)
		}
	}
	close(release)
	waitFor(t, updated)
	session.mu.Lock()
	defer session.mu.Unlock()
	ranked := session.updates[relay.RoutePackages]
	if len(session.updates) != 1 || len(ranked) != 6 || ranked[0].Key != "aliyun" || !ranked[0].AcceptRange {
		t.Fatalf("unexpected background changes: %+v", session.updates)
	}
	if got := history.Snapshot(t.Context()).Sources["aliyun"].BytesPerSecond; got != 8<<20 {
		t.Fatalf("probe summary = %d", got)
	}
}

func TestBackendSupervise_CancelsArtifactProbeOnClose(t *testing.T) {
	f := newBackendFixture(t)
	// 保留零值策略，后台探测与直连列表都应采用相同的默认值。
	session := &fakeRelaySession{baseURL: "http://127.0.0.1:41444"}
	start, _ := fakeRelayStarter(session, nil)
	want := time.Unix(500, 0)
	f.relay = func(ctx context.Context, cfg relay.Config, deps relay.Deps) (RelaySession, error) {
		if deps.Clock == nil || !deps.Clock().Equal(want) || !cfg.PackageHistory.Clock().Equal(want) {
			t.Error("supervised relay clocks differ from ranker")
		}
		return start(ctx, cfg, deps)
	}
	entered, exited := make(chan struct{}), make(chan struct{})
	catalog, err := mirror.DefaultCatalog()
	if err != nil {
		t.Fatal(err)
	}
	f.ranker, err = mirror.NewRanker(catalog, mirror.WithRankerCache(mirror.NewProbeCache(func() time.Time { return want }, mirror.DefaultProbeCacheTTL)), mirror.WithRankerProbeFunc(func(ctx context.Context, _ mirror.Plan, target mirror.ProbeTarget, _ func(mirror.ProbeResult)) ([]mirror.ProbeResult, error) {
		defer close(exited)
		if target != mirror.PackageProbeTarget("") {
			t.Errorf("no-lock target=%+v", target)
		}
		close(entered)
		<-ctx.Done()
		return nil, ctx.Err()
	}))
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	r, _, err := f.supervisor().startSupervisedRelay(ctx, 0, nil)
	if err != nil || r == nil {
		t.Fatalf("start: %v", err)
	}
	waitFor(t, entered)
	done := make(chan error, 1)
	go func() { done <- r.close() }()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("close did not cancel probe")
	}
	select {
	case <-exited:
	default:
		t.Fatal("close did not join probe")
	}
	if len(session.updates) != 0 || session.closed != 1 {
		t.Fatalf("late updates=%v, closes=%d", session.updates, session.closed)
	}
	if _, err := os.Stat(f.layout.PyPISourceFile()); !os.IsNotExist(err) {
		t.Fatalf("cancelled probe updated history: %v", err)
	}
}

func TestBackendSupervise_OfflineSkipsRelayAndProbe(t *testing.T) {
	f := newBackendFixture(t)
	f.mirrorPolicy = testMirrorPolicy(t, mirror.PolicySpec{Offline: true})
	catalog, err := mirror.DefaultCatalog()
	if err != nil {
		t.Fatal(err)
	}
	f.ranker, err = mirror.NewRanker(catalog, mirror.WithRankerProbeFunc(func(context.Context, mirror.Plan, mirror.ProbeTarget, func(mirror.ProbeResult)) ([]mirror.ProbeResult, error) {
		t.Error("offline probe")
		return nil, nil
	}))
	if err != nil {
		t.Fatal(err)
	}
	f.ranker.SetTarget(mirror.KindPackageIndex, mirror.PackageProbeTarget(""))
	session := &fakeRelaySession{}
	starter, starts := fakeRelayStarter(session, nil)
	f.relay = starter
	r, infra, err := f.supervisor().startSupervisedRelay(t.Context(), 0, nil)
	if err != nil || r != nil || *starts != 0 || infra.RelayBaseURL != "" || len(infra.PackageIndexSources) != 0 || len(infra.PythonSources) != 0 {
		t.Fatalf("relay=%v starts=%d infra=%+v err=%v", r, *starts, infra, err)
	}
	if _, err := os.Stat(f.layout.PyPISourceFile()); !os.IsNotExist(err) {
		t.Fatalf("offline history: %v", err)
	}
}

// TestBackendSupervise_UsesHistoryWithoutProbing 确认近期有效探测只预排制品，不挤走官方索引。
func TestBackendSupervise_UsesHistoryWithoutProbing(t *testing.T) {
	f := newBackendFixture(t)
	f.mirrorPolicy = testMirrorPolicy(t, mirror.PolicySpec{})
	f.uv.checkErr = nil
	f.proc.keepAlive = true
	history := mirror.PackageHistory{Layout: f.layout, Clock: func() time.Time { return time.Unix(1, 0) }}
	history.Remember(t.Context(), "tsinghua", "")
	session := &fakeRelaySession{baseURL: "http://127.0.0.1:39170"}
	starter, _ := fakeRelayStarter(session, nil)
	f.relay = starter
	catalog, err := mirror.DefaultCatalog()
	if err != nil {
		t.Fatalf("DefaultCatalog() error = %v", err)
	}
	var probes []mirror.ProbeResult
	for _, src := range catalog.Sources(mirror.KindPackageIndex) {
		// 已测过整组，单个镜像暂时超时，不应触发整组重测或丢失其他源的能力。
		if src.Key() == "ustc" {
			probes = append(probes, mirror.ProbeResult{Source: src, Err: context.DeadlineExceeded})
			continue
		}
		rate := int64(1 << 20)
		if src.Key() == "tsinghua" {
			rate = 2 << 20
		}
		probes = append(probes, mirror.ProbeResult{Source: src, OK: true, BytesPerSecond: rate, TTFB: time.Millisecond, AcceptRanges: src.Key() == "tsinghua"})
	}
	history.RecordProbe(t.Context(), probes)
	ranker, err := mirror.NewRanker(catalog, mirror.WithRankerCache(mirror.NewProbeCache(history.Clock, mirror.DefaultProbeCacheTTL)), mirror.WithRankerProbeFunc(func(context.Context, mirror.Plan, mirror.ProbeTarget, func(mirror.ProbeResult)) ([]mirror.ProbeResult, error) {
		t.Error("unexpected background probe")
		return nil, nil
	}))
	if err != nil {
		t.Fatalf("NewRanker() error = %v", err)
	}
	f.ranker = ranker
	writeBackendTestLock(t, f)

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- f.supervisor().Supervise(ctx, f.request()) }()
	waitFor(t, f.emitter.running)
	cancel()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatalf("Supervise() error = %v, want context.Canceled", err)
	}
	session.mu.Lock()
	defer session.mu.Unlock()
	if got := f.uv.options.Infrastructure.PackageIndexSources[0]; got != "https://pypi.org/simple/" {
		t.Fatalf("first index = %q", got)
	}
	if packages := session.config.Upstreams[relay.RoutePackages]; len(packages) != 6 || packages[0].Key != "tsinghua" || !packages[0].AcceptRange || packages[1].AcceptRange || len(session.updates) != 0 {
		t.Fatalf("fresh snapshot not used: %+v, updates=%v", packages, session.updates)
	}
	if h := session.config.PackageHistory; h == nil || h.Snapshot(t.Context()).LastSuccessfulSource != "tsinghua" {
		t.Fatal("missing shared relay history")
	}
	if session.closed != 1 {
		t.Fatalf("relay closes = %d, want 1", session.closed)
	}
}

// writeBackendTestLock 在受管仓库放一份最小锁，让后台测速有包索引探针目标。
func writeBackendTestLock(t *testing.T, f *backendFixture) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(f.layout.UVLockFile()), 0o700); err != nil {
		t.Fatalf("MkdirAll(repo) error = %v", err)
	}
	if err := os.WriteFile(f.layout.UVLockFile(), []byte(backendTestLock), 0o600); err != nil {
		t.Fatalf("WriteFile(uv.lock) error = %v", err)
	}
}

const backendTestLock = `version = 1
revision = 3
requires-python = "==3.12.*"

[[package]]
name = "auto-mas"
version = "0.0.1"
source = { virtual = "." }
dependencies = [
    { name = "certifi" },
]

[[package]]
name = "certifi"
version = "2025.1.31"
source = { registry = "https://pypi.org/simple" }
wheels = [
    { url = "https://files.pythonhosted.org/packages/38/fc/certifi-2025.1.31-py3-none-any.whl", hash = "sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", size = 166393 },
]
`

// TestBackendSupervise_RelayDiagnosticsReachLogger 锁定中继诊断不再丢失：中继起不来的原因先进缓冲，
// 后端 Logger 建立后冲刷成 relay 流记录。
func TestBackendSupervise_RelayDiagnosticsReachLogger(t *testing.T) {
	f := newBackendFixture(t)
	f.uv.checkErr = nil
	f.proc.keepAlive = true
	starter, _ := fakeRelayStarter(nil, errors.New("bind: address in use"))
	f.relay = starter

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- f.supervisor().Supervise(ctx, f.request()) }()
	waitFor(t, f.emitter.running)
	cancel()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatalf("Supervise() error = %v, want context.Canceled", err)
	}
	f.logger.mu.Lock()
	defer f.logger.mu.Unlock()
	for _, record := range f.logger.records {
		if record.Stream == "relay" && strings.Contains(record.Fragment, "bind: address in use") {
			return
		}
	}
	t.Fatalf("relay start failure never reached the backend logger; records = %+v", f.logger.records)
}
