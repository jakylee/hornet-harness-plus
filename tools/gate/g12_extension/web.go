package main

import (
	"net/http"
	"net/http/httptest"
	"strings"

	"github.com/jakylee/hornet-harness-plus/internal/harness/webconsole"
)

// checkWebConsole 断言 G-12b：loopback、token、Origin/CSRF、无写操作。
//
// 用 httptest 直接打 handler：控制台的判据都在 HTTP 语义上，起真端口不会多证明什么，
// 但会把"端口占用"这种环境问题混进判据里。
func checkWebConsole() {
	t := &testingT{name: "G-12b Web 控制台"}

	// 1. loopback：非回环监听必须拒绝构造。
	for _, addr := range []string{"0.0.0.0:8080", "10.0.0.2:8080"} {
		if _, err := webconsole.New(webconsole.Options{Listen: addr, Token: "tok"}); err == nil {
			t.fail("非回环监听未被拒：" + addr)
		}
	}
	c, err := webconsole.New(webconsole.Options{
		Listen: "127.0.0.1:0", Token: "tok",
		Status: func() webconsole.Status {
			return webconsole.Status{Version: "gate", Sessions: 1, Turns: 3, Ready: true, Closure: "cl-gate"}
		},
	})
	if err != nil {
		t.fail("回环监听被拒：" + err.Error())
	}
	h := c.Handler()

	// 2. token：缺失与错误都 401。
	if code := doReq(h, http.MethodGet, "/", "", ""); code != http.StatusUnauthorized {
		t.fail("缺令牌应 401，实得 " + itoa(code))
	}
	if code := doReq(h, http.MethodGet, "/api/status?token=bad", "", ""); code != http.StatusUnauthorized {
		t.fail("错令牌应 401，实得 " + itoa(code))
	}
	if code := doReq(h, http.MethodGet, "/api/status", "Bearer tok", ""); code != http.StatusOK {
		t.fail("正确令牌应 200，实得 " + itoa(code))
	}

	// 3. Origin / CSRF：跨源 403，同源放行。
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/api/status", nil)
	req.Host = "127.0.0.1:9900"
	req.Header.Set("Origin", "http://attacker.example")
	req.Header.Set("Authorization", "Bearer tok")
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.fail("跨源应 403，实得 " + itoa(rec.Code))
	}

	// 4. 无写操作：写方法一律 405，且响应里带 Allow。
	for _, m := range []string{http.MethodPost, http.MethodPut, http.MethodDelete} {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(m, "/api/status", nil)
		req.Header.Set("Authorization", "Bearer tok")
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusMethodNotAllowed {
			t.fail(m + " 应 405，实得 " + itoa(rec.Code))
		}
		if allow := rec.Header().Get("Allow"); !strings.Contains(allow, "GET") {
			t.fail(m + " 的 Allow 头缺 GET")
		}
	}
}

func doReq(h http.Handler, method, target, auth, origin string) int {
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(method, target, nil)
	if auth != "" {
		req.Header.Set("Authorization", auth)
	}
	if origin != "" {
		req.Header.Set("Origin", origin)
	}
	h.ServeHTTP(rec, req)
	return rec.Code
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	var b []byte
	for n > 0 {
		b = append([]byte{byte('0' + n%10)}, b...)
		n /= 10
	}
	return string(b)
}
