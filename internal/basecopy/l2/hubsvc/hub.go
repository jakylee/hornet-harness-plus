package hubsvc

// hub.go 是 Hub 的启动顺序与生命周期。
//
// 顺序固定且不可换：`配置校验 → 建数据目录与运行日志 → 身份材料 → 单实例锁 →
// 装载校验过的闭包 → 监听 → 接入`。锁在开链之前、闭包在监听之前，是两条互相
// 独立的"先决条件"：锁防双写，闭包校验防"起来了但装的是坏闭包"。
//
// 本层不写协议、不做认证：P13.1 的 `Handler` 默认是"连上即断"，P13.2 起替换为
// 会话接入。任何判定（阈值、错误码语义）都不在这里新造。

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"

	"github.com/jakylee/hornet-harness-plus/internal/basecopy/l1/closureload"
	"github.com/jakylee/hornet-harness-plus/internal/basecopy/l2/admin"
)

// 启动期判定码。与 `decisions.md#D-124` 的退出码表一一对应，不新增协议错误码。
const (
	CodeConfigInvalid   = "CONFIG_INVALID"
	CodeIdentityInvalid = "IDENTITY_INVALID"
	CodeAlreadyRunning  = "ALREADY_RUNNING"
	CodeClosureInvalid  = "CLOSURE_INVALID"
	CodeListenFailed    = "LISTEN_FAILED"
)

// Error 是启动期错误：带判定码，便于命令行映射退出码与日志。
type Error struct {
	Code string
	Err  error
}

func (e *Error) Error() string { return e.Code + ": " + e.Err.Error() }
func (e *Error) Unwrap() error { return e.Err }

// Options 是装配参数。
type Options struct {
	Config  admin.Config
	Version string
	// Log 为空时由 Hub 自行打开 `<data>/hub.log`；测试可注入。
	Log *RunLog
	// Handler 处理已接入的连接；为空则立即关闭（P13.1 的默认形态）。
	Handler func(net.Conn)
	// LoadClosure 为空时用 `closureload.Load`；测试可注入。
	LoadClosure func(repo, closureID string) (*closureload.Loaded, error)
}

// Hub 是一个已启动的 Hub 进程视图。
type Hub struct {
	opts    Options
	log     *RunLog
	ownLog  bool
	id      *admin.Identity
	lock    *SingletonLock
	loaded  *closureload.Loaded
	ln      net.Listener
	addr    string
	wg      sync.WaitGroup
	closing atomic.Bool
	// pending 是"已 accept、还没走完握手"的连接数（T10/H7）。
	//
	// 为什么需要一个数：每个 accept 都起一个 goroutine，未认证连接各自占
	// goroutine + fd + 一份握手预算；只连不发 hello 的连接原本没有任何上限，
	// 几十条就能把进程的句柄与内存吃满。`table.gate` 统计的是"已结束且没发 hello"
	// 的**历史**，进行中的半开连接不在里面，所以那张表顶不住这个面的攻击。
	pending atomic.Int32
}

