// Package health 提供 Server 的 liveness / readiness 分层与只读 status 快照。
//
// 为什么必须分层（规划 §15 阶段 2 交付"liveness/readiness 分层"）：
// 两者回答的问题不同，混成一个端点的后果是**排空期被外部当成故障**——
//
//   - liveness（`/healthz`）：进程还活着、还能响应。排空期间它必须仍然是 200，
//     否则编排器会把"正在优雅退出"判成"卡死"，重启一个本来正在收尾的进程；
//   - readiness（`/readyz`）：现在能不能接新活。排空期间它必须变 503，负载均衡才会
//     停止往这里发新连接，而不是继续把连接打到一条准备关闭的链路上。
//
// 一句话：liveness 管"要不要杀我"，readiness 管"要不要给我发活"。杀掉一个正在排空的
// 进程会丢回合，继续发活会得到一批必然失败的连接——两者的正确处置完全相反。
//
// 只绑 loopback 的理由在装配层校验（`admin_listen` 必须是回环地址）：这是管理面，
// 不对外。
package health

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"sync"
	"time"
)

// State 是 Server 对外的健康快照，由装配层写入、由 HTTP 面读取。
type State struct {
	mu        sync.RWMutex
	ready     bool
	draining  bool
	version   string
	closureID string
	hubFP     string
	started   time.Time
	// turns 是只读计数器（账本条数）；nil 时快照里不出现该字段。
	turns func() int64
	// sessions 是在线会话数；nil 时快照里不出现。
	sessions func() int
}

// New 建一份健康状态。`version`/`closureID`/`hubFP` 只用于 status 快照。
func New(version, closureID, hubFP string) *State {
	return &State{version: version, closureID: closureID, hubFP: hubFP, started: time.Now()}
}

// SetReady 标记"可以接新活"。只有写链与认证面都装好之后才允许置真。
func (s *State) SetReady(v bool) {
	if s == nil {
		return
	}
	s.mu.Lock()
	s.ready = v
	s.mu.Unlock()
}

// BeginDrain 进入排空：readiness 立刻变 503，liveness 不受影响。
//
// 顺序不可反：先降 readiness 再停 listener，外面才不会在两者之间把连接打进来。
func (s *State) BeginDrain() {
	if s == nil {
		return
	}
	s.mu.Lock()
	s.draining = true
	s.ready = false
	s.mu.Unlock()
}

// SetCounters 注入只读计数器（可为 nil）。
func (s *State) SetCounters(sessions func() int, turns func() int64) {
	if s == nil {
		return
	}
	s.mu.Lock()
	s.sessions, s.turns = sessions, turns
	s.mu.Unlock()
}

// Snapshot 是 `/status` 的响应体（只读，字段名与 CLI `status` 的口径一致）。
type Snapshot struct {
	Version      string `json:"version"`
	ClosureID    string `json:"closure_id"`
	HubFP        string `json:"hub_fp"`
	Ready        bool   `json:"ready"`
	Draining     bool   `json:"draining"`
	UptimeSecond int64  `json:"uptime_seconds"`
	Sessions     *int   `json:"sessions,omitempty"`
	Turns        *int64 `json:"turns,omitempty"`
}

// Snapshot 取当前快照。
func (s *State) Snapshot() Snapshot {
	s.mu.RLock()
	snap := Snapshot{
		Version:      s.version,
		ClosureID:    s.closureID,
		HubFP:        s.hubFP,
		Ready:        s.ready,
		Draining:     s.draining,
		UptimeSecond: int64(time.Since(s.started).Seconds()),
	}
	sess, turns := s.sessions, s.turns
	s.mu.RUnlock()
	if sess != nil {
		n := sess()
		snap.Sessions = &n
	}
	if turns != nil {
		n := turns()
		snap.Turns = &n
	}
	return snap
}

// Handler 返回管理面的 HTTP 处理器：`/healthz`、`/readyz`、`/status`。
func Handler(s *State) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, r *http.Request) {
		if !allowRead(w, r) {
			return
		}
		// 排空期一律 200：进程是活的，只是不再接新活（那是 readiness 的事）。
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		w.WriteHeader(http.StatusOK)
		// best-effort: 对端可能已断开，状态码已定
		_, _ = w.Write([]byte("ok\n"))
	})
	mux.HandleFunc("/readyz", func(w http.ResponseWriter, r *http.Request) {
		if !allowRead(w, r) {
			return
		}
		snap := s.Snapshot()
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		switch {
		case snap.Draining:
			w.WriteHeader(http.StatusServiceUnavailable)
			// best-effort: 对端可能已断开，状态码已定
			_, _ = w.Write([]byte("draining\n"))
		case !snap.Ready:
			w.WriteHeader(http.StatusServiceUnavailable)
			// best-effort: 对端可能已断开，状态码已定
			_, _ = w.Write([]byte("not_ready\n"))
		default:
			w.WriteHeader(http.StatusOK)
			// best-effort: 对端可能已断开，状态码已定
			_, _ = w.Write([]byte("ready\n"))
		}
	})
	mux.HandleFunc("/status", func(w http.ResponseWriter, r *http.Request) {
		if !allowRead(w, r) {
			return
		}
		body, err := json.Marshal(s.Snapshot())
		if err != nil {
			http.Error(w, "snapshot_encode_failed", http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.WriteHeader(http.StatusOK)
		// best-effort: 对端可能已断开，状态码已定
		_, _ = w.Write(append(body, '\n'))
	})
	return mux
}

// allowRead 只放行读方法：这是只读管理面，写方法一律 405。
//
// 显式判而不是让 mux 自己 404：405 说的是"这个路径存在但不能这么用"，
// 404 会让运维以为路径写错了。
func allowRead(w http.ResponseWriter, r *http.Request) bool {
	switch r.Method {
	case http.MethodGet, http.MethodHead:
		return true
	}
	w.Header().Set("Allow", "GET, HEAD")
	http.Error(w, "read_only", http.StatusMethodNotAllowed)
	return false
}

// Serve 在 addr 上提供管理面，ctx 结束后优雅关闭。
//
// addr 必须是回环地址：这是管理面，绑到公网等于把 uptime 与会话数暴露出去
// （配置层已校验，这里再兜一次，防止有人绕过配置直接调用）。
func Serve(ctx context.Context, addr string, s *State) error {
	if !IsLoopback(addr) {
		return fmt.Errorf("管理面只允许绑回环地址（实得 %q）", addr)
	}
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return fmt.Errorf("管理面监听失败: %w", err)
	}
	srv := &http.Server{
		Handler:           Handler(s),
		ReadHeaderTimeout: 5 * time.Second,
	}
	errCh := make(chan error, 1)
	go func() {
		err := srv.Serve(ln)
		if errors.Is(err, http.ErrServerClosed) {
			err = nil
		}
		errCh <- err
	}()
	select {
	case <-ctx.Done():
		shutCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		// best-effort: 超时后强制关闭
		_ = srv.Shutdown(shutCtx)
		return <-errCh
	case err := <-errCh:
		return err
	}
}

var loopbackHosts = map[string]bool{"127.0.0.1": true, "::1": true, "localhost": true}

// IsLoopback 判 addr 是否只绑回环：接受 `127.0.0.1:8080`、`[::1]:8080`、`localhost:8080`。
//
// 空 host（":8080"）判否——那等于绑全部网卡，是这条判据最要紧的一种情况。
func IsLoopback(addr string) bool {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return false
	}
	if loopbackHosts[host] {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}
