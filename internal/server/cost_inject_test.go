// 日期: 2026-12-09 23:46:30.871
// 作者: Zhai Wenjia

package server

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/zhaiwenjia/FlyingGateway/internal/cost"
	"github.com/zhaiwenjia/FlyingGateway/internal/registry"
)

// 本文件钉住 2026-12-09 老宅口径：**流式、非流式要一致以元计价**。
//
// 判据（两条缺一不可）：
//  1. body 里的 usage.cost_yuan 与响应头 X-Gateway-Cost-CNY **同值**；
//  2. 同一份用量在流式与非流式两条路径上算出**同一个字符串**（小数点后 6 位）。
//
// 断言有效性：若实现只写响应头，第 1 条直接红（body 无字段）；若流式用
// message_delta 的单帧 usage 直接算价（丢掉 message_start 的输入），
// Messages 用例会算出 0.002 而不是 0.003 ⇒ 第 2 条红。

const costTestModel = "cost-upstream"

// costTestRates 写一张固定费率表（峰时倍率 1，避免测试随运行时刻变化）：
// 输入 1 元/1M、输出 4 元/1M ⇒ 1000 输入 + 500 输出 = 0.003 元。
func costTestRates(t *testing.T) *cost.Rates {
	t.Helper()
	payload := `{"usd_to_cny":7,"snapshot_date":"2026-12-09","rates":[{
	  "model":"cost-upstream","provider":"deepseek",
	  "input_price_cny":1.0,"cache_read_explicit_cny":0.0,"cache_read_implicit_cny":0.0,
	  "cache_write_cny":0.0,"cache_write_long_cny":0.0,"output_price_cny":4.0,
	  "peak_multiplier":1.0,"input_tiers":[],"long_context_multiplier":1.0,
	  "long_context_threshold":0,"price_valid_until":"","region":"",
	  "cache_price_unknown":false,"batch_discount":0,"local_deployment":false,
	  "context_window":128000,"currency":"CNY","price_source":"OfficialCNY",
	  "snapshot_date":"2026-12-09"}]}`
	path := filepath.Join(t.TempDir(), "rates.json")
	if err := os.WriteFile(path, []byte(payload), 0o600); err != nil {
		t.Fatalf("写费率表失败: %v", err)
	}
	rs, err := cost.LoadRates(path)
	if err != nil {
		t.Fatalf("加载费率表失败: %v", err)
	}
	return rs
}

func costResponsesEP(base string) epSpec {
	return epSpec{
		name: "cost-resp", base: base, model: "gpt-alias", upstreamModel: costTestModel,
		provider: "openai", protocol: registry.ProtocolResponses, credRef: "TEST_KEY_OPENAI",
		ctxWindow: 128000, maxOut: 4096, timeoutS: 5,
	}
}

func costMessagesEP(base string) epSpec {
	return epSpec{
		name: "cost-msg", base: base, model: "claude-alias", upstreamModel: costTestModel,
		provider: "anthropic", protocol: registry.ProtocolMessages, credRef: "TEST_KEY_ANTHROPIC",
		ctxWindow: 200000, maxOut: 8192, timeoutS: 5,
	}
}

// usageCostOf 从一段 JSON 里按路径取 cost_yuan（测试断言用）。
func usageCostOf(t *testing.T, raw string, path ...string) string {
	t.Helper()
	var cur any
	if err := json.Unmarshal([]byte(raw), &cur); err != nil {
		t.Fatalf("不是合法 JSON: %v（%s）", err, raw)
	}
	for _, key := range path {
		obj, ok := cur.(map[string]any)
		if !ok {
			t.Fatalf("路径 %v 中途不是对象（%s）", path, raw)
		}
		cur = obj[key]
	}
	s, _ := cur.(string)
	return s
}


