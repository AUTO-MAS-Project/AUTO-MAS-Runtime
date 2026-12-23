package uv

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/AUTO-MAS-Project/AUTO-MAS-Runtime/internal/mirror"
	"github.com/AUTO-MAS-Project/AUTO-MAS-Runtime/internal/protocol"
	"github.com/AUTO-MAS-Project/AUTO-MAS-Runtime/internal/relay"
)

// WithLocalCandidateRelay 为真实 uv 集成测试只替换上游，保留生产中继与锁改写。
func WithLocalCandidateRelay(t *testing.T, server *httptest.Server) ProductionOption {
	t.Helper()
	base := server.URL + "/good"
	return WithProductionRelay(func(ctx context.Context, cfg relay.Config, deps relay.Deps) (relaySession, error) {
		cfg.Upstreams = map[relay.Route][]relay.Upstream{
			relay.RoutePackages: {{Key: "local", Base: base + "/packages/"}},
			relay.RouteSimple:   {{Key: "local", Base: base + "/simple/", RewriteFrom: base + "/packages/"}},
		}
		deps.Client = server.Client()
		session, err := relay.Start(ctx, cfg, deps)
		if err != nil {
			t.Fatalf("local relay unavailable: %v", err)
		}
		return session, nil
	})
}

// fakeRelaySession 记录中继会话看到的配置，并按预设返回摘要；不监听任何端口。
type fakeRelaySession struct {
	config   relay.Config
	items    []relay.Item
	summary  relay.Summary
	closed   int
	baseURL  string
	progress func(relay.Progress) error
}

func (f *fakeRelaySession) BaseURL() string { return f.baseURL }

func (f *fakeRelaySession) Register(items []relay.Item) { f.items = append(f.items, items...) }

func (f *fakeRelaySession) Summary() relay.Summary { return f.summary }

func (f *fakeRelaySession) Close() error {
	f.closed++
	return nil
}

// fakeRelayFactory 返回预置会话或启动错误，并记录 Deps 以便测试驱动进度回调。
type fakeRelayFactory struct {
	session *fakeRelaySession
	err     error
	starts  int
}

func (f *fakeRelayFactory) start(_ context.Context, cfg relay.Config, deps relay.Deps) (relaySession, error) {
	f.starts++
	if f.err != nil {
		return nil, f.err
	}
	f.session.config = cfg
	f.session.progress = deps.Progress
	return f.session, nil
}

func newRelayFixture(t *testing.T, factory *fakeRelayFactory) *mirrorSyncFixture {
	t.Helper()
	fixture := newMirrorSyncFixture(t)
	service, err := NewDependenciesService(
		fixture.layout,
		fixture.runner,
		&fakeTreeRemover{},
		WithDependenciesStagingRemover(managedTreeRemover{layout: fixture.layout}),
		WithDependenciesRelay(factory.start),
	)
	if err != nil {
		t.Fatalf("NewDependenciesService() error = %v", err)
	}
	fixture.service = service
	return fixture
}

