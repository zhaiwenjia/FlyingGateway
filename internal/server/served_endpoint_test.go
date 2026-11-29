// 日期: 2026-11-29 22:10:00.000
// 作者: Zhai Wenjia
//
// 服务端点可观测性（C6-S1/S2 联调补齐）：响应头 X-Gateway-Endpoint / X-Gateway-Fallbacks。
//
// 现象：响应体 model 字段面向调用方，回填请求别名 ⇒ 主/备都返回同一个 model，
//      客户端无法判断「实际由哪个端点服务、有没有发生切换」（AC-18 主判定缺证据）。
// 修法：additive 响应头，成功/失败/流式/超限切换都带；缺头 = 未知。
// 不修会怎样：降级验证只能靠日志旁证，违反「主判定必须是返回字段」的纪律。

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

func newEndpointHeaderServer(t *testing.T, eps []epSpec, chains map[string][]string) *httptest.Server {
	t.Helper()
	reg := writeRegistry(t, eps, chains)
	srv, err := New(Options{
		Registry:            reg,
		AllowLoopbackEgress: true,
		Tracer:              telemetry.NewTracer(&telemetry.InMemoryExporter{}),
		Metrics:             telemetry.NewMetrics(),
		Logger:              slog.New(slog.NewTextHandler(io.Discard, nil)),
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
	resp, err := http.Post(url+"/v1/chat/completions", "application/json", strings.NewReader(body))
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
	}}, nil)
	resp := postChat(t, ts.URL, `{"model":"m","messages":[{"role":"user","content":"hi"}],"max_tokens":8}`)
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("状态 = %d，期望 200：%s", resp.StatusCode, body)
	}
	if got := resp.Header.Get("X-Gateway-Endpoint"); got != "primary" {
		t.Fatalf("X-Gateway-Endpoint = %q，期望 primary", got)
	}
	if got := resp.Header.Get("X-Gateway-Fallbacks"); got != "0" {
		t.Fatalf("X-Gateway-Fallbacks = %q，期望 0", got)
	}
}

func TestServedEndpointHeadersFallback(t *testing.T) {
	t.Setenv("TEST_KEY_OPENAI", "sk-test")
	primary := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer primary.Close()
	backup := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, chatOKBody)
	}))
	defer backup.Close()
	ts := newEndpointHeaderServer(t, []epSpec{
		{name: "primary", base: primary.URL, model: "m", upstreamModel: "gpt-4o-mini",
			provider: "openai", credRef: "TEST_KEY_OPENAI",
			ctxWindow: 128000, maxOut: 1024, priority: 0, timeoutS: 5},
		{name: "backup", base: backup.URL, model: "m", upstreamModel: "gpt-4o-mini",
			provider: "openai", credRef: "TEST_KEY_OPENAI",
			ctxWindow: 128000, maxOut: 1024, priority: 1, timeoutS: 5},
	}, map[string][]string{"general": {"backup"}, "upstream_error": {"backup"}})
	resp := postChat(t, ts.URL, `{"model":"m","messages":[{"role":"user","content":"hi"}],"max_tokens":8}`)
	defer resp.Body.Close()
	io.Copy(io.Discard, resp.Body)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("状态 = %d，期望 200（降级成功）", resp.StatusCode)
	}
	if got := resp.Header.Get("X-Gateway-Endpoint"); got != "backup" {
		t.Fatalf("X-Gateway-Endpoint = %q，期望 backup", got)
	}
	if got := resp.Header.Get("X-Gateway-Fallbacks"); got != "1" {
		t.Fatalf("X-Gateway-Fallbacks = %q，期望 1", got)
	}
}

func TestServedEndpointHeadersStreamFallback(t *testing.T) {
	t.Setenv("TEST_KEY_OPENAI", "sk-test")
	primary := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer primary.Close()
	backup := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		io.WriteString(w, "data: {\"id\":\"c\",\"object\":\"chat.completion.chunk\",\"model\":\"fake-model\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"好\"},\"finish_reason\":null}]}\n\n")
		io.WriteString(w, "data: {\"id\":\"c\",\"object\":\"chat.completion.chunk\",\"model\":\"fake-model\",\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}],\"usage\":null}\n\n")
		io.WriteString(w, "data: [DONE]\n\n")
	}))
	defer backup.Close()
	ts := newEndpointHeaderServer(t, []epSpec{
		{name: "primary", base: primary.URL, model: "m", upstreamModel: "gpt-4o-mini",
			provider: "openai", credRef: "TEST_KEY_OPENAI",
			ctxWindow: 128000, maxOut: 1024, priority: 0, timeoutS: 5},
		{name: "backup", base: backup.URL, model: "m", upstreamModel: "gpt-4o-mini",
			provider: "openai", credRef: "TEST_KEY_OPENAI",
			ctxWindow: 128000, maxOut: 1024, priority: 1, timeoutS: 5},
	}, map[string][]string{"general": {"backup"}, "upstream_error": {"backup"}})
	resp := postChat(t, ts.URL, `{"model":"m","messages":[{"role":"user","content":"hi"}],"max_tokens":8,"stream":true}`)
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("状态 = %d，期望 200（流式降级成功）", resp.StatusCode)
	}
	if got := resp.Header.Get("X-Gateway-Endpoint"); got != "backup" {
		t.Fatalf("流式 X-Gateway-Endpoint = %q，期望 backup", got)
	}
	if got := resp.Header.Get("X-Gateway-Fallbacks"); got != "1" {
		t.Fatalf("流式 X-Gateway-Fallbacks = %q，期望 1", got)
	}
	io.Copy(io.Discard, resp.Body)
}

func TestServedEndpointHeadersContextSwitch(t *testing.T) {
	t.Setenv("TEST_KEY_OPENAI", "sk-test")
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, chatOKBody)
	}))
	defer up.Close()
	ts := newEndpointHeaderServer(t, []epSpec{
		{name: "small", base: up.URL, model: "m", upstreamModel: "gpt-4o-mini",
			provider: "openai", credRef: "TEST_KEY_OPENAI",
			ctxWindow: 64, maxOut: 8, priority: 0, timeoutS: 5},
		{name: "big", base: up.URL, model: "m", upstreamModel: "gpt-4o-mini",
			provider: "openai", credRef: "TEST_KEY_OPENAI",
			ctxWindow: 128000, maxOut: 1024, priority: 1, timeoutS: 5},
	}, map[string][]string{"context_window": {"big"}})
	long := strings.Repeat("长", 400)
	resp := postChat(t, ts.URL, `{"model":"m","messages":[{"role":"user","content":"`+long+`"}],"max_tokens":8}`)
	defer resp.Body.Close()
	io.Copy(io.Discard, resp.Body)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("状态 = %d，期望 200（窗口切换成功）", resp.StatusCode)
	}
	if got := resp.Header.Get("X-Gateway-Endpoint"); got != "big" {
		t.Fatalf("X-Gateway-Endpoint = %q，期望 big", got)
	}
	if got := resp.Header.Get("X-Gateway-Fallbacks"); got != "1" {
		t.Fatalf("X-Gateway-Fallbacks = %q，期望 1", got)
	}
}
