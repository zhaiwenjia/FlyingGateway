// 日期: 2026-11-14 16:08:29.717
// 作者: Zhai Wenjia

package server

import (
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/zhaiwenjia/FlyingGateway/internal/codec/chat"
	"github.com/zhaiwenjia/FlyingGateway/internal/codec/messages"
	"github.com/zhaiwenjia/FlyingGateway/internal/codec/responses"
	"github.com/zhaiwenjia/FlyingGateway/internal/core"
	"github.com/zhaiwenjia/FlyingGateway/internal/cost"
	"github.com/zhaiwenjia/FlyingGateway/internal/security"
	"github.com/zhaiwenjia/FlyingGateway/internal/stream"
	"github.com/zhaiwenjia/FlyingGateway/internal/usage"
	"strconv"
)

// 本文件承载客户端侧响应装配与收口（统一 SDD 3.4 出站编码 / 3.7 终止帧 / 5.6 计费）：
// 帧累加器（非流式装配）+ 客户端帧编码器（流式转发）+ 请求级 finally 记账。

// clientEncoder 是客户端侧帧编码器（统一 SDD 3.7「两个帧编码器」）：
// chat ⇒ chat.completion.chunk SSE；responses ⇒ response.* 事件流。
type clientEncoder interface {
	Encode(f stream.Frame) ([]byte, error)
	Finish() ([]byte, error)
	AddDegradation(d core.Degradation)
}

// newClientEncoder 按入站模式选客户端帧编码器。
func newClientEncoder(mode inboundMode, model string) clientEncoder {
	switch mode {
	case modeResponses:
		return responses.NewEventEncoder(model)
	case modeMessages:
		return messages.NewEventEncoder(model)
	default:
		return chat.NewChunkEncoder(model)
	}
}

// reasoningBlock 是一个 thinking 块的流式累积（正文增量 + 块签名）。
// 签名帧（stream.FrameReasoningDelta 的签名帧承载约定：ThinkingSignature 非空、
// Reasoning 为空）收口当前块并落签名 —— 一帧收口一块 ⇒ 多 thinking 块逐块保真，
// 与非流式解析的逐块 core.OutputItem 同形（流式非流式同一出口）。
type reasoningBlock struct {
	parts []string
	sig   string
}

// frameAccumulator 把上游帧装配成规范 Response（非流式返回 / 取消路径估算用）。
type frameAccumulator struct {
	text      strings.Builder
	reasoning []reasoningBlock
	calls     map[string]*core.OutputItem
	callOrder []string
	usage     *core.Usage
	finish    string
}

func newFrameAccumulator() *frameAccumulator {
	return &frameAccumulator{calls: make(map[string]*core.OutputItem)}
}

// add 累加一帧（FrameUsage / FrameDone 携带 usage 与终态；生命周期帧无客户端语义忽略）。
func (a *frameAccumulator) add(f stream.Frame) {
	switch f.Kind {
	case stream.FrameTextDelta:
		a.text.WriteString(f.Text)
	case stream.FrameReasoningDelta:
		// 签名帧（承载约定见 reasoningBlock）：收口当前 thinking 块并落签名
		//（⛔ 不可压平）；已收口的块不再追加正文（后到正文属下一个块）。
		if f.ThinkingSignature != "" {
			if n := len(a.reasoning); n == 0 || a.reasoning[n-1].sig != "" {
				a.reasoning = append(a.reasoning, reasoningBlock{sig: f.ThinkingSignature})
			} else {
				a.reasoning[n-1].sig = f.ThinkingSignature
			}
		}
		if f.Reasoning == "" {
			break
		}
		if n := len(a.reasoning); n == 0 || a.reasoning[n-1].sig != "" {
			a.reasoning = append(a.reasoning, reasoningBlock{})
		}
		last := &a.reasoning[len(a.reasoning)-1]
		last.parts = append(last.parts, f.Reasoning)
	case stream.FrameToolCallArgsDelta:
		key := f.ToolCallID
		if key == "" {
			key = fmt.Sprintf("_auto_%d", len(a.callOrder))
		}
		it, ok := a.calls[key]
		if !ok {
			it = &core.OutputItem{Type: "function_call", ID: f.ToolCallID, CallID: f.ToolCallID}
			a.calls[key] = it
			a.callOrder = append(a.callOrder, key)
		}
		if f.Text != "" {
			it.Name = f.Text
		}
		it.Arguments += f.Arguments
	case stream.FrameUsage:
		if f.Usage != nil {
			a.usage = f.Usage
		}
	case stream.FrameDone:
		if f.Status != "" {
			a.finish = f.Status
		}
		if f.Usage != nil {
			a.usage = f.Usage
		}
	}
}

