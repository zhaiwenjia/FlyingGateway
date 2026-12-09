// 日期: 2026-12-09 17:21:45.956
// 作者: Zhai Wenjia

package server

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/zhaiwenjia/FlyingGateway/internal/adapter"
	"github.com/zhaiwenjia/FlyingGateway/internal/core"
	"github.com/zhaiwenjia/FlyingGateway/internal/cost"
	gwerrors "github.com/zhaiwenjia/FlyingGateway/internal/errors"
	"github.com/zhaiwenjia/FlyingGateway/internal/registry"
	"github.com/zhaiwenjia/FlyingGateway/internal/routing"
	"github.com/zhaiwenjia/FlyingGateway/internal/security"
	"github.com/zhaiwenjia/FlyingGateway/internal/telemetry"
	"github.com/zhaiwenjia/FlyingGateway/internal/usage"
)

// 本文件承载 Gemini 原生入口（透传，不经翻译 IR）：
//
//	POST /v1beta/models/{model}:generateContent
//	POST /v1beta/models/{model}:streamGenerateContent?alt=sse
//
// 口径（老宅 2026-12-09 定界）：模型在请求发出时已经确定，NGAS 按模型族直接生成原生
// 请求体；网关只保留薄层 —— 鉴权 → 模型→端点 → 调用方 key→供应商 key → 限流/并发 →
// usage 计费 → 原样转发。请求体与响应体逐字转发（不改字段、不重排键、不改 model 名），
// 因此这条路既不构造 core.Request，也不走 codec / adapter 的翻译。
//
// 与 /v1/responses、/v1/messages 的关系：那两条入口目前仍走翻译 IR（IR 删除是后续
// 步骤），本文件不依赖它们，也不被它们依赖 —— 删 IR 时本文件应当零改动。
//
// 路径契约（跨仓，改动前先看 NGAS src/llm/gemini_client.py 的 gemini_base_url）：
// google-genai 会在 base_url 后自行拼 /v1beta，NGAS 因此把 FG 的 base 末尾 /v1、
// /v1beta 剥掉再交给 SDK ⇒ 到网关的路径恒为 /v1beta/models/...。不要在这条路径之外
// 再开同义入口：两个入口 = 两份契约，实测漂移后无从对账。
const (
	// geminiIngressPrefix 是 Gemini 原生入口的路径前缀。
	geminiIngressPrefix = "/v1beta/models/"
	// geminiMethodGenerate 是同步生成动作（路径后缀）。
	geminiMethodGenerate = "generateContent"
	// geminiMethodStream 是流式生成动作（路径后缀）。
	geminiMethodStream = "streamGenerateContent"
	// geminiAPIKeyHeader 是 Gemini 原生鉴权头（8.4 三形态之一）。
	geminiAPIKeyHeader = "x-goog-api-key"
	// maxUpstreamResponseBytes 是非流式上游响应体上限（流式不设上限，边读边转）。
	maxUpstreamResponseBytes = 64 << 20
)

// hopByHopHeaders 是逐跳头（RFC 7230 §6.1）：不透传 —— 连接语义只属于一段连接。
var hopByHopHeaders = []string{
	"Connection", "Keep-Alive", "Proxy-Authenticate", "Proxy-Authorization",
	"Te", "Trailer", "Transfer-Encoding", "Upgrade",
}

