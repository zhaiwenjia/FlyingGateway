// 日期: 2026-12-27 17:00:00.000
// 作者: Zhai Wenjia

package server

import (
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/zhaiwenjia/FlyingGateway/internal/cost"
	"github.com/zhaiwenjia/FlyingGateway/internal/policy"
	"github.com/zhaiwenjia/FlyingGateway/internal/registry"
	"github.com/zhaiwenjia/FlyingGateway/internal/telemetry"
)

func TestToolSearchBillingAndValidation(t *testing.T) {
	cases := []struct {
		name, body string
		status     int
		cost, code string
	}{
		{"results 非空", `{"type":"text","results":[{"title":"t","url":"https://e.com"}]}`, 200, "0.005000", ""},
		{"results 空数组", `{"type":"text","results":[]}`, 200, "0.000000", ""},
		{"results 缺失", `{"type":"text"}`, 502, "", "tool_invalid_response"},
		{"results null", `{"type":"text","results":null}`, 502, "", "tool_invalid_response"},
		{"results 非数组", `{"type":"text","results":"x"}`, 502, "", "tool_invalid_response"},
		{"非 JSON", "not-json", 502, "", "tool_invalid_response"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			up := newToolUpstream(t, func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(tc.body))
			})
			gw, _ := newToolGateway(t, up.URL, defaultToolSpecs(up.URL), nil, map[string]float64{"search": 5}, nil)
			resp := postToolReq(t, gw.URL+"/v1/tools/search", `{"query":"hi"}`, nil)
			raw := readBodyText(t, resp)
			resp.Body.Close()
			if resp.StatusCode != tc.status {
				t.Fatalf("status=%d want %d body=%s", resp.StatusCode, tc.status, raw)
			}
			if tc.cost != "" {
				if got := resp.Header.Get("X-Gateway-Cost-CNY"); got != tc.cost {
					t.Fatalf("X-Gateway-Cost-CNY=%q，期望 %q", got, tc.cost)
				}
				if got := resp.Header.Get("X-Gateway-Cost-Source"); got != "estimated" {
					t.Fatalf("X-Gateway-Cost-Source=%q，期望 estimated", got)
				}
				if raw != tc.body {
					t.Fatalf("响应体被改写: %q", raw)
				}
			} else {
				if resp.Header.Get("X-Gateway-Cost-CNY") != "" {
					t.Fatalf("失败响应不应带成本头: %q", resp.Header.Get("X-Gateway-Cost-CNY"))
				}
				if code := parseToolRespError(t, raw); code != tc.code {
					t.Fatalf("code=%q，期望 %q", code, tc.code)
				}
			}
		})
	}
}

func TestToolFetchBillingAndValidation(t *testing.T) {
	cases := []struct {
		name, body string
		status     int
		cost, code string
	}{
		{"content 非空", `{"title":"x","content":"# x"}`, 200, "0.005000", ""},
		{"content 空", `{"title":"x","content":""}`, 200, "0.000000", ""},
		{"content 纯空白", `{"title":"x","content":"   "}`, 200, "0.000000", ""},
		{"content 缺失", `{"title":"x"}`, 502, "", "tool_invalid_response"},
		{"content null", `{"title":"x","content":null}`, 502, "", "tool_invalid_response"},
		{"content 非字符串", `{"title":"x","content":123}`, 502, "", "tool_invalid_response"},
		{"非 JSON", "oops", 502, "", "tool_invalid_response"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			up := newToolUpstream(t, func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(tc.body))
			})
			gw, _ := newToolGateway(t, up.URL, defaultToolSpecs(up.URL), nil, map[string]float64{"fetch": 5}, nil)
			resp := postToolReq(t, gw.URL+"/v1/tools/fetch", `{"url":"https://example.com"}`, nil)
			raw := readBodyText(t, resp)
			resp.Body.Close()
			if resp.StatusCode != tc.status {
				t.Fatalf("status=%d want %d body=%s", resp.StatusCode, tc.status, raw)
			}
			if tc.cost != "" {
				if got := resp.Header.Get("X-Gateway-Cost-CNY"); got != tc.cost {
					t.Fatalf("X-Gateway-Cost-CNY=%q，期望 %q", got, tc.cost)
				}
				if got := resp.Header.Get("X-Gateway-Cost-Source"); got != "estimated" {
					t.Fatalf("X-Gateway-Cost-Source=%q，期望 estimated", got)
				}
			} else if resp.Header.Get("X-Gateway-Cost-CNY") != "" {
				t.Fatalf("失败响应不应带成本头: %q", resp.Header.Get("X-Gateway-Cost-CNY"))
			}
		})
	}
}