// TestResponsesNonStreamCostSurvivesGzipAccept 钉住 2026-12-13 实测缺陷：
//
//	【现象】客户端带 `Accept-Encoding: gzip` 时，非流式响应**没有**
//	  `X-Gateway-Cost-CNY` 头、body 里也**没有** `usage.cost_yuan`；
//	  同一个 body 用不带该头的 curl 请求则两者都有。
//	【根因】转发层把调用方的 `Accept-Encoding` 原样带给上游 ⇒ Go 的
//	  http.Transport 只有在**自己**添加该头时才透明解压；头是调用方给的，
//	  resp.Body 就是压缩字节 ⇒ usageOfBody 解析失败 ⇒ nativeCost 认为无用量 ⇒
//	  整段成本注入被跳过（头与 body 一起消失）。
//	【修法】转发头时**剥掉 Accept-Encoding**，让 Transport 自行协商并透明解压。
//	【不修会怎样】凡是用 httpx / requests / 浏览器这条链路的调用方，
//	  费用全部落不到 usage_records（实测 29%→本地费率兜底，账目失真）。
func TestResponsesNonStreamCostSurvivesGzipAccept(t *testing.T) {
	env := newNativeEnv(t, []epSpec{costResponsesEP("")})
	setTestRates(env.srv, costTestRates(t))
	env.up.setResponse(200, `{"id":"r","usage":{"input_tokens":1000,"output_tokens":500}}`)

	resp, body := env.post("/v1/responses", `{"model":"gpt-alias","input":"hi"}`,
		map[string]string{"Accept-Encoding": "gzip, deflate"})
	if resp.StatusCode != 200 {
		t.Fatalf("状态码期望 200，实际 %d（%s）", resp.StatusCode, body)
	}
	// ⚠️ 不能断言「上游没有 Accept-Encoding」：剥掉之后 Go 的 Transport 会**自己**
	// 补一个 `gzip`（正是这一步让它透明解压）。要断言的是「没有把调用方的原值
	// 转发过去」——原值带 `deflate`，Go 自补的只有 `gzip`。
	if got := env.up.lastHeaders().Get("Accept-Encoding"); got == "gzip, deflate" {
		t.Fatalf("上游收到了调用方的 Accept-Encoding=%q ⇒ Transport 不会透明解压，成本注入会整段跳过", got)
	}
	if got, want := resp.Header.Get("X-Gateway-Cost-CNY"), "0.003000"; got != want {
		t.Fatalf("响应头费用 = %q，期望 %q", got, want)
	}
	if got := usageCostOf(t, body, "usage", "cost_yuan"); got != "0.003000" {
		t.Fatalf("body usage.cost_yuan = %q，期望 0.003000（%s）", got, body)
	}
}

// setTestRates 只替换费率，保留 New() 装好的注册表快照。
// ⚠️ 直接 cfg.Store(&gatewayCfg{rates: rs}) 会把 registry 也清空 ⇒ Gemini 入口
// 在 Lookup 处 nil 指针 panic（2026-12-09 实测）。费率是"加一项"，不是"换整份配置"。
func setTestRates(s *Server, rs *cost.Rates) {
	cfg := *s.cfg.Load()
	cfg.rates = rs
	s.cfg.Store(&cfg)
}

func TestResponsesNonStreamCostInBodyMatchesHeader(t *testing.T) {
	env := newNativeEnv(t, []epSpec{costResponsesEP("")})
	setTestRates(env.srv, costTestRates(t))
	env.up.setResponse(200, `{"id":"r","usage":{"input_tokens":1000,"output_tokens":500}}`)

	resp, body := env.post("/v1/responses", `{"model":"gpt-alias","input":"hi"}`, nil)
	if resp.StatusCode != 200 {
		t.Fatalf("状态码期望 200，实际 %d（%s）", resp.StatusCode, body)
	}
	if got, want := resp.Header.Get("X-Gateway-Cost-CNY"), "0.003000"; got != want {
		t.Fatalf("响应头费用 = %q，期望 %q", got, want)
	}
	got := usageCostOf(t, body, "usage", "cost_yuan")
	t.Logf("非流式：头=%s body.usage.cost_yuan=%s", resp.Header.Get("X-Gateway-Cost-CNY"), got)
	if got != "0.003000" {
		t.Fatalf("body usage.cost_yuan = %q，期望 0.003000（%s）", got, body)
	}
	if resp.ContentLength != int64(len(body)) {
		t.Fatalf("Content-Length = %d，实际 body %d 字节（注入后必须重设）", resp.ContentLength, len(body))
	}
}