// result 装配规范 Response（model 用客户端别名 —— 响应体面向调用方）。
//
// ⚠️ 文本部件类型统一 "text"（core 树标准口径）：
//   - 现象：/v1/messages 非流式返回 content:[] 且带「内容部件已丢弃」降级标记，
//     而同请求流式逐帧完整（content_block_delta text 正常）；
//   - 根因：此处曾标 Type:"output_text"（Responses wire 口径），而 messages 编码器
//     按 core 标准只认 "text" ⇒ 收拢出的文本落「不承载部件」分支被丢；
//   - 为什么这么修：core 树部件类型是内部契约（anthropic 适配器与 messages 编解码
//     均产/认 "text"），wire 形的 output_text 只该出现在出口编码层（responses.go
//     编码时转 wire 名）；⛔ 不在 core 树混用 wire 部件名；
//   - 不修会怎样：messages 非流式静默丢正文（只有降级标记提示），且三出口行为不一致
//     （chat/responses 出得来、messages 出不来），端到端排查极易跑偏。
func (a *frameAccumulator) result(model string) *core.Response {
	resp := &core.Response{Model: model, FinishReason: a.finish, Usage: a.usage}
	if a.text.Len() > 0 {
		resp.Text = a.text.String()
		resp.OutputItems = append(resp.OutputItems, core.OutputItem{
			Type:    "message",
			Role:    "assistant",
			Content: []core.ContentPart{{Type: "text", Text: resp.Text}},
		})
	}
	// 逐块装配 reasoning item：ThinkingSignature 落块签名（流式非流式同一出口，
	// ⛔ 不压平、⛔ 不并块丢签）。
	for _, b := range a.reasoning {
		if len(b.parts) == 0 && b.sig == "" {
			continue
		}
		resp.OutputItems = append(resp.OutputItems, core.OutputItem{
			Type:              "reasoning",
			ReasoningText:     strings.Join(b.parts, ""),
			ThinkingSignature: b.sig,
		})
	}
	for _, key := range a.callOrder {
		resp.OutputItems = append(resp.OutputItems, *a.calls[key])
	}
	return resp
}

// ---- 流式写入（SSE；head 惰性写，首帧前失败仍可回退到 JSON 错误响应）----

// writeStreamHead 写 SSE 响应头（统一 SDD 4.3.1 流式形态）。
func writeStreamHead(w http.ResponseWriter, mode inboundMode) {
	h := w.Header()
	h.Set("Content-Type", "text/event-stream")
	h.Set("Cache-Control", "no-cache")
	h.Set("Connection", "keep-alive")
	h.Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)
	flush(w)
}

// writeStreamBytes 写一段 SSE 字节；head 未写则先写（惰性，保证首帧前可回退 JSON 错误）。
func writeStreamBytes(w http.ResponseWriter, b []byte, headWritten *bool, mode inboundMode) error {
	if !*headWritten {
		writeStreamHead(w, mode)
		*headWritten = true
	}
	if _, err := w.Write(b); err != nil {
		return err
	}
	flush(w)
	return nil
}

// flush 刷新响应缓冲（客户端断连时的写失败是断连第三信号）。
func flush(w http.ResponseWriter) {
	_ = http.NewResponseController(w).Flush()
}

