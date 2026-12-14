// 日期: 2026-12-09 18:30:12.004
// 作者: Zhai Wenjia

package server

import (
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/zhaiwenjia/FlyingGateway/internal/registry"
	"github.com/zhaiwenjia/FlyingGateway/internal/telemetry"
)

// 本文件按 TDD 先写：验收口径见 progress/2026-12-09.md 的【验收标准】第 1-6 条。
// ⚠️ 判别力所在是「未被 IR 建模的自定义字段必须原样到上游」——旧翻译管线会把它丢掉/拒绝，
// 所以这条断言在接线前必然是红的（或旧管线 400），接线后才可能转绿。

// responsesEP 是 Responses 协议端点（别名与上游模型刻意不同）。
func responsesEP(base string) epSpec {
	return epSpec{
		name: "openai-prod", base: base, model: "gpt-alias", upstreamModel: "gpt-upstream",
		provider: "openai", protocol: registry.ProtocolResponses, credRef: "TEST_KEY_OPENAI",
		ctxWindow: 128000, maxOut: 4096, priority: 0, timeoutS: 5,
	}
}

// messagesEP 是 Messages 协议端点。
func messagesEP(base string) epSpec {
	return epSpec{
		name: "anthropic-prod", base: base, model: "claude-alias", upstreamModel: "claude-upstream",
		provider: "anthropic", protocol: registry.ProtocolMessages, credRef: "TEST_KEY_ANTHROPIC",
		ctxWindow: 200000, maxOut: 8192, priority: 0, timeoutS: 5,
	}
}

// nativeEnv 是原生入口的测试环境（真实 TCP 监听 + 真实 HTTP 假上游）。
// export / metrics 暴露观测出口，供 TTFT 等用例断言 span 属性与指标。
type nativeEnv struct {
	t       *testing.T
	up      *geminiFakeUpstream
	srv     *Server
	http    *httptest.Server
	export  *telemetry.InMemoryExporter
	metrics *telemetry.Metrics
}

