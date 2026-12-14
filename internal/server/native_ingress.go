// 日期: 2026-12-09 18:27:27.814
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
	"strconv"
	"strings"
	"time"

	"github.com/zhaiwenjia/FlyingGateway/internal/core"
	"github.com/zhaiwenjia/FlyingGateway/internal/cost"
	gwerrors "github.com/zhaiwenjia/FlyingGateway/internal/errors"
	"github.com/zhaiwenjia/FlyingGateway/internal/registry"
	"github.com/zhaiwenjia/FlyingGateway/internal/routing"
	"github.com/zhaiwenjia/FlyingGateway/internal/security"
	"github.com/zhaiwenjia/FlyingGateway/internal/telemetry"
	"github.com/zhaiwenjia/FlyingGateway/internal/usage"
)

// 本文件是 **原生入口透传引擎**（Responses / Messages 共用；Gemini 见 gemini_ingress.go）。
//
// 口径（老宅 2026-12-09 定界）：模型在请求发出时已确定，NGAS 按模型族直接生成原生请求体；
// 网关只做薄层 —— 鉴权 → 模型→端点 → 调用方 key→供应商 key → 限流/并发 → usage 计费 →
// 原样转发。**唯一改写的字段是请求体的 model**（别名 → upstream_model，上游不认识别名）；
// 其余字段与整段响应逐字保留（用 json.RawMessage 承载值，不重编码标量）。
//
// ⚠️ 与 /v1/chat/completions 的区别：chat 入口仍走翻译 IR（adapter + codec），
// 它是第 2 步要删的最后一条 IR 路径；本引擎不依赖 codec / adapter / core.Request。

// nativeFlavor 描述一个原生入口的协议差异（引擎与协议解耦的唯一接口）。
type nativeFlavor struct {
	// protocol 是注册表声明的上游协议（入口只接受该协议的端点）。
	protocol string
	// shape 是 usage 归一化的线格式。
	shape core.APIShape
	// label 是 span / 日志里的入口名。
	label string
	// parse 从入站体抽治理字段（模型别名、是否流式）。
	parse func(body []byte) (model string, stream bool, err error)
	// rewrite 把请求体的 model 改写为 upstream_model，其余字段逐字保留。
	rewrite func(body []byte, upstream string) ([]byte, error)
	// maxOut 取请求声明的输出上限（0 = 未声明，回落到端点配置）。
	maxOut func(body []byte) int
	// urlOf 拼上游地址（base_url 已含版本段，如 /v1）。
	urlOf func(ep *registry.Endpoint) string
	// usageOf 从一段 JSON（整段响应或单帧 SSE data）里取 usage 原文；无 ⇒ nil。
	usageOf func(body []byte) json.RawMessage
	// costPath 回答「cost_yuan 该写到哪个路径」：整段响应（stream=false）或
	// 单帧 SSE（stream=true）。返回 nil = 这一帧不是写费用的位置（如 message_start）。
	// 为什么放在 flavor 里：三个协议的 usage 位置不同，而引擎只该认识统一的接口。
	costPath func(data []byte, stream bool) []string
	// errOut 按协议写错误响应（各家的 error 形状不同，⛔ 不混用）。
	errOut func(w http.ResponseWriter, status int, code, message string)
}

