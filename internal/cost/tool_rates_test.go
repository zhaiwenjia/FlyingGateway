// 日期: 2026-12-27 16:52:00.000
// 作者: Zhai Wenjia

package cost

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func writeRatesJSON(t *testing.T, raw string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "rates.json")
	if err := os.WriteFile(path, []byte(raw), 0o600); err != nil {
		t.Fatalf("写临时费率表失败: %v", err)
	}
	return path
}

func toolRateRow(tool, provider, unit string, price float64, currency, source, snapshot string) string {
	return `{"tool":"` + tool + `","provider":"` + provider + `","unit":"` + unit + `","price_cny_per_1000":` +
		jsonNum(price) + `,"currency":"` + currency + `","price_source":"` + source + `","snapshot_date":"` + snapshot + `"}`
}

func jsonNum(v float64) string {
	// 测试里只用 5 / 0 / -1 这类值；手写避免 fmt 误差。
	switch v {
	case 5:
		return "5"
	case 0:
		return "0"
	case -1:
		return "-1"
	case 10:
		return "10"
	default:
		return "5"
	}
}

func ratesWithTools(toolsJSON string) string {
	return `{"usd_to_cny":7,"snapshot_date":"2026-12-27","rates":[],"tools":[` + toolsJSON + `]}`
}

func TestLoadToolRates(t *testing.T) {
	raw := ratesWithTools(
		toolRateRow("search", "deepseek", "per_1000_success_requests", 5, "CNY", "OfficialCNY", "2026-12-27") + "," +
			toolRateRow("fetch", "deepseek", "per_1000_success_requests", 5, "CNY", "OfficialCNY", "2026-12-27"))
	rs, err := LoadRates(writeRatesJSON(t, raw))
	if err != nil {
		t.Fatalf("合法 tools 费率加载失败: %v", err)
	}
	sr := rs.LookupTool("deepseek", "search")
	if sr == nil {
		t.Fatal("缺 deepseek/search 工具费率")
	}
	if got := sr.PerSuccessYuan6(); got.String() != "0.005000" {
		t.Fatalf("PerSuccessYuan6 = %s, 期望 0.005000", got.String())
	}
	if sr.SnapshotDate != "2026-12-27" || sr.PriceSource != PriceSourceOfficialCNY {
		t.Fatalf("search 工具费率字段不符: %+v", sr)
	}
	if rs.LookupTool("deepseek", "other") != nil {
		t.Fatal("未知工具应返回 nil")
	}
	list := rs.ListTools()
	if len(list) != 2 || list[0].Tool != "fetch" || list[1].Tool != "search" {
		t.Fatalf("ListTools 应按 tool 升序，得到 %+v", list)
	}
}

func TestLoadToolRatesRejectsInvalid(t *testing.T) {
	ok := toolRateRow("search", "deepseek", "per_1000_success_requests", 5, "CNY", "OfficialCNY", "2026-12-27")
	cases := []struct {
		name string
		row  string
	}{
		{"缺 tool", strings.Replace(ok, `"tool":"search",`, "", 1)},
		{"缺 provider", strings.Replace(ok, `"provider":"deepseek",`, "", 1)},
		{"缺 unit", strings.Replace(ok, `"unit":"per_1000_success_requests",`, "", 1)},
		{"非法 unit", strings.Replace(ok, `"per_1000_success_requests"`, `"per_request"`, 1)},
		{"price=0", toolRateRow("search", "deepseek", "per_1000_success_requests", 0, "CNY", "OfficialCNY", "2026-12-27")},
		{"price<0", toolRateRow("search", "deepseek", "per_1000_success_requests", -1, "CNY", "OfficialCNY", "2026-12-27")},
		{"缺 currency", strings.Replace(ok, `"currency":"CNY",`, "", 1)},
		{"缺 price_source", strings.Replace(ok, `"price_source":"OfficialCNY",`, "", 1)},
		{"国内 Converted", toolRateRow("search", "deepseek", "per_1000_success_requests", 5, "CNY", "Converted", "2026-12-27")},
		{"缺 snapshot_date", strings.Replace(ok, `"snapshot_date":"2026-12-27"`, "", 1)},
		{"非法 snapshot_date", toolRateRow("search", "deepseek", "per_1000_success_requests", 5, "CNY", "OfficialCNY", "2026/12/27")},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := LoadRates(writeRatesJSON(t, ratesWithTools(tc.row))); err == nil {
				t.Fatalf("期望费率自检报错，实际 nil")
			}
		})
	}
	// 重复 (provider, tool) 拒绝
	dup := ratesWithTools(ok + "," + ok)
	if _, err := LoadRates(writeRatesJSON(t, dup)); err == nil {
		t.Fatal("重复 (provider,tool) 应报错")
	}
}

func TestRepoRatesHaveDeepSeekToolRates(t *testing.T) {
	rs := loadTestRates(t)
	for _, name := range []string{"search", "fetch"} {
		r := rs.LookupTool("deepseek", name)
		if r == nil {
			t.Fatalf("config/rates.json 缺 deepseek/%s 工具费率", name)
		}
		if got := r.PerSuccessYuan6().String(); got != "0.005000" {
			t.Fatalf("deepseek/%s 单次成功成本 = %s，期望 0.005000（5 元/千次）", name, got)
		}
	}
}