func newNativeEnv(t *testing.T, eps []epSpec) *nativeEnv {
	t.Helper()
	t.Setenv("TEST_KEY_OPENAI", "openai-supplier-key")
	t.Setenv("TEST_KEY_ANTHROPIC", "anthropic-supplier-key")
	up := &geminiFakeUpstream{body: "{\"id\":\"resp-1\",\"usage\":{\"input_tokens\":11,\"output_tokens\":7}}"}
	upSrv := httptest.NewServer(up)
	t.Cleanup(upSrv.Close)
	for i := range eps {
		eps[i].base = upSrv.URL
	}
	reg := writeRegistry(t, eps, nil)
	exp := &telemetry.InMemoryExporter{}
	met := telemetry.NewMetrics()
	srv, err := New(Options{
		Registry: reg, Tracer: telemetry.NewTracer(exp),
		Metrics: met, AllowLoopbackEgress: true, AllowAnonymous: true, // 测试脚手架显式开放模式（2026-12-10 起生产默认强制鉴权）。
		Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	if err != nil {
		t.Fatalf("server.New 失败: %v", err)
	}
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)
	return &nativeEnv{t: t, up: up, srv: srv, http: ts, export: exp, metrics: met}
}

func (e *nativeEnv) post(path, body string, hdr map[string]string) (*http.Response, string) {
	e.t.Helper()
	req, err := http.NewRequest(http.MethodPost, e.http.URL+path, strings.NewReader(body))
	if err != nil {
		e.t.Fatalf("构造请求失败: %v", err)
	}
	req.Header.Set("Content-Type", "application/json")
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	resp, err := e.http.Client().Do(req)
	if err != nil {
		e.t.Fatalf("请求失败: %v", err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp, string(b)
}

// ---- TTFT（首帧转发耗时，gateway.ttft / gateway.ttft_ms）----

// TestNativeStreamRecordsTTFT 钉住两个原生入口（/v1/responses 与 /v1/messages）的
// TTFT 采集：流式请求第一帧**成功转发给客户端**后必须各记一条样本 ——
// span 带 gateway.ttft_ms、指标 gateway_ttft_seconds_count = 1。
//
// 判别力（恒假侧）：实现漏打点（或打点没汇进 finishNative 这个唯一收口点）
// ⇒ count = 0、span 缺属性 ⇒ 本用例红。
func TestNativeStreamRecordsTTFT(t *testing.T) {
	cases := []struct {
		name     string
		ep       epSpec
		path     string
		body     string
		provider string
		model    string // 客户端别名：与 gateway_requests_total 的 model 标签同源
		stream   []string
	}{
		{
			name: "responses", ep: responsesEP(""), path: "/v1/responses",
			body:     `{"model":"gpt-alias","input":"hi","stream":true}`,
			provider: "openai", model: "gpt-alias",
			stream: []string{
				"data: {\"type\":\"response.output_text.delta\",\"delta\":\"hi\"}\n\n",
				"data: {\"type\":\"response.completed\",\"response\":{\"id\":\"r\",\"usage\":{\"input_tokens\":1,\"output_tokens\":1}}}\n\n",
			},
		},
		{
			name: "messages", ep: messagesEP(""), path: "/v1/messages",
			body:     `{"model":"claude-alias","max_tokens":64,"stream":true,"messages":[{"role":"user","content":"hi"}]}`,
			provider: "anthropic", model: "claude-alias",
			stream: []string{
				"event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"m\",\"usage\":{\"input_tokens\":1,\"output_tokens\":1}}}\n\n",
				"event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n",
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			env := newNativeEnv(t, []epSpec{tc.ep})
			env.up.setStream(tc.stream)

			resp, body := env.post(tc.path, tc.body, nil)
			if resp.StatusCode != http.StatusOK {
				t.Fatalf("状态码期望 200，实际 %d（%s）", resp.StatusCode, body)
			}
			if got := env.metrics.TTFTCount(tc.provider, tc.model); got != 1 {
				t.Fatalf("gateway.ttft 样本数 = %d，期望 1（provider=%s model=%s）", got, tc.provider, tc.model)
			}
			// 两个指标分开、不混算：流式请求不得进非流式总时长直方图。
			if got := env.metrics.NonStreamDurationCount(tc.provider, tc.model); got != 0 {
				t.Fatalf("流式请求混进了非流式总时长直方图（%d 条），期望 0", got)
			}
			var b strings.Builder
			env.metrics.WritePrometheus(&b)
			want := "gateway_ttft_seconds_count{provider=\"" + tc.provider + "\",model=\"" + tc.model + "\"} 1"
			if !strings.Contains(b.String(), want) {
				t.Fatalf("/metrics 缺 %q：\n%s", want, b.String())
			}
			spans := env.export.Spans()
			if len(spans) == 0 {
				t.Fatal("没有导出 span")
			}
			v, ok := spans[len(spans)-1].Attributes[telemetry.AttrGatewayTTFTMs]
			if !ok {
				t.Fatalf("span 缺 gateway.ttft_ms：%v", spans[len(spans)-1].Attributes)
			}
			if ms, ok := v.(float64); !ok || ms < 0 {
				t.Fatalf("gateway.ttft_ms = %v，期望 >= 0 的毫秒值", v)
			}
		})
	}
}

// TestNativeNonStreamDuration 钉住非流式端到端耗时采集：一次性 JSON 响应必须记
// 一条 gateway.nonstream_duration 样本（且不产生 TTFT 样本）。
// 判别力（恒假侧）：实现漏记 ⇒ count = 0 ⇒ 红。
// 反向（恒真侧）：入口即拒的请求（未知模型 404）没走到执行收口 ⇒ 两个指标都必须是 0，
// 若把「任何响应」都记进总时长 ⇒ 这里红。
func TestNativeNonStreamDuration(t *testing.T) {
	env := newNativeEnv(t, []epSpec{responsesEP("")})
	resp, body := env.post("/v1/responses", `{"model":"gpt-alias","input":"hi"}`, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("状态码期望 200，实际 %d（%s）", resp.StatusCode, body)
	}
	if got := env.metrics.NonStreamDurationCount("openai", "gpt-alias"); got != 1 {
		t.Fatalf("gateway.nonstream_duration 样本数 = %d，期望 1", got)
	}
	if got := env.metrics.TTFTCount("openai", "gpt-alias"); got != 0 {
		t.Fatalf("非流式请求混进了 TTFT 直方图（%d 条），期望 0", got)
	}
	var b strings.Builder
	env.metrics.WritePrometheus(&b)
	want := `gateway_nonstream_duration_seconds_count{provider="openai",model="gpt-alias"} 1`
	if !strings.Contains(b.String(), want) {
		t.Fatalf("/metrics 缺 %q：\n%s", want, b.String())
	}

	// 未走到执行收口的请求（入口即拒）不产生任何样本。
	resp2, body2 := env.post("/v1/responses", `{"model":"no-such-alias","input":"hi"}`, nil)
	if resp2.StatusCode != http.StatusNotFound {
		t.Fatalf("未知模型状态码期望 404，实际 %d（%s）", resp2.StatusCode, body2)
	}
	if got := env.metrics.NonStreamDurationCount("openai", "gpt-alias"); got != 1 {
		t.Fatalf("404 请求污染了总时长样本（现在 %d 条，期望仍是 1）", got)
	}
}

// TestNativeStreamFlagUpstreamErrorCountsAsNonStream 钉住归类口径：**按响应形态、
// 不按请求体 stream 标志** —— stream=true 但上游直接回 500，网关写出的是一次性 JSON
// 错误响应（没进 copyNativeStream）⇒ 记进非流式总时长、不记 TTFT。
// 判别力：若改按请求体标志归类（这类请求漏记）⇒ count = 0 ⇒ 本用例红。
func TestNativeStreamFlagUpstreamErrorCountsAsNonStream(t *testing.T) {
	env := newNativeEnv(t, []epSpec{responsesEP("")})
	env.up.setResponse(500, `{"error":{"message":"boom"}}`)
	resp, body := env.post("/v1/responses", `{"model":"gpt-alias","input":"hi","stream":true}`, nil)
	if resp.StatusCode != http.StatusInternalServerError {
		t.Fatalf("状态码期望 500，实际 %d（%s）", resp.StatusCode, body)
	}
	if got := env.metrics.NonStreamDurationCount("openai", "gpt-alias"); got != 1 {
		t.Fatalf("stream=true + 上游 500 的非流式响应样本数 = %d，期望 1", got)
	}
	if got := env.metrics.TTFTCount("openai", "gpt-alias"); got != 0 {
		t.Fatalf("没进流式转发路径却记了 TTFT（%d 条），期望 0", got)
	}
}

// TestNativeNonStreamNoTTFT（恒真侧对照）：非流式请求**不得**产生 TTFT 样本 ——
// 没有 token 流，任何「无条件打点」或「拿总时长冒充 TTFT」的实现都会让 count = 1
// ⇒ 本用例红。它与 TestNativeStreamRecordsTTFT 成对，构成第 22 条要的两个样本。
func TestNativeNonStreamNoTTFT(t *testing.T) {
	env := newNativeEnv(t, []epSpec{responsesEP("")})
	resp, body := env.post("/v1/responses", `{"model":"gpt-alias","input":"hi"}`, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("状态码期望 200，实际 %d（%s）", resp.StatusCode, body)
	}
	if got := env.metrics.TTFTCount("openai", "gpt-alias"); got != 0 {
		t.Fatalf("非流式请求产生 %d 条 TTFT 样本，期望 0", got)
	}
	spans := env.export.Spans()
	if len(spans) == 0 {
		t.Fatal("没有导出 span")
	}
	if v, ok := spans[len(spans)-1].Attributes[telemetry.AttrGatewayTTFTMs]; ok {
		t.Fatalf("非流式 span 不该有 gateway.ttft_ms，实际 %v", v)
	}
}

// TestNativeResponsesPassthrough 验收 1-3：路径、model 改写、自定义字段保真、响应逐字。
func TestNativeResponsesPassthrough(t *testing.T) {
	env := newNativeEnv(t, []epSpec{responsesEP("")})
	reqBody := "{\"model\":\"gpt-alias\",\"input\":[{\"role\":\"user\",\"content\":\"hi\"}]," +
		"\"temperature\":0.3,\"x_custom\":{\"keep\":[1,2,3]}}"
	resp, got := env.post("/v1/responses", reqBody, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("状态码期望 200，实际 %d（body=%s）", resp.StatusCode, got)
	}
	if want := "/responses"; env.up.lastPath() != want {
		t.Errorf("上游路径期望 %q，实际 %q", want, env.up.lastPath())
	}
	var upstream map[string]json.RawMessage
	if err := json.Unmarshal(env.up.lastBody(), &upstream); err != nil {
		t.Fatalf("上游请求体不是 JSON: %v（%s）", err, string(env.up.lastBody()))
	}
	var model string
	_ = json.Unmarshal(upstream["model"], &model)
	if model != "gpt-upstream" {
		t.Errorf("上游 model 期望 gpt-upstream（别名被改写），实际 %q", model)
	}
	if string(upstream["x_custom"]) == "" {
		t.Errorf("未被 IR 建模的自定义字段必须原样透传，实际丢失（上游体=%s）", string(env.up.lastBody()))
	}
	if got != env.up.body {
		t.Errorf("响应体应逐字透传：期望 %s，实际 %s", env.up.body, got)
	}
	if ep := resp.Header.Get("X-Gateway-Endpoint"); ep != "openai-prod" {
		t.Errorf("X-Gateway-Endpoint 期望 openai-prod，实际 %q", ep)
	}
}

// TestNativeMessagesPassthrough 验收 1、2、4：路径、model 改写、x-api-key 注入、入站凭据不出网。
func TestNativeMessagesPassthrough(t *testing.T) {
	env := newNativeEnv(t, []epSpec{messagesEP("")})
	reqBody := "{\"model\":\"claude-alias\",\"max_tokens\":64," +
		"\"messages\":[{\"role\":\"user\",\"content\":\"hi\"}]}"
	_, got := env.post("/v1/messages", reqBody, map[string]string{
		"Authorization": "Bearer caller-key-must-not-leak",
	})
	if want := "/messages"; env.up.lastPath() != want {
		t.Errorf("上游路径期望 %q，实际 %q", want, env.up.lastPath())
	}
	var upstream map[string]json.RawMessage
	if err := json.Unmarshal(env.up.lastBody(), &upstream); err != nil {
		t.Fatalf("上游请求体不是 JSON: %v", err)
	}
	var model string
	_ = json.Unmarshal(upstream["model"], &model)
	if model != "claude-upstream" {
		t.Errorf("上游 model 期望 claude-upstream，实际 %q", model)
	}
	h := env.up.lastHeaders()
	if v := h.Get("X-Api-Key"); v != "anthropic-supplier-key" {
		t.Errorf("Messages 上游鉴权头 x-api-key 期望供应商 key，实际 %q", v)
	}
	if v := h.Get("Authorization"); v != "" {
		t.Errorf("入站 Authorization 不得出网，实际 %q", v)
	}
	_ = got
}

// TestNativeProtocolMismatch 验收 5：协议错配 ⇒ 400 且不打上游。
func TestNativeProtocolMismatch(t *testing.T) {
	env := newNativeEnv(t, []epSpec{responsesEP("")})
	resp, body := env.post("/v1/messages", "{\"model\":\"gpt-alias\",\"max_tokens\":8,\"messages\":[]}", nil)
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("状态码期望 400，实际 %d（body=%s）", resp.StatusCode, body)
	}
	if env.up.lastPath() != "" {
		t.Errorf("协议错配不得发起上游请求，实际打到 %q", env.up.lastPath())
	}
}

// TestNativeUnknownModel 验收 6：未知模型 ⇒ 404 且不打上游。
func TestNativeUnknownModel(t *testing.T) {
	env := newNativeEnv(t, []epSpec{responsesEP("")})
	resp, body := env.post("/v1/responses", "{\"model\":\"no-such\",\"input\":[]}", nil)
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("状态码期望 404，实际 %d（body=%s）", resp.StatusCode, body)
	}
	if env.up.lastPath() != "" {
		t.Errorf("未知模型不得发起上游请求，实际打到 %q", env.up.lastPath())
	}
}

// TestRewriteModelKeepsOtherFields 钉住「只改 model」：其余字段值逐字保留。
func TestRewriteModelKeepsOtherFields(t *testing.T) {
	in := "{\"model\":\"alias\",\"max_output_tokens\":123,\"x_custom\":{\"keep\":[1,2,3]}}"
	out, err := rewriteModel([]byte(in), "upstream-1")
	if err != nil {
		t.Fatalf("rewriteModel 失败: %v", err)
	}
	var top map[string]json.RawMessage
	if err := json.Unmarshal(out, &top); err != nil {
		t.Fatalf("输出不是 JSON: %v", err)
	}
	if string(top["model"]) != "\"upstream-1\"" {
		t.Errorf("model 未改写：%s", string(top["model"]))
	}
	if string(top["max_output_tokens"]) != "123" {
		t.Errorf("max_output_tokens 应逐字保留，实际 %s", string(top["max_output_tokens"]))
	}
	if string(top["x_custom"]) != "{\"keep\":[1,2,3]}" {
		t.Errorf("自定义字段应逐字保留，实际 %s", string(top["x_custom"]))
	}
}

// TestFlavorUsageOf 钉住两个协议的 usage 槽位（非流式顶层 / 流式嵌套）。
func TestFlavorUsageOf(t *testing.T) {
	res := responsesFlavor.usageOf([]byte("{\"usage\":{\"input_tokens\":3}}"))
	if len(res) == 0 {
		t.Error("Responses 顶层 usage 未取到")
	}
	res = responsesFlavor.usageOf([]byte("{\"type\":\"response.completed\",\"response\":{\"usage\":{\"input_tokens\":3}}}"))
	if len(res) == 0 {
		t.Error("Responses 流式 response.usage 未取到")
	}
	msg := messagesFlavor.usageOf([]byte("{\"usage\":{\"input_tokens\":5}}"))
	if len(msg) == 0 {
		t.Error("Messages 顶层 usage 未取到")
	}
	msg = messagesFlavor.usageOf([]byte("{\"type\":\"message_delta\",\"usage\":{\"output_tokens\":9}}"))
	if len(msg) == 0 {
		t.Error("Messages 流式 usage 未取到")
	}
}
