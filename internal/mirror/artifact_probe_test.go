package mirror

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/AUTO-MAS-Project/AUTO-MAS-Runtime/internal/config"
	"github.com/AUTO-MAS-Project/AUTO-MAS-Runtime/internal/filesystem"
)

func TestPayloadGuardAndProxyFingerprint(t *testing.T) {
	if !IsHTMLOrErrorPayload("text/html; charset=utf-8", []byte("ok"), true) {
		t.Fatal("expected text/html to be detected as poisoned")
	}
	if !IsHTMLOrErrorPayload("application/octet-stream", []byte("  <!DOCTYPE html><html>blocked</html>"), true) {
		t.Fatal("expected HTML prefix in octet-stream to be detected")
	}
	if !IsHTMLOrErrorPayload("application/json", []byte(`{"error":"rate limited"}`), true) {
		t.Fatal("expected JSON error payload to be detected when expectBinary=true")
	}
	if IsHTMLOrErrorPayload("application/json", []byte(`{"code":0}`), false) {
		t.Fatal("non-binary JSON should not be flagged when expectBinary=false")
	}
	if IsHTMLOrErrorPayload("application/octet-stream", []byte("PK\x03\x04binaryzip"), true) {
		t.Fatal("ZIP binary header must not be flagged as HTML")
	}

	if got := ProxyFingerprint(""); got != "direct" {
		t.Fatalf("empty proxy fingerprint = %q, want direct", got)
	}
	fpNoAuth := ProxyFingerprint("http://127.0.0.1:7890")
	fpWithAuth := ProxyFingerprint("http://user:secret@127.0.0.1:7890")
	if !strings.HasPrefix(fpNoAuth, "proxy:") || fpNoAuth != fpWithAuth {
		t.Fatalf("proxy fingerprint must strip credentials: noAuth=%q withAuth=%q", fpNoAuth, fpWithAuth)
	}
	fpOther := ProxyFingerprint("http://127.0.0.1:10809")
	if fpNoAuth == fpOther {
		t.Fatalf("different proxy ports must produce distinct fingerprints: %q", fpNoAuth)
	}
}

func TestStrictSupportsRangeAndParseContentRange(t *testing.T) {
	if s, e, total, ok := ParseContentRange("bytes 0-0/1024"); !ok || s != 0 || e != 0 || total != 1024 {
		t.Fatalf("ParseContentRange valid failed: %d %d %d %v", s, e, total, ok)
	}
	if _, _, _, ok := ParseContentRange("bytes 5-2/100"); ok {
		t.Fatal("expected invalid range 5-2 to fail")
	}
	if _, _, _, ok := ParseContentRange("bytes 0-100/100"); ok {
		t.Fatal("expected out-of-bounds range end==total to fail")
	}

	okResp := &http.Response{
		StatusCode: http.StatusPartialContent,
		Header: http.Header{
			"Content-Range": []string{"bytes 0-0/4096"},
		},
	}
	if !StrictSupportsRange(okResp) {
		t.Fatal("valid 206 with Content-Range should support range")
	}

	fake200 := &http.Response{
		StatusCode: http.StatusOK,
		Header: http.Header{
			"Accept-Ranges": []string{"bytes"},
		},
	}
	if StrictSupportsRange(fake200) {
		t.Fatal("HTTP 200 with Accept-Ranges header alone must NOT pass strict 206 check")
	}

	compressed206 := &http.Response{
		StatusCode: http.StatusPartialContent,
		Header: http.Header{
			"Content-Range":    []string{"bytes 0-0/4096"},
			"Content-Encoding": []string{"gzip"},
		},
	}
	if StrictSupportsRange(compressed206) {
		t.Fatal("compressed 206 must NOT pass strict 206 check")
	}
}

func TestArtifactRegistryRequiresHashGuardrail(t *testing.T) {
	reg := DefaultArtifactRegistry()
	url := "https://github.com/AUTO-MAS-Project/AUTO-MAS/releases/download/v1.0.0/app.zip"

	withoutHash := reg.BuildCandidates(url, false, nil, true)
	for _, c := range withoutHash {
		if c.Category == MirrorCategoryReverseProxy {
			t.Fatalf("reverse proxy %q must be excluded when hasHash=false", c.MirrorID)
		}
	}
	if len(withoutHash) != 1 || withoutHash[0].MirrorID != "official" {
		t.Fatalf("withoutHash = %+v, want only official", withoutHash)
	}

	withHash := reg.BuildCandidates(url, true, []string{"https://sync.example.com/app.zip"}, true)
	if len(withHash) != 5 {
		t.Fatalf("withHash len = %d, want 5 (1 sync + 3 reverse_proxy + 1 official)", len(withHash))
	}
}

