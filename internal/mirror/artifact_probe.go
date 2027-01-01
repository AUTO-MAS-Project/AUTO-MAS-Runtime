package mirror

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/AUTO-MAS-Project/AUTO-MAS-Runtime/internal/version"
)

// MirrorCategory 描述产物镜像的信任与访问类型。
type MirrorCategory string

const (
	MirrorCategoryOfficial     MirrorCategory = "official"
	MirrorCategorySync         MirrorCategory = "sync"
	MirrorCategoryReverseProxy MirrorCategory = "reverse_proxy"
	MirrorCategoryCredential   MirrorCategory = "credential"
)

const (
	// DefaultGitHubProbeURL 是免 CDK 公开探测使用的固定大体积 GitHub Release 压缩包，
	// 与实际脚本/组件下载走同一条 Release CDN 链路，可同时准确测量真实带宽与 206 Range 能力。
	DefaultGitHubProbeURL = "https://github.com/astral-sh/uv/releases/download/0.12.3/uv-x86_64-pc-windows-msvc.zip"
	// DefaultMirrorChyanPingURL 是免 CDK 公开探测 Mirror 酱连通性的元数据端点。
	DefaultMirrorChyanPingURL = "https://mirrorchyan.com/api/resources/AUTO_MAS/latest?os=win&arch=x64&channel=stable&user_agent=AutoMasGui"

	artifactSampleBytes     int64 = 1024 * 1024
	artifactDefaultTimeout        = 5500 * time.Millisecond
	artifactBodyMaxDuration       = 2500 * time.Millisecond
	artifactSniffBytes            = 4096
)

var githubMirrorHosts = map[string]struct{}{
	"github.com":                           {},
	"raw.githubusercontent.com":            {},
	"objects.githubusercontent.com":        {},
	"release-assets.githubusercontent.com": {},
}

// ArtifactMirrorDef 定义一个通用产物下载镜像源。
type ArtifactMirrorDef struct {
	ID                   string
	Name                 string
	Category             MirrorCategory
	URLTemplate          string
	BaseURL              string
	Enabled              bool
	RequiresHash         bool
	SupportsRangeDefault bool
	PriorityBias         float64
}

// RewriteURL 将官方下载 URL 重写为当前镜像 URL；不适用时返回空串。
func (d ArtifactMirrorDef) RewriteURL(officialURL string) string {
	if !d.Enabled {
		return ""
	}
	switch d.Category {
	case MirrorCategoryOfficial:
		return officialURL
	case MirrorCategoryCredential:
		return ""
	}
	if d.URLTemplate == "" {
		return ""
	}
	parsed, err := url.Parse(officialURL)
	if err != nil {
		return ""
	}
	if _, ok := githubMirrorHosts[strings.ToLower(parsed.Hostname())]; !ok {
		return ""
	}
	return strings.ReplaceAll(d.URLTemplate, "{url}", officialURL)
}

// ArtifactCandidate 是单次产物测速或路由决策的候选下载源。
type ArtifactCandidate struct {
	MirrorID      string         `json:"mirror_id"`
	Name          string         `json:"name"`
	Category      MirrorCategory `json:"category"`
	URL           string         `json:"url"`
	Score         float64        `json:"score"`
	TTFBMs        *float64       `json:"ttfb_ms"`
	EWMABwBps     *float64       `json:"ewma_bw_bps"`
	SupportsRange *bool          `json:"supports_range"`
}

// ArtifactProbeOutcome 记录单个候选镜像的一次实测结果（序列化字段与下载中心 1:1 对齐）。
type ArtifactProbeOutcome struct {
	MirrorID      string             `json:"mirror_id"`
	Name          string             `json:"name"`
	Category      MirrorCategory     `json:"category"`
	OK            bool               `json:"ok"`
	TTFBMs        *float64           `json:"ttfb_ms"`
	BwBps         *float64           `json:"bw_bps"`
	SupportsRange *bool              `json:"supports_range"`
	CircuitOpen   bool               `json:"circuit_open"`
	Reason        string             `json:"reason"`
	Scores        map[string]float64 `json:"scores"`
}

