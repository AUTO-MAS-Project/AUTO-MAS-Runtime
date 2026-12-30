package relay

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/AUTO-MAS-Project/AUTO-MAS-Runtime/internal/config"
	"github.com/AUTO-MAS-Project/AUTO-MAS-Runtime/internal/filesystem"
	"github.com/AUTO-MAS-Project/AUTO-MAS-Runtime/internal/mirror"
	"github.com/AUTO-MAS-Project/AUTO-MAS-Runtime/internal/version"
)

const wheelPath = "packages/ab/cd/0123/demo-1.0-py3-none-any.whl"

// fakeTimer 是只供失速测试使用的定时器：Stop 从不吞掉已触发信号，触发后由读循环自己消费。
type fakeTimer struct {
	c      chan time.Time
	resets chan time.Duration
}

func (t *fakeTimer) C() <-chan time.Time { return t.c }

func (t *fakeTimer) Stop() bool { return true }

func (t *fakeTimer) Reset(delay time.Duration) bool {
	select {
	case t.resets <- delay:
	default:
	}
	return true
}

func (t *fakeTimer) fire() {
	select {
	case t.c <- time.Time{}:
	default:
	}
}

type fakeTimers struct {
	stall   time.Duration
	mu      sync.Mutex
	created chan *fakeTimer
}

func newFakeTimers(stall time.Duration) *fakeTimers {
	return &fakeTimers{stall: stall, created: make(chan *fakeTimer, 16)}
}

// factory 只替换失速定时器；连接超时仍用真实定时器，两者在测试里必须配置为不同时长。
func (f *fakeTimers) factory(delay time.Duration) timer {
	if delay != f.stall {
		return newRuntimeTimer(delay)
	}
	created := &fakeTimer{
		c:      make(chan time.Time, 1),
		resets: make(chan time.Duration, 64),
	}
	f.mu.Lock()
	select {
	case f.created <- created:
	default:
	}
	f.mu.Unlock()
	return created
}

func (f *fakeTimers) next(t *testing.T) *fakeTimer {
	t.Helper()
	select {
	case created := <-f.created:
		return created
	case <-time.After(testWait):
		t.Fatal("timed out waiting for stall timer creation")
		return nil
	}
}

func packagesConfig(items []Item, mirrors ...*fakeMirror) Config {
	upstreams := make([]Upstream, 0, len(mirrors))
	for i, mirror := range mirrors {
		upstreams = append(upstreams, packagesUpstream(mirror, string(rune('a'+i))))
	}
	return Config{
		Upstreams: map[Route][]Upstream{RoutePackages: upstreams},
		Items:     items,
	}
}

func relayPath(mirrorPath string) string { return "/" + mirrorPath }

// TestFetch_UpstreamRequestsCarryRuntimeUserAgent 锁定增补 2 C17 第 4 条：部分镜像拒绝 Go 默认标识，
// 三条路由的探测与下载请求都必须带 Runtime 自己的标识。
func TestFetch_UpstreamRequestsCarryRuntimeUserAgent(t *testing.T) {
	const pythonPath = "python/20260807/cpython.tar.gz"
	upstream := newFakeMirror(t, false)
	upstream.put(wheelPath, testContent(1_000, 1))
	upstream.put(pythonPath, testContent(1_000, 2))
	upstream.put(simplePath, simpleHTML(upstream.url()+"/packages/"))
	fixture := startFixture(t, fixtureOptions{cfg: Config{Upstreams: map[Route][]Upstream{
		RoutePackages: {packagesUpstream(upstream, "a")},
		RouteSimple:   {simpleUpstream(upstream, "a")},
		RoutePython:   {pythonUpstream(upstream, "a")},
	}}}, upstream)

	for _, path := range []string{wheelPath, pythonPath, simplePath} {
		if response, _ := fixture.get(t, relayPath(path)); response.StatusCode != http.StatusOK {
			t.Fatalf("GET %s status = %d, want 200", path, response.StatusCode)
		}
		if upstream.count(path) == 0 {
			t.Errorf("upstream requests for %s = 0, want at least 1", path)
		}
	}
	for _, request := range upstream.recorded() {
		if want := version.UserAgent(); request.userAgent != want {
			t.Errorf("%s %s User-Agent = %q, want %q", request.method, request.path, request.userAgent, want)
		}
	}
}

