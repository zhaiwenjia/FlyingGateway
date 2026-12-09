// 日期: 2026-11-14 19:39:55.236
// 作者: Zhai Wenjia

package cost

import (
	"math"
	"math/big"
	"time"

	"github.com/zhaiwenjia/FlyingGateway/internal/core"
)

// usdToCNY 是美元换算系数（1 USD = 7 CNY，暂定、可配置；统一 SDD 5.1 / 5.2）。
// 费率文件的 usd_to_cny 记录同值；换算在费率入库期完成（Converted 行），
// 运行期只有「算钱」和「舍入」两件事（5.7），CostUSD = CostCNY / 7 走此系数。
const usdToCNY = 7.0

// round4 四舍五入到 4 位小数（费用与单价的统一精度口径）。
// 先乘后取整，避免"先除后乘"在边界上差一个最小单位。
func round4(v float64) float64 {
	return math.Round(v*1e4) / 1e4
}

// CalculateCost 按统一 SDD 5.2 公式与 5.7 伪代码计算本次调用费用：
//
//   - 峰谷：rate.PeakMultiplier > 1 且 isPeakHour(callTime) ⇒ m = PeakMultiplier、PeakApplied = true；
//     判定用 callTime（⛔ 不是响应完成时间），holiday_calendar = cn-fixed（5.3）；
//   - 阶梯：InputTiers 按 usage.InputTokens（**总输入**）选档，⛔ 不按 InputTokensUncached，
//     整请求同价、⛔ 不分段，输出价随档变（5.2 计价口径 6）；
//   - 输入计价用 InputTokensUncached（未缓存新增），⛔ 不用 InputTokens（5.2 计价口径 1）；
//   - 缓存价按 usage.CacheReadMode 取显式 / 隐式档；空值取两者同值口径（单一命中价供应商两档同值，
//     任取其一）；CachePriceUnknown = true ⇒ 命中费 0 + Estimated = true，⛔ 不猜价，写入价照表（5.2 口径 8）；
//   - 四类分项全精度 n·p·m/1e6，⛔ 途中不舍入；total = 四项和后 round4 一次，
//     CostUSD = round4(total/7)，明细各自 round4（5.2 / 5.7）；
//   - 未知费率（rate == nil）⇒ Source = CostUnknown、CostCNY = 0，⛔ 不猜价（5.6 ④）。
func CalculateCost(usage *core.Usage, rate *ModelRate, callTime time.Time) core.Cost {
	if usage == nil {
		usage = &core.Usage{} // 防御：nil usage 按空用量落账（不 panic）
	}
	if rate == nil {
		// 5.6 ④：费率总表没有该模型 ⇒ Source=Unknown、CostCNY=0，⛔ 不猜价、⛔ 不借用相似模型的价。
		return core.Cost{
			Source:    core.CostUnknown,
			Estimated: usage.Estimated,
		}
	}

	// 1. 峰谷判定（仅 PeakMultiplier > 1 的模型，DeepSeek = 2.0）
	multiplier := 1.0
	peakApplied := false
	if rate.PeakMultiplier > 1.0 && isPeakHour(callTime) {
		multiplier = rate.PeakMultiplier
		peakApplied = true
	}

	// 2. 阶梯计费：选档依据 = 单次请求的输入 Token 总量（官方口径），⛔ 不是 InputTokensUncached
	inputPrice := rate.InputPriceCNY
	outputPrice := rate.OutputPriceCNY
	if len(rate.InputTiers) > 0 {
		if in, out, ok := selectTier(rate.InputTiers, usage.InputTokens, usage.OutputTokens); ok {
			inputPrice, outputPrice = in, out
		}
		// 超出所有档位上限 ⇒ 用行级 InputPriceCNY / OutputPriceCNY（表内默认档），⛔ 不猜档外价
	}

	// 3. 缓存价取档与未知处理
	cacheReadPrice := cacheReadPriceFor(rate, usage)
	cacheWritePrice := rate.CacheWriteCNY // TTL 短档 / 默认档（Kimi 默认 TTL = 5m）；长档价由通道层按 5.2 口径 2 取数
	estimated := usage.Estimated
	if rate.CachePriceUnknown {
		cacheReadPrice = 0 // 命中费按 0 计并置 Estimated=true，⛔ 不猜价；写入价照表
		estimated = true
	}

	// 4. 分项计算（单位：元 / 1M tokens → 元）——**有理数精确算**，⛔ 不经 float 舍入。
	//
	// ⚠️【2026-12-09 复核缺陷 2】旧实现先算 float 再 `round4` 到 4 位小数、
	// 然后才转 CostYuan6 ⇒ 对外虽打印 6 位，第 5/6 位恒为 0；
	// 0.000049 元会被抹成 0（等于免费）、0.0123456 变成 0.012300。
	// 根因：round4 是「展示精度」，却被当成了「记账精度」。
	// 为什么用 big.Rat：费率是 decimal 的 float 表示、token 是整数，二者相乘再除 1e6
	// 在有理数上无误差；最后一次性四舍五入到 1e-6 元，与「元 + 小数点后 6 位」口径一致。
	// ⛔ 不要改回 float：float 累加在 1e-6 量级上会出现 0.000001 的抖动。
	mRat := new(big.Rat).SetFloat64(multiplier)
	inRat := costComponent(usage.InputTokensUncached, inputPrice, mRat)
	readRat := costComponent(usage.CacheReadTokens, cacheReadPrice, mRat)
	writeRat := costComponent(usage.CacheWriteTokens, cacheWritePrice, mRat)
	outRat := costComponent(usage.OutputTokens, outputPrice, mRat)

	// 5. 求和后统一舍入一次（⛔ 不要对每个分项先舍入再相加）
	totalRat := new(big.Rat).Add(inRat, readRat)
	totalRat.Add(totalRat, writeRat)
	totalRat.Add(totalRat, outRat)
	total := ratFloat(totalRat)
	inputCost := ratFloat(inRat)
	cacheReadCost := ratFloat(readRat)
	cacheWriteCost := ratFloat(writeRat)
	outputCost := ratFloat(outRat)

	return core.Cost{
		// CostCNY 保持既有契约：4 位小数的展示值。
		CostCNY: round4(total),
		// CostYuan6 是记账口径：由**精确和**直接定点到 1e-6 元，不经过 round4。
		CostYuan6:         yuan6OfRat(totalRat),
		CostUSD:           round4(total / usdToCNY),
		InputCostCNY:      round4(inputCost),
		CacheReadCostCNY:  round4(cacheReadCost),
		CacheWriteCostCNY: round4(cacheWriteCost),
		OutputCostCNY:     round4(outputCost),
		// 费率表计算一律 Source=Estimated（5.6 ② ③：usage 实测 / 估算都由费率表算出，非供应商自报）；
		// Estimated 标志与 Usage.Estimated 联动透传（5.6）。
		Source:       core.CostEstimated,
		RateSnapshot: rate.SnapshotID(callTime),
		PeakApplied:  peakApplied,
		Estimated:    estimated,
	}
}