// TestDependencies_SyncUsesRelayAndSingleAttempt 锁定增补 2 C17 第 2 条：在线同步只跑一次经中继的
// uv sync --frozen，锁副本前缀指向回环地址，已知制品登记给中继，uv 环境带 UV_HTTP_TIMEOUT。
func TestDependencies_SyncUsesRelayAndSingleAttempt(t *testing.T) {
	session := &fakeRelaySession{
		baseURL: "http://127.0.0.1:39170",
		summary: relay.Summary{Files: 1, Bytes: 166393, BySource: map[string]int64{"tsinghua": 166393}},
	}
	factory := &fakeRelayFactory{session: session}
	fixture := newRelayFixture(t, factory)
	staging := fixture.stagingDir(t)
	var observedLock string
	fixture.runner.onRun = func(args []string, _ RunOptions) {
		if len(args) < 3 || args[1] != "--project" || args[2] != staging {
			return
		}
		lock, err := os.ReadFile(filepath.Join(staging, "uv.lock"))
		if err != nil {
			t.Errorf("ReadFile(staging uv.lock) error = %v", err)
			return
		}
		observedLock = string(lock)
	}

	result, err := fixture.service.Sync(t.Context(), fixture.request(t, mirror.PolicySpec{}))
	if err != nil {
		t.Fatalf("Sync() error = %v", err)
	}
	if factory.starts != 1 || session.closed != 1 {
		t.Fatalf("relay starts = %d, closes = %d, want 1/1", factory.starts, session.closed)
	}
	if got, want := len(fixture.runner.calls), 2; got != want {
		t.Fatalf("runner calls = %d, want lock check + one relay sync", got)
	}
	sync := fixture.runner.calls[1]
	wantArgs := relaySyncArgsFor(staging, "http://127.0.0.1:39170/simple")
	if !reflect.DeepEqual(sync.args, wantArgs) {
		t.Fatalf("sync args = %#v, want %#v", sync.args, wantArgs)
	}
	if got := sync.options.Environment[uvHTTPTimeoutEnv]; got != relayUVHTTPTimeoutSeconds {
		t.Fatalf("UV_HTTP_TIMEOUT = %q, want %s", got, relayUVHTTPTimeoutSeconds)
	}
	// 索引留在官方地址，uv 才能在中继换端口后找到之前的缓存；制品仍全部从中继下载。
	if !containsAll(observedLock, `registry = "https://pypi.org/simple"`, "http://127.0.0.1:39170/packages/38/fc/") ||
		strings.Contains(observedLock, "http://127.0.0.1:39170/simple") ||
		strings.Contains(observedLock, "files.pythonhosted.org") {
		t.Fatalf("staging lock = %q, want official registry with relay artifacts", observedLock)
	}
	if len(session.config.Items) != 1 || session.config.Items[0].Path != "38/fc/certifi-2025.1.31-py3-none-any.whl" ||
		session.config.Items[0].Size != 166393 || session.config.Items[0].SHA256 != "ca78db4565a652026a4db2bcdf68f2fb589ea80d0be70e03929ed730746b84fe" {
		t.Fatalf("registered items = %+v, want the certifi wheel", session.config.Items)
	}
	packages := session.config.Upstreams[relay.RoutePackages]
	if len(packages) != 4 || packages[0].Key != "aliyun" || packages[3].Key != "pypi" ||
		packages[3].Base != "https://files.pythonhosted.org/packages/" {
		t.Fatalf("packages upstreams = %+v, want catalog order ending with pypi", packages)
	}
	simple := session.config.Upstreams[relay.RouteSimple]
	if len(simple) != 4 || simple[0].Base != "https://mirrors.aliyun.com/pypi/simple/" ||
		simple[0].RewriteFrom != "https://mirrors.aliyun.com/pypi/packages/" {
		t.Fatalf("simple upstreams = %+v", simple)
	}
	if session.config.StagingDir != fixture.layout.RelayStagingDir() {
		t.Fatalf("staging dir = %q, want %q", session.config.StagingDir, fixture.layout.RelayStagingDir())
	}
	if result.Source != "tsinghua" || result.AttemptCount != 1 || !result.LockRewritten || !result.Synchronized ||
		result.Relay == nil || result.Relay.Files != 1 {
		t.Fatalf("result = %+v, want a single relayed attempt attributed to tsinghua", result)
	}
	if len(fixture.attempts) != 1 || fixture.attempts[0].Source != "relay" || fixture.attempts[0].Fallback {
		t.Fatalf("attempts = %+v, want one relay attempt", fixture.attempts)
	}
	fixture.assertRepositoryUntouched(t)
	fixture.assertNoStagingLeftovers(t)
}

