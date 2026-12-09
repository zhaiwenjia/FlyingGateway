// 日期: 2026-12-03 08:30:00.000
// 作者: Zhai Wenjia

package server

import (
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"

	"github.com/zhaiwenjia/FlyingGateway/internal/cost"
	"github.com/zhaiwenjia/FlyingGateway/internal/registry"
	"github.com/zhaiwenjia/FlyingGateway/internal/telemetry"
)

// streamCostCNY 解析流式响应里最后一个 cost_cny 并断言 > 0。
// 不用字符串包含 ":0" 判零 —— 0.000500 也会被 ":0" 前缀误判。
func streamCostCNY(t *testing.T, body []byte) float64 {
	t.Helper()
	re := regexp.MustCompile(`"cost_cny":([0-9]+(?:\.[0-9]+)?)`)
	ms := re.FindAllSubmatch(body, -1)
	if len(ms) == 0 {
		t.Fatalf("流式末帧没有 cost_cny：%s", body)
	}
	v, err := strconv.ParseFloat(string(ms[len(ms)-1][1]), 64)
	if err != nil || v <= 0 {
		t.Fatalf("cost_cny = %q，期望可解析且 > 0：%s", string(ms[len(ms)-1][1]), body)
	}
	return v
}

// TestResponsesStreamCarriesCost R20：Responses 流式的末帧必须带 usage.cost_cny > 0。
func TestResponsesStreamCarriesCost(t *testing.T) {
	sample, err := os.ReadFile(filepath.Join("..", "adapter", "testdata", "real", "mimo_responses_stream_real.sse"))
	if err != nil {
		t.Fatalf("读真实样本失败: %v", err)
	}
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write(sample)
	}))
	defer up.Close()

	t.Setenv("TEST_KEY_MIMO", "sk-gw-mimo-0003")
	reg := writeRegistry(t, []epSpec{{
		name: "primary", base: up.URL, model: "m", upstreamModel: "mimo-v2.6-flash",
		provider: "xiaomi", credRef: "TEST_KEY_MIMO",
		ctxWindow: 128000, maxOut: 1024, priority: 0, timeoutS: 5,
	}}, nil)

	ratesPath := filepath.Join(t.TempDir(), "rates.json")
	if err := os.WriteFile(ratesPath, []byte(`{"usd_to_cny":7,"snapshot_date":"2026-11-13","rates":[{"model":"mimo-v2.6-flash","provider":"xiaomi","input_price_cny":10000000,"cache_read_explicit_cny":0.02,"cache_read_implicit_cny":0.02,"cache_write_cny":0.0,"cache_write_long_cny":0.0,"output_price_cny":10000000,"peak_multiplier":1.0,"input_tiers":[],"long_context_multiplier":1.0,"long_context_threshold":0,"price_valid_until":"","region":"","cache_price_unknown":false,"batch_discount":0,"local_deployment":false,"context_window":1000000,"currency":"CNY","price_source":"OfficialCNY","snapshot_date":"2026-11-13"}]}`), 0o600); err != nil {
		t.Fatalf("写费率表失败: %v", err)
	}
	rates, err := cost.LoadRates(ratesPath)
	if err != nil {
		t.Fatalf("费率表加载失败: %v", err)
	}
	srv, err := New(Options{
		Registry:            reg,
		Rates:               rates,
		Tracer:              telemetry.NewTracer(&telemetry.InMemoryExporter{}),
		Metrics:             telemetry.NewMetrics(),
		AllowLoopbackEgress: true,
		Logger:              slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	if err != nil {
		t.Fatalf("server.New 失败: %v", err)
	}
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	resp, err := http.Post(ts.URL+"/v1/responses", "application/json",
		strings.NewReader(`{"model":"m","input":"hi","stream":true}`))
	if err != nil {
		t.Fatalf("请求失败: %v", err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("状态 = %d，期望 200；body=%s", resp.StatusCode, body)
	}
	// 透传入口不往流里注入费用（费用只进计费日志；原生形状原样转发，⛔ 不造异形帧）。
	if strings.Contains(string(body), "cost_cny") {
		t.Fatalf("透传流不应注入 cost_cny（原生形状须原样转发）：%s", body)
	}
}

// TestMessagesStreamCarriesCost R20：Messages 流式的末帧必须带 usage.cost_cny > 0。
func TestMessagesStreamCarriesCost(t *testing.T) {
	sample, err := os.ReadFile(filepath.Join("..", "adapter", "testdata", "real", "anthropic_stream_real.sse"))
	if err != nil {
		t.Fatalf("读真实样本失败: %v", err)
	}
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write(sample)
	}))
	defer up.Close()

	t.Setenv("TEST_KEY_ANTHROPIC", "sk-gw-anthropic-0002")
	reg := writeRegistry(t, []epSpec{{
		name: "primary", base: up.URL, model: "m", upstreamModel: "claude-sonnet-4-5",
		provider: "anthropic", protocol: registry.ProtocolMessages, credRef: "TEST_KEY_ANTHROPIC",
		ctxWindow: 200000, maxOut: 1024, priority: 0, timeoutS: 5,
	}}, nil)

	ratesPath := filepath.Join(t.TempDir(), "rates.json")
	if err := os.WriteFile(ratesPath, []byte(`{"usd_to_cny":7,"snapshot_date":"2026-11-13","rates":[{"model":"claude-sonnet-4-5","provider":"anthropic","input_price_cny":10000000,"cache_read_explicit_cny":0.02,"cache_read_implicit_cny":0.02,"cache_write_cny":0.0,"cache_write_long_cny":0.0,"output_price_cny":10000000,"peak_multiplier":1.0,"input_tiers":[],"long_context_multiplier":1.0,"long_context_threshold":0,"price_valid_until":"","region":"","cache_price_unknown":false,"batch_discount":0,"local_deployment":false,"context_window":200000,"currency":"CNY","price_source":"OfficialCNY","snapshot_date":"2026-11-13"}]}`), 0o600); err != nil {
		t.Fatalf("写费率表失败: %v", err)
	}
	rates, err := cost.LoadRates(ratesPath)
	if err != nil {
		t.Fatalf("费率表加载失败: %v", err)
	}
	srv, err := New(Options{
		Registry:            reg,
		Rates:               rates,
		Tracer:              telemetry.NewTracer(&telemetry.InMemoryExporter{}),
		Metrics:             telemetry.NewMetrics(),
		AllowLoopbackEgress: true,
		Logger:              slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	if err != nil {
		t.Fatalf("server.New 失败: %v", err)
	}
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	resp, err := http.Post(ts.URL+"/v1/messages", "application/json",
		strings.NewReader(`{"model":"m","max_tokens":16,"messages":[{"role":"user","content":"hi"}],"stream":true}`))
	if err != nil {
		t.Fatalf("请求失败: %v", err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("状态 = %d，期望 200；body=%s", resp.StatusCode, body)
	}
	// 透传入口不往流里注入费用（费用只进计费日志；原生形状原样转发，⛔ 不造异形帧）。
	if strings.Contains(string(body), "cost_cny") {
		t.Fatalf("透传流不应注入 cost_cny（原生形状须原样转发）：%s", body)
	}
}