// parseGeminiIngressPath 解析 /v1beta/models/{model}:{method}。
//
// 用 LastIndex 切最后一个冒号：模型名本身不含冒号，动作名是固定标识符；从左边切会把
// 带冒号的历史模型名切坏。兼容 models/ 前缀（部分客户端把模型写成 models/xxx）。
func parseGeminiIngressPath(path string) (model, method string, err error) {
	rest, ok := strings.CutPrefix(path, geminiIngressPrefix)
	if !ok || rest == "" {
		return "", "", fmt.Errorf("路径须形如 %s{model}:generateContent（或 :streamGenerateContent）", geminiIngressPrefix)
	}
	idx := strings.LastIndex(rest, ":")
	if idx <= 0 || idx == len(rest)-1 {
		return "", "", fmt.Errorf("路径缺少动作后缀：须形如 %s{model}:generateContent", geminiIngressPrefix)
	}
	model, method = rest[:idx], rest[idx+1:]
	model = strings.TrimPrefix(model, "models/")
	if model == "" || strings.Contains(model, "/") {
		return "", "", fmt.Errorf("模型名 %q 非法：路径参数只接受单个模型标识", rest[:idx])
	}
	switch method {
	case geminiMethodGenerate, geminiMethodStream:
	default:
		return "", "", fmt.Errorf("不支持的 Gemini 动作 %q（只接受 %s / %s）", method, geminiMethodGenerate, geminiMethodStream)
	}
	return model, method, nil
}

// handleGeminiIngress 是 Gemini 原生入口的管线：
// 过载闸 → 路径解析 → 请求体 → 注册表 → 取消登记 → 上下文判定 → 治理 → 执行。
func (s *Server) handleGeminiIngress(w http.ResponseWriter, r *http.Request) {
	startTime := time.Now()

	// 过载闸（与 /v1/* 同口径：护网关自身容量，超限显式 429 背压）。
	if s.maxInFlight > 0 {
		if s.inFlight.Add(1) > s.maxInFlight {
			s.inFlight.Add(-1)
			writeRetryAfterWait(w, time.Second, string(core.ErrRateLimit), "overloaded",
				fmt.Sprintf("网关过载：在途请求已达上限 %d（max-in-flight），请稍后重试", s.maxInFlight),
				"overloaded")
			return
		}
		defer s.inFlight.Add(-1)
	}

	model, method, err := parseGeminiIngressPath(r.URL.Path)
	if err != nil {
		writeGeminiError(w, http.StatusBadRequest, "INVALID_ARGUMENT", err.Error())
		return
	}

	body, err := io.ReadAll(io.LimitReader(r.Body, maxRequestBodyBytes+1))
	if err != nil {
		writeGeminiError(w, http.StatusBadRequest, "INVALID_ARGUMENT", "读取请求体失败: "+security.Redact(err.Error()))
		return
	}
	if len(body) > maxRequestBodyBytes {
		writeGeminiError(w, http.StatusRequestEntityTooLarge, "OUT_OF_RANGE",
			fmt.Sprintf("请求体超过 %d 字节上限", maxRequestBodyBytes))
		return
	}

	// 模型 → 端点（注册表是路由唯一真源，不透传任意模型名）。
	ep, err := s.curReg().Lookup(model)
	if err != nil {
		writeGeminiError(w, http.StatusNotFound, "NOT_FOUND", security.Redact(err.Error()))
		return
	}
	// 入口协议与模型族绑定：Gemini 原生入口只接受 protocol=gemini 的端点。
	// 判据取注册表声明（不从 base_url 猜）；错配是调用方 bug ⇒ 显式 400，不静默跨形状翻译。
	if ep.Protocol != registry.ProtocolGemini {
		writeGeminiError(w, http.StatusBadRequest, "INVALID_ARGUMENT",
			fmt.Sprintf("模型 %q 的端点协议是 %q，不接受 Gemini 原生入口（%s）；请改用与模型族匹配的入口",
				model, ep.Protocol, geminiIngressPrefix))
		return
	}

	// 取消登记（同 id 在途 / 取消终态 ⇒ 409；与 /v1/* 共用同一张注册表）。
	h, err := s.cancels.register(clientRequestID(r))
	if err != nil {
		code := "ABORTED"
		if errors.Is(err, errRequestCancelled) {
			code = "CANCELLED"
		}
		writeGeminiError(w, http.StatusConflict, code, security.Redact(err.Error()))
		return
	}
	caller := callerIdentityOf(r)
	defer s.cancels.finish(h)
	h.setExecTarget(ep.ProviderName, ep.UpstreamModel)

	// 上下文判定：估算口径与 /v1/* 同一条（UTF-8 字节数折半向上取整 ⇒ 保守上界）。
	estInput := (len(body) + 1) / 2
	outCap := geminiMaxOutputTokens(body)
	if outCap <= 0 {
		outCap = ep.MaxOutputTokens
	}
	if err := routing.CheckContext(estInput, outCap, ep.ContextWindow); err != nil {
		w.Header().Set("X-Gateway-Endpoint", ep.Name)
		writeGeminiError(w, http.StatusBadRequest, "OUT_OF_RANGE", security.Redact(err.Error()))
		return
	}

	// 治理（上游请求之前）：scope / 限流 / 预算 / 护栏。护栏文本从原生请求体只读抽取。
	est := int64(estInput + outCap)
	if !s.checkIngressGovernance(w, r, model, ep, est, geminiGuardrailText(body)) {
		return
	}

	stopWatch := s.watchClient(r, h)
	defer stopWatch()

	s.runGeminiIngress(w, r, h, ep, model, method, body, est, caller, startTime)
}

