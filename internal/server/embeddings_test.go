// 日期: 2026-11-30 00:45:00.000
// 作者: Zhai Wenjia

package server

import (
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/zhaiwenjia/FlyingGateway/internal/registry"
	"github.com/zhaiwenjia/FlyingGateway/internal/telemetry"
)

// newEmbeddingGateway 起一个只带 embedding 路由的网关（对话端点用 primaryEP 占位）。
func newEmbeddingGateway(t *testing.T, upstreamURL string, timeoutS float64) *httptest.Server {
	t.Helper()
	t.Setenv("TEST_EMBED_KEY", "sk-embed-test")
	reg := writeRegistry(t, []epSpec{primaryEP(upstreamURL)}, nil, map[string]any{
		"embeddings": []map[string]any{
			{
				"name":           "local-embed",
				"base_url":       upstreamURL,
				"model":          "bge-m3",
				"upstream_model": "bge-m3-upstream",
				"credential_ref": "TEST_EMBED_KEY",
				"timeout_s":      timeoutS,
			},
		},
	})
	srv, err := New(Options{
		Registry:            reg,
		Tracer:              telemetry.NewTracer(&telemetry.InMemoryExporter{}),
		Metrics:             telemetry.NewMetrics(),
		AllowLoopbackEgress: true,
		// 测试脚手架显式开放模式（2026-12-10 起生产默认强制鉴权）。
		AllowAnonymous: true,
		Logger:         slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)
	return ts
}

func postEmbedding(t *testing.T, url, body string) (*http.Response, map[string]any) {
	t.Helper()
	resp, err := http.Post(url+"/v1/embeddings", "application/json", strings.NewReader(body))
	if err != nil {
		t.Fatalf("POST /v1/embeddings: %v", err)
	}
	return resp, readBody(t, resp)
}

func TestEmbeddingsForwardsAndValidates(t *testing.T) {
	var gotPath, gotAuth, gotModel string
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		gotAuth = r.Header.Get("Authorization")
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		gotModel, _ = body["model"].(string)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"object":"list","data":[{"object":"embedding","index":0,"embedding":[0.1,0.2,0.3]}],"model":"bge-m3-upstream","usage":{"prompt_tokens":3,"total_tokens":3}}`))
	}))
	defer up.Close()

	gw := newEmbeddingGateway(t, up.URL, 5)
	resp, out := postEmbedding(t, gw.URL, `{"model":"bge-m3","input":"hello"}`)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status=%d body=%v", resp.StatusCode, out)
	}
	data, _ := out["data"].([]any)
	if len(data) != 1 {
		t.Fatalf("data len=%d", len(data))
	}
	if gotPath != "/embeddings" {
		t.Fatalf("upstream path=%q", gotPath)
	}
	if gotAuth != "Bearer sk-embed-test" {
		t.Fatalf("upstream auth=%q", gotAuth)
	}
	if gotModel != "bge-m3-upstream" {
		t.Fatalf("upstream model=%q（应为 upstream_model 映射）", gotModel)
	}
}

func TestEmbeddingsBatchInput(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"object":"list","data":[{"object":"embedding","index":0,"embedding":[0.1]},{"object":"embedding","index":1,"embedding":[0.2]}],"usage":{"prompt_tokens":4}}`))
	}))
	defer up.Close()
	gw := newEmbeddingGateway(t, up.URL, 5)
	resp, out := postEmbedding(t, gw.URL, `{"model":"bge-m3","input":["a","b"]}`)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status=%d body=%v", resp.StatusCode, out)
	}
	data, _ := out["data"].([]any)
	if len(data) != 2 {
		t.Fatalf("data len=%d", len(data))
	}
}

func TestEmbeddingsModelNotFound(t *testing.T) {
	gw := newEmbeddingGateway(t, "http://127.0.0.1:1", 5)
	resp, out := postEmbedding(t, gw.URL, `{"model":"nope","input":"hi"}`)
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("status=%d body=%v", resp.StatusCode, out)
	}
	errObj, _ := out["error"].(map[string]any)
	if errObj["code"] != "model_not_found" {
		t.Fatalf("code=%v", errObj["code"])
	}
}

