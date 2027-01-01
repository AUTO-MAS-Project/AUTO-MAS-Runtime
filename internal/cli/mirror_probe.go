package cli

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/AUTO-MAS-Project/AUTO-MAS-Runtime/internal/mirror"
	"github.com/AUTO-MAS-Project/AUTO-MAS-Runtime/internal/protocol"
)

type mirrorProbeFlags struct {
	targetURL           string
	extraMirrors        []string
	explicitCandidates  []string
	hasHash             bool
	allowReverseProxies bool
	expectBinary        bool
	includeMirrorChyan  bool
	mirrorChyanURL      string
	mode                string
	proxyURL            string
	timeoutMs           int
	sampleThroughput    bool
	ensureFresh         bool
	ttlSeconds          int
	statusOnly          bool
}

func mirrorProbeCommand(deps *deps) *cobra.Command {
	var flags mirrorProbeFlags
	cmd := &cobra.Command{
		Use:   "probe",
		Short: "并发探测通用产物镜像健康度、严格 206 Range 能力与分场景评分",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			deps.exitCode = runOperation(deps.ctx, deps, commandPath(cmd), protocol.StageNetworkProbe, func(ctx context.Context, emitter *protocol.Emitter) (sessionSuccess, error) {
				return runMirrorProbe(ctx, deps, emitter, flags)
			})
			return nil
		},
	}
	cmd.Flags().StringVar(&flags.targetURL, "target-url", mirror.DefaultGitHubProbeURL, "官方下载基准 URL")
	cmd.Flags().StringArrayVar(&flags.extraMirrors, "extra-mirror", nil, "额外同步镜像直链（可重复）")
	cmd.Flags().StringArrayVar(&flags.explicitCandidates, "candidate", nil, "显式候选源 <id>=<url>（可重复，覆盖默认重写）")
	cmd.Flags().BoolVar(&flags.hasHash, "has-hash", false, "调用方是否提供官方内容哈希（反代源强依赖）")
	cmd.Flags().BoolVar(&flags.allowReverseProxies, "allow-reverse-proxies", true, "是否允许通用反代镜像")
	cmd.Flags().BoolVar(&flags.expectBinary, "expect-binary", false, "是否期望二进制响应（启用更严格的报错 JSON/XML 检测）")
	cmd.Flags().BoolVar(&flags.includeMirrorChyan, "include-mirrorchyan", false, "是否同时免 CDK 探测 Mirror 酱公开端点")
	cmd.Flags().StringVar(&flags.mirrorChyanURL, "mirrorchyan-url", "", "可选 Mirror 酱公开探测地址（严禁携带 cdk=）")
	cmd.Flags().StringVar(&flags.mode, "mode", string(mirror.RouteModeHTTPXFull), "排序场景：range_zip | fluxdown | httpx_full")
	cmd.Flags().StringVar(&flags.proxyURL, "proxy", "", "代理地址（用于探测路由与按网络指纹分桶隔离）")
	cmd.Flags().IntVar(&flags.timeoutMs, "timeout-ms", 5500, "单源探测响应头超时（毫秒）")
	cmd.Flags().BoolVar(&flags.sampleThroughput, "sample-throughput", true, "是否执行最多 1 MiB / 2.5s 的体传输吞吐采样")
	cmd.Flags().BoolVar(&flags.ensureFresh, "ensure-fresh", false, "若当前模式下已有新鲜有效样本则直接复用缓存")
	cmd.Flags().IntVar(&flags.ttlSeconds, "ttl-seconds", int(mirror.DefaultMirrorHealthTTL.Seconds()), "新鲜度窗口（秒）")
	cmd.Flags().BoolVar(&flags.statusOnly, "status-only", false, "仅读取当前网络指纹的健康快照，不联网探测")
	return cmd
}