// runGeminiIngress 执行一次上游调用并转发响应。
// 不换端点、不换模型：模型在请求发出时已确定，退避与换模型由 NGAS 负责。
func (s *Server) runGeminiIngress(w http.ResponseWriter, r *http.Request, h *execHandle,
	ep *registry.Endpoint, model, method string, body []byte, est int64, caller string, startTime time.Time) {

	span := s.startGeminiSpan(ep, model, method)
	brk := s.breakerFor(ep.Name)
	if !brk.Allow(time.Now()) {
		detail := gwerrors.New(core.ErrUpstreamError, http.StatusBadGateway, codeEndpointCooling,
			fmt.Sprintf("端点 %q 熔断冷却中，本次请求被拒绝（状态见 /admin/health）", ep.Name))
		s.finishGemini(span, h, ep, model, caller, nil, "failed", detail, startTime)
		s.writeFinalError(w, h, detail)
		return
	}

	// 端点配额（并发位 + 契约桶）：与 /v1/* 同一份 limitGroup（共享组按 limits_group 归并）。
	if group := s.limitGroupFor(ep); group != nil {
		ok, retryAfter, concurrency := group.acquire(est)
		if !ok {
			brk.RecordNeutral(time.Now())
			phase, msg := "rate_limited", fmt.Sprintf("端点 %q 的契约配额超限（预估 %d 归一化 token），请稍后重试", ep.Name, est)
			if concurrency {
				phase = "waiting_for_concurrency"
				msg = fmt.Sprintf("端点 %q 的在途并发已满（concurrency_limit），请稍后重试", ep.Name)
			}
			h.setRetryAfterHint(retryAfter)
			h.setWaitPhase(phase)
			s.observeGemini(ep, model, nil, "failed")
			writeRetryAfterWait(w, retryAfter, string(core.ErrRateLimit), "rate_limit", msg, phase)
			return
		}
		defer group.release()
	}

	// 上游自有令牌（调用方 key 永不发给上游；这里选的是供应商 key）。
	payload, waitHint, detail := buildUpstreamAuth(s.pools, geminiAuthScheme(), ep.CredentialRef, est, s.maxTokenWait)
	if detail != nil {
		if waitHint > 0 {
			h.setRetryAfterHint(waitHint)
			h.setWaitPhase("rate_limited")
		}
		brk.RecordNeutral(time.Now())
		s.finishGemini(span, h, ep, model, caller, nil, "failed", detail, startTime)
		s.writeFinalError(w, h, detail)
		return
	}
	defer payload.release()

	upURL := geminiUpstreamURL(ep, method, r.URL.RawQuery)
	if err := security.ValidateEgressURL(upURL, s.allowLoopback); err != nil {
		detail := gwerrors.New(core.ErrInvalidRequest, http.StatusBadGateway, "egress_denied", security.Redact(err.Error()))
		brk.RecordNeutral(time.Now())
		s.finishGemini(span, h, ep, model, caller, nil, "failed", detail, startTime)
		s.writeFinalError(w, h, detail)
		return
	}

	attemptCtx, cancelAttempt := context.WithTimeout(withUpstreamAuth(h.ctx, payload), secondsToDuration(ep.TimeoutS))
	defer cancelAttempt()

	req, err := http.NewRequestWithContext(attemptCtx, http.MethodPost, upURL, bytes.NewReader(body))
	if err != nil {
		detail := gwerrors.New(core.ErrInvalidRequest, http.StatusBadRequest, "request_build_failed", security.Redact(err.Error()))
		brk.RecordNeutral(time.Now())
		s.finishGemini(span, h, ep, model, caller, nil, "failed", detail, startTime)
		s.writeFinalError(w, h, detail)
		return
	}
	copyForwardHeaders(req.Header, r.Header)
	req.Header.Set("Content-Type", "application/json")

	h.markUpstreamStarted()
	// 走到这里才真正出网（客户端 key 已剥离、供应商 key 由 authTransport 按 ctx 注入）。
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		d := gwerrors.FromTransportError(core.ProviderGemini, err, "")
		if h.isCancelled() || d.Category == core.ErrCancelled {
			d = gwerrors.New(core.ErrCancelled, http.StatusBadGateway, "cancelled", "执行已取消")
			s.finishGemini(span, h, ep, model, caller, nil, "cancelled", d, startTime)
			return
		}
		brk.RecordFailure(time.Now())
		h.markTeardownReason(teardownReasonFor(d))
		s.finishGemini(span, h, ep, model, caller, nil, "failed", d, startTime)
		s.writeFinalError(w, h, d)
		return
	}
	defer resp.Body.Close()

	if h.isCancelled() {
		d := gwerrors.New(core.ErrCancelled, http.StatusBadGateway, "cancelled", "执行已取消")
		s.finishGemini(span, h, ep, model, caller, nil, "cancelled", d, startTime)
		return
	}

	// 上游非 2xx：逐字透传上游状态码与响应体（Gemini 客户端按原生 error 形状解析），
	// 同时按可归因失败记熔断（5xx / 429），不改写成网关错误形状。
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		if resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode >= 500 {
			brk.RecordFailure(time.Now())
		} else {
			brk.RecordNeutral(time.Now())
		}
		copyResponseHeaders(w.Header(), resp.Header)
		w.Header().Set("X-Gateway-Endpoint", ep.Name)
		w.WriteHeader(resp.StatusCode)
		h.markWritten()
		_, _ = w.Write(b)
		d := gwerrors.FromUpstream(core.ProviderGemini, resp.StatusCode, b, resp.Header.Get("X-Request-Id"))
		s.finishGemini(span, h, ep, model, caller, nil, "failed", d, startTime)
		return
	}

	brk.RecordSuccess(time.Now())
	copyResponseHeaders(w.Header(), resp.Header)
	w.Header().Set("X-Gateway-Endpoint", ep.Name)

	if method == geminiMethodStream || strings.Contains(r.URL.RawQuery, "alt=sse") {
		s.copyGeminiStream(w, h, resp)
		u := h.finalUsage()
		d := (*core.ErrorDetail)(nil)
		if h.isCancelled() {
			d = gwerrors.New(core.ErrCancelled, http.StatusBadGateway, "cancelled", "执行已取消")
		}
		s.finishGemini(span, h, ep, model, caller, u, geminiResult(h, d), d, startTime)
		return
	}

	b, err := io.ReadAll(io.LimitReader(resp.Body, maxUpstreamResponseBytes+1))
	if err != nil {
		d := gwerrors.New(core.ErrUpstreamError, http.StatusBadGateway, "upstream_read_failed", security.Redact(err.Error()))
		h.markTeardownReason(reasonUpstreamError)
		s.finishGemini(span, h, ep, model, caller, nil, "failed", d, startTime)
		s.writeFinalError(w, h, d)
		return
	}
	if len(b) > maxUpstreamResponseBytes {
		d := gwerrors.New(core.ErrUpstreamError, http.StatusBadGateway, "upstream_response_too_large",
			fmt.Sprintf("上游响应体超过 %d 字节上限", maxUpstreamResponseBytes))
		s.finishGemini(span, h, ep, model, caller, nil, "failed", d, startTime)
		s.writeFinalError(w, h, d)
		return
	}
	u := geminiUsageOf(b)
	h.setFinalUsage(u)
	// 费用只走 X-Gateway-Cost-CNY + 计费日志，不往响应体注入：Gemini 原生形状里 usage 叫
	// usageMetadata，硬塞顶层 usage 会破坏「原样转发」。
	if c, ok := s.geminiCost(h, ep, startTime); ok {
		w.Header().Set("X-Gateway-Cost-CNY", formatCostYuan(c.CostMicros))
		w.Header().Set("X-Gateway-Cost-Source", string(c.Source))
	}
	w.WriteHeader(http.StatusOK)
	h.markWritten()
	_, _ = w.Write(b)
	s.finishGemini(span, h, ep, model, caller, u, "ok", nil, startTime)
}