func TestToolUpstreamErrorPassthrough(t *testing.T) {
	for _, status := range []int{402, 429, 500} {
		t.Run(fmt.Sprintf("status-%d", status), func(t *testing.T) {
			upBody := `{"error":{"message":"upstream failure","type":"test_error","code":"test_code"}}`
			up := newToolUpstream(t, func(w http.ResponseWriter, r *http.Request) {
				if status == 429 {
					w.Header().Set("Retry-After", "7")
				}
				w.WriteHeader(status)
				_, _ = w.Write([]byte(upBody))
			})
			gw, srv := newToolGateway(t, up.URL, defaultToolSpecs(up.URL), nil, map[string]float64{"search": 5}, nil)
			resp := postToolReq(t, gw.URL+"/v1/tools/search", `{"query":"hi"}`, nil)
			raw := readBodyText(t, resp)
			resp.Body.Close()
			if resp.StatusCode != status {
				t.Fatalf("status=%d，期望透传 %d（body=%s）", resp.StatusCode, status, raw)
			}
			if raw != upBody {
				t.Fatalf("上游错误响应体应原样透传，得到 %q", raw)
			}
			if resp.Header.Get("X-Gateway-Cost-CNY") != "" || resp.Header.Get("X-Gateway-Cost-Source") != "" {
				t.Fatalf("上游错误不应写成本头: %q/%q", resp.Header.Get("X-Gateway-Cost-CNY"), resp.Header.Get("X-Gateway-Cost-Source"))
			}
			if status == 429 && resp.Header.Get("Retry-After") != "7" {
				t.Fatalf("Retry-After=%q，期望透传 7", resp.Header.Get("Retry-After"))
			}
			if srv.metrics.Requests("deepseek", "tool:search", "failed") == 0 {
				t.Fatal("上游错误应记 metrics failed")
			}
		})
	}
}

func TestToolUpstreamTimeout(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-time.After(300 * time.Millisecond):
		case <-r.Context().Done():
			return
		}
		_, _ = w.Write([]byte(`{"results":[{"title":"late"}]}`))
	}))
	t.Cleanup(up.Close)
	tools := []map[string]any{toolSpecWire("search", up.URL, "TEST_TOOL_KEY", 0.05, nil)}
	gw, _ := newToolGateway(t, up.URL, tools, nil, map[string]float64{"search": 5}, nil)
	resp := postToolReq(t, gw.URL+"/v1/tools/search", `{"query":"hi"}`, nil)
	raw := readBodyText(t, resp)
	resp.Body.Close()
	if resp.StatusCode != http.StatusGatewayTimeout {
		t.Fatalf("timeout status=%d body=%s，期望 504", resp.StatusCode, raw)
	}
	if code := parseToolRespError(t, raw); code != "upstream_timeout" {
		t.Fatalf("code=%q，期望 upstream_timeout", code)
	}
	if resp.Header.Get("X-Gateway-Cost-CNY") != "" {
		t.Fatal("超时不应带成本头")
	}
}