// ArtifactMirrorStatusItem 面向前端「镜像测速」页面的只读健康视图条目。
type ArtifactMirrorStatusItem struct {
	ID                string             `json:"id"`
	Name              string             `json:"name"`
	Category          MirrorCategory     `json:"category"`
	Enabled           bool               `json:"enabled"`
	RequiresHash      bool               `json:"requires_hash"`
	TTFBMs            *float64           `json:"ttfb_ms"`
	EWMABwBps         *float64           `json:"ewma_bw_bps"`
	SupportsRange     *bool              `json:"supports_range"`
	SuccessRate       float64            `json:"success_rate"`
	SuccessCount      int                `json:"success_count"`
	FailureCount      int                `json:"failure_count"`
	CircuitOpen       bool               `json:"circuit_open"`
	CircuitRemainingS int                `json:"circuit_remaining_s"`
	LastReason        string             `json:"last_reason"`
	UpdatedAt         float64            `json:"updated_at"`
	Scores            map[string]float64 `json:"scores"`
}

// ArtifactMirrorStatusSnapshot 汇总当前网络指纹下的全部镜像健康状态。
type ArtifactMirrorStatusSnapshot struct {
	NetworkFingerprint string                     `json:"network_fingerprint"`
	ProbeEngine        string                     `json:"probe_engine"`
	Mirrors            []ArtifactMirrorStatusItem `json:"mirrors"`
}

// ArtifactRegistry 维护默认产物下载镜像表（反代 + 官方 + Mirror 酱）。
type ArtifactRegistry struct {
	order []string
	items map[string]ArtifactMirrorDef
}

// DefaultArtifactRegistry 返回与 MAS 下载中心一致的默认产物镜像表。
func DefaultArtifactRegistry() *ArtifactRegistry {
	defs := []ArtifactMirrorDef{
		{
			ID:                   "ghproxy_com",
			Name:                 "GH-Proxy 镜像",
			Category:             MirrorCategoryReverseProxy,
			URLTemplate:          "https://gh-proxy.com/{url}",
			Enabled:              true,
			RequiresHash:         true,
			SupportsRangeDefault: true,
			PriorityBias:         5.0,
		},
		{
			ID:                   "edgeone_ghproxy",
			Name:                 "EdgeOne GH-Proxy 镜像",
			Category:             MirrorCategoryReverseProxy,
			URLTemplate:          "https://edgeone.gh-proxy.com/{url}",
			Enabled:              true,
			RequiresHash:         true,
			SupportsRangeDefault: true,
			PriorityBias:         4.5,
		},
		{
			ID:                   "ghproxy_net",
			Name:                 "GHProxy.net 镜像",
			Category:             MirrorCategoryReverseProxy,
			URLTemplate:          "https://ghproxy.net/{url}",
			Enabled:              true,
			RequiresHash:         true,
			SupportsRangeDefault: true,
			PriorityBias:         3.5,
		},
		{
			ID:                   "official",
			Name:                 "GitHub 官方直连",
			Category:             MirrorCategoryOfficial,
			Enabled:              true,
			RequiresHash:         false,
			SupportsRangeDefault: true,
			PriorityBias:         2.0,
		},
		{
			ID:                   "mirrorchyan",
			Name:                 "Mirror酱",
			Category:             MirrorCategoryCredential,
			BaseURL:              "https://mirrorchyan.com",
			Enabled:              true,
			RequiresHash:         false,
			SupportsRangeDefault: false,
			PriorityBias:         6.0,
		},
	}
	reg := &ArtifactRegistry{
		order: make([]string, 0, len(defs)),
		items: make(map[string]ArtifactMirrorDef, len(defs)),
	}
	for _, d := range defs {
		reg.order = append(reg.order, d.ID)
		reg.items[d.ID] = d
	}
	return reg
}

// List 返回注册顺序下的全部静态镜像定义。
func (r *ArtifactRegistry) List() []ArtifactMirrorDef {
	out := make([]ArtifactMirrorDef, 0, len(r.order))
	for _, id := range r.order {
		out = append(out, r.items[id])
	}
	return out
}

// Get 按 ID 查找静态镜像定义。
func (r *ArtifactRegistry) Get(id string) (ArtifactMirrorDef, bool) {
	d, ok := r.items[id]
	return d, ok
}

