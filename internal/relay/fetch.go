package relay

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"io"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/AUTO-MAS-Project/AUTO-MAS-Runtime/internal/mirror"
	"github.com/AUTO-MAS-Project/AUTO-MAS-Runtime/internal/version"
)

var errAllSourcesFailed = errors.New("relay: all sources failed")

const (
	minSlowBytes    = 512 << 10
	minSlowDuration = 3 * time.Second
	minPackageRate  = 256 << 10
)

// fileSpec 描述一次取回的目标：登记过的 Item 带大小与摘要，未登记文件由 HEAD 补大小。
type fileSpec struct {
	key    fileKey
	name   string
	size   int64
	digest []byte
}

// engine 是逐文件取回引擎：维护登记制品、各路由的上游列表与失败剔除、文件槽位，
// 并把字节流交给 tracker 与 ledger。
type engine struct {
	cfg     Config
	client  httpClient
	timers  timerFactory
	logger  func(level, message string, fields map[string]any)
	staging *staging
	tracker *tracker
	ledger  *ledger
	baseURL string

	slots       chan struct{}
	slotWaiting chan struct{}
	clock       func() time.Time

	mu        sync.Mutex // 保护 items、upstreams、strikes 和 slowUntil。
	items     map[string]Item
	upstreams map[Route][]Upstream
	strikes   map[Route]map[string]int
	slowUntil map[string]time.Time // 仅制品路由，后台刷新顺序时仍保留冷却。
}

func newEngine(
	cfg Config,
	deps Deps,
	private internals,
	staging *staging,
	baseURL string,
	onStop func(),
) *engine {
	e := &engine{
		cfg:         cfg,
		client:      deps.Client,
		timers:      private.timers,
		logger:      deps.Logger,
		staging:     staging,
		ledger:      newLedger(),
		baseURL:     baseURL,
		slots:       make(chan struct{}, cfg.MaxFiles),
		slotWaiting: private.slotWaiting,
		clock:       deps.Clock,
		items:       make(map[string]Item, len(cfg.Items)),
		upstreams:   make(map[Route][]Upstream, len(cfg.Upstreams)),
		strikes:     make(map[Route]map[string]int, len(cfg.Upstreams)),
	}
	e.tracker = newTracker(deps.Clock, deps.Progress, onStop)
	for route, list := range cfg.Upstreams {
		e.upstreams[route] = append([]Upstream(nil), list...)
		e.strikes[route] = make(map[string]int)
	}
	e.register(cfg.Items)
	return e
}

// register 追加登记制品；已登记路径不重复计入总量，非法条目记日志后跳过。
func (e *engine) register(items []Item) {
	e.mu.Lock()
	defer e.mu.Unlock()
	for _, item := range items {
		if err := validateItem(item); err != nil {
			e.log("warning", "relay item rejected", map[string]any{"item": item.Path})
			continue
		}
		if _, exists := e.items[item.Path]; exists {
			continue
		}
		e.items[item.Path] = item
		e.tracker.addTotal(item.Size)
	}
}

func (e *engine) summary() Summary {
	return e.ledger.summary()
}

func (e *engine) log(level, message string, fields map[string]any) {
	if e.logger != nil {
		e.logger(level, message, fields)
	}
}

// fetch 取回一个文件到暂存目录：先占文件槽位，再按登记情况决定校验策略与取回方式。
func (e *engine) fetch(ctx context.Context, route Route, path string) (string, error) {
	if e.tracker.isStopped() {
		return "", errAllSourcesFailed
	}
	if err := e.acquireSlot(ctx); err != nil {
		return "", err
	}
	defer e.releaseSlot()
	spec := e.describe(route, path)
	if spec.digest == nil && route != RoutePackages {
		// Python 分发沿用原策略，从首个可测长的源获取分片大小。
		for _, src := range e.routeUpstreams(ctx, route) {
			size, outcome := e.probeSize(ctx, spec.key, src, nil)
			if outcome == OutcomeCancelled {
				return "", ctx.Err()
			}
			if outcome == "" {
				spec.size = size
				break
			}
		}
		if spec.size > e.cfg.MaxUnregisteredBytes {
			return "", errAllSourcesFailed
		}
		if spec.size > 0 {
			e.tracker.addTotal(spec.size)
		}
	}
	return e.download(ctx, spec)
}