func TestFetch_SingleStreamFallsBackOnError(t *testing.T) {
	content := testContent(200_000, 1)
	broken := newFakeMirror(t, false)
	broken.put(wheelPath, content)
	broken.behave(wheelPath, mirrorBehavior{cutAt: 50_000})
	healthy := newFakeMirror(t, false)
	healthy.put(wheelPath, content)
	fixture := startFixture(t, fixtureOptions{
		cfg: packagesConfig([]Item{itemFor(wheelPath[len("packages/"):], content)}, broken, healthy),
	}, broken, healthy)

	response, body := fixture.get(t, relayPath(wheelPath))
	if response.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", response.StatusCode)
	}
	if !bytes.Equal(body, content) {
		t.Fatalf("body mismatch: got %d bytes, want %d", len(body), len(content))
	}
	if got := broken.count(wheelPath); got != 1 {
		t.Errorf("broken mirror requests = %d, want 1", got)
	}
	if got := healthy.count(wheelPath); got != 1 {
		t.Errorf("healthy mirror requests = %d, want 1", got)
	}
	if got := fixture.logs.outcomes("a"); len(got) != 1 || got[0] != OutcomeNetwork {
		t.Errorf("outcomes for a = %v, want [network]", got)
	}
	summary := fixture.server.Summary()
	if summary.Files != 1 || summary.Bytes != int64(len(content)) {
		t.Errorf("summary = %+v, want 1 file of %d bytes", summary, len(content))
	}
	if summary.BySource["b"] != int64(len(content)) || summary.BySource["a"] != 0 {
		t.Errorf("bySource = %v, want all bytes from b", summary.BySource)
	}
	if len(summary.Failures) != 0 {
		t.Errorf("failures = %v, want none", summary.Failures)
	}
}

func TestFetch_ChecksumMismatchSwitchesSource(t *testing.T) {
	paths := []string{
		"packages/aa/one-1.0-py3-none-any.whl",
		"packages/bb/two-1.0-py3-none-any.whl",
		"packages/cc/three-1.0-py3-none-any.whl",
	}
	corrupting := newFakeMirror(t, false)
	healthy := newFakeMirror(t, false)
	items := make([]Item, 0, len(paths))
	contents := make(map[string][]byte, len(paths))
	for i, path := range paths {
		content := testContent(4096, byte(i+10))
		contents[path] = content
		corrupting.put(path, content)
		corrupting.behave(path, mirrorBehavior{corrupt: true})
		healthy.put(path, content)
		items = append(items, itemFor(path[len("packages/"):], content))
	}
	fixture := startFixture(t, fixtureOptions{cfg: packagesConfig(items, corrupting, healthy)}, corrupting, healthy)

	for _, path := range paths {
		response, body := fixture.get(t, relayPath(path))
		if response.StatusCode != http.StatusOK {
			t.Fatalf("GET %s status = %d, want 200", path, response.StatusCode)
		}
		if !bytes.Equal(body, contents[path]) {
			t.Fatalf("GET %s body mismatch", path)
		}
	}
	if got := corrupting.count(paths[0]); got != 1 {
		t.Errorf("first file requests on corrupting mirror = %d, want 1", got)
	}
	if got := corrupting.count(paths[1]); got != 1 {
		t.Errorf("second file requests on corrupting mirror = %d, want 1", got)
	}
	if got := corrupting.count(paths[2]); got != 0 {
		t.Errorf("third file requests on corrupting mirror = %d, want 0 after eviction", got)
	}
	if got := fixture.logs.outcomes("a"); len(got) != 2 || got[0] != OutcomeChecksumMismatch || got[1] != OutcomeChecksumMismatch {
		t.Errorf("outcomes for a = %v, want two checksum_mismatch", got)
	}
	summary := fixture.server.Summary()
	if summary.Files != 3 || len(summary.Failures) != 0 {
		t.Errorf("summary = %+v, want 3 files and no failures", summary)
	}
}

