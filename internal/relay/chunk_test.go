package relay

import (
	"bytes"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/AUTO-MAS-Project/AUTO-MAS-Runtime/internal/mirror"
)

const bigWheel = "packages/ab/cd/4567/big-2.0-cp312-cp312-win_amd64.whl"

func chunkedConfig(items []Item, mirrors ...*fakeMirror) Config {
	cfg := packagesConfig(items, mirrors...)
	cfg.ChunkThreshold = 64 << 10
	cfg.ChunkSize = 16 << 10
	return cfg
}

func rangeStart(t *testing.T, spec string) int64 {
	t.Helper()
	spec = strings.TrimPrefix(spec, "bytes=")
	start, err := strconv.ParseInt(strings.SplitN(spec, "-", 2)[0], 10, 64)
	if err != nil {
		t.Fatalf("parse range %q: %v", spec, err)
	}
	return start
}

// 快源失败后，上一轮被降速的源可以接手。此时真正的错误必须结束它的尝试，
// 否则分片调度会不断派回同一段，永远不能退到整件或结束。
func TestChunkPlan_DemotedRetryFailureTerminates(t *testing.T) {
	slow := newFakeMirror(t, true)
	slow.put(bigWheel, testContent(1024, 1))
	slow.behave(bigWheel, mirrorBehavior{status: http.StatusServiceUnavailable})
	cfg := chunkedConfig(nil, slow)
	f := startFixture(t, fixtureOptions{cfg: cfg}, slow)
	e := f.server.fetcher.(*engine)
	upstream := cfg.Upstreams[RoutePackages][0]
	plan := newChunkPlan(f.clock.now)
	plan.slow[upstream.Key] = true
	plan.push(chunk{start: 0, end: 1023})
	file, err := os.CreateTemp(t.TempDir(), "wheel-*.part")
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	spec := fileSpec{key: fileKey{route: RoutePackages, path: bigWheel[len("packages/"):]}}
	e.chunkWorker(t.Context(), spec, upstream, file, plan)
	next := e.rangeSources(t.Context(), RoutePackages, plan)
	if len(next) != 0 || plan.remaining() != 1 || len(plan.attempts) != 1 || plan.attempts[0].HTTPStatus != http.StatusServiceUnavailable {
		t.Fatalf("retried slow source still eligible or missing failure: next=%+v pending=%d attempts=%+v", next, plan.remaining(), plan.attempts)
	}
}