// finishGemini 收口一次透传执行：记用量/费用、指标、span（成功 / 失败 / 取消三情形）。
func (s *Server) finishGemini(span *telemetry.Span, h *execHandle, ep *registry.Endpoint,
	model, caller string, u *core.Usage, result string, detail *core.ErrorDetail, start time.Time) {
	s.recordGeminiUsage(h, ep, model, caller, u, start)
	s.observeGemini(ep, model, u, result)
	s.endGeminiSpan(span, h, detail)
}

// geminiResult 把收口状态映射成指标标签。
func geminiResult(h *execHandle, detail *core.ErrorDetail) string {
	if h.isCancelled() || (detail != nil && detail.Category == core.ErrCancelled) {
		return "cancelled"
	}
	if detail != nil {
		return "failed"
	}
	return "ok"
}

// copyGeminiStream 流式：边读边写（每行一次 flush），并顺带抽最后一帧的 usageMetadata。
// 逐字转发 —— 不重编码 SSE、不改 data 内容；只旁路解析 usage 用于计费。
func (s *Server) copyGeminiStream(w http.ResponseWriter, h *execHandle, resp *http.Response) {
	if w.Header().Get("Content-Type") == "" {
		w.Header().Set("Content-Type", "text/event-stream")
	}
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)
	h.markWritten()
	flush(w)

	br := bufio.NewReaderSize(resp.Body, 32<<10)
	var lastUsage *core.Usage
	for {
		line, err := br.ReadBytes('\n')
		if len(line) > 0 {
			if u := geminiUsageFromSSELine(line); u != nil {
				lastUsage = u
			}
			if _, werr := w.Write(line); werr != nil {
				h.trigger(reasonClientDisconnect, false)
				return
			}
			flush(w)
		}
		if err != nil {
			break
		}
		if h.isCancelled() {
			return
		}
	}
	if lastUsage != nil {
		h.setFinalUsage(lastUsage)
	}
}