// handleNativeIngress 是原生入口的统一管线：
// 过载闸 → 解析 → 注册表 → 协议校验 → 改写 → 取消登记 → 上下文判定 → 治理 → 执行。
func (s *Server) handleNativeIngress(w http.ResponseWriter, r *http.Request, f nativeFlavor) {
	startTime := time.Now()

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

	body, err := io.ReadAll(io.LimitReader(r.Body, maxRequestBodyBytes+1))
	if err != nil {
		f.errOut(w, http.StatusBadRequest, "invalid_request", "读取请求体失败: "+security.Redact(err.Error()))
		return
	}
	if len(body) > maxRequestBodyBytes {
		f.errOut(w, http.StatusRequestEntityTooLarge, "request_too_large",
			fmt.Sprintf("请求体超过 %d 字节上限", maxRequestBodyBytes))
		return
	}

	model, stream, err := f.parse(body)
	if err != nil {
		f.errOut(w, http.StatusBadRequest, "invalid_request", security.Redact(err.Error()))
		return
	}

	ep, err := s.curReg().Lookup(model)
	if err != nil {
		f.errOut(w, http.StatusNotFound, "model_not_found", security.Redact(err.Error()))
		return
	}
	// 入口协议与模型族绑定：判据取注册表声明（⛔ 不从 base_url 猜）。
	if ep.Protocol != f.protocol {
		f.errOut(w, http.StatusBadRequest, "ingress_protocol_mismatch",
			fmt.Sprintf("模型 %q 的端点协议是 %q，不接受 %s 入口（%s）", model, ep.Protocol, f.label, f.protocol))
		return
	}

	upstreamBody, err := f.rewrite(body, ep.UpstreamModel)
	if err != nil {
		f.errOut(w, http.StatusBadRequest, "invalid_request", security.Redact(err.Error()))
		return
	}

	h, err := s.cancels.register(clientRequestID(r))
	if err != nil {
		code := "request_in_flight"
		if errors.Is(err, errRequestCancelled) {
			code = "request_cancelled"
		}
		f.errOut(w, http.StatusConflict, code, security.Redact(err.Error()))
		return
	}
	caller := callerIdentityOf(r)
	defer s.cancels.finish(h)
	h.setExecTarget(ep.ProviderName, ep.UpstreamModel)

	// 上下文判定与限流的输入估算：**只算文本内容**（UTF-8 字节数折半向上取整 ⇒ 保守上界）。
	// ⚠️【修复 2026-12-09】不能拿整段 body 的字节数当输入用量：
	// 现象：caller 配额/预算用例实测「每请求预估 13」变成 4000+，首发即 403/429。
	// 根因：JSON 键名、标点、model 名等骨架占了 body 的大头，把它们算成 token 会让
	// 每个请求都被高估十几倍 ⇒ 配额被系统性提前扣穿。
	// 为什么不这么修：单纯改测试配额会把「估算口径错」掩盖成「测试参数不够大」。
	// 不修会怎样：所有调用方的配额与预算按 10 倍以上速度消耗，线上表现为「配额莫名用尽」。
	guardText := nativeGuardText(body)
	estInput := (len(guardText) + 1) / 2
	outCap := f.maxOut(body)
	if outCap <= 0 {
		outCap = ep.MaxOutputTokens
	}
	if err := routing.CheckContext(estInput, outCap, ep.ContextWindow); err != nil {
		w.Header().Set("X-Gateway-Endpoint", ep.Name)
		f.errOut(w, http.StatusBadRequest, "context_exceeded", security.Redact(err.Error()))
		return
	}

	// 调用方在途并发位：放在限流 / 预算之前 —— 被并发拒绝的请求不得消耗配额；
	// defer 归还，覆盖流式 / 取消 / 错误 / 断连四类出口。
	releaseCaller, ok := acquireCallerConcurrency(w, r)
	if !ok {
		return
	}
	defer releaseCaller()

	est := int64(estInput + outCap)
	if !s.checkIngressGovernance(w, r, model, ep, est, guardText, f.errOut) {
		return
	}

	stopWatch := s.watchClient(r, h)
	defer stopWatch()

	s.runNativeIngress(w, r, h, ep, f, model, upstreamBody, est, stream, caller, startTime)
}

// nativeGuardText 只读抽取请求文本供护栏校验（两种原生体都把文本放在字符串叶子节点上）。
// ⚠️ 这里刻意不按协议精确解析：护栏只需要「是否命中正则」，抽宽一点不会漏检，
// 而按协议精确解析会让两个入口各欠一份解析器（且新增协议时忘记接）。
func nativeGuardText(body []byte) string {
	var b strings.Builder
	collectJSONText(body, &b)
	return b.String()
}

// collectJSONText 深度遍历 JSON，把所有字符串值拼起来（只读，不改原体）。
func collectJSONText(raw json.RawMessage, b *strings.Builder) {
	if len(raw) == 0 {
		return
	}
	switch raw[0] {
	case '{':
		var m map[string]json.RawMessage
		if json.Unmarshal(raw, &m) != nil {
			return
		}
		for _, v := range m {
			collectJSONText(v, b)
		}
	case '[':
		var arr []json.RawMessage
		if json.Unmarshal(raw, &arr) != nil {
			return
		}
		for _, v := range arr {
			collectJSONText(v, b)
		}
	case '"':
		var s string
		if json.Unmarshal(raw, &s) == nil {
			b.WriteString(s)
		}
	}
}