func TestHealthStore_EWMA_CircuitBreaker_PersistenceAndScoring(t *testing.T) {
	clock := newFakeProbeClock()
	path := filepath.Join(t.TempDir(), "mirror-health.json")
	store := &HealthStore{Path: path, Clock: clock.Now}

	ttfb1, bw1 := 200.0, 2.0*1024*1024
	srTrue, srFalse := true, false
	store.ApplyUpdates(context.Background(), "direct", []HealthUpdate{
		{MirrorID: "fast_range", OK: true, TTFBMs: &ttfb1, BwBps: &bw1, SupportsRange: &srTrue},
		{MirrorID: "no_range", OK: true, TTFBMs: &ttfb1, BwBps: &bw1, SupportsRange: &srFalse},
	})

	// 第二次更新验证 EWMA (0.7*new + 0.3*old)
	ttfb2, bw2 := 100.0, 10.0*1024*1024
	bucket := store.ApplyUpdates(context.Background(), "direct", []HealthUpdate{
		{MirrorID: "fast_range", OK: true, TTFBMs: &ttfb2, BwBps: &bw2},
	})
	m := bucket["fast_range"]
	if m.TTFBMs == nil || *m.TTFBMs < 129 || *m.TTFBMs > 131 {
		t.Fatalf("EWMA TTFB = %v, want ~130", m.TTFBMs)
	}

	// 验证另一代理指纹完全隔离
	otherBucket := store.SnapshotBucket(context.Background(), ProxyFingerprint("http://127.0.0.1:7890"))
	if len(otherBucket) != 0 {
		t.Fatalf("proxy bucket should be isolated, got %+v", otherBucket)
	}

	// 验证连续失败分级短熔断（第1次不熔断，第2次 120s，第3次 240s）
	b1 := store.ApplyUpdates(context.Background(), "direct", []HealthUpdate{
		{MirrorID: "flaky", OK: false, Reason: "TimeoutError"},
	})
	nowUnix := float64(clock.Now().UnixNano()) / 1e9
	if b1["flaky"].IsCircuitOpen(nowUnix) {
		t.Fatal("single transient failure should not open circuit")
	}
	b2 := store.ApplyUpdates(context.Background(), "direct", []HealthUpdate{
		{MirrorID: "flaky", OK: false, Reason: "TimeoutError"},
	})
	if !b2["flaky"].IsCircuitOpen(nowUnix) || b2["flaky"].CircuitOpenUntil-nowUnix < 119 {
		t.Fatalf("2nd failure should open ~120s circuit: %+v", b2["flaky"])
	}

	// 验证 HTML 脏页触发 60m 长熔断
	bPoison := store.ApplyUpdates(context.Background(), "direct", []HealthUpdate{
		{MirrorID: "poison", OK: false, Poisoned: true, Reason: "HTML"},
	})
	if bPoison["poison"].CircuitOpenUntil-nowUnix < 3599 {
		t.Fatalf("poisoned mirror must open 3600s circuit: %+v", bPoison["poison"])
	}

	// 验证分场景打分硬门禁：no_range 在 range_zip/fluxdown 返回 -1，但在 httpx_full 有效
	freshStore := &HealthStore{Path: path, Clock: clock.Now}
	reloaded := freshStore.SnapshotBucket(context.Background(), "direct")
	if ScoreForMode(reloaded["no_range"], RouteModeRangeZIP, 0, nowUnix) >= 0 {
		t.Fatal("no_range must be rejected for range_zip")
	}
	if ScoreForMode(reloaded["no_range"], RouteModeFluxDown, 0, nowUnix) >= 0 {
		t.Fatal("no_range must be rejected for fluxdown")
	}
	if ScoreForMode(reloaded["no_range"], RouteModeHTTPXFull, 0, nowUnix) < 0 {
		t.Fatal("no_range should remain valid for httpx_full")
	}
	if ScoreForMode(reloaded["poison"], RouteModeHTTPXFull, 0, nowUnix) >= 0 {
		t.Fatal("circuit-opened mirror must return -1")
	}
}

