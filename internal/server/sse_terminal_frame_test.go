// 日期: 2026-12-10 22:05:00.000
// 作者: Zhai Wenjia

package server

import (
	"strings"
	"testing"
)

// TestStreamTerminalFrameEndsWithBlankLine 钉住 2026-12-10 实测缺陷：
// 网关写出协议终态事件那一行后立即 return（见 native_ingress.go 的
// nativeStreamTerminal 分支），**没有转发 SSE 的事件终止空行** ⇒ 标准 SSE
// 客户端（openai SDK 的 SSEDecoder）不派发最后一帧 ⇒ NGAS 的
// consume_events 收不到 response.completed ⇒ usage is None ⇒
// 结算层按「没跑成」全额退款：既不扣费也不写 usage_records。
//
// 判别力：本断言看的是**响应原文末尾两个字节**，而不是「有没有 completed
// 这个块」——按空行切块的既有测试在没有终止空行时依然能切出最后一块
// （前面有分隔符），所以它们对这条缺陷是失明的。
func TestStreamTerminalFrameEndsWithBlankLine(t *testing.T) {
	env := newNativeEnv(t, []epSpec{responsesEP("")})
	env.up.setStream([]string{
		"data: {\"type\":\"response.output_text.delta\",\"delta\":\"hi\"}\n\n",
		"data: {\"type\":\"response.completed\",\"response\":{\"id\":\"r\",\"usage\":{\"input_tokens\":1,\"output_tokens\":1}}}\n\n",
	})

	resp, body := env.post("/v1/responses", `{"model":"gpt-alias","input":"hi","stream":true}`, nil)
	if resp.StatusCode != 200 {
		t.Fatalf("状态码期望 200，实际 %d（%s）", resp.StatusCode, body)
	}
	if !strings.HasSuffix(body, "\n\n") {
		tail := body
		if len(tail) > 40 {
			tail = tail[len(tail)-40:]
		}
		t.Fatalf("流式响应末尾缺 SSE 事件终止空行（末尾 %q）⇒ 标准 SSE 客户端会丢掉终态事件", tail)
	}
}
