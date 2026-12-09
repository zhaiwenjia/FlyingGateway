// 日期: 2026-12-10 00:40:00.000
// 作者: Zhai Wenjia
package server

import "testing"

// TestValidateAuthPosture 钉住「没有调用方登记就不许起无鉴权网关」：
//
// 判据分三档：
//  1. 已登记 callers / 启用 virtual_keys / 显式 allowOpen ⇒ 放行；
//  2. 空 callers ⇒ **任何监听地址都拒绝**（含 127.0.0.1 / [::1] / ":8080" / 主机名）；
//  3. 这与 2026-12-10 前的差异是「环回不再豁免」——旧实现让真实部署（127.0.0.1:8899）
//     静默变成无鉴权代理，无 key / 错 key 的请求直接 200。
func TestValidateAuthPosture(t *testing.T) {
	cases := []struct {
		name    string
		addr    string
		callers int
		vk      bool
		allow   bool
		wantErr bool
	}{
		{name: "环回无调用方也拒绝", addr: "127.0.0.1:8080", wantErr: true},
		{name: "IPv6 环回无调用方也拒绝", addr: "[::1]:8080", wantErr: true},
		{name: "非环回无调用方拒绝", addr: "0.0.0.0:8080", wantErr: true},
		{name: "空 host 无调用方拒绝", addr: ":8080", wantErr: true},
		{name: "主机名无调用方拒绝", addr: "gateway.local:8080", wantErr: true},
		{name: "非环回但有调用方放行", addr: "0.0.0.0:8080", callers: 2},
		{name: "环回有调用方放行", addr: "127.0.0.1:8080", callers: 1},
		{name: "启用 virtual_keys 放行（无静态 callers）", addr: "127.0.0.1:8080", vk: true},
		{name: "显式 allowOpen 放行", addr: "0.0.0.0:8080", allow: true},
		{name: "显式 allowOpen + 环回放行", addr: "127.0.0.1:8080", allow: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := ValidateAuthPosture(tc.addr, tc.callers, tc.vk, tc.allow)
			if tc.wantErr && err == nil {
				t.Fatalf("addr=%q callers=%d vk=%v allow=%v 期望拒绝，实际放行", tc.addr, tc.callers, tc.vk, tc.allow)
			}
			if !tc.wantErr && err != nil {
				t.Fatalf("addr=%q callers=%d vk=%v allow=%v 期望放行，实际报错：%v", tc.addr, tc.callers, tc.vk, tc.allow, err)
			}
		})
	}
}
