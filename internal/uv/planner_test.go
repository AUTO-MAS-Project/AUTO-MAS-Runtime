package uv

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"testing/synctest"
	"time"

	"github.com/AUTO-MAS-Project/AUTO-MAS-Runtime/internal/mirror"
	"github.com/AUTO-MAS-Project/AUTO-MAS-Runtime/internal/protocol"
)

// singleSourcePlan 返回只含指定 key 的 Plan，用来证明消费方拿的是注入顺序而不是目录顺序。
func singleSourcePlan(t *testing.T, kind mirror.Kind, key string) mirror.Plan {
	t.Helper()
	catalog, err := mirror.DefaultCatalog()
	if err != nil {
		t.Fatalf("DefaultCatalog() error = %v", err)
	}
	source, ok := catalog.Source(kind, key)
	if !ok {
		t.Fatalf("source %s/%s missing", kind, key)
	}
	only, err := mirror.NewCatalog(append(otherKindSources(t, catalog, kind), source))
	if err != nil {
		t.Fatalf("NewCatalog() error = %v", err)
	}
	policy, err := mirror.NewPolicy(mirror.PolicySpec{Preferred: map[mirror.Kind]string{}})
	if err != nil {
		t.Fatalf("NewPolicy() error = %v", err)
	}
	plan, err := mirror.BuildPlan(only, policy, kind)
	if err != nil {
		t.Fatalf("BuildPlan() error = %v", err)
	}
	return plan
}

// otherKindSources 补齐其它 Kind 的源，使单源目录仍能通过 Catalog 校验（每个 Kind 至少一个官方源）。
func otherKindSources(t *testing.T, catalog *mirror.Catalog, except mirror.Kind) []mirror.Source {
	t.Helper()
	sources := make([]mirror.Source, 0, 8)
	for _, kind := range mirror.AllKinds() {
		if kind == except {
			continue
		}
		sources = append(sources, catalog.Sources(kind)...)
	}
	return sources
}

// TestBootstrap_UsesInjectedPlanner 锁定 uv 下载按注入的 PlanFunc 取顺序，注入失败即 bootstrap 失败。
func TestBootstrap_UsesInjectedPlanner(t *testing.T) {
	layout := newUVTestLayout(t)
	artifact := testArtifact("planned archive")
	downloader := &fakeDownloader{payload: []byte("planned archive")}
	checker := &fakeVersionChecker{}
	var seenKinds []mirror.Kind
	planner := mirror.PlanFunc(func(_ context.Context, _ mirror.Policy, kind mirror.Kind) (mirror.Plan, error) {
		seenKinds = append(seenKinds, kind)
		return singleSourcePlan(t, kind, "github"), nil
	})
	bootstrapper, err := NewBootstrapper(layout,
		WithArtifact(artifact),
		WithDownloader(func() *fakeDownloader {
			downloader.path = mustDownloadPath(t, layout, artifact.Name)
			return downloader
		}()),
		WithVersionChecker(checker),
		WithArchiveExtractor(&fakeExtractor{}),
		WithPublisher(&fakePublisher{}),
		WithBootstrapPlanner(planner),
	)
	if err != nil {
		t.Fatalf("NewBootstrapper() error = %v", err)
	}
	if _, err := bootstrapper.Ensure(t.Context(), testOperationID, testMirrorPolicy(t)); err != nil {
		t.Fatalf("Ensure() error = %v", err)
	}
	if len(seenKinds) != 1 || seenKinds[0] != mirror.KindUV {
		t.Fatalf("planner kinds = %v, want [uv]", seenKinds)
	}
	if downloader.request.URL == "" || !containsSubstring(downloader.request.URL, "github.com/astral-sh/uv") {
		t.Fatalf("download url = %q, want the injected github source", downloader.request.URL)
	}

	failing := mirror.PlanFunc(func(context.Context, mirror.Policy, mirror.Kind) (mirror.Plan, error) {
		return mirror.Plan{}, errors.New("planner exploded")
	})
	broken, err := NewBootstrapper(newUVTestLayout(t),
		WithArtifact(artifact),
		WithDownloader(&fakeDownloader{}),
		WithVersionChecker(&fakeVersionChecker{}),
		WithBootstrapPlanner(failing),
	)
	if err != nil {
		t.Fatalf("NewBootstrapper() error = %v", err)
	}
	if _, err := broken.Ensure(t.Context(), testOperationID, testMirrorPolicy(t)); err == nil {
		t.Fatal("Ensure() with failing planner error = nil, want error")
	}
	if _, err := NewBootstrapper(layout, WithBootstrapPlanner(nil)); err == nil {
		t.Fatal("NewBootstrapper(WithBootstrapPlanner(nil)) error = nil, want error")
	}
}