func TestFetch_AllSourcesFailedIs502(t *testing.T) {
	content := testContent(64_000, 3)
	erroring := newFakeMirror(t, false)
	erroring.put(wheelPath, content)
	erroring.behave(wheelPath, mirrorBehavior{status: http.StatusInternalServerError})
	cutting := newFakeMirror(t, false)
	cutting.put(wheelPath, content)
	cutting.behave(wheelPath, mirrorBehavior{cutAt: 1000})
	fixture := startFixture(t, fixtureOptions{
		cfg: packagesConfig([]Item{itemFor(wheelPath[len("packages/"):], content)}, erroring, cutting),
	}, erroring, cutting)

	response, _ := fixture.get(t, relayPath(wheelPath))
	if response.StatusCode != http.StatusBadGateway {
		t.Fatalf("status = %d, want 502", response.StatusCode)
	}
	summary := fixture.server.Summary()
	if summary.Files != 0 || summary.Bytes != 0 {
		t.Errorf("summary files/bytes = %d/%d, want 0/0", summary.Files, summary.Bytes)
	}
	if len(summary.Failures) != 1 {
		t.Fatalf("failures = %v, want exactly one", summary.Failures)
	}
	failure := summary.Failures[0]
	if failure.Item != "demo-1.0-py3-none-any.whl" {
		t.Errorf("failure item = %q, want file name", failure.Item)
	}
	want := []AttemptOutcome{{Source: "a", Outcome: OutcomeHTTPStatus}, {Source: "b", Outcome: OutcomeNetwork}}
	if len(failure.Attempts) != len(want) {
		t.Fatalf("attempts = %v, want %v", failure.Attempts, want)
	}
	for i := range want {
		if failure.Attempts[i].Source != want[i].Source || failure.Attempts[i].Outcome != want[i].Outcome {
			t.Errorf("attempt %d = %v, want %v", i, failure.Attempts[i], want[i])
		}
	}

	// 失败不缓存：修好上游后同一路径可以重试成功。
	erroring.behave(wheelPath, mirrorBehavior{})
	response, body := fixture.get(t, relayPath(wheelPath))
	if response.StatusCode != http.StatusOK || !bytes.Equal(body, content) {
		t.Fatalf("retry status = %d, want 200 with full content", response.StatusCode)
	}
}

func TestFetch_StallTimeoutSwitchesSource(t *testing.T) {
	content := testContent(300_000, 4)
	stalling := newFakeMirror(t, false)
	stalling.put(wheelPath, content)
	stalling.behave(wheelPath, mirrorBehavior{hang: true, hangAt: 20_000})
	healthy := newFakeMirror(t, false)
	healthy.put(wheelPath, content)
	timers := newFakeTimers(15 * time.Second)
	cfg := packagesConfig([]Item{itemFor(wheelPath[len("packages/"):], content)}, stalling, healthy)
	cfg.StallTimeout = 15 * time.Second
	cfg.ConnectTimeout = 7 * time.Second
	fixture := startFixture(t, fixtureOptions{
		cfg:       cfg,
		internals: internals{timers: timers.factory},
	}, stalling, healthy)

	results := fixture.getAsync(relayPath(wheelPath))
	stallTimer := timers.next(t)
	select {
	case <-stallTimer.resets:
	case <-time.After(testWait):
		t.Fatal("timed out waiting for the read loop to consume the partial body")
	}
	stallTimer.fire()

	result := awaitResult(t, results, "relayed response")
	if result.err != nil || result.status != http.StatusOK {
		t.Fatalf("result = %+v, want 200", result)
	}
	if !bytes.Equal(result.body, content) {
		t.Fatalf("body mismatch: got %d bytes, want %d", len(result.body), len(content))
	}
	if got := fixture.logs.outcomes("a"); len(got) != 1 || got[0] != OutcomeReadTimeout {
		t.Errorf("outcomes for a = %v, want [read_timeout]", got)
	}
	if got := healthy.count(wheelPath); got != 1 {
		t.Errorf("healthy mirror requests = %d, want 1", got)
	}
}

