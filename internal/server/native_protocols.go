// 日期: 2026-12-09 18:31:07.418
// 作者: Zhai Wenjia

package server

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"strings"

	"github.com/zhaiwenjia/FlyingGateway/internal/core"
	"github.com/zhaiwenjia/FlyingGateway/internal/registry"
)

// 本文件是三个原生入口的协议描述（Responses / Messages；Gemini 见 gemini_ingress.go）。
// 每个描述只回答「这个协议在哪几个字段上和别的协议不一样」——其余全部由
// native_ingress.go 的统一引擎承担。

// responsesFlavor 是 OpenAI Responses 原生入口（POST /v1/responses）。
var responsesFlavor = nativeFlavor{
	protocol: registry.ProtocolResponses,
	shape:    core.APIShapeOpenAIResponses,
	label:    "responses",
	parse:    parseModelAndStream,
	rewrite:  rewriteModel,
	maxOut:   func(b []byte) int { return jsonIntField(b, "max_output_tokens") },
	urlOf: func(ep *registry.Endpoint) string {
		return strings.TrimRight(ep.BaseURL, "/") + "/responses"
	},
	// usage 在非流式是顶层 usage；流式在 response.completed 事件里（response.usage）。
	usageOf: func(b []byte) json.RawMessage {
		if raw := usageFromPath(b, "usage"); len(raw) > 0 {
			return raw
		}
		return usageFromPath(b, "response", "usage")
	},
	// 费用：非流式写顶层 usage；流式只写终态事件（它带全量用量）。
	// ⚠️ 只写「最后一个携带 usage 的事件」：在 response.created 上写会把 0 费用
	// 先发给调用方，后续还得再改一次 —— 同一字段一次写对。
	costPath: func(data []byte, stream bool) []string {
		if !stream {
			return []string{"usage", "cost_yuan"}
		}
		switch eventTypeOf(data) {
		case "response.completed", "response.incomplete":
			return []string{"response", "usage", "cost_yuan"}
		}
		return nil
	},
	// 错误分类与 /v1/* 原口径一致：401/403 归 auth（鉴权/授权拒绝），5xx 归 upstream_error，
	// 其余归 invalid_request —— 调用方按 type 分流处置，分类漂移会让重试策略跟着错。
	errOut: func(w http.ResponseWriter, status int, code, message string) {
		typ := "invalid_request"
		switch {
		case status == http.StatusUnauthorized || status == http.StatusForbidden:
			typ = "auth"
		case status >= 500:
			typ = "upstream_error"
		}
		writeError(w, status, typ, code, message)
	},
}

// messagesFlavor 是 Anthropic Messages 原生入口（POST /v1/messages）。
var messagesFlavor = nativeFlavor{
	protocol: registry.ProtocolMessages,
	shape:    core.APIShapeAnthropicMessages,
	label:    "messages",
	parse:    parseModelAndStream,
	rewrite:  rewriteModel,
	maxOut:   func(b []byte) int { return jsonIntField(b, "max_tokens") },
	urlOf: func(ep *registry.Endpoint) string {
		return strings.TrimRight(ep.BaseURL, "/") + "/messages"
	},
	// usage：非流式在顶层；流式先在 message_start.message.usage（输入），
	// 终值在 message_delta.usage ⇒ 引擎取「最后一个非空」，正好落在终值上。
	usageOf: func(b []byte) json.RawMessage {
		if raw := usageFromPath(b, "usage"); len(raw) > 0 {
			return raw
		}
		return usageFromPath(b, "message", "usage")
	},
	// 费用：非流式写顶层 usage；流式写在 message_delta（终值帧）的 usage 上。
	// ⚠️ message_start 的 usage 只有输入侧、output 还不完整 ⇒ 不在那里写。
	costPath: func(data []byte, stream bool) []string {
		if !stream {
			return []string{"usage", "cost_yuan"}
		}
		if eventTypeOf(data) == "message_delta" {
			return []string{"usage", "cost_yuan"}
		}
		return nil
	},
	errOut: writeAnthropicError,
}

