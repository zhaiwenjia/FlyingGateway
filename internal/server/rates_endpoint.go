// 日期: 2026-11-30 06:26:05.332
// 作者: Zhai Wenjia

package server

import (
	"math"
	"net/http"

	"github.com/zhaiwenjia/FlyingGateway/internal/cost"
)

// 费率下发端点（`GET /v1/rates`）。
//
// ==========================================================================
// 为什么网关要下发费率
// ==========================================================================
//
// 下游 agent 要做「请求前预扣最坏情况」（预付费的标准做法：reserve → run →
// settle，余额永不为负）。预扣额 = 输入 token × 输入价 + max_tokens × 输出价，
// 而**单价只有网关知道** —— 费率表在网关进程里。
//
// 若让 agent 自己维护一份费率表：两份真相 ⇒ 网关涨价后 agent 仍按旧价预扣 ⇒
// 预扣不足 ⇒ 余额被击穿。所以费率必须由网关下发，agent 只缓存快照。
//
// ⚠️ 单位统一成**微元 / 1M tokens 的整数**（1 元 = 1e6 微元）：
// agent 侧要做精确的整数累加，浮点「元」会在乘除中丢精度。

// rateItem 是 `/v1/rates` 的一项（只含预扣需要的字段，不暴露内部快照标识）。
type rateItem struct {
	Model string `json:"model"`
	// InputMicrosPerMTok 是未缓存输入单价（微元 / 1M tokens）。
	InputMicrosPerMTok int64 `json:"input_micros_per_mtok"`
	// OutputMicrosPerMTok 是输出单价（含 reasoning，微元 / 1M tokens）。
	OutputMicrosPerMTok int64 `json:"output_micros_per_mtok"`
	// CacheReadMicrosPerMTok 是缓存命中读单价（微元 / 1M tokens）；
	// 显式/隐式两档取**较高**者 —— 预扣要保守，低估会让余额被击穿。
	CacheReadMicrosPerMTok int64 `json:"cache_read_micros_per_mtok"`
	// PeakMultiplier 是峰时倍率（1 = 无峰谷）；预扣按它放大。
	PeakMultiplier float64 `json:"peak_multiplier"`
	// ContextWindow 是上下文长度（tokens）；0 = 费率表未列。
	ContextWindow int `json:"context_window"`
}

// rateItemOf 把一行费率换算成下发形状（纯函数，可单测）。
func rateItemOf(rate *cost.ModelRate) rateItem {
	if rate == nil {
		return rateItem{}
	}
	cacheRead := math.Max(rate.CacheReadExplicitCNY, rate.CacheReadImplicitCNY)
	return rateItem{
		Model:                  rate.Model,
		InputMicrosPerMTok:     int64(math.Round(rate.InputPriceCNY * 1e6)),
		OutputMicrosPerMTok:    int64(math.Round(rate.OutputPriceCNY * 1e6)),
		CacheReadMicrosPerMTok: int64(math.Round(cacheRead * 1e6)),
		PeakMultiplier:         rate.PeakMultiplier,
		ContextWindow:          rate.ContextWindow,
	}
}

// handleRates 下发整张费率表（GET /v1/rates）。
//
// ⚠️ 费率表未加载时回 200 + 空列表（不是 500）：agent 侧据此判断
// 「拿不到费率 ⇒ 这轮不预扣」，而 500 会让它以为网关坏了。
// ⚠️ 与计价**同一取数口**（`s.curRates()`）⇒ 下发价与实收价不会分叉。
func (s *Server) handleRates(w http.ResponseWriter, _ *http.Request) {
	// ⚠️ 不能直接调 `s.curRates()`：它内部 `s.cfg.Load().rates` 在配置尚未装载时
	// **解引用 nil 指针直接崩**（2026-11-30 实测：单测构造零值 Server 即 panic）。
	// 本端点可能被下游在启动竞态里探测（agent 刚起就去拉费率），必须是「空表」而不是崩溃。
	var rs *cost.Rates
	if cfg := s.cfg.Load(); cfg != nil {
		rs = cfg.rates
	}
	items := make([]rateItem, 0)
	snapshot := ""
	if rs != nil {
		snapshot = rs.SnapshotDate
		for _, row := range rs.List() {
			items = append(items, rateItemOf(row))
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"object":        "list",
		"snapshot_date": snapshot,
		"models":        items,
	})
}
