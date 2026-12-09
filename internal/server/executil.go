// 日期: 2026-12-09 18:42:12.409
// 作者: Zhai Wenjia

package server

import (
	"context"
	"crypto/rand"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/zhaiwenjia/FlyingGateway/internal/core"
	gwerrors "github.com/zhaiwenjia/FlyingGateway/internal/errors"
	"github.com/zhaiwenjia/FlyingGateway/internal/registry"
	"github.com/zhaiwenjia/FlyingGateway/internal/security"
	"github.com/zhaiwenjia/FlyingGateway/internal/telemetry"
)

// 本文件承载数据面的**协议无关公共件**：请求关联号、凭据注入传输链、
// 令牌池选令牌、断连检测、熔断/配额组取用、span 收口与错误出口。
//
// ⚠️ 2026-12-09：它们原先散在 execute.go / respond.go（chat 管线文件）里，
// 但真正使用它们的是三条原生透传入口（native_ingress.go / gemini_ingress.go）。
// 抽成独立文件后，chat 管线（含 codec/chat 与 adapter）才能整块删除而不带走公共件。

const (
	// maxRequestBodyBytes 是入站请求体上限（超出 ⇒ 413）。
	maxRequestBodyBytes = 32 << 20
	// clientRequestIDHeader 是客户端提供的本轮唯一标识（未提供则网关生成）。
	clientRequestIDHeader = "X-Client-Request-Id"
	// codeTokenPoolExhausted 是「全部自有令牌受限」的对外错误码（本地池闸、非上游回执）。
	codeTokenPoolExhausted = "token_pool_exhausted"
	// codeEndpointCooling 是「端点熔断冷却中被跳过」的对外错误码（本地熔断闸、非上游回执）。
	codeEndpointCooling = "endpoint_cooling"
)

// clientRequestIDKey 是 ctx 上的关联号键（鉴权中间件统一生成一次，审计与执行共用同一个 id）。
type clientRequestIDKey struct{}

// clientRequestID 取本轮唯一标识：ctx（鉴权中间件统一生成）优先，其次客户端头，都没有则生成。
func clientRequestID(r *http.Request) string {
	if id, ok := r.Context().Value(clientRequestIDKey{}).(string); ok && id != "" {
		return id
	}
	if id := r.Header.Get(clientRequestIDHeader); id != "" {
		return id
	}
	var b [16]byte
	if _, err := rand.Read(b[:]); err == nil {
		return fmt.Sprintf("gw-%x", b[:])
	}
	return fmt.Sprintf("gw-%d", time.Now().UnixNano())
}

// ---- 凭据注入（统一 SDD 8.1 / 8.4）----

// authScheme 是上游鉴权形态（三种：Authorization+Prefix / api-key / x-api-key + ExtraHeaders）。
// 原先借用 adapter.AuthScheme；adapter 随 chat 管线删除后，公共件不能再依赖它。
type authScheme struct {
	HeaderName   string
	Prefix       string
	ExtraHeaders map[string]string
}

// authHeadersKey 是 ctx 上的上游鉴权载荷键（凭据随请求上下文走、请求结束即释放）。
type authHeadersKey struct{}

// upstreamAuth 是一次出站请求的鉴权载荷：注入头 + 上游 429 冷却回调。
type upstreamAuth struct {
	headers map[string]string
	// onRateLimited 在上游回 429 时被调（Retry-After 已解析；0 = 上游未给）。
	onRateLimited func(retryAfter time.Duration)
	// onRetryAfterDownstream 把上游 429 的 Retry-After 回写给客户端。
	onRetryAfterDownstream func(retryAfter time.Duration)
	// onDone 归还「每把 key 的在途并发位」，必须恰好一次（release 包 sync.Once）。
	onDone   func()
	doneOnce sync.Once
}

// release 归还并发位（幂等；未配置每 key 并发时是空操作）。
func (a *upstreamAuth) release() {
	if a == nil || a.onDone == nil {
		return
	}
	a.doneOnce.Do(a.onDone)
}

// authTransport 是出站请求的鉴权头注入点：凭据经 ctx 键携带，不进日志。
type authTransport struct{ base http.RoundTripper }