// FromUSDTicks 用 xAI 自报 cost_in_usd_ticks 落账（统一 SDD 5.6 ① / 5.4.8）：
// 1 USD = 1e10 ticks，自报值是美元（折扣后、含服务端工具费的实际计费额）⇒
// 转人民币走 ÷ 1e10 × usdToCNY（7）；Source = CostProviderReported。
// 自报值只给总额，⛔ 不猜分项明细（四项明细为 0）。
func FromUSDTicks(ticks int64, rate *ModelRate) core.Cost {
	if ticks < 0 {
		ticks = 0 // 自报负值属协议异常，按 0 落账（⛔ 不产生负数）
	}
	// 与 CalculateCost 同一口径：先精确算、最后一次性定点（⛔ 不先 round4 再转）。
	usdRat := new(big.Rat).SetFrac64(ticks, 10_000_000_000)
	cnyRat := new(big.Rat).Mul(usdRat, new(big.Rat).SetFloat64(usdToCNY))
	usd := ratFloat(usdRat)
	c := core.Cost{
		CostCNY:   round4(ratFloat(cnyRat)),
		CostYuan6: yuan6OfRat(cnyRat),
		CostUSD:   round4(usd),
		Source:    core.CostProviderReported,
	}
	if rate != nil {
		// 自报费用不参与费率表计价 ⇒ 快照标识只记兜底费率行与时态来源，不标峰谷时段。
		// 字符串直拼替代 fmt.Sprintf（省格式解析与 1 次分配，输出逐字节一致）。
		c.RateSnapshot = rate.Model + "@" + rate.SnapshotDate + "-provider-reported"
	}
	return c
}

