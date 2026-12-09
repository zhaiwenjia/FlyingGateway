// 日期: 2026-11-29 22:10:00.000
// 作者: Zhai Wenjia
//
// 服务端点可观测性：响应头 X-Gateway-Endpoint（实际服务端点）。
// 降级已移除：FG 不再换模型/端点（模型在请求发出时已确定，降级由 NGAS 负责），
// 因此不再有 X-Gateway-Fallbacks。

package server

import (
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/zhaiwenjia/FlyingGateway/internal/telemetry"
)

const chatOKBody = `{"id":"x","object":"chat.completion","model":"fake-model","choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}],"usage":{"prompt_tokens":1,"completion_tokens":1,"total_tokens":2}}`

func newEndpointHeaderServer(t *testing.T, eps []epSpec) *httptest.Server {
	t.Helper()
	reg := writeRegistry(t, eps, nil)
	srv, err := New(Options{
		Registry:            reg,
		AllowLoopbackEgress: true,
		// 测试脚手架显式开放模式（2026-12-10 起生产默认强制鉴权）。
		AllowAnonymous: true,
		Tracer:         telemetry.NewTracer(&telemetry.InMemoryExporter{}),
		Metrics:        telemetry.NewMetrics(),
		Logger:         slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	if err != nil {
		t.Fatalf("server.New 失败: %v", err)
	}
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)
	return ts
}

func postChat(t *testing.T, url, body string) *http.Response {
	t.Helper()
	resp, err := http.Post(url+"/v1/responses", "application/json", strings.NewReader(body))
	if err != nil {
		t.Fatalf("请求失败: %v", err)
	}
	return resp
}

func TestServedEndpointHeadersSuccess(t *testing.T) {
	t.Setenv("TEST_KEY_OPENAI", "sk-test")
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, chatOKBody)
	}))
	defer up.Close()
	ts := newEndpointHeaderServer(t, []epSpec{{
		name: "primary", base: up.URL, model: "m", upstreamModel: "gpt-4o-mini",
		provider: "openai", credRef: "TEST_KEY_OPENAI",
		ctxWindow: 128000, maxOut: 1024, priority: 0, timeoutS: 5,
	}})
	resp := postChat(t, ts.URL, `{"model":"m","messages":[{"role":"user","content":"hi"}],"max_tokens":8}`)
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("状态 = %d，期望 200：%s", resp.StatusCode, body)
	}
	if got := resp.Header.Get("X-Gateway-Endpoint"); got != "primary" {
		t.Fatalf("X-Gateway-Endpoint = %q，期望 primary", got)
	}
}