// geminiUsageFromSSELine 从一行 data: {...} 里抽 usageMetadata（非 data 行 / 非 JSON ⇒ nil）。
func geminiUsageFromSSELine(line []byte) *core.Usage {
	payload := bytes.TrimSpace(line)
	rest, ok := bytes.CutPrefix(payload, []byte("data:"))
	if !ok {
		return nil
	}
	return geminiUsageOf(bytes.TrimSpace(rest))
}

// geminiUsageOf 取响应体顶层 usageMetadata（Gemini 原生驼峰字段）。
func geminiUsageOf(body []byte) *core.Usage {
	if len(body) == 0 || body[0] != '{' {
		return nil
	}
	var top map[string]json.RawMessage
	if err := json.Unmarshal(body, &top); err != nil {
		return nil
	}
	raw, ok := top["usageMetadata"]
	if !ok || len(raw) == 0 || raw[0] != '{' {
		return nil
	}
	return usage.Normalize(core.ProviderGemini, core.APIShapeGeminiNative, raw)
}

// geminiMaxOutputTokens 从原生请求体读 generationConfig.maxOutputTokens（缺省 ⇒ 0）。
// 只读，不改请求体。
func geminiMaxOutputTokens(body []byte) int {
	var top struct {
		GenerationConfig struct {
			MaxOutputTokens int `json:"maxOutputTokens"`
		} `json:"generationConfig"`
	}
	if err := json.Unmarshal(body, &top); err != nil {
		return 0
	}
	return top.GenerationConfig.MaxOutputTokens
}