func TestFetch_UnknownFileProbesSizeAndSkipsChecksum(t *testing.T) {
	content := testContent(50_000, 5)
	const pythonPath = "python/20260807/cpython-3.12.13%2B20260807-x86_64-pc-windows-msvc-install_only_stripped.tar.gz"
	const sidecar = "packages/ab/cd/0123/demo-1.0-py3-none-any.whl.metadata"
	mirror := newFakeMirror(t, true)
	mirror.put(pythonPath, content)
	mirror.put(sidecar, []byte("Metadata-Version: 2.1\n"))
	fixture := startFixture(t, fixtureOptions{cfg: Config{Upstreams: map[Route][]Upstream{
		RoutePackages: {packagesUpstream(mirror, "a")},
		RoutePython:   {pythonUpstream(mirror, "a")},
	}}}, mirror)

	response, body := fixture.get(t, relayPath(pythonPath))
	if response.StatusCode != http.StatusOK || !bytes.Equal(body, content) {
		t.Fatalf("python status = %d, body %d bytes; want 200 with %d bytes", response.StatusCode, len(body), len(content))
	}
	response, body = fixture.get(t, relayPath(sidecar))
	if response.StatusCode != http.StatusOK || string(body) != "Metadata-Version: 2.1\n" {
		t.Fatalf("sidecar status = %d body %q", response.StatusCode, body)
	}
	recorded := mirror.recorded()
	var methods []string
	for _, request := range recorded {
		if request.path == pythonPath {
			methods = append(methods, request.method)
		}
	}
	if len(methods) != 2 || methods[0] != http.MethodHead || methods[1] != http.MethodGet {
		t.Errorf("python upstream methods = %v, want [HEAD GET] with percent-encoding preserved", methods)
	}
	head, _ := fixture.do(t, http.MethodHead, relayPath(pythonPath), nil)
	if head.StatusCode != http.StatusOK || head.ContentLength != int64(len(content)) {
		t.Errorf("HEAD status/length = %d/%d, want 200/%d", head.StatusCode, head.ContentLength, len(content))
	}
	partial, part := fixture.do(t, http.MethodGet, relayPath(pythonPath), map[string]string{"Range": "bytes=10-19"})
	if partial.StatusCode != http.StatusPartialContent || !bytes.Equal(part, content[10:20]) {
		t.Errorf("Range status = %d len %d, want 206 with 10 bytes", partial.StatusCode, len(part))
	}
	if got := mirror.count(pythonPath); got != 2 {
		t.Errorf("python upstream requests = %d, want 2 (HEAD + GET, later requests served from staging)", got)
	}
}

func relayPackageHistory(t *testing.T) *mirror.PackageHistory {
	t.Helper()
	root := t.TempDir()
	layout, err := config.NewLayout(root, root)
	if err != nil {
		t.Fatal(err)
	}
	policy, err := mirror.NewPolicy(mirror.PolicySpec{})
	if err != nil {
		t.Fatal(err)
	}
	return &mirror.PackageHistory{Layout: layout, Policy: policy}
}

// burstClient 收到首段后一直不返回下一字节，直到中继主动取消。
type burstClient struct{ size int }

type silentTail struct{ ctx context.Context }

func (s silentTail) Read([]byte) (int, error) {
	<-s.ctx.Done()
	return 0, s.ctx.Err()
}

func (c burstClient) Do(req *http.Request) (*http.Response, error) {
	body := io.MultiReader(bytes.NewReader(make([]byte, c.size)), silentTail{ctx: req.Context()})
	return &http.Response{StatusCode: http.StatusOK, Request: req, ContentLength: 2 << 20, Body: io.NopCloser(body)}, nil
}

func TestFetch_SlowPackageIdleTail(t *testing.T) {
	for _, tc := range []struct {
		name     string
		size     int
		backup   bool
		want     Outcome
		deadline time.Duration
		slow     bool
	}{
		{"enough bytes", 512 << 10, true, OutcomeSlowSource, 3 * time.Second, true},
		{"strict rate boundary", 768 << 10, true, OutcomeSlowSource, 3*time.Second + time.Nanosecond, true},
		{"insufficient bytes", (512 << 10) - 1, true, OutcomeReadTimeout, 15 * time.Second, false},
		{"last source", 512 << 10, false, OutcomeReadTimeout, 15 * time.Second, true},
		{"512 KiB left", 1536 << 10, true, OutcomeReadTimeout, 15 * time.Second, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			part := filepath.Join(t.TempDir(), "artifact.part")
			synctest.Test(t, func(t *testing.T) {
				e := &engine{
					cfg:    Config{ConnectTimeout: time.Second, StallTimeout: 15 * time.Second, MaxUnregisteredBytes: 2 << 20},
					client: burstClient{size: tc.size}, timers: newRuntimeTimer, clock: time.Now,
					tracker: newTracker(time.Now, nil, nil),
				}
				spec := fileSpec{key: fileKey{route: RoutePackages, path: wheelPath}, size: 2 << 20}
				start := time.Now()
				slow := false
				n, got := e.singleStream(t.Context(), spec, Upstream{Base: "https://mirror.invalid/"}, part, map[string]int64{}, func(canSwitch bool) bool {
					slow = true
					if canSwitch != (2<<20-tc.size > minSlowBytes) {
						t.Errorf("unexpected switch eligibility: %t", canSwitch)
					}
					return canSwitch && tc.backup
				})
				if elapsed := time.Since(start); got != tc.want || elapsed != tc.deadline || n != int64(tc.size) || slow != tc.slow {
					t.Fatalf("received=%d outcome=%q at %s slow=%t, want %d %q at %s slow=%t", n, got, elapsed, slow, tc.size, tc.want, tc.deadline, tc.slow)
				}
			})
		})
	}
}

