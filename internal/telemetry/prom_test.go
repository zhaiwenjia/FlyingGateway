// 日期: 2026-11-16 23:13:43.700
// 作者: Zhai Wenjia

package telemetry

import (
	"strings"
	"testing"
)

// TestPromRequestsCounter 钉住 counter 渲染（HELP/TYPE 元数据 + 标签 + _total 后缀）。
func TestPromRequestsCounter(t *testing.T) {
	m := NewMetrics()
	m.ObserveRequest("openai", "gpt-6", "ok")
	m.ObserveRequest("openai", "gpt-6", "ok")
	m.ObserveRequest("openai", "gpt-6", "timeout")
	var b strings.Builder
	m.WritePrometheus(&b)
	out := b.String()
	for _, want := range []string{
		"# HELP gateway_requests_total ",
		"# TYPE gateway_requests_total counter",
		`gateway_requests_total{provider="openai",model="gpt-6",result="ok"} 2`,
		`gateway_requests_total{provider="openai",model="gpt-6",result="timeout"} 1`,
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("渲染缺 %q：\n%s", want, out)
		}
	}
}

// TestPromCacheTokensCounter（CAC-08，2026-11-26）：cached_tokens 打点进聚合
// 指标 —— 原先只进 trace span，不采 trace 就算不出缓存命中率（90% 判据的
// 测量基础）。钉住 counter 渲染与 ObserveCache 累计。
func TestPromCacheTokensCounter(t *testing.T) {
	m := NewMetrics()
	m.ObserveCache(7232, 0)
	m.ObserveCache(11904, 512)
	if got := m.CacheTokens("read"); got != 19136 {
		t.Fatalf("CacheTokens(read)=%d，want 19136", got)
	}
	if got := m.CacheTokens("write"); got != 512 {
		t.Fatalf("CacheTokens(write)=%d，want 512", got)
	}
	var b strings.Builder
	m.WritePrometheus(&b)
	out := b.String()
	for _, want := range []string{
		"# HELP gateway_cache_tokens_total ",
		"# TYPE gateway_cache_tokens_total counter",
		`gateway_cache_tokens_total{phase="read"} 19136`,
		`gateway_cache_tokens_total{phase="write"} 512`,
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("渲染缺 %q：\n%s", want, out)
		}
	}
}

// TestPromHistogramCumulative 钉住直方图「独立计数 ⇒ 累计桶」转换（Prometheus histogram
// 桶语义 cumulative）：样本 50ms / 300ms / 6000ms ⇒
// le=0.1→1、le=0.25→1、le=0.5→2、le=1→2、le=2→2、le=5→2、+Inf→3；sum=6.35s；count=3。
// 错误实现对照：把内存独立计数直接当累计输出 ⇒ le=0.5 行是 1 ⇒ 红。
func TestPromHistogramCumulative(t *testing.T) {
	m := NewMetrics()
	m.ObserveCancelLatency(50)
	m.ObserveCancelLatency(300)
	m.ObserveCancelLatency(6000)
	var b strings.Builder
	m.WritePrometheus(&b)
	out := b.String()
	want := map[string]string{
		`gateway_cancel_detected_latency_seconds_bucket{le="0.1"} 1`:  "le=0.1",
		`gateway_cancel_detected_latency_seconds_bucket{le="0.25"} 1`: "le=0.25",
		`gateway_cancel_detected_latency_seconds_bucket{le="0.5"} 2`:  "le=0.5",
		`gateway_cancel_detected_latency_seconds_bucket{le="1"} 2`:    "le=1",
		`gateway_cancel_detected_latency_seconds_bucket{le="2"} 2`:    "le=2",
		`gateway_cancel_detected_latency_seconds_bucket{le="5"} 2`:    "le=5",
		`gateway_cancel_detected_latency_seconds_bucket{le="+Inf"} 3`: "+Inf",
		"gateway_cancel_detected_latency_seconds_sum 6.35":            "sum",
		"gateway_cancel_detected_latency_seconds_count 3":             "count",
	}
	for line, name := range want {
		if !strings.Contains(out, line) {
			t.Fatalf("缺 %s 行（期望 %q）：\n%s", name, line, out)
		}
	}
}

