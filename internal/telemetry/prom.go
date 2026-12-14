// 日期: 2026-11-16 23:13:43.700
// 作者: Zhai Wenjia

package telemetry

import (
	"fmt"
	"io"
	"sort"
	"strconv"
	"strings"
)

// 本文件把内存指标（统一 SDD 6.4 独立计数指标）渲染为 Prometheus 文本暴露格式
//（exposition format 0.0.4，官方口径：HTTP Content-Type
// `text/plain; version=0.0.4; charset=utf-8`、UTF-8、\n 行尾、末行以 \n 收尾）：
//   - `# HELP <name> <doc>` / `# TYPE <name> <counter|gauge|histogram>` 元数据行；
//   - counter 命名带 `_total` 后缀（Prometheus 惯例）；
//   - histogram 输出累计桶 `<name>_bucket{le="..."}`（含 `+Inf`）+ `<name>_sum` +
//     `<name>_count` —— 内存里按「上界独立计数」存，渲染时转**累计**（Prometheus
//     histogram 桶语义是 cumulative，⛔ 不把独立计数当累计值直接输出）；
//   - label 值转义 `\` `"` `\n`，HELP 文本转义 `\` `\n`（同源格式规范）。
//
// 指标名与 SDD 6.4 的对应：gateway.requests → gateway_requests_total（counter 加
// _total 是 Prometheus 命名惯例，HELP 里注明 SDD 原名）；cancel.detected_latency
// 存储单位毫秒、导出单位秒（Prometheus 时间量惯例 _seconds）。

// 延迟直方图上界（毫秒，与 ObserveCancelLatency 的分桶一致；0 = +Inf 桶）。
var latencyBoundsMs = []float64{100, 250, 500, 1000, 2000, 5000}

// WritePrometheus 把指标全量渲染为 Prometheus 文本格式写入 w。
func (m *Metrics) WritePrometheus(w io.Writer) {
	m.mu.Lock()
	defer m.mu.Unlock()

	// ---- gateway_requests_total（counter，标签 provider/model/result）----
	var reqKeys []string
	for k := range m.requests {
		reqKeys = append(reqKeys, k)
	}
	sort.Strings(reqKeys)
	if len(reqKeys) > 0 {
		fmt.Fprintln(w, "# HELP gateway_requests_total 上游执行结果计数（SDD gateway.requests）。")
		fmt.Fprintln(w, "# TYPE gateway_requests_total counter")
		for _, k := range reqKeys {
			parts := strings.SplitN(k, "|", 3)
			if len(parts) != 3 {
				continue
			}
			fmt.Fprintf(w, "gateway_requests_total{provider=%s,model=%s,result=%s} %d\n",
				quoteLabel(parts[0]), quoteLabel(parts[1]), quoteLabel(parts[2]), m.requests[k])
		}
	}

	// ---- gateway_cancelled_total（counter，标签 reason）----
	var cancelKeys []string
	for k := range m.cancelled {
		cancelKeys = append(cancelKeys, k)
	}
	sort.Strings(cancelKeys)
	if len(cancelKeys) > 0 {
		fmt.Fprintln(w, "# HELP gateway_cancelled_total 取消事件计数（SDD gateway.cancelled，不受 trace 采样影响）。")
		fmt.Fprintln(w, "# TYPE gateway_cancelled_total counter")
		for _, k := range cancelKeys {
			fmt.Fprintf(w, "gateway_cancelled_total{reason=%s} %d\n", quoteLabel(k), m.cancelled[k])
		}
	}

	// ---- gateway_tokens_total（counter，标签 direction）----
	var tokenKeys []string
	for k := range m.tokens {
		tokenKeys = append(tokenKeys, k)
	}
	sort.Strings(tokenKeys)
	if len(tokenKeys) > 0 {
		fmt.Fprintln(w, "# HELP gateway_tokens_total token 累计（SDD gateway.tokens，按方向）。")
		fmt.Fprintln(w, "# TYPE gateway_tokens_total counter")
		for _, k := range tokenKeys {
			fmt.Fprintf(w, "gateway_tokens_total{direction=%s} %d\n", quoteLabel(k), m.tokens[k])
		}
	}

	// ---- gateway_cache_tokens_total（counter，标签 phase；CAC-08，2026-11-26）----
	var cachePhases []string
	for k := range m.cacheTokens {
		cachePhases = append(cachePhases, k)
	}
	sort.Strings(cachePhases)
	if len(cachePhases) > 0 {
		fmt.Fprintln(w, "# HELP gateway_cache_tokens_total 缓存 token 累计（read=命中 / write=写入）。")
		fmt.Fprintln(w, "# TYPE gateway_cache_tokens_total counter")
		for _, k := range cachePhases {
			fmt.Fprintf(w, "gateway_cache_tokens_total{phase=%s} %d\n", quoteLabel(k), m.cacheTokens[k])
		}
	}

	// ---- gateway_cancel_detected_latency_seconds（histogram）----
	if m.latencyCount > 0 {
		fmt.Fprintln(w, "# HELP gateway_cancel_detected_latency_seconds 断连检测延迟（SDD gateway.cancel.detected_latency）。")
		fmt.Fprintln(w, "# TYPE gateway_cancel_detected_latency_seconds histogram")
		// 内存按上界独立计数 ⇒ 渲染转累计（le 桶含等于）。
		cum := int64(0)
		for _, upper := range latencyBoundsMs {
			cum += m.latencyBuckets[upper]
			fmt.Fprintf(w, "gateway_cancel_detected_latency_seconds_bucket{le=%s} %d\n",
				quoteLabel(formatFloat(upper/1000)), cum)
		}
		cum += m.latencyBuckets[0] // +Inf 桶 = 全部样本
		fmt.Fprintf(w, "gateway_cancel_detected_latency_seconds_bucket{le=\"+Inf\"} %d\n", cum)
		fmt.Fprintf(w, "gateway_cancel_detected_latency_seconds_sum %s\n", formatFloat(m.latencySumMs/1000))
		fmt.Fprintf(w, "gateway_cancel_detected_latency_seconds_count %d\n", m.latencyCount)
	}

	// ---- gateway_ttft_seconds（histogram，标签 provider/model；毫秒入、秒出）----
	if keys := sortedHistKeys(m.ttft); len(keys) > 0 {
		writeHistMs(w, "gateway_ttft_seconds",
			"首帧转发耗时 TTFT（请求到达网关 → 第一帧成功转发；仅流式计样本）。",
			keys, func(k string) *histMs { return m.ttft[k] }, ttftBoundsMs)
	}

	// ---- gateway_nonstream_duration_seconds（histogram，标签 provider/model）----
	if keys := sortedHistKeys(m.nonStreamDur); len(keys) > 0 {
		writeHistMs(w, "gateway_nonstream_duration_seconds",
			"非流式响应的端到端耗时（请求到达网关 → 完整响应写出；走流式转发路径、或未走到执行收口的请求不计）。",
			keys, func(k string) *histMs { return m.nonStreamDur[k] }, nonStreamDurBoundsMs)
	}

	// ---- gateway_usage_missing_rate（gauge，0-1）----
	fmt.Fprintln(w, "# HELP gateway_usage_missing_rate usage 缺失率（SDD gateway.usage_missing_rate，0-1）。")
	fmt.Fprintln(w, "# TYPE gateway_usage_missing_rate gauge")
	fmt.Fprintf(w, "gateway_usage_missing_rate %s\n", formatFloat(m.UsageMissingRateLocked()))
}

