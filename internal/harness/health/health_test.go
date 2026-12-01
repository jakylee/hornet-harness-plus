package health

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestLivenessStaysUpWhileDraining(t *testing.T) {
	s := New("0.1.0", "cl-test", "fp")
	s.SetReady(true)
	h := Handler(s)

	if code := get(t, h, "/readyz"); code != http.StatusOK {
		t.Fatalf("就绪后 /readyz 应 200，实得 %d", code)
	}
	s.BeginDrain()
	// 分层的关键：排空时 readiness 立刻退出服务，liveness 仍然是活的。
	if code := get(t, h, "/readyz"); code != http.StatusServiceUnavailable {
		t.Fatalf("排空期 /readyz 应 503，实得 %d", code)
	}
	if code := get(t, h, "/healthz"); code != http.StatusOK {
		t.Fatalf("排空期 /healthz 必须仍 200（否则会被判卡死并重启），实得 %d", code)
	}
}

func TestReadyZBeforeReady(t *testing.T) {
	s := New("0.1.0", "cl-test", "fp")
	if code := get(t, Handler(s), "/readyz"); code != http.StatusServiceUnavailable {
		t.Fatalf("未就绪时 /readyz 应 503，实得 %d", code)
	}
	if code := get(t, Handler(s), "/healthz"); code != http.StatusOK {
		t.Fatalf("未就绪时 /healthz 仍应 200（活着的进程不一定能接活），实得 %d", code)
	}
}

func TestStatusIsReadOnly(t *testing.T) {
	s := New("0.1.0", "cl-test", "fp")
	s.SetReady(true)
	sessions, turns := 3, int64(7)
	s.SetCounters(func() int { return sessions }, func() int64 { return turns })
	h := Handler(s)

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/status", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("/status 应 200，实得 %d", rec.Code)
	}
	var snap Snapshot
	if err := json.Unmarshal(rec.Body.Bytes(), &snap); err != nil {
		t.Fatalf("/status 不是合法 JSON: %v", err)
	}
	if snap.ClosureID != "cl-test" || !snap.Ready || snap.Draining {
		t.Fatalf("快照内容不对: %+v", snap)
	}
	if snap.Sessions == nil || *snap.Sessions != 3 || snap.Turns == nil || *snap.Turns != 7 {
		t.Fatalf("计数器未进快照: %+v", snap)
	}

	// 只读面：写方法必须 405（而不是 404——路径是存在的，只是不能这么用）。
	for _, m := range []string{http.MethodPost, http.MethodPut, http.MethodDelete} {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(m, "/status", strings.NewReader("{}")))
		if rec.Code != http.StatusMethodNotAllowed {
			t.Fatalf("%s /status 应 405，实得 %d", m, rec.Code)
		}
		if allow := rec.Header().Get("Allow"); !strings.Contains(allow, "GET") {
			t.Fatalf("405 应带 Allow: GET，实得 %q", allow)
		}
	}
}

func TestIsLoopback(t *testing.T) {
	yes := []string{"127.0.0.1:8080", "[::1]:8080", "localhost:9"}
	no := []string{":8080", "0.0.0.0:8080", "192.168.1.10:8080", "example.com:80", "127.0.0.1"}
	for _, a := range yes {
		if !IsLoopback(a) {
			t.Fatalf("%q 应判回环", a)
		}
	}
	for _, a := range no {
		// `:8080` 是最要紧的一条：空 host 等于绑全部网卡。
		if IsLoopback(a) {
			t.Fatalf("%q 不应判回环", a)
		}
	}
}

func TestServeRefusesNonLoopback(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := Serve(ctx, "0.0.0.0:0", New("0.1.0", "cl", "fp")); err == nil {
		t.Fatal("非回环地址必须拒绝启动管理面")
	}
}

func TestServeServesAndStops(t *testing.T) {
	s := New("0.1.0", "cl-test", "fp")
	s.SetReady(true)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	// 端口 0：让内核挑一个空闲端口，避免门禁与其它用例抢固定端口。
	go func() { done <- Serve(ctx, "127.0.0.1:0", s) }()
	time.Sleep(80 * time.Millisecond)
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Serve 正常停止不应报错: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Serve 未在期限内停止")
	}
}

func get(t *testing.T, h http.Handler, path string) int {
	t.Helper()
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
	return rec.Code
}
