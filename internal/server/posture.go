// 日期: 2026-12-02 21:40:00.000
// 作者: Zhai Wenjia
package server

import (
	"fmt"
	"net"
)

// ValidateAuthPosture 拒绝「非环回监听 + 空 callers」这种**无鉴权开放网关**。
//
// 【现象】`--listen 0.0.0.0:8080` 且 `config/gateway.json` 的 callers 为空时，
// 任何能连到该端口的进程都能直接烧上游额度：无 Bearer 校验、无 scope 闸、
// 无按调用方配额。TLS 只保护传输，不回答「你是谁」。
// 【根因】callers 为空 ⇒ 开放模式（向后兼容本地单机形态，见 caller.go 注释）；
// 该兼容语义在环回上是合理的，一旦绑到非环回就从「方便」变成「公开代理」。
// 【为什么这个修法】在启动处 fail-closed：要么登记 callers，要么显式 `--allow-open`
// 承认风险，要么绑回环回。三者都是可判定的，不需要猜部署意图。
// 【不修会怎样】默认 `:8080`（全接口）+ 空 callers 的部署会静默变成公网可用的
// 免费模型代理 —— 日志里只有「数据面启动」，没有任何异常迹象。
func ValidateAuthPosture(addr string, callerCount int, allowOpen bool) error {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return fmt.Errorf("server: 数据面监听地址 %q 非法（须 host:port）: %w", addr, err)
	}
	if callerCount > 0 {
		return nil
	}
	if allowOpen {
		return nil
	}
	// 空 host（如 ":8080"）等价于绑全接口 —— 必须按非环回处理。
	if host == "" {
		return fmt.Errorf(
			"server: 数据面监听地址 %q 绑全接口但 callers 为空 ⇒ 拒绝启动。"+
				"没有调用方登记就没有鉴权：任何能连到该端口的人都能烧上游额度。"+
				"请登记 callers、显式加 --allow-open 承认风险，或绑 127.0.0.1", addr)
	}
	ip := net.ParseIP(host)
	if ip == nil {
		// 主机名不解析判定（DNS 结果会漂移，不可复现）⇒ 当非环回处理。
		return fmt.Errorf(
			"server: 数据面监听地址 %q 用主机名且 callers 为空 ⇒ 拒绝启动"+
				"（请用 IP 字面量写清环回绑定，或登记 callers）", addr)
	}
	if ip.IsLoopback() {
		return nil
	}
	return fmt.Errorf(
		"server: 数据面监听地址 %q 非环回且 callers 为空 ⇒ 拒绝启动。"+
			"请登记 callers、显式加 --allow-open 承认风险，或绑 127.0.0.1", addr)
}