// RoundTrip 实现 http.RoundTripper。
func (t *authTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	payload, _ := r.Context().Value(authHeadersKey{}).(*upstreamAuth)
	if payload != nil {
		for k, v := range payload.headers {
			r.Header.Set(k, v)
		}
	}
	resp, err := t.base.RoundTrip(r)
	if err == nil && resp != nil && payload != nil && resp.StatusCode == http.StatusTooManyRequests {
		wait := parseRetryAfter(resp.Header.Get("Retry-After"))
		if payload.onRateLimited != nil {
			payload.onRateLimited(wait)
		}
		if payload.onRetryAfterDownstream != nil && wait > 0 {
			payload.onRetryAfterDownstream(wait)
		}
	}
	return resp, err
}

// parseRetryAfter 解析 Retry-After 头（delta-seconds 或 HTTP-date；缺失 / 非法 ⇒ 0）。
func parseRetryAfter(v string) time.Duration {
	v = strings.TrimSpace(v)
	if v == "" {
		return 0
	}
	if secs, err := strconv.ParseInt(v, 10, 64); err == nil {
		if secs < 0 {
			return 0
		}
		return time.Duration(secs) * time.Second
	}
	if t, err := http.ParseTime(v); err == nil {
		if d := time.Until(t); d > 0 {
			return d
		}
	}
	return 0
}

var installOnce sync.Once

// installAuthTransport 把鉴权注入包装进 http.DefaultClient 的传输链（幂等）。
// 保活池参数沿用 2026-11-14 压测结论：每 host 空闲 100、总 200、超时 90s。
func installAuthTransport() {
	installOnce.Do(func() {
		base := http.DefaultClient.Transport
		if base == nil {
			tr := http.DefaultTransport.(*http.Transport).Clone()
			tr.MaxIdleConns = 200
			tr.MaxIdleConnsPerHost = 100
			tr.IdleConnTimeout = 90 * time.Second
			base = tr
		}
		http.DefaultClient.Transport = &authTransport{base: base}
	})
}

// buildUpstreamAuth 从自有令牌池选令牌并按鉴权形态构造鉴权头。
// 全部令牌受限时取等待最短的：等待 ≤ maxWait ⇒ 等满重选；超上限 ⇒ 429（token_pool_exhausted）。
func buildUpstreamAuth(pools *poolManager, scheme authScheme, credentialRef string, est int64, maxWait time.Duration) (*upstreamAuth, time.Duration, *core.ErrorDetail) {
	pool, err := pools.PoolFor(credentialRef)
	if err != nil {
		return nil, 0, gwerrors.New(core.ErrAuth, http.StatusInternalServerError, "credential_unresolved", security.Redact(err.Error()))
	}
	now := time.Now()
	pick := pool.Pick(est, now)
	if !pick.OK {
		if maxWait <= 0 {
			maxWait = DefaultMaxTokenWait
		}
		if pick.Wait > maxWait {
			detail := gwerrors.New(core.ErrRateLimit, http.StatusTooManyRequests, codeTokenPoolExhausted,
				fmt.Sprintf("全部 %d 个自有令牌受限，最短等待 %v 超过上限 %v", pool.Size(), pick.Wait, maxWait))
			return nil, pick.Wait, detail
		}
		time.Sleep(pick.Wait)
		pick = pool.Pick(est, time.Now())
		if !pick.OK {
			detail := gwerrors.New(core.ErrRateLimit, http.StatusTooManyRequests, codeTokenPoolExhausted,
				fmt.Sprintf("全部 %d 个自有令牌受限（最短等待 %v 后仍未恢复）", pool.Size(), pick.Wait))
			return nil, pick.Wait, detail
		}
	}
	if scheme.HeaderName == "" {
		return nil, 0, gwerrors.New(core.ErrAuth, http.StatusInternalServerError, "auth_scheme_missing",
			"未声明鉴权头名（凭证无处注入）")
	}
	hs := make(map[string]string, 1+len(scheme.ExtraHeaders))
	hs[scheme.HeaderName] = scheme.Prefix + pick.Token
	for k, v := range scheme.ExtraHeaders {
		hs[k] = v
	}
	slot := pick.Slot
	payload := &upstreamAuth{
		headers: hs,
		onRateLimited: func(retryAfter time.Duration) {
			if retryAfter <= 0 {
				retryAfter = pools.defaultCooldownFor()
			}
			pool.MarkRateLimited(slot, retryAfter)
		},
		onDone: func() { pool.Release(slot) },
	}
	return payload, 0, nil
}