func TestToolRateMissingFailClosed(t *testing.T) {
	var calls atomic.Int64
	up := newToolUpstream(t, func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		writeToolOK(w, r)
	})
	tools := defaultToolSpecs(up.URL)
	tools[0]["rate_limit"] = map[string]any{"tpm": 0, "rpm": 60, "burst_s": 1}
	tools[0]["concurrency_limit"] = 1
	callers := []map[string]any{
		toolCallerWire("ngas", "ck-ngas", []string{"search"}, 0, map[string]any{"tpm": 0, "rpm": 60, "burst_s": 1}),
	}
	gw, _ := newToolGateway(t, up.URL, tools, callers, map[string]float64{}, nil)
	for i := 0; i < 2; i++ {
		resp := postToolReq(t, gw.URL+"/v1/tools/search", `{"query":"hi"}`, map[string]string{"Authorization": "Bearer ck-ngas"})
		m := readBody(t, resp)
		if resp.StatusCode != http.StatusInternalServerError {
			t.Fatalf("第 %d 次 status=%d body=%v，期望 500（缺费率且不扣限流桶）", i+1, resp.StatusCode, m)
		}
		_, code, _ := errorFields(t, m)
		if code != "tool_rate_missing" {
			t.Fatalf("code=%q，期望 tool_rate_missing", code)
		}
		if resp.Header.Get("X-Gateway-Cost-CNY") != "" {
			t.Fatal("缺费率不应带成本头")
		}
	}
	if calls.Load() != 0 {
		t.Fatalf("缺费率不得打上游，calls=%d", calls.Load())
	}
}

func TestToolCallerRateLimit(t *testing.T) {
	up := newToolUpstream(t, func(w http.ResponseWriter, r *http.Request) { writeToolOK(w, r) })
	callers := []map[string]any{
		toolCallerWire("ngas", "ck-ngas", []string{"search"}, 0, map[string]any{"tpm": 0, "rpm": 60, "burst_s": 1}),
	}
	gw, _ := newToolGateway(t, up.URL, defaultToolSpecs(up.URL), callers, map[string]float64{"search": 5}, nil)
	resp := postToolReq(t, gw.URL+"/v1/tools/search", `{"query":"hi"}`, map[string]string{"Authorization": "Bearer ck-ngas"})
	_ = readBodyText(t, resp)
	resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("first status=%d，期望 200", resp.StatusCode)
	}
	resp2 := postToolReq(t, gw.URL+"/v1/tools/search", `{"query":"hi"}`, map[string]string{"Authorization": "Bearer ck-ngas"})
	m := readBody(t, resp2)
	if resp2.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("second status=%d body=%v，期望 429", resp2.StatusCode, m)
	}
	if resp2.Header.Get("Retry-After") == "" {
		t.Fatal("调用方限流 429 应带 Retry-After")
	}
	if phase := errorWaitPhase(t, m); phase != "rate_limited" {
		t.Fatalf("wait.phase=%q，期望 rate_limited", phase)
	}
}

func TestToolCallerConcurrency(t *testing.T) {
	up := newBlockingToolUpstream(t, `{"type":"text","results":[{"title":"T"}]}`)
	callers := []map[string]any{
		toolCallerWire("ngas", "ck-conc", []string{"search"}, 1, nil),
	}
	gw, _ := newToolGateway(t, up.srv.URL, defaultToolSpecs(up.srv.URL), callers, map[string]float64{"search": 5}, nil)
	done := launchToolRequest(gw.URL+"/v1/tools/search", `{"query":"hi"}`, "ck-conc")
	waitToolStarted(t, up)
	resp := postToolReq(t, gw.URL+"/v1/tools/search", `{"query":"hi"}`, map[string]string{"Authorization": "Bearer ck-conc"})
	m := readBody(t, resp)
	if resp.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("second status=%d body=%v，期望 429", resp.StatusCode, m)
	}
	if phase := errorWaitPhase(t, m); phase != "waiting_for_concurrency" {
		t.Fatalf("wait.phase=%q，期望 waiting_for_concurrency", phase)
	}
	up.unblock()
	if st := waitToolDone(t, done); st != 200 {
		t.Fatalf("first status=%d，期望 200", st)
	}
}

