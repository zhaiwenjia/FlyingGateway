// 日期: 2026-11-30 06:22:41.808
// 作者: Zhai Wenjia

package server

import (
	"encoding/json"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/zhaiwenjia/FlyingGateway/internal/cost"
)

// 费率下发端点（`GET /v1/rates`）的自证。
//
// 为什么要有它：agent 侧要做「请求前预扣最坏情况」，而单价只有网关知道
// （费率表在网关进程里）。让 agent 自己维护一份 = 两份真相 ⇒ 迟早漂移。

func loadTestRates(t *testing.T) *cost.Rates {
	t.Helper()
	// 直接读仓内真实费率表：这是「同一份数据」的判据 —— 用假表就证明不了
	// 「端点与计价同源」。
	path := filepath.Join("..", "..", "config", "rates.json")
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("费率表不在预期位置: %v", err)
	}
	rs, err := cost.LoadRates(path)
	if err != nil {
		t.Fatalf("加载费率表失败: %v", err)
	}
	return rs
}

func TestRateItemMicrosConversion(t *testing.T) {
	rs := loadTestRates(t)
	rate := rs.Lookup("deepseek-flash")
	if rate == nil {
		t.Skip("真实费率表里没有 deepseek-flash（数据变动），本用例依赖该行")
	}
	item := rateItemOf(rate)
	// deepseek-flash: input 1.0 元/1M ⇒ 1_000_000 微元/1M tokens
	wantInput := int64(math.Round(rate.InputPriceCNY * 1e6))
	wantOutput := int64(math.Round(rate.OutputPriceCNY * 1e6))
	if item.InputMicrosPerMTok != wantInput {
		t.Fatalf("输入单价换算错：want %d got %d", wantInput, item.InputMicrosPerMTok)
	}
	if item.OutputMicrosPerMTok != wantOutput {
		t.Fatalf("输出单价换算错：want %d got %d", wantOutput, item.OutputMicrosPerMTok)
	}
	if item.Model != "deepseek-flash" {
		t.Fatalf("模型名应逐字保留，实得 %q", item.Model)
	}
}

func TestRateItemPeakAndCache(t *testing.T) {
	rate := &cost.ModelRate{
		Model:                "m",
		InputPriceCNY:        0.02,
		OutputPriceCNY:       4,
		CacheReadExplicitCNY: 0.01,
		CacheReadImplicitCNY: 0.005,
		PeakMultiplier:       2,
		ContextWindow:        1048576,
	}
	item := rateItemOf(rate)
	// 取两档里**较高**的一档：预扣要保守，低估会让余额被击穿。
	if item.CacheReadMicrosPerMTok != 10000 {
		t.Fatalf("缓存读单价应取较高档 10000，实得 %d", item.CacheReadMicrosPerMTok)
	}
	if item.PeakMultiplier != 2 {
		t.Fatalf("峰时倍率丢失：%v", item.PeakMultiplier)
	}
	if item.ContextWindow != 1048576 {
		t.Fatalf("窗口丢失：%+v", item)
	}
}

func TestHandleRates(t *testing.T) {
	rs := loadTestRates(t)
	s := &Server{}
	// 与生产同一处取数口：`curRates()` 读 `cfg.Load().rates`（原子快照）。
	s.cfg.Store(&gatewayCfg{rates: rs})

	rec := httptest.NewRecorder()
	s.handleRates(rec, httptest.NewRequest(http.MethodGet, "/v1/rates", nil))

	if rec.Code != http.StatusOK {
		t.Fatalf("状态码应为 200，实得 %d：%s", rec.Code, rec.Body.String())
	}
	var got struct {
		SnapshotDate string     `json:"snapshot_date"`
		Models       []rateItem `json:"models"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatalf("响应不是合法 JSON: %v", err)
	}
	if len(got.Models) != len(rs.List()) {
		t.Fatalf("模型数应与费率表一致：want %d got %d", len(rs.List()), len(got.Models))
	}
	if got.SnapshotDate == "" {
		t.Fatal("snapshot_date 不能为空（agent 用它判断费率是否过期）")
	}
	// 反向锁：每个模型的换算都必须是「元/1M × 1e6」
	for _, m := range got.Models {
		rate := rs.Lookup(m.Model)
		if rate == nil {
			t.Fatalf("下发了费率表里没有的模型: %s", m.Model)
		}
		if m.OutputMicrosPerMTok != int64(math.Round(rate.OutputPriceCNY*1e6)) {
			t.Fatalf("%s 输出单价换算不符", m.Model)
		}
	}
}

func TestHandleRatesNilTable(t *testing.T) {
	s := &Server{}
	rec := httptest.NewRecorder()
	s.handleRates(rec, httptest.NewRequest(http.MethodGet, "/v1/rates", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("费率表未加载时应回 200 + 空列表（不是 500），实得 %d", rec.Code)
	}
}