// 判慢时写锁被占用，发布时已经解锁。贡献最多的源可计入统计，但不能据此成为首选。
func TestChunkPlan_SlowContributorDoesNotBecomePreferred(t *testing.T) {
	cfg := chunkedConfig(nil, newFakeMirror(t, true))
	h := relayPackageHistory(t)
	h.Remember(t.Context(), "ustc", "")
	cfg.PackageHistory = h
	f := startFixture(t, fixtureOptions{cfg: cfg})
	e := f.server.fetcher.(*engine)
	plan := newChunkPlan(f.clock.now)
	plan.credit("pypi", 4096)
	plan.credit("aliyun", 1024)
	plan.slow["pypi"] = true
	spec := fileSpec{key: fileKey{route: RoutePackages, path: bigWheel[len("packages/"):]}, size: 5120}
	target := filepath.Join(t.TempDir(), "wheel")
	if err := os.WriteFile(target+".part", testContent(5120, 1), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, ok := e.publish(t.Context(), spec, target+".part", target, plan); !ok {
		t.Fatal("publish failed")
	}
	if got := h.Snapshot(t.Context()).LastSuccessfulSource; got != "ustc" {
		t.Fatalf("slow contributor replaced the preferred source: %q", got)
	}
	if got := f.server.Summary().BySource["pypi"]; got != 4096 {
		t.Fatalf("delivered bytes lost: %d", got)
	}
	// 另一文件恰好完成时，进程内刚降级的慢源仍不能覆盖首选。
	e.demoteUpstream(RoutePackages, "pypi")
	other := newChunkPlan(f.clock.now)
	other.credit("pypi", 5120)
	spec.key.path = wheelPath[len("packages/"):]
	if err := os.WriteFile(target+".part", testContent(5120, 2), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, ok := e.publish(t.Context(), spec, target+".part", target+"2", other); !ok {
		t.Fatal("second publish failed")
	}
	if got := h.Snapshot(t.Context()).LastSuccessfulSource; got != "ustc" {
		t.Fatalf("concurrent file promoted a locally demoted source: %q", got)
	}
}

func TestFetch_ChunksAcrossRangeSources(t *testing.T) {
	content := testContent(8<<20, 7)
	item := itemFor(bigWheel[len("packages/"):], content)
	mirrors := make([]*fakeMirror, 0, 4)
	gates := make([]chan struct{}, 0, 4)
	entered := make(chan struct{}, 64)
	for i := 0; i < 4; i++ {
		mirror := newFakeMirror(t, true)
		mirror.put(bigWheel, content)
		gate := make(chan struct{})
		mirror.behave(bigWheel, mirrorBehavior{gate: gate, entered: entered})
		mirrors = append(mirrors, mirror)
		gates = append(gates, gate)
	}
	cfg := packagesConfig([]Item{item}, mirrors...)
	cfg.PackageHistory = &mirror.PackageHistory{}
	fixture := startFixture(t, fixtureOptions{cfg: cfg}, mirrors...)

	results := fixture.getAsync(relayPath(bigWheel))
	// barrier：四个 worker 各自拿到第一片并到达上游后才放行，保证每个源都至少服务一片。
	for i := 0; i < 4; i++ {
		awaitSignal(t, entered, "worker entry at upstream")
	}
	for _, gate := range gates {
		close(gate)
	}
	result := awaitResult(t, results, "chunked response")
	if result.err != nil || result.status != http.StatusOK {
		t.Fatalf("result = %+v, want 200", result)
	}
	if !bytes.Equal(result.body, content) {
		t.Fatalf("assembled body mismatch (%d bytes, want %d)", len(result.body), len(content))
	}
	summary := fixture.server.Summary()
	var total int64
	for i, mirror := range mirrors {
		key := string(rune('a' + i))
		served := 0
		for _, request := range mirror.recorded() {
			if request.path != bigWheel {
				continue
			}
			if request.rangeSpec == "" {
				t.Errorf("mirror %s got a request without Range: %+v", key, request)
			}
			served++
		}
		if served == 0 {
			t.Errorf("mirror %s served no chunks", key)
		}
		if summary.BySource[key] <= 0 {
			t.Errorf("bySource[%s] = %d, want > 0", key, summary.BySource[key])
		}
		total += summary.BySource[key]
	}
	if total != int64(len(content)) || summary.Files != 1 || summary.Bytes != int64(len(content)) {
		t.Errorf("summary = %+v, want %d bytes across sources", summary, len(content))
	}
	final := fixture.progress.snapshot()
	if len(final) == 0 || final[len(final)-1].Received != int64(len(content)) || final[len(final)-1].Source == "" {
		t.Errorf("final progress = %+v, want received=%d with a source", final, len(content))
	}
}

func TestFetch_ChunkChecksumRetriesIndividually(t *testing.T) {
	content := testContent(128<<10, 71)
	bad, good := newFakeMirror(t, true), newFakeMirror(t, true)
	paths := []string{bigWheel, wheelPath}
	var items []Item
	for _, path := range paths {
		items = append(items, itemFor(strings.TrimPrefix(path, "packages/"), content))
		bad.put(path, content)
		good.put(path, content)
	}
	cfg := chunkedConfig(items, bad, good)
	cfg.PackageHistory = relayPackageHistory(t)
	cfg.Upstreams[RoutePackages][0].Key = "pypi"
	cfg.Upstreams[RoutePackages][1].Key = "aliyun"
	f := startFixture(t, fixtureOptions{cfg: cfg}, bad, good)
	for i, path := range paths {
		entered, gate := make(chan struct{}, 2), make(chan struct{})
		bad.behave(path, mirrorBehavior{entered: entered, gate: gate, corrupt: true})
		good.behave(path, mirrorBehavior{entered: entered, gate: gate})
		results := f.getAsync(relayPath(path))
		awaitSignal(t, entered, "first contributor")
		awaitSignal(t, entered, "second contributor")
		close(gate)
		got := awaitResult(t, results, "single source retry")
		if got.err != nil || got.status != http.StatusOK || !bytes.Equal(got.body, content) {
			t.Fatalf("attempt %d: status=%d size=%d err=%v", i, got.status, len(got.body), got.err)
		}
		if n := len(f.server.fetcher.(*engine).routeUpstreams(t.Context(), RoutePackages)); n != 2-i {
			t.Fatalf("after %d verified mismatches %d upstreams remain", i+1, n)
		}
	}
	state := cfg.PackageHistory.Snapshot(t.Context())
	if len(state.Sources) != 0 || state.LastSuccessfulSource != "aliyun" {
		t.Fatalf("checksum mismatch persisted: %+v", state)
	}
	if summary := f.server.Summary(); summary.BySource["pypi"] != 0 || summary.BySource["aliyun"] != 2*int64(len(content)) {
		t.Fatalf("credited invalid bytes: %+v", summary)
	}
}

func TestFetch_PackageRangeIgnoredFallsBackToWhole(t *testing.T) {
	content := testContent(128<<10, 7)
	a, b := newFakeMirror(t, false), newFakeMirror(t, false)
	a.put(bigWheel, content)
	b.put(bigWheel, content)
	cfg := chunkedConfig([]Item{itemFor(bigWheel[len("packages/"):], content)}, a, b)
	cfg.PackageHistory = relayPackageHistory(t)
	// 探测的 wheel 支持 Range，不保证本次请求的资源也会返回 206。
	for i := range cfg.Upstreams[RoutePackages] {
		cfg.Upstreams[RoutePackages][i].AcceptRange = true
	}
	f := startFixture(t, fixtureOptions{cfg: cfg}, a, b)
	resp, got := f.get(t, relayPath(bigWheel))
	if resp.StatusCode != http.StatusOK || !bytes.Equal(got, content) {
		t.Fatalf("status=%d, bytes=%d, want a verified whole download", resp.StatusCode, len(got))
	}
	requests := a.recorded()
	if len(requests) != 2 || requests[0].rangeSpec == "" || requests[1].rangeSpec != "" || len(b.recorded()) != 1 {
		t.Fatalf("want a single full retry in artifact order, got %v / %v", requests, b.recorded())
	}
}

func TestFetch_ChunkFailureRequeues(t *testing.T) {
	content := testContent(256<<10, 8)
	item := itemFor(bigWheel[len("packages/"):], content)
	flaky := newFakeMirror(t, true)
	flaky.put(bigWheel, content)
	flaky.behave(bigWheel, mirrorBehavior{failRangesFrom: 64 << 10})
	steady := newFakeMirror(t, true)
	steady.put(bigWheel, content)
	failed := make(chan struct{})
	steady.behave(bigWheel, mirrorBehavior{gate: failed})
	logs := &logRecorder{}
	var release sync.Once
	fixture := startFixture(t, fixtureOptions{
		cfg: chunkedConfig([]Item{item}, flaky, steady),
		deps: Deps{Logger: func(level, message string, fields map[string]any) {
			logs.record(level, message, fields)
			// 先确认故障源确实失败，快源才继续，避免它提前拿完余下分片。
			if fields["source"] == "a" && fields["outcome"] == OutcomeHTTPStatus {
				release.Do(func() { close(failed) })
			}
		}},
	}, flaky, steady)

	result := awaitResult(t, fixture.getAsync(relayPath(bigWheel)), "response after requeued chunk")
	if result.err != nil || result.status != http.StatusOK {
		t.Fatalf("result = %+v, want 200", result)
	}
	body := result.body
	if !bytes.Equal(body, content) {
		t.Fatalf("assembled body mismatch (%d bytes, want %d)", len(body), len(content))
	}
	failedRanges := 0
	for _, request := range flaky.recorded() {
		if request.path == bigWheel && request.rangeSpec != "" && rangeStart(t, request.rangeSpec) >= 64<<10 {
			failedRanges++
		}
	}
	if failedRanges != 1 {
		t.Errorf("flaky mirror failing-range requests = %d, want exactly 1 (worker exits after first failure)", failedRanges)
	}
	if got := logs.outcomes("a"); len(got) != 1 || got[0] != OutcomeHTTPStatus {
		t.Errorf("outcomes for a = %v, want [http_status]", got)
	}
	summary := fixture.server.Summary()
	if summary.BySource["a"]+summary.BySource["b"] != int64(len(content)) || summary.BySource["b"] < 192<<10 {
		t.Errorf("bySource = %v, want b to serve every chunk from 64 KiB on", summary.BySource)
	}
	if len(summary.Failures) != 0 {
		t.Errorf("failures = %v, want none", summary.Failures)
	}
}

func TestFetch_ChunkSourcesExhaustedFallsBackToSingleStream(t *testing.T) {
	content := testContent(256<<10, 9)
	item := itemFor(bigWheel[len("packages/"):], content)
	rangeA := newFakeMirror(t, true)
	rangeA.put(bigWheel, content)
	rangeA.behave(bigWheel, mirrorBehavior{failRangesFrom: 32 << 10})
	rangeB := newFakeMirror(t, true)
	rangeB.put(bigWheel, content)
	rangeB.behave(bigWheel, mirrorBehavior{failRangesFrom: 32 << 10})
	plain := newFakeMirror(t, false)
	plain.put(bigWheel, content)
	fixture := startFixture(t, fixtureOptions{cfg: chunkedConfig([]Item{item}, rangeA, rangeB, plain)}, rangeA, rangeB, plain)

	response, body := fixture.get(t, relayPath(bigWheel))
	if response.StatusCode != http.StatusOK || !bytes.Equal(body, content) {
		t.Fatalf("status = %d body %d bytes, want 200 with %d bytes", response.StatusCode, len(body), len(content))
	}
	plainRequests := plain.recorded()
	if len(plainRequests) != 1 || plainRequests[0].rangeSpec != "" || plainRequests[0].method != http.MethodGet {
		t.Fatalf("plain mirror requests = %+v, want one full GET", plainRequests)
	}
	summary := fixture.server.Summary()
	if summary.BySource["c"] != int64(len(content)) || summary.Files != 1 {
		t.Errorf("summary = %+v, want the whole file credited to c", summary)
	}
}

func TestFetch_NoRangeSupportUsesSingleStream(t *testing.T) {
	content := testContent(256<<10, 10)
	item := itemFor(bigWheel[len("packages/"):], content)
	ranged := newFakeMirror(t, true)
	ranged.put(bigWheel, content)
	plain := newFakeMirror(t, false)
	plain.put(bigWheel, content)
	fixture := startFixture(t, fixtureOptions{cfg: chunkedConfig([]Item{item}, ranged, plain)}, ranged, plain)

	response, body := fixture.get(t, relayPath(bigWheel))
	if response.StatusCode != http.StatusOK || !bytes.Equal(body, content) {
		t.Fatalf("status = %d body %d bytes, want 200 with %d bytes", response.StatusCode, len(body), len(content))
	}
	requests := ranged.recorded()
	if len(requests) != 1 || requests[0].rangeSpec != "" {
		t.Errorf("ranged mirror requests = %+v, want exactly one request without Range", requests)
	}
	if got := plain.countAll(); got != 0 {
		t.Errorf("plain mirror requests = %d, want 0", got)
	}
}
