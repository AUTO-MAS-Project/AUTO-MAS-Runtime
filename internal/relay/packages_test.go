package relay

import (
	"context"
	"testing"
	"time"

	"github.com/AUTO-MAS-Project/AUTO-MAS-Runtime/internal/mirror"
)

func TestPackageUpstreams_RangePerSource(t *testing.T) {
	h := relayPackageHistory(t)
	now := time.Unix(1, 0)
	h.Clock = func() time.Time { return now }
	catalog, err := mirror.DefaultCatalog()
	if err != nil {
		t.Fatal(err)
	}
	base, err := mirror.BuildPlan(catalog, h.Policy, mirror.KindPackageIndex)
	if err != nil {
		t.Fatal(err)
	}
	probe := func(key string) mirror.ProbeResult {
		t.Helper()
		src, ok := catalog.Source(mirror.KindPackageIndex, key)
		if !ok {
			t.Fatalf("unknown test source %q", key)
		}
		return mirror.ProbeResult{Source: src, OK: true, BytesPerSecond: 1 << 20, AcceptRanges: true}
	}
	h.RecordProbe(t.Context(), []mirror.ProbeResult{probe("pypi")})
	now = now.Add(16 * time.Minute)
	failed, noRange := probe("ustc"), probe("huawei")
	failed.OK, failed.Err = false, context.DeadlineExceeded
	noRange.AcceptRanges = false
	h.RecordProbe(t.Context(), []mirror.ProbeResult{probe("aliyun"), probe("tencent"), failed, noRange})
	plans := h.Plans(t.Context(), base)
	if plans.HasRecentProbe {
		t.Fatal("expired or absent probes should trigger a background probe")
	}
	upstreams := PackageUpstreams(plans)
	if len(upstreams[RoutePackages]) != len(base.Sources()) {
		t.Fatal("a failed probe removed a fallback source")
	}
	for _, u := range upstreams[RoutePackages] {
		if want := u.Key == "aliyun" || u.Key == "tencent"; u.AcceptRange != want {
			t.Errorf("source %s AcceptRange = %t, want %t", u.Key, u.AcceptRange, want)
		}
	}
	for _, u := range upstreams[RouteSimple] {
		if u.AcceptRange {
			t.Errorf("index %s inherited artifact Range support", u.Key)
		}
	}
}
