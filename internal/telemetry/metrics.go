// 日期: 2026-11-14 11:47:34.859
// 作者: Zhai Wenjia

package telemetry

import (
	"sync"
)

// Metrics 是取消事件的独立计数指标（统一 SDD 6.4：head sampling 无法保证保留
// 未来才出错的 trace（取消即「未来的失败」）⇒ 取消计数必须独立于采样）。
type Metrics struct {
	mu sync.Mutex
	// requests: label key = "provider|model|result" → 计数。
	requests map[string]int64
	// cancelled: label key = reason → 计数。
	cancelled map[string]int64
	// tokens: label key = direction（input / output）→ 累计。
	tokens map[string]int64
	// cancelDetectedLatency: 直方图（毫秒分桶）。
	latencyBuckets map[float64]int64
	latencySumMs   float64
	latencyCount   int64
	// usageMissing / usageTotal 供 gateway.usage_missing_rate。
	usageMissing int64
	usageTotal   int64
	// ttft: label key = "provider|model" → 首帧转发耗时直方图（毫秒，独立上界计数）。
	ttft map[string]*histMs
	// nonStreamDur: label key = "provider|model" → 非流式请求端到端耗时直方图。
	nonStreamDur map[string]*histMs
	// cacheTokens: label key = phase（read / write）→ 累计（CAC-08，2026-11-26：
	// cached_tokens 原先只进 trace span ⇒ 不采 trace 算不出缓存命中率）。
	cacheTokens map[string]int64
}

// histMs 是一个 provider|model 标签组合下的毫秒直方图样本簇（内存按上界独立计数，
// 渲染时转 Prometheus 的 cumulative 桶，见 prom.go）。TTFT 与非流式总时长共用。
type histMs struct {
	buckets map[float64]int64
	sumMs   float64
	count   int64
}

// bucketOf 返回样本应落的上界（0 = +Inf 桶）：取 bounds 中第一个 >= ms 的值。
func bucketOf(bounds []float64, ms float64) float64 {
	for _, upper := range bounds {
		if ms <= upper {
			return upper
		}
	}
	return 0
}

// ttftBoundsMs 是 TTFT 直方图上界（毫秒；0 = +Inf 桶）。
// 取值逐字换算自 OTel 语义约定对 gen_ai.server.time_to_first_token 推荐的
// ExplicitBucketBoundaries [0.001, 0.0025, 0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 10]（秒）
// ⇒ ×1000。不复用 latencyBoundsMs 的理由：那组是断连检测延迟用的，最小桶 100ms 对 TTFT
// 太粗（SLO 关注亚秒级），上界 5s 会把冷启动级 TTFT（缓存调研实测 8.1s）全挤进 +Inf。
var ttftBoundsMs = []float64{1, 2.5, 5, 10, 25, 50, 100, 250, 500, 1000, 2500, 5000, 10000}

// nonStreamDurBoundsMs 是非流式请求端到端耗时的上界（毫秒；0 = +Inf 桶）。
// 逐字换算自 OTel 对 gen_ai.server.request.duration 推荐的 ExplicitBucketBoundaries
// [0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 10, 30, 60]（秒）⇒ ×1000：
// 非流式是一次完整问答，量级比首字大一到两个数量级，上界给到 60s。
var nonStreamDurBoundsMs = []float64{10, 25, 50, 100, 250, 500, 1000, 2500, 5000, 10000, 30000, 60000}

// NewMetrics 构造指标集合。
func NewMetrics() *Metrics {
	return &Metrics{
		requests:       map[string]int64{},
		cancelled:      map[string]int64{},
		tokens:         map[string]int64{},
		latencyBuckets: map[float64]int64{},
		ttft:           map[string]*histMs{},
		nonStreamDur:   map[string]*histMs{},
		cacheTokens:    map[string]int64{},
	}
}

// ObserveRequest 记一次上游执行结果（gateway.requests）。
func (m *Metrics) ObserveRequest(provider, model, result string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.requests[provider+"|"+model+"|"+result]++
}

// ObserveCancel 记一次取消（gateway.cancelled，按原因）。
func (m *Metrics) ObserveCancel(reason string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.cancelled[reason]++
}

// ObserveTokens 记 token（gateway.tokens，按方向 input / output）。
func (m *Metrics) ObserveTokens(direction string, n int64) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.tokens[direction] += n
}