// BuildCandidates 根据官方 URL、额外同步镜像与哈希护栏构造全部合规候选源。
// 未提供官方哈希时（hasHash == false），自动过滤所有 requires_hash == true 的反代源。
func (r *ArtifactRegistry) BuildCandidates(
	officialURL string,
	hasHash bool,
	extraMirrors []string,
	allowReverseProxies bool,
) []ArtifactCandidate {
	candidates := make([]ArtifactCandidate, 0, len(r.order)+len(extraMirrors))
	seen := make(map[string]struct{}, len(r.order)+len(extraMirrors))

	for idx, raw := range extraMirrors {
		cleaned := strings.TrimSpace(raw)
		if cleaned == "" {
			continue
		}
		if _, dup := seen[cleaned]; dup {
			continue
		}
		seen[cleaned] = struct{}{}
		host := fmt.Sprintf("extra-%d", idx+1)
		if parsed, err := url.Parse(cleaned); err == nil && parsed.Hostname() != "" {
			host = parsed.Hostname()
		}
		candidates = append(candidates, ArtifactCandidate{
			MirrorID: "sync:" + host,
			Name:     fmt.Sprintf("同步镜像 (%s)", host),
			Category: MirrorCategorySync,
			URL:      cleaned,
		})
	}

	for _, id := range r.order {
		def := r.items[id]
		if !def.Enabled || def.Category == MirrorCategoryCredential {
			continue
		}
		if def.RequiresHash && !hasHash {
			continue
		}
		if def.Category == MirrorCategoryReverseProxy && !allowReverseProxies {
			continue
		}
		rewritten := def.RewriteURL(officialURL)
		if rewritten == "" {
			continue
		}
		if _, dup := seen[rewritten]; dup {
			continue
		}
		seen[rewritten] = struct{}{}
		candidates = append(candidates, ArtifactCandidate{
			MirrorID: def.ID,
			Name:     def.Name,
			Category: def.Category,
			URL:      rewritten,
		})
	}

	if officialURL != "" {
		if _, dup := seen[officialURL]; !dup {
			candidates = append(candidates, ArtifactCandidate{
				MirrorID: "official",
				Name:     "官方直连",
				Category: MirrorCategoryOfficial,
				URL:      officialURL,
			})
		}
	}
	return candidates
}

// ArtifactProbeRequest 描述一次通用产物测速的输入参数。
type ArtifactProbeRequest struct {
	Candidates         []ArtifactCandidate
	ProxyURL           string
	SampleThroughput   bool
	ExpectBinary       bool
	IncludeMirrorChyan bool
	MirrorChyanURL     string
	Timeout            time.Duration
}

// ArtifactProber 是两阶段并发产物竞速测速器（严格 206 Range 判定 + HTML 脏页检测 + 免 CDK Mirror 酱探测）。
type ArtifactProber struct {
	Registry *ArtifactRegistry
	Health   *HealthStore
	Client   httpClient
	Clock    func() time.Time
}

func (p *ArtifactProber) clock() time.Time {
	if p != nil && p.Clock != nil {
		return p.Clock()
	}
	return time.Now()
}

func (p *ArtifactProber) registry() *ArtifactRegistry {
	if p != nil && p.Registry != nil {
		return p.Registry
	}
	return DefaultArtifactRegistry()
}

func (p *ArtifactProber) newClient(proxyURL string, timeout time.Duration) (httpClient, func()) {
	if p != nil && p.Client != nil {
		return p.Client, func() {}
	}
	if timeout <= 0 {
		timeout = artifactDefaultTimeout
	}
	base, ok := http.DefaultTransport.(*http.Transport)
	var tr *http.Transport
	if ok {
		tr = base.Clone()
	} else {
		tr = &http.Transport{}
	}
	tr.DisableCompression = true
	if cleaned := strings.TrimSpace(proxyURL); cleaned != "" {
		if parsed, err := url.Parse(cleaned); err == nil {
			tr.Proxy = http.ProxyURL(parsed)
		}
	} else {
		tr.Proxy = nil
	}
	client := &http.Client{
		Transport: tr,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) > maxRedirects {
				return errors.New("too many redirects")
			}
			return nil
		},
	}
	return client, func() { tr.CloseIdleConnections() }
}

type singleProbeResult struct {
	outcome ArtifactProbeOutcome
	update  HealthUpdate
}

// ArtifactProbeRunResult 汇总单次测速或缓存复用的结果、排序、健康快照与落盘状态。
type ArtifactProbeRunResult struct {
	Outcomes     []ArtifactProbeOutcome
	Ranked       []ArtifactCandidate
	Status       ArtifactMirrorStatusSnapshot
	Probed       bool
	Persisted    bool
	PersistError string
}

func validateMirrorChyanProbeURL(include bool, rawURL string) (string, error) {
	if !include {
		return "", nil
	}
	pingURL := strings.TrimSpace(rawURL)
	if pingURL == "" {
		pingURL = DefaultMirrorChyanPingURL
	}
	if strings.Contains(strings.ToLower(pingURL), "cdk=") {
		return "", errors.New("Mirror 酱测速 URL 禁止携带 CDK")
	}
	return pingURL, nil
}