// runNativeIngress 执行一次上游调用并转发响应（⛔ 不换端点、⛔ 不换模型）。
func (s *Server) runNativeIngress(w http.ResponseWriter, r *http.Request, h *execHandle,
	ep *registry.Endpoint, f nativeFlavor, model string, body []byte, est int64,
	stream bool, caller string, startTime time.Time) {

	span := s.startNativeSpan(ep, model, f.label, stream)
	brk := s.breakerFor(ep.Name)
	if !brk.Allow(time.Now()) {
		detail := gwerrors.New(core.ErrUpstreamError, http.StatusBadGateway, codeEndpointCooling,
			fmt.Sprintf("端点 %q 熔断冷却中，本次请求被拒绝（状态见 /admin/health）", ep.Name))
		s.finishNative(span, h, ep, model, caller, nil, "failed", detail, startTime)
		f.errOut(w, detail.HTTPStatus, detail.Code, detail.Message)
		return
	}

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
			s.observeNative(ep, model, nil, "failed")
			writeRetryAfterWait(w, retryAfter, string(core.ErrRateLimit), "rate_limit", msg, phase)
			return
		}
		defer group.release()
	}

	upURL := f.urlOf(ep)
	if err := security.ValidateEgressURL(upURL, s.allowLoopback); err != nil {
		detail := gwerrors.New(core.ErrInvalidRequest, http.StatusBadGateway, "egress_denied", security.Redact(err.Error()))
		brk.RecordNeutral(time.Now())
		s.finishNative(span, h, ep, model, caller, nil, "failed", detail, startTime)
		s.writeFinalError(w, h, detail)
		return
	}

	// 令牌轮换（原 chat 管线的核心能力，透传层必须保留）：上游 429 且池内还有
	// 未冷却令牌 ⇒ 换下一把重打，上界 = 池内令牌数（每令牌每轮至多一次）。
	// ⛔ 不换端点、不换模型 —— 那是 NGAS 的职责。
	// ⚠️ 2026-12-09：删 execute.go 时轮换一并丢失，tokenpool 四条用例当场红。
	rotations := s.poolSize(ep.CredentialRef)
	var (
		resp    *http.Response
		payload *upstreamAuth
		err     error
	)
	var cancelAttempt context.CancelFunc
	defer func() {
		if cancelAttempt != nil {
			cancelAttempt()
		}
	}()
	for attempt := 0; ; attempt++ {
		var waitHint time.Duration
		var detail *core.ErrorDetail
		payload, waitHint, detail = buildUpstreamAuth(s.pools, nativeAuthScheme(f.protocol), ep.CredentialRef, est, s.maxTokenWait)
		if detail != nil {
			if waitHint > 0 {
				h.setRetryAfterHint(waitHint)
				h.setWaitPhase("rate_limited")
			}
			brk.RecordNeutral(time.Now())
			s.finishNative(span, h, ep, model, caller, nil, "failed", detail, startTime)
			s.writeFinalError(w, h, detail)
			return
		}

		attemptCtx, ca := context.WithTimeout(withUpstreamAuth(h.ctx, payload), secondsToDuration(ep.TimeoutS))
		cancelAttempt = ca
		var req *http.Request
		req, err = http.NewRequestWithContext(attemptCtx, http.MethodPost, upURL, bytes.NewReader(body))
		if err != nil {
			ca()
			payload.release()
			detail := gwerrors.New(core.ErrInvalidRequest, http.StatusBadRequest, "request_build_failed", security.Redact(err.Error()))
			brk.RecordNeutral(time.Now())
			s.finishNative(span, h, ep, model, caller, nil, "failed", detail, startTime)
			s.writeFinalError(w, h, detail)
			return
		}
		copyForwardHeaders(req.Header, r.Header)
		req.Header.Set("Content-Type", "application/json")
		// 流式必须显式声明：不声明时部分上游会按非流式回整包。
		if stream {
			req.Header.Set("Accept", "text/event-stream")
		}

		h.markUpstreamStarted()
		resp, err = http.DefaultClient.Do(req)
		if err != nil {
			ca()
			payload.release()
			d := gwerrors.FromTransportError(core.ProviderUnknown, err, "")
			if h.isCancelled() || d.Category == core.ErrCancelled {
				d = gwerrors.New(core.ErrCancelled, http.StatusBadGateway, "cancelled", "执行已取消")
				s.finishNative(span, h, ep, model, caller, nil, "cancelled", d, startTime)
				return
			}
			brk.RecordFailure(time.Now())
			h.markTeardownReason(teardownReasonFor(d))
			s.finishNative(span, h, ep, model, caller, nil, "failed", d, startTime)
			s.writeFinalError(w, h, d)
			return
		}
		if resp.StatusCode == http.StatusTooManyRequests && attempt < rotations && s.poolHasUncool(ep.CredentialRef) {
			ca()
			payload.release()
			_ = resp.Body.Close()
			continue
		}
		break
	}
	defer payload.release()
	if err != nil {
		d := gwerrors.FromTransportError(core.ProviderUnknown, err, "")
		if h.isCancelled() || d.Category == core.ErrCancelled {
			d = gwerrors.New(core.ErrCancelled, http.StatusBadGateway, "cancelled", "执行已取消")
			s.finishNative(span, h, ep, model, caller, nil, "cancelled", d, startTime)
			return
		}
		brk.RecordFailure(time.Now())
		h.markTeardownReason(teardownReasonFor(d))
		s.finishNative(span, h, ep, model, caller, nil, "failed", d, startTime)
		s.writeFinalError(w, h, d)
		return
	}
	// 上游响应体关闭即「上游已收口」：defer 里先关 body 再落标记。
	// ⚠️【修复 2026-12-09】不标记会让取消快照的 gateway.cancel.upstream_closed 永远 false
	// （实测 TestSC1 直接红）—— 该字段是「真的关了上游」的唯一证据，缺了它 SC-3/SC-8 无从判断。
	// 根因：标记原先写在 chat 管线的帧循环 finally 里，透传引擎另写一份时漏了。
	defer func() {
		_ = resp.Body.Close()
		h.markUpstreamClosed()
	}()

	if h.isCancelled() {
		d := gwerrors.New(core.ErrCancelled, http.StatusBadGateway, "cancelled", "执行已取消")
		s.finishNative(span, h, ep, model, caller, nil, "cancelled", d, startTime)
		return
	}

	// 上游非 2xx：状态码与响应体逐字透传，按可归因失败记熔断。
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
		d := gwerrors.FromUpstream(core.ProviderUnknown, resp.StatusCode, b, resp.Header.Get("X-Request-Id"))
		s.finishNative(span, h, ep, model, caller, nil, "failed", d, startTime)
		return
	}

	brk.RecordSuccess(time.Now())
	copyResponseHeaders(w.Header(), resp.Header)
	w.Header().Set("X-Gateway-Endpoint", ep.Name)

	if stream || strings.Contains(strings.ToLower(resp.Header.Get("Content-Type")), "text/event-stream") {
		streamDetail := s.copyNativeStream(w, h, resp, ep, f, startTime)
		u := h.finalUsage()
		d := streamDetail
		if d != nil {
			// 流内失败（response.failed）也要落收口原因，否则 span 的
			// gateway.cancel.reason 为空、失败在可观测面上被记成正常完成。
			h.markTeardownReason(teardownReasonFor(d))
		}
		if h.isCancelled() {
			d = gwerrors.New(core.ErrCancelled, http.StatusBadGateway, "cancelled", "执行已取消")
		}
		s.finishNative(span, h, ep, model, caller, u, nativeResult(h, d), d, startTime)
		return
	}

	b, err := io.ReadAll(io.LimitReader(resp.Body, maxUpstreamResponseBytes+1))
	if err != nil {
		d := gwerrors.New(core.ErrUpstreamError, http.StatusBadGateway, "upstream_read_failed", security.Redact(err.Error()))
		h.markTeardownReason(reasonUpstreamError)
		s.finishNative(span, h, ep, model, caller, nil, "failed", d, startTime)
		s.writeFinalError(w, h, d)
		return
	}
	if len(b) > maxUpstreamResponseBytes {
		d := gwerrors.New(core.ErrUpstreamError, http.StatusBadGateway, "upstream_response_too_large",
			fmt.Sprintf("上游响应体超过 %d 字节上限", maxUpstreamResponseBytes))
		s.finishNative(span, h, ep, model, caller, nil, "failed", d, startTime)
		s.writeFinalError(w, h, d)
		return
	}
	u := s.usageOfBody(ep, f, b)
	h.setFinalUsage(u)
	// 费用：头（兼容既有消费方）+ 响应体 usage.cost_yuan（与流式同一契约）。
	// ⚠️ 2026-12-09 起不再"只走响应头"：流式拿不到头，两条路径必须给出同一份费用。
	// 注入会改变 body 长度 ⇒ Content-Length 必须按新 body 重设，否则客户端截断。
	if c, ok := s.nativeCost(h, ep, startTime); ok {
		w.Header().Set("X-Gateway-Cost-CNY", formatCostYuan(c.CostYuan6))
		w.Header().Set("X-Gateway-Cost-Source", string(c.Source))
		if injected, ok2 := injectCostField(b, f, c.CostYuan6.String(), false); ok2 {
			b = injected
			w.Header().Set("Content-Length", strconv.Itoa(len(b)))
		}
	}
	w.WriteHeader(http.StatusOK)
	h.markWritten()
	_, _ = w.Write(b)
	s.finishNative(span, h, ep, model, caller, u, "ok", nil, startTime)
}