// TestDependencies_UsesInjectedPlanner 锁定依赖同步按注入顺序：只给官方源时直接走原锁 --locked。
func TestDependencies_UsesInjectedPlanner(t *testing.T) {
	fixture := newMirrorSyncFixture(t)
	planner := mirror.PlanFunc(func(_ context.Context, _ mirror.Policy, kind mirror.Kind) (mirror.Plan, error) {
		return singleSourcePlan(t, kind, "pypi"), nil
	})
	service, err := NewDependenciesService(
		fixture.layout,
		fixture.runner,
		&fakeTreeRemover{},
		WithDependenciesStagingRemover(managedTreeRemover{layout: fixture.layout}),
		WithDependenciesPlanner(planner),
	)
	if err != nil {
		t.Fatalf("NewDependenciesService() error = %v", err)
	}
	fixture.service = service
	result, err := service.Sync(t.Context(), fixture.request(t, mirror.PolicySpec{}))
	if err != nil {
		t.Fatalf("Sync() error = %v", err)
	}
	if result.Source != "pypi" || result.LockRewritten || result.AttemptCount != 1 {
		t.Fatalf("result = %+v, want a single official attempt", result)
	}
	if _, err := NewDependenciesService(fixture.layout, fixture.runner, &fakeTreeRemover{}, WithDependenciesPlanner(nil)); err == nil {
		t.Fatal("WithDependenciesPlanner(nil) error = nil, want error")
	}
}

// TestPython_UsesInjectedPlanner 锁定 Python 安装的镜像顺序来自注入的 PlanFunc。
func TestPython_UsesInjectedPlanner(t *testing.T) {
	t.Parallel()

	layout := newUVTestLayout(t)
	projectDir := t.TempDir()
	runner := &fakePythonRunner{
		listOutput:     `[{"version":"3.12.10"}]`,
		findOutput:     "C:/runtime/python/3.12.10/python.exe",
		installResults: []fakeRunnerResponse{{result: UVResult{ExitCode: 0}}},
	}
	planner := mirror.PlanFunc(func(_ context.Context, _ mirror.Policy, kind mirror.Kind) (mirror.Plan, error) {
		return singleSourcePlan(t, kind, "github"), nil
	})
	service, err := NewPythonService(layout, runner, WithPythonPlanner(planner))
	if err != nil {
		t.Fatalf("NewPythonService() error = %v", err)
	}
	writePythonProject(t, projectDir, "3.12.10", "[project]\nname = \"auto-mas\"\nrequires-python = \">=3.12,<3.13\"\n")
	if _, err := service.Prepare(t.Context(), PythonRequest{ProjectDir: projectDir, MirrorPolicy: testMirrorPolicy(t)}); err != nil {
		t.Fatalf("Prepare() error = %v", err)
	}
	var installEnv string
	for _, call := range runner.calls {
		if call.args[1] == "install" {
			installEnv = call.options.Environment[uvPythonInstallMirrorEnv]
		}
	}
	if !containsSubstring(installEnv, "github.com/astral-sh/python-build-standalone") {
		t.Fatalf("install mirror = %q, want the injected github source", installEnv)
	}
	if _, err := NewPythonService(layout, runner, WithPythonPlanner(nil)); err == nil {
		t.Fatal("WithPythonPlanner(nil) error = nil, want error")
	}
}

func containsSubstring(value, substring string) bool {
	return len(substring) > 0 && len(value) >= len(substring) && (func() bool {
		for index := 0; index+len(substring) <= len(value); index++ {
			if value[index:index+len(substring)] == substring {
				return true
			}
		}
		return false
	})()
}

