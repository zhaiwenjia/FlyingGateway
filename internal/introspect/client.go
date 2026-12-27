// 日期: 2026-12-05 15:20:00.000
// 作者: Zhai Wenjia

// Package introspect 是 FG 侧对 NGAS 虚拟 key 的验证客户端（REQ-20261205-008）。
//
// ⚠️ 两家独立：FG **不访问** NGAS 的数据库，只调它的内网端点
//
//	POST /internal/virtual-keys/introspect
//	Authorization: Bearer <FG_INTROSPECT_TOKEN>
//	{"token": "ngk_..."}
//
// 响应语义（RFC 7662 形态）：
//   - 200 {"active":true,...}  ⇒ 有效，带 user_id / tenant_id / scope / expires_at；
//   - 200 {"active":false}     ⇒ 不存在/吊销/过期（**不是错误**）；
//   - 401                      ⇒ 服务令牌错（配置问题，不重试）；
//   - 5xx/超时                 ⇒ 依赖不可用，由调用方按 fail_mode 处理。
package introspect

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"time"
)

// ErrUnauthorized 表示 NGAS 拒绝了 FG 的服务令牌（配置问题，不重试）。
var ErrUnauthorized = errors.New("introspect: service token rejected")

// Scope 是 key 的权限占位（models 为空 = 不限制；tools 可选，空 = FG 默认拒绝工具）。
type Scope struct {
	Models []string `json:"models"`
	Tools  []string `json:"tools"`
}

// Result 是一次验证的结论。
type Result struct {
	Active    bool
	UserID    string
	TenantID  string
	Scope     Scope
	ExpiresAt time.Time
}

// Client 调 NGAS 的 introspection 端点。
type Client struct {
	URL   string
	Token string
	HTTP  *http.Client
}

// New 构造客户端；timeout <= 0 时用 300ms（SDD 契约）。
func New(url, token string, timeout time.Duration) *Client {
	if timeout <= 0 {
		timeout = 300 * time.Millisecond
	}
	return &Client{
		URL:   url,
		Token: token,
		HTTP:  &http.Client{Timeout: timeout},
	}
}

type wireResult struct {
	Active    bool   `json:"active"`
	UserID    string `json:"user_id"`
	TenantID  string `json:"tenant_id"`
	Scope     Scope  `json:"scope"`
	ExpiresAt string `json:"expires_at"`
}

// Lookup 询问 NGAS：这把 key 现在有效吗？
func (c *Client) Lookup(ctx context.Context, key string) (Result, error) {
	payload, err := json.Marshal(map[string]string{"token": key})
	if err != nil {
		return Result{}, fmt.Errorf("introspect: 序列化请求失败: %w", err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.URL, bytes.NewReader(payload))
	if err != nil {
		return Result{}, fmt.Errorf("introspect: 构造请求失败: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+c.Token)

	resp, err := c.HTTP.Do(req)
	if err != nil {
		return Result{}, fmt.Errorf("introspect: 请求失败: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))

	if resp.StatusCode == http.StatusUnauthorized {
		return Result{}, ErrUnauthorized
	}
	if resp.StatusCode != http.StatusOK {
		return Result{}, fmt.Errorf("introspect: 非 200: %d", resp.StatusCode)
	}
	var wire wireResult
	if err := json.Unmarshal(body, &wire); err != nil {
		return Result{}, fmt.Errorf("introspect: 解析响应失败: %w", err)
	}
	out := Result{Active: wire.Active, UserID: wire.UserID, TenantID: wire.TenantID, Scope: wire.Scope}
	if wire.ExpiresAt != "" {
		if ts, err := time.Parse(time.RFC3339, wire.ExpiresAt); err == nil {
			out.ExpiresAt = ts
		}
	}
	if out.Active && out.UserID == "" {
		return Result{}, errors.New("introspect: active=true 但缺 user_id")
	}
	return out, nil
}
