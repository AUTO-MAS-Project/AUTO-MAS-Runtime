package uv

import (
	"context"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"

	"github.com/AUTO-MAS-Project/AUTO-MAS-Runtime/internal/config"
	"github.com/AUTO-MAS-Project/AUTO-MAS-Runtime/internal/filesystem"
	"github.com/AUTO-MAS-Project/AUTO-MAS-Runtime/internal/mirror"
	"github.com/AUTO-MAS-Project/AUTO-MAS-Runtime/internal/protocol"
	"github.com/AUTO-MAS-Project/AUTO-MAS-Runtime/internal/relay"
)

// relaySourceKey 是中继路径在 MirrorAttempt / details 里的源标识；真实来源由 relay.Summary.BySource 给出。
const relaySourceKey = "relay"

// relaySession 是依赖同步与 Python 安装消费的最小中继能力；生产实现是 *relay.Server。
type relaySession interface {
	BaseURL() string
	Register(items []relay.Item)
	Summary() relay.Summary
	Close() error
}

// RelayFactory 启动一次中继会话；生产实现包装 relay.Start，测试注入替身。
type RelayFactory func(ctx context.Context, cfg relay.Config, deps relay.Deps) (relaySession, error)

// ProductionRelayFactory 返回包装 relay.Start 的工厂。
func ProductionRelayFactory() RelayFactory {
	return func(ctx context.Context, cfg relay.Config, deps relay.Deps) (relaySession, error) {
		return relay.Start(ctx, cfg, deps)
	}
}

// sourceIntel 是 Python 分发阶段登记目标和读取结果的接口。
type sourceIntel interface {
	SetTarget(kind mirror.Kind, target mirror.ProbeTarget)
	Results(kind mirror.Kind) []mirror.ProbeResult
}

// packageIntel 把本次锁的目标、策略与测量关联起来，避免读取其他调用的最近结果。
type packageIntel interface {
	ProbePackages(ctx context.Context, history mirror.PackageHistory, path string) (mirror.PackagePlans, error)
	CachedPackages(ctx context.Context, history mirror.PackageHistory) (mirror.PackagePlans, error)
}

// WithDependenciesRelay 启用经回环中继的依赖同步（增补 2 C17）；nil 工厂视为参数错误。
func WithDependenciesRelay(factory RelayFactory) DependenciesOption {
	return func(options *dependenciesOptions) error {
		if options == nil || factory == nil {
			return errors.New("dependencies relay factory is invalid")
		}
		options.relay = factory
		return nil
	}
}

// WithDependenciesIntel 注入按锁探测制品并返回两种顺序和 Range 能力的测速器。
func WithDependenciesIntel(intel packageIntel) DependenciesOption {
	return func(options *dependenciesOptions) error {
		if options == nil || intel == nil {
			return errors.New("dependencies source intel is invalid")
		}
		options.intel = intel
		return nil
	}
}

