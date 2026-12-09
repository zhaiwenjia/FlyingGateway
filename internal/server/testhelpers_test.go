// 日期: 2026-12-09 18:47:31.220
// 作者: Zhai Wenjia

package server

import (
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"
)

// 本文件是测试公共件（原先散在 execute_test.go 里）。
// ⚠️ 2026-12-09：execute_test.go 随 chat 管线删除，但这几个 helper 仍被其他测试文件使用，
// 因此单独留存 —— 删功能可以连带删它的用例，公共件必须留下。

// chatHelloBody 是 chat 形状的最小请求体（仍被鉴权 / 限流类用例用作「一个合法请求」的载体）。
// ⚠️ /v1/responses 入口已随 IR 删除，这些用例打该路径会 404 —— 见 TestAuthStaysBeforeRouting 的说明。
const chatHelloBody = `{"model":"gpt-4o-mini","messages":[{"role":"user","content":"hi"}]}`

// dataLine 取 SSE 块里的 data: JSON。
func dataLine(t *testing.T, block string) map[string]any {
	t.Helper()
	for _, line := range strings.Split(block, `\n`) {
		if !strings.HasPrefix(line, `data: `) {
			continue
		}
		payload := strings.TrimPrefix(line, `data: `)
		if payload == `[DONE]` {
			continue
		}
		var m map[string]any
		if err := json.Unmarshal([]byte(payload), &m); err == nil {
			return m
		}
	}
	return nil
}

// readRaw 读响应体原文。
func readRaw(t *testing.T, resp *http.Response) string {
	t.Helper()
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("读响应体失败: %v", err)
	}
	return string(raw)
}

// splitBlocks 把 SSE 响应原文切成事件块。
func splitBlocks(raw string) []string {
	var out []string
	for _, b := range strings.Split(raw, `\n\n`) {
		if strings.TrimSpace(b) != "" {
			out = append(out, b+`\n\n`)
		}
	}
	return out
}