// ---- 收口写入 ----

// writeOutcome 写终态响应：非流式 ⇒ EncodeResponse 一次返回；流式 ⇒ 终止帧已在
// runEndpoint 收口（⛔ 不重复写）。
// currentCost 取「这次调用该收多少钱」——**唯一取数口**。
//
// ⚠️ 为什么收口成一个函数：费用要同时出现在响应头、响应体 usage、流式末帧
// 与计费日志四处。各算一遍迟早算出不同值（费率表可能在两次计算之间被热加载），
// 而「同一次调用四个地方金额不一致」是最难解释的对账问题。
func (s *Server) currentCost(h *execHandle) (core.Cost, bool) {
	u := h.finalUsage()
	rates := s.curRates()
	if u == nil || rates == nil {
		return core.Cost{}, false
	}
	return cost.CalculateCost(u, rates.Lookup(h.upstreamModelName()), h.startedAt), true
}

func (s *Server) writeOutcome(w http.ResponseWriter, r *http.Request, h *execHandle, req *core.Request, mode inboundMode, resp *core.Response, degs []core.Degradation, cancelled bool) {
	if req.Stream {
		return // 流式终态由 runEndpoint 的 Finish 收口
	}
	if resp == nil {
		resp = &core.Response{Model: req.Model}
	}
	if resp.Model == "" {
		resp.Model = req.Model
	}
	if resp.ID == "" {
		resp.ID = responseID(mode, h.id)
	}
	resp.Degradations = degs
	if cancelled {
		if resp.Usage == nil {
			resp.Usage = usage.EstimatedFrom(nil)
		}
		resp.Status = core.StatusCancelled
		resp.FinishReason = core.FinishAborted
	}
	var (
		body []byte
		err  error
	)
	switch mode {
	case modeResponses:
		body, err = responses.EncodeResponse(resp)
	case modeMessages:
		body, err = messages.EncodeResponse(resp)
	default:
		body, err = chat.EncodeResponse(resp)
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, string(core.ErrUpstreamError), "encode_failed", security.Redact(err.Error()))
		return
	}
	// 费用响应头（接入契约出口，统一 SDD 5.6）：非流式响应可带费用，下游（如 harness）
	// 直接记账、⛔ 不必翻日志。usage 取 h.finalUsage()（与计费日志**同一取数口** ⇒
	// 头值与日志逐字同值；resp.Usage 不保证在所有收拢路径上回填）。
	// ⚠️ 流式响应头在首帧已发出、费用终值在末帧才知 ⇒ 流式不带费用头（费用以计费
	// 日志 + 末帧 usage 为准，见接入契约）。
	if c, ok := s.currentCost(h); ok {
		w.Header().Set("X-Gateway-Cost-CNY", strconv.FormatFloat(c.CostCNY, 'f', 4, 64))
		w.Header().Set("X-Gateway-Cost-Source", string(c.Source))
		// ⚠️ 2026-11-30（SDD 20261130-user-billing §3.2）：整数微元是**权威口径**，
		// 浮点 CNY 头只为兼容保留。同时把同一个值写进响应体的 usage，
		// 让「只拿 body 的客户端」（如本仓 LLMClient）也能读到，两条路同源。
		w.Header().Set("X-Gateway-Cost-Micros", strconv.FormatInt(c.CostMicros, 10))
		if injected, ierr := injectCostIntoBody(body, c.CostMicros); ierr == nil {
			body = injected
		} else {
			// 注入失败不阻断响应（费用头仍在），但必须留痕：静默失败会让
			// 下游「收不到费用」看起来像「这次免费」。
			s.logger.Warn("费用注入响应体失败", "err", ierr)
		}
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(body)
}