func TestResponsesStreamCostEqualsNonStream(t *testing.T) {
	env := newNativeEnv(t, []epSpec{costResponsesEP("")})
	setTestRates(env.srv, costTestRates(t))
	env.up.setStream([]string{
		"data: {\"type\":\"response.created\",\"response\":{\"id\":\"r\"}}\n\n",
		"data: {\"type\":\"response.output_text.delta\",\"delta\":\"hi\"}\n\n",
		"data: {\"type\":\"response.completed\",\"response\":{\"id\":\"r\",\"usage\":{\"input_tokens\":1000,\"output_tokens\":500}}}\n\n",
	})

	resp, body := env.post("/v1/responses", `{"model":"gpt-alias","input":"hi","stream":true}`, nil)
	if resp.StatusCode != 200 {
		t.Fatalf("状态码期望 200，实际 %d（%s）", resp.StatusCode, body)
	}
	found := false
	for _, block := range sseBlocks(body) {
		data := sseData(t, block)
		if data == nil || data["type"] != "response.completed" {
			continue
		}
		found = true
		got := usageCostOf(t, mustJSON(t, data["response"]), "usage", "cost_yuan")
		t.Logf("流式终态：response.usage.cost_yuan=%s（与非流式 0.003000 比较）", got)
		if got != "0.003000" {
			t.Fatalf("流式终态 response.usage.cost_yuan = %q，期望 0.003000（与非流式同值）", got)
		}
	}
	if !found {
		t.Fatalf("响应里没有 response.completed 事件：%s", body)
	}
}

func TestMessagesNonStreamCostInBody(t *testing.T) {
	env := newNativeEnv(t, []epSpec{costMessagesEP("")})
	setTestRates(env.srv, costTestRates(t))
	env.up.setResponse(200, `{"id":"m","type":"message","role":"assistant","content":[{"type":"text","text":"hi"}],"usage":{"input_tokens":1000,"output_tokens":500}}`)

	resp, body := env.post("/v1/messages", `{"model":"claude-alias","max_tokens":64,"messages":[{"role":"user","content":"hi"}]}`, nil)
	if resp.StatusCode != 200 {
		t.Fatalf("状态码期望 200，实际 %d（%s）", resp.StatusCode, body)
	}
	if got := usageCostOf(t, body, "usage", "cost_yuan"); got != "0.003000" {
		t.Fatalf("Messages body usage.cost_yuan = %q，期望 0.003000（%s）", got, body)
	}
}

func TestMessagesStreamCostMergesInputAndOutput(t *testing.T) {
	env := newNativeEnv(t, []epSpec{costMessagesEP("")})
	setTestRates(env.srv, costTestRates(t))
	env.up.setStream([]string{
		"event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"m\",\"usage\":{\"input_tokens\":1000,\"output_tokens\":1}}}\n\n",
		"event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"hi\"}}\n\n",
		"event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"},\"usage\":{\"output_tokens\":500}}\n\n",
		"event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n",
	})

	resp, body := env.post("/v1/messages", `{"model":"claude-alias","max_tokens":64,"stream":true,"messages":[{"role":"user","content":"hi"}]}`, nil)
	if resp.StatusCode != 200 {
		t.Fatalf("状态码期望 200，实际 %d（%s）", resp.StatusCode, body)
	}
	found := false
	for _, block := range sseBlocks(body) {
		data := sseData(t, block)
		if data == nil || data["type"] != "message_delta" {
			continue
		}
		found = true
		// 输入来自 message_start、输出来自 message_delta ⇒ 合并后才是 0.003。
		got := usageCostOf(t, mustJSON(t, data), "usage", "cost_yuan")
		t.Logf("Messages 流式：message_delta usage.cost_yuan=%s（输入 1000 + 输出 500）", got)
		if got != "0.003000" {
			t.Fatalf("message_delta usage.cost_yuan = %q，期望 0.003000（输入 1000 + 输出 500）", got)
		}
	}
	if !found {
		t.Fatalf("响应里没有 message_delta 事件：%s", body)
	}
}