// geminiGuardrailText 只读抽取请求文本供护栏校验（systemInstruction + contents 的 text 部件）。
// 图片 / 函数调用参数不参与（与 /v1/* 的 guardrailText 同口径：只看文本）。
func geminiGuardrailText(body []byte) string {
	var top struct {
		SystemInstruction struct {
			Parts []struct {
				Text string `json:"text"`
			} `json:"parts"`
		} `json:"systemInstruction"`
		Contents []struct {
			Parts []struct {
				Text string `json:"text"`
			} `json:"parts"`
		} `json:"contents"`
	}
	if err := json.Unmarshal(body, &top); err != nil {
		return ""
	}
	var b strings.Builder
	for _, p := range top.SystemInstruction.Parts {
		b.WriteString(p.Text)
	}
	for _, c := range top.Contents {
		for _, p := range c.Parts {
			b.WriteString(p.Text)
		}
	}
	return b.String()
}

// geminiUpstreamURL 拼上游 URL：{base_url}/models/{upstream_model}:{method}[?query]。
// upstream_model 由注册表声明（客户端别名与真实上游模型分离）；已带 models/ 前缀则不重复加。
// 入站 query 里剥离 key（Gemini 原生也支持 ?key= 传凭据 ⇒ 不让调用方凭据随 URL 出网）。
func geminiUpstreamURL(ep *registry.Endpoint, method, rawQuery string) string {
	model := ep.UpstreamModel
	if !strings.HasPrefix(model, "models/") {
		model = "models/" + model
	}
	u := strings.TrimRight(ep.BaseURL, "/") + "/" + model + ":" + method
	if q := stripKeyQuery(rawQuery); q != "" {
		u += "?" + q
	}
	return u
}

// stripKeyQuery 去掉 query 里的 key 参数（其余原样保留，如 alt=sse）。
func stripKeyQuery(rawQuery string) string {
	if rawQuery == "" || !strings.Contains(rawQuery, "key=") {
		return rawQuery
	}
	parts := strings.Split(rawQuery, "&")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		if p == "key" || strings.HasPrefix(p, "key=") {
			continue
		}
		if p != "" {
			out = append(out, p)
		}
	}
	return strings.Join(out, "&")
}

// copyForwardHeaders 复制入站头到出站请求，剥掉三类：
//   - 逐跳头（连接语义不外溢）；
//   - 调用方凭据（Authorization / x-goog-api-key）—— 凭据隔离：调用方 key 只做网关
//     鉴权，供应商 key 由 authTransport 按 ctx 注入，两者永不混用；
//   - 外部身份类 header（伪造身份直通会绕过下游授权，与 callers.wrap 同一份清单）。
func copyForwardHeaders(dst, src http.Header) {
	for k, vs := range src {
		if isHopByHop(k) {
			continue
		}
		switch strings.ToLower(k) {
		case "authorization", geminiAPIKeyHeader, "host", "content-length":
			continue
		}
		if isIdentityHeader(k) {
			continue
		}
		for _, v := range vs {
			dst.Add(k, v)
		}
	}
}

