// 日期: 2026-12-27 17:10:00.000
// 作者: Zhai Wenjia

package server

// /v1/tools/search 与 /v1/tools/fetch：DeepSeek Search/Fetch 工具代理（SDD 003）。
//
// 边界：
//   - 只做工具请求转发与按次成本回报（不写账本、不改响应体、不缓存）；
//   - 上游 key 来自 FG 已有 DeepSeek 凭据引用（环境变量 DEEPSEEK_API_KEY），
//     调用方 key / 调用方 header（含 Accept-Encoding）一律不出站；
//   - scope.tools 默认拒绝；按请求治理（不消耗模型 token 预算/桶）；
//   - 只有 HTTP 200 且满足官方计费条件才按费率表计费；失败/超时/非法响应无成本头；
//   - 缺费率 fail-closed（在消耗任何限流桶/并发位之前拒绝）。

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/zhaiwenjia/FlyingGateway/internal/core"
	"github.com/zhaiwenjia/FlyingGateway/internal/registry"
	"github.com/zhaiwenjia/FlyingGateway/internal/security"
)

const (
	// maxToolRequestBodyBytes 是工具入站请求体上限（PRD：1MB）。
	maxToolRequestBodyBytes = 1 << 20
	// maxToolResponseBytes 是工具上游响应体上限（与其它非流式入口同量级）。
	maxToolResponseBytes = 64 << 20
)

// handleToolSearch 处理 POST /v1/tools/search。
func (s *Server) handleToolSearch(w http.ResponseWriter, r *http.Request) {
	s.handleTool(w, r, registry.ToolSearch)
}

// handleToolFetch 处理 POST /v1/tools/fetch。
func (s *Server) handleToolFetch(w http.ResponseWriter, r *http.Request) {
	s.handleTool(w, r, registry.ToolFetch)
}