func TestFetch_SlowPackageDemotedWithoutWrite(t *testing.T) {
	for _, mode := range []string{"no history", "writer busy"} {
		t.Run(mode, func(t *testing.T) {
			slow, fast := newFakeMirror(t, false), newFakeMirror(t, false)
			const next = wheelPath + ".metadata"
			slow.put(wheelPath, testContent(512<<10, 9))
			slow.put(next, []byte("slow"))
			fast.put(next, []byte("fast"))
			slow.put(bigWheel, []byte("restored"))
			fast.put(bigWheel, []byte("backup"))
			cfg := packagesConfig(nil, slow, fast)
			cfg.Upstreams[RoutePackages][0].Key = "pypi"
			cfg.Upstreams[RoutePackages][1].Key = "aliyun"
			if mode == "writer busy" {
				h := relayPackageHistory(t)
				catalog, err := mirror.DefaultCatalog()
				if err != nil {
					t.Fatal(err)
				}
				source, _ := catalog.Source(mirror.KindPackageIndex, "pypi")
				h.RecordProbe(t.Context(), []mirror.ProbeResult{{Source: source, OK: true, BytesPerSecond: 1 << 20}})
				lock, err := filesystem.TryLockFile(h.Layout.PyPISourceFile() + ".lock")
				if err != nil {
					t.Fatal(err)
				}
				defer lock.Close()
				cfg.PackageHistory = h
			}
			f := startFixture(t, fixtureOptions{cfg: cfg}, slow, fast)
			f.clock.setStep(time.Second)
			if response, body := f.get(t, relayPath(wheelPath)); response.StatusCode != 200 || len(body) != 512<<10 {
				t.Fatalf("completed slow download lost: %d, %d", response.StatusCode, len(body))
			}
			if err := f.server.SetUpstreams(RoutePackages, cfg.Upstreams[RoutePackages]); err != nil {
				t.Fatal(err)
			}
			if _, body := f.get(t, relayPath(next)); string(body) != "fast" || slow.count(next) != 0 {
				t.Fatalf("next file went to slow source without persisted cooldown: %q", body)
			}
			f.clock.advance(mirror.PackageSlowCooldown)
			if _, body := f.get(t, relayPath(bigWheel)); string(body) != "restored" {
				t.Fatalf("slow source still demoted after cooldown: %q", body)
			}
		})
	}
}

func TestFetch_SlowPackageStream(t *testing.T) {
	for _, tc := range []struct {
		name               string
		registered, backup bool
	}{
		{"registered", true, true}, {"unregistered", false, true}, {"only source", false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			data := testContent(1536<<10, 7)
			first, backup := newFakeMirror(t, false), newFakeMirror(t, false)
			first.put(wheelPath, data)
			backup.put(wheelPath, data)
			cfg := packagesConfig(nil, first)
			cfg.Upstreams[RoutePackages][0].Key = "pypi"
			if tc.backup {
				cfg.Upstreams[RoutePackages] = append(cfg.Upstreams[RoutePackages], packagesUpstream(backup, "aliyun"))
			}
			if tc.registered {
				cfg.Items = []Item{itemFor(wheelPath[len("packages/"):], data)}
			}
			h := relayPackageHistory(t)
			h.Remember(t.Context(), "ustc", "")
			cfg.PackageHistory = h
			f := startFixture(t, fixtureOptions{cfg: cfg}, first, backup)
			f.clock.setStep(time.Second)
			response, got := f.get(t, relayPath(wheelPath))
			if response.StatusCode != http.StatusOK || !bytes.Equal(got, data) {
				t.Fatalf("status %d bytes %d, want complete wheel", response.StatusCode, len(got))
			}
			state := h.Snapshot(t.Context())
			if state.LastSuccessfulSource != "ustc" || state.Sources["pypi"].LastFailureKind != "slow" {
				t.Fatalf("slow response promoted or not cooled: %+v", state)
			}
			want := "pypi"
			if tc.backup {
				want = "aliyun"
				if state.Sources[want].LastFailureKind != "slow" || backup.countAll() == 0 || len(f.logs.outcomes("pypi")) != 1 || f.logs.outcomes("pypi")[0] != "slow_source" {
					t.Fatalf("expected slow fallback, got %+v, %v", state, f.logs.outcomes("pypi"))
				}
			}
			if s := f.server.Summary(); s.Files != 1 || s.BySource[want] != int64(len(data)) || len(s.Failures) != 0 {
				t.Fatalf("summary %+v, want one successful file from %s", s, want)
			}
		})
	}
}

