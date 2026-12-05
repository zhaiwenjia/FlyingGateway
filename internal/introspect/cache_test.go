// 日期: 2026-12-05 15:26:00.000
// 作者: Zhai Wenjia

package introspect

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// countingServer 统计命中次数，并可选返回 active/inactive。
func countingServer(t *testing.T, active bool, hits *atomic.Int64) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		if active {
			_, _ = w.Write([]byte(`{"active":true,"user_id":"alice","tenant_id":"t1"}`))
			return
		}
		_, _ = w.Write([]byte(`{"active":false}`))
	}))
}

// AC-8：同一 key 连发 N 次只查 1 次（缓存命中）。
func TestCacheHitSkipsUpstream(t *testing.T) {
	var hits atomic.Int64
	srv := countingServer(t, true, &hits)
	defer srv.Close()

	c := NewCache(New(srv.URL, "t", time.Second), time.Minute, time.Minute, 100)
	for i := 0; i < 5; i++ {
		if _, err := c.Lookup(context.Background(), "ngk_a"); err != nil {
			t.Fatalf("Lookup: %v", err)
		}
	}
	if got := hits.Load(); got != 1 {
		t.Fatalf("upstream hits = %d, want 1（缓存未生效）", got)
	}
}

// AC-8：inactive（吊销/不存在）用负缓存，反复扫同一个未知 key 也只查一次。
func TestCacheNegativeHit(t *testing.T) {
	var hits atomic.Int64
	srv := countingServer(t, false, &hits)
	defer srv.Close()

	c := NewCache(New(srv.URL, "t", time.Second), time.Minute, time.Minute, 100)
	for i := 0; i < 3; i++ {
		_, _ = c.Lookup(context.Background(), "ngk_missing")
	}
	if got := hits.Load(); got != 1 {
		t.Fatalf("negative hits = %d, want 1", got)
	}
}

// AC-8：TTL 过期后必须重新问 NGAS（吊销要能在秒级生效）。
func TestCacheExpiresAndReloads(t *testing.T) {
	var hits atomic.Int64
	srv := countingServer(t, true, &hits)
	defer srv.Close()

	c := NewCache(New(srv.URL, "t", time.Second), 30*time.Millisecond, 30*time.Millisecond, 100)
	_, _ = c.Lookup(context.Background(), "ngk_a")
	time.Sleep(60 * time.Millisecond)
	_, _ = c.Lookup(context.Background(), "ngk_a")
	if got := hits.Load(); got != 2 {
		t.Fatalf("hits = %d, want 2（TTL 过期后必须重查）", got)
	}
}

// singleflight：并发未命中只打一次 NGAS。
func TestCacheSingleflight(t *testing.T) {
	var hits atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		time.Sleep(30 * time.Millisecond)
		_, _ = w.Write([]byte(`{"active":true,"user_id":"alice"}`))
	}))
	defer srv.Close()

	c := NewCache(New(srv.URL, "t", time.Second), time.Minute, time.Minute, 100)
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, _ = c.Lookup(context.Background(), "ngk_same")
		}()
	}
	wg.Wait()
	if got := hits.Load(); got != 1 {
		t.Fatalf("hits = %d, want 1（并发未合并）", got)
	}
}

// 错误不缓存：NGAS 故障后下一次必须重试，不能把故障固化成「无效」。
func TestCacheDoesNotCacheErrors(t *testing.T) {
	var hits atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer srv.Close()

	c := NewCache(New(srv.URL, "t", time.Second), time.Minute, time.Minute, 100)
	_, _ = c.Lookup(context.Background(), "ngk_a")
	_, _ = c.Lookup(context.Background(), "ngk_a")
	if got := hits.Load(); got != 2 {
		t.Fatalf("hits = %d, want 2（错误不应进缓存）", got)
	}
	if c.Len() != 0 {
		t.Fatalf("Len = %d, want 0", c.Len())
	}
}
