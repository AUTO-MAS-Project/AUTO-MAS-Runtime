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
	plan       Plan
	results    []ProbeResult
	storedAt   time.Time
	generation uint64
}

// ProbeCache 按源类别和策略分别保留实测顺序，过期即未命中。
// 零值可用（默认时钟与 TTL），并发安全。
type ProbeCache struct {
	clock func() time.Time
	ttl   time.Duration

	mu         sync.Mutex // 保护 entries 与每次写入的编号
	entries    map[probeKey]cachedRanking
	generation uint64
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
	entry, ok := c.lookup(probeKey{kind, seal})
	return entry.plan, entry.results, ok
}

func (c *ProbeCache) lookup(key probeKey) (cachedRanking, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	entry, ok := c.entries[key]
	if !ok {
		return cachedRanking{}, false
	}
	// 必须在读到条目后取时，避免把刚刚并发写入的较新条目误判成时钟回拨。
	if age := c.now().Sub(entry.storedAt); age < 0 || age >= c.effectiveTTL() {
		delete(c.entries, key)
		return cachedRanking{}, false
	}
	entry.results = append([]ProbeResult(nil), entry.results...)
	return entry, true
}

// measurements 只读取尚在缓存中的诊断。长操作收口时不因经过 TTL 主动淘汰本轮结果。
func (c *ProbeCache) measurements(key probeKey, generation uint64) []ProbeResult {
	c.mu.Lock()
	defer c.mu.Unlock()
	entry, ok := c.entries[key]
	if !ok || entry.generation != generation {
		return nil
	}
	return append([]ProbeResult(nil), entry.results...)
}

// Store 只替换同一策略的实测顺序。输入不自洽时跳过本次写入。
func (c *ProbeCache) Store(kind Kind, seal string, plan Plan, results []ProbeResult) {
	if c == nil || !kind.Valid() || seal == "" || !validPlan(plan) || plan.kind != kind {
		return
	}
	c.store(probeKey{kind, seal}, plan, results)
}

func (c *ProbeCache) store(id probeKey, plan Plan, results []ProbeResult) uint64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	now := c.now()
	if c.entries == nil {
		c.entries = make(map[probeKey]cachedRanking, len(AllKinds()))
	}
	for key, entry := range c.entries {
		if key.kind == id.kind && now.Sub(entry.storedAt) >= c.effectiveTTL() {
			delete(c.entries, key)
		}
	}
	c.generation++
	c.entries[id] = cachedRanking{
		plan:       plan,
		results:    append([]ProbeResult(nil), results...),
		storedAt:   now,
		generation: c.generation,
	}
	return c.generation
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
