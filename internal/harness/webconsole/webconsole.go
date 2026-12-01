// Package webconsole 是只读 Web 控制台（G-12b）。
//
// 四条判据按规划 §14.2 落：
//  1. **loopback**：只允许绑定回环（`127.0.0.1` / `::1`），其它地址构造即拒——控制台不是服务面；
//  2. **token**：每个请求都要带令牌（`Authorization: Bearer` 或 `?token=`），缺失/错误一律 401；
//  3. **Origin / CSRF**：带 `Origin` 头且与 `Host` 不同源即 403；有 `Bearer` 令牌的请求不依赖 Cookie，
//     因此不存在"浏览器自动带上凭证"的 CSRF 通道；
//  4. **写操作不存在**：控制台只有 GET/HEAD，其余方法一律 405——写只走管理面与 Client intent，
//     这里没有第二个写入口，所以也没有第二套权限。
//
// 为什么不做"半个写控制台"：写面一旦出现，就得重做审批、审计、幂等与回滚四件事；
// 只读台能把"看得到"这件事先交付，且不引入新的授权面。
package webconsole

import (
	"crypto/subtle"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"strings"
	"time"
)

// Options 是构造参数。
type Options struct {
	// Listen 必须是回环地址（如 `127.0.0.1:8787`）。
	Listen string
	// Token 是指令令牌；空即拒绝构造（没有令牌的控制台等于公开端点）。
	Token string
	// Status 返回要展示的管理面快照（由装配层注入，控制台不自己开连接）。
	Status func() Status
}

// Status 是控制台展示的最小快照。
type Status struct {
	Version  string `json:"version"`
	Sessions int    `json:"sessions"`
	Turns    int64  `json:"turns"`
	Ready    bool   `json:"ready"`
	Closure  string `json:"closure"`
}

// Console 是控制台 handler。
type Console struct {
	token  string
	status func() Status
	mux    *http.ServeMux
}

// ErrNotLoopback 表示监听地址不是回环。
type ErrNotLoopback struct{ Addr string }

func (e *ErrNotLoopback) Error() string {
	return "webconsole: 只允许回环地址，实得 " + e.Addr
}

// New 校验参数并构造控制台。
func New(opt Options) (*Console, error) {
	if strings.TrimSpace(opt.Token) == "" {
		return nil, fmt.Errorf("webconsole: 缺令牌")
	}
	host, _, err := net.SplitHostPort(opt.Listen)
	if err != nil {
		return nil, fmt.Errorf("webconsole: 监听地址不合法: %w", err)
	}
	ip := net.ParseIP(host)
	if ip == nil || !ip.IsLoopback() {
		return nil, &ErrNotLoopback{Addr: opt.Listen}
	}
	c := &Console{token: opt.Token, status: opt.Status, mux: http.NewServeMux()}
	c.mux.HandleFunc("/", c.handleIndex)
	c.mux.HandleFunc("/api/status", c.handleStatus)
	return c, nil
}

// Handler 返回可直接挂到 http.Server 的 handler。
func (c *Console) Handler() http.Handler { return c.mux }

func (c *Console) handleIndex(w http.ResponseWriter, r *http.Request) {
	if !c.guard(w, r) {
		return
	}
	st := c.snapshot()
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	fmt.Fprintf(w, `<!doctype html><html lang="zh"><head><meta charset="utf-8"><title>HornetHarness 控制台</title></head>
<body><h1>HornetHarness 控制台（只读）</h1>
<p>版本 %s ｜ 闭包 %s ｜ 就绪 %v</p>
<p>会话 %d ｜ 回合 %d</p>
<p>本页只读：写操作只经管理面与 Client intent。</p></body></html>`,
		html(st.Version), html(st.Closure), st.Ready, st.Sessions, st.Turns)
}

func (c *Console) handleStatus(w http.ResponseWriter, r *http.Request) {
	if !c.guard(w, r) {
		return
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	_ = json.NewEncoder(w).Encode(c.snapshot())
}

// guard 做方法、令牌与同源三项校验；返回 false 表示已经写过响应。
func (c *Console) guard(w http.ResponseWriter, r *http.Request) bool {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		// 没有写面：任何写方法都是 405，而不是"要更高权限"。
		w.Header().Set("Allow", "GET, HEAD")
		http.Error(w, "只读控制台：不支持写方法", http.StatusMethodNotAllowed)
		return false
	}
	if origin := r.Header.Get("Origin"); origin != "" && !sameOrigin(origin, r.Host) {
		http.Error(w, "跨源请求被拒", http.StatusForbidden)
		return false
	}
	if !c.tokenOK(r) {
		w.Header().Set("WWW-Authenticate", `Bearer realm="hornetharness-console"`)
		http.Error(w, "未授权", http.StatusUnauthorized)
		return false
	}
	return true
}

func (c *Console) tokenOK(r *http.Request) bool {
	got := ""
	if h := r.Header.Get("Authorization"); strings.HasPrefix(h, "Bearer ") {
		got = strings.TrimSpace(strings.TrimPrefix(h, "Bearer "))
	} else {
		got = r.URL.Query().Get("token")
	}
	if len(got) != len(c.token) {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(got), []byte(c.token)) == 1
}

func (c *Console) snapshot() Status {
	if c.status == nil {
		return Status{Ready: false}
	}
	return c.status()
}

// sameOrigin 比较 Origin 与 Host：控制台不跨源，非同源一律拒。
func sameOrigin(origin, host string) bool {
	o := strings.TrimSuffix(strings.TrimPrefix(origin, "http://"), "/")
	o = strings.TrimPrefix(o, "https://")
	return strings.EqualFold(o, host)
}

func html(s string) string {
	r := strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;", `"`, "&quot;")
	return r.Replace(s)
}

// Serve 在给定地址上起服务（阻塞）；仅供装配层与门禁使用。
func (c *Console) Serve(ln net.Listener) error {
	srv := &http.Server{Handler: c.Handler(), ReadHeaderTimeout: 5 * time.Second}
	return srv.Serve(ln)
}
