// 日期: 2026-12-09 17:24:07.217
// 作者: Zhai Wenjia

package server

import (
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/zhaiwenjia/FlyingGateway/internal/registry"
	"github.com/zhaiwenjia/FlyingGateway/internal/telemetry"
)

// 本文件承载 Gemini 原生入口（gemini_ingress.go）的测试：
//   - 路径解析与 query 清洗（纯函数，钉住跨仓路径契约）；
//   - usage 抽取口径（promptTokenCount / thoughtsTokenCount / cachedContentTokenCount）；
//   - 端到端透传：路径改写 / 供应商 key 注入 / 调用方凭据剥离 / 请求体与响应体逐字不变；
//   - 协议错配、未知模型、上游错误原样透传、流式逐帧转发。

// geminiFakeUpstream 是 Gemini 原生假上游：记录每次请求的路径 / query / 头 / 体，
// 按配置回 JSON 或 SSE。与 server_test.go 的 fakeUpstream 分开 —— 那个固定回
// text/event-stream 的 Responses 帧，Gemini 需要可控的 JSON 与原生 SSE 两种形态。
type geminiFakeUpstream struct {
	mu          sync.Mutex
	paths       []string
	rawQueries  []string
	headers     []http.Header
	bodies      [][]byte
	status      int
	contentType string
	body        string
	stream      []string
}

// setResponse 设非流式响应（状态码 + JSON 体）。
func (f *geminiFakeUpstream) setResponse(status int, body string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.status = status
	f.body = body
	f.stream = nil
}

// setStream 设流式响应（逐块写出并 flush）。
func (f *geminiFakeUpstream) setStream(blocks []string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.status = http.StatusOK
	f.stream = append([]string(nil), blocks...)
	f.contentType = "text/event-stream"
}

func (f *geminiFakeUpstream) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(io.LimitReader(r.Body, 1<<20))
	f.mu.Lock()
	f.paths = append(f.paths, r.URL.Path)
	f.rawQueries = append(f.rawQueries, r.URL.RawQuery)
	f.headers = append(f.headers, r.Header.Clone())
	f.bodies = append(f.bodies, body)
	status := f.status
	if status == 0 {
		status = http.StatusOK
	}
	ct := f.contentType
	if ct == "" {
		ct = "application/json"
	}
	respBody := f.body
	stream := append([]string(nil), f.stream...)
	f.mu.Unlock()

	w.Header().Set("Content-Type", ct)
	w.WriteHeader(status)
	if len(stream) > 0 {
		fl := http.NewResponseController(w)
		for _, block := range stream {
			if _, err := w.Write([]byte(block)); err != nil {
				return
			}
			_ = fl.Flush()
		}
		return
	}
	_, _ = w.Write([]byte(respBody))
}

func (f *geminiFakeUpstream) lastPath() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.paths) == 0 {
		return ""
	}
	return f.paths[len(f.paths)-1]
}

func (f *geminiFakeUpstream) lastQuery() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.rawQueries) == 0 {
		return ""
	}
	return f.rawQueries[len(f.rawQueries)-1]
}

func (f *geminiFakeUpstream) lastHeaders() http.Header {
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.headers) == 0 {
		return http.Header{}
	}
	return f.headers[len(f.headers)-1]
}

func (f *geminiFakeUpstream) lastBody() []byte {
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.bodies) == 0 {
		return nil
	}
	return f.bodies[len(f.bodies)-1]
}

// geminiEnv 是 Gemini 入口的测试环境（真实 TCP 监听 + 真实 HTTP 假上游）。
// export / metrics 暴露观测出口，供 TTFT 等用例断言 span 属性与指标。
type geminiEnv struct {
	t       *testing.T
	up      *geminiFakeUpstream
	srv     *Server
	http    *httptest.Server
	export  *telemetry.InMemoryExporter
	metrics *telemetry.Metrics
}

// geminiUpstreamBody 是默认的非流式上游响应（含 usageMetadata，供 usage 抽取对账）。
const geminiUpstreamBody = `{"candidates":[{"content":{"parts":[{"text":"hi"}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":11,"candidatesTokenCount":7,"thoughtsTokenCount":3}}`