// withUpstreamAuth 把鉴权载荷挂到执行上下文（authTransport 在出网时注入 + 观测 429）。
func withUpstreamAuth(ctx context.Context, payload *upstreamAuth) context.Context {
	return context.WithValue(ctx, authHeadersKey{}, payload)
}

// ---- 断连检测（watcher + 轮询双路）----

// watchClient 自挂断连检测：walter 监听 ctx 取消，轮询按 DisconnectPollInterval 兜底复查。
func (s *Server) watchClient(r *http.Request, h *execHandle) (stop func()) {
	done := make(chan struct{})
	var once sync.Once
	stop = func() { once.Do(func() { close(done) }) }

	go func() {
		select {
		case <-r.Context().Done():
			h.trigger(reasonClientDisconnect, false)
		case <-done:
		}
	}()
	go func() {
		t := time.NewTicker(s.pollInterval)
		defer t.Stop()
		for {
			select {
			case <-t.C:
				if r.Context().Err() != nil {
					h.trigger(reasonClientDisconnect, false)
					return
				}
			case <-done:
				return
			}
		}
	}()
	return stop
}

// breakerFor 返回端点的熔断器（未知端点名 ⇒ 现造一个默认熔断器，⛔ 不返回 nil）。
func (s *Server) breakerFor(name string) *EndpointBreaker {
	if b, ok := s.breakers[name]; ok {
		return b
	}
	return NewEndpointBreaker(name, 0, 0, 0, s.logger)
}

// limitGroupFor 取端点所属的配额共享组（limits_group 缺省 = 端点名自成组）；无登记 ⇒ nil。
func (s *Server) limitGroupFor(ep *registry.Endpoint) *limitGroup {
	key := ep.LimitsGroup
	if key == "" {
		key = ep.Name
	}
	return s.limitGroups[key]
}

// poolSize 返回端点凭据池的令牌数（轮换上界；解析失败 ⇒ 0）。
func (s *Server) poolSize(credentialRef string) int {
	if s.pools == nil {
		return 0
	}
	p, err := s.pools.PoolFor(credentialRef)
	if err != nil {
		return 0
	}
	return p.Size()
}

// poolHasUncool 返回池内是否仍有未冷却令牌（轮换前提；⛔ 不扣减桶）。
func (s *Server) poolHasUncool(credentialRef string) bool {
	if s.pools == nil {
		return false
	}
	p, err := s.pools.PoolFor(credentialRef)
	if err != nil {
		return false
	}
	return p.HasAvailable(time.Now())
}

// teardownReasonFor 把错误明细映射到收口原因四分类。
func teardownReasonFor(detail *core.ErrorDetail) string {
	if detail != nil && detail.Category == core.ErrTimeout {
		return reasonTimeout
	}
	return reasonUpstreamError
}

// secondsToDuration 秒数（浮点）转 Duration；非正值给保守默认 60s。
func secondsToDuration(s float64) time.Duration {
	if s <= 0 {
		return 60 * time.Second
	}
	return time.Duration(s * float64(time.Second))
}

// ---- span 收口（失败 / 取消 / usage）----