// ProbeAll 并发探测全部候选镜像（及可选 Mirror 酱公开端点），单次加锁合并写入 HealthStore。
func (p *ArtifactProber) ProbeAll(
	ctx context.Context,
	req ArtifactProbeRequest,
	onProgress func(outcome ArtifactProbeOutcome, completed, total int),
) ([]ArtifactProbeOutcome, error) {
	outcomes, _, _, _, err := p.probeAllDetailed(ctx, req, onProgress)
	return outcomes, err
}

func (p *ArtifactProber) probeAllDetailed(
	ctx context.Context,
	req ArtifactProbeRequest,
	onProgress func(outcome ArtifactProbeOutcome, completed, total int),
) ([]ArtifactProbeOutcome, map[string]HealthMetric, bool, error, error) {
	pingURL, err := validateMirrorChyanProbeURL(req.IncludeMirrorChyan, req.MirrorChyanURL)
	if err != nil {
		return nil, nil, false, nil, err
	}
	req.MirrorChyanURL = pingURL

	timeout := req.Timeout
	if timeout <= 0 {
		timeout = artifactDefaultTimeout
	}
	client, cleanup := p.newClient(req.ProxyURL, timeout)
	defer cleanup()

	total := len(req.Candidates)
	if req.IncludeMirrorChyan {
		total++
	}
	fp := ProxyFingerprint(req.ProxyURL)
	if total == 0 {
		bucket := map[string]HealthMetric{}
		if p.Health != nil {
			bucket = p.Health.SnapshotBucket(ctx, fp)
		}
		return []ArtifactProbeOutcome{}, bucket, true, nil, nil
	}

	type indexedResult struct {
		index int
		res   singleProbeResult
	}
	ch := make(chan indexedResult, total)
	var wg sync.WaitGroup

	for idx, cand := range req.Candidates {
		wg.Add(1)
		go func(i int, c ArtifactCandidate) {
			defer wg.Done()
			res := p.probeCandidate(ctx, client, c, timeout, req.SampleThroughput, req.ExpectBinary)
			ch <- indexedResult{index: i, res: res}
		}(idx, cand)
	}
	if req.IncludeMirrorChyan {
		mcIndex := len(req.Candidates)
		wg.Add(1)
		go func() {
			defer wg.Done()
			res := p.probeMirrorChyanPublic(ctx, client, req.MirrorChyanURL, timeout)
			ch <- indexedResult{index: mcIndex, res: res}
		}()
	}

	results := make([]singleProbeResult, total)
	for completed := 1; completed <= total; completed++ {
		item := <-ch
		results[item.index] = item.res
		if onProgress != nil {
			onProgress(item.res.outcome, completed, total)
		}
	}
	wg.Wait()

	updates := make([]HealthUpdate, 0, total)
	for _, r := range results {
		updates = append(updates, r.update)
	}
	var (
		bucket     map[string]HealthMetric
		persisted  bool
		persistErr error
	)
	if p.Health != nil {
		applyRes := p.Health.ApplyUpdatesResult(ctx, fp, updates)
		bucket = applyRes.Bucket
		persisted = applyRes.Persisted
		persistErr = applyRes.Err
	} else {
		bucket = make(map[string]HealthMetric, total)
		nowUnix := float64(p.clock().UnixNano()) / 1e9
		for _, upd := range updates {
			m := HealthMetric{MirrorID: upd.MirrorID}
			applySingleUpdate(&m, upd, nowUnix)
			bucket[upd.MirrorID] = m
		}
	}

	nowUnix := float64(p.clock().UnixNano()) / 1e9
	reg := p.registry()
	outcomes := make([]ArtifactProbeOutcome, 0, total)
	for _, r := range results {
		out := r.outcome
		metric := bucket[out.MirrorID]
		if metric.MirrorID == "" {
			metric.MirrorID = out.MirrorID
		}
		bias := 0.0
		if def, ok := reg.Get(out.MirrorID); ok {
			bias = def.PriorityBias
		}
		out.CircuitOpen = metric.IsCircuitOpen(nowUnix)
		if out.OK {
			if metric.TTFBMs != nil {
				v := round1(*metric.TTFBMs)
				out.TTFBMs = &v
			}
			if metric.EWMABwBps != nil {
				v := round1(*metric.EWMABwBps)
				out.BwBps = &v
			} else if out.BwBps == nil {
				zero := 0.0
				out.BwBps = &zero
			}
			if metric.SupportsRange != nil {
				v := *metric.SupportsRange
				out.SupportsRange = &v
			}
			if out.Category == MirrorCategoryCredential {
				out.Scores = map[string]float64{
					string(RouteModeHTTPXFull): ScoreForMode(metric, RouteModeHTTPXFull, bias, nowUnix),
				}
			} else {
				out.Scores = map[string]float64{
					string(RouteModeRangeZIP):  ScoreForMode(metric, RouteModeRangeZIP, bias, nowUnix),
					string(RouteModeFluxDown):  ScoreForMode(metric, RouteModeFluxDown, bias, nowUnix),
					string(RouteModeHTTPXFull): ScoreForMode(metric, RouteModeHTTPXFull, bias, nowUnix),
				}
			}
		} else if out.Scores == nil {
			out.Scores = map[string]float64{}
		}
		outcomes = append(outcomes, out)
	}
	return outcomes, bucket, persisted, persistErr, nil
}

