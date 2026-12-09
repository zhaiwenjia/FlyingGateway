// 日期: 2026-11-30 22:34:51.227
// 作者: Zhai Wenjia

package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/zhaiwenjia/FlyingGateway/internal/registry"
)

// `GET /v1/limits`（SDD specs/002-quota-visibility）的自证。
//
// ⚠️ 语义订正（老宅 2026-11-30）：「只能发同一个模型的令牌池的并发上限」——
// 不同模型的 key 不能互相顶替，把它们相加会给出一个永远用不上、只会导致 429 的
// 大数字 ⇒ 端点按**模型**分组，每个模型给出自己的上限。

// loadEndpointRegistry 用**真实配置**里的前 N 个端点造一份临时注册表，
// 并把它们的 credential_ref 依次换成 refs。
// 不手写 JSON：手写会把「加载器认哪些字段」变成测试的假设，真配置一改就失效。
func loadEndpointRegistry(t *testing.T, refs []string) *registry.Registry {
	return loadEndpointRegistryCaps(t, refs, nil)
}

// loadEndpointRegistryCaps 额外可设每个端点的 concurrency_limit（nil 项不改原配置）。
func loadEndpointRegistryCaps(t *testing.T, refs []string, caps []int64) *registry.Registry {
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
	if len(eps) < len(refs) {
		t.Fatalf("配置端点不足：要 %d 个，只有 %d 个", len(refs), len(eps))
	}
	chosen := make([]any, 0, len(refs))
	for i, ref := range refs {
		ep, _ := eps[i].(map[string]any)
		ep["credential_ref"] = ref
		if i < len(caps) {
			ep["concurrency_limit"] = caps[i]
		}
		chosen = append(chosen, ep)
	}
	doc["endpoints"] = chosen
	// ⚠️ 2026-12-10：本夹具只保留**前 N 个端点**，而正式配置的 callers.scope 列的是
	// 全部模型 / 端点 ⇒ 原样带入会触发加载期自检「scope.models 引用不存在的模型」。
	// 本用例测的是 /v1/limits，与鉴权无关 ⇒ 临时配置里去掉 callers（鉴权由
	// caller_required_test.go / caller_virtual_test.go 覆盖）。
	delete(doc, "callers")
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

type limitsBody struct {
	Object string `json:"object"`
	Models []struct {
		Model               string `json:"model"`
		EndpointConcurrency int64  `json:"endpoint_concurrency_limit"`
		KeyConcurrency      int64  `json:"key_concurrency_total"`
		ConcurrencyLimit    int64  `json:"concurrency_limit"`
		Pools               []struct {
			CredentialRef  string `json:"credential_ref"`
			KeyConcurrency int64  `json:"key_concurrency_total"`
			Keys           []struct {
				Index       int   `json:"index"`
				Concurrency int64 `json:"concurrency_limit"`
			} `json:"keys"`
		} `json:"pools"`
	} `json:"models"`
	// 旧的全局合计字段必须消失（跨模型相加是错的）。
	TotalKeyConcurrency *int64 `json:"total_key_concurrency"`
}

func decodeLimits(t *testing.T, rec *httptest.ResponseRecorder) limitsBody {
	t.Helper()
	if rec.Code != http.StatusOK {
		t.Fatalf("状态码应为 200，实得 %d：%s", rec.Code, rec.Body.String())
	}
	var got limitsBody
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatalf("响应不是合法 JSON: %v", err)
	}
	return got
}

func TestHandleLimitsSameModelPoolsAddUp(t *testing.T) {
	// 同一个模型、一个池、两把 key、每把 2 ⇒ 该模型 4（同模型内可叠加）。
	const ref = "TEST_LIMITS_KEY"
	t.Setenv(ref, "tok-AAA,tok-BBB")
	s := &Server{
		pools: newPoolManager(0, 0, time.Second, map[string]*poolLimits{
			ref: {perKeyConcurrency: 2},
		}, nil, nil),
	}
	s.cfg.Store(&gatewayCfg{reg: loadEndpointRegistry(t, []string{ref})})

	rec := httptest.NewRecorder()
	s.handleLimits(rec, httptest.NewRequest(http.MethodGet, "/v1/limits", nil))
	body := rec.Body.String()
	for _, secret := range []string{"tok-AAA", "tok-BBB", "tok-"} {
		if strings.Contains(body, secret) {
			t.Fatalf("响应体泄露了令牌片段 %q：%s", secret, body)
		}
	}
	got := decodeLimits(t, rec)
	if got.Object != "list" || len(got.Models) != 1 {
		t.Fatalf("应只下发 1 个模型：%+v", got)
	}
	m := got.Models[0]
	if len(m.Pools) != 1 || m.Pools[0].CredentialRef != ref {
		t.Fatalf("池视图不对：%+v", m.Pools)
	}
	if len(m.Pools[0].Keys) != 2 {
		t.Fatalf("两把 key 应下发两条，实得 %d", len(m.Pools[0].Keys))
	}
	if m.ConcurrencyLimit != 4 {
		t.Fatalf("同模型两把 key 各 2 ⇒ 上限应为 4，实得 %d", m.ConcurrencyLimit)
	}
}