// 已经收到完整内容时应先校验。若在中途切源而其他站点都缺件，低速源仍能兜底。
func TestFetch_SlowPackageStillAvailable(t *testing.T) {
	for _, tc := range []struct {
		name                       string
		size                       int
		registered                 bool
		wantSlowGET, wantBackupGET int
	}{
		{"near end", 600 << 10, true, 1, 0},
		{"cooling", 1536 << 10, true, 1, 0},
		{"complete locked", 512 << 10, true, 1, 0},
		{"complete dynamic", 512 << 10, false, 1, 0},
		{"incomplete with missing backup", 1536 << 10, true, 2, 1},
		{"dynamic with missing backup", 1536 << 10, false, 2, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			data := testContent(tc.size, 77)
			slow, missing := newFakeMirror(t, false), newFakeMirror(t, false)
			slow.put(wheelPath, data)
			cfg := packagesConfig(nil, slow, missing)
			cfg.Upstreams[RoutePackages][0].Key = "pypi"
			cfg.Upstreams[RoutePackages][1].Key = "aliyun"
			if tc.registered {
				cfg.Items = []Item{itemFor(wheelPath[len("packages/"):], data)}
			}
			cfg.PackageHistory = relayPackageHistory(t)
			cfg.PackageHistory.Remember(t.Context(), "ustc", "")
			if tc.name == "cooling" {
				cfg.PackageHistory.RecordFailure(t.Context(), "aliyun", "", "timeout")
			}
			f := startFixture(t, fixtureOptions{cfg: cfg}, slow, missing)
			f.clock.setStep(time.Second)
			resp, got := f.get(t, relayPath(wheelPath))
			if resp.StatusCode != http.StatusOK || !bytes.Equal(got, data) {
				t.Fatalf("status=%d, received=%d, want valid %d-byte artifact", resp.StatusCode, len(got), len(data))
			}
			for upstream, want := range map[*fakeMirror]int{slow: tc.wantSlowGET, missing: tc.wantBackupGET} {
				n := 0
				for _, req := range upstream.recorded() {
					if req.method == http.MethodGet {
						n++
					}
				}
				if n != want {
					t.Fatalf("GET count = %d, want %d, requests=%+v", n, want, upstream.recorded())
				}
			}
			if !tc.registered && tc.wantSlowGET == 2 {
				if calls := missing.recorded(); len(calls) != 1 || calls[0].method != http.MethodHead {
					t.Fatalf("missing backup should be attempted once by HEAD: %v", calls)
				}
			}
			state := cfg.PackageHistory.Snapshot(t.Context())
			if state.LastSuccessfulSource != "ustc" || state.Sources["pypi"].LastFailureKind != "slow" {
				t.Fatalf("slow source must cool without becoming preferred: %+v", state)
			}
			s := f.server.Summary()
			if s.Files != 1 || s.BySource["pypi"] != int64(len(data)) || len(s.Failures) != 0 {
				t.Fatalf("incorrect retry accounting: %+v", s)
			}
		})
	}
}

func TestFetch_UnregisteredProgress(t *testing.T) {
	bad, good := newFakeMirror(t, false), newFakeMirror(t, false)
	bad.put(bigWheel, testContent(96<<10, 7))
	bad.behave(bigWheel, mirrorBehavior{cutAt: 12 << 10})
	data := testContent(48<<10, 6)
	good.put(bigWheel, data)
	f := startFixture(t, fixtureOptions{cfg: packagesConfig(nil, bad, good)}, bad, good)
	f.clock.setStep(time.Second)
	response, got := f.get(t, relayPath(bigWheel))
	if response.StatusCode != http.StatusOK || !bytes.Equal(got, data) {
		t.Fatalf("body = %d bytes, status = %d", len(got), response.StatusCode)
	}
	reports := f.progress.snapshot()
	if len(reports) < 2 || reports[0].Total != 96<<10 || reports[len(reports)-1].Total != int64(len(data)) {
		t.Fatalf("HEAD sizes must follow the current source without double counting: %+v", reports)
	}
}