func (p *ArtifactProber) probeCandidate(
	ctx context.Context,
	client httpClient,
	candidate ArtifactCandidate,
	timeout time.Duration,
	sampleThroughput bool,
	expectBinary bool,
) singleProbeResult {
	// 单次请求完成首字节计时、严格 206 判定、HTML 脏页校验与真实体传输速率采样：
	// 收到响应头后才开始计体传输耗时，彻底剔除建连/重定向 TTFB 对带宽估算的失真。
	totalBudget := timeout
	if sampleThroughput {
		totalBudget += artifactBodyMaxDuration
	}
	reqCtx, cancel := context.WithTimeout(ctx, totalBudget)
	defer cancel()

	// 响应头超时保护：若在 timeout 内未收到响应头，取消本次请求。
	headerTimer := time.AfterFunc(timeout, cancel)

	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, candidate.URL, nil)
	if err != nil {
		headerTimer.Stop()
		reason := sanitizeProbeReason(err)
		return singleProbeResult{
			outcome: ArtifactProbeOutcome{
				MirrorID: candidate.MirrorID,
				Name:     candidate.Name,
				Category: candidate.Category,
				OK:       false,
				Reason:   reason,
				Scores:   map[string]float64{},
			},
			update: HealthUpdate{MirrorID: candidate.MirrorID, OK: false, Reason: reason},
		}
	}
	req.Header.Set("User-Agent", version.UserAgent())
	req.Header.Set("Accept-Encoding", "identity")
	if sampleThroughput {
		req.Header.Set("Range", fmt.Sprintf("bytes=0-%d", artifactSampleBytes-1))
	} else {
		req.Header.Set("Range", "bytes=0-0")
	}

	started := p.clock()
	resp, err := client.Do(req)
	headerTimer.Stop()
	if err != nil {
		reason := sanitizeProbeReason(err)
		return singleProbeResult{
			outcome: ArtifactProbeOutcome{
				MirrorID: candidate.MirrorID,
				Name:     candidate.Name,
				Category: candidate.Category,
				OK:       false,
				Reason:   reason,
				Scores:   map[string]float64{},
			},
			update: HealthUpdate{MirrorID: candidate.MirrorID, OK: false, Reason: reason},
		}
	}
	headersAt := p.clock()
	ttfbMs := float64(headersAt.Sub(started).Microseconds()) / 1000.0
	if ttfbMs < 0 {
		ttfbMs = 0
	}

	if resp.Body == nil {
		resp.Body = http.NoBody
	}
	defer func() { _ = resp.Body.Close() }()

	statusCode := resp.StatusCode
	if statusCode != http.StatusOK && statusCode != http.StatusPartialContent {
		reason := fmt.Sprintf("HTTP %d", statusCode)
		roundedTTFB := round1(ttfbMs)
		return singleProbeResult{
			outcome: ArtifactProbeOutcome{
				MirrorID: candidate.MirrorID,
				Name:     candidate.Name,
				Category: candidate.Category,
				OK:       false,
				TTFBMs:   &roundedTTFB,
				Reason:   reason,
				Scores:   map[string]float64{},
			},
			update: HealthUpdate{MirrorID: candidate.MirrorID, OK: false, Reason: reason},
		}
	}

	supportsRange := StrictSupportsRange(resp)
	contentType := resp.Header.Get("Content-Type")

	// 为体传输阶段设置独立上限（2.5s），避免慢源拖住整轮测速。
	bodyBudget := artifactBodyMaxDuration
	if timeout > 0 && timeout < bodyBudget {
		bodyBudget = timeout
	}
	bodyTimer := time.AfterFunc(bodyBudget, cancel)
	defer bodyTimer.Stop()

	sniffBuf := make([]byte, artifactSniffBytes)
	sniffN, sniffErr := io.ReadFull(resp.Body, sniffBuf)
	firstChunk := sniffBuf[:sniffN]

	if IsHTMLOrErrorPayload(contentType, firstChunk, expectBinary) {
		noRange := false
		roundedTTFB := round1(ttfbMs)
		return singleProbeResult{
			outcome: ArtifactProbeOutcome{
				MirrorID:      candidate.MirrorID,
				Name:          candidate.Name,
				Category:      candidate.Category,
				OK:            false,
				TTFBMs:        &roundedTTFB,
				SupportsRange: &noRange,
				CircuitOpen:   true,
				Reason:        "返回疑似 HTML/报错页（已熔断）",
				Scores:        map[string]float64{},
			},
			update: HealthUpdate{
				MirrorID:      candidate.MirrorID,
				OK:            false,
				Poisoned:      true,
				SupportsRange: &noRange,
				Reason:        "返回疑似 HTML/报错页",
			},
		}
	}

	var bwBps *float64
	if sampleThroughput {
		received := int64(sniffN)
		if sniffErr == nil && received < artifactSampleBytes {
			more, _ := io.CopyN(io.Discard, resp.Body, artifactSampleBytes-received)
			received += more
		}
		finishedAt := p.clock()
		elapsed := finishedAt.Sub(headersAt).Seconds()
		if elapsed < 0.005 {
			elapsed = 0.005
		}
		if received > 0 {
			v := float64(received) / elapsed
			bwBps = &v
		}
	}

	ttfbVal := ttfbMs
	roundedTTFB := round1(ttfbMs)
	var roundedBw *float64
	if bwBps != nil {
		v := round1(*bwBps)
		roundedBw = &v
	}
	sr := supportsRange
	return singleProbeResult{
		outcome: ArtifactProbeOutcome{
			MirrorID:      candidate.MirrorID,
			Name:          candidate.Name,
			Category:      candidate.Category,
			OK:            true,
			TTFBMs:        &roundedTTFB,
			BwBps:         roundedBw,
			SupportsRange: &sr,
			Scores:        map[string]float64{},
		},
		update: HealthUpdate{
			MirrorID:      candidate.MirrorID,
			OK:            true,
			TTFBMs:        &ttfbVal,
			BwBps:         bwBps,
			SupportsRange: &sr,
		},
	}
}

