// 日期: 2026-12-02 21:40:00.000
// 作者: Zhai Wenjia
package server

import (
	"fmt"
)

// ValidateAuthPosture 拒绝「没有调用方登记」的**无鉴权开放网关**。
//
// 【现象】`config/gateway.json` 不写 callers 节时，`GET /v1/models` 与
// `POST /v1/responses` 都接受**不带 Authorization** 的请求（2026-12-10 实测：
// 无 key / 错 key 均 200）。
// 【根因】callers 为空被当成「开放模式」（旧约定，见 caller.go 的 enabled()），
// 而配置文件漏写这一节是最常见的形态 ⇒ 默认值恰好是放行。R15 起初只在
// **非环回**监听时拒绝启动，于是绑 127.0.0.1 的真实部署一直静默开放。
// 【为什么这个修法】启动处 fail-closed，且**不再按监听地址豁免**：要么登记
// callers（或启用 virtual_keys 内省），要么显式 `--allow-open` 承认风险。
// 环回不再算理由 —— 本机任意进程同样能用网关自己的上游凭据烧额度。
// 【不修会怎样】只要端口可达，任何人都能无偿调用上游模型，日志里只有正常
// 请求行，审计看不出「这个人没有身份」。
func ValidateAuthPosture(addr string, callerCount int, virtualKeysEnabled bool, allowOpen bool) error {
	if allowOpen {
		return nil
	}
	if callerCount > 0 || virtualKeysEnabled {
		return nil
	}
	return fmt.Errorf(
		"server: 数据面监听地址 %q 未登记任何调用方（registry.callers 为空且 virtual_keys 未启用）⇒ 拒绝启动。"+
			"没有调用方登记就没有鉴权：任何能连到该端口的人都能烧上游额度。"+
			"请登记 callers、启用 virtual_keys，或显式加 --allow-open 承认风险", addr)
}