func (s *Server) handleTool(w http.ResponseWriter, r *http.Request, name string) {
	started := time.Now()
	corr := clientRequestID(r)
	caller := callerIdentityOf(r)

	// 1) 全局过载闸（请求级 in-flight；与 native 入口同口径）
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

	// 2) 请求体读取与校验（1MB 上限；必须是 JSON 对象；原样转发）
	body, err := io.ReadAll(io.LimitReader(r.Body, maxToolRequestBodyBytes+1))
	if err != nil {
		writeToolError(w, http.StatusBadRequest, "invalid_request", "读取请求体失败: "+security.Redact(err.Error()))
		return
	}
	if len(body) > maxToolRequestBodyBytes {
		writeToolError(w, http.StatusRequestEntityTooLarge, "request_too_large",
			fmt.Sprintf("请求体超过 %d 字节上限", maxToolRequestBodyBytes))
		return
	}
	if !isJSONObject(body) {
		writeToolError(w, http.StatusBadRequest, "invalid_request", "请求体须为 JSON 对象")
		return
	}

	// 3) 工具路由（注册表唯一真源）
	tool, err := s.curReg().LookupTool(name)
	if err != nil {
		writeToolError(w, http.StatusNotFound, "tool_not_found", fmt.Sprintf("工具 %q 不在注册表", name))
		return
	}

	// 4) scope + 审计（非消耗闸；空 scope.tools = 默认拒绝）
	if ce := callerEntryOf(r); ce != nil {
		if reason := ce.scopeCheckTool(tool.Name); reason != "" {
			s.callers.audit(caller, "tool:"+tool.Name, "deny", reason, corr)
			writeToolError(w, http.StatusForbidden, "scope_exceeded", reason)
			return
		}
		s.callers.audit(caller, "tool:"+tool.Name, "allow", "in scope", corr)
	}

	// 5) 费率存在性检查 —— 必须在任何 limiter 之前（缺费率 fail-closed，不耗桶/不占位）
	rates := s.curRates()
	if rates == nil {
		s.toolRateMissing(w, tool, caller, started, corr)
		return
	}
	rate := rates.LookupTool(tool.ProviderName, tool.Name)
	if rate == nil {
		s.toolRateMissing(w, tool, caller, started, corr)
		return
	}

	// 6) 调用方在途并发位（放在限流桶之前；defer 覆盖所有出口）
	releaseCaller, ok := acquireCallerConcurrency(w, r)
	if !ok {
		return
	}
	defer releaseCaller()

	// 7) 调用方按请求限流（rpm；Allow(0) 只消耗 1 请求、0 token）
	if ce := callerEntryOf(r); ce != nil && ce.rl != nil {
		if okBucket, retryAfter := ce.rl.Allow(0); !okBucket {
			writeRetryAfterWait(w, retryAfter, string(core.ErrRateLimit), "rate_limit",
				fmt.Sprintf("调用方 %q 的契约配额超限，请稍后重试", ce.name), "rate_limited")
			return
		}
	}
	// 8) 护栏（只读抽取请求文本；不落日志）
	if s.guardrail != nil {
		if err := s.guardrail.Check(r.Context(), nativeGuardText(body)); err != nil {
			writeToolError(w, http.StatusForbidden, "content_policy", security.Redact(err.Error()))
			return
		}
	}

	// 9) 工具端点限流组（按请求：1 请求 + 0 token + 并发位）
	if group := s.toolGroupFor(tool); group != nil {
		okGroup, retryAfter, concurrency := group.acquire(0)
		if !okGroup {
			phase := "rate_limited"
			msg := fmt.Sprintf("工具 %q 的契约配额超限（按请求），请稍后重试", tool.Name)
			if concurrency {
				phase = "waiting_for_concurrency"
				msg = fmt.Sprintf("工具 %q 的在途并发已满（concurrency_limit），请稍后重试", tool.Name)
			}
			writeRetryAfterWait(w, retryAfter, string(core.ErrRateLimit), "rate_limit", msg, phase)
			return
		}
		defer group.release()
	}

	// 10) 出网校验
	target := strings.TrimRight(tool.BaseURL, "/") + "/tools/" + tool.Name
	if err := security.ValidateEgressURL(target, s.allowLoopback); err != nil {
		var egressErr *security.EgressError
		if errors.As(err, &egressErr) {
			writeToolError(w, http.StatusForbidden, "egress_denied", security.Redact(err.Error()))
			return
		}
		writeToolError(w, http.StatusBadGateway, "egress_dns_failed", security.Redact(err.Error()))
		return
	}

	// 11) 上游凭据（来源引用只读环境变量；空 ⇒ 显式 500）
	key := strings.TrimSpace(os.Getenv(tool.CredentialRef))
	if key == "" {
		writeToolError(w, http.StatusInternalServerError, "credential_missing",
			fmt.Sprintf("工具 %q 的凭据 %s 未配置", tool.Name, tool.CredentialRef))
		return
	}

	// 12) 上游请求（不转发调用方 header；body 原样；上下文超时）
	timeout := time.Duration(tool.TimeoutS * float64(time.Second))
	ctx, cancel := context.WithTimeout(r.Context(), timeout)
	defer cancel()
	upReq, err := http.NewRequestWithContext(ctx, http.MethodPost, target, bytes.NewReader(body))
	if err != nil {
		writeToolError(w, http.StatusInternalServerError, "tool_request_failed", security.Redact(err.Error()))
		return
	}
	upReq.Header.Set("Content-Type", "application/json")
	upReq.Header.Set("Accept", "application/json")
	upReq.Header.Set("Authorization", "Bearer "+key)

	client := &http.Client{Timeout: timeout}
	resp, err := client.Do(upReq)
	if err != nil {
		status := http.StatusBadGateway
		code := "tool_upstream_error"
		msg := "工具上游调用失败: " + security.Redact(err.Error())
		if errors.Is(err, context.DeadlineExceeded) || ctx.Err() == context.DeadlineExceeded {
			status = http.StatusGatewayTimeout
			code = "upstream_timeout"
			msg = fmt.Sprintf("工具 %q 上游调用超时（timeout_s=%v）", tool.Name, tool.TimeoutS)
		}
		s.observeTool(tool, "failed")
		s.logTool(caller, tool, status, "failed", 0, false, started, corr, msg)
		writeToolError(w, status, code, msg)
		return
	}
	defer resp.Body.Close()

	// 13) 读响应体（上限 64MB）
	respBody, err := io.ReadAll(io.LimitReader(resp.Body, maxToolResponseBytes+1))
	if err != nil {
		s.observeTool(tool, "failed")
		s.logTool(caller, tool, 0, "failed", 0, false, started, corr, "读取工具上游响应失败")
		writeToolError(w, http.StatusBadGateway, "tool_upstream_error", "读取工具上游响应失败: "+security.Redact(err.Error()))
		return
	}
	if len(respBody) > maxToolResponseBytes {
		s.observeTool(tool, "failed")
		s.logTool(caller, tool, 0, "failed", 0, false, started, corr, "工具上游响应超过上限")
		writeToolError(w, http.StatusBadGateway, "upstream_response_too_large",
			fmt.Sprintf("工具上游响应体超过 %d 字节上限", maxToolResponseBytes))
		return
	}

	w.Header().Set("X-Gateway-Endpoint", tool.Name)

	// 14) 上游非 2xx：原状态 + 原响应体透传，不写成本头
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		if ra := resp.Header.Get("Retry-After"); ra != "" {
			w.Header().Set("Retry-After", ra)
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(resp.StatusCode)
		_, _ = w.Write(respBody)
		s.observeTool(tool, "failed")
		s.logTool(caller, tool, resp.StatusCode, "failed", 0, false, started, corr, "upstream_status")
		return
	}

	// 15) HTTP 200：解析成功判定并按官方口径计费；其它 2xx 原样透传不写成本头
	var billable bool
	var costYuan core.Yuan6
	if resp.StatusCode == http.StatusOK {
		okBill, err := toolBillable(tool.Name, respBody)
		if err != nil {
			s.observeTool(tool, "failed")
			s.logTool(caller, tool, resp.StatusCode, "failed", 0, false, started, corr, "tool_invalid_response")
			writeToolError(w, http.StatusBadGateway, "tool_invalid_response",
				"工具上游响应内容不合法: "+security.Redact(err.Error()))
			return
		}
		billable = okBill
		if billable {
			costYuan = rate.PerSuccessYuan6()
		}
		w.Header().Set("X-Gateway-Cost-CNY", formatCostYuan(costYuan))
		w.Header().Set("X-Gateway-Cost-Source", string(core.CostEstimated))
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(resp.StatusCode)
	_, _ = w.Write(respBody)
	s.observeTool(tool, "ok")
	s.logTool(caller, tool, resp.StatusCode, "ok", costYuan, billable, started, corr, "")
}

func (s *Server) toolRateMissing(w http.ResponseWriter, tool *registry.ToolEndpoint, caller string, started time.Time, corr string) {
	s.observeTool(tool, "failed")
	s.logTool(caller, tool, 0, "failed", 0, false, started, corr, "tool_rate_missing")
	writeToolError(w, http.StatusInternalServerError, "tool_rate_missing",
		fmt.Sprintf("工具 %q（provider=%s）未配置费率", tool.Name, tool.ProviderName))
}

// writeToolError 写 OpenAI 形状错误（与 /v1/responses 的 errOut 分类一致）：
// 401/403 ⇒ auth；5xx ⇒ upstream_error；其余 ⇒ invalid_request。
func writeToolError(w http.ResponseWriter, status int, code, message string) {
	typ := "invalid_request"
	switch {
	case status == http.StatusUnauthorized || status == http.StatusForbidden:
		typ = "auth"
	case status >= 500:
		typ = "upstream_error"
	}
	writeError(w, status, typ, code, message)
}

// isJSONObject 判定 body 是合法 JSON 对象（工具请求形态；空/数组/标量拒绝）。
func isJSONObject(body []byte) bool {
	trimmed := bytes.TrimSpace(body)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return false
	}
	return json.Valid(trimmed)
}