func TestHealthStore_LayoutPersistenceWithinStateLimit(t *testing.T) {
	if maxHealthStoreBytes > filesystem.MaxStateFileBytes {
		t.Fatalf("maxHealthStoreBytes = %d, exceeds filesystem.MaxStateFileBytes (%d)", maxHealthStoreBytes, filesystem.MaxStateFileBytes)
	}
	clock := newFakeProbeClock()
	root := t.TempDir()
	layout, err := config.NewLayout(root, root)
	if err != nil {
		t.Fatalf("config.NewLayout() error = %v", err)
	}
	store := &HealthStore{Layout: layout, Clock: clock.Now}

	ttfb, bw := 85.0, 12.0*1024*1024
	srTrue := true
	store.ApplyUpdates(t.Context(), "direct", []HealthUpdate{
		{MirrorID: "ghfast", OK: true, TTFBMs: &ttfb, BwBps: &bw, SupportsRange: &srTrue},
		{MirrorID: "ghproxy_com", OK: false, Poisoned: true, Reason: "HTML"},
	})

	reloaded := (&HealthStore{Layout: layout, Clock: clock.Now}).SnapshotBucket(t.Context(), "direct")
	if got := reloaded["ghfast"]; got.SuccessCount != 1 || got.SupportsRange == nil || !*got.SupportsRange {
		t.Fatalf("reloaded ghfast = %+v, want persisted healthy metric", got)
	}
	nowUnix := float64(clock.Now().UnixNano()) / 1e9
	if got := reloaded["ghproxy_com"]; !got.IsCircuitOpen(nowUnix) {
		t.Fatalf("reloaded ghproxy_com = %+v, want circuit open", got)
	}
}

func TestHealthStore_ConcurrentIndependentUpdatesPreserveBoth(t *testing.T) {
	clock := newFakeProbeClock()
	root := t.TempDir()
	layout, err := config.NewLayout(root, root)
	if err != nil {
		t.Fatalf("config.NewLayout() error = %v", err)
	}

	start := make(chan struct{})
	var wg sync.WaitGroup
	results := make([]HealthApplyResult, 2)

	ttfbA, bwA := 60.0, 18.0*1024*1024
	srTrue := true
	wg.Add(2)
	go func() {
		defer wg.Done()
		<-start
		storeA := &HealthStore{Layout: layout, Clock: clock.Now}
		results[0] = storeA.ApplyUpdatesResult(t.Context(), "direct", []HealthUpdate{
			{MirrorID: "mirror_a", OK: true, TTFBMs: &ttfbA, BwBps: &bwA, SupportsRange: &srTrue},
		})
	}()
	go func() {
		defer wg.Done()
		<-start
		storeB := &HealthStore{Layout: layout, Clock: clock.Now}
		results[1] = storeB.ApplyUpdatesResult(t.Context(), "direct", []HealthUpdate{
			{MirrorID: "mirror_b", OK: false, Poisoned: true, Reason: "HTML"},
		})
	}()
	close(start)
	wg.Wait()

	for i, res := range results {
		if !res.Persisted || res.Err != nil {
			t.Fatalf("concurrent writer %d persisted=%v err=%v, want persisted=true err=nil", i, res.Persisted, res.Err)
		}
	}

	reloaded := (&HealthStore{Layout: layout, Clock: clock.Now}).SnapshotBucket(t.Context(), "direct")
	if got := reloaded["mirror_a"]; got.SuccessCount != 1 || got.SupportsRange == nil || !*got.SupportsRange {
		t.Fatalf("reloaded mirror_a = %+v, want persisted success", got)
	}
	nowUnix := float64(clock.Now().UnixNano()) / 1e9
	if got := reloaded["mirror_b"]; !got.IsCircuitOpen(nowUnix) || got.FailureCount != 1 {
		t.Fatalf("reloaded mirror_b = %+v, want persisted poisoned circuit open", got)
	}
}

