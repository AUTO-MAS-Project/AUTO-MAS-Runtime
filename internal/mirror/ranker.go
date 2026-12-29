package mirror

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"
)

// ErrInvalidRankerOption 表示 NewRanker 的参数或 option 非法。
var ErrInvalidRankerOption = errors.New("mirror ranker option is invalid")

// sourceProber 是 Ranker 消费的最小探测能力；生产实现是 *Prober。
type sourceProber interface {
	Probe(ctx context.Context, plan Plan, target ProbeTarget, report func(ProbeResult)) ([]ProbeResult, error)
}

// ProbeReportFunc 在某个源探测完成时同步回调：completed 为该 Kind 已完成的源数，total 为源总数。
// 返回错误会让本次排序失败并上抛（协议输出已断时没有必要继续）。
type ProbeReportFunc func(kind Kind, result ProbeResult, completed, total int) error

// RankedFunc 在某个 Kind 完成一轮探测并排好序后同步回调一次（缓存命中不回调），供发出 network.probe 的收口事件。
// 返回错误会让本次排序失败并上抛。
type RankedFunc func(kind Kind, ranked Plan, results []ProbeResult) error

// Ranker 把 Prober、RankPlan 与 ProbeCache 组合成一个 PlanFunc（增补 2 C16）。
//
// 没有探针目标的 Kind 按目录顺序返回、不联网；探针失败（全部源失败、探测器出错）只会退回目录顺序，
// 永远不让操作失败。同一 Ranker 可被多个 goroutine 并发使用。
type Ranker struct {
	catalog *Catalog
	prober  sourceProber
	cache   *ProbeCache
	report  ProbeReportFunc
	ranked  RankedFunc
	logger  func(message string)

	mu      sync.Mutex // 保护 targets、results 与 inflight
	targets map[Kind]ProbeTarget
	results map[Kind][]ProbeResult
	// 同一输入顺序及显式首选共用一轮探测，不同策略不能互相代替。
	inflight map[string]chan struct{}
}

// RankerOption 配置构造后只读的 Ranker 依赖。
type RankerOption func(*Ranker) error

// WithRankerProber 注入探测器；不注入时使用默认 HTTP 客户端与 3 秒预算的 Prober。
func WithRankerProber(prober *Prober) RankerOption {
	return func(ranker *Ranker) error {
		if prober == nil {
			return fmt.Errorf("%w: prober", ErrInvalidRankerOption)
		}
		ranker.prober = prober
		return nil
	}
}

// ProbeFunc 是可注入的探测实现，形态与 (*Prober).Probe 相同；供其它包的测试替换真实探测。
type ProbeFunc func(ctx context.Context, plan Plan, target ProbeTarget, report func(ProbeResult)) ([]ProbeResult, error)

// Probe 让 ProbeFunc 满足 Ranker 的探测依赖。
func (f ProbeFunc) Probe(ctx context.Context, plan Plan, target ProbeTarget, report func(ProbeResult)) ([]ProbeResult, error) {
	return f(ctx, plan, target, report)
}

// WithRankerProbeFunc 注入探测函数（测试替身）；nil 视为参数错误。
func WithRankerProbeFunc(probe ProbeFunc) RankerOption {
	return func(ranker *Ranker) error {
		if probe == nil {
			return fmt.Errorf("%w: probe func", ErrInvalidRankerOption)
		}
		ranker.prober = probe
		return nil
	}
}

// withRankerSourceProber 注入任意探测实现，包内测试替身用。
func withRankerSourceProber(prober sourceProber) RankerOption {
	return func(ranker *Ranker) error {
		if prober == nil {
			return fmt.Errorf("%w: prober", ErrInvalidRankerOption)
		}
		ranker.prober = prober
		return nil
	}
}

// WithRankerCache 注入实测顺序缓存；不注入时使用 30 分钟 TTL 的进程内缓存。
func WithRankerCache(cache *ProbeCache) RankerOption {
	return func(ranker *Ranker) error {
		if cache == nil {
			return fmt.Errorf("%w: cache", ErrInvalidRankerOption)
		}
		ranker.cache = cache
		return nil
	}
}

// WithRankerReport 注入探测进度回调（network.probe 事件的来源）。
func WithRankerReport(report ProbeReportFunc) RankerOption {
	return func(ranker *Ranker) error {
		if report == nil {
			return fmt.Errorf("%w: report", ErrInvalidRankerOption)
		}
		ranker.report = report
		return nil
	}
}

// WithRankerRanked 注入每轮探测排序完成后的回调（network.probe 收口事件的来源）。
func WithRankerRanked(ranked RankedFunc) RankerOption {
	return func(ranker *Ranker) error {
		if ranked == nil {
			return fmt.Errorf("%w: ranked callback", ErrInvalidRankerOption)
		}
		ranker.ranked = ranked
		return nil
	}
}

