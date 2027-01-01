package cli

import (
	"context"
	"errors"
	"strings"

	"github.com/spf13/cobra"

	"github.com/AUTO-MAS-Project/AUTO-MAS-Runtime/internal/mirror"
	"github.com/AUTO-MAS-Project/AUTO-MAS-Runtime/internal/protocol"
	"github.com/AUTO-MAS-Project/AUTO-MAS-Runtime/internal/uv"
)

// mirrorGroup 只查询包源目录与健康状态，不进入工作区事务或后端监督流程。
func mirrorGroup(deps *deps) *cobra.Command {
	group := &cobra.Command{Use: "mirror", Short: "查询网络源"}
	var kind string
	var probe bool
	resolve := &cobra.Command{
		Use:   "resolve --kind package-index [--probe]",
		Short: "查询包索引目录、元数据顺序和制品顺序",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			deps.exitCode = runOperation(deps.ctx, deps, commandPath(cmd), protocol.StageNetworkProbe, func(ctx context.Context, _ *protocol.Emitter) (sessionSuccess, error) {
				return runMirrorResolve(ctx, deps, mirror.Kind(kind), probe)
			})
			return nil
		},
	}
	resolve.Flags().StringVar(&kind, "kind", "", "源类型，必填，目前支持 package-index")
	resolve.Flags().BoolVar(&probe, "probe", false, "联网探测制品下载速度并更新健康缓存")
	group.AddCommand(resolve)
	group.AddCommand(mirrorProbeCommand(deps))
	group.AddCommand(mirrorReportCommand(deps))
	return group
}

func runMirrorResolve(ctx context.Context, deps *deps, kind mirror.Kind, probe bool) (sessionSuccess, error) {
	policy := deps.global.mirrorPolicy
	invalid := func(message string) error {
		return &commandError{code: protocol.CodeInvalidArgument, stage: protocol.StageNetworkProbe, message: message, details: map[string]any{}}
	}
	if kind != mirror.KindPackageIndex {
		return sessionSuccess{}, invalid("请指定 --kind package-index")
	}
	if probe && policy.Offline() {
		return sessionSuccess{}, invalid("--offline 与 --probe 不能同时使用")
	}
	catalog, err := mirror.DefaultCatalog()
	if err != nil {
		return sessionSuccess{}, err
	}
	base, err := mirror.BuildPlan(catalog, policy, kind)
	if errors.Is(err, mirror.ErrPolicyRejected) {
		return sessionSuccess{}, invalid("镜像源选择无效")
	}
	if err != nil {
		return sessionSuccess{}, err
	}
	history := mirror.PackageHistory{Layout: deps.global.layout, Policy: policy, Clock: deps.options.clock}
	var plans mirror.PackagePlans
	if probe {
		ranker := deps.options.ranker.get()
		if ranker == nil {
			return sessionSuccess{}, &commandError{code: protocol.CodeInternalError, stage: protocol.StageNetworkProbe, message: "无法初始化制品测速器", details: map[string]any{}}
		}
		path := uv.ManagedPackageProbePath(ctx, history.Layout)
		plans, err = ranker.ProbePackages(ctx, history, path)
		if err != nil {
			return sessionSuccess{}, err
		}
		if ctx.Err() == nil && len(ranker.Results(kind, policy)) == 0 {
			return sessionSuccess{}, &commandError{code: protocol.CodeInternalError, stage: protocol.StageNetworkProbe, message: "制品测速未返回结果", details: map[string]any{}}
		}
	} else {
		plans = history.Plans(ctx, base)
	}
	if err := ctx.Err(); err != nil {
		return sessionSuccess{}, err
	}
	// 目录不受临时速度影响，离线时仍可查阅内置源，实际尝试顺序为空。
	directory := make([]map[string]any, 0)
	for _, source := range catalog.Sources(kind) {
		if policy.MirrorOnly() && source.Official() {
			continue
		}
		rewrite, ok := source.PackageIndexRewrite()
		if !ok {
			continue
		}
		directory = append(directory, map[string]any{
			"key": source.Key(), "official": source.Official(),
			"simpleUrl": source.BaseURL(), "packagesBase": rewrite.PackagesBase(),
		})
	}
	keys := func(plan mirror.Plan) []string {
		sources := plan.Sources()
		order := make([]string, 0, len(sources))
		for _, src := range sources {
			order = append(order, src.Key())
		}
		return order
	}
	metadata, artifacts := keys(plans.Metadata), keys(plans.Artifacts)
	message := "离线模式，元数据和制品均不访问网络"
	if !policy.Offline() {
		message = "元数据顺序 " + strings.Join(metadata, " → ") + "，制品顺序 " + strings.Join(artifacts, " → ")
	}
	return sessionSuccess{message: message, details: map[string]any{
		"kind":          kind.String(),
		"offline":       policy.Offline(),
		"mirrorOnly":    policy.MirrorOnly(),
		"sources":       directory,
		"metadataOrder": metadata,
		"artifactOrder": artifacts,
		"sourceState":   plans.State,
	}}, nil
}