// copyNativeStream 流式：边读边写（每行一次 flush），旁路抽最后一帧 usage。
// 返回值：流内失败事件对应的错误明细（正常终态 ⇒ nil）。
// ⚠️【修复 2026-12-09】response.failed 是**上游失败**，不是正常收口。
// 现象：TestSC8 的 upstream_error 子用例报「未导出 gateway.cancel.reason=upstream_error 的 span」。
// 根因：本函数把 response.failed 与 response.completed 一样当作终态直接返回，
//
//	span 落成 completed、reason 为空 —— 上游明确说失败了，网关却记成功。
//
// 不修会怎样：上游失败在可观测面上被记成正常完成，失败率统计永远偏低。
func (s *Server) copyNativeStream(w http.ResponseWriter, h *execHandle, resp *http.Response,
	ep *registry.Endpoint, f nativeFlavor, start time.Time) *core.ErrorDetail {
	h.markStreamed() // 走了流式转发路径 ⇒ 本请求不进非流式总时长指标
	if w.Header().Get("Content-Type") == "" {
		w.Header().Set("Content-Type", "text/event-stream")
	}
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)
	h.markWritten()
	flush(w)

	br := bufio.NewReaderSize(resp.Body, 32<<10)
	var last *core.Usage
	// clientGone 标记「客户端已断开但窗口未到期」：此后只解码计费、不转发。
	clientGone := false
	// ⚠️【修复 2026-12-09】落账必须用 defer，不能放在循环之后。
	// 现象：预算触顶用例实测「第二次仍 200」（TestCallerScopeTokenBudget / TestCallerIdentityFeedsBudget）。
	// 根因：下方终态事件（response.completed / message_stop）命中后直接 return，跳过了循环之后的
	//   setFinalUsage ⇒ 流式请求的 usage 从未落账 ⇒ Record 不执行 ⇒ 预算永远停在 0。
	// 为什么不在 budget.go 里改：Allow 只读已用值、Record 累加实际，本来就是「按结算算」；
	//   改它只会把「用量没记账」掩盖成「预算参数不对」。
	// 不修会怎样：所有流式请求的 token 不计入预算与计费日志（成本与配额都失真）。
	defer func() {
		if last != nil {
			h.setFinalUsage(last)
		}
	}()
	for {
		line, err := br.ReadBytes('\n')
		if len(line) > 0 {
			// ⚠️【修复 2026-12-09】每读一帧必须计数：FramesRead 是「窗口内连接保持打开、
			// 继续解码」的唯一观测量（TestCancelGracePeriodDeferred 断言它 > 2）。
			// 漏调时恒为 0 ⇒ 延迟取消的「继续解码不转发」无法自证（实测该用例直接红）。
			h.noteFrameRead()
			// 费用注入（2026-12-09 老宅：「流式、非流式要一致以元计价」）：
			// 先把本帧用量并进累计量（Anthropic 的输入在 message_start、输出在
			// message_delta；只覆盖会把输入丢掉），再按协议决定这一帧要不要写
			// cost_yuan。值来自与响应头/计费日志同一个 CalculateCost。
			data := sseDataPayload(line)
			if u := s.usageOfBody(ep, f, data); u != nil {
				last = core.MergeUsage(last, u)
				if c, ok := s.costOfUsage(last, ep, start); ok {
					if injected, ok2 := injectCostField(data, f, c.CostYuan6.String(), true); ok2 {
						line = rewriteSSEData(line, injected)
						data = injected
					}
				}
			}
			// ⚠️【修复 2026-12-09】写失败不能立即 return，否则延迟取消窗口整体失效。
			// 现象：TestCancelGracePeriodDeferred 报「执行快照未就绪」——客户端断连后
			//   本函数立刻返回，请求级 finally 把注册表条目收口删除，窗口从未存在。
			// 根因：cancel_grace_period > 0 的语义是「断连后上游保持打开、继续解码与计费、
			//   ⛔ 不向客户端转发」，而这里把「写失败」直接当成执行结束。
			// 为什么这么修：写失败后置 clientGone 继续读，窗口内 isCancelPending() 为真
			//   ⇒ 不转发；窗口到期 h.isCancelled() 为真 ⇒ 退出。
			// 不修会怎样：延迟取消窗口配置形同虚设，且取消路径的持续计费口径失真。
			// ⚠️【修复 2026-12-09】已取消就绝不能再转发（SC-4：tokens_after_cancel 必须为 0）。
			// 现象：countContent 认对 Responses 事件后，SC-4 实测取消后仍收到 1 个内容分片。
			// 根因：取消检查在循环尾部，而写动作在检查之前 —— 取消生效后仍会多写一帧。
			// ⚠️【修复 2026-12-09】可转发判定与「这一帧算不算取消后转发」必须同源：
			// 见 execHandle.beginForward 的完整四段说明（现象 / 根因 / 取舍 / 不修的后果）。
			// 一句话：分两次读状态会让检测前发出的帧被记账成检测后转发。
			forwarded := false
			if !clientGone {
				if allow, afterCancel := h.beginForward(); allow {
					if _, werr := w.Write(line); werr != nil {
						h.trigger(reasonClientDisconnect, false)
						clientGone = true
					} else {
						flush(w)
						// 每转发一帧都要记数：SC-4 断言「取消点前已转发帧」，取消后必须为 0。
						h.noteFrameForwarded(int64((len(line)+1)/2), afterCancel)
						forwarded = true
						// TTFT：第一帧**成功写出并 flush**给客户端 —— 这是调用方实际看见
						// 首字的时刻（起点是入口 startTime，含网关侧排队/取凭据）。
						// noteTTFT 幂等，后续帧调用是 no-op。
						h.noteTTFT(time.Since(start))
					}
				}
			}
			// ⚠️【修复 2026-12-09】必须识别协议终态事件并主动收口。
			// 现象：上游回完 response.completed / message_stop 后不关流（实测假上游按
			// 「回放后挂住」模拟），客户端一直等 EOF ⇒ 挂到 attempt 超时（5s）才结束；
			// 真实上游多数会关流，但「关不关」不是协议承诺，等它就是等运气。
			// 根因：本函数原先只以 Read 返回错误（EOF）作为收口条件。
			// 为什么这么修：终态事件是协议自身的结束信号（Responses 的 response.completed /
			// response.failed / response.incomplete，Messages 的 message_stop）—— 收到即转发完毕；
			// 靠 defer resp.Body.Close() 关闭上游，不额外造帧。
			// 不修会怎样：任何「发完终态但保持连接」的上游都会让请求挂到超时，
			// 表现为「网关偶发 5xx/超时」，而日志里上游其实是成功的。
			if nativeStreamTerminal(data) {
				if nativeStreamFailed(data) {
					return gwerrors.New(core.ErrUpstreamError, http.StatusBadGateway,
						"upstream_stream_failed", "上游流内失败事件（response.failed / error）")
				}
				// ⚠️【修复 2026-12-10】终态行之后必须补一个空行（SSE 事件终止符）。
				// 现象：真实 Web 回合里 NGAS 的 llm.client 记录
				//   `settle-debug ... usage_none=True`，于是结算走「没跑成 ⇒ 全额
				//   退款」分支：既不扣费、也不写 usage_records；裸 curl 却能看到
				//   response.completed 帧，抓包显示正文末尾只有一个 \n。
				// 根因：本函数读到终态事件那一行就 return（见上一条注释「收到即转发
				//   完毕」），而 SSE 的一个事件是「若干字段行 + 一个空行」——空行没
				//   转发 ⇒ openai SDK 的 SSEDecoder 不派发最后一帧 ⇒ 客户端拿不到
				//   response.usage（含 cost_yuan）。
				// 为什么这么修：只补协议要求的**事件终止符**，不加帧、不改 data；且
				//   只在终态行确实转发成功时补（客户端已断开 / 已取消 ⇒ 不补）。
				// 不修会怎样：任何按 SSE 规范解析的客户端都会丢掉终态帧——计费、
				//   预算与用量台账全部失明，且失败是静默的。
				if forwarded {
					_, _ = w.Write([]byte("\n"))
					flush(w)
				}
				return nil
			}
		}
		if err != nil {
			break
		}
		if h.isCancelled() {
			return nil
		}
	}
	return nil
}