func TestHealthStore_LockContentionReportsNotPersistedWithoutClobbering(t *testing.T) {
	clock := newFakeProbeClock()
	root := t.TempDir()
	layout, err := config.NewLayout(root, root)
	if err != nil {
		t.Fatalf("config.NewLayout() error = %v", err)
	}
	store := &HealthStore{Layout: layout, Clock: clock.Now, LockWait: 40 * time.Millisecond}

	ttfb := 50.0
	initial := store.ApplyUpdatesResult(t.Context(), "direct", []HealthUpdate{
		{MirrorID: "existing", OK: true, TTFBMs: &ttfb},
	})
	if !initial.Persisted {
		t.Fatalf("initial write persisted=false err=%v, want true", initial.Err)
	}

	lockFile, err := filesystem.TryLockFile(layout.MirrorHealthFile() + ".lock")
	if err != nil {
		t.Fatalf("TryLockFile() error = %v", err)
	}
	defer func() { _ = lockFile.Close() }()

	contended := store.ApplyUpdatesResult(t.Context(), "direct", []HealthUpdate{
		{MirrorID: "pending_only", OK: true, TTFBMs: &ttfb},
	})
	if contended.Persisted || contended.Err == nil {
		t.Fatalf("contended write persisted=%v err=%v, want persisted=false and non-nil err", contended.Persisted, contended.Err)
	}
	if contended.Bucket["pending_only"].SuccessCount != 1 {
		t.Fatalf("in-memory bucket missing pending_only: %+v", contended.Bucket)
	}

	// 锁释放后校验磁盘上既有记录完整保留且未被并发写破坏。
	_ = lockFile.Close()
	reloaded := (&HealthStore{Layout: layout, Clock: clock.Now}).SnapshotBucket(t.Context(), "direct")
	if reloaded["existing"].SuccessCount != 1 {
		t.Fatalf("existing record lost after contended write: %+v", reloaded)
	}
	if _, exists := reloaded["pending_only"]; exists {
		t.Fatalf("unpersisted record should not appear on disk: %+v", reloaded)
	}
}