func runMirrorProbe(
	ctx context.Context,
	deps *deps,
	emitter *protocol.Emitter,
	flags mirrorProbeFlags,
) (sessionSuccess, error) {
	invalid := func(message string) error {
		return &commandError{
			code:    protocol.CodeInvalidArgument,
			stage:   protocol.StageNetworkProbe,
			message: message,
			details: map[string]any{},
		}
	}
	mode := mirror.RouteMode(strings.TrimSpace(flags.mode))
	if !mode.Valid() {
		return sessionSuccess{}, invalid("无效的 --mode，可选 range_zip、fluxdown 或 httpx_full")
	}
	if !flags.statusOnly && deps.global.mirrorPolicy.Offline() {
		return sessionSuccess{}, invalid("--offline 下只能配合 --status-only 读取缓存")
	}
	if flags.includeMirrorChyan && strings.Contains(strings.ToLower(flags.mirrorChyanURL), "cdk=") {
		return sessionSuccess{}, invalid("Mirror 酱测速 URL 禁止携带 CDK")
	}

	reg := mirror.DefaultArtifactRegistry()
	health := &mirror.HealthStore{
		Layout: deps.global.layout,
		Clock:  deps.options.clock,
	}
	prober := &mirror.ArtifactProber{
		Registry: reg,
		Health:   health,
		Clock:    deps.options.clock,
	}

	fp := mirror.ProxyFingerprint(flags.proxyURL)
	if flags.statusOnly {
		status := prober.StatusSnapshot(ctx, flags.proxyURL)
		return sessionSuccess{
			message: fmt.Sprintf("已读取镜像健康快照（指纹 %s）", fp),
			details: map[string]any{
				"probe_engine":        "runtime",
				"network_fingerprint": fp,
				"mode":                string(mode),
				"probed":              false,
				"outcomes":            []mirror.ArtifactProbeOutcome{},
				"ranked":              []mirror.ArtifactCandidate{},
				"status":              status,
			},
		}, nil
	}

	candidates, err := buildCLICandidates(reg, flags)
	if err != nil {
		return sessionSuccess{}, invalid(err.Error())
	}
	timeout := time.Duration(flags.timeoutMs) * time.Millisecond
	if timeout <= 0 {
		timeout = 5500 * time.Millisecond
	}

	emitProgress := func(outcome mirror.ArtifactProbeOutcome, completed, total int) {
		if emitter == nil {
			return
		}
		cur, tot := int64(completed), int64(total)
		msg := fmt.Sprintf("测速 %s：不可用", outcome.MirrorID)
		if outcome.OK {
			if outcome.BwBps != nil && *outcome.BwBps > 0 {
				msg = fmt.Sprintf("测速 %s：%.2f MB/s", outcome.MirrorID, *outcome.BwBps/(1024*1024))
			} else if outcome.TTFBMs != nil {
				msg = fmt.Sprintf("测速 %s：首字节 %.1f ms", outcome.MirrorID, *outcome.TTFBMs)
			}
		}
		ev := protocol.ProgressEvent{
			Stage:   protocol.StageNetworkProbe,
			Status:  protocol.ProgressRunning,
			Current: &cur,
			Total:   &tot,
			Item:    outcome.MirrorID,
			Source:  outcome.MirrorID,
			Message: msg,
		}
		if outcome.BwBps != nil {
			bps := int64(*outcome.BwBps)
			ev.BytesPerSecond = &bps
		}
		_ = emitter.EmitProgress(ev)
	}

	var (
		outcomes []mirror.ArtifactProbeOutcome
		ranked   []mirror.ArtifactCandidate
		probed   bool
	)
	if flags.ensureFresh {
		ttl := time.Duration(flags.ttlSeconds) * time.Second
		ranked, outcomes, probed, err = prober.EnsureFreshForMode(
			ctx,
			candidates,
			mode,
			flags.proxyURL,
			ttl,
			flags.expectBinary,
			timeout,
			emitProgress,
		)
		if err != nil {
			return sessionSuccess{}, err
		}
	} else {
		outcomes, err = prober.ProbeAll(ctx, mirror.ArtifactProbeRequest{
			Candidates:         candidates,
			ProxyURL:           flags.proxyURL,
			SampleThroughput:   flags.sampleThroughput,
			ExpectBinary:       flags.expectBinary,
			IncludeMirrorChyan: flags.includeMirrorChyan,
			MirrorChyanURL:     flags.mirrorChyanURL,
			Timeout:            timeout,
		}, emitProgress)
		if err != nil {
			return sessionSuccess{}, err
		}
		probed = true
		nowUnix := float64(time.Now().UnixNano()) / 1e9
		if deps.options.clock != nil {
			nowUnix = float64(deps.options.clock().UnixNano()) / 1e9
		}
		ranked = mirror.RankArtifactCandidates(
			candidates,
			health.SnapshotBucket(ctx, fp),
			reg,
			mode,
			nowUnix,
		)
	}
	if outcomes == nil {
		outcomes = []mirror.ArtifactProbeOutcome{}
	}
	if ranked == nil {
		ranked = []mirror.ArtifactCandidate{}
	}
	status := prober.StatusSnapshot(ctx, flags.proxyURL)
	return sessionSuccess{
		message: fmt.Sprintf("镜像测速完成（模式 %s，可用候选 %d 个）", mode, len(ranked)),
		details: map[string]any{
			"probe_engine":        "runtime",
			"network_fingerprint": fp,
			"mode":                string(mode),
			"probed":              probed,
			"outcomes":            outcomes,
			"ranked":              ranked,
			"status":              status,
		},
	}, nil
}