// ObserveCache 记缓存 token（gateway.cache_tokens_total，按相 read / write）。
// CAC-08（2026-11-26）：cached_tokens 原先只进 trace span ⇒ 不采 trace 就算不出
// 缓存命中率；进聚合指标后 `/metrics` 直接可算 Σread/Σinput。
func (m *Metrics) ObserveCache(read, write int64) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.cacheTokens["read"] += read
	m.cacheTokens["write"] += write
}

// CacheTokens 读缓存累计（相 = read / write）。
func (m *Metrics) CacheTokens(phase string) int64 {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.cacheTokens[phase]
}

// ObserveCancelLatency 记断连检测延迟（gateway.cancel.detected_latency 直方图，毫秒）。
func (m *Metrics) ObserveCancelLatency(ms float64) {
	m.mu.Lock()
	defer m.mu.Unlock()
	bucket := 100.0
	for _, upper := range []float64{100, 250, 500, 1000, 2000, 5000} {
		if ms <= upper {
			bucket = upper
			break
		}
		bucket = 0 // 超出所有上界 ⇒ +Inf 桶
	}
	m.latencyBuckets[bucket]++
	m.latencySumMs += ms
	m.latencyCount++
}

// ObserveTTFT 记一次首帧转发耗时（gateway.ttft，标签 provider / model，毫秒）。
// 只在「流式且第一帧已成功转发给客户端」时调用一次；非流式与首帧前失败的请求不产生样本。
func (m *Metrics) ObserveTTFT(provider, model string, ms float64) {
	m.mu.Lock()
	defer m.mu.Unlock()
	h := histOf(m.ttft, provider, model)
	h.buckets[bucketOf(ttftBoundsMs, ms)]++
	h.sumMs += ms
	h.count++
}

// ObserveNonStreamDuration 记一次非流式请求的端到端耗时
// （gateway.nonstream_duration，标签 provider / model，毫秒）。
// 只在「非流式且本次执行已走到收口」时调用；流式请求不进本指标（与 TTFT 分开、不混算）。
func (m *Metrics) ObserveNonStreamDuration(provider, model string, ms float64) {
	m.mu.Lock()
	defer m.mu.Unlock()
	h := histOf(m.nonStreamDur, provider, model)
	h.buckets[bucketOf(nonStreamDurBoundsMs, ms)]++
	h.sumMs += ms
	h.count++
}

// NonStreamDurationCount 返回指定 provider / model 的非流式耗时样本数（无样本 ⇒ 0）。
func (m *Metrics) NonStreamDurationCount(provider, model string) int64 {
	m.mu.Lock()
	defer m.mu.Unlock()
	h := m.nonStreamDur[provider+"|"+model]
	if h == nil {
		return 0
	}
	return h.count
}

// histOf 取（或建）指定标签组合的样本簇；调用方必须已持 m.mu。
func histOf(m map[string]*histMs, provider, model string) *histMs {
	key := provider + "|" + model
	h := m[key]
	if h == nil {
		h = &histMs{buckets: map[float64]int64{}}
		m[key] = h
	}
	return h
}

// TTFTCount 返回指定 provider / model 的 TTFT 样本数（无样本 ⇒ 0）。
func (m *Metrics) TTFTCount(provider, model string) int64 {
	m.mu.Lock()
	defer m.mu.Unlock()
	h := m.ttft[provider+"|"+model]
	if h == nil {
		return 0
	}
	return h.count
}

// ObserveUsage 记 usage 是否缺失（gateway.usage_missing_rate）。
func (m *Metrics) ObserveUsage(missing bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.usageTotal++
	if missing {
		m.usageMissing++
	}
}

// Requests 返回指定标签的请求数（无该标签 ⇒ 0）。
func (m *Metrics) Requests(provider, model, result string) int64 {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.requests[provider+"|"+model+"|"+result]
}

// Cancelled 返回指定原因的取消计数。
func (m *Metrics) Cancelled(reason string) int64 {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.cancelled[reason]
}

// Tokens 返回指定方向的 token 累计。
func (m *Metrics) Tokens(direction string) int64 {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.tokens[direction]
}

// UsageMissingRate 返回 usage 缺失率（无样本 ⇒ 0）。
func (m *Metrics) UsageMissingRate() float64 {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.usageTotal == 0 {
		return 0
	}
	return float64(m.usageMissing) / float64(m.usageTotal)
}