func TestArtifactProber_EndToEnd_PoisonRangeAndMirrorChyanGuard(t *testing.T) {
	payload := make([]byte, 512*1024)
	copy(payload, []byte("PK\x03\x04ZIPARCHIVE"))

	var goodHits atomic.Int32
	goodSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		goodHits.Add(1)
		w.Header().Set("Content-Type", "application/zip")
		if rng := r.Header.Get("Range"); rng == "bytes=0-0" {
			w.Header().Set("Content-Range", fmt.Sprintf("bytes 0-0/%d", len(payload)))
			w.WriteHeader(http.StatusPartialContent)
			_, _ = w.Write(payload[:1])
			return
		}
		w.Header().Set("Content-Range", fmt.Sprintf("bytes 0-%d/%d", len(payload)-1, len(payload)))
		w.WriteHeader(http.StatusPartialContent)
		_, _ = w.Write(payload)
	}))
	defer goodSrv.Close()

	poisonSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("<!DOCTYPE html><html><body>Cloudflare Challenge</body></html>"))
	}))
	defer poisonSrv.Close()

	fakeRangeSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// 声称支持 Range 但实际返回 200 整包
		w.Header().Set("Accept-Ranges", "bytes")
		w.Header().Set("Content-Type", "application/zip")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(payload[:64*1024])
	}))
	defer fakeRangeSrv.Close()

	mcSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(strings.ToLower(r.URL.RawQuery), "cdk=") {
			t.Errorf("MirrorChyan probe MUST NEVER send cdk, got %q", r.URL.RawQuery)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"code":0,"data":{"version_name":"v1.0.0"}}`))
	}))
	defer mcSrv.Close()

	store := &HealthStore{Path: filepath.Join(t.TempDir(), "mirror-health.json")}
	prober := &ArtifactProber{Registry: DefaultArtifactRegistry(), Health: store}

	// 硬校验：包含 cdk= 必须立刻报错拒绝
	if _, err := prober.ProbeAll(context.Background(), ArtifactProbeRequest{
		IncludeMirrorChyan: true,
		MirrorChyanURL:     mcSrv.URL + "?cdk=SECRET",
	}, nil); err == nil {
		t.Fatal("expected MirrorChyan probe with cdk= to be rejected")
	}

	candidates := []ArtifactCandidate{
		{MirrorID: "ghfast", Name: "Good", Category: MirrorCategoryReverseProxy, URL: goodSrv.URL + "/a.zip"},
		{MirrorID: "ghproxy_com", Name: "Poison", Category: MirrorCategoryReverseProxy, URL: poisonSrv.URL + "/a.zip"},
		{MirrorID: "official", Name: "FakeRange", Category: MirrorCategoryOfficial, URL: fakeRangeSrv.URL + "/a.zip"},
	}

	outcomes, err := prober.ProbeAll(context.Background(), ArtifactProbeRequest{
		Candidates:         candidates,
		SampleThroughput:   true,
		ExpectBinary:       true,
		IncludeMirrorChyan: true,
		MirrorChyanURL:     mcSrv.URL + "/latest",
		Timeout:            3 * time.Second,
	}, nil)
	if err != nil {
		t.Fatalf("ProbeAll error = %v", err)
	}
	if len(outcomes) != 4 {
		t.Fatalf("outcomes len = %d, want 4", len(outcomes))
	}

	byID := map[string]ArtifactProbeOutcome{}
	for _, o := range outcomes {
		byID[o.MirrorID] = o
	}
	if !byID["ghfast"].OK || byID["ghfast"].SupportsRange == nil || !*byID["ghfast"].SupportsRange {
		t.Fatalf("good mirror should pass with supports_range=true: %+v", byID["ghfast"])
	}
	if byID["ghproxy_com"].OK || !byID["ghproxy_com"].CircuitOpen {
		t.Fatalf("poisoned mirror must fail and open circuit: %+v", byID["ghproxy_com"])
	}
	if !byID["official"].OK || byID["official"].SupportsRange == nil || *byID["official"].SupportsRange {
		t.Fatalf("fake-range 200 mirror must have supports_range=false: %+v", byID["official"])
	}
	if !byID["mirrorchyan"].OK {
		t.Fatalf("mirrorchyan public probe should succeed: %+v", byID["mirrorchyan"])
	}

	// EnsureFreshForMode：热缓存命中不应再次发网络请求；且 range_zip 只排 ghfast（排除 fakeRange 和 poisoned）
	hitsBefore := goodHits.Load()
	ranked, _, probed, err := prober.EnsureFreshForMode(
		context.Background(),
		ArtifactProbeRequest{
			Candidates:       candidates,
			SampleThroughput: true,
			ExpectBinary:     true,
			Timeout:          3 * time.Second,
		},
		RouteModeRangeZIP,
		30*time.Minute,
		nil,
	)
	if err != nil || probed {
		t.Fatalf("EnsureFreshForMode want cache hit (probed=false, err=nil), got probed=%v err=%v", probed, err)
	}
	if goodHits.Load() != hitsBefore {
		t.Fatal("cache hit must not make additional HTTP requests")
	}
	if len(ranked) != 1 || ranked[0].MirrorID != "ghfast" {
		t.Fatalf("range_zip ranked = %+v, want only ghfast", ranked)
	}

	// 热缓存下包含 cdk= 的 MirrorChyan URL 同样必须被拒绝，不能借缓存绕过校验
	if _, _, _, err := prober.EnsureFreshForMode(
		context.Background(),
		ArtifactProbeRequest{
			Candidates:         candidates,
			IncludeMirrorChyan: true,
			MirrorChyanURL:     mcSrv.URL + "?cdk=SECRET",
			Timeout:            3 * time.Second,
		},
		RouteModeRangeZIP,
		30*time.Minute,
		nil,
	); err == nil {
		t.Fatal("expected EnsureFreshForMode with cdk= to be rejected even on warm cache")
	}
}

func TestProber_RejectsHTMLPoisonOnBinaryWindow(t *testing.T) {
	poison := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("<!DOCTYPE html><html><body>502 Bad Gateway</body></html>"))
	}))
	defer poison.Close()

	plan := probeTestPlan(t, KindUV, []Source{
		probeTestSource(t, KindUV, "poison", poison.URL, true),
	})
	prober := mustProber(t,
		WithProbeClient(trustedClientForServers(t, poison)),
		WithProbeClock(newFakeProbeClock().Now),
	)
	results, err := prober.Probe(
		t.Context(),
		plan,
		ProbeTarget{Kind: KindUV, Path: "0.12.3/uv.zip", WindowBytes: probeTestWindow},
		nil,
	)
	if err != nil {
		t.Fatalf("Probe error = %v", err)
	}
	res := resultByKey(t, results, "poison")
	if res.OK || !res.Poisoned {
		t.Fatalf("expected HTML response to be rejected as poisoned, got %+v", res)
	}
	if got := res.packageFailure(); got != "poisoned" {
		t.Fatalf("packageFailure() = %q, want poisoned", got)
	}
}