// syncWithRelay 执行一次经中继的 uv sync --frozen。
//
// 返回 handled=false 时调用方退回 T13.4 的逐源轮换；一旦中继启动，结局就是最终结局：
// 换源已在中继内逐文件发生，再对外层做直连回退只会把同样的失败重来一遍。
func (s *DependenciesService) syncWithRelay(
	ctx context.Context,
	request DependenciesRequest,
	lock string,
	projectFile syncProject,
) (result DependenciesResult, handled bool, returnErr error) {
	if s.relay == nil {
		return DependenciesResult{}, false, nil
	}
	plan, planErr := PlanLock(lock, parsePythonVersionLoose(request.PythonVersion))
	if planErr != nil {
		if runtime.GOOS == "darwin" {
			relayLogf(request.RelayLog, "warning", "macos lock planning unavailable, falling back to per-source rotation", map[string]any{"failureKind": "lock_plan_invalid"})
			return DependenciesResult{}, false, nil
		}
		relayLogf(request.RelayLog, "warning", "relay lock planning unavailable; uv retains frozen verification", map[string]any{"failureKind": "lock_plan_invalid"})
	}
	history := mirror.PackageHistory{Layout: s.layout, Policy: request.MirrorPolicy}
	plans, err := s.relayPlans(ctx, history, plan.Largest.Path)
	if err != nil {
		return DependenciesResult{}, true, err
	}
	upstreams := relay.PackageUpstreams(plans)
	if len(upstreams[relay.RoutePackages]) == 0 {
		return DependenciesResult{}, false, nil
	}
	items := make([]relay.Item, 0, len(plan.Items))
	for _, artifact := range plan.Items {
		items = append(items, relay.Item{Path: artifact.Path, Size: artifact.Size, SHA256: artifact.SHA256})
	}
	session, err := s.relay(ctx, relay.Config{
		PackageHistory: &history,
		StagingDir:     s.layout.RelayStagingDir(),
		Upstreams:      upstreams,
		Items:          items,
	}, relay.Deps{PinStaging: func(ctx context.Context, dir string) (io.Closer, error) {
		return filesystem.EnsureManagedDirectory(ctx, s.layout, dir)
	}, Progress: request.Progress, Logger: request.RelayLog})
	if err != nil {
		relayLogf(request.RelayLog, "warning", "relay start failed, falling back to per-source rotation", map[string]any{"error": err.Error()})
		return DependenciesResult{}, false, nil
	}
	defer func() {
		// 中继收口失败不改变同步结局（uv 已退出，暂存目录归可丢弃缓存），但要留痕。
		if closeErr := session.Close(); closeErr != nil {
			relayLogf(request.RelayLog, "warning", "relay close failed", map[string]any{"error": closeErr.Error()})
		}
	}()
	rewrite, err := mirror.NewLoopbackRewrite(session.BaseURL())
	if err != nil {
		return DependenciesResult{}, true, fmt.Errorf("build relay rewrite: %w", err)
	}
	if err := notifyMirrorAttempt(ctx, request.Attempt, MirrorAttempt{
		SourceKind: mirror.KindPackageIndex.String(),
		Source:     relaySourceKey,
		SourceTry:  1,
		GlobalTry:  1,
	}); err != nil {
		return DependenciesResult{}, true, err
	}
	environment := map[string]string{
		uvHTTPTimeoutEnv:         relayUVHTTPTimeoutSeconds,
		uvConcurrentDownloadsEnv: strconv.Itoa(relay.DefaultMaxFiles),
	}
	uvResult, runErr := s.runStagedSyncWithEnvironment(ctx, request, rewrite, lock, projectFile, environment)
	disturbed := false
	if cacheRejected(ctx, uvResult, runErr, session.Summary()) {
		relayLogf(request.RelayLog, "warning", "uv failed without a download failure, retrying with a refreshed cache", map[string]any{"exitCode": uvResult.ExitCode})
		disturbed = request.disturbed()
		request.refresh = true
		uvResult, runErr = s.runStagedSyncWithEnvironment(ctx, request, rewrite, lock, projectFile, environment)
	}
	summary := session.Summary()
	if runErr == nil && uvResult.ExitCode == 0 {
		return DependenciesResult{
			LockfileChecked: true,
			Synchronized:    true,
			SourceKind:      mirror.KindPackageIndex.String(),
			Source:          dominantSource(summary),
			AttemptCount:    1,
			LockRewritten:   true,
			Relay:           &summary,
			disturbed:       disturbed,
		}, true, nil
	}
	if errors.Is(runErr, context.Canceled) || errors.Is(runErr, context.DeadlineExceeded) {
		return DependenciesResult{}, true, runErr
	}
	if hasRelayTransferFailure(summary) {
		return DependenciesResult{}, true, newError(
			protocol.CodeMirrorExhausted,
			protocol.StageDependenciesSync,
			"所有镜像源均不可用",
			map[string]any{
				"sourceKind":   mirror.KindPackageIndex.String(),
				"exitCode":     uvResult.ExitCode,
				"attemptCount": 1,
				"relay":        RelaySummaryDetails(summary),
			},
			nonNilRunError(runErr),
		)
	}
	return DependenciesResult{}, true, withRelayDiagnostics(dependencySyncError(uvResult, runErr), summary)
}

// cacheRejected 判断 uv 失败是否可能因为缓存里的包写坏：元数据坏了 uv 直接报错，重试多少次都一样。
// 退出码分不出具体原因，因此只排除已取消和有下载失败的情况；不是缓存的问题时，多试一次后照旧失败。
func cacheRejected(ctx context.Context, result UVResult, runErr error, summary relay.Summary) bool {
	return ctx.Err() == nil && !errors.Is(runErr, context.Canceled) && !errors.Is(runErr, context.DeadlineExceeded) &&
		result.ExitCode > 0 && len(summary.Failures) == 0
}

func hasRelayTransferFailure(summary relay.Summary) bool {
	for _, failure := range summary.Failures {
		if !failure.DiagnosticOnly {
			return true
		}
	}
	return false
}

func withRelayDiagnostics(err error, summary relay.Summary) error {
	if len(summary.Failures) == 0 {
		return err
	}
	var failure *Error
	if !errors.As(err, &failure) {
		return err
	}
	copyOf := *failure
	copyOf.details = cloneDetails(failure.details)
	copyOf.details["relay"] = RelaySummaryDetails(summary)
	return &copyOf
}

// relayLogf 在有诊断出口时写一条中继诊断；nil 出口静默。
func relayLogf(log func(level, message string, fields map[string]any), level, message string, fields map[string]any) {
	if log == nil {
		return
	}
	if fields == nil {
		fields = map[string]any{}
	}
	log(level, message, fields)
}

