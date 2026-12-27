// 日期: 2026-12-27 16:55:00.000
// 作者: Zhai Wenjia

package server

import (
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/zhaiwenjia/FlyingGateway/internal/cost"
	"github.com/zhaiwenjia/FlyingGateway/internal/registry"
	"github.com/zhaiwenjia/FlyingGateway/internal/telemetry"
)

const toolTestKey = "sk-tool-upstream-secret"

func toolSpecWire(name, base, credRef string, timeoutS float64, extra map[string]any) map[string]any {
	m := map[string]any{
		"name":           name,
		"base_url":       base,
		"provider_name":  "deepseek",
		"credential_ref": credRef,
		"timeout_s":      timeoutS,
	}
	for k, v := range extra {
		m[k] = v
	}
	return m
}

func defaultToolSpecs(base string) []map[string]any {
	return []map[string]any{
		toolSpecWire("search", base, "TEST_TOOL_KEY", 5, nil),
		toolSpecWire("fetch", base, "TEST_TOOL_KEY", 5, nil),
	}
}

func toolCallerWire(name, key string, tools []string, concurrency int64, rl map[string]any) map[string]any {
	scope := map[string]any{
		"models":    []string{"gpt-4o-mini"},
		"endpoints": []string{"primary"},
	}
	if tools != nil {
		scope["tools"] = tools
	}
	w := map[string]any{
		"name": name,
		"keys": []map[string]any{{
			"key_hash":   sha256hex(key),
			"expires_at": time.Now().Add(24 * time.Hour).UTC().Format(time.RFC3339Nano),
		}},
		"scope": scope,
	}
	if concurrency > 0 {
		w["concurrency_limit"] = concurrency
	}
	if rl != nil {
		w["rate_limit"] = rl
	}
	return w
}

func toolRates(t *testing.T, prices map[string]float64) *cost.Rates {
	t.Helper()
	tools := make([]map[string]any, 0, len(prices))
	for _, name := range []string{"search", "fetch"} {
		p, ok := prices[name]
		if !ok {
			continue
		}
		tools = append(tools, map[string]any{
			"tool":               name,
			"provider":           "deepseek",
			"unit":               "per_1000_success_requests",
			"price_cny_per_1000": p,
			"currency":           "CNY",
			"price_source":       "OfficialCNY",
			"snapshot_date":      "2026-12-27",
		})
	}
	doc := map[string]any{
		"usd_to_cny":    7,
		"snapshot_date": "2026-12-27",
		"rates":         []any{},
		"tools":         tools,
	}
	raw, err := json.Marshal(doc)
	if err != nil {
		t.Fatalf("序列化费率配置失败: %v", err)
	}
	path := filepath.Join(t.TempDir(), "rates.json")
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatalf("写费率配置失败: %v", err)
	}
	rs, err := cost.LoadRates(path)
	if err != nil {
		t.Fatalf("加载测试费率失败: %v", err)
	}
	return rs
}

func newToolGatewayWithRegistry(t *testing.T, reg *registry.Registry, prices map[string]float64, allowAnonymous bool, tweak func(*Options)) (*httptest.Server, *Server) {
	t.Helper()
	t.Setenv("TEST_TOOL_KEY", toolTestKey)
	opts := Options{
		Registry:            reg,
		Rates:               toolRates(t, prices),
		Tracer:              telemetry.NewTracer(&telemetry.InMemoryExporter{}),
		Metrics:             telemetry.NewMetrics(),
		AllowLoopbackEgress: true,
		AllowAnonymous:      allowAnonymous,
		Logger:              slog.New(slog.NewTextHandler(io.Discard, nil)),
	}
	if tweak != nil {
		tweak(&opts)
	}
	srv, err := New(opts)
	if err != nil {
		t.Fatalf("server.New 失败: %v", err)
	}
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)
	return ts, srv
}

func newToolGateway(t *testing.T, upURL string, tools, callers []map[string]any, prices map[string]float64, tweak func(*Options)) (*httptest.Server, *Server) {
	t.Helper()
	extra := map[string]any{}
	if tools != nil {
		extra["tools"] = tools
	}
	if callers != nil {
		extra["callers"] = callers
	}
	reg := writeRegistry(t, []epSpec{primaryEP(upURL)}, nil, extra)
	return newToolGatewayWithRegistry(t, reg, prices, callers == nil, tweak)
}

func postToolReq(t *testing.T, url, body string, hdr map[string]string) *http.Response {
	t.Helper()
	req, err := http.NewRequest(http.MethodPost, url, strings.NewReader(body))
	if err != nil {
		t.Fatalf("构造工具请求失败: %v", err)
	}
	req.Header.Set("Content-Type", "application/json")
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("请求 %s 失败: %v", url, err)
	}
	return resp
}

