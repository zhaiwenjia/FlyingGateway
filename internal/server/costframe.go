// 日期: 2026-11-30 01:09:41.203
// 作者: Zhai Wenjia

package server

import (
	"bytes"
	"encoding/json"
	"strconv"
)

// formatCostYuan 把内部整数费用（1e-6 元）格式化为对外的人民币元字符串（6 位小数）。
// 对外字段统一用元；内部整数只用于精确累加，避免浮点累计误差。
func formatCostYuan(costMicros int64) string {
	return strconv.FormatFloat(float64(costMicros)/1e6, 'f', 6, 64)
}

// 费用回传（SDD 20261130-user-billing §3.2）。
//
// 为什么两处都要带：网关的非流式响应能带头，但**流式响应头在首帧就发出去了**
// （见 respond.go 里那段注释），费用终值要到末帧才知道 ⇒ 流式只能把费用塞进
// 最后一帧的 usage。业界同款：OpenRouter / Infron 都在流式末帧给 cost。

// injectCostIntoBody 往非流式响应体的 `usage.cost_cny` 注入费用（元，6 位小数）。
//
// ⚠️ 用 `map[string]json.RawMessage` 而不是 `map[string]any`：
// RawMessage 把其它字段**逐字保留**（数字精度、字段顺序、嵌套结构都不动），
// 而 `any` 会把所有数字变成 float64 —— 大整数（如某些模型的 token 计数）
// 会在往返中丢精度。
func injectCostIntoBody(body []byte, costMicros int64) ([]byte, error) {
	var top map[string]json.RawMessage
	if err := json.Unmarshal(body, &top); err != nil {
		return body, err
	}
	usage := map[string]json.RawMessage{}
	if raw, ok := top["usage"]; ok && len(raw) > 0 && string(raw) != "null" {
		// usage 形状坏了不阻断计费：退化成只带 cost_cny 的新 usage。
		_ = json.Unmarshal(raw, &usage)
	}
	usage["cost_cny"] = json.RawMessage(formatCostYuan(costMicros))
	encodedUsage, err := json.Marshal(usage)
	if err != nil {
		return body, err
	}
	top["usage"] = encodedUsage
	return json.Marshal(top)
}

// injectCostFrameBeforeDone 把一帧费用插到 `data: [DONE]` **之前**。
//
// 【为什么必须在 [DONE] 之前】OpenAI 兼容客户端读到 `[DONE]` 就结束流，
// 之后的字节会被直接丢弃 —— 放在后面等于没发。
// 【为什么追加一帧而不是改写上游的 usage 帧】上游的 usage 帧形状各家不同
// （有的没有、有的带额外字段）；追加一帧是纯增量改动，不改上游语义，
// 客户端只需「取最后一个非空 usage」（SDK 本来就这么做）。
func injectCostFrameBeforeDone(tail, frame []byte) []byte {
	if idx := bytes.Index(tail, []byte("data: [DONE]")); idx >= 0 {
		out := make([]byte, 0, len(tail)+len(frame))
		out = append(out, tail[:idx]...)
		out = append(out, frame...)
		out = append(out, tail[idx:]...)
		return out
	}
	return append(append([]byte{}, tail...), frame...)
}

// buildCostFrame 构造那一帧（`choices` 为空 + usage.cost_cny）。
//
// ⚠️ 字段与 OpenAI 的 `chat.completion.chunk` 对齐：客户端按普通 chunk 解析，
// 不需要认识「网关专有帧」；不认 `cost_cny` 的实现会原样忽略。
func buildCostFrame(costMicros int64) []byte {
	payload := map[string]any{
		"object":  "chat.completion.chunk",
		"choices": []any{},
		"usage": map[string]any{
			"cost_cny": json.RawMessage(formatCostYuan(costMicros)),
		},
		// 标记来源：出现两条 usage 时，调用方能分辨哪条是网关计费口径。
		"x_gateway_cost": true,
	}
	b, err := json.Marshal(payload)
	if err != nil {
		return nil
	}
	return []byte("data: " + string(b) + "\n\n")
}