func (s *DependenciesService) relayPlans(ctx context.Context, history mirror.PackageHistory, path string) (mirror.PackagePlans, error) {
	if s.intel != nil {
		var plans mirror.PackagePlans
		var err error
		if path == "" {
			plans, err = s.intel.CachedPackages(ctx, history)
		} else {
			plans, err = s.intel.ProbePackages(ctx, history, path)
		}
		if errors.Is(err, mirror.ErrPolicyRejected) {
			return mirror.PackagePlans{}, invalidPackageIndexPolicy(err)
		}
		return plans, err
	}
	plan, err := s.buildPackageIndexPlan(ctx, history.Policy)
	if err != nil {
		return mirror.PackagePlans{}, err
	}
	return history.Plans(ctx, plan), nil
}

// dominantSource 返回贡献字节最多的源 key；没有字节记录时返回 relay。
func dominantSource(summary relay.Summary) string {
	best, bestBytes := relaySourceKey, int64(-1)
	keys := make([]string, 0, len(summary.BySource))
	for key := range summary.BySource {
		keys = append(keys, key)
	}
	// 固定遍历顺序，让并列时的结果可复现。
	for i := 1; i < len(keys); i++ {
		for j := i; j > 0 && keys[j] < keys[j-1]; j-- {
			keys[j], keys[j-1] = keys[j-1], keys[j]
		}
	}
	for _, key := range keys {
		if bytes := summary.BySource[key]; bytes > bestBytes {
			best, bestBytes = key, bytes
		}
	}
	return best
}

// RelaySummaryDetails 把中继摘要整理成 result.details.relay（增补 2 C18 第 7 条）。
func RelaySummaryDetails(summary relay.Summary) map[string]any {
	bySource := make(map[string]any, len(summary.BySource))
	for key, bytes := range summary.BySource {
		bySource[key] = bytes
	}
	failures := make([]map[string]any, 0, len(summary.Failures))
	for _, failure := range summary.Failures {
		attempts := make([]map[string]any, 0, len(failure.Attempts))
		for _, attempt := range failure.Attempts {
			details := map[string]any{"outcome": attempt.Outcome.String(), "durationMs": max(int64(0), attempt.Duration.Milliseconds())}
			if attempt.Source != "" {
				details["source"] = attempt.Source
			}
			if attempt.FailureKind != "" {
				details["failureKind"] = attempt.FailureKind
			}
			if attempt.HTTPStatus >= 100 && attempt.HTTPStatus <= 599 {
				details["httpStatus"] = attempt.HTTPStatus
			}
			if attempt.Operation != "" {
				details["operation"] = attempt.Operation
			}
			if attempt.WindowsError != 0 {
				details["windowsError"] = attempt.WindowsError
			}
			attempts = append(attempts, details)
		}
		failures = append(failures, map[string]any{"item": filepath.Base(failure.Item), "attempts": attempts})
	}
	return map[string]any{
		"files":    summary.Files,
		"bytes":    summary.Bytes,
		"bySource": bySource,
		"failures": failures,
	}
}

// ManagedPackageProbePath 仅读取受管仓库，按同步时相同的规则选择本机可用的最大制品。
// 没有可用锁时返回空路径，让测速器使用内置公开制品。
func ManagedPackageProbePath(ctx context.Context, layout *config.Layout) string {
	lock, err := filesystem.ReadManagedFile(ctx, layout, layout.UVLockFile(), maxUVLockFileBytes+1)
	if err != nil || len(lock) > maxUVLockFileBytes {
		return ""
	}
	// 缺少精确解释器版本时仍能使用 py3-none-any，不猜测 CPython 的小版本。
	version := PythonVersion{Major: 3}
	if data, err := filesystem.ReadManagedFile(ctx, layout, layout.PythonVersionFile(), maxPythonVersionFileBytes+1); err == nil && len(data) <= maxPythonVersionFileBytes {
		if parsed, ok := ParsePythonVersion(string(data)); ok {
			version = parsed
		}
	}
	plan, err := PlanLock(string(lock), version)
	if err != nil {
		return ""
	}
	return plan.Largest.Path
}

// ParsePythonVersion 解析 "3.12.13" 形式的精确版本文本（允许首尾空白）；缺少 major/minor 或含非数字时报告 false。
func ParsePythonVersion(text string) (PythonVersion, bool) {
	version := parsePythonVersionLoose(text)
	if version.Major == 0 {
		return PythonVersion{}, false
	}
	return version, true
}

// parsePythonVersionLoose 把 "3.12.13" 形式的版本转成 PythonVersion；解析不了时返回零值（规划器仍能工作，
// 只是 cp312 一类的匹配退化为 none-any 优先，方向仍是高估）。
func parsePythonVersionLoose(value string) PythonVersion {
	parts := strings.Split(strings.TrimSpace(value), ".")
	if len(parts) < 2 {
		return PythonVersion{}
	}
	var version PythonVersion
	fields := []*int{&version.Major, &version.Minor, &version.Patch}
	for index, part := range parts {
		if index >= len(fields) {
			break
		}
		number := 0
		for _, character := range part {
			if character < '0' || character > '9' {
				return PythonVersion{}
			}
			number = number*10 + int(character-'0')
		}
		*fields[index] = number
	}
	return version
}