func TestHandleLimitsDifferentModelsNotSummed(t *testing.T) {
	// ⭐ 语义订正的核心用例：两个**不同模型**各 1 把 key、每把 2
	// ⇒ 每个模型各自 2；⛔ 不能给出「合计 4」（那些 key 不能互相顶替）。
	a, b := "TEST_LIMITS_MODEL_A", "TEST_LIMITS_MODEL_B"
	t.Setenv(a, "tok-A")
	t.Setenv(b, "tok-B")
	s := &Server{
		pools: newPoolManager(0, 0, time.Second, map[string]*poolLimits{
			a: {perKeyConcurrency: 2},
			b: {perKeyConcurrency: 2},
		}, nil, nil),
	}
	s.cfg.Store(&gatewayCfg{reg: loadEndpointRegistry(t, []string{a, b})})

	rec := httptest.NewRecorder()
	s.handleLimits(rec, httptest.NewRequest(http.MethodGet, "/v1/limits", nil))
	got := decodeLimits(t, rec)
	if len(got.Models) != 2 {
		t.Fatalf("两个不同模型应各下发一条，实得 %d：%+v", len(got.Models), got.Models)
	}
	for _, m := range got.Models {
		if m.ConcurrencyLimit != 2 {
			t.Fatalf("模型 %s 自己的上限应为 2（⛔ 不能跨模型相加），实得 %d",
				m.Model, m.ConcurrencyLimit)
		}
	}
	if got.TotalKeyConcurrency != nil {
		t.Fatalf("全局合计字段必须去掉（跨模型相加会给出用不上的数字），实得 %d",
			*got.TotalKeyConcurrency)
	}
}

func TestHandleLimitsUnconfiguredIsZero(t *testing.T) {
	// 未配置 concurrency_per_key ⇒ 该模型上限 0（未知/不限），⛔ 不造默认值。
	const ref = "TEST_LIMITS_KEY_UNSET"
	t.Setenv(ref, "tok-CCC")
	s := &Server{pools: newPoolManager(0, 0, time.Second, nil, nil, nil)}
	s.cfg.Store(&gatewayCfg{reg: loadEndpointRegistry(t, []string{ref})})

	rec := httptest.NewRecorder()
	s.handleLimits(rec, httptest.NewRequest(http.MethodGet, "/v1/limits", nil))
	got := decodeLimits(t, rec)
	if len(got.Models) != 1 || len(got.Models[0].Pools) != 1 {
		t.Fatalf("应下发 1 个模型 1 个池：%+v", got)
	}
	// 令牌池未配每 key 上限 ⇒ 唯一生效的是端点总闸（取它，而不是 0）。
	if got.Models[0].KeyConcurrency != 0 {
		t.Fatalf("令牌池未配置应为 0，实得 %d", got.Models[0].KeyConcurrency)
	}
	if got.Models[0].ConcurrencyLimit != got.Models[0].EndpointConcurrency {
		t.Fatalf("只有端点总闸时生效值应等于它：endpoint=%d limit=%d",
			got.Models[0].EndpointConcurrency, got.Models[0].ConcurrencyLimit)
	}
	if got.Models[0].Pools[0].Keys[0].Concurrency != 0 {
		t.Fatalf("每 key 上限应为 0，实得 %d", got.Models[0].Pools[0].Keys[0].Concurrency)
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

func TestHandleLimitsTakesMinOfEndpointAndPool(t *testing.T) {
	// ⭐ 老宅 2026-11-30 订正：生效上限 = min(模型/端点总闸, 令牌池每 key 之和)，
	// 因为两道闸在网关里是**同时**强制的 —— 取大等于给下游一个跑不到的数字。
	const ref = "TEST_LIMITS_MIN_KEY"
	t.Setenv(ref, "tok-M1,tok-M2,tok-M3") // 3 把 key
	s := &Server{
		pools: newPoolManager(0, 0, time.Second, map[string]*poolLimits{
			ref: {perKeyConcurrency: 4}, // 池侧 3×4 = 12
		}, nil, nil),
	}
	s.cfg.Store(&gatewayCfg{reg: loadEndpointRegistryCaps(t, []string{ref}, []int64{8})})

	rec := httptest.NewRecorder()
	s.handleLimits(rec, httptest.NewRequest(http.MethodGet, "/v1/limits", nil))
	got := decodeLimits(t, rec)
	m := got.Models[0]
	if m.EndpointConcurrency != 8 {
		t.Fatalf("端点总闸应为 8，实得 %d", m.EndpointConcurrency)
	}
	if m.KeyConcurrency != 12 {
		t.Fatalf("令牌池之和应为 12，实得 %d", m.KeyConcurrency)
	}
	if m.ConcurrencyLimit != 8 {
		t.Fatalf("两道闸取小 ⇒ 8（池 12 被端点 8 封顶），实得 %d", m.ConcurrencyLimit)
	}
}

func TestHandleLimitsPoolSmallerThanEndpoint(t *testing.T) {
	const ref = "TEST_LIMITS_MIN_KEY2"
	t.Setenv(ref, "tok-N1") // 1 把 key × 2 = 2 < 端点 8
	s := &Server{
		pools: newPoolManager(0, 0, time.Second, map[string]*poolLimits{
			ref: {perKeyConcurrency: 2},
		}, nil, nil),
	}
	s.cfg.Store(&gatewayCfg{reg: loadEndpointRegistryCaps(t, []string{ref}, []int64{8})})

	rec := httptest.NewRecorder()
	s.handleLimits(rec, httptest.NewRequest(http.MethodGet, "/v1/limits", nil))
	got := decodeLimits(t, rec)
	if got.Models[0].ConcurrencyLimit != 2 {
		t.Fatalf("池侧更小 ⇒ 2，实得 %d", got.Models[0].ConcurrencyLimit)
	}
}