// TestPromTTFTHistogram 钉住 TTFT 直方图渲染：内存独立计数 ⇒ Prometheus 累计桶、
// 毫秒入秒出、标签 provider/model 逐字保留。
// 样本：openai|gpt-alias = 150ms / 300ms / 12000ms；gemini|gemini-2.5-pro = 40ms。
// 错误实现对照：①独立计数当累计输出 ⇒ le="0.5" 行是 1 而非 2 ⇒ 红；
// ②忘除 1000 ⇒ sum=12450 而非 12.45 ⇒ 红；③丢标签 ⇒ 整块缺失 ⇒ 红。
func TestPromTTFTHistogram(t *testing.T) {
	m := NewMetrics()
	m.ObserveTTFT("openai", "gpt-alias", 150)
	m.ObserveTTFT("openai", "gpt-alias", 300)
	m.ObserveTTFT("openai", "gpt-alias", 12000)
	m.ObserveTTFT("gemini", "gemini-2.5-pro", 40)
	var b strings.Builder
	m.WritePrometheus(&b)
	out := b.String()
	want := map[string]string{
		"# TYPE gateway_ttft_seconds histogram":                                             "TYPE 行",
		`gateway_ttft_seconds_bucket{provider="openai",model="gpt-alias",le="0.1"} 0`:       "le=0.1 桶（150ms 落 0.25 桶）",
		`gateway_ttft_seconds_bucket{provider="openai",model="gpt-alias",le="0.25"} 1`:      "le=0.25 累计",
		`gateway_ttft_seconds_bucket{provider="openai",model="gpt-alias",le="0.5"} 2`:       "le=0.5 累计（150+300）",
		`gateway_ttft_seconds_bucket{provider="openai",model="gpt-alias",le="10"} 2`:        "le=10 累计（12s 落 +Inf）",
		`gateway_ttft_seconds_bucket{provider="openai",model="gpt-alias",le="+Inf"} 3`:      "+Inf 累计",
		`gateway_ttft_seconds_sum{provider="openai",model="gpt-alias"} 12.45`:               "sum 换算成秒",
		`gateway_ttft_seconds_count{provider="openai",model="gpt-alias"} 3`:                 "count",
		`gateway_ttft_seconds_bucket{provider="gemini",model="gemini-2.5-pro",le="0.05"} 1`: "另一组标签独立成块",
		`gateway_ttft_seconds_count{provider="gemini",model="gemini-2.5-pro"} 1`:            "另一组标签 count",
	}
	for line, name := range want {
		if !strings.Contains(out, line) {
			t.Fatalf("缺 %s（期望 %q）：\n%s", name, line, out)
		}
	}
}

// TestPromTTFTBucketBounds 钉住分桶边界逐字换算自 OTel 对
// gen_ai.server.time_to_first_token 推荐的 ExplicitBucketBoundaries（秒 ×1000）：
// 1ms ⇒ le=0.001 桶；11000ms ⇒ 超 10000 上界 ⇒ 只进 +Inf。
// 错误实现对照：沿用断连检测的 latencyBoundsMs（最小 100ms）⇒ le=0.001 行为 0 ⇒ 红。
func TestPromTTFTBucketBounds(t *testing.T) {
	m := NewMetrics()
	m.ObserveTTFT("p", "fast", 1)
	m.ObserveTTFT("p", "slow", 11000)
	var b strings.Builder
	m.WritePrometheus(&b)
	out := b.String()
	want := map[string]string{
		`gateway_ttft_seconds_bucket{provider="p",model="fast",le="0.001"} 1`: "1ms 落最小桶",
		`gateway_ttft_seconds_bucket{provider="p",model="slow",le="0.001"} 0`: "慢样本不在最小桶",
		`gateway_ttft_seconds_bucket{provider="p",model="slow",le="10"} 0`:    "11s 超 10s 上界",
		`gateway_ttft_seconds_bucket{provider="p",model="slow",le="+Inf"} 1`:  "11s 落 +Inf",
	}
	for line, name := range want {
		if !strings.Contains(out, line) {
			t.Fatalf("缺 %s（期望 %q）：\n%s", name, line, out)
		}
	}
}

// TestPromTTFTEmptyOmitsBlock 没有样本时整块不渲染（与 cancel 直方图同约定）。
func TestPromTTFTEmptyOmitsBlock(t *testing.T) {
	m := NewMetrics()
	var b strings.Builder
	m.WritePrometheus(&b)
	if strings.Contains(b.String(), "gateway_ttft_seconds") {
		t.Fatalf("零样本却渲染了 TTFT 块：\n%s", b.String())
	}
}