func (p *ArtifactProber) probeMirrorChyanPublic(
	ctx context.Context,
	client httpClient,
	pingURL string,
	timeout time.Duration,
) singleProbeResult {
	noRange := false
	reqCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, pingURL, nil)
	if err != nil {
		reason := sanitizeProbeReason(err)
		return singleProbeResult{
			outcome: ArtifactProbeOutcome{
				MirrorID:      "mirrorchyan",
				Name:          "Mirror酱",
				Category:      MirrorCategoryCredential,
				OK:            false,
				SupportsRange: &noRange,
				Reason:        reason,
				Scores:        map[string]float64{},
			},
			update: HealthUpdate{MirrorID: "mirrorchyan", OK: false, SupportsRange: &noRange, Reason: reason},
		}
	}
	req.Header.Set("User-Agent", version.UserAgent())
	started := p.clock()
	resp, err := client.Do(req)
	if err != nil {
		reason := sanitizeProbeReason(err)
		return singleProbeResult{
			outcome: ArtifactProbeOutcome{
				MirrorID:      "mirrorchyan",
				Name:          "Mirror酱",
				Category:      MirrorCategoryCredential,
				OK:            false,
				SupportsRange: &noRange,
				Reason:        reason,
				Scores:        map[string]float64{},
			},
			update: HealthUpdate{MirrorID: "mirrorchyan", OK: false, SupportsRange: &noRange, Reason: reason},
		}
	}
	ttfbMs := float64(p.clock().Sub(started).Microseconds()) / 1000.0
	if ttfbMs < 0 {
		ttfbMs = 0
	}
	if resp.Body != nil {
		_, _ = io.CopyN(io.Discard, resp.Body, 4096)
		_ = resp.Body.Close()
	}
	roundedTTFB := round1(ttfbMs)
	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		ttfbVal := ttfbMs
		return singleProbeResult{
			outcome: ArtifactProbeOutcome{
				MirrorID:      "mirrorchyan",
				Name:          "Mirror酱",
				Category:      MirrorCategoryCredential,
				OK:            true,
				TTFBMs:        &roundedTTFB,
				SupportsRange: &noRange,
				Reason:        "免 CDK 连通探测通过",
				Scores:        map[string]float64{},
			},
			update: HealthUpdate{
				MirrorID:      "mirrorchyan",
				OK:            true,
				TTFBMs:        &ttfbVal,
				SupportsRange: &noRange,
			},
		}
	}
	reason := fmt.Sprintf("HTTP %d", resp.StatusCode)
	return singleProbeResult{
		outcome: ArtifactProbeOutcome{
			MirrorID:      "mirrorchyan",
			Name:          "Mirror酱",
			Category:      MirrorCategoryCredential,
			OK:            false,
			TTFBMs:        &roundedTTFB,
			SupportsRange: &noRange,
			Reason:        reason,
			Scores:        map[string]float64{},
		},
		update: HealthUpdate{MirrorID: "mirrorchyan", OK: false, SupportsRange: &noRange, Reason: reason},
	}
}

