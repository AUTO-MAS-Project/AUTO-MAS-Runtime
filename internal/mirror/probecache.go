package mirror

import (
	"sync"
	"time"
)

// DefaultProbeCacheTTL 是 C16 第 1 条规定的进程内测速结果有效期。
const DefaultProbeCacheTTL = 30 * time.Minute

type probeKey struct {
	kind Kind
	seal string
}

type cachedRanking struct {
	plan     Plan
	results  []ProbeResult
	storedAt time.Time
}

// ProbeCache 按源类别和策略分别保留实测顺序，过期即未命中。
// 零值可用（默认时钟与 TTL），并发安全。
type ProbeCache struct {
	clock func() time.Time
	ttl   time.Duration

	mu      sync.Mutex // 保护 entries 及其中每一项
	entries map[probeKey]cachedRanking
}

// NewProbeCache 构造缓存；clock 为 nil 时用 time.Now，ttl 非正时用 DefaultProbeCacheTTL。
func NewProbeCache(clock func() time.Time, ttl time.Duration) *ProbeCache {
	if clock == nil {
		clock = time.Now
	}
	if ttl <= 0 {
		ttl = DefaultProbeCacheTTL
	}
	return &ProbeCache{clock: clock, ttl: ttl}
}

// Lookup 返回 kind 下以 seal（输入 plan 的 Seal()）登记且未过期的实测顺序副本。
// 过期项在此处被移除。
func (c *ProbeCache) Lookup(kind Kind, seal string) (Plan, []ProbeResult, bool) {
	if c == nil || !kind.Valid() || seal == "" {
		return Plan{}, nil, false
	}
	return c.lookup(probeKey{kind, seal}, c.now)
}

func (c *ProbeCache) lookup(key probeKey, clock func() time.Time) (Plan, []ProbeResult, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	entry, ok := c.entries[key]
	if !ok {
		return Plan{}, nil, false
	}
	// 必须在读到条目后取时，避免把刚刚并发写入的较新条目误判成时钟回拨。
	if age := clock().Sub(entry.storedAt); age < 0 || age >= c.effectiveTTL() {
		delete(c.entries, key)
		return Plan{}, nil, false
	}
	return entry.plan, append([]ProbeResult(nil), entry.results...), true
}

// Store 只替换同一策略的实测顺序。输入不自洽时跳过本次写入。
func (c *ProbeCache) Store(kind Kind, seal string, plan Plan, results []ProbeResult) {
	if c == nil || !kind.Valid() || seal == "" || !validPlan(plan) || plan.kind != kind {
		return
	}
	c.storeAt(probeKey{kind, seal}, plan, results, c.now())
}

func (c *ProbeCache) storeAt(id probeKey, plan Plan, results []ProbeResult, now time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.entries == nil {
		c.entries = make(map[probeKey]cachedRanking, len(AllKinds()))
	}
	for key, entry := range c.entries {
		if key.kind == id.kind && now.Sub(entry.storedAt) >= c.effectiveTTL() {
			delete(c.entries, key)
		}
	}
	c.entries[id] = cachedRanking{
		plan:     plan,
		results:  append([]ProbeResult(nil), results...),
		storedAt: now,
	}
}

func (c *ProbeCache) now() time.Time {
	if c.clock == nil {
		return time.Now()
	}
	return c.clock()
}

func (c *ProbeCache) effectiveTTL() time.Duration {
	if c.ttl <= 0 {
		return DefaultProbeCacheTTL
	}
	return c.ttl
}