func TestToolEndpointConcurrency(t *testing.T) {
	up := newBlockingToolUpstream(t, `{"type":"text","results":[{"title":"T"}]}`)
	tools := defaultToolSpecs(up.srv.URL)
	tools[0]["concurrency_limit"] = 1
	gw, _ := newToolGateway(t, up.srv.URL, tools, nil, map[string]float64{"search": 5}, nil)
	done := launchToolRequest(gw.URL+"/v1/tools/search", `{"query":"hi"}`, "")
	waitToolStarted(t, up)
	resp := postToolReq(t, gw.URL+"/v1/tools/search", `{"query":"hi"}`, nil)
	m := readBody(t, resp)
	if resp.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("second status=%d body=%v，期望 429", resp.StatusCode, m)
	}
	if phase := errorWaitPhase(t, m); phase != "waiting_for_concurrency" {
		t.Fatalf("wait.phase=%q，期望 waiting_for_concurrency", phase)
	}
	up.unblock()
	if st := waitToolDone(t, done); st != 200 {
		t.Fatalf("first status=%d，期望 200", st)
	}
}

func TestToolOverloadGate(t *testing.T) {
	up := newBlockingToolUpstream(t, `{"type":"text","results":[{"title":"T"}]}`)
	gw, _ := newToolGateway(t, up.srv.URL, defaultToolSpecs(up.srv.URL), nil, map[string]float64{"search": 5}, func(o *Options) {
		o.MaxInFlight = 1
	})
	done := launchToolRequest(gw.URL+"/v1/tools/search", `{"query":"hi"}`, "")
	waitToolStarted(t, up)
	resp := postToolReq(t, gw.URL+"/v1/tools/search", `{"query":"hi"}`, nil)
	m := readBody(t, resp)
	if resp.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("second status=%d body=%v，期望 429", resp.StatusCode, m)
	}
	_, code, _ := errorFields(t, m)
	if code != "overloaded" {
		t.Fatalf("code=%q，期望 overloaded", code)
	}
	if phase := errorWaitPhase(t, m); phase != "overloaded" {
		t.Fatalf("wait.phase=%q，期望 overloaded", phase)
	}
	up.unblock()
	if st := waitToolDone(t, done); st != 200 {
		t.Fatalf("first status=%d，期望 200", st)
	}
}

func TestToolDoesNotConsumeTokenBudget(t *testing.T) {
	up := newToolUpstream(t, func(w http.ResponseWriter, r *http.Request) { writeToolOK(w, r) })
	caller := toolCallerWire("with-budget", "ck-budget", []string{"search"}, 0, nil)
	scope := caller["scope"].(map[string]any)
	scope["token_budget"] = 1
	budget := policy.NewBudget(1)
	gw, srv := newToolGateway(t, up.URL, defaultToolSpecs(up.URL), []map[string]any{caller}, map[string]float64{"search": 5}, func(o *Options) {
		o.Budget = budget
	})
	resp := postToolReq(t, gw.URL+"/v1/tools/search", `{"query":"hi"}`, map[string]string{"Authorization": "Bearer ck-budget"})
	_ = readBodyText(t, resp)
	resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("status=%d，期望 200", resp.StatusCode)
	}
	if err := budget.Allow("with-budget", 1); err != nil {
		t.Fatalf("全局 token 预算被工具消耗: %v", err)
	}
	var ce *callerEntry
	for _, e := range srv.callers.entries {
		if e.name == "with-budget" {
			ce = e
		}
	}
	if ce == nil || ce.budget == nil {
		t.Fatal("caller budget 未按 token_budget=1 构造")
	}
	if err := ce.budget.Allow("with-budget", 1); err != nil {
		t.Fatalf("调用方 token 预算被工具消耗: %v", err)
	}
}

