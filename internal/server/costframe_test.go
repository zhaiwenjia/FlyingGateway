// 日期: 2026-11-30 01:08:22.517
// 作者: Zhai Wenjia

package server

import (
	"bytes"
	"encoding/json"
	"testing"
)

// TestInjectCostIntoBody 是非流式响应体注入的判据（SDD 20261130-user-billing AC-04）。
func TestInjectCostIntoBody(t *testing.T) {
	body := []byte(`{"id":"x","object":"chat.completion","usage":{"prompt_tokens":3,"completion_tokens":4,"total_tokens":7},"model":"m"}`)
	out, err := injectCostIntoBody(body, 12345)
	if err != nil {
		t.Fatalf("注入失败: %v", err)
	}
	var m map[string]any
	if err := json.Unmarshal(out, &m); err != nil {
		t.Fatalf("输出不是合法 JSON: %v", err)
	}
	usage, ok := m["usage"].(map[string]any)
	if !ok {
		t.Fatal("usage 丢失")
	}
	if got := usage["cost_cny"]; got != float64(0.012345) {
		t.Fatalf("cost_cny 应为 0.012345，实得 %v", got)
	}
	// 反向锁：其它字段必须逐字还在（注入不许把响应改样）。
	if usage["total_tokens"] != float64(7) {
		t.Fatalf("注入破坏了既有字段：%v", usage)
	}
	if m["model"] != "m" {
		t.Fatalf("注入破坏了顶层字段：%v", m)
	}
}

// TestInjectCostIntoBody_NoUsage 覆盖「响应里没有 usage」的形态。
func TestInjectCostIntoBody_NoUsage(t *testing.T) {
	out, err := injectCostIntoBody([]byte(`{"id":"x"}`), 7)
	if err != nil {
		t.Fatalf("注入失败: %v", err)
	}
	var m map[string]any
	if err := json.Unmarshal(out, &m); err != nil {
		t.Fatalf("输出不是合法 JSON: %v", err)
	}
	usage, ok := m["usage"].(map[string]any)
	if !ok || usage["cost_cny"] != float64(0.000007) {
		t.Fatalf("没有 usage 时应补一个只带 cost_cny 的 usage，实得 %v", m)
	}
}

// TestInjectCostFrameBeforeDone 是流式末帧注入的判据（AC-05）。
func TestInjectCostFrameBeforeDone(t *testing.T) {
	tail := []byte("data: {\"choices\":[]}\n\ndata: [DONE]\n\n")
	frame := []byte("data: {\"choices\":[],\"usage\":{\"cost_cny\":0.000042}}\n\n")
	out := injectCostFrameBeforeDone(tail, frame)
	if !bytes.Contains(out, []byte(`"cost_cny":0.000042`)) {
		t.Fatalf("费用帧未注入：%s", out)
	}
	// ⚠️ 必须在 [DONE] 之前：SDK 遇到 [DONE] 就结束，之后的帧会被丢弃。
	iCost := bytes.Index(out, []byte(`"cost_cny":0.000042`))
	iDone := bytes.Index(out, []byte("[DONE]"))
	if iCost < 0 || iDone < 0 || iCost > iDone {
		t.Fatalf("费用帧必须在 [DONE] 之前（cost=%d done=%d）：%s", iCost, iDone, out)
	}
}

// TestInjectCostFrameBeforeDone_NoDone 覆盖上游没发 [DONE] 的形态（追加）。
func TestInjectCostFrameBeforeDone_NoDone(t *testing.T) {
	frame := []byte("data: {\"cost_cny\":0.000001}\n\n")
	out := injectCostFrameBeforeDone([]byte("data: {}\n\n"), frame)
	if !bytes.Contains(out, []byte(`"cost_cny":0.000001`)) {
		t.Fatalf("没有 [DONE] 时应追加，实得 %s", out)
	}
}

// TestInjectCostIntoLastUsage R20：只改**最后一个**带 usage 的事件块；
// 早先事件里的 usage（通常为 0）必须逐字不动。
func TestInjectCostIntoLastUsage(t *testing.T) {
	tail := []byte("" +
		"event: response.output_text.delta\ndata: {\"type\":\"response.output_text.delta\",\"delta\":\"hi\"}\n\n" +
		"event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"usage\":{\"input_tokens\":3}}}\n\n" +
		"event: message_delta\ndata: {\"type\":\"message_delta\",\"usage\":{\"input_tokens\":2,\"output_tokens\":1}}\n\n")
	out := injectCostIntoLastUsage(tail, 7)
	blocks := bytes.SplitAfter(out, []byte("\n\n"))
	if !bytes.Contains(blocks[len(blocks)-2], []byte(`"cost_cny":0.000007`)) {
		t.Fatalf("最后一个 usage 未注入费用：%s", out)
	}
	// 反向锁：首个 usage（input_tokens:3 的那个）不得被改
	if bytes.Contains(blocks[1], []byte("cost_cny")) {
		t.Errorf("早先事件的 usage 被改动（应只改最后一个）：%s", blocks[1])
	}
	// 无 usage 的块原样
	if bytes.Contains(blocks[0], []byte("cost_cny")) {
		t.Error("无 usage 的事件被塞了字段")
	}
}

// TestInjectCostIntoLastUsageNoUsage：没有 usage 时整段原样返回（⛔ 不造自形事件）。
func TestInjectCostIntoLastUsageNoUsage(t *testing.T) {
	tail := []byte("event: response.output_text.delta\ndata: {\"delta\":\"x\"}\n\n")
	if out := injectCostIntoLastUsage(tail, 7); !bytes.Equal(out, tail) {
		t.Fatalf("无 usage 时应原样返回，实得 %s", out)
	}
}