func TestFetch_UnregisteredPackagePerSourceLength(t *testing.T) {
	for _, tc := range []struct {
		name    string
		history *mirror.PackageHistory
	}{
		{"without history", nil}, {"with history", &mirror.PackageHistory{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			large, valid := newFakeMirror(t, true), newFakeMirror(t, true)
			large.put(bigWheel, testContent(256<<10, 5))
			want := testContent(128<<10, 7)
			valid.put(bigWheel, want)
			cfg := chunkedConfig(nil, large, valid)
			cfg.PackageHistory = tc.history
			cfg.MaxUnregisteredBytes = int64(len(want))
			fixture := startFixture(t, fixtureOptions{cfg: cfg}, large, valid)
			response, got := fixture.get(t, relayPath(bigWheel))
			if response.StatusCode != http.StatusOK || !bytes.Equal(got, want) {
				t.Fatalf("status %d bytes %d, want validated backup", response.StatusCode, len(got))
			}
			a, b := large.recorded(), valid.recorded()
			if len(a) != 1 || a[0].method != "HEAD" || len(b) != 2 || b[0].method != "HEAD" || b[1].method != "GET" || b[1].rangeSpec != "" {
				t.Fatalf("upstream attempts = %v / %v, want per-source HEAD and one whole GET", a, b)
			}
		})
	}
}

type testHTTPClient func(*http.Request) (*http.Response, error)

func (f testHTTPClient) Do(r *http.Request) (*http.Response, error) { return f(r) }

func TestFetch_PythonHEADCancellation(t *testing.T) {
	for _, tc := range []struct {
		name string
		want error
	}{
		{"cancel", context.Canceled},
		{"deadline", context.DeadlineExceeded},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithTimeout(t.Context(), time.Second)
				defer cancel()
				var calls []string
				client := testHTTPClient(func(req *http.Request) (*http.Response, error) {
					calls = append(calls, req.Method+" "+req.URL.Host)
					if tc.want == context.Canceled {
						cancel()
					}
					<-req.Context().Done()
					return nil, req.Context().Err()
				})
				cfg := Config{MaxFiles: 1, ConnectTimeout: DefaultConnectTimeout, Upstreams: map[Route][]Upstream{
					RoutePython: {{Key: "first", Base: "https://first.invalid/"}, {Key: "next", Base: "https://next.invalid/"}},
				}}
				e := newEngine(cfg, Deps{Client: client, Clock: time.Now}, internals{timers: newRuntimeTimer}, nil, "", nil)
				_, err := e.fetch(ctx, RoutePython, "python.tar.gz")
				if !errors.Is(err, tc.want) || !slices.Equal(calls, []string{"HEAD first.invalid"}) {
					t.Fatalf("Python HEAD calls=%v, err=%v, want one HEAD and %v", calls, err, tc.want)
				}
			})
		})
	}
}

func TestFetch_UnregisteredHEADCancelled(t *testing.T) {
	h := relayPackageHistory(t)
	cfg := Config{PackageHistory: h, Upstreams: map[Route][]Upstream{RoutePackages: {
		{Key: "pypi", Base: "https://first.invalid/packages/"},
		{Key: "aliyun", Base: "https://next.invalid/packages/"},
	}}}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	var calls []string
	client := testHTTPClient(func(req *http.Request) (*http.Response, error) {
		calls = append(calls, req.Method+" "+req.URL.Host)
		cancel()
		return nil, ctx.Err()
	})
	f := startFixture(t, fixtureOptions{cfg: cfg, deps: Deps{Client: client}})
	_, err := f.server.fetcher.(*engine).fetch(ctx, RoutePackages, wheelPath[len("packages/"):]+".metadata")
	if err == nil || !slices.Equal(calls, []string{"HEAD first.invalid"}) || len(h.Snapshot(t.Context()).Sources) != 0 {
		t.Fatalf("cancelled HEAD retried or cooled: calls=%v, err=%v", calls, err)
	}
}

