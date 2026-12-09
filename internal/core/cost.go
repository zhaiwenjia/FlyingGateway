// 日期: 2026-11-14 11:33:06.951
// 作者: Zhai Wenjia

package core

import (
	"math"
	"strconv"
)

// CostSource 是费用来源枚举（统一 SDD 5.1 / 5.6）。
type CostSource string

const (
	// CostProviderReported = 供应商返回了费用（如 xAI 的 cost_in_usd_ticks）。
	CostProviderReported CostSource = "provider_reported"
	// CostEstimated = 按 5.4 费率总表计算。
	CostEstimated CostSource = "estimated"
	// CostUnknown = 既无费率也无供应商数据（CostCNY = 0，⛔ 不猜价）。
	CostUnknown CostSource = "unknown"
)

// Yuan6 是金额的**精确定点表示**：1 个整数单位 = 0.000001 元。
//
// 为什么不用 float：0.0123 在二进制里不可精确表示，累加一万次就偏；
// 为什么不用 int64 存"分"：单次调用常在 0.1–1 分之间，按分记账要么恒为 0
// （白送）要么被四舍五入成噪声。
//
// String() 固定输出小数点后 6 位（不足补零、负数带负号、0 输出 "0.000000"），
// 与 next_gen_agent_system 的 money.format_yuan 逐字一致 —— 两侧对账时
// 同一个金额必须长得一模一样。
type Yuan6 int64

// String 返回定点 6 位小数的十进制字符串（不用科学计数法）。
func (y Yuan6) String() string {
	neg := y < 0
	// 取反用 uint64 兜住 math.MinInt64：直接 -y 在 y = -2^63 时溢出。
	var v uint64
	if neg {
		v = uint64(-(y + 1))
		v++
	} else {
		v = uint64(y)
	}
	whole := v / 1_000_000
	frac := v % 1_000_000
	s := strconv.FormatUint(whole, 10) + "." +
		strconv.FormatUint(frac+1_000_000, 10)[1:]
	if neg {
		return "-" + s
	}
	return s
}

// Yuan 返回 float64 元值（**仅展示/兼容用**，⛔ 不参与累加）。
func (y Yuan6) Yuan() float64 {
	return float64(y) / 1e6
}

// Yuan6FromFloat 把元（float64）转成定点（四舍五入到 1e-6 元）。
// ⚠️ 只用于入口（供应商自报值、费率表换算是 decimal 口径但上游给出 float 的场合）。
func Yuan6FromFloat(v float64) Yuan6 {
	return Yuan6(math.Round(v * 1e6))
}

// Cost 是统一费用结构（统一 SDD 5.1，逐字段定义）。
// 币种：主币种人民币；美元仅作参考（CostUSD = CostCNY / 7，round4）。
// 精度：全精度计算、最后统一舍入一次（统一 SDD 5.2 / 5.7）。
type Cost struct {
	// ---- 人民币（主币种）----
	// CostCNY 是本次调用总费用（人民币元），保留 4 位小数。
	CostCNY float64

	// CostYuan6 是内部**精确记账**用的定点金额：1 个整数单位 = 0.000001 元
	// （= 元的小数点后第 6 位）。与 CostCNY 同源：
	// CostYuan6 = round(CostCNY × 1e6)；对外一律以元字符串返回。
	//
	// 【为什么还要一个定点整数】下游按用户记账（next_gen_agent_system 的
	// agent_accounts.balance_yuan NUMERIC(20,6)）必须累加**精确值**：浮点 0.0123
	// 在二进制里不可精确表示，累加一万次就偏；而「分」粒度对单次调用
	// （常在 0.1–1 分）又太粗 ⇒ 内部用「元 × 1e6」的定点整数做唯一可信口径。
	//
	// ⚠️ 名字里的 6 是「小数点后 6 位」，**不是**旧单位：2026-12-09 起整条链路
	// 的金额单位统一为元，字段名与接口里不再出现旧单位语义（SDD 见
	// next_gen_agent_system 的 docs/specs/20261209-yuan-unit-migration-sdd.md）。
	CostYuan6 Yuan6

	// ---- 美元（参考）----
	// CostUSD 是本次调用总费用（美元），按固定汇率换算，保留 4 位小数。
	CostUSD float64

	// ---- 明细（人民币元，均保留 4 位小数）----

	// InputCostCNY 是未缓存输入（InputTokensUncached）费用。
	InputCostCNY float64
	// CacheReadCostCNY 是缓存命中（CacheReadTokens）读取费用（显式 / 隐式按对应档单价）。
	CacheReadCostCNY float64
	// CacheWriteCostCNY 是缓存写入（CacheWriteTokens）费用（按 TTL 分档计价）。
	CacheWriteCostCNY float64
	// OutputCostCNY 是输出（OutputTokens）费用，含 reasoning / thinking token。
	OutputCostCNY float64

	// ---- 来源与可信度 ----

	// Source 是费用来源（ProviderReported / Estimated / Unknown）。
	Source CostSource
	// RateSnapshot 是费率快照标识，形如 "deepseek-flash@2026-11-13-peak"。
	RateSnapshot string
	// PeakApplied 表示本次是否应用了峰谷加价（DeepSeek）。
	PeakApplied bool
	// Estimated = true 表示费用为估算值（与 Usage.Estimated 联动透传）。
	Estimated bool
}
