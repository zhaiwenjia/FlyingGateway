// 日期: 2026-12-05 15:22:00.000
// 作者: Zhai Wenjia

package introspect

import (
	"context"
	"sync"
	"time"
)

// Cache 是 introspection 结果的进程内缓存（REQ-20261205-008 AC-8）。
//
// 语义：
//   - active 结果缓存 TTL（默认 5s）——短到吊销能在秒级生效；
//   - inactive（不存在/吊销/过期）缓存 NegTTL（默认 30s）——防未知 key 扫描打爆 NGAS；
//   - 相同 key 的并发未命中只打一次 NGAS（singleflight）；
//   - 容量超过 Max 时整体清空（缓存不是真相，宁可多查一次）。
type Cache struct {
	TTL    time.Duration
	NegTTL time.Duration
	Max    int

	client *Client

	mu       sync.Mutex
	entries  map[string]cacheEntry
	inflight map[string]*cacheCall
}

type cacheEntry struct {
	result    Result
	expiresAt time.Time
}

type cacheCall struct {
	done   chan struct{}
	result Result
	err    error
}

// NewCache 构造缓存；ttl/negTTL <= 0 时用 5s/30s，max <= 0 时用 10000。
func NewCache(c *Client, ttl, negTTL time.Duration, max int) *Cache {
	if ttl <= 0 {
		ttl = 5 * time.Second
	}
	if negTTL <= 0 {
		negTTL = 30 * time.Second
	}
	if max <= 0 {
		max = 10000
	}
	return &Cache{
		TTL:      ttl,
		NegTTL:   negTTL,
		Max:      max,
		client:   c,
		entries:  make(map[string]cacheEntry),
		inflight: make(map[string]*cacheCall),
	}
}

// Lookup 先查缓存，未命中（或有并发请求）时调 NGAS，并写回缓存。
func (c *Cache) Lookup(ctx context.Context, key string) (Result, error) {
	now := time.Now()
	c.mu.Lock()
	if e, ok := c.entries[key]; ok && e.expiresAt.After(now) {
		c.mu.Unlock()
		return e.result, nil
	}
	if call, ok := c.inflight[key]; ok {
		c.mu.Unlock()
		select {
		case <-call.done:
			return call.result, call.err
		case <-ctx.Done():
			return Result{}, ctx.Err()
		}
	}
	call := &cacheCall{done: make(chan struct{})}
	c.inflight[key] = call
	c.mu.Unlock()

	result, err := c.client.Lookup(ctx, key)

	c.mu.Lock()
	delete(c.inflight, key)
	if err == nil {
		ttl := c.TTL
		if !result.Active {
			ttl = c.NegTTL
		}
		if len(c.entries) >= c.Max {
			// 粗暴保护：缓存不是真相，整体清空比做 LRU 更不容易出错。
			c.entries = make(map[string]cacheEntry)
		}
		c.entries[key] = cacheEntry{result: result, expiresAt: time.Now().Add(ttl)}
	}
	call.result, call.err = result, err
	close(call.done)
	c.mu.Unlock()

	return result, err
}

// Len 返回当前缓存条目数（测试与观测用）。
func (c *Cache) Len() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.entries)
}
