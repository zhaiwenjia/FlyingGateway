// 日期: 2026-12-02 21:42:00.000
// 作者: Zhai Wenjia
package server

import "testing"

// TestValidateAuthPosture 钉住 R15：非环回 + 空 callers 必须拒绝启动。
//
// 判据分三档：
//  1. 环回 / 已登记 callers / 显式 allowOpen ⇒ 放行；
//  2. 非环回 + 空 callers ⇒ 拒绝（含 ":8080" 这种空 host 的全接口写法）；
//  3. 主机名不解析（DNS 漂移不可复现）⇒ 按非环回拒绝。
func TestValidateAuthPosture(t *testing.T) {
	cases := []struct {
		name    string
		addr    string
		callers int
		allow   bool
		wantErr bool
	}{
		{name: "环回无调用方放行", addr: "127.0.0.1:8080", callers: 0, wantErr: false},
		{name: "IPv6 环回放行", addr: "[::1]:8080", callers: 0, wantErr: false},
		{name: "非环回但有调用方放行", addr: "0.0.0.0:8080", callers: 2, wantErr: false},
		{name: "非环回无调用方拒绝", addr: "0.0.0.0:8080", callers: 0, wantErr: true},
		{name: "指定网卡 IP 无调用方拒绝", addr: "192.168.1.10:8080", callers: 0, wantErr: true},
		{name: "空 host 视为全接口拒绝", addr: ":8080", callers: 0, wantErr: true},
		{name: "主机名拒绝（不可复现）", addr: "gateway.local:8080", callers: 0, wantErr: true},
		{name: "显式 allowOpen 放行", addr: "0.0.0.0:8080", callers: 0, allow: true, wantErr: false},
		{name: "非法地址报错", addr: "no-port", callers: 0, wantErr: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := ValidateAuthPosture(tc.addr, tc.callers, tc.allow)
			if tc.wantErr && err == nil {
				t.Fatalf("addr=%q callers=%d allow=%v 期望拒绝，实际放行", tc.addr, tc.callers, tc.allow)
			}
			if !tc.wantErr && err != nil {
				t.Fatalf("addr=%q callers=%d allow=%v 期望放行，实际报错：%v", tc.addr, tc.callers, tc.allow, err)
			}
		})
	}
}
