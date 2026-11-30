// 日期: 2026-11-30 22:07:36.221
// 作者: Zhai Wenjia

package server

import (
	"net/http"
)

// 上游并发配额下发端点（`GET /v1/limits`）。
//
// ==========================================================================
// 为什么网关要下发「每把 key 的并发上限」
// ==========================================================================
//
// 下游 agentd 要决定「同时跑几个回合」。跑多了会撞上游并发（429），跑少了
// 排队。这个数字只有网关知道 —— 令牌池、per-key 并发、端点并发都在网关进程里。
//
// ⚠️ **只下发不强制 = 骗人**：若网关实际不限每 key 并发，却告诉下游「每 key 2」，
// 下游按它开 worker 也只是恰好接近真实上限而已。所以本端点与
// `credential_rate_limits.concurrency_per_key`（令牌池里的真实闸）配套：
// 数字来自**正在生效的配置**，不是另算一份。
//
// ⚠️ **⛔ 绝不下发令牌本身**：只给槽下标与数字。下游要的是「能开几个并发」，
// 不是「哪把 key」。

// limitKey 是一把 key 的并发口径（只有下标，⛔ 无任何令牌片段）。
type limitKey struct {
	Index int `json:"index"`
	// Concurrency 是该 key 的在途上限；0 = 不限（未配置）。
	Concurrency int64 `json:"concurrency_limit"`
}

// limitPool 是**同一个模型**下的一个令牌池视图（按 credential_ref 归并）。
type limitPool struct {
	// CredentialRef 是凭据来源名（环境变量名），不是凭据本身。
	CredentialRef string     `json:"credential_ref"`
	Keys          []limitKey `json:"keys"`
	// KeyConcurrency 是该池各 key 上限之和（0 = 该池未配并发上限）。
	KeyConcurrency int64 `json:"key_concurrency_total"`
}

// limitModel 是**一个模型**的并发口径。
//
// ⚠️ 为什么按模型分组、而不是给一个全局合计（老宅 2026-11-30 订正）：
// 「同一个模型的令牌池」才能互相顶替 —— 不同模型的 key 不能拿去跑别的模型，
// 把它们相加会给出一个**永远用不上**的大数字 ⇒ agentd 按它开 worker 只会撞 429。
// ⇒ 下发「每个模型自己的上限」，由下游按它在用的模型取那一行。
type limitModel struct {
	Model string `json:"model"`
	// EndpointConcurrency 是该模型各端点的在途总闸（同一模型多端点取**最小值**；
	// 0 = 端点未配）。
	EndpointConcurrency int64 `json:"endpoint_concurrency_limit"`
	// KeyConcurrency 是该模型所有令牌池的每 key 上限之和（同一模型内可叠加）。
	KeyConcurrency int64 `json:"key_concurrency_total"`
	// ConcurrencyLimit 是**实际生效**的上限 = min(端点总闸, 令牌池之和)
	// （0 值表示该侧不限，取另一侧；两侧都 0 ⇒ 0 = 未知/不限）。
	// ⭐ 为什么取 min（老宅 2026-11-30 订正）：网关对这两道闸是**同时**强制的，
	// 真实能同时在途的上限必然是两者较小者；取大等于告诉下游一个跑不到的数字。
	ConcurrencyLimit int64       `json:"concurrency_limit"`
	Pools            []limitPool `json:"pools"`
}

// handleLimits 下发**按模型分组**的并发口径（`GET /v1/limits`）。
//
// ⚠️ 与 `handleRates` 同款：配置未装载时回 200 + 空列表（agentd 会据此回落本机
// 配置），⛔ 不能 500、更不能解引用 nil 崩掉（下游在启动竞态里就会来探测）。
// ⚠️ 同一模型下若两个端点共用同一个 credential_ref，只算**一次**（否则同一池被
// 重复计入，上限虚高）。
func (s *Server) handleLimits(w http.ResponseWriter, _ *http.Request) {
	models := make([]limitModel, 0)
	cfg := s.cfg.Load()
	if cfg != nil && cfg.reg != nil && s.pools != nil {
		// 先按模型分桶（保序：按注册表顺序首次出现的模型），再按 credential_ref 归并。
		index := map[string]int{}
		seenPool := map[string]map[string]bool{}
		endpointCap := map[string]int64{}
		hasEndpointCap := map[string]bool{}
		for _, ep := range cfg.reg.List() {
			key := ep.Model
			if key == "" {
				key = ep.Name
			}
			pos, ok := index[key]
			if !ok {
				models = append(models, limitModel{
					Model: key,
					Pools: make([]limitPool, 0, 1),
				})
				pos = len(models) - 1
				index[key] = pos
				seenPool[key] = map[string]bool{}
			}
			// 同一模型的多个端点：在途总闸取**最小值**（保守；同模型多端点通常是
			// 同容量备份，取 min 不会把两个端点当成可叠加容量）。
			if ep.ConcurrencyLimit > 0 {
				if !hasEndpointCap[key] || ep.ConcurrencyLimit < endpointCap[key] {
					endpointCap[key] = ep.ConcurrencyLimit
				}
				hasEndpointCap[key] = true
			}
			if ep.CredentialRef == "" || seenPool[key][ep.CredentialRef] {
				continue
			}
			seenPool[key][ep.CredentialRef] = true
			size, perKey := s.pools.PoolInfo(ep.CredentialRef)
			pool := limitPool{
				CredentialRef: ep.CredentialRef,
				Keys:          make([]limitKey, 0, size),
			}
			for i := 0; i < size; i++ {
				pool.Keys = append(pool.Keys, limitKey{Index: i, Concurrency: perKey})
				if perKey > 0 {
					pool.KeyConcurrency += perKey
				}
			}
			models[pos].Pools = append(models[pos].Pools, pool)
			models[pos].KeyConcurrency += pool.KeyConcurrency
		}
		// ⚠️ 这一段必须在 if 块**内**：endpointCap/hasEndpointCap 是块内变量。
		for i := range models {
			m := &models[i]
			m.EndpointConcurrency = endpointCap[m.Model]
			// 两道闸同时生效 ⇒ 取较小者；某侧为 0（未配置/不限）则取另一侧。
			switch {
			case m.EndpointConcurrency > 0 && m.KeyConcurrency > 0:
				m.ConcurrencyLimit = min(m.EndpointConcurrency, m.KeyConcurrency)
			case m.EndpointConcurrency > 0:
				m.ConcurrencyLimit = m.EndpointConcurrency
			default:
				m.ConcurrencyLimit = m.KeyConcurrency
			}
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"object": "list",
		"models": models,
	})
}
