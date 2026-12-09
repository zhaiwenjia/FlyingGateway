// 日期: 2026-12-05 15:30:00.000
// 作者: Zhai Wenjia

package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/zhaiwenjia/FlyingGateway/internal/introspect"
	"github.com/zhaiwenjia/FlyingGateway/internal/registry"
)

// 虚拟 key 接入鉴权面的回归锁（REQ-20261205-008 AC-7 / AC-9）。
//
// 三条不能退让：
//  1. 静态 callers 命中时**不许**调 introspection（否则静态流量被 NGAS 拖慢/拖挂）；
//  2. 静态未命中且 NGAS 说 active ⇒ 身份是 `user:<id>`（归因/审计靠它）；
//  3. 没启用 introspection 时，`callers` 为空仍是开放模式（行为逐位不变）。

func staticCallerForTest(name, key string) registry.Caller {
	return registry.Caller{
		Name: name,
		Keys: []registry.CallerKey{{
			KeyHash:   sha256hex(key),
			ExpiresAt: time.Now().Add(time.Hour),
		}},
		Scope: registry.CallerScope{Models: []string{"m"}, Endpoints: []string{"/v1/responses"}},
	}
}

func serveWith(ca *callerAuth, key string) (*httptest.ResponseRecorder, string) {
	var seen string
	h := ca.wrap(func(w http.ResponseWriter, r *http.Request) {
		if e, ok := r.Context().Value(callerIdentityKey{}).(*callerEntry); ok {
			seen = e.name
		}
		w.WriteHeader(http.StatusOK)
	})
	req := httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
	if key != "" {
		req.Header.Set("Authorization", "Bearer "+key)
	}
	rec := httptest.NewRecorder()
	h(rec, req)
	return rec, seen
}

func introspectServer(t *testing.T, activeKey string, hits *atomic.Int64) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		var body map[string]string
		_ = json.NewDecoder(r.Body).Decode(&body)
		if body["token"] == activeKey {
			_, _ = w.Write([]byte(`{"active":true,"user_id":"alice","tenant_id":"t1","scope":{"models":[]}}`))
			return
		}
		_, _ = w.Write([]byte(`{"active":false}`))
	}))
}

func TestStaticCallerDoesNotIntrospect(t *testing.T) {
	var hits atomic.Int64
	srv := introspectServer(t, "ngk_virtual", &hits)
	defer srv.Close()

	ca := newCallerAuth([]registry.Caller{staticCallerForTest("static", "ck-static")}, nil, nil, nil, false)
	ca.SetIntrospector(introspect.New(srv.URL, "svc", time.Second))

	rec, seen := serveWith(ca, "ck-static")
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	if seen != "static" {
		t.Fatalf("identity = %q, want static", seen)
	}
	if got := hits.Load(); got != 0 {
		t.Fatalf("introspect hits = %d, want 0（静态命中不许打 NGAS）", got)
	}
}

func TestVirtualKeyFallback(t *testing.T) {
	var hits atomic.Int64
	srv := introspectServer(t, "ngk_virtual", &hits)
	defer srv.Close()

	ca := newCallerAuth([]registry.Caller{staticCallerForTest("static", "ck-static")}, nil, nil, nil, false)
	ca.SetIntrospector(introspect.New(srv.URL, "svc", time.Second))

	rec, seen := serveWith(ca, "ngk_virtual")
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	if seen != "user:alice" {
		t.Fatalf("identity = %q, want user:alice", seen)
	}
	if got := hits.Load(); got != 1 {
		t.Fatalf("introspect hits = %d, want 1", got)
	}

	rec, _ = serveWith(ca, "ngk_unknown")
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("unknown status = %d, want 401", rec.Code)
	}
}

func TestIntrospectUnavailableFailsClosed(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer srv.Close()

	ca := newCallerAuth(nil, nil, nil, nil, false)
	ca.SetIntrospector(introspect.New(srv.URL, "svc", 200*time.Millisecond))

	rec, _ := serveWith(ca, "ngk_anything")
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("status = %d, want 401（fail-closed）", rec.Code)
	}
}

