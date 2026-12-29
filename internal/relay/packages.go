package relay

import "github.com/AUTO-MAS-Project/AUTO-MAS-Runtime/internal/mirror"

// PackageUpstreams 为临时和常驻中继生成同一对上游。Range 能力只属于制品站点，
// 索引只用该源自己的制品前缀重写链接。
func PackageUpstreams(plans mirror.PackagePlans) map[Route][]Upstream {
	ranges := make(map[string]bool, len(plans.Probes))
	if plans.HasRecentProbe {
		for key, state := range plans.State {
			ranges[key] = state.AcceptRanges != nil && *state.AcceptRanges
		}
	}
	for _, probe := range plans.Probes {
		ranges[probe.Source.Key()] = probe.OK && probe.AcceptRanges
	}
	upstreams := make(map[Route][]Upstream, 2)
	for _, source := range plans.Artifacts.Sources() {
		if rewrite, ok := source.PackageIndexRewrite(); ok {
			upstreams[RoutePackages] = append(upstreams[RoutePackages], Upstream{
				Key: source.Key(), Base: rewrite.PackagesBase(), AcceptRange: ranges[source.Key()],
			})
		}
	}
	for _, source := range plans.Metadata.Sources() {
		if rewrite, ok := source.PackageIndexRewrite(); ok {
			upstreams[RouteSimple] = append(upstreams[RouteSimple], Upstream{
				Key: source.Key(), Base: rewrite.SimpleBase() + "/", RewriteFrom: rewrite.PackagesBase(),
			})
		}
	}
	return upstreams
}