// isHopByHop 判断逐跳头（大小写不敏感）。
func isHopByHop(name string) bool {
	for _, h := range hopByHopHeaders {
		if strings.EqualFold(name, h) {
			return true
		}
	}
	return false
}

// isIdentityHeader 判断是否外部身份类头（与 caller.go 的 identityHeaders 同一份清单）。
func isIdentityHeader(name string) bool {
	for _, h := range identityHeaders {
		if strings.EqualFold(name, h) {
			return true
		}
	}
	return false
}

// copyResponseHeaders 复制上游响应头（剥逐跳头；Content-Length 由本层 Write 决定）。
func copyResponseHeaders(dst, src http.Header) {
	for k, vs := range src {
		if isHopByHop(k) || strings.EqualFold(k, "Content-Length") {
			continue
		}
		for _, v := range vs {
			dst.Add(k, v)
		}
	}
}

// geminiAuthScheme 是 Gemini 的上游鉴权形态（x-goog-api-key 头，无前缀）。
// 与 adapter.geminiAdapter.AuthScheme 同口径 —— 这里是薄层，不构造适配器实例。
func geminiAuthScheme() adapter.AuthScheme {
	return adapter.AuthScheme{HeaderName: geminiAPIKeyHeader}
}

// checkIngressGovernance 是透传入口的治理（与 /v1/* 的 checkGovernance 同口径，
// 差别只在「请求是原生 body」⇒ 模型名与护栏文本由调用方先抽好传入）。
func (s *Server) checkIngressGovernance(w http.ResponseWriter, r *http.Request, model string,
	ep *registry.Endpoint, est int64, guardText string) bool {
	caller := callerIdentityOf(r)

	if ce := callerEntryOf(r); ce != nil {
		if reason := ce.scopeCheck(model, ep.Name, est); reason != "" {
			s.callers.audit(caller, model+"@"+ep.Name, "deny", reason, clientRequestID(r))
			writeGeminiError(w, http.StatusForbidden, "PERMISSION_DENIED", reason)
			return false
		}
		s.callers.audit(caller, model+"@"+ep.Name, "allow", "in scope", clientRequestID(r))
	}

	if s.bucket != nil {
		if ok, retryAfter := s.bucket.Allow(est); !ok {
			writeRetryAfterWait(w, retryAfter, string(core.ErrRateLimit), "rate_limit",
				fmt.Sprintf("token 级限流超限（预估 %d 归一化 token），请稍后重试", est), "rate_limited")
			return false
		}
	}
	if ce := callerEntryOf(r); ce != nil && ce.rl != nil {
		if ok, retryAfter := ce.rl.Allow(est); !ok {
			writeRetryAfterWait(w, retryAfter, string(core.ErrRateLimit), "rate_limit",
				fmt.Sprintf("调用方契约配额超限（预估 %d 归一化 token），请稍后重试", est), "rate_limited")
			return false
		}
	}
	if s.budget != nil {
		if err := s.budget.Allow(caller, est); err != nil {
			writeGeminiError(w, http.StatusTooManyRequests, "RESOURCE_EXHAUSTED", security.Redact(err.Error()))
			return false
		}
	}
	if s.guardrail != nil {
		if err := s.guardrail.Check(r.Context(), guardText); err != nil {
			writeGeminiError(w, http.StatusForbidden, "PERMISSION_DENIED", security.Redact(err.Error()))
			return false
		}
	}
	return true
}

// geminiCost 取本次调用的费用（唯一取数口：响应头与计费日志同源同值）。
func (s *Server) geminiCost(h *execHandle, ep *registry.Endpoint, start time.Time) (core.Cost, bool) {
	u := h.finalUsage()
	rates := s.curRates()
	if u == nil || rates == nil {
		return core.Cost{}, false
	}
	return cost.CalculateCost(u, rates.Lookup(ep.UpstreamModel), start), true
}