// applyDetailToSpan 把错误明细落 span（失败口径：status=failed、error.type 设、span Error）。
func (s *Server) applyDetailToSpan(span *telemetry.Span, h *execHandle, detail *core.ErrorDetail) {
	span.SetAttr(telemetry.AttrResponseStatus, telemetry.ResponseFailed)
	span.SetAttr(telemetry.AttrFinishReasons, []string{"error"})
	span.SetAttr(telemetry.AttrErrorType, string(detail.Category))
	span.SetStatus(telemetry.SpanError)
	if detail.UpstreamStatus != 0 {
		span.SetAttr("gateway.upstream_status", detail.UpstreamStatus)
	}
	if detail.UpstreamRequestID != "" {
		span.SetAttr("gateway.upstream_request_id", detail.UpstreamRequestID)
	}
	if reason := h.cancelReason(); reason != "" {
		span.SetAttr(telemetry.AttrGatewayCancelReason, reason)
		span.SetAttr(telemetry.AttrGatewayCancelUpstreamClosed, h.snapshot().UpstreamClosed)
	}
}

// applyCancelToSpan 落取消四件套：status=cancelled + span Unset + ⛔ 不设 error.type。
func (s *Server) applyCancelToSpan(span *telemetry.Span, h *execHandle) {
	snap := h.snapshot()
	span.SetAttr(telemetry.AttrGatewayCancelReason, snap.CancelReason)
	span.SetAttr(telemetry.AttrGatewayCancelUpstreamClosed, snap.UpstreamClosed)
	span.SetAttr(telemetry.AttrGatewayCancelTokensAfterCancel, snap.TokensAfterCancel)
	if snap.DetectedLatencyMs > 0 {
		span.SetAttr(telemetry.AttrGatewayCancelDetectedLatency, snap.DetectedLatencyMs)
	}
	if snap.DeferredMs > 0 {
		span.SetAttr(telemetry.AttrGatewayCancelDeferredMs, snap.DeferredMs)
	}
	span.SetStatus(telemetry.SpanUnset)
}

// applyUsageToSpan 落 usage 属性（缓存读写单独计量，不并入 input 重复计）。
func applyUsageToSpan(span *telemetry.Span, u *core.Usage) {
	if u == nil {
		span.SetAttr(telemetry.AttrGatewayUsageEstimated, true)
		return
	}
	span.SetAttr(telemetry.AttrUsageInputTokens, u.InputTokens)
	span.SetAttr(telemetry.AttrUsageOutputTokens, u.OutputTokens)
	span.SetAttr(telemetry.AttrUsageCacheRead, u.CacheReadTokens)
	span.SetAttr(telemetry.AttrUsageCacheCreation, u.CacheWriteTokens)
	span.SetAttr(telemetry.AttrGatewayCacheReadTokens, u.CacheReadTokens)
	span.SetAttr(telemetry.AttrGatewayCacheWriteTokens, u.CacheWriteTokens)
	span.SetAttr(telemetry.AttrGatewayUsageEstimated, u.Estimated)
}

// finishSpan 补流游标后结束 span。
func (s *Server) finishSpan(span *telemetry.Span, h *execHandle) {
	if snap := h.snapshot(); snap.FramesRead > 0 {
		span.SetAttr(telemetry.AttrStreamCursor, snap.FramesRead)
	}
	span.End(s.tracer)
}

// ---- 错误出口 ----

// formatCostYuan 把内部定点费用（core.Yuan6，1 单位 = 0.000001 元）格式化为
// 对外的人民币元字符串（小数点后 6 位，不足补零）。
//
// 对外字段统一用元；内部定点只用于精确累加（浮点累计会偏）。
// ⚠️ 2026-12-09：入参由裸 int64 改为 core.Yuan6 —— 裸整数在调用点看不出单位，
// 换单位时最容易漏改的就是"看起来一样的 int64"。
func formatCostYuan(v core.Yuan6) string {
	return v.String()
}

// flush 刷新响应缓冲（客户端断连时的写失败是断连第三信号）。
func flush(w http.ResponseWriter) {
	_ = http.NewResponseController(w).Flush()
}

// writeFinalError 写终态错误：流已提交 ⇒ 不再写；未提交 ⇒ JSON 错误。
func (s *Server) writeFinalError(w http.ResponseWriter, h *execHandle, detail *core.ErrorDetail) {
	if h.committed() {
		return
	}
	if detail != nil && detail.Category == core.ErrRateLimit && h.retryAfterHint() > 0 {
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

// writeDetail 写错误响应（归一化分类对外、原始上游信息进 span / 日志）。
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