// Start 按固定顺序装配并开始监听；任一步失败即回退已取得的资源。
func Start(opts Options) (*Hub, error) {
	cfg, err := opts.Config.Normalize()
	if err != nil {
		return nil, &Error{Code: CodeConfigInvalid, Err: err}
	}
	if err := cfg.Validate(); err != nil {
		return nil, &Error{Code: CodeConfigInvalid, Err: err}
	}
	opts.Config = cfg

	if err := os.MkdirAll(cfg.Data, 0o700); err != nil {
		return nil, &Error{Code: CodeConfigInvalid, Err: fmt.Errorf("建数据目录失败: %w", err)}
	}

	h := &Hub{opts: opts}
	if opts.Log == nil {
		l, lerr := OpenRunLog(filepath.Join(cfg.Data, "hub.log"))
		if lerr != nil {
			return nil, &Error{Code: CodeConfigInvalid, Err: fmt.Errorf("打开运行日志失败: %w", lerr)}
		}
		h.log = l
		h.ownLog = true
	} else {
		h.log = opts.Log
	}

	id, ierr := admin.LoadOrCreate(cfg.Keys)
	if ierr != nil {
		_ = h.log.Event("error", "hub/identity_refused", map[string]any{"keys": cfg.Keys, "err": ierr.Error()})
		h.cleanup()
		return nil, &Error{Code: CodeIdentityInvalid, Err: ierr}
	}
	h.id = id
	_ = h.log.Event("info", "hub/identity", map[string]any{
		"fingerprint": id.Fingerprint,
		"created":     id.Created,
		"path":        id.Path,
	})

	host, _ := os.Hostname()
	lock, lerr := Acquire(cfg.Data, Holder{
		PID:       os.Getpid(),
		Host:      host,
		StartedAt: time.Now().UTC(),
		Version:   opts.Version,
		Listen:    cfg.Listen,
	})
	if lerr != nil {
		var running *AlreadyRunningError
		if errors.As(lerr, &running) {
			_ = h.log.Event("error", "hub/lock_refused", map[string]any{
				"path": running.Path,
				"err":  running.Error(),
			})
			h.cleanup()
			return nil, &Error{Code: CodeAlreadyRunning, Err: lerr}
		}
		h.cleanup()
		return nil, &Error{Code: CodeAlreadyRunning, Err: lerr}
	}
	h.lock = lock
	if lock.StaleArchived != "" {
		_ = h.log.Event("warn", "hub/lock_stale_taken_over", map[string]any{"archived": lock.StaleArchived})
	}

	loader := opts.LoadClosure
	if loader == nil {
		loader = closureload.Load
	}
	loaded, cerr := loader(cfg.Repo, cfg.ClosureID)
	if cerr != nil {
		_ = h.log.Event("error", "hub/closure_refused", map[string]any{"closure_id": cfg.ClosureID, "err": cerr.Error()})
		h.cleanup()
		return nil, &Error{Code: CodeClosureInvalid, Err: cerr}
	}
	h.loaded = loaded

	ln, nerr := net.Listen("tcp", cfg.Listen)
	if nerr != nil {
		_ = h.log.Event("error", "hub/listen_failed", map[string]any{"listen": cfg.Listen, "err": nerr.Error()})
		h.cleanup()
		return nil, &Error{Code: CodeListenFailed, Err: nerr}
	}
	h.ln = ln
	h.addr = ln.Addr().String()

	tlsFP := ""
	if cfg.TLS != nil {
		wrapped, fp, terr := wrapTLS(ln, cfg.TLS)
		if terr != nil {
			_ = h.log.Event("error", "hub/tls_failed", map[string]any{"cert": cfg.TLS.CertFile, "err": terr.Error()})
			h.cleanup()
			return nil, &Error{Code: CodeConfigInvalid, Err: terr}
		}
		h.ln = wrapped
		tlsFP = fp
		_ = h.log.Event("info", "hub/tls_enabled", map[string]any{
			"listen": h.addr,
			"cert":   cfg.TLS.CertFile,
			"sha256": fp,
			"min":    "tls1.2",
		})
	}

	if cfg.TLS == nil && !cfg.LoopbackListen() {
		_ = h.log.Event("warn", "hub/plaintext_lan_enabled", map[string]any{
			"listen": h.addr,
			"reason": "显式 allow_plaintext_lan=true：同网段可嗅探，帧 MAC 不等于加密（S25）",
		})
	}

	_ = h.log.Event("info", "hub/started", map[string]any{
		"pid":        os.Getpid(),
		"host":       host,
		"version":    opts.Version,
		"listen":     h.addr,
		"closure_id": loaded.ClosureID,
		"cold_count": loaded.ColdCount,
		"hub_fp":     id.Fingerprint,
		"data":       cfg.Data,
		"keys":       cfg.Keys,
		"plain_lan":  cfg.AllowPlaintextLAN,
		"tls":        cfg.TLS != nil,
		"tls_fp":     tlsFP,
		"lock_stale": lock.StaleArchived != "",
	})
	return h, nil
}

// Addr 返回实际监听地址（`:0` 端口时为系统分配值）。
func (h *Hub) Addr() string { return h.addr }

// Config 返回生效配置（已规范化）。
func (h *Hub) Config() admin.Config { return h.opts.Config }

// Identity 返回已装载的 Hub 身份。
func (h *Hub) Identity() *admin.Identity { return h.id }