// nativeStreamTerminal 判断一帧是否为协议终态事件（收到即表示本条流已结束）。
// 只认两个协议各自的稳定终态名，未知事件一律按「未结束」处理（协议在演进，忽略比猜稳）。
func nativeStreamTerminal(data []byte) bool {
	if len(data) == 0 {
		return false
	}
	var ev map[string]json.RawMessage
	if json.Unmarshal(data, &ev) != nil {
		return false
	}
	var typ string
	if json.Unmarshal(ev["type"], &typ) != nil {
		return false
	}
	switch typ {
	case "response.completed", "response.failed", "response.incomplete", "message_stop":
		return true
	default:
		return false
	}
}

// nativeStreamFailed 判断终态事件是否表示**上游失败**（而非正常收口）。
func nativeStreamFailed(data []byte) bool {
	if len(data) == 0 {
		return false
	}
	var ev map[string]json.RawMessage
	if json.Unmarshal(data, &ev) != nil {
		return false
	}
	var typ string
	if json.Unmarshal(ev["type"], &typ) != nil {
		return false
	}
	return typ == "response.failed" || typ == "error"
}

// sseDataPayload 取 data: 行的负载（非 data 行 ⇒ nil）。
func sseDataPayload(line []byte) []byte {
	payload := bytes.TrimSpace(line)
	rest, ok := bytes.CutPrefix(payload, []byte("data:"))
	if !ok {
		return nil
	}
	rest = bytes.TrimSpace(rest)
	if len(rest) == 0 || rest[0] != '{' {
		return nil
	}
	return rest
}