// RunProbe 统一执行直接测速或 --ensure-fresh 缓存复用，确保冷缓存未命中时完整沿用请求参数。
// 若健康表落盘失败，仍使用本轮内存测量结果生成排序与状态快照，并通过 Persisted=false 如实上报。
func (p *ArtifactProber) RunProbe(
	ctx context.Context,
	req ArtifactProbeRequest,
	mode RouteMode,
	ensureFresh bool,
	ttl time.Duration,
	onProgress func(outcome ArtifactProbeOutcome, completed, total int),
) (ArtifactProbeRunResult, error) {
	if _, err := validateMirrorChyanProbeURL(req.IncludeMirrorChyan, req.MirrorChyanURL); err != nil {
		return ArtifactProbeRunResult{}, err
	}
	fp := ProxyFingerprint(req.ProxyURL)
	reg := p.registry()

	var (
		outcomes   []ArtifactProbeOutcome
		bucket     map[string]HealthMetric
		probed     bool
		persisted  bool
		persistErr error
		err        error
	)

	shouldProbe := !ensureFresh
	if ensureFresh {
		if ttl <= 0 {
			ttl = DefaultMirrorHealthTTL
		}
		nowUnix := float64(p.clock().UnixNano()) / 1e9
		bucket = map[string]HealthMetric{}
		if p.Health != nil {
			bucket = p.Health.SnapshotBucket(ctx, fp)
		}
		hasFreshCandidate := len(req.Candidates) == 0
		for _, cand := range req.Candidates {
			metric := bucket[cand.MirrorID]
			if metric.MirrorID == "" {
				metric.MirrorID = cand.MirrorID
			}
			if metric.IsStale(ttl.Seconds(), nowUnix) {
				continue
			}
			bias := 0.0
			if def, ok := reg.Get(cand.MirrorID); ok {
				bias = def.PriorityBias
			}
			if ScoreForMode(metric, mode, bias, nowUnix) >= 0 {
				hasFreshCandidate = true
				break
			}
		}
		hasFreshMirrorChyan := !req.IncludeMirrorChyan || !bucket["mirrorchyan"].IsStale(ttl.Seconds(), nowUnix)
		if (!hasFreshCandidate || !hasFreshMirrorChyan) && (len(req.Candidates) > 0 || req.IncludeMirrorChyan) {
			shouldProbe = true
		} else {
			persisted = true
		}
	}

	if shouldProbe {
		outcomes, bucket, persisted, persistErr, err = p.probeAllDetailed(ctx, req, onProgress)
		if err != nil {
			return ArtifactProbeRunResult{}, err
		}
		probed = true
	}

	if outcomes == nil {
		outcomes = []ArtifactProbeOutcome{}
	}
	ranked := RankArtifactCandidates(req.Candidates, bucket, reg, mode, float64(p.clock().UnixNano())/1e9)
	if ranked == nil {
		ranked = []ArtifactCandidate{}
	}
	persistErrText := ""
	if persistErr != nil {
		persistErrText = persistErr.Error()
	}
	return ArtifactProbeRunResult{
		Outcomes:     outcomes,
		Ranked:       ranked,
		Status:       p.statusSnapshotFromBucket(fp, bucket),
		Probed:       probed,
		Persisted:    persisted,
		PersistError: persistErrText,
	}, nil
}