// WithRankerLogger 注入探测失败时的诊断日志出口（写操作日志，不是 stdout）。
func WithRankerLogger(logger func(message string)) RankerOption {
	return func(ranker *Ranker) error {
		if logger == nil {
			return fmt.Errorf("%w: logger", ErrInvalidRankerOption)
		}
		ranker.logger = logger
		return nil
	}
}

// NewRanker 创建按实测排序的 PlanFunc 提供者。
func NewRanker(catalog *Catalog, options ...RankerOption) (*Ranker, error) {
	if err := validateCatalog(catalog); err != nil {
		return nil, fmt.Errorf("%w: catalog", ErrInvalidRankerOption)
	}
	ranker := &Ranker{
		catalog:  catalog,
		cache:    NewProbeCache(time.Now, DefaultProbeCacheTTL),
		targets:  make(map[Kind]ProbeTarget, len(AllKinds())),
		results:  make(map[Kind][]ProbeResult, len(AllKinds())),
		inflight: make(map[string]chan struct{}, len(AllKinds())),
	}
	for _, option := range options {
		if option == nil {
			return nil, fmt.Errorf("%w: nil option", ErrInvalidRankerOption)
		}
		if err := option(ranker); err != nil {
			return nil, err
		}
	}
	if ranker.prober == nil {
		prober, err := NewProber()
		if err != nil {
			return nil, err
		}
		ranker.prober = prober
	}
	return ranker, nil
}

// SetTarget 登记可复用的探针目标。制品按锁选择的目标由 ProbePackages 随本次调用传递。
func (r *Ranker) SetTarget(kind Kind, target ProbeTarget) {
	if r == nil || !kind.Valid() || target.Kind != kind {
		return
	}
	r.mu.Lock()
	r.targets[kind] = target
	r.mu.Unlock()
}