func TestPlanner_DefaultsOnlyOmittedPolicy(t *testing.T) {
	catalog := mustDefaultCatalog(t)
	only, err := mirror.NewPolicy(mirror.PolicySpec{MirrorOnly: true})
	if err != nil {
		t.Fatal(err)
	}
	failed := errors.New("planner failed")
	calls := 0
	plan := func(_ context.Context, policy mirror.Policy, kind mirror.Kind) (mirror.Plan, error) {
		calls++
		if policy.MirrorOnly() {
			return mirror.Plan{}, failed
		}
		return mirror.BuildPlan(catalog, policy, kind)
	}
	deps := &DependenciesService{plan: plan}
	network := &networkExecutor{plan: plan}
	for _, run := range []func(mirror.Policy) (mirror.Plan, error){
		func(p mirror.Policy) (mirror.Plan, error) { return deps.buildPackageIndexPlan(t.Context(), p) },
		func(p mirror.Policy) (mirror.Plan, error) {
			return network.buildPlan(t.Context(), p, mirror.KindPython)
		},
	} {
		calls = 0
		if _, err := run(mirror.Policy{}); err != nil || calls != 1 {
			t.Errorf("omitted policy needs one call, got %d, %v", calls, err)
		}
		calls = 0
		if _, err := run(only); !errors.Is(err, failed) || calls != 1 {
			t.Errorf("planner failure retried with a weaker policy: %d calls, %v", calls, err)
		}
	}
}

func TestProductionEnvironment_CandidateOnlyPlansMetadata(t *testing.T) {
	layout := newUVTestLayout(t)
	ranker, err := mirror.NewRanker(mustDefaultCatalog(t), mirror.WithRankerProbeFunc(func(context.Context, mirror.Plan, mirror.ProbeTarget, func(mirror.ProbeResult)) ([]mirror.ProbeResult, error) {
		t.Error("candidate solve triggered an artifact probe")
		return nil, nil
	}))
	if err != nil {
		t.Fatal(err)
	}
	// 即使旧调用方尝试登记制品目标，索引规划也不能触发测速。
	ranker.SetTarget(mirror.KindPackageIndex, mirror.PackageProbeTarget("packages/test.whl"))
	env, err := NewProductionEnvironment(layout, WithProductionRanker(ranker))
	if err != nil {
		t.Fatal(err)
	}
	service, err := env.candidateService()
	if err != nil {
		t.Fatal(err)
	}
	policy, err := mirror.NewPolicy(mirror.PolicySpec{MirrorOnly: true, Preferred: map[mirror.Kind]string{mirror.KindPackageIndex: "tencent"}})
	if err != nil {
		t.Fatal(err)
	}
	h := mirror.PackageHistory{Layout: layout, Policy: policy}
	h.RecordFailure(t.Context(), "tencent", "", "timeout")
	sources, offline, err := service.resolveSources(t.Context(), SolverInput{}, policy, "")
	if err != nil || offline || len(sources) != 5 || sources[0].Key != "tencent" {
		t.Fatalf("sources=%+v, offline=%v, err=%v", sources, offline, err)
	}
	for _, s := range sources {
		if s.Key == "pypi" {
			t.Fatal("mirror-only returned pypi")
		}
	}
	input := SolverInput{Sources: []SolverSource{{Key: "first", SimpleURL: "https://first.example/simple"}, {Key: "tencent", SimpleURL: "https://second.example/simple"}}}
	var rejected *Error
	if _, _, err := service.resolveSources(t.Context(), input, policy, protocol.StageCandidateSolve); !errors.As(err, &rejected) || rejected.Code() != protocol.CodeInvalidArgument {
		t.Fatalf("custom URL with matching key satisfied the pin: %v", err)
	}
	input.Sources = append(input.Sources,
		SolverSource{Key: "official", SimpleURL: "https://pypi.org/simple/"},
		SolverSource{Key: "alias", SimpleURL: "https://mirrors.cloud.tencent.com/pypi/simple"},
	)
	before := input.Digest()
	sources, _, err = service.resolveSources(t.Context(), input, policy, protocol.StageCandidateSolve)
	if err != nil || len(sources) != 3 || sources[0] != input.Sources[3] || sources[1] != input.Sources[0] || sources[2] != input.Sources[1] || before != input.Digest() {
		t.Fatalf("explicit pin did not preserve other sources and input: %+v, %v", sources, err)
	}
}