func newToolUpstream(t *testing.T, fn func(http.ResponseWriter, *http.Request)) *httptest.Server {
	t.Helper()
	up := httptest.NewServer(http.HandlerFunc(fn))
	t.Cleanup(up.Close)
	return up
}

func writeToolOK(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	if strings.HasSuffix(r.URL.Path, "/fetch") {
		_, _ = w.Write([]byte(`{"title":"Example","content":"# Example"}`))
		return
	}
	_, _ = w.Write([]byte(`{"type":"text","results":[{"title":"T","url":"https://example.com"}]}`))
}

func TestToolAuthRequired(t *testing.T) {
	var calls atomic.Int64
	up := newToolUpstream(t, func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		writeToolOK(w, r)
	})
	callers := []map[string]any{toolCallerWire("ngas", "ck-tool", []string{"search", "fetch"}, 0, nil)}
	gw, _ := newToolGateway(t, up.URL, defaultToolSpecs(up.URL), callers, map[string]float64{"search": 5, "fetch": 5}, nil)

	resp := postToolReq(t, gw.URL+"/v1/tools/search", `{"query":"hi"}`, nil)
	m := readBody(t, resp)
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("无 key status=%d body=%v，期望 401", resp.StatusCode, m)
	}
	typ, code, _ := errorFields(t, m)
	if typ != "auth" || code != "unauthorized" {
		t.Fatalf("error=%s/%s，期望 auth/unauthorized", typ, code)
	}
	resp2 := postToolReq(t, gw.URL+"/v1/tools/search", `{"query":"hi"}`, map[string]string{"Authorization": "Bearer wrong"})
	_ = readBody(t, resp2)
	if resp2.StatusCode != http.StatusUnauthorized {
		t.Fatalf("错误 key status=%d，期望 401", resp2.StatusCode)
	}
	if calls.Load() != 0 {
		t.Fatalf("鉴权拒绝前不应打上游，calls=%d", calls.Load())
	}
	resp3 := postToolReq(t, gw.URL+"/v1/tools/search", `{"query":"hi"}`, map[string]string{"Authorization": "Bearer ck-tool"})
	_ = readBodyText(t, resp3)
	resp3.Body.Close()
	if resp3.StatusCode != http.StatusOK {
		t.Fatalf("正确 key status=%d，期望 200", resp3.StatusCode)
	}
}

func TestToolScopeDefaultDenyAndWhitelist(t *testing.T) {
	var calls atomic.Int64
	up := newToolUpstream(t, func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		writeToolOK(w, r)
	})
	callers := []map[string]any{
		toolCallerWire("no-tools", "ck-none", nil, 0, nil),
		toolCallerWire("search-only", "ck-search", []string{"search"}, 0, nil),
		toolCallerWire("both", "ck-both", []string{"search", "fetch"}, 0, nil),
	}
	gw, _ := newToolGateway(t, up.URL, defaultToolSpecs(up.URL), callers, map[string]float64{"search": 5, "fetch": 5}, nil)
	cases := []struct {
		name, path, key, body string
		status                int
		code                  string
	}{
		{"空 tools 默认拒绝", "/v1/tools/search", "ck-none", `{"query":"hi"}`, 403, "scope_exceeded"},
		{"白名单不含 fetch", "/v1/tools/fetch", "ck-search", `{"url":"https://example.com"}`, 403, "scope_exceeded"},
		{"search 授权放行", "/v1/tools/search", "ck-search", `{"query":"hi"}`, 200, ""},
		{"both 放行 fetch", "/v1/tools/fetch", "ck-both", `{"url":"https://example.com"}`, 200, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			resp := postToolReq(t, gw.URL+tc.path, tc.body, map[string]string{"Authorization": "Bearer " + tc.key})
			if tc.status == 200 {
				raw := readBodyText(t, resp)
				resp.Body.Close()
				if resp.StatusCode != 200 {
					t.Fatalf("status=%d body=%s，期望 200", resp.StatusCode, raw)
				}
				return
			}
			m := readBody(t, resp)
			if resp.StatusCode != tc.status {
				t.Fatalf("status=%d body=%v，期望 %d", resp.StatusCode, m, tc.status)
			}
			_, code, _ := errorFields(t, m)
			if code != tc.code {
				t.Fatalf("code=%q，期望 %q", code, tc.code)
			}
		})
	}
	if calls.Load() != 2 {
		t.Fatalf("上游调用次数=%d，期望 2（只放行 2 个授权请求）", calls.Load())
	}
}

