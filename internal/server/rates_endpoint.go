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
// ⚠️ 单位统一成**元 / 1M tokens**（对外报价单位）：
// 下游按元做预扣；网关内部仍用整数做精确累加，不改变对外口径。

// rateItem 是 `/v1/rates` 的一项（只含预扣需要的字段，不暴露内部快照标识）。
type rateItem struct {
	Model string `json:"model"`
	// InputCNYPerMTok 是未缓存输入单价（元 / 1M tokens）。
	InputCNYPerMTok float64 `json:"input_cny_per_mtok"`
	// OutputCNYPerMTok 是输出单价（含 reasoning，元 / 1M tokens）。
	OutputCNYPerMTok float64 `json:"output_cny_per_mtok"`
	// CacheReadCNYPerMTok 是缓存命中读单价（元 / 1M tokens）；
	// 显式/隐式两档取**较高**者 —— 预扣要保守，低估会让余额被击穿。
	CacheReadCNYPerMTok float64 `json:"cache_read_cny_per_mtok"`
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
		Model:               rate.Model,
		InputCNYPerMTok:     rate.InputPriceCNY,
		OutputCNYPerMTok:    rate.OutputPriceCNY,
		CacheReadCNYPerMTok: cacheRead,
		PeakMultiplier:      rate.PeakMultiplier,
		ContextWindow:       rate.ContextWindow,
	}
}

// toolRateItem 是 /v1/rates 下发的工具按次费率项（2026-12-27，additive）。
type toolRateItem struct {
	Tool              string  `json:"tool"`
	Provider          string  `json:"provider"`
	Unit              string  `json:"unit"`
	PriceCNYPer1000   float64 `json:"price_cny_per_1000"`
	CostCNYPerSuccess string  `json:"cost_cny_per_success"`
	Currency          string  `json:"currency"`
	PriceSource       string  `json:"price_source"`
	SnapshotDate      string  `json:"snapshot_date"`
}

// toolRateItemOf 把工具费率行换算成下发形状（成本字符串固定 6 位小数）。
func toolRateItemOf(rate *cost.ToolRate) toolRateItem {
	if rate == nil {
		return toolRateItem{}
	}
	return toolRateItem{
		Tool:              rate.Tool,
		Provider:          rate.Provider,
		Unit:              rate.Unit,
		PriceCNYPer1000:   rate.PriceCNYPer1000,
		CostCNYPerSuccess: formatCostYuan(rate.PerSuccessYuan6()),
		Currency:          rate.Currency,
		PriceSource:       rate.PriceSource,
		SnapshotDate:      rate.SnapshotDate,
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
	tools := make([]toolRateItem, 0)
	snapshot := ""
	if rs != nil {
		snapshot = rs.SnapshotDate
		for _, row := range rs.List() {
			items = append(items, rateItemOf(row))
		}
		for _, row := range rs.ListTools() {
			tools = append(tools, toolRateItemOf(row))
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"object":        "list",
		"snapshot_date": snapshot,
		"models":        items,
		"tools":         tools,
	})
}
