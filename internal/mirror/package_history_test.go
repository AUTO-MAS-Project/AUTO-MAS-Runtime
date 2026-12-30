package mirror

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/AUTO-MAS-Project/AUTO-MAS-Runtime/internal/config"
	"github.com/AUTO-MAS-Project/AUTO-MAS-Runtime/internal/filesystem"
)

func testPackageHistory(t *testing.T) PackageHistory {
	t.Helper()
	root := t.TempDir()
	layout, err := config.NewLayout(root, root)
	if err != nil {
		t.Fatal(err)
	}
	return PackageHistory{Layout: layout, Policy: rankerTestPolicy(t, PolicySpec{})}
}

func writePackageHistory(t *testing.T, h PackageHistory, content string) {
	t.Helper()
	if err := os.MkdirAll(h.Layout.StateDir(), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(h.Layout.PyPISourceFile(), []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestPackageHistory_Snapshot(t *testing.T) {
	h := testPackageHistory(t)
	for _, tc := range []struct{ name, input, want string }{
		{"v1", `{"lastSuccessfulSource":"aliyun"}`, "aliyun"},
		{"v1 ignores sources", `{"schemaVersion":1,"lastSuccessfulSource":"aliyun","sources":["pypi"]}`, "aliyun"},
		{"v2 rejects malformed sources", `{"schemaVersion":2,"lastSuccessfulSource":"aliyun","sources":["pypi"]}`, ""},
		{"v2", `{"schemaVersion":2,"lastSuccessfulSource":"ustc","sources":{}}`, "ustc"},
		{"unknown", `{"lastSuccessfulSource":"https://private.example/simple"}`, ""},
		{"invalid unknown entry", `{"schemaVersion":2,"lastSuccessfulSource":"ustc","sources":{"unknown":{"probedAt":"not a time"}}}`, "ustc"},
		{"future", `{"schemaVersion":3,"lastSuccessfulSource":"pypi"}`, ""},
		{"corrupt", `{"lastSuccessfulSource":"pypi"`, ""},
		{"within limit", `{"lastSuccessfulSource":"pypi"}` + strings.Repeat(" ", 2048), "pypi"},
		{"over limit", `{"lastSuccessfulSource":"pypi"}` + strings.Repeat(" ", 16<<10), ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			writePackageHistory(t, h, tc.input)
			if got := h.Snapshot(t.Context()).LastSuccessfulSource; got != tc.want {
				t.Fatalf("preferred = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestPackageHistory_UnknownSchemaIsReadOnly(t *testing.T) {
	h := testPackageHistory(t)
	for _, newer := range []string{
		`{"schemaVersion":3,"lastSuccessfulSource":"ustc"}`,
		`{"schemaVersion":3,"sources":["aliyun"]}`,
		`{"lastSuccessfulSource":{"key":"ustc"},"sources":[],"schemaVersion":3}`,
	} {
		writePackageHistory(t, h, newer)
		h.Remember(t.Context(), "pypi", "")
		h.RecordFailure(t.Context(), "tencent", "", "slow")
		if raw, err := os.ReadFile(h.Layout.PyPISourceFile()); err != nil || string(raw) != newer {
			t.Fatalf("older reader replaced unsupported state: %s, %v", raw, err)
		}
	}
}

func TestPackageHistory_WriteRetainsOnlySafeHealth(t *testing.T) {
	h := testPackageHistory(t)
	h.Clock = func() time.Time { return time.Date(2026, 12, 29, 6, 1, 0, 0, time.UTC) }
	writePackageHistory(t, h, `{"schemaVersion":2,"lastSuccessfulSource":"pypi","sources":{
		"aliyun":{"ttfbMs":85,"bytesPerSecond":2500000,"probedAt":"2026-12-29T06:00:00Z","url":"https://private.example"},
		"ustc":{"probedAt":"not a time"},
		"https://private.example":{"bytesPerSecond":1500},
		"tencent":{"lastFailureKind":"https://private.example"}
	}}`)
	h.Remember(t.Context(), "ustc", "https://pypi.mirrors.ustc.edu.cn/simple")
	data, err := os.ReadFile(h.Layout.PyPISourceFile())
	if err != nil {
		t.Fatal(err)
	}
	var got struct {
		SchemaVersion        int
		LastSuccessfulSource string
		Sources              map[string]struct{ TTFBMs, BytesPerSecond int64 }
	}
	if err := json.Unmarshal(data, &got); err != nil {
		t.Fatal(err)
	}
	if s := got.Sources["aliyun"]; s.TTFBMs != 85 || s.BytesPerSecond != 2500000 || got.SchemaVersion != 2 ||
		got.LastSuccessfulSource != "ustc" || len(got.Sources) != 1 || strings.Contains(string(data), "private") {
		t.Fatalf("saved %s, want v2 with only built-in health and ustc", data)
	}
}

func TestPackageHistory_LockContention(t *testing.T) {
	h := testPackageHistory(t)
	const original = `{"lastSuccessfulSource":"pypi"}`
	writePackageHistory(t, h, original)
	lock, err := filesystem.TryLockFile(h.Layout.PyPISourceFile() + ".lock")
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()
	result := make(chan string, 1)
	go func() {
		h.Remember(t.Context(), "tencent", "")
		result <- h.Snapshot(t.Context()).LastSuccessfulSource
	}()
	select {
	case got := <-result:
		if got != "pypi" {
			t.Errorf("read %q under contention, want previous snapshot", got)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("history waited for the lock")
	}
	if data, err := os.ReadFile(h.Layout.PyPISourceFile()); err != nil || string(data) != original {
		t.Fatalf("locked state = %s, %v, want unchanged", data, err)
	}
	if _, err := os.Stat(filepath.Join(h.Layout.StateDir(), "pypi-source.lock")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("unexpected second lock: %v", err)
	}
}

func TestPackageHistory_Orders(t *testing.T) {
	h := testPackageHistory(t)
	now := time.Date(2026, 12, 29, 6, 0, 0, 0, time.UTC)
	h.Clock = func() time.Time { return now }
	writePackageHistory(t, h, `{"schemaVersion":2,"lastSuccessfulSource":"ustc","sources":{
		"pypi":{"ttfbMs":300,"bytesPerSecond":900000,"probedAt":"2026-12-29T05:59:00Z"},
		"aliyun":{"ttfbMs":90,"bytesPerSecond":2000000,"probedAt":"2026-12-29T05:59:00Z"},
		"tencent":{"ttfbMs":80,"bytesPerSecond":2000000,"probedAt":"2026-12-29T05:59:00Z"},
		"tsinghua":{"ttfbMs":60,"bytesPerSecond":500000,"probedAt":"2026-12-29T05:59:00Z"},
		"ustc":{"ttfbMs":50,"bytesPerSecond":5000000,"probedAt":"2026-12-29T05:30:00Z"},
		"huawei":{"cooldownUntil":"2026-12-29T06:05:00Z","lastFailureKind":"slow"}
	}}`)
	for _, tc := range []struct {
		name                string
		policy              PolicySpec
		metadata, artifacts string
	}{
		{"defaults", PolicySpec{}, "pypi,tsinghua,tencent,aliyun,ustc,huawei", "tencent,aliyun,pypi,tsinghua,ustc,huawei"},
		{"pinned", PolicySpec{Preferred: map[Kind]string{KindPackageIndex: "huawei"}}, "huawei,pypi,tsinghua,tencent,aliyun,ustc", "huawei,tencent,aliyun,pypi,tsinghua,ustc"},
		{"only", PolicySpec{MirrorOnly: true}, "tsinghua,tencent,aliyun,ustc,huawei", "tencent,aliyun,tsinghua,ustc,huawei"},
		{"offline", PolicySpec{Offline: true}, "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h.Policy = rankerTestPolicy(t, tc.policy)
			base, err := BuildPlan(mustDefaultCatalog(t), h.Policy, KindPackageIndex)
			if err != nil {
				t.Fatal(err)
			}
			before := base.Seal()
			meta := h.OrderMetadata(t.Context(), base)
			artifacts := h.Plans(t.Context(), base).Artifacts
			if !validPlan(meta) || !validPlan(artifacts) || !validPlan(base) || before != base.Seal() ||
				planKeys(meta) != tc.metadata || planKeys(artifacts) != tc.artifacts {
				t.Fatalf("got %s / %s, want %s / %s", planKeys(meta), planKeys(artifacts), tc.metadata, tc.artifacts)
			}
		})
	}
}

func TestPackageHistory_SlowDoesNotBecomePreferred(t *testing.T) {
	h := testPackageHistory(t)
	now := time.Date(2026, 12, 29, 6, 0, 0, 0, time.UTC)
	h.Clock = func() time.Time { return now }
	writePackageHistory(t, h, `{"schemaVersion":2,"lastSuccessfulSource":"tencent","sources":{"pypi":{
		"cooldownUntil":"2026-12-29T06:05:00Z","lastFailureKind":"slow"}}}`)
	h.Remember(t.Context(), "pypi", "")
	base, err := BuildPlan(mustDefaultCatalog(t), h.Policy, KindPackageIndex)
	if err != nil {
		t.Fatal(err)
	}
	plans := h.Plans(t.Context(), base)
	if h.Snapshot(t.Context()).LastSuccessfulSource != "tencent" || !strings.HasSuffix(planKeys(plans.Artifacts), ",pypi") || !strings.HasSuffix(planKeys(plans.Metadata), ",pypi") {
		t.Fatalf("slow download became preferred: %+v", h.Snapshot(t.Context()))
	}
	now = now.Add(5 * time.Minute)
	if got := h.OrderMetadata(t.Context(), base).Sources()[0].Key(); got != "pypi" {
		t.Fatalf("after cooldown got %s, want pypi", got)
	}
	h.Remember(t.Context(), "pypi", "")
	if got := h.Snapshot(t.Context()).LastSuccessfulSource; got != "pypi" {
		t.Fatalf("recovered preferred = %q", got)
	}
}

func TestPackageHistory_FutureDatesCannotPinSources(t *testing.T) {
	h := testPackageHistory(t)
	now := time.Date(2026, 12, 29, 6, 0, 0, 0, time.UTC)
	h.Clock = func() time.Time { return now }
	writePackageHistory(t, h, `{"schemaVersion":2,"sources":{
		"pypi":{"probedAt":"2099-01-01T00:00:00Z","bytesPerSecond":1,"cooldownUntil":"2099-01-01T00:05:00Z","lastFailureKind":"slow"},
		"aliyun":{"cooldownUntil":"2099-01-01T00:02:00Z","lastFailureKind":"timeout"},
		"ustc":{"cooldownUntil":"2026-12-29T06:02:00Z"},
		"tencent":{"cooldownUntil":"2099-01-01T00:02:00Z"}
	}}`)
	catalog := mustDefaultCatalog(t)
	pypi, _ := catalog.Source(KindPackageIndex, "pypi")
	h.RecordProbe(t.Context(), []ProbeResult{{Source: pypi, OK: true, BytesPerSecond: 1234567}})
	got := h.Snapshot(t.Context())
	if src := got.Sources["pypi"]; !src.ProbedAt.Equal(now) || src.BytesPerSecond != 1234567 || !src.CooldownUntil.IsZero() || !got.Sources["aliyun"].CooldownUntil.IsZero() {
		t.Fatalf("impossible cache times blocked fresh probe or disabled sources: %+v", got)
	}
	if !got.Sources["ustc"].CooldownUntil.Equal(now.Add(2*time.Minute)) || !got.Sources["tencent"].CooldownUntil.IsZero() {
		t.Fatalf("cooldown without an optional reason must still be bounded: %+v", got)
	}
}

func TestPackageHistory_Cooldown(t *testing.T) {
	h := testPackageHistory(t)
	now := time.Date(2026, 12, 29, 6, 0, 0, 0, time.UTC)
	h.Clock = func() time.Time { return now }
	h.Remember(t.Context(), "tencent", "")
	for _, tc := range []struct {
		name, key string
		delay     time.Duration
	}{
		{"timeout", "tsinghua", 2 * time.Minute},
		{"connection", "aliyun", 2 * time.Minute},
		{"http_429", "ustc", 2 * time.Minute},
		{"http_5xx", "huawei", 2 * time.Minute},
		{"slow", "pypi", 5 * time.Minute},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h.RecordFailure(t.Context(), tc.key, "", tc.name)
			got := h.Snapshot(t.Context()).Sources[tc.key]
			if got.LastFailureKind != tc.name || !got.CooldownUntil.Equal(now.Add(tc.delay)) {
				t.Fatalf("got %+v, want %s for %s", got, tc.name, tc.delay)
			}
		})
	}
	h.RecordFailure(t.Context(), "tencent", "https://private.example/simple", "timeout")
	h.RecordFailure(t.Context(), "tencent", "", "sha256")
	h.RecordFailure(t.Context(), "pypi", "", "timeout")
	snapshot := h.Snapshot(t.Context())
	if len(snapshot.Sources) != 5 || snapshot.LastSuccessfulSource != "tencent" || snapshot.Sources["pypi"].LastFailureKind != "slow" {
		t.Fatalf("stale or private failure changed history: %+v", snapshot)
	}
}

func TestPackageHistory_CleansExpiredFailure(t *testing.T) {
	h := testPackageHistory(t)
	now := time.Date(2026, 12, 29, 6, 0, 0, 0, time.UTC)
	h.Clock = func() time.Time { return now }
	writePackageHistory(t, h, `{"schemaVersion":2,"sources":{
		"aliyun":{"probedAt":"2026-12-29T05:59:00Z","bytesPerSecond":500000,"ttfbMs":25,"lastFailureKind":"next-version"},
		"pypi":{"probedAt":"2026-12-29T05:59:00Z","bytesPerSecond":600000,"lastFailureKind":"slow","cooldownUntil":"2026-12-29T06:00:00Z"}
	}}`)
	state := h.Snapshot(t.Context()).Sources
	if s := state["pypi"]; !s.CooldownUntil.IsZero() || s.LastFailureKind != "" || s.BytesPerSecond != 600000 {
		t.Errorf("expired failure still visible or speed lost: %+v", s)
	}
	if s := state["aliyun"]; s.LastFailureKind != "" || s.TTFBMs != 25 || s.BytesPerSecond != 500000 || s.ProbedAt.IsZero() {
		t.Errorf("unknown failure discarded valid measurement: %+v", s)
	}
	pypi, _ := mustDefaultCatalog(t).Source(KindPackageIndex, "pypi")
	h.RecordProbe(t.Context(), []ProbeResult{{Source: pypi, OK: true, BytesPerSecond: 700000}})
	if data, err := os.ReadFile(h.Layout.PyPISourceFile()); err != nil || strings.Contains(string(data), "lastFailureKind") || strings.Contains(string(data), "cooldownUntil") {
		t.Errorf("stale failure persisted: %s, %v", data, err)
	}
}

func TestPackageHistory_ProbeSummary(t *testing.T) {
	h := testPackageHistory(t)
	now := time.Date(2026, 12, 29, 6, 0, 0, 0, time.UTC)
	h.Clock = func() time.Time { return now }
	catalog := mustDefaultCatalog(t)
	base, err := BuildPlan(catalog, h.Policy, KindPackageIndex)
	if err != nil {
		t.Fatal(err)
	}
	pypi, _ := catalog.Source(KindPackageIndex, "pypi")
	tencent, _ := catalog.Source(KindPackageIndex, "tencent")
	aliyun, _ := catalog.Source(KindPackageIndex, "aliyun")
	h.RecordFailure(t.Context(), "pypi", "", "slow")
	h.RecordProbe(t.Context(), []ProbeResult{
		{Source: pypi, OK: true, TTFB: 30 * time.Millisecond, BytesPerSecond: 9000000},
		{Source: tencent, OK: true, TTFB: 40 * time.Millisecond, BytesPerSecond: 5000000},
		{Source: aliyun, Err: errProbeBudgetExceeded},
	})
	got := h.Plans(t.Context(), base)
	if got.HasRecentProbe || got.State["pypi"].LastFailureKind != "slow" || got.State["aliyun"].LastFailureKind != "timeout" || got.State["tencent"].TTFBMs != 40 || !got.State["tencent"].ProbedAt.Equal(now) || got.Artifacts.Sources()[0].Key() != "tencent" {
		t.Fatalf("probe order %s, health %+v", planKeys(got.Artifacts), got.State)
	}
	now = now.Add(time.Second)
	var all []ProbeResult
	for _, src := range base.Sources() {
		all = append(all, ProbeResult{Source: src, OK: true, BytesPerSecond: 1 << 20, AcceptRanges: src.Official()})
	}
	h.RecordProbe(t.Context(), all)
	if !h.Plans(t.Context(), base).HasRecentProbe {
		t.Fatal("cooling one source triggered a redundant full probe")
	}
	now = now.Add(PackageSlowCooldown)
	if !h.Plans(t.Context(), base).HasRecentProbe {
		t.Fatal("complete snapshot with known Range capabilities should be reused")
	}
	now = now.Add(10*time.Minute + time.Second)
	if h.Plans(t.Context(), base).HasRecentProbe {
		t.Fatal("expired probe reused")
	}
}

func TestPackageHistory_ProbeCoverageFollowsPolicy(t *testing.T) {
	h := testPackageHistory(t)
	catalog := mustDefaultCatalog(t)
	full, err := BuildPlan(catalog, h.Policy, KindPackageIndex)
	if err != nil {
		t.Fatal(err)
	}
	only := h
	only.Policy = rankerTestPolicy(t, PolicySpec{MirrorOnly: true})
	restricted, err := BuildPlan(catalog, only.Policy, KindPackageIndex)
	if err != nil {
		t.Fatal(err)
	}
	var probes []ProbeResult
	for _, source := range restricted.Sources() {
		probes = append(probes, ProbeResult{Source: source, OK: true, BytesPerSecond: 1 << 20, AcceptRanges: source.Key() == "tencent"})
	}
	snapshot := only.RecordProbe(t.Context(), probes)
	if !only.Plans(t.Context(), restricted).HasRecentProbe || h.Plans(t.Context(), full).HasRecentProbe {
		t.Fatal("mirror-only snapshot incorrectly applied to a different source list")
	}
	// 成功但没有 Range 标志的旧摘要需要补测。明确不支持的 false 则是完整记录。
	state := snapshot.Sources["aliyun"]
	state.AcceptRanges = nil
	snapshot.Sources["aliyun"] = state
	data, err := json.Marshal(snapshot)
	if err != nil {
		t.Fatal(err)
	}
	writePackageHistory(t, only, string(data))
	plans := only.Plans(t.Context(), restricted)
	if plans.HasRecentProbe || plans.AcceptRanges["aliyun"] || !plans.AcceptRanges["tencent"] {
		t.Fatalf("unknown Range should trigger a probe without losing known capabilities: recent=%v, ranges=%v", plans.HasRecentProbe, plans.AcceptRanges)
	}
}

func TestPackageHistory_RecentProbeNeedsOneHealthySource(t *testing.T) {
	h := testPackageHistory(t)
	now := time.Unix(1, 0)
	h.Clock = func() time.Time { return now }
	base, err := BuildPlan(mustDefaultCatalog(t), h.Policy, KindPackageIndex)
	if err != nil {
		t.Fatal(err)
	}
	var probes []ProbeResult
	for _, src := range base.Sources() {
		if src.Key() == "aliyun" {
			probes = append(probes, ProbeResult{Source: src, OK: true, BytesPerSecond: 1 << 20})
		} else {
			probes = append(probes, ProbeResult{Source: src, Err: errProbeBudgetExceeded})
		}
	}
	h.RecordProbe(t.Context(), probes)
	now = now.Add(10 * time.Second)
	if !h.Plans(t.Context(), base).HasRecentProbe {
		t.Fatal("recent failed probes triggered a redundant full probe")
	}
	h.RecordFailure(t.Context(), "aliyun", "", "slow")
	if h.Plans(t.Context(), base).HasRecentProbe {
		t.Fatal("no healthy source left, want a fresh probe")
	}
	now = now.Add(PackageSlowCooldown)
	if !h.Plans(t.Context(), base).HasRecentProbe {
		t.Fatal("healthy source did not return after cooldown")
	}
	// 单个制品缺失不能抹掉其他制品实测的整源能力。
	aliyun, _ := mustDefaultCatalog(t).Source(KindPackageIndex, "aliyun")
	h.RecordProbe(t.Context(), []ProbeResult{{Source: aliyun, httpStatus: 404}})
	if !h.Plans(t.Context(), base).HasRecentProbe {
		t.Fatal("missing wheel erased healthy measurement")
	}
}

func TestPackageHistory_CachedProbeDoesNotExtendTTL(t *testing.T) {
	h := testPackageHistory(t)
	now := time.Date(2026, 12, 29, 6, 0, 0, 0, time.UTC)
	h.Clock = func() time.Time { return now }
	p := &fakeRankerProber{speeds: map[string]int64{"aliyun": 2000000}}
	r, err := NewRanker(mustDefaultCatalog(t), withRankerSourceProber(p), WithRankerCache(NewProbeCache(h.Clock, DefaultProbeCacheTTL)))
	if err != nil {
		t.Fatal(err)
	}
	run := func() {
		t.Helper()
		if _, err := r.ProbePackages(t.Context(), h, "demo.whl"); err != nil {
			t.Fatal(err)
		}
	}
	run()
	first := h.Snapshot(t.Context())
	h.RecordFailure(t.Context(), "aliyun", "", "timeout")
	run()
	if h.Snapshot(t.Context()).Sources["aliyun"].LastFailureKind != "timeout" {
		t.Error("cached success cleared later timeout at the same timestamp")
	}
	now = now.Add(10 * time.Minute)
	run()
	second := h.Snapshot(t.Context())
	if p.probeCalls() != 1 || second.Sources["aliyun"].ProbedAt != first.Sources["aliyun"].ProbedAt || first.Sources["pypi"].LastFailureKind != "connection" || second.Sources["pypi"].LastFailureKind != "" || !second.Sources["pypi"].CooldownUntil.IsZero() {
		t.Fatalf("cached probe changed timestamps or lost failure: first=%+v next=%+v", first, second)
	}
}

func TestPackageHistory_CachedLookupDoesNotWrite(t *testing.T) {
	h := testPackageHistory(t)
	writePackageHistory(t, h, `{"lastSuccessfulSource":"pypi"}`)
	p := &fakeRankerProber{speeds: map[string]int64{"aliyun": 2000000}}
	r, err := NewRanker(mustDefaultCatalog(t), withRankerSourceProber(p))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.ProbePackages(t.Context(), PackageHistory{Policy: h.Policy}, "demo.whl"); err != nil {
		t.Fatal(err)
	}
	plans, err := r.CachedPackages(t.Context(), h)
	if err != nil || p.probeCalls() != 1 || plans.Artifacts.Sources()[0].Key() != "aliyun" {
		t.Fatalf("cached lookup lost order: %+v, %v", plans, err)
	}
	if files, err := os.ReadDir(h.Layout.StateDir()); err != nil || len(files) != 1 {
		t.Errorf("cached lookup created files: %v, %v", files, err)
	}
	if raw, err := os.ReadFile(h.Layout.PyPISourceFile()); err != nil || string(raw) != `{"lastSuccessfulSource":"pypi"}` {
		t.Errorf("cached lookup changed history: %s, %v", raw, err)
	}
}

func TestPackageHistory_OfflineDoesNotTouchState(t *testing.T) {
	h := testPackageHistory(t)
	pin := map[Kind]string{KindPackageIndex: "aliyun"}
	for _, spec := range []PolicySpec{{Offline: true, Preferred: pin}, {Offline: true, MirrorOnly: true}} {
		if _, err := NewPolicy(spec); !errors.Is(err, ErrPolicyRejected) {
			t.Errorf("offline conflict: got %v, want ErrPolicyRejected", err)
		}
	}
	h.Policy = rankerTestPolicy(t, PolicySpec{Offline: true})
	pypi, _ := mustDefaultCatalog(t).Source(KindPackageIndex, "pypi")
	h.Remember(t.Context(), "pypi", "")
	h.RecordProbe(t.Context(), []ProbeResult{{Source: pypi, OK: true, BytesPerSecond: 1}})
	h.RecordFailure(t.Context(), "pypi", "", "slow")
	if state := h.Snapshot(t.Context()); len(state.Sources) != 0 || state.LastSuccessfulSource != "" {
		t.Fatalf("offline state %+v", state)
	}
	if _, err := os.Stat(h.Layout.StateDir()); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("offline created state directory: %v", err)
	}
}

func TestPackageHistory_ProbeDuringLockContention(t *testing.T) {
	h := testPackageHistory(t)
	h.Remember(t.Context(), "ustc", "")
	h.RecordFailure(t.Context(), "pypi", "", "slow")
	before, err := os.ReadFile(h.Layout.PyPISourceFile())
	if err != nil {
		t.Fatal(err)
	}
	lock, err := filesystem.TryLockFile(h.Layout.PyPISourceFile() + ".lock")
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()
	r, err := NewRanker(mustDefaultCatalog(t), WithRankerProbeFunc(func(_ context.Context, plan Plan, _ ProbeTarget, _ func(ProbeResult)) ([]ProbeResult, error) {
		var results []ProbeResult
		for _, src := range plan.Sources() {
			speed, delay := int64(500000), 500*time.Millisecond
			switch src.Key() {
			case "tencent":
				speed = 9000000
			case "aliyun":
				delay = time.Millisecond
			}
			results = append(results, ProbeResult{Source: src, OK: true, BytesPerSecond: speed, TTFB: delay})
		}
		return results, nil
	}))
	if err != nil {
		t.Fatal(err)
	}
	plans, err := r.ProbePackages(t.Context(), h, "test.whl")
	if err != nil {
		t.Fatal(err)
	}
	if plans.Metadata.Sources()[0].Key() != "aliyun" || plans.Artifacts.Sources()[0].Key() != "tencent" || plans.State["tencent"].BytesPerSecond != 9000000 || plans.State["pypi"].LastFailureKind != "slow" {
		t.Fatalf("lock contention leaked throughput order into metadata or lost live results: %s / %s, state=%+v", planKeys(plans.Metadata), planKeys(plans.Artifacts), plans.State)
	}
	if raw, err := os.ReadFile(h.Layout.PyPISourceFile()); err != nil || string(raw) != string(before) {
		t.Fatalf("changed locked cache: %s, %v", raw, err)
	}
}

func TestPackageHistory_ProbeFailureIsArtifactSpecific(t *testing.T) {
	h := testPackageHistory(t)
	catalog := mustDefaultCatalog(t)
	base, err := BuildPlan(catalog, h.Policy, KindPackageIndex)
	if err != nil {
		t.Fatal(err)
	}
	pypi, _ := catalog.Source(KindPackageIndex, "pypi")
	h.Remember(t.Context(), "pypi", "")
	h.RecordProbe(t.Context(), []ProbeResult{{Source: pypi, Err: errProbeHTTPStatus, httpStatus: 404}})
	got := h.Plans(t.Context(), base)
	if got.Metadata.Sources()[0].Key() != "pypi" || !strings.HasSuffix(planKeys(got.Artifacts), ",pypi") || !got.State["pypi"].CooldownUntil.IsZero() {
		t.Fatalf("missing probe wheel reordered index or won download: %s / %s", planKeys(got.Metadata), planKeys(got.Artifacts))
	}
}

func TestPackageIndexOrder(t *testing.T) {
	policy, err := NewPolicy(PolicySpec{})
	if err != nil {
		t.Fatal(err)
	}
	plan, err := BuildPlan(mustDefaultCatalog(t), policy, KindPackageIndex)
	if err != nil {
		t.Fatal(err)
	}
	if got := sourceKeys(plan.Sources()); !slices.Equal(got, []string{"pypi", "aliyun", "tsinghua", "tencent", "ustc", "huawei"}) {
		t.Fatalf("package sources = %v", got)
	}

	root := t.TempDir()
	layout, err := config.NewLayout(root, root)
	if err != nil {
		t.Fatal(err)
	}
	history := PackageHistory{Layout: layout, Policy: policy}
	history.Remember(t.Context(), "tencent", "https://mirrors.cloud.tencent.com/pypi/simple")
	if got := planKeys(history.OrderMetadata(t.Context(), plan)); got != planKeys(plan) {
		t.Fatalf("artifact success affected metadata tie order: %s", got)
	}
	next := history.Plans(t.Context(), plan).Artifacts
	if got := sourceKeys(next.Sources()); !validPlan(next) || !slices.Equal(got, []string{"tencent", "pypi", "aliyun", "tsinghua", "ustc", "huawei"}) {
		t.Fatalf("next = %v", got)
	}
	history.Remember(t.Context(), "aliyun", "https://private.example/simple")
	if got := history.Snapshot(t.Context()).LastSuccessfulSource; got != "tencent" {
		t.Fatalf("private index overwrote history: %q", got)
	}
}

func TestPackageHistory_ProbeRecovery(t *testing.T) {
	h := testPackageHistory(t)
	now := time.Unix(50, 0)
	h.Clock = func() time.Time { return now }
	src, _ := mustDefaultCatalog(t).Source(KindPackageIndex, "aliyun")
	probe := ProbeResult{Source: src, OK: true, BytesPerSecond: 123, AcceptRanges: true}
	h.RecordProbe(t.Context(), []ProbeResult{{Source: src, Err: context.DeadlineExceeded}})
	state := h.RecordProbe(t.Context(), []ProbeResult{probe}).Sources["aliyun"]
	if state.BytesPerSecond != 123 || state.LastFailureKind != "" || !state.CooldownUntil.IsZero() {
		t.Errorf("recovery ignored: %+v", state)
	}
	now = now.Add(time.Second)
	state = h.RecordProbe(t.Context(), []ProbeResult{{Source: src, httpStatus: 404}}).Sources["aliyun"]
	if state.BytesPerSecond != 123 || state.AcceptRanges == nil || !*state.AcceptRanges || !state.ProbedAt.Before(now) {
		t.Errorf("404 changed measurement: %+v", state)
	}
}

func TestPackageHistory_ArtifactProbeKeepsIndexCooldown(t *testing.T) {
	h := testPackageHistory(t)
	now := time.Unix(100, 0)
	h.Clock = func() time.Time { return now }
	src, _ := mustDefaultCatalog(t).Source(KindPackageIndex, "pypi")
	for _, kind := range []string{"timeout", "connection", "http_429", "http_5xx"} {
		now = now.Add(3 * time.Minute)
		h.RecordFailure(t.Context(), src.Key(), src.BaseURL(), kind)
		now = now.Add(time.Second)
		got := h.RecordProbe(t.Context(), []ProbeResult{{Source: src, OK: true, BytesPerSecond: 1 << 20}}).Sources[src.Key()]
		if got.LastFailureKind != kind || !got.CooldownUntil.After(now) {
			t.Errorf("%s lost: %+v", kind, got)
		}
	}
}

func TestPackageHistory_CacheReplayKeepsMeasurementTime(t *testing.T) {
	h := testPackageHistory(t)
	now := time.Unix(100, 0)
	h.Clock = func() time.Time { now = now.Add(time.Millisecond); return now }
	prober := &fakeRankerProber{speeds: map[string]int64{"aliyun": 1 << 20}}
	r, err := NewRanker(mustDefaultCatalog(t), withRankerSourceProber(prober), WithRankerCache(NewProbeCache(h.Clock, DefaultProbeCacheTTL)))
	if err != nil {
		t.Fatal(err)
	}
	first, err := r.ProbePackages(t.Context(), h, "first.whl")
	if err != nil {
		t.Fatal(err)
	}
	next, err := r.ProbePackages(t.Context(), h, "next.whl")
	if err != nil || !first.State["aliyun"].ProbedAt.Equal(next.State["aliyun"].ProbedAt) {
		t.Fatalf("replay moved probe time: %v -> %v, %v", first.State["aliyun"].ProbedAt, next.State["aliyun"].ProbedAt, err)
	}
}
