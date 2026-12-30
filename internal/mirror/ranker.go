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

	mu      sync.Mutex // 保护 targets 与 rounds
	targets map[Kind]ProbeTarget
	rounds  map[probeKey]*probeRound
}

// 同一策略共用在途探测。完成后只记本次操作用过的缓存编号，避免把另一操作的新测量归给本次。
type probeRound struct {
	done       chan struct{}
	generation uint64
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
		catalog: catalog,
		cache:   NewProbeCache(time.Now, DefaultProbeCacheTTL),
		targets: make(map[Kind]ProbeTarget, len(AllKinds())),
		rounds:  make(map[probeKey]*probeRound, len(AllKinds())),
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

// SetTarget 只登记可复用的非包索引目标。包制品按锁选择，由 ProbePackages 随本次调用传递。
func (r *Ranker) SetTarget(kind Kind, target ProbeTarget) {
	if r == nil || kind == KindPackageIndex || !kind.Valid() || target.Kind != kind {
		return
	}
	r.mu.Lock()
	r.targets[kind] = target
	r.mu.Unlock()
}

// Results 返回本策略最近一次探测的结果，未探测过返回 nil。
func (r *Ranker) Results(kind Kind, policy Policy) []ProbeResult {
	if r == nil || policy.Offline() {
		return nil
	}
	base, err := BuildPlan(r.catalog, policy.OrDefault(), kind)
	if err != nil {
		return nil
	}
	pinned, _ := policy.Preferred(kind)
	key := probeKeyFor(base, pinned)
	r.mu.Lock()
	defer r.mu.Unlock()
	round := r.rounds[key]
	if round == nil {
		return nil
	}
	return r.cache.measurements(key, round.generation)
}

// ProbeTime 是包源测量的时钟。独立读写同一份 PackageHistory 时也应使用这个时钟。
func (r *Ranker) ProbeTime() time.Time {
	return r.cache.now()
}

// PackageProbeTarget 优先使用本次要取的锁内制品。无锁的查询与监督使用公开的通用 wheel，
// 只取同一个 256 KiB 窗口，不访问或合并任何索引页。
func PackageProbeTarget(path string) ProbeTarget {
	if path == "" {
		path = "71/46/17f022dd3e953bf20a04a028a21ec746d942f8d2af30fa0f124fa0e6a684/pygments-2.21.0-py3-none-any.whl"
	}
	return ProbeTarget{Kind: KindPackageIndex, Path: path, WindowBytes: DefaultProbeWindowBytes}
}

// ProbePackages 执行有界制品探测。测量、健康记录与排序统一使用 ProbeTime，不修改调用方的 h.Clock。
// 测速与缓存锁互不重叠，写入失败时保留本轮实测顺序。
func (r *Ranker) ProbePackages(ctx context.Context, h PackageHistory, path string) (PackagePlans, error) {
	target := PackageProbeTarget(path)
	return r.packagePlans(ctx, h, &target)
}

// CachedPackages 按 ProbeTime 复用实测顺序，不发起网络请求或更新健康记录。
func (r *Ranker) CachedPackages(ctx context.Context, h PackageHistory) (PackagePlans, error) {
	return r.packagePlans(ctx, h, nil)
}

func (r *Ranker) packagePlans(ctx context.Context, h PackageHistory, target *ProbeTarget) (PackagePlans, error) {
	h.Policy = h.Policy.OrDefault()
	base, err := r.basePlan(ctx, h.Policy, KindPackageIndex)
	if err != nil {
		return PackagePlans{}, err
	}
	if base.Offline() {
		return h.Plans(ctx, base), nil
	}
	h.Clock = r.ProbeTime
	var plans PackagePlans
	_, results, err := r.rank(ctx, h.Policy, base, target, func(probes []ProbeResult) Plan {
		// 新探测只合并一次。事件、诊断和实际下载共用包含冷却及上次成功源的顺序。
		// 落盘和进程缓存共用探测结束时刻，不能用稍后的缓存写入时间给测量续期。
		at := h.now()
		h.Clock = func() time.Time { return at }
		plans = h.packagePlans(base, h.RecordProbe(ctx, probes), nil)
		for i := range probes {
			probes[i].cachedAt = at
		}
		return plans.Artifacts
	})
	if err != nil {
		return PackagePlans{}, err
	}
	if plans.State != nil {
		return plans, nil
	}
	if target == nil {
		// 纯缓存查询不升级旧文件，也不为另一个工作区回写进程测量。
		return h.packagePlans(base, h.Snapshot(ctx), results), nil
	}
	return h.packagePlans(base, h.RecordProbe(ctx, results), results), nil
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

// Plan 对包索引仅返回策略允许的目录顺序，不能把制品测速或其缓存带入元数据规划。
// 其他类别优先复用缓存，未命中且有目标时才探测并排序。
func (r *Ranker) Plan(ctx context.Context, policy Policy, kind Kind) (Plan, error) {
	base, err := r.basePlan(ctx, policy, kind)
	if err != nil || base.Offline() || kind == KindPackageIndex {
		return base, err
	}
	r.mu.Lock()
	registered, ok := r.targets[kind]
	r.mu.Unlock()
	var target *ProbeTarget
	if ok {
		target = &registered
	}
	ranked, _, err := r.rank(ctx, policy, base, target, nil)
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

// 指定目录首项时基础顺序不变，但该项必须始终置顶，不能与未指定首选的测量共用排名。
func probeKeyFor(base Plan, pinned string) probeKey {
	key := probeKey{base.Kind(), base.Seal()}
	if pinned != "" {
		key.seal += ":" + pinned
	}
	return key
}

// rank 将探针和顺序一起返回。并发请求不能以另一个策略最后写入的 Results 为准。
func (r *Ranker) rank(ctx context.Context, policy Policy, base Plan, target *ProbeTarget, packageOrder func([]ProbeResult) Plan) (Plan, []ProbeResult, error) {
	kind := base.Kind()
	pinned, _ := policy.Preferred(kind)
	key := probeKeyFor(base, pinned)
	// 缓存查找与在途登记必须连续。等待者在前一轮取消或缓存被替换后重新检查。
	var round *probeRound
	for {
		if err := ctx.Err(); err != nil {
			return Plan{}, nil, err
		}
		r.mu.Lock()
		round = r.rounds[key]
		if round == nil {
			round = &probeRound{}
			r.rounds[key] = round
		}
		if entry, ok := r.cache.lookup(key); ok {
			round.generation = entry.generation
			r.mu.Unlock()
			return entry.plan, entry.results, nil
		}
		if target == nil {
			r.mu.Unlock()
			return base, nil, nil
		}
		if waiter := round.done; waiter != nil {
			r.mu.Unlock()
			select {
			case <-waiter:
				continue
			case <-ctx.Done():
				return Plan{}, nil, ctx.Err()
			}
		}
		round.done = make(chan struct{})
		r.mu.Unlock()
		break
	}
	defer func() {
		r.mu.Lock()
		close(round.done)
		round.done = nil
		r.mu.Unlock()
	}()

	results, err := r.probe(ctx, base, *target)
	if err != nil {
		return Plan{}, nil, err
	}
	if len(results) == 0 {
		return base, nil, nil
	}
	var ranked Plan
	if packageOrder != nil {
		results = append([]ProbeResult(nil), results...)
		ranked = packageOrder(results)
	} else {
		ranked, err = RankPlan(base, results, pinned)
		if err != nil {
			r.log(fmt.Sprintf("network ranking for %s failed, keeping catalog order: %v", kind, err))
			ranked = base
		}
	}
	results = orderResults(ranked, results)
	r.mu.Lock()
	round.generation = r.cache.store(key, ranked, results)
	r.mu.Unlock()
	if r.ranked != nil {
		if err := r.ranked(kind, ranked, append([]ProbeResult(nil), results...)); err != nil {
			return Plan{}, nil, err
		}
	}
	return ranked, results, nil
}

// probe 只采集测量。探测器故障不缓存，取消与报告回调错误交给调用方。
func (r *Ranker) probe(ctx context.Context, base Plan, target ProbeTarget) ([]ProbeResult, error) {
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
		return nil, reportErr
	}
	if err != nil {
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return nil, err
		}
		r.log(fmt.Sprintf("network probe for %s failed, keeping catalog order: %v", base.kind, err))
		return nil, nil
	}
	return results, nil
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