func (e *engine) acquireSlot(ctx context.Context) error {
	select {
	case e.slots <- struct{}{}:
		return nil
	default:
	}
	if e.slotWaiting != nil {
		select {
		case e.slotWaiting <- struct{}{}:
		default:
		}
	}
	select {
	case e.slots <- struct{}{}:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (e *engine) releaseSlot() {
	<-e.slots
}

// describe 把请求路径映射到登记制品；登记路径与请求路径都是 URL 形态，按原样与解码后各比一次。
func (e *engine) describe(route Route, path string) fileSpec {
	spec := fileSpec{
		key:  fileKey{route: route, path: path},
		name: displayName(path),
	}
	if route != RoutePackages {
		return spec
	}
	e.mu.Lock()
	item, ok := e.items[path]
	if !ok {
		if decoded, err := url.PathUnescape(path); err == nil {
			item, ok = e.items[decoded]
		}
	}
	e.mu.Unlock()
	if ok {
		digest, err := hex.DecodeString(item.SHA256)
		if err == nil {
			spec.size = item.Size
			spec.digest = digest
		}
	}
	return spec
}

func displayName(path string) string {
	last := path
	if index := strings.LastIndex(path, "/"); index >= 0 {
		last = path[index+1:]
	}
	if decoded, err := url.PathUnescape(last); err == nil {
		return decoded
	}
	return last
}

// probeSize 只测当前源的长度。由下载循环统一记录失败，避免同一故障重复请求和冷却。
func (e *engine) probeSize(ctx context.Context, key fileKey, upstream Upstream, attempt *AttemptOutcome) (int64, Outcome) {
	handle, outcome := e.open(ctx, key.route, http.MethodHead, upstream.Base+key.path, nil, attempt)
	if outcome != "" {
		return 0, outcome
	}
	defer handle.close()
	response := handle.response
	status := response.StatusCode
	if key.route == RoutePackages && (status == http.StatusMethodNotAllowed || status == http.StatusNotImplemented) {
		// 源可能只支持 GET，正文仍须满足未登记制品的大小限制。
		return 0, ""
	}
	if status != http.StatusOK {
		diagnoseAttempt([]*AttemptOutcome{attempt}, "http_status", "request", status, nil)
		return 0, OutcomeHTTPStatus
	}
	if !upstream.AcceptRange && strings.EqualFold(response.Header.Get("Accept-Ranges"), "bytes") {
		e.markAcceptRange(key.route, upstream.Key)
	}
	return max(0, response.ContentLength), ""
}

// setUpstreams 替换路由的上游顺序；已被剔除（两次哈希不符）的源保持剔除，AcceptRange 采用新一轮探测值。
func (e *engine) setUpstreams(route Route, upstreams []Upstream) {
	e.mu.Lock()
	defer e.mu.Unlock()
	replaced := make([]Upstream, 0, len(upstreams))
	for _, upstream := range upstreams {
		if e.strikes[route] != nil && e.strikes[route][upstream.Key] >= 2 {
			continue
		}
		replaced = append(replaced, upstream)
	}
	e.upstreams[route] = replaced
	if e.strikes[route] == nil {
		e.strikes[route] = make(map[string]int)
	}
}

// routeUpstreams 返回路由的上游快照。包索引和制品按冷却情况重排，已剔除的源不补回。
func (e *engine) routeUpstreams(ctx context.Context, route Route) []Upstream {
	list, _ := e.upstreamSnapshot(ctx, route)
	return list
}

// 排序和调度使用同一份冷却快照，实际故障仍允许按完整队列回退。
func (e *engine) upstreamSnapshot(ctx context.Context, route Route) ([]Upstream, func(string) bool) {
	e.mu.Lock()
	list := append([]Upstream(nil), e.upstreams[route]...)
	var slow []string
	if route == RoutePackages && len(e.slowUntil) > 0 {
		now := e.now()
		for key, until := range e.slowUntil {
			if now.Before(until) {
				slow = append(slow, key)
			} else {
				delete(e.slowUntil, key)
			}
		}
	}
	e.mu.Unlock()
	ready := func(key string) bool { return !slices.Contains(slow, key) }
	if h := e.cfg.PackageHistory; h != nil && (route == RouteSimple || route == RoutePackages) {
		compare, available := h.UpstreamOrder(ctx, route == RouteSimple, slow)
		slices.SortStableFunc(list, func(a, b Upstream) int { return compare(a.Key, b.Key) })
		ready = available
	} else if len(slow) != 0 {
		readyFirst(list, ready)
	}
	return list, ready
}

func readyFirst(queue []Upstream, ready func(string) bool) {
	slices.SortStableFunc(queue, func(a, b Upstream) int {
		if ready(a.Key) == ready(b.Key) {
			return 0
		}
		if ready(a.Key) {
			return -1
		}
		return 1
	})
}

func (e *engine) markAcceptRange(route Route, key string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	list := e.upstreams[route]
	for i := range list {
		if list[i].Key == key {
			list[i].AcceptRange = true
		}
	}
}

// 包源按请求开始时的顺序尝试，其他路由跟随实时调速。两者都跳过已失败或被并发剔除的源。
func (e *engine) nextUpstream(route Route, queue []Upstream, failed map[string]bool, current string) (Upstream, bool) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if queue == nil {
		queue = e.upstreams[route]
	}
	for _, upstream := range queue {
		if upstream.Key != current && !failed[upstream.Key] && e.strikes[route][upstream.Key] < 2 {
			return upstream, true
		}
	}
	return Upstream{}, false
}

// demoteUpstream 让后续文件避开慢源，全源偏慢时仍可兜底。制品短时冷却，其他路由沿用会话降级。
func (e *engine) demoteUpstream(route Route, key string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if route == RoutePackages {
		if e.slowUntil == nil {
			e.slowUntil = make(map[string]time.Time)
		}
		e.slowUntil[key] = e.now().Add(mirror.PackageSlowCooldown)
		return
	}
	list := e.upstreams[route]
	index := -1
	for i, upstream := range list {
		if upstream.Key == key {
			index = i
			break
		}
	}
	if index < 0 || index == len(list)-1 {
		return
	}
	demoted := list[index]
	reordered := append(append(make([]Upstream, 0, len(list)), list[:index]...), list[index+1:]...)
	e.upstreams[route] = append(reordered, demoted)
}

// strike 记一次哈希不符；同一源在本中继生命周期内第二次即从该路由剔除。
func (e *engine) strike(route Route, key string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.strikes[route][key]++
	if e.strikes[route][key] < 2 {
		return
	}
	list := e.upstreams[route]
	kept := list[:0]
	for _, upstream := range list {
		if upstream.Key != key {
			kept = append(kept, upstream)
		}
	}
	e.upstreams[route] = kept
	e.log("warning", "relay upstream evicted after repeated checksum mismatch", map[string]any{
		"route":  route.String(),
		"source": key,
	})
}

// download 先尝试分片，再逐源单流取回直到成功或源耗尽；成功文件从 .part 改名为最终暂存路径。
func (e *engine) download(ctx context.Context, spec fileSpec) (string, error) {
	target := e.staging.pathFor(spec.key.route, spec.key.path)
	part := target + ".part"
	e.staging.track(target)
	e.staging.track(part)
	defer func() { _ = e.staging.remove(part) }() // part 只属于本次取回，失败也不留存。
	plan := newChunkPlan(e.clock)
	// 包制品以登记的大小和摘要为分片前提，Python 分发包仍沿用原策略。
	if (spec.key.route != RoutePackages || spec.digest != nil) && e.tryChunked(ctx, spec, part, plan) {
		attempt := AttemptOutcome{}
		if path, ok := e.publish(ctx, spec, part, target, plan, &attempt); ok {
			return path, nil
		}
		plan.attempts = append(plan.attempts, attempt)
	}
	var queue, deferredSlow []Upstream
	if spec.key.route == RoutePackages {
		queue = e.routeUpstreams(ctx, spec.key.route)
	}
	retryingSlow := false
	for ctx.Err() == nil {
		upstream, ok := e.nextUpstream(spec.key.route, queue, plan.failed, "")
		if !ok && len(deferredSlow) != 0 {
			// 备选可能缺件或在切换时被并发剔除。低速源尚未真正失败，按原顺序
			// 各给一次整件兜底机会，不再因速度中断，也不放回已校验失败的源。
			queue, deferredSlow = deferredSlow, nil
			retryingSlow = true
			for _, slow := range queue {
				delete(plan.failed, slow.Key)
			}
			continue
		}
		if !ok {
			break
		}
		clear(plan.contributions)
		attempt := AttemptOutcome{Source: upstream.Key}
		startedAt := e.now()
		slow := false
		onSlow := func(canSwitch bool) bool {
			slow = true
			// 同一中继的后续文件立即降级，不依赖跨进程缓存写入成功。
			e.demoteUpstream(spec.key.route, upstream.Key)
			if !canSwitch || retryingSlow {
				return false
			}
			// 判断时再查剔除表，不能把别的下载刚淘汰的源算作备选。
			_, ready := e.upstreamSnapshot(ctx, spec.key.route)
			// 把仍可用的备选提前，保留请求开始时的源集合及故障兜底。
			readyFirst(queue, ready)
			next, ok := e.nextUpstream(spec.key.route, queue, plan.failed, upstream.Key)
			return ok && ready(next.Key)
		}
		trial := spec
		var received, temporarySize int64
		var outcome Outcome
		if spec.key.route == RoutePackages && spec.digest == nil {
			trial.size, outcome = e.probeSize(ctx, spec.key, upstream, &attempt)
			if trial.size > 0 && trial.size <= e.cfg.MaxUnregisteredBytes {
				temporarySize = trial.size
				e.tracker.addTotal(temporarySize)
			}
		}
		if outcome == "" {
			received, outcome = e.singleStream(ctx, trial, upstream, part, plan.contributions, onSlow, &attempt)
		}
		if outcome == OutcomeSlowSource {
			deferredSlow = append(deferredSlow, upstream)
		}
		if slow {
			// 分片 worker 已退出。整件重试沿用判慢记录，读取响应体时不写磁盘缓存。
			plan.slow[upstream.Key] = true
			if h := e.cfg.PackageHistory; h != nil {
				h.RecordFailure(ctx, upstream.Key, "", "slow")
			}
		}
		if outcome == "" {
			if trial.size == 0 {
				trial.size, temporarySize = received, received
				e.tracker.addTotal(received)
			}
			if path, ok := e.publish(ctx, trial, part, target, plan, &attempt); ok {
				return path, nil
			}
			outcome = OutcomeNetwork
		}
		e.finishAttempt(ctx, spec.key.route, &attempt, outcome, startedAt)
		plan.markFailed(upstream.Key, outcome, &attempt)
		e.tracker.reset(spec.key, temporarySize)
		e.log("warning", "relay attempt failed", attemptLogFields(attempt, spec.key.route, spec.name))
		if outcome == OutcomeChecksumMismatch {
			e.strike(spec.key.route, upstream.Key)
		}
		if outcome == OutcomeCancelled {
			break
		}
	}
	e.tracker.fail(spec.key, spec.name)
	e.ledger.failed(spec.name, plan.attempts)
	return "", errAllSourcesFailed
}

// publish 把完整的 part 改名为最终暂存路径并记账；改名失败时记日志并让调用方换源重来。
func (e *engine) publish(
	ctx context.Context,
	spec fileSpec,
	part string,
	target string,
	plan *chunkPlan,
	diagnostics ...*AttemptOutcome,
) (string, bool) {
	if err := os.Rename(part, target); err != nil {
		diagnoseAttempt(diagnostics, "filesystem_publish", "publish", 0, err)
		if len(diagnostics) > 0 && diagnostics[0] != nil {
			diagnostics[0].Outcome = OutcomeNetwork
		}
		e.log("warning", "relay staged file publish failed", map[string]any{
			"item": spec.name, "error": err.Error(),
		})
		return "", false
	}
	best := topSource(plan.contributions)
	e.ledger.delivered(spec.size, plan.contributions)
	e.tracker.complete(spec.key, spec.name, best, spec.size)
	// 冷却落盘可能因锁竞争跳过，不能只靠磁盘记录排除慢源。
	if h := e.cfg.PackageHistory; spec.key.route == RoutePackages && h != nil && !plan.isSlow(best) {
		e.mu.Lock()
		until := e.slowUntil[best]
		e.mu.Unlock()
		if until.IsZero() || !e.now().Before(until) {
			h.Remember(ctx, best, "")
		}
	}
	return target, true
}

// TopSource 返回下载摘要中贡献字节最多的源，无记录时返回空字符串。
func (s Summary) TopSource() string { return topSource(s.BySource) }

// topSource 返回贡献字节最多的源；并列时取 key 字典序最小的，保证结果稳定。
func topSource(contributions map[string]int64) string {
	best := ""
	var bestCount int64 = -1
	for key, count := range contributions {
		if count > bestCount || (count == bestCount && key < best) {
			best, bestCount = key, count
		}
	}
	return best
}

// singleStream 从一个源整文件 GET 到 part；contributions 记录该源实际贡献的字节。
// 返回实际收到的字节数与结局，结局为空即成功。
func (e *engine) singleStream(
	ctx context.Context,
	spec fileSpec,
	upstream Upstream,
	part string,
	contributions map[string]int64,
	onSlow func(canSwitch bool) bool,
	diagnostics ...*AttemptOutcome,
) (int64, Outcome) {
	url := upstream.Base + spec.key.path
	expected := spec.size
	unregistered := spec.digest == nil && spec.key.route == RoutePackages
	if unregistered && expected > e.cfg.MaxUnregisteredBytes {
		diagnoseAttempt(diagnostics, "size_limit", "response_size", 0, nil)
		return 0, OutcomeNetwork
	}
	handle, outcome := e.open(ctx, spec.key.route, http.MethodGet, url, nil, diagnostics...)
	if outcome != "" {
		return 0, outcome
	}
	defer handle.close()
	response := handle.response
	if response.StatusCode != http.StatusOK {
		diagnoseAttempt(diagnostics, "http_status", "request", response.StatusCode, nil)
		return 0, OutcomeHTTPStatus
	}
	if expected > 0 && response.ContentLength >= 0 && response.ContentLength != expected {
		diagnoseAttempt(diagnostics, "size_mismatch", "response_size", 0, nil)
		return 0, OutcomeNetwork
	}
	out, err := os.OpenFile(part, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
	if err != nil {
		diagnoseAttempt(diagnostics, "filesystem_open", "open", 0, err)
		e.log("warning", "relay staging open failed", map[string]any{"item": spec.name, "error": err.Error()})
		return 0, OutcomeNetwork
	}
	hasher := sha256.New()
	limit := expected
	if spec.digest == nil && (limit == 0 || limit > e.cfg.MaxUnregisteredBytes) {
		limit = e.cfg.MaxUnregisteredBytes
	}
	// 低速恰好在最后一块触发时，保留已收齐的内容做长度与摘要校验。
	length := expected
	if length == 0 {
		length = response.ContentLength
	}
	// 从响应体开始计时，HEAD 和连接建立耗时由各自的超时处理。
	started := e.now()
	var transferred int64
	received, outcome := e.readBody(ctx, handle, io.MultiWriter(out, hasher), limit, func(count int64) (Outcome, time.Duration) {
		e.tracker.add(spec.key, spec.name, upstream.Key, count)
		transferred += count
		if spec.key.route != RoutePackages || onSlow == nil || transferred < minSlowBytes {
			return "", 0
		}
		complete := length > 0 && transferred >= length
		wait := slowCheckAfter(transferred, e.now().Sub(started))
		if wait <= 0 {
			if onSlow(length <= 0 || length-transferred > minSlowBytes) {
				return OutcomeSlowSource, 0
			}
			// 接近完成或已无可用备选，继续到正常校验和交付。
			onSlow = nil
		}
		if complete {
			return "", 0
		}
		return "", wait
	}, diagnostics...)
	if closeErr := out.Close(); closeErr != nil && outcome == "" {
		diagnoseAttempt(diagnostics, "filesystem_close", "close", 0, closeErr)
		outcome = OutcomeNetwork
	}
	if outcome != "" {
		return received, outcome
	}
	if (expected > 0 && received != expected) || (unregistered && received == 0) {
		diagnoseAttempt(diagnostics, "size_mismatch", "response_size", 0, nil)
		return received, OutcomeNetwork
	}
	if spec.digest != nil && subtle.ConstantTimeCompare(hasher.Sum(nil), spec.digest) != 1 {
		diagnoseAttempt(diagnostics, "checksum_mismatch", "verify", 0, nil)
		return received, OutcomeChecksumMismatch
	}
	contributions[upstream.Key] += received
	return received, ""
}

// slowCheckAfter 返回没有新数据时首次满足低速条件的剩余时间。
// 均速恰好等于阈值仍正常，按整秒和余数分开换算以免大文件乘法溢出。
func slowCheckAfter(received int64, elapsed time.Duration) time.Duration {
	at := time.Duration(received/minPackageRate)*time.Second +
		time.Duration(received%minPackageRate)*time.Second/minPackageRate + time.Nanosecond
	return max(minSlowDuration, at) - elapsed
}

// upstreamHandle 持有一个已返回响应头的上游响应及其取消函数。
type upstreamHandle struct {
	response *http.Response
	cancel   context.CancelFunc
	route    Route
}

func (h *upstreamHandle) close() {
	h.cancel()
	if h.response != nil && h.response.Body != nil {
		// 关闭失败意味着连接已断，没有可恢复的动作。
		_ = h.response.Body.Close()
	}
}

type doResult struct {
	response *http.Response
	err      error
}

// open 发起请求并在连接超时内等待响应头；只在这里拼上游 URL 之外的任何东西都不会被接受。
func (e *engine) open(
	ctx context.Context,
	route Route,
	method string,
	target string,
	headers map[string]string,
	diagnostics ...*AttemptOutcome,
) (*upstreamHandle, Outcome) {
	if _, err := validateHTTPSURL(target); err != nil {
		diagnoseAttempt(diagnostics, "url_policy", "request", 0, nil)
		return nil, OutcomeNetwork
	}
	requestCtx, cancel := context.WithCancel(ctx)
	request, err := http.NewRequestWithContext(requestCtx, method, target, nil)
	if err != nil {
		cancel()
		diagnoseAttempt(diagnostics, "request_invalid", "request", 0, nil)
		return nil, OutcomeNetwork
	}
	request.Header.Set("Accept-Encoding", "identity")
	request.Header.Set("User-Agent", version.UserAgent())
	for key, value := range headers {
		request.Header.Set(key, value)
	}
	results := make(chan doResult, 1)
	go func() {
		response, doErr := e.client.Do(request)
		results <- doResult{response: response, err: doErr}
	}()
	timeout := e.cfg.ConnectTimeout
	if route == RouteSimple {
		timeout = min(timeout, simpleFirstByteTimeout)
	}
	connectTimer := e.timers(timeout)
	var (
		result  doResult
		outcome Outcome
	)
	select {
	case result = <-results:
		stopAndDrainTimer(connectTimer)
		switch {
		case ctx.Err() != nil:
			outcome = OutcomeCancelled
		case result.err != nil:
			diagnoseNetwork(diagnostics, result.err)
			outcome = OutcomeNetwork
		case result.response == nil:
			diagnoseAttempt(diagnostics, "response_invalid", "request", 0, nil)
			outcome = OutcomeNetwork
		}
	case <-ctx.Done():
		stopAndDrainTimer(connectTimer)
		cancel()
		result = <-results
		outcome = OutcomeCancelled
	case <-connectTimer.C():
		cancel()
		result = <-results
		outcome = OutcomeConnectTimeout
		diagnoseAttempt(diagnostics, "connect_timeout", "request", 0, nil)
		if ctx.Err() != nil {
			outcome = OutcomeCancelled
		}
	}
	if outcome != "" {
		if result.response != nil && result.response.Body != nil {
			_ = result.response.Body.Close()
		}
		cancel()
		return nil, outcome
	}
	if err := validateFinalURL(result.response); err != nil {
		diagnoseAttempt(diagnostics, "url_policy", "request", 0, nil)
		_ = result.response.Body.Close()
		cancel()
		return nil, OutcomeNetwork
	}
	return &upstreamHandle{response: result.response, cancel: cancel, route: route}, ""
}

func validateFinalURL(response *http.Response) error {
	if response.Request == nil || response.Request.URL == nil {
		return errURLPolicy
	}
	_, err := validateHTTPSURL(response.Request.URL.String())
	return err
}

type bodyChunk struct {
	data []byte
	err  error
}

// pumpBody 在独立 goroutine 里读响应体，让读循环能同时等待失速定时器与取消；
// ctx 结束或读到错误 / EOF 时退出。
func pumpBody(ctx context.Context, body io.Reader, chunks chan<- bodyChunk, done chan<- struct{}) {
	defer close(done)
	buffer := make([]byte, 64*1024)
	for {
		n, err := body.Read(buffer)
		if n == 0 && err == nil {
			if ctx.Err() != nil {
				return
			}
			continue
		}
		chunk := bodyChunk{err: err}
		if n > 0 {
			chunk.data = append([]byte(nil), buffer[:n]...)
		}
		select {
		case chunks <- chunk:
		case <-ctx.Done():
			return
		}
		if err != nil {
			return
		}
	}
}

// readBody 把响应体写入 writer，读空闲超过 StallTimeout 判失速，expected 大于零时超量即失败。
// onProgress 可返回提前复查的间隔，届时以 0 字节回调，不重置读空闲预算。
func (e *engine) readBody(
	ctx context.Context,
	handle *upstreamHandle,
	writer io.Writer,
	expected int64,
	onProgress func(count int64) (Outcome, time.Duration),
	diagnostics ...*AttemptOutcome,
) (int64, Outcome) {
	requestCtx := handle.response.Request.Context()
	chunks := make(chan bodyChunk)
	pumpDone := make(chan struct{})
	go pumpBody(requestCtx, handle.response.Body, chunks, pumpDone)
	timeout := e.cfg.StallTimeout
	if handle.route == RouteSimple {
		timeout = min(timeout, simpleFirstByteTimeout)
	}
	stallTimer := e.timers(timeout)
	var idleLeft time.Duration
	resetTimer := func(idle, checkAfter time.Duration) {
		wait := idle
		if checkAfter > 0 && checkAfter < idle {
			wait = checkAfter
		}
		idleLeft = idle - wait
		stallTimer.Reset(wait)
	}

	var (
		received int64
		outcome  Outcome
	)
loop:
	for {
		select {
		case chunk := <-chunks:
			stopAndDrainTimer(stallTimer)
			var checkAfter time.Duration
			if len(chunk.data) > 0 {
				count := int64(len(chunk.data))
				if expected > 0 && received+count > expected {
					diagnoseAttempt(diagnostics, "size_limit", "read", 0, nil)
					outcome = OutcomeNetwork
					break loop
				}
				if _, err := writer.Write(chunk.data); err != nil {
					kind := "filesystem_write"
					if errors.Is(err, errSimpleBodyTooLarge) {
						kind = "size_limit"
					}
					diagnoseAttempt(diagnostics, kind, "write", 0, err)
					outcome = OutcomeNetwork
					break loop
				}
				received += count
				if onProgress != nil {
					detected, after := onProgress(count)
					checkAfter = after
					if detected != "" && chunk.err == nil {
						outcome = detected
						diagnoseAttempt(diagnostics, outcome.String(), "read", 0, nil)
						break loop
					}
				}
			}
			if chunk.err != nil {
				if !errors.Is(chunk.err, io.EOF) {
					diagnoseAttempt(diagnostics, mirror.NetworkFailureKind(chunk.err).String(), "read", 0, chunk.err)
					outcome = OutcomeNetwork
				}
				break loop
			}
			if ctx.Err() != nil {
				outcome = OutcomeCancelled
				break loop
			}
			resetTimer(e.cfg.StallTimeout, checkAfter)
		case <-stallTimer.C():
			if idleLeft > 0 && onProgress != nil && ctx.Err() == nil {
				detected, after := onProgress(0)
				if detected != "" {
					outcome = detected
					diagnoseAttempt(diagnostics, outcome.String(), "read", 0, nil)
					break loop
				}
				resetTimer(idleLeft, after)
				continue
			}
			diagnoseAttempt(diagnostics, "read_timeout", "read", 0, nil)
			outcome = OutcomeReadTimeout
			if ctx.Err() != nil {
				outcome = OutcomeCancelled
			}
			break loop
		case <-ctx.Done():
			outcome = OutcomeCancelled
			break loop
		}
	}
	stopAndDrainTimer(stallTimer)
	handle.cancel()
	<-pumpDone
	return received, outcome
}