func TestEmbeddingsRejectsBadInput(t *testing.T) {
	gw := newEmbeddingGateway(t, "http://127.0.0.1:1", 5)
	for _, body := range []string{
		`{"model":"bge-m3","input":123}`,
		`{"model":"bge-m3","input":""}`,
		`{"model":"bge-m3","input":[]}`,
		`{"model":"bge-m3","input":["ok",""]}`,
		`{"model":"bge-m3","input":"hi","bogus":1}`,
	} {
		resp, out := postEmbedding(t, gw.URL, body)
		if resp.StatusCode != http.StatusBadRequest {
			t.Fatalf("body=%s status=%d out=%v", body, resp.StatusCode, out)
		}
	}
}

func TestEmbeddingsUpstreamErrorPreservesRetryAfter(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Retry-After", "7")
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = w.Write([]byte(`{"error":{"message":"rate limited sk-secret"}}`))
	}))
	defer up.Close()
	gw := newEmbeddingGateway(t, up.URL, 5)
	resp, out := postEmbedding(t, gw.URL, `{"model":"bge-m3","input":"hi"}`)
	if resp.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("status=%d out=%v", resp.StatusCode, out)
	}
	if resp.Header.Get("Retry-After") != "7" {
		t.Fatalf("Retry-After=%q", resp.Header.Get("Retry-After"))
	}
	errObj, _ := out["error"].(map[string]any)
	msg, _ := errObj["message"].(string)
	if strings.Contains(msg, "sk-secret") {
		t.Fatalf("上游凭据未脱敏: %q", msg)
	}
}

func TestEmbeddingsRejectsInvalidUpstreamShape(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"object":"list","data":[]}`))
	}))
	defer up.Close()
	gw := newEmbeddingGateway(t, up.URL, 5)
	resp, out := postEmbedding(t, gw.URL, `{"model":"bge-m3","input":"hi"}`)
	if resp.StatusCode != http.StatusBadGateway {
		t.Fatalf("status=%d out=%v", resp.StatusCode, out)
	}
	errObj, _ := out["error"].(map[string]any)
	if errObj["code"] != "embedding_invalid_response" {
		t.Fatalf("code=%v", errObj["code"])
	}
}

func TestEmbeddingsRouteIsRegistered(t *testing.T) {
	// 反向锁：路由必须真的挂在 Handler 上（不是只写了函数）。
	gw := newEmbeddingGateway(t, "http://127.0.0.1:1", 5)
	resp, err := http.Post(gw.URL+"/v1/embeddings", "application/json", strings.NewReader(`{"model":"bge-m3","input":"hi"}`))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		t.Fatal("/v1/embeddings 未注册（404）")
	}
}

func TestEmbeddingRegistryValidation(t *testing.T) {
	// 直接测注册表：缺字段/明文凭据/重复模型都要启动失败。
	base := func() map[string]any {
		return map[string]any{
			"name": "e1", "base_url": "http://127.0.0.1:1/v1",
			"model": "bge-m3", "upstream_model": "bge-m3",
			"credential_ref": "EMBED_KEY", "timeout_s": 60,
		}
	}
	cases := []struct {
		name   string
		mutate func(map[string]any)
	}{
		{"缺模型", func(m map[string]any) { delete(m, "model") }},
		{"明文密钥", func(m map[string]any) { m["credential_ref"] = "sk-live-xxx" }},
		{"零超时", func(m map[string]any) { m["timeout_s"] = 0 }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			m := base()
			tc.mutate(m)
			raw, _ := json.Marshal(map[string]any{
				"strategy":   "priority",
				"endpoints":  []map[string]any{primaryEP("http://127.0.0.1:1").toWire()},
				"embeddings": []map[string]any{m},
			})
			path := filepath.Join(t.TempDir(), "registry.json")
			if err := os.WriteFile(path, raw, 0o600); err != nil {
				t.Fatal(err)
			}
			_, err := registry.Load(path)
			if err == nil {
				t.Fatal("应启动失败")
			}
		})
	}
}