func TestToolForwardsRawBodyAndInjectsUpstreamCredential(t *testing.T) {
	const searchBody = `{"type":"text","results":[{"title":"T","url":"https://example.com"}]}`
	var gotPath, gotMethod, gotAuth, gotAE, gotLeak string
	var gotBody []byte
	up := newToolUpstream(t, func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		gotMethod = r.Method
		gotAuth = r.Header.Get("Authorization")
		gotAE = r.Header.Get("Accept-Encoding")
		gotLeak = r.Header.Get("X-Leak")
		gotBody, _ = io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(searchBody))
	})
	callers := []map[string]any{toolCallerWire("ngas", "ck-fwd", []string{"search"}, 0, nil)}
	gw, srv := newToolGateway(t, up.URL, defaultToolSpecs(up.URL), callers, map[string]float64{"search": 5}, nil)
	reqBody := `{"query":"hello","count":3}`
	resp := postToolReq(t, gw.URL+"/v1/tools/search", reqBody, map[string]string{
		"Authorization":   "Bearer ck-fwd",
		"Accept-Encoding": "br",
		"X-Leak":          "caller-secret",
	})
	raw := readBodyText(t, resp)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status=%d body=%s", resp.StatusCode, raw)
	}
	if resp.Header.Get("X-Gateway-Cost-CNY") != "0.005000" || resp.Header.Get("X-Gateway-Cost-Source") != "estimated" {
		t.Fatalf("成本头 = %q/%q，期望 0.005000/estimated", resp.Header.Get("X-Gateway-Cost-CNY"), resp.Header.Get("X-Gateway-Cost-Source"))
	}
	if resp.Header.Get("X-Gateway-Endpoint") != "search" {
		t.Fatalf("X-Gateway-Endpoint=%q，期望 search", resp.Header.Get("X-Gateway-Endpoint"))
	}
	if raw != searchBody {
		t.Fatalf("响应体被改写: %q", raw)
	}
	if gotPath != "/tools/search" || gotMethod != http.MethodPost {
		t.Fatalf("上游收到 %s %s，期望 POST /tools/search", gotMethod, gotPath)
	}
	if gotAuth != "Bearer "+toolTestKey {
		t.Fatalf("上游 Authorization=%q，期望 Bearer <TEST_TOOL_KEY>", gotAuth)
	}
	if gotAuth == "Bearer ck-fwd" {
		t.Fatal("调用方 key 被转发给上游")
	}
	if gotLeak != "" {
		t.Fatalf("调用方自定义头 X-Leak 被转发: %q", gotLeak)
	}
	if gotAE == "br" {
		t.Fatal("调用方 Accept-Encoding=br 被原样转发")
	}
	if string(gotBody) != reqBody {
		t.Fatalf("上游收到的 body=%q，期望原样 %q", gotBody, reqBody)
	}
	if srv.metrics.Requests("deepseek", "tool:search", "ok") == 0 {
		t.Fatal("成功工具调用应记 metrics ok")
	}
}

func TestToolRequestValidationAndNotFound(t *testing.T) {
	var calls atomic.Int64
	up := newToolUpstream(t, func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		writeToolOK(w, r)
	})
	gw, _ := newToolGateway(t, up.URL, defaultToolSpecs(up.URL), nil, map[string]float64{"search": 5, "fetch": 5}, nil)
	huge := `{"query":"` + strings.Repeat("a", 1<<20) + `"}`
	cases := []struct {
		name, body string
		status     int
		code       string
	}{
		{"超 1MB", huge, 413, "request_too_large"},
		{"数组不是对象", "[]", 400, "invalid_request"},
		{"非 JSON", "not-json", 400, "invalid_request"},
		{"空 body", "", 400, "invalid_request"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			resp := postToolReq(t, gw.URL+"/v1/tools/search", tc.body, nil)
			m := readBody(t, resp)
			if resp.StatusCode != tc.status {
				t.Fatalf("status=%d body=%v，期望 %d", resp.StatusCode, m, tc.status)
			}
			_, code, _ := errorFields(t, m)
			if code != tc.code {
				t.Fatalf("code=%q，期望 %q", code, tc.code)
			}
		})
	}
	if calls.Load() != 0 {
		t.Fatalf("校验拒绝不应打上游，calls=%d", calls.Load())
	}
	gw2, _ := newToolGateway(t, up.URL, nil, nil, map[string]float64{}, nil)
	resp := postToolReq(t, gw2.URL+"/v1/tools/search", `{"query":"hi"}`, nil)
	m := readBody(t, resp)
	if resp.StatusCode != 404 {
		t.Fatalf("无 tools 配置 status=%d body=%v，期望 404", resp.StatusCode, m)
	}
	_, code, _ := errorFields(t, m)
	if code != "tool_not_found" {
		t.Fatalf("code=%q，期望 tool_not_found", code)
	}
}

func parseToolRespError(t *testing.T, raw string) string {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal([]byte(raw), &m); err != nil {
		t.Fatalf("响应不是 JSON: %v（%s）", err, raw)
	}
	_, code, _ := errorFields(t, m)
	return code
}
