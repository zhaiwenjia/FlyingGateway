// 日期: 2026-12-09 23:40:12.664
// 作者: Zhai Wenjia

package server

import (
	"bytes"
	"encoding/json"
	"strconv"
)

// 本文件承载「费用随响应一起回传」的注入逻辑（2026-12-09 老宅口径：
// **流式与非流式要一致以元计价**）。
//
// ==========================================================================
// 为什么不再只靠响应头
// ==========================================================================
// 非流式可以写 X-Gateway-Cost-CNY（body 还没发）；流式首帧就必须 flush，
// 费用终值却要到末帧才知道 ⇒ 头写不了。只靠头会让两条路径的调用方拿到
// **不一样的费用信息**：非流式有、流式没有。
//
// 现在的统一形态：**在响应体里 usage 对象上写 cost_yuan**（字符串，元，
// 小数点后 6 位），流式写在这一条流最后一个携带 usage 的事件上：
//
//   - Responses：response.completed / response.incomplete 的 response.usage；
//   - Messages：message_delta 的 usage（输入来自 message_start，输出在这一帧）；
//   - Gemini：每个带 usageMetadata 的 SSE 块（累计值，最后一帧即终值）。
//
// 值来自同一条取数口 cost.CalculateCost，与响应头、计费日志**同源同值**；
// 写成字符串而不是数字，避免调用方再用 float 解析一次。
//
// ⚠️ 代价：响应体不再是逐字节原样（多了一个字段）。这是有意的取舍 ——
// 费用是网关对调用方的**契约数据**，契约完整性高于字节级一致；其余字段
// 与嵌套结构仍原样保留（用 json.RawMessage 承载值，只重编码对象本身）。

// setJSONStringAt 在 JSON 对象的指定路径上写一个字符串值；其余字段原样保留。
// path 的最后一段是要写的键（如 []string{"usage","cost_yuan"}）。
// 路径中间不存在或类型不是对象 ⇒ 返回 false（调用方保持原帧不动）。
func setJSONStringAt(data []byte, path []string, value string) ([]byte, bool) {
	if len(path) == 0 {
		return nil, false
	}
	var top map[string]json.RawMessage
	if err := json.Unmarshal(data, &top); err != nil {
		return nil, false
	}
	if !setStringInObject(top, path, value) {
		return nil, false
	}
	out, err := json.Marshal(top)
	if err != nil {
		return nil, false
	}
	return out, true
}

func setStringInObject(obj map[string]json.RawMessage, path []string, value string) bool {
	head := path[0]
	if len(path) == 1 {
		obj[head] = json.RawMessage(strconv.Quote(value))
		return true
	}
	raw, ok := obj[head]
	if !ok {
		return false
	}
	var child map[string]json.RawMessage
	if err := json.Unmarshal(raw, &child); err != nil {
		return false
	}
	if !setStringInObject(child, path[1:], value) {
		return false
	}
	encoded, err := json.Marshal(child)
	if err != nil {
		return false
	}
	obj[head] = encoded
	return true
}

// eventTypeOf 取 SSE data JSON 的 type（没有 ⇒ 空串）。
func eventTypeOf(data []byte) string {
	if len(data) == 0 {
		return ""
	}
	var ev struct {
		Type string `json:"type"`
	}
	if json.Unmarshal(data, &ev) != nil {
		return ""
	}
	return ev.Type
}

// injectCostField 按协议把 cost_yuan 写进这一帧/整段的 usage。
// 返回 false = 这一帧不是该写的位置（或结构里没有 usage）⇒ 调用方原样转发。
func injectCostField(data []byte, f nativeFlavor, costYuan string, stream bool) ([]byte, bool) {
	if f.costPath == nil {
		return nil, false
	}
	path := f.costPath(data, stream)
	if len(path) == 0 {
		return nil, false
	}
	return setJSONStringAt(data, path, costYuan)
}

// rewriteSSEData 把一行的 data 负载替换为新 JSON，保留原来的行尾。
// 只用于 data: {...} 行；event: / 注释行不会走到这里。
func rewriteSSEData(line, payload []byte) []byte {
	trimmed := bytes.TrimRight(line, "\r\n")
	suffix := line[len(trimmed):]
	out := make([]byte, 0, len("data: ")+len(payload)+len(suffix))
	out = append(out, "data: "...)
	out = append(out, payload...)
	out = append(out, suffix...)
	return out
}
