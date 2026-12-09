// 日期: 2026-12-03 06:52:00.000
// 作者: Zhai Wenjia

package server

import (
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/zhaiwenjia/FlyingGateway/internal/telemetry"
)

// TestDrainWaitsForInFlight R19：摘流量后不立刻砍请求；在途归零才算排空。
func TestDrainWaitsForInFlight(t *testing.T) {
	release := make(chan struct{})
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		<-release // 上游迟迟不返回 ⇒ 模拟长回答
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: [DONE]\n\n")
	}))
	defer up.Close()

	t.Setenv("TEST_KEY_MIMO", "sk-gw-mimo-0003")
	reg := writeRegistry(t, []epSpec{{
		name: "slow", base: up.URL, model: "m", upstreamModel: "mimo-v2.6-flash",
		provider: "xiaomi", credRef: "TEST_KEY_MIMO",
		ctxWindow: 128000, maxOut: 1024, priority: 0, timeoutS: 30,
	}}, nil)
	srv, err := New(Options{
		Registry:            reg,
		Tracer:              telemetry.NewTracer(&telemetry.InMemoryExporter{}),
		Metrics:             telemetry.NewMetrics(),
		AllowLoopbackEgress: true,
		// 测试脚手架显式开放模式（2026-12-10 起生产默认强制鉴权）。
		AllowAnonymous: true,
		Logger:         slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	if err != nil {
		t.Fatalf("server.New 失败: %v", err)
	}
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	done := make(chan struct{})
	go func() {
		req, _ := http.NewRequest(http.MethodPost, ts.URL+"/v1/responses",
			strings.NewReader(`{"model":"m","messages":[{"role":"user","content":"hi"}],"max_tokens":8}`))
		req.Header.Set("Authorization", "Bearer sk-gw-mimo-0003")
		resp, err := http.DefaultClient.Do(req)
		if err == nil {
			_, _ = io.Copy(io.Discard, resp.Body)
			_ = resp.Body.Close()
		}
		close(done)
	}()

	deadline := time.Now().Add(2 * time.Second)
	for srv.InFlight() == 0 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if srv.InFlight() == 0 {
		t.Fatal("请求没有进入服务端（InFlight 仍为 0）")
	}

	srv.BeginDrain()
	if srv.InFlight() == 0 {
		t.Error("BeginDrain 不应清空在途计数（它只摘流量）")
	}
	rr := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rr, httptest.NewRequest(http.MethodGet, "/health/readiness", nil))
	if rr.Code != http.StatusServiceUnavailable {
		t.Errorf("readiness = %d，期望 503（已摘流量）", rr.Code)
	}

	close(release) // 放行在途请求
	<-done
	for srv.InFlight() != 0 && time.Now().Before(deadline.Add(2*time.Second)) {
		time.Sleep(10 * time.Millisecond)
	}
	if n := srv.InFlight(); n != 0 {
		t.Errorf("在途请求结束后 InFlight = %d，期望 0", n)
	}
}
