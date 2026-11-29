// 日期: 2026-11-30 00:40:00.000
// 作者: Zhai Wenjia

package server

// /v1/embeddings：OpenAI 兼容的 embedding 入口（2026-11-30，C4-B RAG 联调）。
//
// 设计边界：
// - **独立路由表**（registry.embeddings），不复用对话端点：对话端点的
//   capabilities 三件与 context_window 校验对 embedding 无意义，混在一起只能造假。
// - **只做协议转发**：形状/鉴权/凭据/错误映射在本层；不解析向量语义、不缓存。
// - **失败显式**：模型不在表内 404、凭据缺失 500、上游非 2xx 原状态透传并脱敏，
//   ⛔ 不静默退回本地假向量。

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/zhaiwenjia/FlyingGateway/internal/registry"
	"github.com/zhaiwenjia/FlyingGateway/internal/security"
)

// maxEmbeddingResponseBytes 是上游 embedding 响应体上限（防止异常上游打爆内存）。
const maxEmbeddingResponseBytes = 64 << 20

type embeddingRequest struct {
	Model          string          `json:"model"`
	Input          json.RawMessage `json:"input"`
	EncodingFormat string          `json:"encoding_format,omitempty"`
	Dimensions     int             `json:"dimensions,omitempty"`
	User           string          `json:"user,omitempty"`
}

type embeddingResponse struct {
	Object string `json:"object"`
	Data   []struct {
		Object    string          `json:"object"`
		Index     int             `json:"index"`
		Embedding json.RawMessage `json:"embedding"`
	} `json:"data"`
	Model string `json:"model"`
	Usage struct {
		PromptTokens int64 `json:"prompt_tokens"`
		TotalTokens  int64 `json:"total_tokens"`
	} `json:"usage"`
}