// recordGeminiUsage 记用量与费用（与 finalizeExec 同口径：预算 / scope 预算 / 计费日志）。
func (s *Server) recordGeminiUsage(h *execHandle, ep *registry.Endpoint, _ string, caller string, u *core.Usage, start time.Time) {
	if u == nil {
		return
	}
	if s.budget != nil {
		s.budget.Record(caller, u.NormalizedTokens())
	}
	s.callers.recordUsage(caller, u.NormalizedTokens())
	if s.curRates() == nil {
		return
	}
	c := cost.CalculateCost(u, s.curRates().Lookup(ep.UpstreamModel), start)
	s.logger.Info("upstream 执行计费",
		"client_request_id", h.id,
		"upstream_model", ep.UpstreamModel,
		"cost_cny", c.CostCNY,
		"cost_source", string(c.Source),
		"usage_estimated", u.Estimated,
	)
}

// observeGemini 记上游执行指标（与 observeExec 同口径，差别只在请求是原生 body）。
func (s *Server) observeGemini(ep *registry.Endpoint, model string, u *core.Usage, result string) {
	s.metrics.ObserveRequest(ep.ProviderName, model, result)
	if u == nil {
		s.metrics.ObserveUsage(true)
		return
	}
	s.metrics.ObserveTokens("input", u.InputTokens)
	s.metrics.ObserveTokens("output", u.OutputTokens)
	s.metrics.ObserveUsage(u.Estimated)
	s.metrics.ObserveCache(u.CacheReadTokens, u.CacheWriteTokens)
}

// startGeminiSpan 建本次透传执行的 span（统一 SDD 6.2：一次上游执行一个 CLIENT span）。
func (s *Server) startGeminiSpan(ep *registry.Endpoint, model, method string) *telemetry.Span {
	span := s.tracer.Start(telemetry.OperationChat)
	span.SetAttr(telemetry.AttrProviderName, ep.ProviderName)
	span.SetAttr(telemetry.AttrRequestModel, model)
	span.SetAttr(telemetry.AttrResponseModel, ep.UpstreamModel)
	span.SetAttr(telemetry.AttrGatewayProvider, ep.ProviderName)
	span.SetAttr(telemetry.AttrGatewayShape, string(adapter.ShapeGeminiNative))
	span.SetAttr(telemetry.AttrGatewayDetectConfidence, core.ConfidenceHigh.String())
	if method == geminiMethodStream {
		span.SetAttr(telemetry.AttrRequestStream, true)
	}
	return span
}

// endGeminiSpan 落终态属性并结束 span（成功 / 失败 / 取消三情形，与 /v1/* 同口径）。
func (s *Server) endGeminiSpan(span *telemetry.Span, h *execHandle, detail *core.ErrorDetail) {
	if span == nil {
		return
	}
	switch {
	case detail != nil && detail.Category == core.ErrCancelled:
		s.applyCancelToSpan(span, h)
		span.SetAttr(telemetry.AttrResponseStatus, telemetry.ResponseCancelled)
		span.SetAttr(telemetry.AttrFinishReasons, []string{"error"})
	case detail != nil:
		s.applyDetailToSpan(span, h, detail)
	default:
		span.SetAttr(telemetry.AttrResponseStatus, telemetry.ResponseCompleted)
		span.SetStatus(telemetry.SpanUnset)
	}
	applyUsageToSpan(span, h.finalUsage())
	s.finishSpan(span, h)
}

// writeGeminiError 写 Gemini 原生错误形状：{"error":{"code":<http>,"message":...,"status":<gRPC 名>}}。
// 与 /v1/* 的 OpenAI 形 errorOut 不同：google-genai 按 code(int) / status 解析，
// 复用 OpenAI 形会让 SDK 抛「unexpected response」而不是可读错误。
func writeGeminiError(w http.ResponseWriter, httpStatus int, grpcStatus, message string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(httpStatus)
	_ = json.NewEncoder(w).Encode(map[string]any{
		"error": map[string]any{
			"code":    httpStatus,
			"message": message,
			"status":  grpcStatus,
		},
	})
}