// TestDependencies_RelayRefreshesDamagedCache 锁定从零装出的环境可疑时删掉它并跳过缓存重装一次；
// 沿用现有环境的日常同步不核对，网络失败也不重试。
func TestDependencies_RelayRefreshesDamagedCache(t *testing.T) {
	failed := fakeRunnerResponse{result: UVResult{ExitCode: 1}, err: errors.New("uv sync failed")}
	for _, test := range []struct {
		name        string
		existing    bool
		damaged     bool
		stillBad    bool
		responses   []fakeRunnerResponse
		failures    []relay.FileFailure
		wantRefresh bool
		wantErr     bool
	}{
		{name: "fresh and intact"},
		{name: "fresh and damaged", damaged: true, wantRefresh: true},
		{name: "still damaged after refresh", damaged: true, stillBad: true, wantRefresh: true},
		{name: "existing environment is not checked", existing: true, damaged: true},
		{name: "uv rejects the cached package", responses: []fakeRunnerResponse{{}, failed, {}}, wantRefresh: true},
		{name: "network failure is not retried", responses: []fakeRunnerResponse{{}, failed}, wantErr: true,
			failures: []relay.FileFailure{{Item: "runtime-test-backend", DiagnosticOnly: true}}},
	} {
		t.Run(test.name, func(t *testing.T) {
			fixture := newRelayFixture(t, &fakeRelayFactory{session: &fakeRelaySession{
				baseURL: "http://127.0.0.1:39170", summary: relay.Summary{Failures: test.failures},
			}})
			fixture.service.remover = managedTreeRemover{layout: fixture.layout}
			fixture.runner.responses = test.responses
			venv := fixture.layout.VenvDir()
			sitePackages := filepath.Join(venv, "Lib", "site-packages")
			if runtime.GOOS != "windows" {
				sitePackages = filepath.Join(venv, "lib", "python3.12", "site-packages")
			}
			// 只有空壳的环境（上次装到一半被中断）也算从零安装。
			existing := sitePackages
			if test.existing {
				existing = filepath.Join(sitePackages, "installed-1.0.dist-info")
			}
			if err := errors.Join(os.RemoveAll(venv), os.MkdirAll(existing, 0o700)); err != nil {
				t.Fatal(err)
			}
			leftover := filepath.Join(sitePackages, "leftover.py")
			fixture.runner.onRun = func(args []string, _ RunOptions) {
				if args[0] != "sync" {
					return
				}
				const content = "value = 1\n"
				digest := sha256.Sum256([]byte(content))
				files := map[string]string{
					"demo.py":                     content,
					"demo-1.0.dist-info/METADATA": "Metadata-Version: 2.1\nName: demo\nVersion: 1.0\n",
					"demo-1.0.dist-info/RECORD": fmt.Sprintf("demo.py,sha256=%s,%d\ndemo-1.0.dist-info/RECORD,,\n",
						base64.RawURLEncoding.EncodeToString(digest[:]), len(content)),
				}
				if slices.Contains(args, "--refresh") {
					if _, err := os.Lstat(leftover); !errors.Is(err, os.ErrNotExist) {
						t.Errorf("suspect environment still present before refresh: %v", err)
					}
					if test.stillBad {
						files["demo.py"] = "broken"
					}
				} else {
					files["leftover.py"] = ""
					if test.damaged {
						files["demo.py"] = "broken"
					}
				}
				for name, text := range files {
					path := filepath.Join(sitePackages, filepath.FromSlash(name))
					if err := errors.Join(os.MkdirAll(filepath.Dir(path), 0o700), os.WriteFile(path, []byte(text), 0o600)); err != nil {
						t.Error(err)
					}
				}
			}
			// 重装后仍对不上不判失败（可能是包自带的 RECORD 就不对），但要在日志里点名文件。
			var stillBad []string
			request := fixture.request(t, mirror.PolicySpec{})
			request.RelayLog = func(_, _ string, fields map[string]any) {
				if files, ok := fields["damagedFiles"].([]string); ok {
					stillBad = files
				}
			}
			if _, err := fixture.service.Sync(t.Context(), request); (err != nil) != test.wantErr {
				t.Fatalf("Sync() error = %v, want error = %v", err, test.wantErr)
			}
			if named := len(stillBad) == 1 && strings.Contains(stillBad[0], "demo.py"); named != test.stillBad {
				t.Errorf("logged damaged files = %q, want demo.py named = %v", stillBad, test.stillBad)
			}
			var syncs [][]string
			for _, call := range fixture.runner.calls {
				if call.args[0] == "sync" {
					syncs = append(syncs, call.args)
				}
			}
			wantSyncs := 1
			if test.wantRefresh {
				wantSyncs = 2
			}
			if len(syncs) != wantSyncs || slices.Contains(syncs[0], "--refresh") ||
				slices.Contains(syncs[len(syncs)-1], "--refresh") != test.wantRefresh {
				t.Fatalf("sync calls = %q, want refresh = %v", syncs, test.wantRefresh)
			}
			fixture.assertNoStagingLeftovers(t)
		})
	}
}