// finishNative 收口一次透传执行：记用量/费用、指标、span。
func (s *Server) finishNative(span *telemetry.Span, h *execHandle, ep *registry.Endpoint,
	model, caller string, u *core.Usage, result string, detail *core.ErrorDetail, start time.Time) {
	// ⚠️【修复 2026-12-09】span 收口前必须先落「上游已收口」标记。
	// 现象：SC-3 / SC-6 实测 gateway.cancel.upstream_closed = false、detected_latency_ms 缺失。
	// 根因：标记原先只写在 runNativeIngress 的 defer 里，而 defer 在本函数（span 收口）
	//   之后才执行 ⇒ span 落属性时读到的是旧快照。
	// 为什么在这里而不是提前关 body：本函数是「本次执行已结束」的唯一收口点，
	//   markUpstreamClosed 幂等，defer 里再调一次无副作用。
	// 不修会怎样：取消路径的 upstream_closed 与 detected_latency 恒为 false/0，
	//   SC-3/SC-8 的可观测口径整体失真。
	h.markUpstreamClosed()
	s.recordUpstreamUsage(h, ep, model, caller, u, start)
	s.observeNative(ep, model, u, result)
	// TTFT 统一在收口点落观测面（span 属性 + 指标）：finishNative 是两条原生入口
	//（native 与 gemini）流式 / 非流式所有出口的唯一汇聚点，非流式请求没有样本、
	// 这里直接返回。
	s.applyTTFT(span, ep, model, h)
	// 非流式端到端耗时（gateway.nonstream_duration）：只统计没走流式转发路径的请求 ——
	// 走过的已有 TTFT 与 span 起止，再记一遍总时长会把两种形态混进同一个直方图。
	// start 是入口 startTime ⇒ 含鉴权 / 预算 / 限流 / 上游往返 / 响应写出全程。
	if !h.usedStreamPath() {
		// 微秒换算成毫秒（与 TTFT 同一精度口径，避免一处整毫秒截断、一处留小数）。
		s.metrics.ObserveNonStreamDuration(ep.ProviderName, model,
			float64(time.Since(start).Microseconds())/1000)
	}
	s.endNativeSpan(span, h, detail)
}

