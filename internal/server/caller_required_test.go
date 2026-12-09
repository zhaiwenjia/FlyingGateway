// 日期: 2026-12-10 00:52:00.000
// 作者: Zhai Wenjia
package server

import (
	"net/http"
	"testing"
	"time"
)

// 本文件钉住 2026-12-10 修的鉴权漏洞：**没有有效调用方 key 就不能通过校验**。
//
// 修复前的形态（漏洞）：`registry.callers` 为空 ⇒ `callerAuth.enabled()` 返回
// false ⇒ `wrap` 直接放行，`GET /v1/models` / `POST /v1/responses` 对无 key、
// 错 key 一律 200。真实部署（127.0.0.1:8899）正是这种形态。
//
// 修复后：默认强制鉴权，只有显式 `Options.AllowAnonymous`（--allow-open）才开放。
// 四个判据：缺 key / 空 key / 非 Bearer / 错 key ⇒ 401；正确 key ⇒ 200。

// TestNoCallersStillRequiresAuth 断言「没登记 callers」不再等于「不鉴权」。
func TestNoCallersStillRequiresAuth(t *testing.T) {
	// tweak 在 newEnv 的默认开放模式之后执行 ⇒ 这里强制生产默认语义。
	e := newEnv(t, func(base string) []epSpec { return []epSpec{primaryEP(base)} }, nil,
		func(o *Options) { o.AllowAnonymous = false })

	cases := []struct {
		name string
		auth string
	}{
		{name: "缺 token（无 Authorization）", auth: ""},
		{name: "空 token（Bearer 后为空）", auth: "Bearer "},
		{name: "只有 Bearer 前缀没有值", auth: "Bearer"},
		{name: "错 token", auth: "Bearer wrong-key"},
		{name: "非 Bearer 形态", auth: "Basic dXNlcjpwYXNz"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req, err := http.NewRequest(http.MethodGet, e.http.URL+"/v1/models", nil)
			if err != nil {
				t.Fatalf("构造请求失败: %v", err)
			}
			if tc.auth != "" {
				req.Header.Set("Authorization", tc.auth)
			}
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				t.Fatalf("请求失败: %v", err)
			}
			defer resp.Body.Close()
			if resp.StatusCode != http.StatusUnauthorized {
				t.Fatalf("GET /v1/models 带 %q = %d，期望 401", tc.auth, resp.StatusCode)
			}
			typ, code, _ := errorFields(t, readBody(t, resp))
			if typ != "auth" || code != "unauthorized" {
				t.Errorf("error = %q/%q，期望 auth/unauthorized", typ, code)
			}
		})
	}

	// 数据面（会打上游的那条）同样必须 401 —— 鉴权闸在入口，⛔ 不允许
	// 「先打上游再判断」。e.up 未设置任何响应即可证明：真打到假上游会 500/空。
	resp := e.postJSON("/v1/responses", chatHelloBody, nil)
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("POST /v1/responses 无 key = %d，期望 401", resp.StatusCode)
	}
}

// TestCorrectCallerKeyStillWorks 是反向锁：登记了 callers 时正确 key 必须放行，
// ⛔ 不能为了堵漏洞把所有请求一起拒掉。
func TestCorrectCallerKeyStillWorks(t *testing.T) {
	e := newEnv(t, func(base string) []epSpec { return []epSpec{primaryEP(base)} }, nil, nil,
		map[string]any{
			"callers": []map[string]any{callersWire("ngas", "ck-ngas", time.Now().Add(24*time.Hour),
				[]string{"gpt-4o-mini"}, []string{"primary"}, 0, nil)},
		})

	get := func(auth string) *http.Response {
		req, err := http.NewRequest(http.MethodGet, e.http.URL+"/v1/models", nil)
		if err != nil {
			t.Fatalf("构造请求失败: %v", err)
		}
		if auth != "" {
			req.Header.Set("Authorization", auth)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("请求失败: %v", err)
		}
		return resp
	}

	resp := get("Bearer ck-ngas")
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("正确 key = %d，期望 200", resp.StatusCode)
	}
	body := readBody(t, resp)
	data, _ := body["data"].([]any)
	if len(data) != 1 {
		t.Fatalf("models 条数 = %d，期望 1（gpt-4o-mini）", len(data))
	}

	resp2 := get("Bearer wrong-key")
	defer resp2.Body.Close()
	if resp2.StatusCode != http.StatusUnauthorized {
		t.Fatalf("错 key = %d，期望 401", resp2.StatusCode)
	}
}

// TestExplicitAllowAnonymousKeepsLocalMode 是开放模式的显式性锁：只有
// Options.AllowAnonymous=true（对应 --allow-open）才允许无 key 直通。
func TestExplicitAllowAnonymousKeepsLocalMode(t *testing.T) {
	e := newEnv(t, func(base string) []epSpec { return []epSpec{primaryEP(base)} }, nil,
		func(o *Options) { o.AllowAnonymous = true })
	resp := e.get("/v1/models")
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("显式开放模式下无 key = %d，期望 200", resp.StatusCode)
	}
}

// TestAllowAnonymousDoesNotBypassCallers 是「开放开关不绕身份」的反向锁：
// 同时给了 --allow-open 与 callers 登记时，鉴权仍然生效 —— 否则一个残留旗标
// 就能让已登记的身份形同虚设。
func TestAllowAnonymousDoesNotBypassCallers(t *testing.T) {
	e := newEnv(t, func(base string) []epSpec { return []epSpec{primaryEP(base)} }, nil,
		func(o *Options) { o.AllowAnonymous = true },
		map[string]any{
			"callers": []map[string]any{callersWire("ngas", "ck-ngas", time.Now().Add(24*time.Hour),
				[]string{"gpt-4o-mini"}, []string{"primary"}, 0, nil)},
		})

	get := func(auth string) *http.Response {
		req, err := http.NewRequest(http.MethodGet, e.http.URL+"/v1/models", nil)
		if err != nil {
			t.Fatalf("构造请求失败: %v", err)
		}
		if auth != "" {
			req.Header.Set("Authorization", auth)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("请求失败: %v", err)
		}
		return resp
	}

	resp := get("")
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("登记了 callers 时无 key = %d，期望 401（--allow-open 不得绕过）", resp.StatusCode)
	}
	resp2 := get("Bearer ck-ngas")
	defer resp2.Body.Close()
	if resp2.StatusCode != http.StatusOK {
		t.Fatalf("正确 key = %d，期望 200", resp2.StatusCode)
	}
}