func TestCandidateService_SourceOptions(t *testing.T) {
	runner := &fakeDependenciesRunner{}
	svc := &CandidateService{runner: runner, layout: newUVTestLayout(t), plan: mirror.CatalogPlanFunc(mustDefaultCatalog(t)),
		clock: func() time.Time { return time.Unix(1, 0) }}
	opts := RunOptions{Environment: map[string]string{"UV_CACHE_DIR": "isolated", uvHTTPTimeoutEnv: "60"}}
	if _, err := svc.runSourceLock(t.Context(), SolverSource{}, false, []string{"lock"}, opts); err != nil {
		t.Fatal(err)
	}
	got := runner.calls[0].options.Environment
	if got["UV_CACHE_DIR"] != "isolated" || got[uvHTTPTimeoutEnv] != solveUVHTTPTimeoutSeconds || opts.Environment[uvHTTPTimeoutEnv] != "60" {
		t.Errorf("environment lost or mutated: got %v, input %v", got, opts.Environment)
	}
	h := mirror.PackageHistory{Layout: svc.layout, Clock: svc.clock}
	h.RecordFailure(t.Context(), "pypi", "", "timeout")
	sources, _, err := svc.resolveSources(t.Context(), SolverInput{}, mirror.Policy{}, protocol.StageCandidateSolve)
	if err != nil || len(sources) == 0 || sources[len(sources)-1].Key != "pypi" {
		t.Errorf("injected clock ignored for source cooldown: %v, %v", sources, err)
	}
}

func TestCandidateService_ExplicitSourcesRespectMirrorOnly(t *testing.T) {
	service := &CandidateService{plan: func(context.Context, mirror.Policy, mirror.Kind) (mirror.Plan, error) {
		t.Fatal("explicit sources must not probe or supplement the input list")
		return mirror.Plan{}, nil
	}}
	input := SolverInput{Sources: []SolverSource{
		{Key: "pypi", SimpleURL: "https://pypi.org/simple/"},
		{Key: "a", SimpleURL: "https://a.example/simple"},
		{Key: "renamed", SimpleURL: "https://PYPI.ORG:443/simple"},
		{Key: "b", SimpleURL: "https://pypi.org.example/simple"},
	}}
	only, err := mirror.NewPolicy(mirror.PolicySpec{MirrorOnly: true})
	if err != nil {
		t.Fatal(err)
	}
	before := input.Digest()
	got, _, err := service.resolveSources(t.Context(), input, only, protocol.StageCandidateSolve)
	if err != nil || len(got) != 2 || got[0] != input.Sources[1] || got[1] != input.Sources[3] || before != input.Digest() {
		t.Errorf("mirror-only explicit order: got %+v, %v, want a then b with input unchanged", got, err)
	}
	var rejected *Error
	_, _, err = service.resolveSources(t.Context(), SolverInput{Sources: input.Sources[:1]}, only, protocol.StageCandidateSolve)
	if !errors.As(err, &rejected) || rejected.Code() != protocol.CodeInvalidArgument {
		t.Errorf("official only: got %v, want INVALID_ARGUMENT", err)
	}
	invalid, err := mirror.NewPolicy(mirror.PolicySpec{MirrorOnly: true, Preferred: map[mirror.Kind]string{mirror.KindPackageIndex: "pypi"}})
	if err != nil {
		t.Fatal(err)
	}
	_, _, err = service.resolveSources(t.Context(), input, invalid, protocol.StageCandidateSolve)
	if !errors.As(err, &rejected) || rejected.Code() != protocol.CodeInvalidArgument {
		t.Errorf("conflicting explicit pin: got %v, want INVALID_ARGUMENT", err)
	}
	got, _, err = service.resolveSources(t.Context(), input, mirror.Policy{}, protocol.StageCandidateSolve)
	if err != nil || len(got) != 4 || got[0] != input.Sources[0] {
		t.Fatalf("plain explicit sources changed: %+v, %v", got, err)
	}
}