func buildCLICandidates(reg *mirror.ArtifactRegistry, flags mirrorProbeFlags) ([]mirror.ArtifactCandidate, error) {
	if len(flags.explicitCandidates) > 0 {
		candidates := make([]mirror.ArtifactCandidate, 0, len(flags.explicitCandidates))
		for _, item := range flags.explicitCandidates {
			id, rawURL, found := strings.Cut(item, "=")
			id = strings.TrimSpace(id)
			rawURL = strings.TrimSpace(rawURL)
			if !found || id == "" || rawURL == "" {
				return nil, fmt.Errorf("无效的 --candidate %q，期望 <id>=<url>", item)
			}
			name := id
			category := mirror.MirrorCategorySync
			if def, ok := reg.Get(id); ok {
				name = def.Name
				category = def.Category
			} else if id == "official" {
				name = "官方直连"
				category = mirror.MirrorCategoryOfficial
			}
			candidates = append(candidates, mirror.ArtifactCandidate{
				MirrorID: id,
				Name:     name,
				Category: category,
				URL:      rawURL,
			})
		}
		return candidates, nil
	}
	target := strings.TrimSpace(flags.targetURL)
	if target == "" {
		target = mirror.DefaultGitHubProbeURL
	}
	return reg.BuildCandidates(target, flags.hasHash, flags.extraMirrors, flags.allowReverseProxies), nil
}

type mirrorReportFlags struct {
	mirrorID      string
	proxyURL      string
	ok            bool
	ttfbMs        float64
	bwBps         float64
	supportsRange string
	multiConnOK   string
	poisoned      bool
	reason        string
}

func mirrorReportCommand(deps *deps) *cobra.Command {
	var flags mirrorReportFlags
	cmd := &cobra.Command{
		Use:   "report",
		Short: "将真实下载结果或故障事件回写进 Runtime 统一镜像健康表",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			deps.exitCode = runOperation(deps.ctx, deps, commandPath(cmd), protocol.StageNetworkProbe, func(ctx context.Context, _ *protocol.Emitter) (sessionSuccess, error) {
				return runMirrorReport(ctx, deps, flags)
			})
			return nil
		},
	}
	cmd.Flags().StringVar(&flags.mirrorID, "mirror-id", "", "镜像 ID（必填）")
	cmd.Flags().StringVar(&flags.proxyURL, "proxy", "", "代理地址（用于匹配网络指纹分桶）")
	cmd.Flags().BoolVar(&flags.ok, "ok", true, "本次观测是否成功")
	cmd.Flags().Float64Var(&flags.ttfbMs, "ttfb-ms", -1, "实测首字节延迟（毫秒，小于 0 表示忽略）")
	cmd.Flags().Float64Var(&flags.bwBps, "bw-bps", -1, "实测吞吐速率（字节/秒，小于等于 0 表示忽略）")
	cmd.Flags().StringVar(&flags.supportsRange, "supports-range", "", "是否支持 206 Range：true | false")
	cmd.Flags().StringVar(&flags.multiConnOK, "multi-conn-ok", "", "是否支持多线程分片：true | false")
	cmd.Flags().BoolVar(&flags.poisoned, "poisoned", false, "是否命中 HTML 脏页或哈希篡改（触发 60 分钟长熔断）")
	cmd.Flags().StringVar(&flags.reason, "reason", "", "失败原因摘要")
	return cmd
}

func parseOptionalTriBool(raw string) (*bool, error) {
	cleaned := strings.ToLower(strings.TrimSpace(raw))
	if cleaned == "" {
		return nil, nil
	}
	switch cleaned {
	case "true", "1":
		v := true
		return &v, nil
	case "false", "0":
		v := false
		return &v, nil
	default:
		return nil, fmt.Errorf("无效布尔值 %q，期望 true 或 false", raw)
	}
}

func runMirrorReport(ctx context.Context, deps *deps, flags mirrorReportFlags) (sessionSuccess, error) {
	invalid := func(message string) error {
		return &commandError{
			code:    protocol.CodeInvalidArgument,
			stage:   protocol.StageNetworkProbe,
			message: message,
			details: map[string]any{},
		}
	}
	mirrorID := strings.TrimSpace(flags.mirrorID)
	if mirrorID == "" {
		return sessionSuccess{}, invalid("请指定 --mirror-id")
	}
	supportsRange, err := parseOptionalTriBool(flags.supportsRange)
	if err != nil {
		return sessionSuccess{}, invalid("--supports-range: " + err.Error())
	}
	multiConnOK, err := parseOptionalTriBool(flags.multiConnOK)
	if err != nil {
		return sessionSuccess{}, invalid("--multi-conn-ok: " + err.Error())
	}

	upd := mirror.HealthUpdate{
		MirrorID:      mirrorID,
		OK:            flags.ok,
		SupportsRange: supportsRange,
		MultiConnOK:   multiConnOK,
		Poisoned:      flags.poisoned,
		Reason:        flags.reason,
	}
	if flags.ttfbMs >= 0 {
		v := flags.ttfbMs
		upd.TTFBMs = &v
	}
	if flags.bwBps > 0 {
		v := flags.bwBps
		upd.BwBps = &v
	}

	fp := mirror.ProxyFingerprint(flags.proxyURL)
	health := &mirror.HealthStore{
		Layout: deps.global.layout,
		Clock:  deps.options.clock,
	}
	bucket := health.ApplyUpdates(ctx, fp, []mirror.HealthUpdate{upd})
	return sessionSuccess{
		message: fmt.Sprintf("已更新镜像 %s 的健康记录", mirrorID),
		details: map[string]any{
			"network_fingerprint": fp,
			"metric":              bucket[mirrorID],
		},
	}, nil
}