// UsageMissingRateLocked 返回 usage 缺失率（调用方必须已持 m.mu）。
func (m *Metrics) UsageMissingRateLocked() float64 {
	if m.usageTotal == 0 {
		return 0
	}
	return float64(m.usageMissing) / float64(m.usageTotal)
}

// sortedHistKeys 取标签键（"provider|model"）的排序快照（渲染顺序稳定，可断言）。
func sortedHistKeys(m map[string]*histMs) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// writeHistMs 渲染一个「毫秒入、秒出」的 Prometheus 直方图：按标签键排序，
// 内存里的独立上界计数转成 cumulative 桶（le 含等于），sum / count 带同样标签。
// 与 cancel 直方图同一套约定，差别只在按 provider|model 分块。
func writeHistMs(w io.Writer, name, help string, keys []string, get func(string) *histMs, bounds []float64) {
	fmt.Fprintf(w, "# HELP %s %s\n", name, help)
	fmt.Fprintf(w, "# TYPE %s histogram\n", name)
	for _, k := range keys {
		parts := strings.SplitN(k, "|", 2)
		if len(parts) != 2 {
			continue
		}
		h := get(k)
		if h == nil {
			continue
		}
		prov, model := quoteLabel(parts[0]), quoteLabel(parts[1])
		cum := int64(0)
		for _, upper := range bounds {
			cum += h.buckets[upper]
			fmt.Fprintf(w, "%s_bucket{provider=%s,model=%s,le=%s} %d\n",
				name, prov, model, quoteLabel(formatFloat(upper/1000)), cum)
		}
		cum += h.buckets[0] // +Inf 桶 = 全部样本
		fmt.Fprintf(w, "%s_bucket{provider=%s,model=%s,le=\"+Inf\"} %d\n", name, prov, model, cum)
		fmt.Fprintf(w, "%s_sum{provider=%s,model=%s} %s\n", name, prov, model, formatFloat(h.sumMs/1000))
		fmt.Fprintf(w, "%s_count{provider=%s,model=%s} %d\n", name, prov, model, h.count)
	}
}

// quoteLabel 按 Prometheus 文本格式转义 label 值并加引号（\ 与 " 与换行转义）。
func quoteLabel(v string) string {
	var b strings.Builder
	b.WriteByte('"')
	for _, r := range v {
		switch r {
		case '\\':
			b.WriteString(`\\`)
		case '"':
			b.WriteString(`\"`)
		case '\n':
			b.WriteString(`\n`)
		default:
			b.WriteRune(r)
		}
	}
	b.WriteByte('"')
	return b.String()
}

// formatFloat 用最短可读表示渲染浮点（Prometheus 文本格式接受常规十进制）。
func formatFloat(f float64) string {
	return strconv.FormatFloat(f, 'g', -1, 64)
}