// TestProductionEnvironment_PlannerOptionValidation 锁定生产适配器只接受非空 planner，且不传时构造照旧。
func TestProductionEnvironment_PlannerOptionValidation(t *testing.T) {
	t.Parallel()

	layout := newUVTestLayout(t)
	if _, err := NewProductionEnvironment(layout); err != nil {
		t.Fatalf("NewProductionEnvironment() error = %v", err)
	}
	planner := mirror.CatalogPlanFunc(mustDefaultCatalog(t))
	environment, err := NewProductionEnvironment(layout, WithProductionPlanner(planner))
	if err != nil {
		t.Fatalf("NewProductionEnvironment(planner) error = %v", err)
	}
	if environment.plan == nil || environment.bootstrap.plan == nil {
		t.Fatal("planner was not propagated to the production environment and bootstrapper")
	}
	if _, err := NewProductionEnvironment(layout, WithProductionPlanner(nil)); err == nil {
		t.Fatal("WithProductionPlanner(nil) error = nil, want error")
	}
	if _, err := NewProductionEnvironment(layout, nil); err == nil {
		t.Fatal("NewProductionEnvironment(nil option) error = nil, want error")
	}
}

func mustDefaultCatalog(t *testing.T) *mirror.Catalog {
	t.Helper()
	catalog, err := mirror.DefaultCatalog()
	if err != nil {
		t.Fatalf("DefaultCatalog() error = %v", err)
	}
	return catalog
}

// TestProductionEnvironment_RankerAndRelayPropagate 锁定生产适配器把测速器与中继工厂交给 Python 与依赖服务，
// 且默认启用中继、WithProductionRelay(nil) 可关闭。
func TestProductionEnvironment_RankerAndRelayPropagate(t *testing.T) {
	t.Parallel()

	layout := newUVTestLayout(t)
	ranker, err := mirror.NewRanker(mustDefaultCatalog(t))
	if err != nil {
		t.Fatalf("NewRanker() error = %v", err)
	}
	environment, err := NewProductionEnvironment(layout, WithProductionRanker(ranker))
	if err != nil {
		t.Fatalf("NewProductionEnvironment() error = %v", err)
	}
	if environment.plan == nil || environment.intel == nil || environment.relay == nil {
		t.Fatalf("environment = %+v, want plan, intel and default relay", environment)
	}
	service, err := environment.services(filepath.Join(layout.RuntimeDir(), "uv.exe"), EnvironmentRequest{})
	if err != nil {
		t.Fatalf("services() error = %v", err)
	}
	python, ok := service.python.(*PythonService)
	if !ok || python.relay == nil || python.intel == nil || python.network.plan == nil {
		t.Fatalf("python service = %+v, want relay, intel and planner", service.python)
	}
	dependencies, ok := service.dependencies.(*DependenciesService)
	if !ok || dependencies.relay == nil || dependencies.intel == nil {
		t.Fatalf("dependencies service = %+v, want relay and intel", service.dependencies)
	}

	disabled, err := NewProductionEnvironment(layout, WithProductionRelay(nil))
	if err != nil {
		t.Fatalf("NewProductionEnvironment(relay off) error = %v", err)
	}
	if disabled.relay != nil {
		t.Fatal("WithProductionRelay(nil) did not disable the relay")
	}
	if _, err := NewProductionEnvironment(layout, WithProductionRanker(nil)); err == nil {
		t.Fatal("WithProductionRanker(nil) error = nil, want error")
	}
}

func TestCandidateService_LockAtDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		runner := &fakeDependenciesRunner{onRun: func([]string, RunOptions) {
			<-time.After(solveSourceTimeout)
			synctest.Wait()
		}}
		svc := &CandidateService{runner: runner}
		if _, err := svc.runSourceLock(t.Context(), SolverSource{}, false, nil, RunOptions{}); err != nil {
			t.Fatalf("successful lock lost: %v", err)
		}
	})
}

func TestSolveFinalDiagnostic(t *testing.T) {
	const retry = "warning: cached version not found, retrying HTTP status server error (503 Busy)\n"
	for _, tc := range []struct {
		final  string
		code   int
		status string
	}{
		{"error: HTTP status client error (401 Unauthorized)", 401, "artifact_read_failed"},
		{"× No solution found when resolving dependencies: conflicting requirements", 0, "unsolvable"},
	} {
		result := UVResult{ExitCode: 1, Stderr: retry + tc.final}
		code := solveHTTPStatus(result)
		status, _, _ := classifyUVSolveFailure(result, nil, false, code)
		if tc.status == "unsolvable" && indexDependentConflict(result) {
			t.Error("retry warning changed a definite conflict into an incomplete query")
		}
		if status != tc.status || code != tc.code {
			t.Errorf("%s: %s %d", tc.final, status, code)
		}
	}
}