// TestDisabledIntrospectStillRequiresAuth 是 2026-12-10 漏洞修复的回归锁：
// 旧语义是「既无静态 entries、也未 SetIntrospector ⇒ 开放模式放行」——
// 那正是「配置没登记就等于不鉴权」的漏洞根因。修复后必须 401。
// 反向锁（开放模式仍可用）见 TestExplicitAllowAnonymousStillOpen。
func TestDisabledIntrospectStillRequiresAuth(t *testing.T) {
	ca := newCallerAuth(nil, nil, nil, nil, false) // 既无静态 entries，也未 SetIntrospector
	rec, _ := serveWith(ca, "any-key")
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("status = %d, want 401（无登记 ⇒ 默认拒绝，⛔ 不再按空 callers 推断开放）", rec.Code)
	}
}

// TestExplicitAllowAnonymousStillOpen 是上一条的反向锁：只有显式 allowAnonymous
// （--allow-open）才放行 —— 修法保留单机形态，但必须是显式动作。
func TestExplicitAllowAnonymousStillOpen(t *testing.T) {
	ca := newCallerAuth(nil, nil, nil, nil, true)
	rec, _ := serveWith(ca, "any-key")
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200（显式开放模式）", rec.Code)
	}
}

// 复核 P0 回归锁：虚拟 caller 的 scope 为空（占位）时，scope 闸必须**放行**。
// 修前实测：`scopeCheck` 用空切片 `slices.Contains` 恒 false ⇒ 所有 chat 请求 403。
func TestEmptyScopeIsUnrestricted(t *testing.T) {
	e := &callerEntry{name: "user:alice"}
	if got := e.scopeCheck("any-model", "any-endpoint", 1); got != "" {
		t.Fatalf("空 scope 应放行，got %q", got)
	}

	// P2-2 回归：只填 models、endpoints 为空 ⇒ model 按白名单、endpoint 不限制。
	e3 := &callerEntry{name: "user:carol", scope: registry.CallerScope{Models: []string{"m1"}}}
	if got := e3.scopeCheck("m1", "any-endpoint", 1); got != "" {
		t.Fatalf("models 命中 + endpoints 空应放行，got %q", got)
	}
	if got := e3.scopeCheck("m2", "any-endpoint", 1); got == "" {
		t.Fatal("models 未命中必须拒")
	}

	// 可观测性：拒绝原因要带出允许列表（审计与 403 body 共用这个字符串）。
	if got := e3.scopeCheck("m2", "any-endpoint", 1); !strings.Contains(got, "allowed: m1") {
		t.Fatalf("拒绝原因应带 allowed 列表，got %q", got)
	}

	// P2-3 反向锁：endpoints 非空时 scopeCheck 必须按白名单（变异成恒 true 会红）。
	e4 := &callerEntry{name: "user:dave", scope: registry.CallerScope{Endpoints: []string{"e1"}}}
	if got := e4.scopeCheck("any-model", "e2", 1); got == "" {
		t.Fatal("endpoints 非空时，不在白名单的端点必须被拒")
	}
	if got := e4.scopeCheck("any-model", "e1", 1); got != "" {
		t.Fatalf("白名单内的端点应允许，got %q", got)
	}

	// 反向锁：填了 models 就必须按白名单拒（别把「空=不限制」写成「永远不限制」）。
	e2 := &callerEntry{name: "user:bob", scope: registry.CallerScope{Models: []string{"m1"}, Endpoints: []string{"e1"}}}
	if got := e2.scopeCheck("m2", "e1", 1); got == "" {
		t.Fatal("非白名单 model 必须被拒")
	}
	if got := e2.scopeCheck("m1", "e2", 1); got == "" {
		t.Fatal("非白名单 endpoint 必须被拒")
	}
}