// Results 返回某个 Kind 最近一次探测的结果（按最终尝试顺序）；未探测过返回 nil。
func (r *Ranker) Results(kind Kind) []ProbeResult {
	if r == nil {
		return nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	results, ok := r.results[kind]
	if !ok {
		return nil
	}
	return append([]ProbeResult(nil), results...)
}

// PackageProbeTarget 优先使用本次要取的锁内制品。无锁的查询与监督使用公开的通用 wheel，
// 只取同一个 256 KiB 窗口，不访问或合并任何索引页。
func PackageProbeTarget(path string) ProbeTarget {
	if path == "" {
		path = "71/46/17f022dd3e953bf20a04a028a21ec746d942f8d2af30fa0f124fa0e6a684/pygments-2.21.0-py3-none-any.whl"
	}
	return ProbeTarget{Kind: KindPackageIndex, Path: path, WindowBytes: DefaultProbeWindowBytes}
}

// ProbePackages 执行有界制品探测。测速与缓存锁互不重叠，写入失败时保留本轮实测顺序。
func (r *Ranker) ProbePackages(ctx context.Context, h PackageHistory, path string) (PackagePlans, error) {
	target := PackageProbeTarget(path)
	return r.packagePlans(ctx, h, &target)
}

// CachedPackages 供没有可规划制品的依赖同步复用实测顺序，不为此发起网络请求。
func (r *Ranker) CachedPackages(ctx context.Context, h PackageHistory) (PackagePlans, error) {
	return r.packagePlans(ctx, h, nil)
}

func (r *Ranker) packagePlans(ctx context.Context, h PackageHistory, target *ProbeTarget) (PackagePlans, error) {
	// 嵌入式监督器允许省略策略，此时与启动时的目录规划使用相同的缺省策略。
	if h.Policy.preferred == nil {
		h.Policy.preferred = make(map[Kind]string)
	}
	base, err := r.basePlan(ctx, h.Policy, KindPackageIndex)
	if err != nil {
		return PackagePlans{}, err
	}
	if base.Offline() {
		return h.Plans(ctx, base), nil
	}
	ranked, results, err := r.rank(ctx, h.Policy, base, target)
	if err != nil {
		return PackagePlans{}, err
	}
	plans := h.packagePlans(base, ranked, h.RecordProbe(ctx, results))
	plans.Probes = results
	return plans, nil
}

// PlanFunc 返回可注入各消费方的尝试顺序构造函数。
func (r *Ranker) PlanFunc() PlanFunc {
	return r.Plan
}

// Warm 依次为给定 Kind 取一次顺序，用于在首个网络 stage 之前把测速做完并发出事件。
func (r *Ranker) Warm(ctx context.Context, policy Policy, kinds ...Kind) error {
	for _, kind := range kinds {
		if _, err := r.Plan(ctx, policy, kind); err != nil {
			return err
		}
	}
	return nil
}

// Plan 是 PlanFunc 的实现：目录顺序 → 缓存命中直接返回 → 否则有目标就探测并排序。
func (r *Ranker) Plan(ctx context.Context, policy Policy, kind Kind) (Plan, error) {
	base, err := r.basePlan(ctx, policy, kind)
	if err != nil || base.Offline() {
		return base, err
	}
	r.mu.Lock()
	registered, ok := r.targets[kind]
	r.mu.Unlock()
	var target *ProbeTarget
	if ok {
		target = &registered
	}
	ranked, _, err := r.rank(ctx, policy, base, target)
	return ranked, err
}

func (r *Ranker) basePlan(ctx context.Context, policy Policy, kind Kind) (Plan, error) {
	if r == nil {
		return Plan{}, fmt.Errorf("%w: ranker is nil", ErrInvalidRankerOption)
	}
	if ctx == nil {
		return Plan{}, fmt.Errorf("%w: nil context", ErrInvalidRankerOption)
	}
	if err := ctx.Err(); err != nil {
		return Plan{}, err
	}
	return BuildPlan(r.catalog, policy, kind)
}

// rank 将探针和顺序一起返回。并发请求不能以另一个策略最后写入的 Results 为准。
func (r *Ranker) rank(ctx context.Context, policy Policy, base Plan, target *ProbeTarget) (Plan, []ProbeResult, error) {
	kind := base.Kind()
	seal := base.Seal()
	pinned, _ := policy.Preferred(kind)
	if kind == KindPackageIndex && pinned != "" {
		// 显式 pypi 与缺省目录的顺序相同，但前者禁止将官方源排到测速胜者之后。
		seal += ":" + pinned
	}
	// 缓存查找与在途登记必须连续。等待者在前一轮取消或缓存被替换后重新检查。
	var done chan struct{}
	for {
		if err := ctx.Err(); err != nil {
			return Plan{}, nil, err
		}
		r.mu.Lock()
		if ranked, results, ok := r.cache.Lookup(kind, seal); ok {
			r.results[kind] = results
			r.mu.Unlock()
			return ranked, append([]ProbeResult(nil), results...), nil
		}
		if target == nil {
			r.mu.Unlock()
			return base, nil, nil
		}
		if waiter, running := r.inflight[seal]; running {
			r.mu.Unlock()
			select {
			case <-waiter:
				continue
			case <-ctx.Done():
				return Plan{}, nil, ctx.Err()
			}
		}
		done = make(chan struct{})
		r.inflight[seal] = done
		r.mu.Unlock()
		break
	}
	defer func() {
		r.mu.Lock()
		delete(r.inflight, seal)
		r.mu.Unlock()
		close(done)
	}()

	ranked, results, err := r.probeAndRank(ctx, base, *target, pinned)
	if err != nil {
		return Plan{}, nil, err
	}
	if kind == KindPackageIndex {
		at := r.cache.now().UTC()
		for i := range results {
			results[i].probedAt = at
		}
	}
	r.mu.Lock()
	r.results[kind] = append([]ProbeResult(nil), results...)
	r.cache.Store(kind, seal, ranked, results)
	r.mu.Unlock()
	if r.ranked != nil {
		if err := r.ranked(kind, ranked, append([]ProbeResult(nil), results...)); err != nil {
			return Plan{}, nil, err
		}
	}
	return ranked, results, nil
}

// probeAndRank 执行一次探测并排序；探测失败退回 base，只有取消与报告回调错误会返回 error。
func (r *Ranker) probeAndRank(ctx context.Context, base Plan, target ProbeTarget, pinned string) (Plan, []ProbeResult, error) {
	total := len(base.sources)
	completed := 0
	var reportErr error
	results, err := r.prober.Probe(ctx, base, target, func(result ProbeResult) {
		if r.report == nil || reportErr != nil {
			return
		}
		completed++
		if callbackErr := r.report(base.kind, result, completed, total); callbackErr != nil {
			reportErr = callbackErr
		}
	})
	if reportErr != nil {
		return Plan{}, nil, reportErr
	}
	if err != nil {
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return Plan{}, nil, err
		}
		r.log(fmt.Sprintf("network probe for %s failed, keeping catalog order: %v", base.kind, err))
		return base, nil, nil
	}
	ranked, rankErr := RankPlan(base, results, pinned)
	if rankErr != nil {
		r.log(fmt.Sprintf("network ranking for %s failed, keeping catalog order: %v", base.kind, rankErr))
		return base, results, nil
	}
	return ranked, orderResults(ranked, results), nil
}

// orderResults 把探测结果按最终尝试顺序重排，供 result.details.networkProbe 直接输出。
func orderResults(ranked Plan, results []ProbeResult) []ProbeResult {
	byKey := make(map[string]ProbeResult, len(results))
	for _, result := range results {
		byKey[result.Source.Key()] = result
	}
	ordered := make([]ProbeResult, 0, len(ranked.sources))
	for _, source := range ranked.sources {
		if result, ok := byKey[source.Key()]; ok {
			ordered = append(ordered, result)
		}
	}
	return ordered
}

func (r *Ranker) log(message string) {
	if r.logger != nil {
		r.logger(message)
	}
}