// writeFinalError 写终态错误：流已提交 ⇒ ⛔ 不再写（传输层已收口）；未提交 ⇒ JSON 错误。
// 本地池闸拒绝（token_pool_exhausted）带 Retry-After = 最短等待（统一 SDD 2.3 治理三件套）。
func (s *Server) writeFinalError(w http.ResponseWriter, h *execHandle, detail *core.ErrorDetail) {
	if h.committed() {
		return
	}
	// 本地闸拒绝（token 池 / 契约桶 / 并发位）：分类为 rate_limit 的终态错误带
	// Retry-After = 最短等待（统一 SDD 2.3 治理三件套；hint 由 setRetryAfterHint 记录）。
	if detail != nil && detail.Category == core.ErrRateLimit && h.retryAfterHint() > 0 {
		// 等待信号 F1（⭐ 2026-11-26，NGAS SDD spec-waiting-signal AC-04）：
		// 并发位满等拒绝带 error.wait{phase, retry_after_s} —— 调用方据 phase
		// 区分「在等」与「真失败」；phase 为空 = 老路径无 wait（只增不改）。
		if ph := h.waitPhaseOf(); ph != "" {
			writeRetryAfterWait(w, h.retryAfterHint(), string(detail.Category),
				detail.Code, detail.Message, ph)
		} else {
			writeRetryAfter(w, h.retryAfterHint(), string(detail.Category), detail.Code, detail.Message)
		}
		return
	}
	s.writeDetail(w, detail)
}

// writeDetail 写错误响应（归一化分类对外、原始上游信息进 span / 日志，统一 SDD 7.1）。
func (s *Server) writeDetail(w http.ResponseWriter, detail *core.ErrorDetail) {
	if detail == nil {
		writeError(w, http.StatusInternalServerError, string(core.ErrUpstreamError), "internal", "未知错误")
		return
	}
	status := detail.HTTPStatus
	if status == 0 {
		status = http.StatusInternalServerError
	}
	writeError(w, status, string(detail.Category), detail.Code, detail.Message)
}

// responseID 生成响应 id（chat / responses 两模式前缀区分）。
func responseID(mode inboundMode, clientID string) string {
	if mode == modeResponses {
		return "resp-" + clientID
	}
	return "chatcmpl-" + clientID
}

// ---- 请求级 finally 记账（统一 SDD 6.4 指标 / 7.2 计费边界 / 5.6 费用）----

// finalizeExec 是请求级收口（清理第二道闸，与帧循环 finally 独立、幂等）：
// 上游收口兜底、取消计数与延迟指标、预算记账（计费至取消点 ⛔ 不清零，按调用方口径）、
// 费用落日志、注册表收口。
func (s *Server) finalizeExec(h *execHandle, req *core.Request, caller string, startTime time.Time) {
	h.markUpstreamClosed() // 请求级兜底闸（帧循环闸已收口时幂等无事）
	snap := h.snapshot()
	if snap.CancelReason != "" {
		s.metrics.ObserveCancel(snap.CancelReason)
		if snap.DetectedLatencyMs > 0 {
			s.metrics.ObserveCancelLatency(snap.DetectedLatencyMs)
		}
	}
	if u := h.finalUsage(); u != nil {
		if s.budget != nil {
			// 计费边界：计费至取消点，取消的执行照记已生成用量（统一 SDD 7.2）。
			// 预算按**调用方**累计（调用方 key 与上游令牌解耦后的计费口径）。
			s.budget.Record(caller, u.NormalizedTokens())
		}
		// scope token 预算同口径记实际消耗（Allow 预占、这里落账；R-43 预算闸）。
		s.callers.recordUsage(caller, u.NormalizedTokens())
		if s.curRates() != nil {
			rate := s.curRates().Lookup(h.upstreamModelName())
			c := cost.CalculateCost(u, rate, startTime)
			s.logger.Info("upstream 执行计费",
				"client_request_id", h.id,
				"upstream_model", h.upstreamModelName(),
				"cost_cny", c.CostCNY,
				"cost_source", string(c.Source),
				"usage_estimated", u.Estimated,
			)
		}
	}
	s.cancels.finish(h)
}