// TestDependencies_OfflineRejectsDamagedCache 锁定离线从零装出的环境也要核对：缓存已坏时删掉环境并报错，
// 不把它标成就绪；uv 装到一半报错（元数据坏）时同样删掉，否则之后的同步会沿用半个环境。
// 沿用现有环境的同步不核对，也不删。
func TestDependencies_OfflineRejectsDamagedCache(t *testing.T) {
	for _, test := range []struct {
		name      string
		content   string
		existing  bool
		responses []fakeRunnerResponse
		wantKind  string
	}{
		{name: "intact", content: "value = 1\n"},
		{name: "damaged", content: "broken", wantKind: "offline_cache_damaged"},
		{name: "uv fails halfway", content: "value = 1\n", wantKind: "offline_cache_miss",
			responses: []fakeRunnerResponse{{}, {result: UVResult{ExitCode: 2}, err: errors.New("uv sync failed")}}},
		{name: "existing environment is not checked", content: "broken", existing: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			fixture := newMirrorSyncFixture(t)
			fixture.service.remover = managedTreeRemover{layout: fixture.layout}
			fixture.runner.responses = test.responses
			venv := fixture.layout.VenvDir()
			sitePackages := sitePackagesDir(venv, PythonVersion{Major: 3, Minor: 12})
			existing := venv
			if test.existing {
				existing = filepath.Join(sitePackages, "installed-1.0.dist-info")
			}
			if err := errors.Join(os.RemoveAll(venv), os.MkdirAll(existing, 0o700)); err != nil {
				t.Fatal(err)
			}
			fixture.runner.onRun = func(args []string, _ RunOptions) {
				if args[0] != "sync" {
					return
				}
				digest := sha256.Sum256([]byte("value = 1\n"))
				for name, text := range map[string]string{
					"demo.py":                     test.content,
					"demo-1.0.dist-info/METADATA": "Metadata-Version: 2.1\nName: demo\nVersion: 1.0\n",
					"demo-1.0.dist-info/RECORD": fmt.Sprintf("demo.py,sha256=%s,10\ndemo-1.0.dist-info/RECORD,,\n",
						base64.RawURLEncoding.EncodeToString(digest[:])),
				} {
					path := filepath.Join(sitePackages, filepath.FromSlash(name))
					if err := errors.Join(os.MkdirAll(filepath.Dir(path), 0o700), os.WriteFile(path, []byte(text), 0o600)); err != nil {
						t.Error(err)
					}
				}
			}
			var logged []string
			request := fixture.request(t, mirror.PolicySpec{Offline: true})
			request.RelayLog = func(_, _ string, fields map[string]any) {
				logged, _ = fields["damagedFiles"].([]string)
			}
			_, err := fixture.service.Sync(t.Context(), request)
			if named := len(logged) == 1 && strings.Contains(logged[0], "demo.py"); named != (test.wantKind == "offline_cache_damaged") {
				t.Errorf("logged damaged files = %q", logged)
			}
			if test.wantKind == "" {
				if err != nil {
					t.Fatalf("Sync() error = %v", err)
				}
				return
			}
			var structured *Error
			if !errors.As(err, &structured) || structured.Code() != protocol.CodeNetworkUnavailable ||
				structured.Details()["failureKind"] != test.wantKind {
				t.Fatalf("Sync() error = %v, want NETWORK_UNAVAILABLE with %s", err, test.wantKind)
			}
			if _, err := os.Lstat(venv); !errors.Is(err, os.ErrNotExist) {
				t.Errorf("damaged environment still present: %v", err)
			}
		})
	}
}

func TestDependencies_RelayLimitsConcurrentDownloads(t *testing.T) {
	session := &fakeRelaySession{baseURL: "http://127.0.0.1:39172"}
	fixture := newRelayFixture(t, &fakeRelayFactory{session: session})
	if _, err := fixture.service.Sync(t.Context(), fixture.request(t, mirror.PolicySpec{})); err != nil {
		t.Fatalf("Sync() error = %v", err)
	}
	if got, want := len(fixture.runner.calls), 2; got != want {
		t.Fatalf("runner calls = %d, want lock check and relay sync", got)
	}
	if got, want := fixture.runner.calls[1].options.Environment[uvConcurrentDownloadsEnv], strconv.Itoa(relay.DefaultMaxFiles); got != want {
		t.Fatalf("%s = %q, want relay file limit %q", uvConcurrentDownloadsEnv, got, want)
	}
}

