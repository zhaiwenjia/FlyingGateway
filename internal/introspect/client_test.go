// 日期: 2026-12-05 15:24:00.000
// 作者: Zhai Wenjia

package introspect

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

// 这条测试钉死契约：token 放在 body、服务令牌放在 Authorization、
// 401 与非 200 必须区分（AC-7/AC-8 的前提）。
func TestLookupContract(t *testing.T) {
	var gotAuth, gotToken string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			t.Errorf("method = %s, want POST", r.Method)
		}
		gotAuth = r.Header.Get("Authorization")
		var body map[string]string
		_ = json.NewDecoder(r.Body).Decode(&body)
		gotToken = body["token"]
		_ = json.NewEncoder(w).Encode(map[string]any{
			"active":     true,
			"user_id":    "alice",
			"tenant_id":  "t1",
			"scope":      map[string]any{"models": []string{}},
			"expires_at": "2027-03-05T00:00:00Z",
		})
	}))
	defer srv.Close()

	c := New(srv.URL, "svc-token", time.Second)
	got, err := c.Lookup(context.Background(), "ngk_abc")
	if err != nil {
		t.Fatalf("Lookup: %v", err)
	}
	if gotAuth != "Bearer svc-token" {
		t.Errorf("Authorization = %q", gotAuth)
	}
	if gotToken != "ngk_abc" {
		t.Errorf("body token = %q（token 必须放 body，不进 URL）", gotToken)
	}
	if !got.Active || got.UserID != "alice" || got.TenantID != "t1" {
		t.Errorf("result = %+v", got)
	}
	if got.ExpiresAt.IsZero() {
		t.Error("expires_at 未解析")
	}
}

func TestLookupInactiveIsNotError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"active":false}`))
	}))
	defer srv.Close()

	got, err := New(srv.URL, "t", time.Second).Lookup(context.Background(), "ngk_x")
	if err != nil {
		t.Fatalf("inactive 不应是错误: %v", err)
	}
	if got.Active {
		t.Error("active 应为 false")
	}
}

func TestLookupServiceTokenRejected(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(`{"error":"unauthorized"}`))
	}))
	defer srv.Close()

	_, err := New(srv.URL, "bad", time.Second).Lookup(context.Background(), "ngk_x")
	if !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("err = %v, want ErrUnauthorized", err)
	}
}

func TestLookupServerError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer srv.Close()

	if _, err := New(srv.URL, "t", time.Second).Lookup(context.Background(), "ngk_x"); err == nil {
		t.Fatal("503 必须返回错误（由调用方按 fail_mode 处理）")
	}
}

func TestLookupActiveWithoutUserIDIsError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"active":true}`))
	}))
	defer srv.Close()

	if _, err := New(srv.URL, "t", time.Second).Lookup(context.Background(), "ngk_x"); err == nil {
		t.Fatal("active=true 但缺 user_id 必须报错（归因不能丢）")
	}
}
