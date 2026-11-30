// 日期: 2026-11-30 06:16:12.418
// 作者: Zhai Wenjia

package server

import (
	"net/http"
	"strings"
	"testing"
)

// TestChatStreamJudgeContract 钉住 C5 评测链 Judge 客户端的真实请求形状：
// `stream=true` + `stream_options.include_usage=true` + `response_format=json_object`。
//
// 为什么单独一条：现有 TestChatStreamFrameSequence 只发 `stream=true`，
// codec 测试只验证 response_format 的解析，二者都没有覆盖**这个组合**经网关的
// 端到端行为。C5 Judge 依赖「末帧 usage + [DONE]」与「json_object 不报错」；
// 这条测试防止网关升级时把这两个字段拒掉或吞掉。
func TestChatStreamJudgeContract(t *testing.T) {
	e := newEnv(t, func(base string) []epSpec { return []epSpec{primaryEP(base)} }, nil, nil)
	e.up.setEvents(loadSSE(t, "openai_responses_stream.sse"))

	body := `{"model":"gpt-4o-mini","messages":[{"role":"user","content":"hi"}],` +
		`"stream":true,"stream_options":{"include_usage":true},` +
		`"response_format":{"type":"json_object"}}`
	resp := e.postJSON("/v1/chat/completions", body, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("状态 = %d，期望 200（原文 %s）", resp.StatusCode, readRaw(t, resp))
	}
	if ct := resp.Header.Get("Content-Type"); !strings.HasPrefix(ct, "text/event-stream") {
		t.Fatalf("Content-Type = %q，期望 text/event-stream", ct)
	}
	blocks := splitBlocks(readRaw(t, resp))
	if got := countContent(blocks); got != 2 {
		t.Fatalf("内容分片数 = %d，期望 2（fixture 两段 delta）", got)
	}
	var sawUsageChunk bool
	for _, block := range blocks {
		m := dataLine(t, block)
		if m == nil {
			continue
		}
		usage, ok := m["usage"].(map[string]any)
		if !ok || usage == nil {
			continue
		}
		if usage["prompt_tokens"] != float64(12) || usage["completion_tokens"] != float64(7) {
			t.Errorf("usage = %v，期望 prompt=12 completion=7（fixture 逐字）", usage)
		}
		if choices, _ := m["choices"].([]any); len(choices) == 0 {
			sawUsageChunk = true
		}
	}
	if !sawUsageChunk {
		t.Error("缺终止后的独立 usage 块；Judge 客户端会把它当不完整流")
	}
	if !hasSentinel(blocks) {
		t.Error("缺终止哨兵 data: [DONE]；Judge 客户端会判 incomplete_stream")
	}
	// 上游请求体应保留调用方的 stream 语义；include_usage 由网关统一补齐，
	// response_format 允许被适配层翻译（本断言只钉「没有 4xx 拒绝」+ stream 透传）。
	upstream := string(e.up.lastBody())
	if !strings.Contains(upstream, `"stream":true`) {
		t.Errorf("上游请求体未透传 stream=true：%s", upstream)
	}
}
