// 日期: 2026-11-30 22:02:11.418
// 作者: Zhai Wenjia

package server

import (
	"testing"
	"time"
)

// 每把 key 的并发上限（SDD specs/002-quota-visibility AC-1/AC-2）的自证。
//
// 为什么必须有：老宅要「每把 key 的最大并发数，不同 key 可叠加」。此前网关只有
// **端点级**在途并发位（`limitGroup.maxInFlight`），令牌池只做速率配额 ⇒
// 「每把 key 的并发」既不配置也不强制。只加一个下发端点而不强制，等于把不存在
// 的事实告诉下游（agentd 会按它开 worker）⇒ 先有计量，再有可见性。

func TestPoolPerKeyConcurrencyCap(t *testing.T) {
	t.Setenv("TEST_POOL_CONC", "tok-A")
	m := newPoolManager(0, 0, time.Second, map[string]*poolLimits{
		"TEST_POOL_CONC": {perKeyConcurrency: 1},
	}, nil, nil)
	p, err := m.PoolFor("TEST_POOL_CONC")
	if err != nil {
		t.Fatalf("PoolFor 失败: %v", err)
	}

	first := p.Pick(0, time.Now())
	if !first.OK {
		t.Fatalf("首个请求应选中令牌，实得 %+v", first)
	}
	// 该 key 的上限已用满（1/1）⇒ 再选必须失败（不能无限并发打上游）。
	if got := p.Pick(0, time.Now()); got.OK {
		t.Fatalf("每 key 并发上限 1 已占满，第二次 Pick 不应选中：%+v", got)
	}
	// 归还后应能再选（说明是「在途计数」而不是「一次性消耗」）。
	p.Release(first.Slot)
	if again := p.Pick(0, time.Now()); !again.OK {
		t.Fatalf("归还并发位后应可再选，实得 %+v", again)
	}
}

func TestPoolPerKeyConcurrencyAcrossKeys(t *testing.T) {
	// 两把 key 各自一份额度（不同 key 可叠加）：每 key 上限 1 ⇒ 池内可同时 2 个在途。
	t.Setenv("TEST_POOL_CONC2", "tok-A,tok-B")
	m := newPoolManager(0, 0, time.Second, map[string]*poolLimits{
		"TEST_POOL_CONC2": {perKeyConcurrency: 1},
	}, nil, nil)
	p, err := m.PoolFor("TEST_POOL_CONC2")
	if err != nil {
		t.Fatalf("PoolFor 失败: %v", err)
	}
	a := p.Pick(0, time.Now())
	b := p.Pick(0, time.Now())
	if !a.OK || !b.OK {
		t.Fatalf("两把 key 各 1 并发应都能选到：a=%+v b=%+v", a, b)
	}
	if a.Slot == b.Slot {
		t.Fatalf("两个在途应落在不同 key（溢出式均衡），实得同一槽 %d", a.Slot)
	}
	if got := p.Pick(0, time.Now()); got.OK {
		t.Fatalf("两把 key 都已满，第三个不应选中：%+v", got)
	}
}

func TestPoolReleaseIdempotent(t *testing.T) {
	t.Setenv("TEST_POOL_CONC3", "tok-A")
	m := newPoolManager(0, 0, time.Second, map[string]*poolLimits{
		"TEST_POOL_CONC3": {perKeyConcurrency: 1},
	}, nil, nil)
	p, err := m.PoolFor("TEST_POOL_CONC3")
	if err != nil {
		t.Fatalf("PoolFor 失败: %v", err)
	}
	got := p.Pick(0, time.Now())
	if !got.OK {
		t.Fatalf("首个请求应选中令牌，实得 %+v", got)
	}
	p.Release(got.Slot)
	p.Release(got.Slot) // 重复归还
	p.Release(99)       // 越界
	if n := p.slots[got.Slot].inFlight.Load(); n != 0 {
		t.Fatalf("重复/越界释放后计数必须为 0（不能减成负数），实得 %d", n)
	}
}
func TestUpstreamAuthReleaseOnce(t *testing.T) {
	// 归还必须**恰好一次**：重复归还会把在途计数减负 ⇒ 上限永远不触发（静默失效）。
	var called int
	a := &upstreamAuth{onDone: func() { called++ }}
	a.release()
	a.release()
	if called != 1 {
		t.Fatalf("release 应恰好归还一次，实际 %d 次", called)
	}
	var nilAuth *upstreamAuth
	nilAuth.release() // 空载荷（无令牌池的端点）不应崩
}