// costComponent 算一个分项：tokens × 单价 / 1e6 × 倍率（全程有理数，元）。
func costComponent(tokens int64, price float64, multiplier *big.Rat) *big.Rat {
	out := new(big.Rat).SetFrac64(tokens, 1_000_000)
	p := new(big.Rat).SetFloat64(price)
	if p == nil { // NaN/Inf 属费率表损坏；按 0 计，由 Estimated 语义兜底
		return new(big.Rat)
	}
	out.Mul(out, p)
	if multiplier != nil {
		out.Mul(out, multiplier)
	}
	return out
}

// ratFloat 有理数 → float（只用于 CostCNY/USD 与分项展示，⛔ 不参与记账）。
func ratFloat(r *big.Rat) float64 {
	if r == nil {
		return 0
	}
	f, _ := r.Float64()
	return f
}

// yuan6OfRat 元（有理数）→ core.Yuan6：四舍五入到 1e-6 元，half away from zero。
//
// ⚠️ 为什么不用 math.Round(f*1e6)：先把有理数转 float 再乘会引入二进制误差，
// 在 0.000049 这类边界上可能差 1 个微元；QuoRem + 余数比较是精确的。
func yuan6OfRat(r *big.Rat) core.Yuan6 {
	if r == nil {
		return 0
	}
	scaled := new(big.Rat).Mul(r, big.NewRat(1_000_000, 1))
	q := new(big.Int)
	rem := new(big.Int)
	q.QuoRem(scaled.Num(), scaled.Denom(), rem) // 向零截断
	twice := new(big.Int).Abs(rem)
	twice.Lsh(twice, 1) // 2×|余数|
	if twice.Cmp(scaled.Denom()) >= 0 {
		if scaled.Sign() < 0 {
			q.Sub(q, big.NewInt(1))
		} else {
			q.Add(q, big.NewInt(1))
		}
	}
	if !q.IsInt64() {
		if q.Sign() < 0 {
			return core.Yuan6(math.MinInt64)
		}
		return core.Yuan6(math.MaxInt64)
	}
	return core.Yuan6(q.Int64())
}

// cacheReadPriceFor 按缓存命中档位取价（5.7「缓存命中档位」）：
// 显式命中取 CacheReadExplicitCNY、隐式命中取 CacheReadImplicitCNY；
// CacheReadMode 为空 ⇒ 单一命中价口径（两档同值，任取一档——此处取显式档，两值相等）。
func cacheReadPriceFor(rate *ModelRate, usage *core.Usage) float64 {
	if usage.CacheReadMode == core.CacheModeImplicit {
		return rate.CacheReadImplicitCNY
	}
	return rate.CacheReadExplicitCNY
}

// selectTier 按阶梯 / 分档选档（统一 SDD 5.4.13 选档规则）：
// 按**单次请求的输入 Token 总量**（InputTokens）落档，整请求按所在档单价结算、⛔ 不分段；
// 双维度档（MaxOutputTokens > 0）同时按输出长度落档；输出价随档位变。
// 档位按 MaxInputTokens 升序排列，取第一个命中档；全部不命中 ⇒ ok = false（调用方回落行级单价）。
func selectTier(tiers []PriceTier, inputTokens, outputTokens int64) (inputPrice, outputPrice float64, ok bool) {
	for _, tier := range tiers {
		if inputTokens > int64(tier.MaxInputTokens) {
			continue
		}
		if tier.MaxOutputTokens > 0 && outputTokens > int64(tier.MaxOutputTokens) {
			continue
		}
		return tier.InputPriceCNY, tier.OutputPriceCNY, true
	}
	return 0, 0, false
}
