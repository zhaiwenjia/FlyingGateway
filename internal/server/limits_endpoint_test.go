// 日期: 2026-11-30 22:03:47.905
// 作者: Zhai Wenjia

package server

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"net/http"
	"net/http/httptest"

	"github.com/zhaiwenjia/FlyingGateway/internal/registry"
)

// `GET /v1/limits`（SDD specs/002-quota-visibility AC-3/AC-4）的自证。
//
// 为什么要有它：agentd 要按「上游能同时接几个请求」来定 worker 数；这个数字只有
// 网关知道（令牌池与配额都在网关里）。⛔ 但绝不能把令牌本身下发 —— 用例里专门
// 断言响应体不含令牌明文（哪怕是前缀也不行）。

// loadSingleEndpointRegistry 用**真实配置**里的第一个端点造一份临时注册表。
// 不手写 JSON：手写会把「加载器认哪些字段」变成测试的假设，真配置一改就失效。
func loadSingleEndpointRegistry(t *testing.T, credentialRef string) *registry.Registry {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("..", "..", "config", "gateway.json"))
	if err != nil {
		t.Fatalf("读不到网关配置: %v", err)
	}
	var doc map[string]any
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatalf("配置不是合法 JSON: %v", err)
	}
	eps, _ := doc["endpoints"].([]any)
	if len(eps) == 0 {
		t.Fatal("配置里没有端点，无法造测试注册表")
	}
	first, _ := eps[0].(map[string]any)
	first["credential_ref"] = credentialRef
	doc["endpoints"] = []any{first}
	if chain, ok := doc["fallback_chains"].(map[string]any); ok {
		for k := range chain {
			delete(chain, k)
		}
	}
	out, err := json.Marshal(doc)
	if err != nil {
		t.Fatalf("临时配置序列化失败: %v", err)
	}
	path := filepath.Join(t.TempDir(), "gateway.json")
	if err := os.WriteFile(path, out, 0o600); err != nil {
		t.Fatalf("写临时配置失败: %v", err)
	}
	reg, err := registry.Load(path)
	if err != nil {
		t.Fatalf("加载临时注册表失败: %v", err)
	}
	return reg
}

func TestHandleLimitsExposesPerKeyConcurrency(t *testing.T) {
	const ref = "TEST_LIMITS_KEY"
	t.Setenv(ref, "tok-AAA,tok-BBB")
	reg := loadSingleEndpointRegistry(t, ref)
	s := &Server{
		pools: newPoolManager(0, 0, time.Second, map[string]*poolLimits{
			ref: {perKeyConcurrency: 2},
		}, nil, nil),
	}
	s.cfg.Store(&gatewayCfg{reg: reg})

	rec := httptest.NewRecorder()
	s.handleLimits(rec, httptest.NewRequest(http.MethodGet, "/v1/limits", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("状态码应为 200，实得 %d：%s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	// 安全锁：令牌明文（及其前缀）绝不能出现在响应里。
	for _, secret := range []string{"tok-AAA", "tok-BBB", "tok-"} {
		if strings.Contains(body, secret) {
			t.Fatalf("响应体泄露了令牌片段 %q：%s", secret, body)
		}
	}

	var got struct {
		Object    string `json:"object"`
		Endpoints []struct {
			Endpoint            string `json:"endpoint"`
			CredentialRef       string `json:"credential_ref"`
			EndpointConcurrency int64  `json:"endpoint_concurrency_limit"`
			Keys                []struct {
				Index       int   `json:"index"`
				Concurrency int64 `json:"concurrency_limit"`
			} `json:"keys"`
		} `json:"endpoints"`
		TotalKeyConcurrency int64 `json:"total_key_concurrency"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatalf("响应不是合法 JSON: %v", err)
	}
	if got.Object != "list" || len(got.Endpoints) != 1 {
		t.Fatalf("形状不对: object=%q endpoints=%d", got.Object, len(got.Endpoints))
	}
	ep := got.Endpoints[0]
	if ep.CredentialRef != ref {
		t.Fatalf("credential_ref 应逐字回显，实得 %q", ep.CredentialRef)
	}
	if len(ep.Keys) != 2 {
		t.Fatalf("两把 key 应下发两条，实得 %d", len(ep.Keys))
	}
	for _, k := range ep.Keys {
		if k.Concurrency != 2 {
			t.Fatalf("每 key 并发上限应为 2，实得 %d（index %d）", k.Concurrency, k.Index)
		}
	}
	if got.TotalKeyConcurrency != 4 {
		t.Fatalf("合计应 = 2×2 = 4（不同 key 可叠加），实得 %d", got.TotalKeyConcurrency)
	}
}

func TestHandleLimitsUnconfiguredIsZero(t *testing.T) {
	// 未配置 concurrency_per_key ⇒ 下发 0（不限），⛔ 不造默认值。
	const ref = "TEST_LIMITS_KEY_UNSET"
	t.Setenv(ref, "tok-CCC")
	reg := loadSingleEndpointRegistry(t, ref)
	s := &Server{pools: newPoolManager(0, 0, time.Second, nil, nil, nil)}
	s.cfg.Store(&gatewayCfg{reg: reg})

	rec := httptest.NewRecorder()
	s.handleLimits(rec, httptest.NewRequest(http.MethodGet, "/v1/limits", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("状态码应为 200，实得 %d", rec.Code)
	}
	var got struct {
		Endpoints []struct {
			Keys []struct {
				Concurrency int64 `json:"concurrency_limit"`
			} `json:"keys"`
		} `json:"endpoints"`
		TotalKeyConcurrency int64 `json:"total_key_concurrency"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatalf("响应不是合法 JSON: %v", err)
	}
	if len(got.Endpoints) != 1 || len(got.Endpoints[0].Keys) != 1 {
		t.Fatalf("应下发 1 个端点 1 把 key：%+v", got)
	}
	if got.Endpoints[0].Keys[0].Concurrency != 0 {
		t.Fatalf("未配置应下发 0（不限），实得 %d", got.Endpoints[0].Keys[0].Concurrency)
	}
	if got.TotalKeyConcurrency != 0 {
		t.Fatalf("合计应为 0（含义 = 不限），实得 %d", got.TotalKeyConcurrency)
	}
}

func TestHandleLimitsNilRegistry(t *testing.T) {
	// 启动竞态：配置还没装载时被探测 ⇒ 必须 200 + 空列表，⛔ 不能崩。
	s := &Server{}
	rec := httptest.NewRecorder()
	s.handleLimits(rec, httptest.NewRequest(http.MethodGet, "/v1/limits", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("配置未装载时应 200 + 空列表，实得 %d", rec.Code)
	}
}
