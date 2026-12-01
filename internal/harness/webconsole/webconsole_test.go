package webconsole

import (
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func newConsole(t *testing.T) *Console {
	t.Helper()
	c, err := New(Options{
		Listen: "127.0.0.1:0", Token: "s3cret",
		Status: func() Status { return Status{Version: "0.4.0", Sessions: 2, Turns: 7, Ready: true, Closure: "cl-x"} },
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return c
}

func TestOnlyLoopbackAllowed(t *testing.T) {
	for _, addr := range []string{"0.0.0.0:8080", "192.168.1.5:8080", "example.com:8080"} {
		if _, err := New(Options{Listen: addr, Token: "t"}); err == nil {
			t.Fatalf("%s 不应被允许", addr)
		}
	}
	if _, err := New(Options{Listen: "127.0.0.1:1"}); err == nil {
		t.Fatalf("缺令牌必须拒绝构造")
	}
}

func TestTokenRequired(t *testing.T) {
	c := newConsole(t)
	for _, req := range []*http.Request{
		httptest.NewRequest(http.MethodGet, "/", nil),
		httptest.NewRequest(http.MethodGet, "/api/status?token=wrong", nil),
	} {
		w := httptest.NewRecorder()
		c.Handler().ServeHTTP(w, req)
		if w.Code != http.StatusUnauthorized {
			t.Fatalf("无/错令牌应 401，实得 %d", w.Code)
		}
	}
	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.Header.Set("Authorization", "Bearer s3cret")
	c.Handler().ServeHTTP(w, req)
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "只读") {
		t.Fatalf("合法令牌应 200，实得 %d %s", w.Code, w.Body.String())
	}
}

func TestCrossOriginRejected(t *testing.T) {
	c := newConsole(t)
	req := httptest.NewRequest(http.MethodGet, "/api/status", nil)
	req.Host = "127.0.0.1:8787"
	req.Header.Set("Origin", "http://evil.example")
	req.Header.Set("Authorization", "Bearer s3cret")
	w := httptest.NewRecorder()
	c.Handler().ServeHTTP(w, req)
	if w.Code != http.StatusForbidden {
		t.Fatalf("跨源应 403，实得 %d", w.Code)
	}

	req2 := httptest.NewRequest(http.MethodGet, "/api/status", nil)
	req2.Host = "127.0.0.1:8787"
	req2.Header.Set("Origin", "http://127.0.0.1:8787")
	req2.Header.Set("Authorization", "Bearer s3cret")
	w2 := httptest.NewRecorder()
	c.Handler().ServeHTTP(w2, req2)
	if w2.Code != http.StatusOK || !strings.Contains(w2.Body.String(), "\"turns\":7") {
		t.Fatalf("同源应 200 且带快照，实得 %d %s", w2.Code, w2.Body.String())
	}
}

func TestNoWriteSurface(t *testing.T) {
	c := newConsole(t)
	for _, m := range []string{http.MethodPost, http.MethodPut, http.MethodDelete, http.MethodPatch} {
		req := httptest.NewRequest(m, "/api/status", nil)
		req.Header.Set("Authorization", "Bearer s3cret")
		w := httptest.NewRecorder()
		c.Handler().ServeHTTP(w, req)
		if w.Code != http.StatusMethodNotAllowed {
			t.Fatalf("%s 应 405，实得 %d", m, w.Code)
		}
	}
}

func TestServeNeedsListener(t *testing.T) {
	c := newConsole(t)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Skip("本机不支持监听")
	}
	go func() { _ = c.Serve(ln) }()
	resp, err := http.Get("http://" + ln.Addr().String() + "/?token=s3cret")
	if err != nil {
		t.Fatalf("请求失败: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("应 200，实得 %d", resp.StatusCode)
	}
}