// EnsureFreshForMode 检查指定网络指纹与下载模式下是否存在新鲜有效样本；若无则沿用原请求参数触发并发竞速测速。
func (p *ArtifactProber) EnsureFreshForMode(
	ctx context.Context,
	req ArtifactProbeRequest,
	mode RouteMode,
	ttl time.Duration,
	onProgress func(outcome ArtifactProbeOutcome, completed, total int),
) (ranked []ArtifactCandidate, outcomes []ArtifactProbeOutcome, probed bool, err error) {
	res, err := p.RunProbe(ctx, req, mode, true, ttl, onProgress)
	if err != nil {
		return nil, nil, false, err
	}
	return res.Ranked, res.Outcomes, res.Probed, nil
}

// StatusSnapshot 输出与 MAS 下载中心前端完全对齐的镜像健康快照。
func (p *ArtifactProber) StatusSnapshot(ctx context.Context, proxyURL string) ArtifactMirrorStatusSnapshot {
	fp := ProxyFingerprint(proxyURL)
	bucket := map[string]HealthMetric{}
	if p.Health != nil {
		bucket = p.Health.SnapshotBucket(ctx, fp)
	}
	return p.statusSnapshotFromBucket(fp, bucket)
}

func (p *ArtifactProber) statusSnapshotFromBucket(
	fp string,
	bucket map[string]HealthMetric,
) ArtifactMirrorStatusSnapshot {
	nowUnix := float64(p.clock().UnixNano()) / 1e9
	reg := p.registry()
	defs := reg.List()
	items := make([]ArtifactMirrorStatusItem, 0, len(defs))
	for _, def := range defs {
		metric := bucket[def.ID]
		if metric.MirrorID == "" {
			metric.MirrorID = def.ID
		}
		circuitOpen := metric.IsCircuitOpen(nowUnix)
		remaining := 0
		if circuitOpen {
			rem := int(metric.CircuitOpenUntil - nowUnix)
			if rem > 0 {
				remaining = rem
			}
		}
		rangeScore := -1.0
		fluxScore := -1.0
		if def.Category != MirrorCategoryCredential {
			rangeScore = ScoreForMode(metric, RouteModeRangeZIP, def.PriorityBias, nowUnix)
			fluxScore = ScoreForMode(metric, RouteModeFluxDown, def.PriorityBias, nowUnix)
		}
		fullScore := ScoreForMode(metric, RouteModeHTTPXFull, def.PriorityBias, nowUnix)

		var ttfbOut, bwOut *float64
		if metric.TTFBMs != nil {
			v := round1(*metric.TTFBMs)
			ttfbOut = &v
		}
		if metric.EWMABwBps != nil {
			v := round1(*metric.EWMABwBps)
			bwOut = &v
		}
		items = append(items, ArtifactMirrorStatusItem{
			ID:                def.ID,
			Name:              def.Name,
			Category:          def.Category,
			Enabled:           def.Enabled,
			RequiresHash:      def.RequiresHash,
			TTFBMs:            ttfbOut,
			EWMABwBps:         bwOut,
			SupportsRange:     metric.SupportsRange,
			SuccessRate:       math.Round(metric.SuccessRate()*1000) / 1000,
			SuccessCount:      metric.SuccessCount,
			FailureCount:      metric.FailureCount,
			CircuitOpen:       circuitOpen,
			CircuitRemainingS: remaining,
			LastReason:        metric.LastReason,
			UpdatedAt:         metric.UpdatedAt,
			Scores: map[string]float64{
				string(RouteModeRangeZIP):  rangeScore,
				string(RouteModeFluxDown):  fluxScore,
				string(RouteModeHTTPXFull): fullScore,
			},
		})
	}
	sort.SliceStable(items, func(i, j int) bool {
		return items[i].Scores[string(RouteModeHTTPXFull)] > items[j].Scores[string(RouteModeHTTPXFull)]
	})
	return ArtifactMirrorStatusSnapshot{
		NetworkFingerprint: fp,
		ProbeEngine:        "runtime",
		Mirrors:            items,
	}
}

func round1(v float64) float64 {
	return math.Round(v*10) / 10
}

func sanitizeProbeReason(err error) string {
	if err == nil {
		return ""
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return "TimeoutError"
	}
	if errors.Is(err, context.Canceled) {
		return "Cancelled"
	}
	kind := NetworkFailureKind(err)
	if kind != "" {
		return string(kind)
	}
	return "RequestError"
}
