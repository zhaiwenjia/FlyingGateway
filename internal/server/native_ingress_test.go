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
type nativeEnv struct {
	t    *testing.T
	up   *geminiFakeUpstream
	srv  *Server
	http *httptest.Server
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
	srv, err := New(Options{
		Registry: reg, Tracer: telemetry.NewTracer(&telemetry.InMemoryExporter{}),
		Metrics: telemetry.NewMetrics(), AllowLoopbackEgress: true, AllowAnonymous: true, // 测试脚手架显式开放模式（2026-12-10 起生产默认强制鉴权）。
		Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	if err != nil {
		t.Fatalf("server.New 失败: %v", err)
	}
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)
	return &nativeEnv{t: t, up: up, srv: srv, http: ts}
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