// TestDependencies_RelayStartFailureFallsBackToMirrors 锁定中继起不来时退回 T13.4 的逐源轮换。
func TestDependencies_RelayStartFailureFallsBackToMirrors(t *testing.T) {
	factory := &fakeRelayFactory{err: errors.New("bind: address in use")}
	fixture := newRelayFixture(t, factory)
	fixture.runner.responses = []fakeRunnerResponse{{}, {}}

	result, err := fixture.service.Sync(t.Context(), fixture.request(t, mirror.PolicySpec{}))
	if err != nil {
		t.Fatalf("Sync() error = %v", err)
	}
	if factory.starts != 1 {
		t.Fatalf("relay starts = %d, want 1", factory.starts)
	}
	if result.Source != "aliyun" || result.AttemptCount != 1 || !result.LockRewritten || result.Relay != nil {
		t.Fatalf("result = %+v, want the first mirror via the legacy rotation", result)
	}
	if len(fixture.attempts) != 1 || fixture.attempts[0].Source != "aliyun" {
		t.Fatalf("attempts = %+v, want legacy aliyun attempt", fixture.attempts)
	}
}

// TestDependencies_RelayFailuresMapToMirrorExhausted 锁定中继报告了文件失败时 uv 失败映射为 MIRROR_EXHAUSTED，
// details 带 relay 摘要；没有文件失败的 uv 失败仍按既有依赖同步失败映射。
func TestDependencies_IndexDiagnosticsPreserveErrorCode(t *testing.T) {
	session := &fakeRelaySession{baseURL: "http://127.0.0.1:39170", summary: relay.Summary{Failures: []relay.FileFailure{{Item: "six", DiagnosticOnly: true, Attempts: []relay.AttemptOutcome{{Source: "aliyun", Outcome: relay.OutcomeHTTPStatus, FailureKind: "http_status", HTTPStatus: 503}}}}}}
	fixture := newRelayFixture(t, &fakeRelayFactory{session: session})
	fixture.runner.responses = []fakeRunnerResponse{{}, {result: UVResult{ExitCode: 2}, err: errors.New("build failed")}}
	_, err := fixture.service.Sync(t.Context(), fixture.request(t, mirror.PolicySpec{}))
	var failure *Error
	if !errors.As(err, &failure) || failure.Code() != protocol.CodeDependencySyncFailed {
		t.Fatalf("error=%v, want unchanged DEPENDENCY_SYNC_FAILED", err)
	}
	if _, ok := failure.Details()["relay"]; !ok {
		t.Fatalf("details=%#v, want index diagnostics", failure.Details())
	}
	fixture.assertNoStagingLeftovers(t)
}

func TestDependencies_RelayFailuresMapToMirrorExhausted(t *testing.T) {
	session := &fakeRelaySession{
		baseURL: "http://127.0.0.1:39170",
		summary: relay.Summary{Failures: []relay.FileFailure{{
			Item:     "certifi-2025.1.31-py3-none-any.whl",
			Attempts: []relay.AttemptOutcome{{Source: "aliyun", Outcome: relay.OutcomeHTTPStatus}, {Source: "pypi", Outcome: relay.OutcomeNetwork}},
		}}},
	}
	fixture := newRelayFixture(t, &fakeRelayFactory{session: session})
	fixture.runner.responses = []fakeRunnerResponse{{}, {result: UVResult{ExitCode: 1}, err: errors.New("uv sync failed")}}

	_, err := fixture.service.Sync(t.Context(), fixture.request(t, mirror.PolicySpec{}))
	var structured *Error
	if !errors.As(err, &structured) || structured.Code() != protocol.CodeMirrorExhausted {
		t.Fatalf("Sync() error = %v, want MIRROR_EXHAUSTED", err)
	}
	details := structured.Details()
	relayDetails, ok := details["relay"].(map[string]any)
	if !ok {
		t.Fatalf("details = %#v, want relay summary", details)
	}
	failures, ok := relayDetails["failures"].([]map[string]any)
	if !ok || len(failures) != 1 || failures[0]["item"] != "certifi-2025.1.31-py3-none-any.whl" {
		t.Fatalf("relay failures = %#v", relayDetails["failures"])
	}
	if session.closed != 1 {
		t.Fatalf("relay closes = %d, want 1", session.closed)
	}
	fixture.assertNoStagingLeftovers(t)

	clean := &fakeRelaySession{baseURL: "http://127.0.0.1:39171"}
	plain := newRelayFixture(t, &fakeRelayFactory{session: clean})
	buildFailed := fakeRunnerResponse{result: UVResult{ExitCode: 2}, err: errors.New("build failed")}
	plain.runner.responses = []fakeRunnerResponse{{}, buildFailed, buildFailed}
	_, err = plain.service.Sync(t.Context(), plain.request(t, mirror.PolicySpec{}))
	if !errors.As(err, &structured) || structured.Code() != protocol.CodeDependencySyncFailed {
		t.Fatalf("Sync() error = %v, want DEPENDENCY_SYNC_FAILED without relay failures", err)
	}
}

