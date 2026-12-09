// 日期: 2026-12-09 23:52:10.304
// 作者: Zhai Wenjia

package core_test

import (
	"math"
	"testing"

	"github.com/zhaiwenjia/FlyingGateway/internal/core"
)

// TestYuan6String 钉住"金额一律以元、小数点后 6 位"的对外形态
// （2026-12-09 口径：整条链路不再有旧的高精度整数单位）。
//
// 断言有效性：若 String 退回旧的 FormatFloat(v/1e6, 'f', -1) 写法，
// 1.200000 会变成 "1.2"、0 会变成 "0" ⇒ 本表前两行就会红。
func TestYuan6String(t *testing.T) {
	cases := map[core.Yuan6]string{
		0:             "0.000000",
		1:             "0.000001",
		1200000:       "1.200000",
		1234567:       "1.234567",
		999999999:     "999.999999",
		-500000:       "-0.500000",
		-1:            "-0.000001",
		math.MinInt64: "-9223372036854.775808",
	}
	for in, want := range cases {
		got := in.String()
		t.Logf("Yuan6(%d).String() = %q（期望 %q）", int64(in), got, want)
		if got != want {
			t.Fatalf("Yuan6(%d).String() = %q，期望 %q", int64(in), got, want)
		}
	}
}

// TestYuan6FromFloatRoundTrip 钉住"入口只做一次四舍五入"：
// 1.234567 元必须是 1234567 个定点单位，不能因为浮点误差少 1。
func TestYuan6FromFloatRoundTrip(t *testing.T) {
	if got := core.Yuan6FromFloat(1.234567); got != 1234567 {
		t.Fatalf("Yuan6FromFloat(1.234567) = %d，期望 1234567", int64(got))
	}
	if got := core.Yuan6FromFloat(0.1 + 0.2); got != 300000 {
		t.Fatalf("0.1+0.2 = %d，期望 300000（入口舍入一次后不再漂移）", int64(got))
	}
	if got := core.Yuan6(1234567).Yuan(); got != 1.234567 {
		t.Fatalf("Yuan() = %v，期望 1.234567", got)
	}
}