// applyTTFT 落首帧转发耗时：span 属性 gateway.ttft_ms + 指标 gateway.ttft
// （标签 provider / model，与 gateway_requests_total 同维度可对齐）。
// 语义对齐 OTel gen_ai.server.time_to_first_token，口径有意偏离处见
// docs/20261214-TTFT观测-调研-业界记录口径.md 3.1（首帧转发成功即计样本）。
func (s *Server) applyTTFT(span *telemetry.Span, ep *registry.Endpoint, model string, h *execHandle) {
	ms, ok := h.ttftMs()
	if !ok {
		return
	}
	if span != nil {
		span.SetAttr(telemetry.AttrGatewayTTFTMs, ms)
	}
	s.metrics.ObserveTTFT(ep.ProviderName, model, ms)
}

// nativeCost 取本次调用的费用（唯一取数口：响应头、响应体与计费日志同源同值）。
func (s *Server) nativeCost(h *execHandle, ep *registry.Endpoint, start time.Time) (core.Cost, bool) {
	return s.costOfUsage(h.finalUsage(), ep, start)
}

// costOfUsage 用任意一份用量算费用（流式逐帧注入时用合并后的累计量）。
// ⚠️ 只在这里调 cost.CalculateCost：头 / body / 日志三处必须同源同值，
// 各自算一遍迟早因峰时判定或档位取数不同而分叉。
func (s *Server) costOfUsage(u *core.Usage, ep *registry.Endpoint, start time.Time) (core.Cost, bool) {
	rates := s.curRates()
	if u == nil || rates == nil {
		return core.Cost{}, false
	}
	return cost.CalculateCost(u, rates.Lookup(ep.UpstreamModel), start), true
}