// injectCostIntoLastUsage 把 cost_cny 注入**最后一个带 usage 的 SSE 数据行**。
//
// 【为什么不追加一帧】Responses 的每个事件必须是 `response.*` 类型、Messages 的每个
// 事件都带 `type`；自造事件会被对应 SDK 当未知事件静默丢弃，等于没发。注入字段是
// 纯增量 —— SDK 不认识的新键会被忽略，认得的照常解析。
//
// 【为什么按「数据行」而不是「事件块」】编码器一次可能返回**多条事件**的字节
// （例：`message_start` + `content_block_start` 同批，`message_delta` + `message_stop`
// 同批）⇒ 按块扫描会在第一条无 usage 的事件上提前返回（2026-12-03 实测踩到：
// 整条流一条都没注入）。
func injectCostIntoLastUsage(tail []byte, costMicros int64) []byte {
	lines := bytes.Split(tail, []byte("\n"))
	idx := -1
	for i, line := range lines {
		if dataLineHasUsage(line) {
			idx = i
		}
	}
	if idx < 0 {
		return tail
	}
	patched, ok := patchDataLine(lines[idx], costMicros)
	if !ok {
		return tail
	}
	lines[idx] = patched
	return bytes.Join(lines, []byte("\n"))
}

// dataLineHasUsage 判断该行是 `data: {…}` 且带 usage（顶层或 `response.usage`）。
func dataLineHasUsage(line []byte) bool {
	_, ok := dataLinePayload(line)
	return ok
}

// dataLinePayload 解析 `data:` 行 JSON，并确认它带 usage 对象。
func dataLinePayload(line []byte) (map[string]json.RawMessage, bool) {
	if !bytes.HasPrefix(line, []byte("data:")) {
		return nil, false
	}
	payload := bytes.TrimSpace(bytes.TrimPrefix(line, []byte("data:")))
	if len(payload) == 0 || payload[0] != '{' {
		return nil, false
	}
	var top map[string]json.RawMessage
	if err := json.Unmarshal(payload, &top); err != nil {
		return nil, false
	}
	if raw, ok := top["usage"]; ok && len(raw) > 0 && raw[0] == '{' {
		return top, true
	}
	if rawResp, ok := top["response"]; ok && len(rawResp) > 0 && rawResp[0] == '{' {
		var inner map[string]json.RawMessage
		if err := json.Unmarshal(rawResp, &inner); err == nil {
			if raw, ok := inner["usage"]; ok && len(raw) > 0 && raw[0] == '{' {
				return top, true
			}
		}
	}
	return nil, false
}

// patchDataLine 只改这一条 data 行，其余字节逐字保留。
func patchDataLine(line []byte, costMicros int64) ([]byte, bool) {
	payload := bytes.TrimSpace(bytes.TrimPrefix(line, []byte("data:")))
	patched, err := injectCostIntoPayload(payload, costMicros)
	if err != nil {
		return line, false
	}
	out := make([]byte, 0, len("data: ")+len(patched))
	out = append(out, []byte("data: ")...)
	out = append(out, patched...)
	return out, true
}

// injectCostIntoPayload 注入费用，兼容两种形状：
//   - 顶层 `usage`（Messages 的 message_delta / chat）
//   - `response.usage`（Responses 的 response.completed）
func injectCostIntoPayload(payload []byte, costMicros int64) ([]byte, error) {
	var top map[string]json.RawMessage
	if err := json.Unmarshal(payload, &top); err != nil {
		return payload, err
	}
	if _, ok := top["usage"]; ok {
		return injectCostIntoBody(payload, costMicros)
	}
	rawResp, ok := top["response"]
	if !ok || len(rawResp) == 0 || rawResp[0] != '{' {
		return payload, nil
	}
	var inner map[string]json.RawMessage
	if err := json.Unmarshal(rawResp, &inner); err != nil {
		return payload, err
	}
	innerUsage := map[string]json.RawMessage{}
	if raw, ok := inner["usage"]; ok && len(raw) > 0 && string(raw) != "null" {
		_ = json.Unmarshal(raw, &innerUsage)
	}
	innerUsage["cost_cny"] = json.RawMessage(formatCostYuan(costMicros))
	encodedUsage, err := json.Marshal(innerUsage)
	if err != nil {
		return payload, err
	}
	inner["usage"] = encodedUsage
	encodedInner, err := json.Marshal(inner)
	if err != nil {
		return payload, err
	}
	top["response"] = encodedInner
	return json.Marshal(top)
}

// bufferHasUsage 判断一段编码输出里是否**任意**数据行带 usage（一帧可能含多条事件）。
func bufferHasUsage(b []byte) bool {
	for _, line := range bytes.Split(b, []byte("\n")) {
		if dataLineHasUsage(line) {
			return true
		}
	}
	return false
}