func TestDependencies_RelayPreservesExecutionDiagnostics(t *testing.T) {
	for _, test := range []struct {
		name     string
		cause    error
		exitCode int
		wantKind string
	}{
		{name: "read failure after successful exit", cause: newError(protocol.CodeUVExecFailed, protocol.StageDependenciesSync, "读取失败", map[string]any{"failureKind": "output_read_failed", "operation": "read", "windowsError": uint64(6)}, errors.New("private cause")), wantKind: "output_read_failed"},
		{name: "unknown failure after successful exit", cause: errors.New("private cause"), wantKind: "dependency_sync_failed"},
		{name: "nonzero exit", cause: errors.New("private cause"), exitCode: 2, wantKind: "dependency_sync_nonzero"},
	} {
		t.Run(test.name, func(t *testing.T) {
			session := &fakeRelaySession{baseURL: "http://127.0.0.1:39171"}
			fixture := newRelayFixture(t, &fakeRelayFactory{session: session})
			failed := fakeRunnerResponse{
				result: UVResult{ExitCode: test.exitCode, Stderr: "private stderr", Duration: 125 * time.Millisecond}, err: test.cause,
			}
			// 空环境里 uv 以非零码退出时会跳过缓存再试一次，两次都失败才上报。
			fixture.runner.responses = []fakeRunnerResponse{{}, failed, failed}
			_, err := fixture.service.Sync(t.Context(), fixture.request(t, mirror.PolicySpec{}))
			assertPythonCode(t, err, protocol.CodeDependencySyncFailed)
			if !errors.Is(err, test.cause) {
				t.Fatalf("Sync() error = %v, want original cause", err)
			}
			var diagnostic interface{ DiagnosticDetails() map[string]any }
			if !errors.As(err, &diagnostic) {
				t.Fatalf("error = %v, want execution diagnostics", err)
			}
			details := diagnostic.DiagnosticDetails()
			if details["failureKind"] != test.wantKind || details["exitCode"] != test.exitCode || details["durationMs"] != int64(125) {
				t.Fatalf("diagnostics = %#v, want %s and original execution facts", details, test.wantKind)
			}
			if test.wantKind == "output_read_failed" && (details["operation"] != "read" || details["windowsError"] != uint64(6)) {
				t.Fatalf("diagnostics = %#v, want structured low-level facts", details)
			}
			var failure *Error
			if !errors.As(err, &failure) || failure.Details()["failureKind"] != "dependency_sync_nonzero" {
				t.Fatalf("protocol details changed: %v", err)
			}
			if session.closed != 1 {
				t.Fatalf("relay closes = %d, want 1", session.closed)
			}
			fixture.assertNoStagingLeftovers(t)
		})
	}
}