// handleEmbeddings 处理 POST /v1/embeddings。
func (s *Server) handleEmbeddings(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(io.LimitReader(r.Body, maxRequestBodyBytes+1))
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request", "invalid_request", "读取请求体失败: "+security.Redact(err.Error()))
		return
	}
	if len(body) > maxRequestBodyBytes {
		writeError(w, http.StatusRequestEntityTooLarge, "invalid_request", "request_too_large",
			fmt.Sprintf("请求体超过 %d 字节上限", maxRequestBodyBytes))
		return
	}
	var req embeddingRequest
	dec := json.NewDecoder(strings.NewReader(string(body)))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request", "invalid_request",
			"请求体解析失败: "+security.Redact(err.Error()))
		return
	}
	if strings.TrimSpace(req.Model) == "" {
		writeError(w, http.StatusBadRequest, "invalid_request", "invalid_request", "model 不能为空")
		return
	}
	inputs, err := embeddingInputs(req.Input)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request", "invalid_request", err.Error())
		return
	}
	if len(inputs) == 0 {
		writeError(w, http.StatusBadRequest, "invalid_request", "invalid_request", "input 不能为空")
		return
	}

	ep, err := s.curReg().LookupEmbedding(req.Model)
	if err != nil {
		var nf *registry.ModelNotFoundError
		if errors.As(err, &nf) {
			writeError(w, http.StatusNotFound, "model_not_found", "model_not_found",
				fmt.Sprintf("embedding 模型 %q 不在注册表", req.Model))
			return
		}
		writeError(w, http.StatusInternalServerError, "internal_error", "embedding_lookup_failed", security.Redact(err.Error()))
		return
	}
	key := strings.TrimSpace(os.Getenv(ep.CredentialRef))
	if key == "" {
		writeError(w, http.StatusInternalServerError, "internal_error", "credential_missing",
			fmt.Sprintf("embedding 端点 %q 的凭据 %s 未配置", ep.Name, ep.CredentialRef))
		return
	}

	upstreamBody, err := json.Marshal(map[string]any{
		"model":           ep.UpstreamModel,
		"input":           inputs,
		"encoding_format": firstNonEmpty(req.EncodingFormat, "float"),
		"dimensions":      req.Dimensions,
	})
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internal_error", "embedding_encode_failed", security.Redact(err.Error()))
		return
	}

	timeout := time.Duration(ep.TimeoutS * float64(time.Second))
	if timeout <= 0 {
		timeout = 60 * time.Second
	}
	ctx, cancel := context.WithTimeout(r.Context(), timeout)
	defer cancel()
	target := strings.TrimRight(ep.BaseURL, "/") + "/embeddings"
	upReq, err := http.NewRequestWithContext(ctx, http.MethodPost, target, strings.NewReader(string(upstreamBody)))
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internal_error", "embedding_request_failed", security.Redact(err.Error()))
		return
	}
	upReq.Header.Set("Content-Type", "application/json")
	upReq.Header.Set("Authorization", "Bearer "+key)

	client := &http.Client{Timeout: timeout}
	resp, err := client.Do(upReq)
	if err != nil {
		writeError(w, http.StatusBadGateway, "upstream_error", "embedding_upstream_error",
			"embedding 上游调用失败: "+security.Redact(err.Error()))
		return
	}
	defer resp.Body.Close()
	respBody, err := io.ReadAll(io.LimitReader(resp.Body, maxEmbeddingResponseBytes+1))
	if err != nil {
		writeError(w, http.StatusBadGateway, "upstream_error", "embedding_upstream_error",
			"读取 embedding 上游响应失败: "+security.Redact(err.Error()))
		return
	}
	if len(respBody) > maxEmbeddingResponseBytes {
		writeError(w, http.StatusBadGateway, "upstream_error", "embedding_upstream_error", "embedding 上游响应超过上限")
		return
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		if ra := resp.Header.Get("Retry-After"); ra != "" {
			w.Header().Set("Retry-After", ra)
		}
		snippet := security.Redact(string(respBody))
		if len(snippet) > 512 {
			snippet = snippet[:512] + "…"
		}
		writeError(w, resp.StatusCode, "upstream_error", "embedding_upstream_error",
			fmt.Sprintf("embedding 上游返回 %d: %s", resp.StatusCode, snippet))
		return
	}

	var out embeddingResponse
	if err := json.Unmarshal(respBody, &out); err != nil {
		writeError(w, http.StatusBadGateway, "upstream_error", "embedding_invalid_response",
			"embedding 上游响应不是合法 JSON: "+security.Redact(err.Error()))
		return
	}
	if len(out.Data) != len(inputs) {
		writeError(w, http.StatusBadGateway, "upstream_error", "embedding_invalid_response",
			fmt.Sprintf("embedding 上游返回 %d 条，期望 %d 条", len(out.Data), len(inputs)))
		return
	}
	// embedding 可以是 float 数组（encoding_format=float）或 base64 字符串
	// （OpenAI SDK 默认 base64）：两种都透传，只做「非空 + 同批同维」校验。
	dim := 0
	for _, d := range out.Data {
		size, err := embeddingSize(d.Embedding)
		if err != nil || size == 0 {
			writeError(w, http.StatusBadGateway, "upstream_error", "embedding_invalid_response", "embedding 上游返回空/非法向量")
			return
		}
		if dim == 0 {
			dim = size
		} else if size != dim {
			writeError(w, http.StatusBadGateway, "upstream_error", "embedding_invalid_response",
				"embedding 上游返回的向量维度不一致")
			return
		}
	}

	if s.callers != nil {
		tokens := out.Usage.PromptTokens
		if tokens == 0 {
			tokens = out.Usage.TotalTokens
		}
		s.callers.recordUsage(callerIdentityOf(r), tokens)
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(respBody)
}

// embeddingInputs 只接受 OpenAI 的 string / []string 两种 input；
// token 数组形态（[]int / [][]int）不在此层展开，显式 400，⛔ 不猜。
func embeddingInputs(raw json.RawMessage) ([]string, error) {
	if len(raw) == 0 {
		return nil, fmt.Errorf("input 缺失")
	}
	var one string
	if err := json.Unmarshal(raw, &one); err == nil {
		if strings.TrimSpace(one) == "" {
			return nil, fmt.Errorf("input 不能为空字符串")
		}
		return []string{one}, nil
	}
	var many []string
	if err := json.Unmarshal(raw, &many); err == nil {
		for _, text := range many {
			if strings.TrimSpace(text) == "" {
				return nil, fmt.Errorf("input 数组不能含空字符串")
			}
		}
		return many, nil
	}
	return nil, fmt.Errorf("input 只接受字符串或字符串数组")
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}

// embeddingSize 返回向量元素数：float 数组按长度；base64 字符串按解码后字节数/4
// （float32 每元素 4 字节；只用于同批一致性检查，不参与语义计算）。
func embeddingSize(raw json.RawMessage) (int, error) {
	if len(raw) == 0 {
		return 0, fmt.Errorf("空向量")
	}
	var arr []float64
	if err := json.Unmarshal(raw, &arr); err == nil {
		return len(arr), nil
	}
	var encoded string
	if err := json.Unmarshal(raw, &encoded); err != nil {
		return 0, err
	}
	decoded, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil {
		return 0, err
	}
	return len(decoded) / 4, nil
}