// recordUpstreamUsage 记用量与费用（与 finalizeExec 同口径：预算 / scope 预算 / 计费日志）。
func (s *Server) recordUpstreamUsage(h *execHandle, ep *registry.Endpoint, _ string, caller string, u *core.Usage, start time.Time) {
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
		// 与响应体/响应头同源同值；字符串避免日志消费方再按 float 解析一次。
		"cost_yuan", c.CostYuan6.String(),
		"cost_source", string(c.Source),
		"usage_estimated", u.Estimated,
	)
}

// observeNative 记上游执行指标（与 observeExec 同口径，差别只在请求是原生 body）。
func (s *Server) observeNative(ep *registry.Endpoint, model string, u *core.Usage, result string) {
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

// endNativeSpan 落终态属性并结束 span（成功 / 失败 / 取消三情形，与 /v1/* 同口径）。
func (s *Server) endNativeSpan(span *telemetry.Span, h *execHandle, detail *core.ErrorDetail) {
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

// nativeResult 把收口状态映射成指标标签。
func nativeResult(h *execHandle, detail *core.ErrorDetail) string {
	if h.isCancelled() || (detail != nil && detail.Category == core.ErrCancelled) {
		return "cancelled"
	}
	if detail != nil {
		return "failed"
	}
	return "ok"
}

// startNativeSpan 建本次透传执行的 span（统一 SDD 6.2：一次上游执行一个 CLIENT span）。
func (s *Server) startNativeSpan(ep *registry.Endpoint, model, label string, stream bool) *telemetry.Span {
	span := s.tracer.Start(telemetry.OperationChat)
	span.SetAttr(telemetry.AttrProviderName, ep.ProviderName)
	span.SetAttr(telemetry.AttrRequestModel, model)
	span.SetAttr(telemetry.AttrResponseModel, ep.UpstreamModel)
	span.SetAttr(telemetry.AttrGatewayProvider, ep.ProviderName)
	span.SetAttr(telemetry.AttrGatewayShape, label)
	span.SetAttr(telemetry.AttrGatewayDetectConfidence, core.ConfidenceHigh.String())
	if stream {
		span.SetAttr(telemetry.AttrRequestStream, true)
	}
	return span
}

// nativeAuthScheme 按协议取上游鉴权形态（Messages 走 x-api-key，其余 Bearer）。
//
// ⚠️ Messages 必须同时带 anthropic-version：Anthropic 对该头是**必填**，缺了它上游直接 400。
// 旧 adapter 用 AuthScheme.ExtraHeaders 携带同一份头；透传层不构造适配器 ⇒ 必须在这里补，
// 否则「鉴权过了但版本头缺失」会伪装成上游协议错误（2026-12-09 实测该断言直接红）。
func nativeAuthScheme(protocol string) authScheme {
	if protocol == registry.ProtocolMessages {
		return authScheme{
			HeaderName:   "X-Api-Key",
			ExtraHeaders: map[string]string{"anthropic-version": "2023-06-01"},
		}
	}
	return authScheme{HeaderName: "Authorization", Prefix: "Bearer "}
}

// usageFromPath 按路径取嵌套 JSON 字段（如 ["response","usage"]），取不到 ⇒ nil。
func usageFromPath(body []byte, path ...string) json.RawMessage {
	raw := json.RawMessage(body)
	for _, key := range path {
		var m map[string]json.RawMessage
		if json.Unmarshal(raw, &m) != nil {
			return nil
		}
		next, ok := m[key]
		if !ok {
			return nil
		}
		raw = next
	}
	if len(raw) == 0 || raw[0] != '{' {
		return nil
	}
	return raw
}

// usageOfBody 按端点 provider + flavor 线格式归一 usage（provider 参与各家缓存字段口径）。
func (s *Server) usageOfBody(ep *registry.Endpoint, f nativeFlavor, body []byte) *core.Usage {
	raw := f.usageOf(body)
	if len(raw) == 0 {
		return nil
	}
	provider, err := core.ParseProvider(ep.ProviderName)
	if err != nil {
		provider = core.ProviderUnknown
	}
	return usage.Normalize(provider, f.shape, raw)
}
