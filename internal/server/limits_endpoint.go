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

// limitEndpoint 是一个端点的配额视图。
type limitEndpoint struct {
	Endpoint string `json:"endpoint"`
	Model    string `json:"model"`
	// CredentialRef 是凭据来源名（环境变量名），不是凭据本身。
	CredentialRef string `json:"credential_ref"`
	// EndpointConcurrency 是端点/共享组级的在途总闸（0 = 不限）。
	EndpointConcurrency int64      `json:"endpoint_concurrency_limit"`
	Keys                []limitKey `json:"keys"`
}

// handleLimits 下发全量端点的并发口径（`GET /v1/limits`）。
//
// ⚠️ 与 `handleRates` 同款：配置未装载时回 200 + 空列表（agentd 会据此回落本机
// 配置），⛔ 不能 500、更不能解引用 nil 崩掉（下游在启动竞态里就会来探测）。
func (s *Server) handleLimits(w http.ResponseWriter, _ *http.Request) {
	endpoints := make([]limitEndpoint, 0)
	var total int64
	cfg := s.cfg.Load()
	if cfg != nil && cfg.reg != nil {
		for _, ep := range cfg.reg.List() {
			item := limitEndpoint{
				Endpoint:            ep.Name,
				Model:               ep.Model,
				CredentialRef:       ep.CredentialRef,
				EndpointConcurrency: ep.ConcurrencyLimit,
			}
			if ep.CredentialRef != "" && s.pools != nil {
				size, perKey := s.pools.PoolInfo(ep.CredentialRef)
				item.Keys = make([]limitKey, 0, size)
				for i := 0; i < size; i++ {
					item.Keys = append(item.Keys, limitKey{Index: i, Concurrency: perKey})
					if perKey > 0 {
						total += perKey
					}
				}
			}
			endpoints = append(endpoints, item)
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"object":                "list",
		"endpoints":             endpoints,
		"total_key_concurrency": total,
	})
}