func TestToolVirtualKeyScope(t *testing.T) {
	up := newToolUpstream(t, func(w http.ResponseWriter, r *http.Request) { writeToolOK(w, r) })
	intro := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]string
		_ = json.NewDecoder(r.Body).Decode(&body)
		w.Header().Set("Content-Type", "application/json")
		if body["token"] == "ngk_virtual" {
			_, _ = w.Write([]byte(`{"active":true,"user_id":"alice","scope":{"models":[],"tools":["search"]}}`))
			return
		}
		_, _ = w.Write([]byte(`{"active":true,"user_id":"bob","scope":{"models":[]}}`))
	}))
	t.Cleanup(intro.Close)
	t.Setenv("TEST_INTROSPECT_TOKEN", "svc-token")
	reg := writeRegistry(t, []epSpec{primaryEP(up.URL)}, nil, map[string]any{
		"tools": defaultToolSpecs(up.URL),
		"virtual_keys": map[string]any{
			"enabled":        true,
			"introspect_url": intro.URL,
			"token_env":      "TEST_INTROSPECT_TOKEN",
			"fail_mode":      "closed",
		},
	})
	gw, _ := newToolGatewayWithRegistry(t, reg, map[string]float64{"search": 5, "fetch": 5}, false, nil)
	resp := postToolReq(t, gw.URL+"/v1/tools/search", `{"query":"hi"}`, map[string]string{"Authorization": "Bearer ngk_virtual"})
	_ = readBodyText(t, resp)
	resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("virtual tools=[search] search status=%d，期望 200", resp.StatusCode)
	}
	resp2 := postToolReq(t, gw.URL+"/v1/tools/fetch", `{"url":"https://example.com"}`, map[string]string{"Authorization": "Bearer ngk_virtual"})
	m2 := readBody(t, resp2)
	if resp2.StatusCode != 403 {
		t.Fatalf("virtual 未授权 fetch status=%d body=%v，期望 403", resp2.StatusCode, m2)
	}
	_, code, _ := errorFields(t, m2)
	if code != "scope_exceeded" {
		t.Fatalf("code=%q，期望 scope_exceeded", code)
	}
	resp3 := postToolReq(t, gw.URL+"/v1/tools/search", `{"query":"hi"}`, map[string]string{"Authorization": "Bearer ngk_notools"})
	m3 := readBody(t, resp3)
	if resp3.StatusCode != 403 {
		t.Fatalf("virtual 未返回 tools status=%d body=%v，期望 403", resp3.StatusCode, m3)
	}
	if _, code, _ := errorFields(t, m3); code != "scope_exceeded" {
		t.Fatalf("code=%q，期望 scope_exceeded", code)
	}
}