func TestFetch_UnregisteredHEADFallback(t *testing.T) {
	for _, tc := range []struct {
		name       string
		status     int
		wantReason string
		wantGET    bool
	}{
		{"timeout", 0, "timeout", false},
		{"connection", -1, "connection", false},
		{"missing", 404, "", false},
		{"rate limited", 429, "http_429", false},
		{"unavailable", 503, "http_5xx", false},
		{"no length", 200, "", true},
		{"method not allowed", 405, "", true},
		{"not implemented", 501, "", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := relayPackageHistory(t)
			cfg := Config{PackageHistory: h, Upstreams: map[Route][]Upstream{RoutePackages: {
				{Key: "pypi", Base: "https://first.invalid/packages/"},
				{Key: "aliyun", Base: "https://next.invalid/packages/"},
			}}}
			var requests []string
			var mu sync.Mutex
			client := testHTTPClient(func(req *http.Request) (*http.Response, error) {
				mu.Lock()
				requests = append(requests, req.Method+" "+req.URL.Host)
				mu.Unlock()
				status := http.StatusOK
				if req.Method == http.MethodHead && req.URL.Host == "first.invalid" {
					switch tc.status {
					case 0:
						<-req.Context().Done()
						return nil, req.Context().Err()
					case -1:
						return nil, errors.New("connection refused")
					}
					status = tc.status
				}
				return &http.Response{Request: req, StatusCode: status, ContentLength: -1, Body: io.NopCloser(bytes.NewBufferString("metadata"))}, nil
			})
			first := true
			timers := func(d time.Duration) timer {
				if first && tc.status == 0 {
					first = false
					tm := &fakeTimer{c: make(chan time.Time, 1)}
					tm.fire()
					return tm
				}
				return newRuntimeTimer(d)
			}
			f := startFixture(t, fixtureOptions{cfg: cfg, deps: Deps{Client: client}, internals: internals{timers: timers}})
			response, data := f.get(t, relayPath(wheelPath+".metadata"))
			want := []string{"HEAD first.invalid", "HEAD next.invalid", "GET next.invalid"}
			if tc.wantGET {
				want = []string{"HEAD first.invalid", "GET first.invalid"}
			}
			mu.Lock()
			defer mu.Unlock()
			if response.StatusCode != http.StatusOK || string(data) != "metadata" || !slices.Equal(requests, want) {
				t.Fatalf("status=%d requests=%v, want %v", response.StatusCode, requests, want)
			}
			if got := h.Snapshot(t.Context()).Sources["pypi"].LastFailureKind; got != tc.wantReason {
				t.Fatalf("cooldown = %q, want %q", got, tc.wantReason)
			}
		})
	}
}

func TestFetch_PackageFallbackSkipsEmptyResponse(t *testing.T) {
	const path = wheelPath + ".metadata"
	content := []byte("Metadata-Version: 2.1\n")
	empty, good := newFakeMirror(t, false), newFakeMirror(t, false)
	empty.put(path, nil)
	good.put(path, content)
	cfg := packagesConfig(nil, empty, good)
	cfg.PackageHistory = &mirror.PackageHistory{}
	fixture := startFixture(t, fixtureOptions{cfg: cfg}, empty, good)
	if _, body := fixture.get(t, relayPath(path)); !bytes.Equal(body, content) {
		t.Fatalf("metadata = %q", body)
	}
}

func TestFetch_ProgressFailureStopsRelay(t *testing.T) {
	content := testContent(40_000, 6)
	mirror := newFakeMirror(t, false)
	mirror.put(wheelPath, content)
	recorder := &progressRecorder{failErr: errors.New("output closed")}
	fixture := startFixture(t, fixtureOptions{
		cfg:  packagesConfig([]Item{itemFor(wheelPath[len("packages/"):], content)}, mirror),
		deps: Deps{Progress: recorder.record},
	}, mirror)

	response, _ := fixture.get(t, relayPath(wheelPath))
	if response.StatusCode != http.StatusBadGateway {
		t.Fatalf("status = %d, want 502 after progress failure", response.StatusCode)
	}
	response, _ = fixture.get(t, "/packages/xx/other.whl")
	if response.StatusCode != http.StatusBadGateway {
		t.Fatalf("later status = %d, want 502 once relay is stopped", response.StatusCode)
	}
	if got := mirror.countAll(); got != 1 {
		t.Errorf("upstream requests = %d, want 1 (stopped relay must not fetch)", got)
	}
}
