// 日期: 2026-12-03 06:56:00.000
// 作者: Zhai Wenjia

package server

import (
	"crypto/tls"
	"net/http"
	"time"
)

// 默认的服务端超时（R19）。⛔ 不设 WriteTimeout：SSE 长回答会被它当场掐断。
const (
	DefaultReadHeaderTimeout = 10 * time.Second
	DefaultIdleTimeout       = 120 * time.Second
)

// NewHTTPServer 造一个带超时的 http.Server（数据面/管理面共用）。
//
// 【为什么必须有 ReadHeaderTimeout】没有它，一个只发一半头的连接可以一直占着
// goroutine 与文件描述符（slowloris）—— 这是 net/http 文档点名的默认风险。
// 【为什么必须有 IdleTimeout】keep-alive 空闲连接不回收，连接数会随压测单调涨。
// 【为什么不设 WriteTimeout】本仓数据面是 SSE：WriteTimeout 是「从读请求头到写完响应」
// 的总预算，长回答必然超时 ⇒ 会把正常流式响应掐断（比没有超时更坏）。
func NewHTTPServer(addr string, handler http.Handler, tlsConfig *tls.Config) *http.Server {
	return &http.Server{
		Addr:              addr,
		Handler:           handler,
		TLSConfig:         tlsConfig,
		ReadHeaderTimeout: DefaultReadHeaderTimeout,
		IdleTimeout:       DefaultIdleTimeout,
	}
}