// Closure 返回已校验的闭包装载结果。
func (h *Hub) Closure() *closureload.Loaded { return h.loaded }

// Log 返回运行日志。
func (h *Hub) Log() *RunLog { return h.log }

// SetHandler 在 Serve 之前替换接入处理器。
//
// 只能在 Serve 之前调用：Serve 之后替换会成为"一半连接用旧处理器、一半用新的"，
// 而 P13.2 的旧处理器是"连上即断"——这种混搭在日志上看不出来，必须从一开始就禁掉。
func (h *Hub) SetHandler(fn func(net.Conn)) {
	if h.closing.Load() {
		return
	}
	h.opts.Handler = fn
}

// MaxPendingConns 是"已 accept、未走完握手"的连接上限（T10/H7）。
//
// 取 64 的理由是两件事一起看：① 正常部署的同时在线会话上限是 `MaxSessions`=16，
// 握手是秒级过程，64 已足够覆盖"16 条重连同时挤进来"；② 每条半开连接占一个 fd
// 与一份 15s 握手预算，64×2（读+写缓冲）在最小部署机上仍是可接受的量级。
// 超限的连接会被立刻关掉——不是排队，因为排队只是把 fd 留着等它变坏。
const MaxPendingConns = 64

// allowPending 尝试占一个半开连接额度；false 表示已达上限。
func (h *Hub) allowPending() bool {
	n := h.pending.Add(1)
	if n > MaxPendingConns {
		h.pending.Add(-1)
		return false
	}
	return true
}

// PendingConns 返回当前半开连接数（运维视图与门禁观测用）。
func (h *Hub) PendingConns() int { return int(h.pending.Load()) }

// Serve 接受连接并交给 Handler，直到 Shutdown。
func (h *Hub) Serve() error {
	for {
		conn, err := h.ln.Accept()
		if err != nil {
			if h.closing.Load() {
				return nil
			}
			var ne net.Error
			if errors.As(err, &ne) && ne.Timeout() {
				continue
			}
			return err
		}
		if !h.allowPending() {
			// 半开连接已达上限：直接关，不回任何帧——对扫描器不该有"协议提示"。
			// 计数不增，所以被压住的连接不占 goroutine，也不进 `wg`。
			_ = h.log.Event("warn", "hub/pending_limit", map[string]any{
				"pending": MaxPendingConns, "remote": conn.RemoteAddr().String(),
			})
			_ = conn.Close()
			continue
		}
		h.wg.Add(1)
		go func(c net.Conn) {
			defer h.wg.Done()
			defer func() { _ = c.Close() }()
			defer h.pending.Add(-1)
			if h.opts.Handler == nil {
				_ = h.log.Event("info", "session/refused", map[string]any{
					"remote": c.RemoteAddr().String(),
					"reason": "P13.1 尚未接入会话（认证从 P13.2 开始）",
				})
				return
			}
			h.opts.Handler(c)
		}(conn)
	}
}

// Shutdown 停止接入、等在途连接结束，再释放锁。
//
// 顺序不可换：先停监听（不再有新连接），再排空在途会话（避免释放锁时还有写者），
// 最后释放锁并关闭日志。
func (h *Hub) Shutdown(ctx context.Context) error {
	if h == nil {
		return nil
	}
	h.closing.Store(true)
	if h.ln != nil {
		_ = h.ln.Close()
	}

	done := make(chan struct{})
	go func() {
		h.wg.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-ctx.Done():
		_ = h.log.Event("warn", "hub/shutdown_timeout", map[string]any{"err": ctx.Err().Error()})
	}

	_ = h.log.Event("info", "hub/stopped", map[string]any{"pid": os.Getpid()})
	if h.lock != nil {
		_ = h.lock.Release()
		h.lock = nil
	}
	if h.ownLog {
		_ = h.log.Close()
	}
	return nil
}

// cleanup 在启动中途失败时按逆序释放已取得的资源（不含日志：由调用方保留以便读错因）。
func (h *Hub) cleanup() {
	if h.ln != nil {
		_ = h.ln.Close()
		h.ln = nil
	}
	if h.lock != nil {
		_ = h.lock.Release()
		h.lock = nil
	}
	if h.ownLog {
		_ = h.log.Close()
		h.ownLog = false
	}
}