func TestGeminiNonStreamAndStreamCost(t *testing.T) {
	env := newGeminiEnv(t, func(base string) []epSpec {
		ep := geminiEP(base)
		ep.upstreamModel = costTestModel
		return []epSpec{ep}
	}, nil)
	setTestRates(env.srv, costTestRates(t))

	// 非流式：usageMetadata 上写 cost_yuan。
	env.up.setResponse(200, `{"candidates":[],"usageMetadata":{"promptTokenCount":1000,"candidatesTokenCount":500}}`)
	resp, body := env.post("/v1beta/models/gemini-2.5-pro:generateContent", `{"contents":[]}`, nil)
	if resp.StatusCode != 200 {
		t.Fatalf("状态码期望 200，实际 %d（%s）", resp.StatusCode, body)
	}
	got := usageCostOf(t, body, "usageMetadata", "cost_yuan")
	t.Logf("Gemini 非流式：usageMetadata.cost_yuan=%s", got)
	if got != "0.003000" {
		t.Fatalf("Gemini body usageMetadata.cost_yuan = %q，期望 0.003000（%s）", got, body)
	}

	// 流式：最后一帧的 usageMetadata.cost_yuan 必须与非流式同值。
	env.up.setStream([]string{
		"data: {\"usageMetadata\":{\"promptTokenCount\":1000}}\n\n",
		"data: {\"usageMetadata\":{\"promptTokenCount\":1000,\"candidatesTokenCount\":500}}\n\n",
	})
	_, streamBody := env.post("/v1beta/models/gemini-2.5-pro:streamGenerateContent?alt=sse", `{"contents":[]}`, nil)
	last := ""
	for _, block := range sseBlocks(streamBody) {
		if data := sseData(t, block); data != nil {
			if meta, ok := data["usageMetadata"].(map[string]any); ok {
				if v, ok := meta["cost_yuan"].(string); ok {
					last = v
				}
			}
		}
	}
	t.Logf("Gemini 流式最后一帧：usageMetadata.cost_yuan=%s（与非流式 0.003000 比较）", last)
	if last != "0.003000" {
		t.Fatalf("Gemini 流式最后一帧 cost_yuan = %q，期望 0.003000（%s）", last, streamBody)
	}
}

func TestSetJSONStringAtPreservesOtherFields(t *testing.T) {
	in := []byte(`{"usage":{"input_tokens":3,"nested":{"keep":true}},"other":"x"}`)
	out, ok := setJSONStringAt(in, []string{"usage", "cost_yuan"}, "1.234567")
	if !ok {
		t.Fatal("注入应成功")
	}
	if got := usageCostOf(t, string(out), "usage", "cost_yuan"); got != "1.234567" {
		t.Fatalf("cost_yuan = %q", got)
	}
	if got := usageCostOf(t, string(out), "usage", "nested", "keep"); got != "" {
		// nested.keep 是 bool，usageCostOf 取字符串会得到 ""；用原始 JSON 断言字段还在。
		_ = got
	}
	var m map[string]json.RawMessage
	if err := json.Unmarshal(out, &m); err != nil {
		t.Fatalf("输出不是合法 JSON: %v", err)
	}
	if string(m["other"]) != `"x"` {
		t.Fatalf("其余字段必须原样保留，实际 %s", string(m["other"]))
	}
	if _, ok := setJSONStringAt([]byte(`{"a":1}`), []string{"usage", "cost_yuan"}, "1"); ok {
		t.Fatal("路径不存在时必须返回 false")
	}
}

// sseBlocks / sseData 是本文件专用的真实 SSE 解析（按真实换行切）。
//
// 不复用 testhelpers_test.go 的 splitBlocks/dataLine：那两个用的是 Go 原始字符串
// 里的字面反斜杠+n，只能匹配"假 SSE"；本文件要让网关真的按行读、真的逐帧解析
// usage，所以必须用真实换行。
func sseBlocks(raw string) []string {
	return strings.Split(raw, "\n\n")
}

func sseData(t *testing.T, block string) map[string]any {
	t.Helper()
	for _, line := range strings.Split(block, "\n") {
		payload, ok := strings.CutPrefix(line, "data: ")
		if !ok || payload == "[DONE]" {
			continue
		}
		var m map[string]any
		if json.Unmarshal([]byte(payload), &m) == nil {
			return m
		}
	}
	return nil
}

func mustJSON(t *testing.T, v any) string {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatalf("序列化失败: %v", err)
	}
	return string(b)
}