func TestRatesEndpointIncludesTools(t *testing.T) {
	up := newToolUpstream(t, func(w http.ResponseWriter, r *http.Request) { writeToolOK(w, r) })
	gw, _ := newToolGateway(t, up.URL, defaultToolSpecs(up.URL), nil, map[string]float64{"search": 5, "fetch": 5}, nil)
	resp, err := http.Get(gw.URL + "/v1/rates")
	if err != nil {
		t.Fatalf("GET /v1/rates: %v", err)
	}
	defer resp.Body.Close()
	var got struct {
		Tools []struct {
			Tool              string  `json:"tool"`
			Provider          string  `json:"provider"`
			Unit              string  `json:"unit"`
			PriceCNYPer1000   float64 `json:"price_cny_per_1000"`
			CostCNYPerSuccess string  `json:"cost_cny_per_success"`
		} `json:"tools"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&got); err != nil {
		t.Fatalf("解析 /v1/rates 失败: %v", err)
	}
	if len(got.Tools) != 2 {
		t.Fatalf("tools 条数=%d，期望 2（%+v）", len(got.Tools), got.Tools)
	}
	for _, item := range got.Tools {
		if item.Provider != "deepseek" || item.Unit != "per_1000_success_requests" || item.PriceCNYPer1000 != 5 || item.CostCNYPerSuccess != "0.005000" {
			t.Fatalf("tool rate item 不符: %+v", item)
		}
	}
}

func TestRestartRequiredDiffsTools(t *testing.T) {
	base := "http://127.0.0.1:1"
	regOf := func(tools []map[string]any) *registry.Registry {
		return writeRegistry(t, []epSpec{primaryEP(base)}, nil, map[string]any{"tools": tools})
	}
	old := regOf(defaultToolSpecs(base))
	hot := defaultToolSpecs(base)
	hot[0]["timeout_s"] = 9
	if rr := restartRequiredDiffs(old, regOf(hot)); len(rr) != 0 {
		t.Fatalf("仅 timeout_s 热更不应需重启: %v", rr)
	}
	rl := defaultToolSpecs(base)
	rl[0]["rate_limit"] = map[string]any{"tpm": 0, "rpm": 60, "burst_s": 1}
	if rr := restartRequiredDiffs(old, regOf(rl)); !containsAny(rr, "rate_limit") {
		t.Fatalf("rate_limit 变更应需重启: %v", rr)
	}
	conc := defaultToolSpecs(base)
	conc[0]["concurrency_limit"] = 2
	if rr := restartRequiredDiffs(old, regOf(conc)); !containsAny(rr, "concurrency_limit") {
		t.Fatalf("concurrency_limit 变更应需重启: %v", rr)
	}
	lg := defaultToolSpecs(base)
	lg[0]["limits_group"] = "g"
	if rr := restartRequiredDiffs(old, regOf(lg)); !containsAny(rr, "limits_group") {
		t.Fatalf("limits_group 变更应需重启: %v", rr)
	}
	onlySearch := []map[string]any{toolSpecWire("search", base, "TEST_TOOL_KEY", 5, nil)}
	if rr := restartRequiredDiffs(regOf(onlySearch), old); !containsAny(rr, "新增工具") {
		t.Fatalf("新增工具应需重启: %v", rr)
	}
	if rr := restartRequiredDiffs(old, regOf(onlySearch)); !containsAny(rr, "删除工具") {
		t.Fatalf("删除工具应需重启: %v", rr)
	}
}

func TestToolRatesHotReload(t *testing.T) {
	dir := t.TempDir()
	regPath := filepath.Join(dir, "gateway.json")
	ratesPath := filepath.Join(dir, "rates.json")
	writeToolRegistryFile(t, regPath, "http://127.0.0.1:1")
	writeRatesPriceFile(t, ratesPath, 5)
	reg, err := registry.Load(regPath)
	if err != nil {
		t.Fatalf("加载注册表失败: %v", err)
	}
	rates, err := cost.LoadRates(ratesPath)
	if err != nil {
		t.Fatalf("加载费率失败: %v", err)
	}
	srv, err := New(Options{
		Registry:            reg,
		Rates:               rates,
		RegistryPath:        regPath,
		RatesPath:           ratesPath,
		Tracer:              telemetry.NewTracer(&telemetry.InMemoryExporter{}),
		Metrics:             telemetry.NewMetrics(),
		AllowLoopbackEgress: true,
		AllowAnonymous:      true,
		Logger:              slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if got := srv.curRates().LookupTool("deepseek", "search").PerSuccessYuan6().String(); got != "0.005000" {
		t.Fatalf("初始工具单价=%s，期望 0.005000", got)
	}
	writeRatesPriceFile(t, ratesPath, 10)
	out := srv.Reload()
	if !out.OK {
		t.Fatalf("Reload 费率应成功: %+v", out)
	}
	if got := srv.curRates().LookupTool("deepseek", "search").PerSuccessYuan6().String(); got != "0.010000" {
		t.Fatalf("热更后工具单价=%s，期望 0.010000", got)
	}
}

func TestToolLogsDoNotLeakSecrets(t *testing.T) {
	up := newToolUpstream(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"type":"text","results":[{"title":"SECRET_RESPONSE_TEXT"}]}`))
	})
	mem := &memLog{}
	callers := []map[string]any{toolCallerWire("ngas", "ck-log-secret", []string{"search"}, 0, nil)}
	gw, _ := newToolGateway(t, up.URL, defaultToolSpecs(up.URL), callers, map[string]float64{"search": 5}, func(o *Options) {
		o.Logger = slog.New(mem)
	})
	resp := postToolReq(t, gw.URL+"/v1/tools/search", `{"query":"SECRET_QUERY_TEXT"}`, map[string]string{"Authorization": "Bearer ck-log-secret"})
	_ = readBodyText(t, resp)
	resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("status=%d，期望 200", resp.StatusCode)
	}
	waitUntil(2*time.Second, func() bool {
		mem.mu.Lock()
		defer mem.mu.Unlock()
		for _, rec := range mem.recs {
			if rec.Message == "tool_call" {
				return true
			}
		}
		return false
	})
	forbidden := []string{toolTestKey, "ck-log-secret", "SECRET_QUERY_TEXT", "SECRET_RESPONSE_TEXT"}
	mem.mu.Lock()
	defer mem.mu.Unlock()
	for _, rec := range mem.recs {
		check := func(s string) {
			for _, f := range forbidden {
				if strings.Contains(s, f) {
					t.Fatalf("日志泄漏敏感内容 %q: %q", f, s)
				}
			}
		}
		check(rec.Message)
		rec.Attrs(func(a slog.Attr) bool {
			check(a.Value.String())
			return true
		})
	}
}

