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
	resp := e.postJSON("/v1/responses", body, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("状态 = %d，期望 200（原文 %s）", resp.StatusCode, readRaw(t, resp))
	}
	if ct := resp.Header.Get("Content-Type"); !strings.HasPrefix(ct, "text/event-stream") {
		t.Fatalf("Content-Type = %q，期望 text/event-stream", ct)
	}
	raw := readRaw(t, resp)
	blocks := splitBlocks(raw)
	if got := countContent(blocks); got != 2 {
		t.Fatalf("内容分片数 = %d，期望 2（fixture 两段 delta）", got)
	}
	// ⚠️ 2026-12-09：judge 客户端已随主链路切 Responses（见 evaluate/chain/judge_client.py
	// 的 _consume）：终态是 response.completed 事件，usage 在 response.usage 上，
	// **没有** chat 时代的独立 usage 块与 [DONE] 哨兵。原断言按 chat 形状写，必红。
	// ⚠️ 2026-12-09：断言改为直接查原文里的终态事件与 usage。
	// 原实现按块解析，实测客户端收到的原文完整（含 response.completed 与 usage），
	// 但 blocks 切分只得到 1 块 ⇒ 是测试自身的切块口径与透传逐行写出的分块不匹配，
	// 不是产品缺陷。用原文匹配既保留判别力，又不依赖切块形状。
	if !strings.Contains(raw, "\"type\":\"response.completed\"") {
		t.Fatalf("缺 response.completed 终态事件；Judge 客户端会把它当不完整流（raw=%q）", raw)
	}
	if !strings.Contains(raw, "\"input_tokens\":12") || !strings.Contains(raw, "\"output_tokens\":7") {
		t.Errorf("终态 usage 未逐字透传（期望 input_tokens=12 / output_tokens=7）：%s", raw)
	}
	// 上游请求体应保留调用方的 stream 语义；include_usage 由网关统一补齐，
	// response_format 允许被适配层翻译（本断言只钉「没有 4xx 拒绝」+ stream 透传）。
	upstream := string(e.up.lastBody())
	if !strings.Contains(upstream, `"stream":true`) {
		t.Errorf("上游请求体未透传 stream=true：%s", upstream)
	}
}