func TestDependencies_MirrorFallbackPreservesExecutionDiagnostics(t *testing.T) {
	for _, test := range []struct {
		name       string
		mirrorOnly bool
		wantCode   protocol.Code
	}{
		{name: "official fallback", wantCode: protocol.CodeDependencySyncFailed},
		{name: "mirror only", mirrorOnly: true, wantCode: protocol.CodeMirrorExhausted},
	} {
		t.Run(test.name, func(t *testing.T) {
			factory := &fakeRelayFactory{err: errors.New("relay unavailable")}
			fixture := newRelayFixture(t, factory)
			request := fixture.request(t, mirror.PolicySpec{MirrorOnly: test.mirrorOnly})
			plan, err := fixture.service.buildPackageIndexPlan(t.Context(), request.MirrorPolicy)
			if err != nil {
				t.Fatal(err)
			}
			sources := plan.Sources()
			lastCause := newError(protocol.CodeUVExecFailed, protocol.StageDependenciesSync, "读取失败", map[string]any{
				"failureKind": "output_read_failed", "operation": "read", "windowsError": uint64(6),
			}, errors.New("private cause"))
			fixture.runner.responses = []fakeRunnerResponse{{}}
			for index := range sources {
				response := fakeRunnerResponse{result: UVResult{ExitCode: 2}, err: newError(
					protocol.CodeUVExecFailed, protocol.StageDependenciesSync, "执行失败",
					map[string]any{"failureKind": "nonzero_exit", "exitCode": 2}, errors.New("earlier failure"),
				)}
				if index == len(sources)-1 {
					response = fakeRunnerResponse{result: UVResult{ExitCode: 0, Stderr: "private stderr", Duration: 125 * time.Millisecond}, err: lastCause}
				}
				fixture.runner.responses = append(fixture.runner.responses, response)
			}

			_, err = fixture.service.Sync(t.Context(), request)
			assertPythonCode(t, err, test.wantCode)
			if !errors.Is(err, lastCause) {
				t.Fatalf("Sync() error = %v, want last execution cause", err)
			}
			var failure *Error
			if !errors.As(err, &failure) {
				t.Fatalf("Sync() error = %v, want structured error", err)
			}
			wantProtocol := map[string]any{"sourceKind": "package-index", "attemptCount": len(sources), "exitCode": 0}
			if got := failure.Details(); !reflect.DeepEqual(got, wantProtocol) {
				t.Fatalf("protocol details = %#v, want %#v", got, wantProtocol)
			}
			diagnostics := failure.DiagnosticDetails()
			if diagnostics["failureKind"] != "output_read_failed" || diagnostics["exitCode"] != 0 || diagnostics["durationMs"] != int64(125) || diagnostics["windowsError"] != uint64(6) {
				t.Fatalf("diagnostics = %#v, want last execution facts", diagnostics)
			}
			if factory.starts != 1 || len(fixture.runner.calls) != len(sources)+1 || len(fixture.attempts) != len(sources) {
				t.Fatalf("relay starts / calls / attempts = %d / %d / %d, want one startup and one execution per source", factory.starts, len(fixture.runner.calls), len(fixture.attempts))
			}
			fixture.assertRepositoryUntouched(t)
			fixture.assertNoStagingLeftovers(t)
		})
	}
}

// TestDependencies_MirrorOnlySkipsDirectFallback 锁定 --mirror-only 下中继上游不含官方源，且中继失败不直连。
func TestDependencies_MirrorOnlySkipsDirectFallback(t *testing.T) {
	session := &fakeRelaySession{baseURL: "http://127.0.0.1:39170", summary: relay.Summary{Failures: []relay.FileFailure{{Item: "x.whl"}}}}
	fixture := newRelayFixture(t, &fakeRelayFactory{session: session})
	fixture.runner.responses = []fakeRunnerResponse{{}, {result: UVResult{ExitCode: 1}, err: errors.New("uv sync failed")}}

	_, err := fixture.service.Sync(t.Context(), fixture.request(t, mirror.PolicySpec{MirrorOnly: true}))
	var structured *Error
	if !errors.As(err, &structured) || structured.Code() != protocol.CodeMirrorExhausted {
		t.Fatalf("Sync() error = %v, want MIRROR_EXHAUSTED", err)
	}
	for _, upstream := range session.config.Upstreams[relay.RoutePackages] {
		if upstream.Key == "pypi" {
			t.Fatalf("mirror-only upstreams include the official source: %+v", session.config.Upstreams)
		}
	}
	if got := len(fixture.runner.calls); got != 2 {
		t.Fatalf("runner calls = %d, want no direct --locked fallback", got)
	}
}

// TestDependencies_ProgressCarriesItemAndSource 锁定中继进度原样到达请求方回调。
func TestDependencies_ProgressCarriesItemAndSource(t *testing.T) {
	session := &fakeRelaySession{baseURL: "http://127.0.0.1:39170"}
	fixture := newRelayFixture(t, &fakeRelayFactory{session: session})
	var seen []relay.Progress
	request := fixture.request(t, mirror.PolicySpec{})
	request.Progress = func(progress relay.Progress) error {
		seen = append(seen, progress)
		return nil
	}
	fixture.runner.onRun = func(args []string, _ RunOptions) {
		if len(args) > 1 && args[0] == "sync" && args[1] == "--project" && session.progress != nil {
			_ = session.progress(relay.Progress{Route: relay.RoutePackages, Item: "certifi-2025.1.31-py3-none-any.whl", Source: "aliyun", Received: 10, Total: 166393, BytesPerSecond: 5})
		}
	}
	if _, err := fixture.service.Sync(t.Context(), request); err != nil {
		t.Fatalf("Sync() error = %v", err)
	}
	if len(seen) != 1 || seen[0].Item != "certifi-2025.1.31-py3-none-any.whl" || seen[0].Source != "aliyun" || seen[0].Total != 166393 {
		t.Fatalf("progress = %+v", seen)
	}
}

