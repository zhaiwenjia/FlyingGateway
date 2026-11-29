// 日期: 2026-11-29 23:58:40.711
// 作者: Zhai Wenjia

package server

import (
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"net"
	"os"
)

// ValidateDataAddr 校验数据面监听地址能否以当前 TLS 状态对外服务。
//
// 判据（SDD 20261129-secure-transport §3.1 「非环回必须 TLS」，与 MCP 规范同口径）：
//   - 环回（127.0.0.0/8、::1）⇒ 允许明文，本地开发不该被迫先生成证书；
//   - 其余（含 `0.0.0.0` / `::` / **空主机** / 私网 / 公网）⇒ 必须已启用 TLS。
//
// 【为什么空主机也要拦】Go 的监听地址 `":9090"` 等价于 `0.0.0.0:9090`（所有网卡），
// 但它**看起来**像「没写地址」，最容易在部署脚本里被当成安全默认值。
// 【为什么不拦公网 + TLS】公网暴露是显式选择；本函数只负责「明文不许出环回」，
// 不替使用者决定能不能公网服务（那是反代与防火墙的事）。
func ValidateDataAddr(addr string, tlsEnabled bool) error {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return fmt.Errorf("server: 数据面监听地址 %q 非法（须 host:port）: %w", addr, err)
	}
	if tlsEnabled {
		return nil
	}
	if host == "" {
		return fmt.Errorf(
			"server: 数据面监听地址 %q 绑全接口但未启用 TLS ⇒ 拒绝启动。"+
				"全接口明文意味着同网段任何设备可读到 prompt 与 API key。"+
				"请给 --tls-cert/--tls-key，或显式绑 127.0.0.1", addr)
	}
	ip := net.ParseIP(host)
	if ip == nil {
		// 主机名不解析判定（DNS 结果会漂移，不可复现）⇒ 当非环回处理。
		return fmt.Errorf(
			"server: 数据面监听地址 %q 用主机名且未启用 TLS ⇒ 拒绝启动"+
				"（请用 IP 字面量并把环回绑定写清，或启用 TLS）", addr)
	}
	if ip.IsLoopback() {
		return nil
	}
	return fmt.Errorf(
		"server: 数据面监听地址 %q 非环回且未启用 TLS ⇒ 拒绝启动。"+
			"请给 --tls-cert/--tls-key（可选 --tls-client-ca 启用双向认证）", addr)
}

// BuildTLSConfig 装配数据面 TLS 配置。
//
// 三条硬约束：
//  1. **最低 TLS 1.2**（1.0/1.1 已被主流浏览器与合规基线淘汰）；
//  2. 证书/私钥读不出来 ⇒ 返回错误（**绝不**回落到明文监听 —— 那是最坏的降级）；
//  3. 给了 clientCA ⇒ 强制 `RequireAndVerifyClientCert`（mTLS）：
//     只「请求」客户端证书（`RequestClientCert`）等于给了个不校验的装饰品。
//
// 【运行时身份 vs 用户身份】mTLS 证明的是「哪个进程在连」，用户身份仍靠
// Bearer/会话令牌（见 SDD §2.1 的 DeepInspect 结论）—— 两者叠加才完整，
// 所以这里不做 token 校验，只做传输层。
func BuildTLSConfig(certFile, keyFile, clientCAFile string) (*tls.Config, error) {
	cert, err := tls.LoadX509KeyPair(certFile, keyFile)
	if err != nil {
		return nil, fmt.Errorf("server: 加载 TLS 证书失败（%s / %s）: %w", certFile, keyFile, err)
	}
	cfg := &tls.Config{
		Certificates: []tls.Certificate{cert},
		MinVersion:   tls.VersionTLS12,
	}
	if clientCAFile == "" {
		return cfg, nil
	}
	pemBytes, err := os.ReadFile(clientCAFile)
	if err != nil {
		return nil, fmt.Errorf("server: 读取客户端 CA 失败（%s）: %w", clientCAFile, err)
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(pemBytes) {
		// 【为什么不静默忽略】AppendCertsFromPEM 返回 false 时池子为空，
		// 若继续起服务，RequireAndVerifyClientCert 会让**所有**连接握手失败，
		// 现象是「客户端连不上但服务端日志只说不信任证书」—— 极难定位。
		return nil, fmt.Errorf("server: 客户端 CA 文件里没有有效证书（%s）", clientCAFile)
	}
	cfg.ClientCAs = pool
	cfg.ClientAuth = tls.RequireAndVerifyClientCert
	return cfg, nil
}