// toolBillable 按 DeepSeek 官方计费口径判定 HTTP 200 响应是否计费：
//   - search：results 必须是数组（缺失 / null / 非数组 ⇒ 非法响应），长度 > 0 才计费；
//   - fetch：content 必须是字符串（缺失 / null / 非字符串 ⇒ 非法响应），去空白后非空才计费。
func toolBillable(name string, body []byte) (bool, error) {
	switch name {
	case registry.ToolSearch:
		var probe struct {
			Results json.RawMessage `json:"results"`
		}
		if err := json.Unmarshal(body, &probe); err != nil {
			return false, fmt.Errorf("响应不是合法 JSON 对象: %w", err)
		}
		if len(probe.Results) == 0 || string(probe.Results) == "null" {
			return false, fmt.Errorf("响应缺少 results 数组")
		}
		var items []json.RawMessage
		if err := json.Unmarshal(probe.Results, &items); err != nil {
			return false, fmt.Errorf("results 不是数组: %w", err)
		}
		return len(items) > 0, nil
	case registry.ToolFetch:
		var probe struct {
			Content *string `json:"content"`
		}
		if err := json.Unmarshal(body, &probe); err != nil {
			return false, fmt.Errorf("响应不是合法 JSON 对象: %w", err)
		}
		if probe.Content == nil {
			return false, fmt.Errorf("响应缺少 content 字段")
		}
		return strings.TrimSpace(*probe.Content) != "", nil
	default:
		return false, fmt.Errorf("未知工具 %q", name)
	}
}

// toolGroupFor 取工具端点的限流组（key = limits_group 或工具名；未登记 ⇒ nil）。
func (s *Server) toolGroupFor(tool *registry.ToolEndpoint) *limitGroup {
	if s.toolGroups == nil {
		return nil
	}
	key := tool.LimitsGroup
	if key == "" {
		key = tool.Name
	}
	return s.toolGroups[key]
}

func (s *Server) observeTool(tool *registry.ToolEndpoint, result string) {
	if s.metrics == nil {
		return
	}
	s.metrics.ObserveRequest(tool.ProviderName, "tool:"+tool.Name, result)
}

// logTool 记脱敏日志：只含身份/工具/状态/成本/耗时/关联号，⛔ 不落请求/响应全文与凭据。
func (s *Server) logTool(caller string, tool *registry.ToolEndpoint, status int, result string,
	cost core.Yuan6, billable bool, started time.Time, corr, errMsg string) {
	if s.logger == nil {
		return
	}
	attrs := []any{
		"caller", caller,
		"tool", tool.Name,
		"provider", tool.ProviderName,
		"status", status,
		"result", result,
		"billable", billable,
		"duration_ms", time.Since(started).Milliseconds(),
		"correlation_id", corr,
	}
	if result == "ok" {
		attrs = append(attrs, "cost_cny", formatCostYuan(cost))
	}
	if errMsg != "" {
		attrs = append(attrs, "error", security.Redact(errMsg))
	}
	s.logger.Info("tool_call", attrs...)
}
