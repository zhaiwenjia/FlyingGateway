// 日期: 2026-12-03 06:58:00.000
// 作者: Zhai Wenjia

package server

import (
	"net/http"
	"testing"
)

// TestNewHTTPServerTimeouts R19：ReadHeaderTimeout / IdleTimeout 必须非零；
// WriteTimeout 必须为零（SSE 长回答会被它掐断）。
func TestNewHTTPServerTimeouts(t *testing.T) {
	s := NewHTTPServer(":0", http.NewServeMux(), nil)
	if s.ReadHeaderTimeout <= 0 {
		t.Errorf("ReadHeaderTimeout = %v，必须 > 0（slowloris 防护）", s.ReadHeaderTimeout)
	}
	if s.IdleTimeout <= 0 {
		t.Errorf("IdleTimeout = %v，必须 > 0（keep-alive 回收）", s.IdleTimeout)
	}
	if s.WriteTimeout != 0 {
		t.Errorf("WriteTimeout = %v，必须为 0（SSE 长回答）", s.WriteTimeout)
	}
}