// TestDependencies_OfflineNeverStartsRelay 锁定 --offline 完全不起中继、不改写锁。
func TestDependencies_OfflineNeverStartsRelay(t *testing.T) {
	factory := &fakeRelayFactory{session: &fakeRelaySession{baseURL: "http://127.0.0.1:39170"}}
	fixture := newRelayFixture(t, factory)
	if _, err := fixture.service.Sync(t.Context(), fixture.request(t, mirror.PolicySpec{Offline: true})); err != nil {
		t.Fatalf("Sync() error = %v", err)
	}
	if factory.starts != 0 {
		t.Fatalf("relay starts = %d, want 0 offline", factory.starts)
	}
}

func TestDependencies_FrozenManagedMirrorCandidateUsesRelay(t *testing.T) {
	for _, base := range []string{"https://pypi.org", "https://mirrors.aliyun.com/pypi", "https://pypi.tuna.tsinghua.edu.cn", "https://pypi.mirrors.ustc.edu.cn"} {
		session := &fakeRelaySession{baseURL: "http://127.0.0.1:39170"}
		fixture := newRelayFixture(t, &fakeRelayFactory{session: session})
		request := fixture.request(t, mirror.PolicySpec{MirrorOnly: true})
		request.frozen = true
		input := SolverInput{Target: SolverTarget{SDKVersion: "5.10.0b1"}, HostDependencies: []string{"certifi==2025.1.31"}}
		if err := writeSolveProject(request.ProjectDir, input, resolvedTarget{pyVer: parsePythonVersionLoose(request.PythonVersion)}); err != nil {
			t.Fatal(err)
		}
		core := filepath.Join("core", "pyproject.toml")
		want, err := os.ReadFile(filepath.Join(request.ProjectDir, core))
		if err != nil {
			t.Fatal(err)
		}
		orig, err := os.ReadFile(fixture.layout.UVLockFile())
		if err != nil {
			t.Fatal(err)
		}
		mirrored := string(orig)
		if base != "https://pypi.org" {
			mirrored = strings.NewReplacer(officialIndexPrefix, base+"/simple", officialArtifactPrefix, base+"/packages/").Replace(mirrored)
		}
		normalized, ok := managedLockCopy([]byte(mirrored), base+"/simple/")
		if !ok || string(normalized) != string(orig) {
			t.Fatalf("mirror lock copy mismatch: %s", base)
		}
		if _, ok = managedLockCopy([]byte(mirrored), "https://example.org/simple"); ok {
			t.Fatal("custom index rewritten")
		}
		var staged string
		fixture.runner.onRun = func(args []string, _ RunOptions) {
			if got, err := os.ReadFile(filepath.Join(args[2], core)); err != nil || string(got) != string(want) {
				t.Errorf("staged core manifest = %q, %v, want %q", got, err, want)
			}
			b, e := os.ReadFile(filepath.Join(args[2], "uv.lock"))
			if e != nil {
				t.Fatal(e)
			}
			staged = string(b)
		}
		if _, err := fixture.service.Sync(t.Context(), request); err != nil {
			t.Fatal(err)
		}
		args := strings.Join(fixture.runner.calls[0].args, " ")
		if !strings.HasSuffix(args, "--index "+session.baseURL+"/simple --default-index https://pypi.org/simple") {
			t.Fatalf("mirror=%s args = %q, want relay index with official cache identity", base, args)
		}
		if !strings.Contains(args, "--frozen") || !strings.Contains(args, "--no-default-groups") ||
			!strings.Contains(staged, session.baseURL+"/packages/") || strings.Contains(staged, "files.pythonhosted.org") {
			t.Fatalf("mirror=%s invalid staged download: %s", base, args)
		}
		after, err := os.ReadFile(fixture.layout.UVLockFile())
		if err != nil || string(orig) != string(after) {
			t.Fatal("source lock changed")
		}
		// 中继启动失败后轮换到镜像，仍须保留同一份工作区声明。
		fixture.service.relay = (&fakeRelayFactory{err: errors.New("bind failed")}).start
		if _, err := fixture.service.Sync(t.Context(), request); err != nil {
			t.Fatal(err)
		}
		fixture.assertNoStagingLeftovers(t)
	}
}
