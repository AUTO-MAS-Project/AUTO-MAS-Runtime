package mirror

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/AUTO-MAS-Project/AUTO-MAS-Runtime/internal/filesystem"
)

const sharedProbeTTL = 5 * time.Minute

// 只缓存测速数据。源地址、尝试顺序及显式首选始终从本次策略重建。
type probeSample struct {
	OK             bool
	TTFB           time.Duration
	BytesPerSecond int64
	Bytes          int64
	AcceptRanges   bool
}

type probeSnapshot struct {
	Key     string
	At      time.Time
	Samples map[string]probeSample
}

func (c *ProbeCache) snapshotPath(kind Kind) string {
	return filepath.Join(c.layout.DownloadCacheDir(), "probe-"+kind.String()+".json")
}

func snapshotKey(base Plan, pinned string) string {
	// 同一类包可以复用不同制品的测速。切换代理则重新测，文件不记录代理地址或凭据。
	parts := []string{base.Seal(), pinned}
	for _, key := range []string{"HTTPS_PROXY", "HTTP_PROXY", "NO_PROXY", "https_proxy", "http_proxy", "no_proxy"} {
		parts = append(parts, os.Getenv(key))
	}
	return hexSeal(sha256.Sum256([]byte(strings.Join(parts, "\x00"))))
}

func (c *ProbeCache) loadShared(ctx context.Context, base Plan, pinned string) (cachedRanking, bool) {
	if c.layout == nil {
		return cachedRanking{}, false
	}
	const limit = 16 * 1024
	data, err := filesystem.ReadExternalFile(ctx, c.snapshotPath(base.kind), limit+1)
	var snap probeSnapshot
	if err != nil || len(data) > limit || json.Unmarshal(data, &snap) != nil ||
		snap.Key != snapshotKey(base, pinned) || len(snap.Samples) != len(base.sources) {
		return cachedRanking{}, false
	}
	if age := c.now().Sub(snap.At); age < 0 || age >= sharedProbeTTL {
		return cachedRanking{}, false
	}
	results := make([]ProbeResult, 0, len(base.sources))
	usable := false
	for _, source := range base.sources {
		s, ok := snap.Samples[source.Key()]
		if !ok || s.TTFB < 0 || s.BytesPerSecond < 0 || s.Bytes < 0 {
			return cachedRanking{}, false
		}
		usable = usable || s.OK
		results = append(results, ProbeResult{
			Source: source, Cached: true, OK: s.OK, TTFB: s.TTFB,
			BytesPerSecond: s.BytesPerSecond, Bytes: s.Bytes, AcceptRanges: s.AcceptRanges,
		})
	}
	ranked, err := RankPlan(base, results, pinned)
	if err != nil || !usable {
		return cachedRanking{}, false
	}
	return cachedRanking{seal: base.Seal(), plan: ranked, results: orderResults(ranked, results), storedAt: snap.At}, true
}

func (c *ProbeCache) saveShared(ctx context.Context, base Plan, pinned string, results []ProbeResult) {
	if c.layout == nil || ctx.Err() != nil || len(results) != len(base.sources) {
		return
	}
	snap := probeSnapshot{Key: snapshotKey(base, pinned), At: c.now(), Samples: make(map[string]probeSample, len(results))}
	usable := false
	for _, r := range results {
		usable = usable || r.OK
		snap.Samples[r.Source.Key()] = probeSample{
			OK: r.OK, TTFB: r.TTFB, BytesPerSecond: r.BytesPerSecond, Bytes: r.Bytes, AcceptRanges: r.AcceptRanges,
		}
	}
	if !usable {
		return
	}
	if data, err := json.Marshal(snap); err == nil {
		// 受管目录只读或缓存被占用时，下个进程自行重新测速。
		_ = filesystem.WriteManagedFile(ctx, c.layout, c.snapshotPath(base.kind), data)
	}
}
