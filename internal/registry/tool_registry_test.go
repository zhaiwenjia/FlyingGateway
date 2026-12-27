// 日期: 2026-12-27 16:50:00.000
// 作者: Zhai Wenjia

package registry

import (
	"strings"
	"testing"
)

// toolConfig 在最小合法配置上追加 tools / callers 顶层节（测试输入是配置文本，非 mock 数据）。
func toolConfig(tools, callers string) string {
	base := strings.TrimRight(validOne, "\n")
	base = strings.TrimSuffix(base, "}")
	var parts []string
	if tools != "" {
		parts = append(parts, `"tools":`+tools)
	}
	if callers != "" {
		parts = append(parts, `"callers":`+callers)
	}
	if len(parts) == 0 {
		return validOne
	}
	return base + ",\n" + strings.Join(parts, ",\n") + "\n}"
}

const validTools = `[
  {
    "name": "search",
    "base_url": "https://api.deepseek.com/v1",
    "provider_name": "deepseek",
    "credential_ref": "DEEPSEEK_API_KEY",
    "timeout_s": 30
  },
  {
    "name": "fetch",
    "base_url": "https://api.deepseek.com/v1",
    "provider_name": "deepseek",
    "credential_ref": "DEEPSEEK_API_KEY",
    "timeout_s": 60
  }
]`

func TestLoadToolsConfig(t *testing.T) {
	r, err := Load(writeConfig(t, toolConfig(validTools, "")))
	if err != nil {
		t.Fatalf("合法 tools 配置加载失败: %v", err)
	}
	search, err := r.LookupTool("search")
	if err != nil {
		t.Fatalf("LookupTool(search) 失败: %v", err)
	}
	if search.BaseURL != "https://api.deepseek.com/v1" || search.TimeoutS != 30 || search.ProviderName != "deepseek" {
		t.Fatalf("search 工具字段不符: %+v", search)
	}
	if _, err := r.LookupTool("fetch"); err != nil {
		t.Fatalf("LookupTool(fetch) 失败: %v", err)
	}
	if _, err := r.LookupTool("other"); err == nil {
		t.Fatal("未登记工具应报错")
	}
	list := r.ListTools()
	if len(list) != 2 || list[0].Name != "fetch" || list[1].Name != "search" {
		t.Fatalf("ListTools 应确定性按 name 升序，得到 %+v", list)
	}
}

func TestLoadToolsRejectsInvalidConfig(t *testing.T) {
	baseTool := `{"name":"search","base_url":"https://api.deepseek.com/v1","provider_name":"deepseek","credential_ref":"DEEPSEEK_API_KEY","timeout_s":30}`
	cases := []struct {
		name  string
		tools string
	}{
		{"未知字段", `[{"name":"search","base_url":"https://api.deepseek.com/v1","provider_name":"deepseek","credential_ref":"DEEPSEEK_API_KEY","timeout_s":30,"bogus":1}]`},
		{"非法 name", `[{"name":"other","base_url":"https://api.deepseek.com/v1","provider_name":"deepseek","credential_ref":"DEEPSEEK_API_KEY","timeout_s":30}]`},
		{"重复 name", `[` + baseTool + `,` + baseTool + `]`},
		{"缺 base_url", `[{"name":"search","provider_name":"deepseek","credential_ref":"DEEPSEEK_API_KEY","timeout_s":30}]`},
		{"缺 provider_name", `[{"name":"search","base_url":"https://api.deepseek.com/v1","credential_ref":"DEEPSEEK_API_KEY","timeout_s":30}]`},
		{"缺 credential_ref", `[{"name":"search","base_url":"https://api.deepseek.com/v1","provider_name":"deepseek","timeout_s":30}]`},
		{"缺 timeout_s", `[{"name":"search","base_url":"https://api.deepseek.com/v1","provider_name":"deepseek","credential_ref":"DEEPSEEK_API_KEY"}]`},
		{"sk- 明文", `[{"name":"search","base_url":"https://api.deepseek.com/v1","provider_name":"deepseek","credential_ref":"sk-abc","timeout_s":30}]`},
		{"timeout_s<=0", `[{"name":"search","base_url":"https://api.deepseek.com/v1","provider_name":"deepseek","credential_ref":"DEEPSEEK_API_KEY","timeout_s":0}]`},
		{"concurrency_limit<0", `[{"name":"search","base_url":"https://api.deepseek.com/v1","provider_name":"deepseek","credential_ref":"DEEPSEEK_API_KEY","timeout_s":30,"concurrency_limit":-1}]`},
		{"rate_limit 全零", `[{"name":"search","base_url":"https://api.deepseek.com/v1","provider_name":"deepseek","credential_ref":"DEEPSEEK_API_KEY","timeout_s":30,"rate_limit":{"tpm":0,"rpm":0,"burst_s":0}}]`},
		{"rate_limit 无 rpm", `[{"name":"search","base_url":"https://api.deepseek.com/v1","provider_name":"deepseek","credential_ref":"DEEPSEEK_API_KEY","timeout_s":30,"rate_limit":{"tpm":100,"rpm":0,"burst_s":5}}]`},
		{"limits_group 不一致", `[
			{"name":"search","base_url":"https://api.deepseek.com/v1","provider_name":"deepseek","credential_ref":"DEEPSEEK_API_KEY","timeout_s":30,"limits_group":"g","concurrency_limit":1},
			{"name":"fetch","base_url":"https://api.deepseek.com/v1","provider_name":"deepseek","credential_ref":"DEEPSEEK_API_KEY","timeout_s":60,"limits_group":"g","concurrency_limit":2}
		]`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := Load(writeConfig(t, toolConfig(tc.tools, ""))); err == nil {
				t.Fatalf("期望启动报错，实际 nil")
			}
		})
	}
}

func TestCallerScopeToolsValidation(t *testing.T) {
	caller := func(tools string) string {
		return `[{"name":"ngas","keys":[{"key_hash":"` + strings.Repeat("a", 64) + `","expires_at":"2030-01-01T00:00:00Z"}],"scope":{"models":["gpt-4o-mini"],"endpoints":["primary"],"tools":` + tools + `}}]`
	}
	if _, err := Load(writeConfig(t, toolConfig(validTools, caller(`["search","fetch"]`)))); err != nil {
		t.Fatalf("合法 scope.tools 应加载成功: %v", err)
	}
	// 空 tools 不报错（运行时默认拒绝由 server 负责）。
	if _, err := Load(writeConfig(t, toolConfig(validTools, caller(`[]`)))); err != nil {
		t.Fatalf("空 scope.tools 应允许加载: %v", err)
	}
	if _, err := Load(writeConfig(t, toolConfig(validTools, caller(`["search","other"]`)))); err == nil {
		t.Fatal("scope.tools 引用未登记工具应报错")
	}
	// 不登记 tools 节时引用 tools 同样应报错。
	if _, err := Load(writeConfig(t, toolConfig("", caller(`["search"]`)))); err == nil {
		t.Fatal("无 tools 节时 scope.tools 引用应报错")
	}
}