// parseModelAndStream 抽治理字段：模型别名与是否流式（两者都不参与透传改写判定）。
func parseModelAndStream(body []byte) (string, bool, error) {
	if len(body) == 0 {
		return "", false, fmt.Errorf("请求体不能为空")
	}
	var top map[string]json.RawMessage
	if err := json.Unmarshal(body, &top); err != nil {
		return "", false, fmt.Errorf("请求体不是合法 JSON 对象: %v", err)
	}
	raw, ok := top["model"]
	if !ok {
		return "", false, fmt.Errorf("请求体缺少 model 字段（模型在请求发出时已确定，网关不猜）")
	}
	var model string
	if err := json.Unmarshal(raw, &model); err != nil || model == "" {
		return "", false, fmt.Errorf("model 字段必须是非空字符串")
	}
	var stream bool
	if raw, ok := top["stream"]; ok {
		if err := json.Unmarshal(raw, &stream); err != nil {
			return "", false, fmt.Errorf("stream 字段必须是布尔值")
		}
	}
	return model, stream, nil
}

// rewriteModel 把请求体的 model 改写为 upstream_model，其余字段逐字保留。
//
// ⚠️ 为什么只改这一个字段：上游不认识网关别名（注册表两层语义），而其余字段的语义
// 完全属于协议本身 —— 网关一旦插手中途字段，就又变回「翻译 IR」，新增协议时还得再写一遍。
// 用 map[string]json.RawMessage 承载值 ⇒ 数值精度与嵌套结构原样保留（键序会重排，
// 但 JSON 对象本身无序，上游按名字读）。
func rewriteModel(body []byte, upstream string) ([]byte, error) {
	var top map[string]json.RawMessage
	if err := json.Unmarshal(body, &top); err != nil {
		return nil, fmt.Errorf("请求体不是合法 JSON 对象: %v", err)
	}
	if upstream == "" {
		return nil, fmt.Errorf("端点未声明 upstream_model")
	}
	top["model"] = json.RawMessage(strconv.Quote(upstream))
	out, err := json.Marshal(top)
	if err != nil {
		return nil, fmt.Errorf("改写 model 后序列化失败: %v", err)
	}
	return out, nil
}

// jsonIntField 取顶层整数字段（缺省 / 类型不符 ⇒ 0）。
func jsonIntField(body []byte, key string) int {
	var top map[string]json.RawMessage
	if json.Unmarshal(body, &top) != nil {
		return 0
	}
	raw, ok := top[key]
	if !ok {
		return 0
	}
	var n int
	if json.Unmarshal(raw, &n) != nil {
		return 0
	}
	return n
}

// writeAnthropicError 写 Anthropic 原生错误形状：{"type":"error","error":{"type","message"}}。
// ⚠️ 与 /v1/* 的 OpenAI 形 errorOut 不同：Anthropic SDK 按 type/error.type 解析，
// 复用 OpenAI 形会让 SDK 抛「unexpected response」而不是可读错误。
func writeAnthropicError(w http.ResponseWriter, status int, code, message string) {
	typ := "invalid_request_error"
	switch status {
	case http.StatusUnauthorized:
		typ = "authentication_error"
	case http.StatusForbidden:
		typ = "permission_error"
	case http.StatusNotFound:
		typ = "not_found_error"
	case http.StatusRequestEntityTooLarge:
		typ = "request_too_large"
	case http.StatusTooManyRequests:
		typ = "rate_limit_error"
	default:
		if status >= 500 {
			typ = "api_error"
		}
	}
	writeJSON(w, status, map[string]any{
		"type": "error",
		"error": map[string]any{
			"type":    typ,
			"message": message,
			"code":    code,
		},
	})
}

// handleResponsesIngress 处理 POST /v1/responses（Responses 原生透传）。
func (s *Server) handleResponsesIngress(w http.ResponseWriter, r *http.Request) {
	s.handleNativeIngress(w, r, responsesFlavor)
}

// handleMessagesIngress 处理 POST /v1/messages（Messages 原生透传）。
func (s *Server) handleMessagesIngress(w http.ResponseWriter, r *http.Request) {
	s.handleNativeIngress(w, r, messagesFlavor)
}