type blockingToolUpstream struct {
	srv         *httptest.Server
	started     chan struct{}
	release     chan struct{}
	startOnce   sync.Once
	releaseOnce sync.Once
}

func newBlockingToolUpstream(t *testing.T, body string) *blockingToolUpstream {
	t.Helper()
	b := &blockingToolUpstream{started: make(chan struct{}), release: make(chan struct{})}
	b.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b.startOnce.Do(func() { close(b.started) })
		<-b.release
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(func() {
		b.unblock()
		b.srv.Close()
	})
	return b
}

func (b *blockingToolUpstream) unblock() {
	b.releaseOnce.Do(func() { close(b.release) })
}

func launchToolRequest(url, body, auth string) <-chan int {
	done := make(chan int, 1)
	go func() {
		req, err := http.NewRequest(http.MethodPost, url, strings.NewReader(body))
		if err != nil {
			done <- 0
			return
		}
		req.Header.Set("Content-Type", "application/json")
		if auth != "" {
			req.Header.Set("Authorization", "Bearer "+auth)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			done <- 0
			return
		}
		_, _ = io.Copy(io.Discard, resp.Body)
		resp.Body.Close()
		done <- resp.StatusCode
	}()
	return done
}

func waitToolStarted(t *testing.T, up *blockingToolUpstream) {
	t.Helper()
	select {
	case <-up.started:
	case <-time.After(2 * time.Second):
		t.Fatal("第一个请求未到达上游")
	}
}

func waitToolDone(t *testing.T, done <-chan int) int {
	t.Helper()
	select {
	case st := <-done:
		return st
	case <-time.After(2 * time.Second):
		t.Fatal("第一个请求未结束")
		return 0
	}
}

func errorWaitPhase(t *testing.T, m map[string]any) string {
	t.Helper()
	e, _ := m["error"].(map[string]any)
	w, _ := e["wait"].(map[string]any)
	phase, _ := w["phase"].(string)
	return phase
}

func containsAny(ss []string, sub string) bool {
	for _, s := range ss {
		if strings.Contains(s, sub) {
			return true
		}
	}
	return false
}

func writeToolRegistryFile(t *testing.T, path, upURL string) {
	t.Helper()
	cfg := map[string]any{
		"strategy":  "priority",
		"endpoints": []map[string]any{primaryEP(upURL).toWire()},
		"tools":     defaultToolSpecs(upURL),
	}
	raw, err := json.Marshal(cfg)
	if err != nil {
		t.Fatalf("序列化注册表失败: %v", err)
	}
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatalf("写注册表失败: %v", err)
	}
}

func writeRatesPriceFile(t *testing.T, path string, price float64) {
	t.Helper()
	doc := map[string]any{
		"usd_to_cny":    7,
		"snapshot_date": "2026-12-27",
		"rates":         []any{},
		"tools": []map[string]any{{
			"tool":               "search",
			"provider":           "deepseek",
			"unit":               "per_1000_success_requests",
			"price_cny_per_1000": price,
			"currency":           "CNY",
			"price_source":       "OfficialCNY",
			"snapshot_date":      "2026-12-27",
		}},
	}
	raw, err := json.Marshal(doc)
	if err != nil {
		t.Fatalf("序列化费率失败: %v", err)
	}
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatalf("写费率失败: %v", err)
	}
}