// TestPromNonStreamDurationHistogram 钉住非流式端到端耗时的渲染：独立计数 ⇒ 累计桶、
// 毫秒入秒出、标签 provider/model，且**与 TTFT 互不串块**（分开命名、不混算）。
// 样本 1500ms / 300ms / 90000ms ⇒ le=0.5→1、le=2.5→2、le=60→2、+Inf→3、sum=91.8s、count=3。
// 错误实现对照：①独立计数当累计 ⇒ le=2.5 行是 1 ⇒ 红；②忘除 1000 ⇒ sum=91800 ⇒ 红；
// ③把样本同时记进 ttft ⇒ 本用例的「不该出现 gateway_ttft_seconds」断言红。
func TestPromNonStreamDurationHistogram(t *testing.T) {
	m := NewMetrics()
	m.ObserveNonStreamDuration("openai", "gpt-alias", 1500)
	m.ObserveNonStreamDuration("openai", "gpt-alias", 300)
	m.ObserveNonStreamDuration("openai", "gpt-alias", 90000)
	var b strings.Builder
	m.WritePrometheus(&b)
	out := b.String()
	want := map[string]string{
		"# TYPE gateway_nonstream_duration_seconds histogram":                                        "TYPE 行",
		`gateway_nonstream_duration_seconds_bucket{provider="openai",model="gpt-alias",le="0.5"} 1`:  "le=0.5 累计",
		`gateway_nonstream_duration_seconds_bucket{provider="openai",model="gpt-alias",le="2.5"} 2`:  "le=2.5 累计（1500ms）",
		`gateway_nonstream_duration_seconds_bucket{provider="openai",model="gpt-alias",le="60"} 2`:   "le=60 累计（90s 落 +Inf）",
		`gateway_nonstream_duration_seconds_bucket{provider="openai",model="gpt-alias",le="+Inf"} 3`: "+Inf 累计",
		`gateway_nonstream_duration_seconds_sum{provider="openai",model="gpt-alias"} 91.8`:           "sum 换算成秒",
		`gateway_nonstream_duration_seconds_count{provider="openai",model="gpt-alias"} 3`:            "count",
	}
	for line, name := range want {
		if !strings.Contains(out, line) {
			t.Fatalf("缺 %s（期望 %q）：\n%s", name, line, out)
		}
	}
	if strings.Contains(out, "gateway_ttft_seconds") {
		t.Fatalf("只记了总时长却渲染出 TTFT 块（两个指标混算了）：\n%s", out)
	}
}

// TestPromNonStreamDurationBucketBounds 钉住分桶边界逐字换算自 OTel 对
// gen_ai.server.request.duration 推荐的 ExplicitBucketBoundaries（秒 ×1000）：
// 5ms ⇒ 落最小桶 le=0.01；90s ⇒ 超 60s 上界 ⇒ 只进 +Inf。
// 错误实现对照：沿用 TTFT 的 ttftBoundsMs（上界 10s）⇒ le=60 行为 0 ⇒ 红。
func TestPromNonStreamDurationBucketBounds(t *testing.T) {
	m := NewMetrics()
	m.ObserveNonStreamDuration("p", "fast", 5)
	m.ObserveNonStreamDuration("p", "slow", 90000)
	var b strings.Builder
	m.WritePrometheus(&b)
	out := b.String()
	want := map[string]string{
		`gateway_nonstream_duration_seconds_bucket{provider="p",model="fast",le="0.01"} 1`: "5ms 落最小桶",
		`gateway_nonstream_duration_seconds_bucket{provider="p",model="slow",le="0.01"} 0`: "慢样本不在最小桶",
		`gateway_nonstream_duration_seconds_bucket{provider="p",model="slow",le="60"} 0`:   "90s 超 60s 上界",
		`gateway_nonstream_duration_seconds_bucket{provider="p",model="slow",le="+Inf"} 1`: "90s 落 +Inf",
	}
	for line, name := range want {
		if !strings.Contains(out, line) {
			t.Fatalf("缺 %s（期望 %q）：\n%s", name, line, out)
		}
	}
}

// TestPromLabelEscaping label 值转义（\ 、" 、换行）——错误实现对照：不转义 ⇒ 断言红。
func TestPromLabelEscaping(t *testing.T) {
	m := NewMetrics()
	m.ObserveCancel(`a"b\c` + "\n" + "d")
	var b strings.Builder
	m.WritePrometheus(&b)
	out := b.String()
	if !strings.Contains(out, `gateway_cancelled_total{reason="a\"b\\c\nd"} 1`) {
		t.Fatalf("label 值未按规范转义：\n%s", out)
	}
}

// TestPromTokensAndUsageRate tokens counter 与 usage_missing_rate gauge。
func TestPromTokensAndUsageRate(t *testing.T) {
	m := NewMetrics()
	m.ObserveTokens("input", 100)
	m.ObserveTokens("output", 30)
	m.ObserveUsage(true)
	m.ObserveUsage(false)
	var b strings.Builder
	m.WritePrometheus(&b)
	out := b.String()
	for _, want := range []string{
		`gateway_tokens_total{direction="input"} 100`,
		`gateway_tokens_total{direction="output"} 30`,
		"# TYPE gateway_usage_missing_rate gauge",
		"gateway_usage_missing_rate 0.5",
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("渲染缺 %q：\n%s", want, out)
		}
	}
}

// TestPromLineFormat 末行以 \n 收尾、无空指标时 usage gauge 也恒输出（Prometheus 文本格式口径）。
func TestPromLineFormat(t *testing.T) {
	m := NewMetrics()
	var b strings.Builder
	m.WritePrometheus(&b)
	out := b.String()
	if out == "" || !strings.HasSuffix(out, "\n") {
		t.Fatalf("输出应非空且以 \\n 收尾：%q", out)
	}
	if !strings.Contains(out, "gateway_usage_missing_rate 0") {
		t.Fatalf("空指标集也应输出 usage gauge：\n%s", out)
	}
}
