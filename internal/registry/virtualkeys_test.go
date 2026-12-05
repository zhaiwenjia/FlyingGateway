// 日期: 2026-12-05 15:40:00.000
// 作者: Zhai Wenjia

package registry

import (
	"strings"
	"testing"
)

// 虚拟 key 配置的自检（REQ-20261205-008；SDD §2.3）。
//
// 三条底线：
//   - enabled=false 时完全忽略其余字段（旧配置零改动）；
//   - enabled=true 时 URL / token_env 必须给（否则运行期每个请求都 401）；
//   - duration / fail_mode 写错在**加载期**就红（不要拖到线上）。

func withVirtualKeys(t *testing.T, cfg string) string {
	t.Helper()
	raw := strings.Replace(validOne, `"strategy": "priority",`,
		`"strategy": "priority", "virtual_keys": `+cfg+`,`, 1)
	if raw == validOne {
		t.Fatal("validOne 里找不到 strategy 字段，测试夹具需更新")
	}
	return writeConfig(t, raw)
}

func TestVirtualKeysDisabledIgnoresRest(t *testing.T) {
	path := withVirtualKeys(t, `{"enabled": false, "introspect_url": "", "token_env": "X", "cache_ttl": "not-a-duration"}`)
	reg, err := Load(path)
	if err != nil {
		t.Fatalf("enabled=false 不应校验其余字段: %v", err)
	}
	if reg.VirtualKeys.Enabled {
		t.Fatal("Enabled 应为 false")
	}
}

func TestVirtualKeysEnabledRequiresURL(t *testing.T) {
	path := withVirtualKeys(t, `{"enabled": true, "token_env": "FG_INTROSPECT_TOKEN"}`)
	if _, err := Load(path); err == nil || !strings.Contains(err.Error(), "introspect_url") {
		t.Fatalf("err = %v, want introspect_url 报错", err)
	}
}

func TestVirtualKeysEnabledRequiresTokenEnv(t *testing.T) {
	path := withVirtualKeys(t, `{"enabled": true, "introspect_url": "http://127.0.0.1:8899/i"}`)
	if _, err := Load(path); err == nil || !strings.Contains(err.Error(), "token_env") {
		t.Fatalf("err = %v, want token_env 报错", err)
	}
}

func TestVirtualKeysRejectsBadDuration(t *testing.T) {
	path := withVirtualKeys(t, `{"enabled": true, "introspect_url": "http://x/i", "token_env": "T", "cache_ttl": "5"}`)
	if _, err := Load(path); err == nil || !strings.Contains(err.Error(), "cache_ttl") {
		t.Fatalf("err = %v, want cache_ttl 报错", err)
	}
}

func TestVirtualKeysRejectsBadFailMode(t *testing.T) {
	path := withVirtualKeys(t, `{"enabled": true, "introspect_url": "http://x/i", "token_env": "T", "fail_mode": "banana"}`)
	if _, err := Load(path); err == nil || !strings.Contains(err.Error(), "fail_mode") {
		t.Fatalf("err = %v, want fail_mode 报错", err)
	}
}

func TestVirtualKeysRejectsOpenFailMode(t *testing.T) {
	// 2026-12-05 老宅否决 open：NGAS 不可达时放行 = 任意 ngk_* 白嫖网关。
	path := withVirtualKeys(t, `{"enabled": true, "introspect_url": "http://x/i", "token_env": "T", "fail_mode": "open"}`)
	if _, err := Load(path); err == nil || !strings.Contains(err.Error(), "fail_mode") {
		t.Fatalf("err = %v, want fail_mode 报错（open 已禁用）", err)
	}
}

func TestVirtualKeysValidConfigLoads(t *testing.T) {
	path := withVirtualKeys(t, `{"enabled": true, "introspect_url": "http://127.0.0.1:8899/internal/virtual-keys/introspect", "token_env": "FG_INTROSPECT_TOKEN", "cache_ttl": "5s", "neg_cache_ttl": "30s", "timeout": "300ms", "fail_mode": "closed"}`)
	reg, err := Load(path)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if !reg.VirtualKeys.Enabled || reg.VirtualKeys.CacheTTL != "5s" {
		t.Fatalf("VirtualKeys = %+v", reg.VirtualKeys)
	}
}