// geminiEP 是 Gemini 端点声明。模型别名与 upstream_model 刻意不同 ——
// 钉住「路径里的模型名被改写成 upstream_model」这条契约。
func geminiEP(base string) epSpec {
	return epSpec{
		name: "gemini-prod", base: base, model: "gemini-2.5-pro", upstreamModel: "gemini-2.5-pro-001",
		provider: "gemini", protocol: registry.ProtocolGemini, credRef: "TEST_KEY_GEMINI",
		ctxWindow: 1048576, maxOut: 65536, priority: 0, timeoutS: 5,
	}
}

// newGeminiEnv 装配测试环境：假上游 → 注册表（eps 拿到假上游 base）→ server.New → 真实监听。
func newGeminiEnv(t *testing.T, eps func(base string) []epSpec, tweak func(o *Options)) *geminiEnv {
	t.Helper()
	t.Setenv("TEST_KEY_GEMINI", "gemini-supplier-key")
	up := &geminiFakeUpstream{body: geminiUpstreamBody}
	upSrv := httptest.NewServer(up)
	t.Cleanup(upSrv.Close)
	reg := writeRegistry(t, eps(upSrv.URL), nil)
	exp := &telemetry.InMemoryExporter{}
	met := telemetry.NewMetrics()
	opts := Options{
		Registry:            reg,
		Tracer:              telemetry.NewTracer(exp),
		Metrics:             met,
		AllowLoopbackEgress: true,
		Logger:              slog.New(slog.NewTextHandler(io.Discard, nil)),
		// 测试脚手架显式开放模式（2026-12-10 起生产默认强制鉴权）。
		AllowAnonymous: true,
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
	return &geminiEnv{t: t, up: up, srv: srv, http: ts, export: exp, metrics: met}
}

// post 发一次请求并读完响应体。
func (e *geminiEnv) post(path, body string, hdr map[string]string) (*http.Response, string) {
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

// TestGeminiStreamRecordsTTFT 钉住第三个入口（/v1beta ...:streamGenerateContent）的
// TTFT 采集：流式第一帧成功转发后必须记一条样本（provider=gemini、model=客户端别名）。
// 判别力（恒假侧）：漏打点 ⇒ count = 0 ⇒ 本用例红。
func TestGeminiStreamRecordsTTFT(t *testing.T) {
	env := newGeminiEnv(t, func(base string) []epSpec { return []epSpec{geminiEP(base)} }, nil)
	env.up.setStream([]string{
		"data: " + `{"candidates":[{"content":{"parts":[{"text":"a"}]}}]}` + "\n\n",
		"data: " + `{"candidates":[{"content":{"parts":[{"text":"b"}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":5,"candidatesTokenCount":9}}` + "\n\n",
	})

	resp, body := env.post("/v1beta/models/gemini-2.5-pro:streamGenerateContent?alt=sse", `{"contents":[]}`, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("状态码期望 200，实际 %d（%s）", resp.StatusCode, body)
	}
	if got := env.metrics.TTFTCount("gemini", "gemini-2.5-pro"); got != 1 {
		t.Fatalf("gateway.ttft 样本数 = %d，期望 1（provider=gemini model=gemini-2.5-pro）", got)
	}
	// 两个指标分开、不混算：流式请求不得进非流式总时长直方图。
	if got := env.metrics.NonStreamDurationCount("gemini", "gemini-2.5-pro"); got != 0 {
		t.Fatalf("流式请求混进了非流式总时长直方图（%d 条），期望 0", got)
	}
	var b strings.Builder
	env.metrics.WritePrometheus(&b)
	want := "gateway_ttft_seconds_count{provider=\"gemini\",model=\"gemini-2.5-pro\"} 1"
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
}

// TestGeminiNonStreamDuration 钉住第三个入口的非流式端到端耗时采集：
// generateContent 一次性 JSON 响应必须记一条 gateway.nonstream_duration 样本。
// 判别力（恒假侧）：漏记 ⇒ count = 0 ⇒ 红。
func TestGeminiNonStreamDuration(t *testing.T) {
	env := newGeminiEnv(t, func(base string) []epSpec { return []epSpec{geminiEP(base)} }, nil)
	resp, body := env.post("/v1beta/models/gemini-2.5-pro:generateContent", `{"contents":[]}`, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("状态码期望 200，实际 %d（%s）", resp.StatusCode, body)
	}
	if got := env.metrics.NonStreamDurationCount("gemini", "gemini-2.5-pro"); got != 1 {
		t.Fatalf("gateway.nonstream_duration 样本数 = %d，期望 1", got)
	}
	if got := env.metrics.TTFTCount("gemini", "gemini-2.5-pro"); got != 0 {
		t.Fatalf("非流式请求混进了 TTFT 直方图（%d 条），期望 0", got)
	}
}

// TestGeminiNonStreamNoTTFT（恒真侧对照）：非流式 generateContent 不得产生 TTFT 样本，
// 与 TestGeminiStreamRecordsTTFT 成对互证（第 22 条：恒真 / 恒假两个样本都要有）。
func TestGeminiNonStreamNoTTFT(t *testing.T) {
	env := newGeminiEnv(t, func(base string) []epSpec { return []epSpec{geminiEP(base)} }, nil)
	resp, body := env.post("/v1beta/models/gemini-2.5-pro:generateContent", `{"contents":[]}`, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("状态码期望 200，实际 %d（%s）", resp.StatusCode, body)
	}
	if got := env.metrics.TTFTCount("gemini", "gemini-2.5-pro"); got != 0 {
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

// TestParseGeminiIngressPath 钉住跨仓路径契约（NGAS 的 SDK 固定发 /v1beta/models/{model}:{action}）。
func TestParseGeminiIngressPath(t *testing.T) {
	cases := []struct {
		path    string
		model   string
		method  string
		wantErr bool
	}{
		{path: "/v1beta/models/gemini-2.5-pro:generateContent", model: "gemini-2.5-pro", method: geminiMethodGenerate},
		{path: "/v1beta/models/gemini-2.5-pro:streamGenerateContent", model: "gemini-2.5-pro", method: geminiMethodStream},
		{path: "/v1beta/models/models/gemini-2.5-pro:generateContent", model: "gemini-2.5-pro", method: geminiMethodGenerate},
		{path: "/v1beta/models/gemini-2.5-pro", wantErr: true},
		{path: "/v1beta/models/:generateContent", wantErr: true},
		{path: "/v1beta/models/gemini-2.5-pro:countTokens", wantErr: true},
		{path: "/v1beta/models/a/b:generateContent", wantErr: true},
		{path: "/v1/models/gemini-2.5-pro:generateContent", wantErr: true},
	}
	for _, c := range cases {
		model, method, err := parseGeminiIngressPath(c.path)
		if c.wantErr {
			if err == nil {
				t.Errorf("%s：期望报错，实际 model=%q method=%q", c.path, model, method)
			}
			continue
		}
		if err != nil {
			t.Errorf("%s：不该报错，实际 %v", c.path, err)
			continue
		}
		if model != c.model || method != c.method {
			t.Errorf("%s：期望 (%s, %s)，实际 (%s, %s)", c.path, c.model, c.method, model, method)
		}
	}
}

// TestGeminiUsageOf 钉住 usage 抽取口径：output = candidates + thoughts（thoughts 独立加项），
// cachedContentTokenCount ⇒ 缓存读、缓存写恒 0（Gemini 缓存按存储计费，不按写入 token）。
func TestGeminiUsageOf(t *testing.T) {
	body := []byte(`{"usageMetadata":{"promptTokenCount":50,"toolUsePromptTokenCount":10,"candidatesTokenCount":100,"thoughtsTokenCount":40,"cachedContentTokenCount":20,"totalTokenCount":200}}`)
	u := geminiUsageOf(body)
	if u == nil {
		t.Fatal("期望解析出 usage，实际 nil")
	}
	if u.InputTokens != 60 || u.OutputTokens != 140 {
		t.Errorf("input/output 期望 60/140，实际 %d/%d", u.InputTokens, u.OutputTokens)
	}
	if u.CacheReadTokens != 20 || u.CacheWriteTokens != 0 {
		t.Errorf("cache read/write 期望 20/0，实际 %d/%d", u.CacheReadTokens, u.CacheWriteTokens)
	}
	// 无 usageMetadata / 非 JSON / 顶层不是对象 ⇒ nil（不猜零值：把「没给」记成 0 用量
	// 会让计费看起来「这次免费」，与「确实零消耗」不可分）。
	for _, bad := range [][]byte{nil, []byte("not-json"), []byte(`{"candidates":[]}`), []byte("[]")} {
		if got := geminiUsageOf(bad); got != nil {
			t.Errorf("输入 %q 期望 nil，实际 %+v", string(bad), got)
		}
	}
}

// TestStripKeyQuery 钉住「调用方凭据不随 URL 出网」：key 参数被剥掉，其余原样保留。
func TestStripKeyQuery(t *testing.T) {
	cases := map[string]string{
		"":                     "",
		"alt=sse":              "alt=sse",
		"alt=sse&key=leak":     "alt=sse",
		"key=leak&alt=sse":     "alt=sse",
		"key=leak":             "",
		"alt=sse&key=leak&x=1": "alt=sse&x=1",
	}
	for in, want := range cases {
		if got := stripKeyQuery(in); got != want {
			t.Errorf("stripKeyQuery(%q) 期望 %q，实际 %q", in, want, got)
		}
	}
}

// TestGeminiIngressForwardsNativeRequest 端到端钉住透传契约：
// 路径改写为 upstream_model、请求体逐字不变、响应体逐字不变、供应商 key 注入。
func TestGeminiIngressForwardsNativeRequest(t *testing.T) {
	env := newGeminiEnv(t, func(base string) []epSpec { return []epSpec{geminiEP(base)} }, nil)
	reqBody := `{"contents":[{"role":"user","parts":[{"text":"你好"}]}],"generationConfig":{"maxOutputTokens":128}}`
	resp, got := env.post("/v1beta/models/gemini-2.5-pro:generateContent", reqBody, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("状态码期望 200，实际 %d（body=%s）", resp.StatusCode, got)
	}
	if want := "/models/gemini-2.5-pro-001:generateContent"; env.up.lastPath() != want {
		t.Errorf("上游路径期望 %q，实际 %q", want, env.up.lastPath())
	}
	if string(env.up.lastBody()) != reqBody {
		t.Errorf("请求体必须逐字转发：期望 %q，实际 %q", reqBody, string(env.up.lastBody()))
	}
	if got != geminiUpstreamBody {
		t.Errorf("响应体必须逐字转发：期望 %q，实际 %q", geminiUpstreamBody, got)
	}
	if k := env.up.lastHeaders().Get("X-Goog-Api-Key"); k != "gemini-supplier-key" {
		t.Errorf("供应商 key 期望 gemini-supplier-key，实际 %q", k)
	}
	if ep := resp.Header.Get("X-Gateway-Endpoint"); ep != "gemini-prod" {
		t.Errorf("X-Gateway-Endpoint 期望 gemini-prod，实际 %q", ep)
	}
}

// TestGeminiIngressStripsCallerCredentials 钉住凭据隔离：
// 调用方带来的 Authorization / x-goog-api-key 一律剥离，上游只看到供应商 key。
func TestGeminiIngressStripsCallerCredentials(t *testing.T) {
	env := newGeminiEnv(t, func(base string) []epSpec { return []epSpec{geminiEP(base)} }, nil)
	_, got := env.post("/v1beta/models/gemini-2.5-pro:generateContent", `{"contents":[]}`, map[string]string{
		"Authorization":  "Bearer caller-key-must-not-leak",
		"X-Goog-Api-Key": "caller-key-must-not-leak",
	})
	if got != geminiUpstreamBody {
		t.Fatalf("响应体期望逐字透传，实际 %q", got)
	}
	h := env.up.lastHeaders()
	if v := h.Get("Authorization"); v != "" {
		t.Errorf("调用方 Authorization 不得出网，实际 %q", v)
	}
	if v := h.Get("X-Goog-Api-Key"); v != "gemini-supplier-key" {
		t.Errorf("x-goog-api-key 期望被替换为供应商 key，实际 %q", v)
	}
}

// TestGeminiIngressStripsKeyQuery 钉住 key 查询参数不出网（其余 query 原样）。
func TestGeminiIngressStripsKeyQuery(t *testing.T) {
	env := newGeminiEnv(t, func(base string) []epSpec { return []epSpec{geminiEP(base)} }, nil)
	if _, _ = env.post("/v1beta/models/gemini-2.5-pro:generateContent?alt=sse&key=leak", `{"contents":[]}`, nil); env.up.lastQuery() != "alt=sse" {
		t.Errorf("上游 query 期望 %q，实际 %q", "alt=sse", env.up.lastQuery())
	}
}

// TestGeminiIngressRejectsProtocolMismatch 钉住入口与模型族绑定：
// responses 协议的端点走 Gemini 原生入口 ⇒ 400，不静默跨形状翻译。
func TestGeminiIngressRejectsProtocolMismatch(t *testing.T) {
	env := newGeminiEnv(t, func(base string) []epSpec {
		return []epSpec{{
			name: "openai-ep", base: base, model: "gpt-x", upstreamModel: "gpt-x",
			provider: "openai", protocol: registry.ProtocolResponses, credRef: "TEST_KEY_GEMINI",
			ctxWindow: 1000, maxOut: 100, priority: 0, timeoutS: 5,
		}}
	}, nil)
	resp, body := env.post("/v1beta/models/gpt-x:generateContent", `{"contents":[]}`, nil)
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("状态码期望 400，实际 %d（body=%s）", resp.StatusCode, body)
	}
	if !strings.Contains(body, "不接受 Gemini 原生入口") {
		t.Errorf("错误信息应说明入口错配，实际 %q", body)
	}
	if env.up.lastPath() != "" {
		t.Errorf("协议错配不得发起上游请求，实际打到 %q", env.up.lastPath())
	}
}

// TestGeminiIngressUnknownModel 钉住「注册表是唯一真源」：列表外模型 ⇒ 404，不打上游。
func TestGeminiIngressUnknownModel(t *testing.T) {
	env := newGeminiEnv(t, func(base string) []epSpec { return []epSpec{geminiEP(base)} }, nil)
	resp, body := env.post("/v1beta/models/no-such-model:generateContent", `{"contents":[]}`, nil)
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("状态码期望 404，实际 %d（body=%s）", resp.StatusCode, body)
	}
	if !strings.Contains(body, "NOT_FOUND") {
		t.Errorf("应为 Gemini 原生错误形状（status=NOT_FOUND），实际 %q", body)
	}
	if env.up.lastPath() != "" {
		t.Errorf("未知模型不得发起上游请求，实际打到 %q", env.up.lastPath())
	}
}

// TestGeminiIngressPassesUpstreamErrorThrough 钉住上游错误原样透传：
// 状态码与原生 error 体都逐字返回（不改成网关的 OpenAI 形错误）。
func TestGeminiIngressPassesUpstreamErrorThrough(t *testing.T) {
	env := newGeminiEnv(t, func(base string) []epSpec { return []epSpec{geminiEP(base)} }, nil)
	upErr := `{"error":{"code":400,"message":"bad request","status":"INVALID_ARGUMENT"}}`
	env.up.setResponse(http.StatusBadRequest, upErr)
	resp, got := env.post("/v1beta/models/gemini-2.5-pro:generateContent", `{"contents":[]}`, nil)
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("状态码期望 400，实际 %d", resp.StatusCode)
	}
	if got != upErr {
		t.Errorf("上游错误体应逐字透传：期望 %q，实际 %q", upErr, got)
	}
}

// TestGeminiIngressStreamsFramesVerbatim 钉住流式透传：SSE 帧逐字转发（不重编码），
// 且 alt=sse 原样带到上游。
func TestGeminiIngressStreamsFramesVerbatim(t *testing.T) {
	env := newGeminiEnv(t, func(base string) []epSpec { return []epSpec{geminiEP(base)} }, nil)
	blocks := []string{
		"data: " + `{"candidates":[{"content":{"parts":[{"text":"a"}]}}]}` + "\n\n",
		"data: " + `{"candidates":[{"content":{"parts":[{"text":"b"}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":5,"candidatesTokenCount":9,"thoughtsTokenCount":1}}` + "\n\n",
	}
	env.up.setStream(blocks)
	resp, got := env.post("/v1beta/models/gemini-2.5-pro:streamGenerateContent?alt=sse", `{"contents":[]}`, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("状态码期望 200，实际 %d", resp.StatusCode)
	}
	if want := strings.Join(blocks, ""); got != want {
		t.Errorf("流式帧应逐字转发：期望 %q，实际 %q", want, got)
	}
	if q := env.up.lastQuery(); q != "alt=sse" {
		t.Errorf("上游 query 期望 alt=sse，实际 %q", q)
	}
	if ct := resp.Header.Get("Content-Type"); !strings.HasPrefix(ct, "text/event-stream") {
		t.Errorf("Content-Type 期望 text/event-stream，实际 %q", ct)
	}
}

// TestGeminiIngressEstimateIgnoresInlineData 钉住 2026-12-10 的输入估算口径：
// 只按请求文本（systemInstruction + contents 的 text 部件）估算，不随 JSON 骨架 /
// inlineData 的 base64 数据膨胀。
//
// 【为什么必须钉住】旧口径 (len(body)+1)/2 会把键名、标点、mimeType 与整段 base64
// 都算成输入 token。本用例的文本只有「你好」6 字节（估算 3），图片数据 8 KiB；
// 旧口径估成 4k+，配上 1000 的 context_window 会被误判 OUT_OF_RANGE（400），
// 而正确口径下 3 + 10 远小于窗口，必须放行并照常转发。
func TestGeminiIngressEstimateIgnoresInlineData(t *testing.T) {
	env := newGeminiEnv(t, func(base string) []epSpec {
		ep := geminiEP(base)
		ep.ctxWindow = 1000
		ep.maxOut = 100
		return []epSpec{ep}
	}, nil)

	inline := strings.Repeat("A", 8<<10) // 模拟 inlineData 的 base64 载荷
	reqBody := `{"contents":[{"role":"user","parts":[{"text":"你好"},{"inlineData":{"mimeType":"image/png","data":"` + inline + `"}}]}],"generationConfig":{"maxOutputTokens":10}}`

	resp, got := env.post("/v1beta/models/gemini-2.5-pro:generateContent", reqBody, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("状态码期望 200（文本仅 3 token，远小于 1000 窗口），实际 %d（body=%s）", resp.StatusCode, got)
	}
	if want := "/models/gemini-2.5-pro-001:generateContent"; env.up.lastPath() != want {
		t.Errorf("上游路径期望 %q，实际 %q", want, env.up.lastPath())
	}
	if string(env.up.lastBody()) != reqBody {
		t.Errorf("请求体必须逐字转发：期望 %q，实际 %q", reqBody, string(env.up.lastBody()))
	}
}

// TestGeminiEstimateInputTextOnly 钉住估算公式本身：只取 systemInstruction +
// contents 的 text，UTF-8 字节数折半向上取整；骨架 / inlineData 不参与。
func TestGeminiEstimateInputTextOnly(t *testing.T) {
	cases := []struct {
		name string
		body string
		want int
	}{
		{"仅 contents 文本", `{"contents":[{"parts":[{"text":"你好"}]}]}`, 3},
		{"system + contents 合并", `{"systemInstruction":{"parts":[{"text":"abc"}]},"contents":[{"parts":[{"text":"de"}]}]}`, 3},
		{"空文本", `{"contents":[]}`, 0},
	}
	for _, c := range cases {
		if got := geminiEstimateInput([]byte(c.body)); got != c.want {
			t.Errorf("%s：期望 %d，实际 %d", c.name, c.want, got)
		}
	}

	// 同一段文本 + 大骨架 / inlineData：估算不得随 body 体积变化。
	inline := strings.Repeat("A", 32<<10)
	big := `{"contents":[{"parts":[{"text":"你好"},{"inlineData":{"mimeType":"image/png","data":"` + inline + `"}}]}],"padding":"` + strings.Repeat("B", 32<<10) + `"}`
	if got, want := geminiEstimateInput([]byte(big)), 3; got != want {
		t.Errorf("大骨架 + inlineData：期望 %d，实际 %d（body 字节数 %d）", want, got, len(big))
	}
	if bodyBased := (len(big) + 1) / 2; bodyBased <= 1000 {
		t.Fatalf("测试样本不够大（按 body 估算仅 %d），无法区分两种口径", bodyBased)
	}
}
