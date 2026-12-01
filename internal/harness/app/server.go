// Package app 按启动形态装配依赖图：Server 起 Hub 与写链，Client 出站只跑回合。
//
// 装配顺序对应规划 §6.1：闭包装载 → 写链（审计、会话索引、回合账本）→ 认证面 → Serve。
// 任何一步失败都在 Serve 之前返回错误，因此「写链没就绪」不会退化成「起来了但写不进去」。
package app

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/jakylee/hornet-harness-plus/internal/basecopy/l2/admin"
	"github.com/jakylee/hornet-harness-plus/internal/basecopy/l2/hubsvc"
	"github.com/jakylee/hornet-harness-plus/internal/harness/config"
	"github.com/jakylee/hornet-harness-plus/internal/harness/counters"
	"github.com/jakylee/hornet-harness-plus/internal/harness/health"
	"github.com/jakylee/hornet-harness-plus/internal/harness/modelgw"
)

// Options 是装配期的注入点：为零值即完全按配置装配。
//
// 只有门禁会用非零值：G-04/G-05 要注入「脚本化故障链」（超时、5xx、用量缺失），
// 这些情形无法用生产配置表达，也不该为测试在生产配置里开口子。
type Options struct {
	// Chain 覆盖由配置推出的模型提供方链。
	Chain []modelgw.Provider
}

// RunServer 以 Server 形态运行，直到收到中断信号或接入循环失败。
func RunServer(ctx context.Context, cfg config.Config, version string, out io.Writer) error {
	return RunServerWith(ctx, cfg, version, out, Options{})
}

// RunServerWith 与 RunServer 相同，但允许注入装配期依赖。
func RunServerWith(ctx context.Context, cfg config.Config, version string, out io.Writer, opts Options) error {
	if cfg.Server == nil {
		return fmt.Errorf("缺少 server 配置")
	}
	ac := cfg.Server.Admin
	// F-01：先把写链打开并验证，再让 hubsvc.Start 绑定 listener。
	// 这样审计 / 索引 / 账本任一步失败都不会留下已监听的端口。
	if err := os.MkdirAll(ac.Data, 0o700); err != nil {
		return fmt.Errorf("数据目录不可用: %w", err)
	}
	audit, err := hubsvc.OpenAudit(filepath.Join(ac.Data, "audit.ndjson"), ac.SecurityProfile)
	if err != nil {
		return fmt.Errorf("审计链不可用: %w", err)
	}
	sessions, err := hubsvc.OpenSessionIndex(ac.Data)
	if err != nil {
		// best-effort: 清理路径，失败不影响本次语义
		_ = audit.Close()
		return fmt.Errorf("会话索引不可写: %w", err)
	}
	ledger, err := hubsvc.OpenTurnLedger(hubsvc.TurnLedgerPath(ac.Data))
	if err != nil {
		// best-effort: 清理路径，失败不影响本次语义
		_ = audit.Close()
		_ = sessions.Close()
		return fmt.Errorf("回合账本不可写: %w", err)
	}
	closeWrite := func() {
		// best-effort: 清理路径，失败不影响本次语义
		_ = ledger.Close()
		_ = sessions.Close()
		_ = audit.Close()
	}

	// F-02：治理链也在监听之前装配。身份先取出来（Start 会重新加载同一份密钥文件），
	// 这样预占账本与计量落盘的可用性同样卡在「端口打开之前」。
	identity, err := admin.LoadOrCreate(ac.Keys)
	if err != nil {
		closeWrite()
		return fmt.Errorf("服务器身份不可用: %w", err)
	}
	gov, err := openGovernance(cfg.Server, identity, audit, opts.Chain)
	if err != nil {
		closeWrite()
		return fmt.Errorf("治理链装配失败: %w", err)
	} else if gov != nil {
		defer gov.Close()
	}

	h, err := hubsvc.Start(hubsvc.Options{Config: ac, Version: version})
	if err != nil {
		closeWrite()
		return fmt.Errorf("启动 Server 失败: %w", err)
	}
	stop := func() {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		// best-effort: 超时后强制关闭
		_ = h.Shutdown(ctx)
	}

	reg, err := admin.OpenRegistry(ac.Keys)
	if err != nil {
		closeWrite()
		stop()
		return fmt.Errorf("设备注册表不可用: %w", err)
	}

	closure := h.Closure()

	// T-3-007：插件宿主在监听之前装配；记忆是清单里的插件 `memory.durable`。
	plugins, perr := openPlugins(ac.Repo, ac.Data, audit, memoryDeclared(ac.Repo, closure.ClosureID), sceneRef(ac.Repo, closure.ClosureID))
	if perr != nil {
		closeWrite()
		if gov != nil {
			gov.Close()
		}
		return fmt.Errorf("插件装配失败: %w", perr)
	}
	defer plugins.Close()
	// transport 是审计与准入对「这条连接怎么来的」的标记：配了证书就是 TLS（wss），
	// 回环明文按本地信任面记 unix，其余按公网明文记 wss 由 AllowLow 决定是否放行。
	transport := "wss"
	hasTLS := ac.TLS != nil && ac.TLS.CertFile != "" && ac.TLS.KeyFile != ""
	if !hasTLS && ac.LoopbackListen() {
		transport = "unix"
	}
	auth, err := hubsvc.NewAuthenticator(hubsvc.AuthOptions{
		Identity:    h.Identity(),
		Profile:     ac.SecurityProfile,
		Floor:       ac.SecurityFloor,
		Transport:   transport,
		AllowLow:    ac.AllowPlaintextLAN,
		Registry:    reg,
		Failures:    hubsvc.NewFailures(nil),
		Audit:       audit,
		Sessions:    sessions,
		Turns:       ledger,
		Log:         h.Log(),
		SceneRef:    sceneRef(ac.Repo, closure.ClosureID),
		ClosureID:   closure.ClosureID,
		SceneDigest: sceneDigest(ac.Repo, closure.ClosureID),
		VisibleCaps: []string{"echo"},
		ToolsAllow:  toolsAllow(ac.Repo, closure.ClosureID),
		// F-10：最低客户端版本（配置已校验过格式；空即不限制）。
		MinClientVersion: cfg.Server.MinClientVersion,
		MeterPath:        filepath.Join(ac.Data, "meters.ndjson"),
		DataDir:          ac.Data,
		// F-02：治理链装配出真实提供方时用它执行回合；nil 即回退 echo。
		Provider:  gov.TurnProvider(),
		Cognition: plugins.Memory.Bridge(),
	})
	if err != nil {
		closeWrite()
		stop()
		return fmt.Errorf("认证面装配失败: %w", err)
	}
	h.SetHandler(auth.Handle)
	defer auth.Close()

	fmt.Fprintf(out, "listening %s\nclosure %s（冷启动 %d 块）\nhub_fp %s\ndata %s\naudit %s\n",
		h.Addr(), closure.ClosureID, closure.ColdCount, h.Identity().Fingerprint, ac.Data, audit.Path())

	served := make(chan error, 1)
	go func() { served <- h.Serve() }()

	// 管理面（liveness / readiness / 只读 status）在业务监听之后起：
	// 先起业务面再报"能接活"才是真话；反过来会出现"readiness 说好了、端口还没通"。
	var hs *health.State
	if addr := cfg.Server.AdminListen; addr != "" {
		hs = health.New(version, closure.ClosureID, h.Identity().Fingerprint)
		// 计数器接盘上的真实数据源：会话数取索引的完整记录数，回合数取账本有效条目数。
		// 两者都不建目录、不碰写链的锁（见 counters 包注释），读失败退化为 0/上次读数，
		// 不会让 `/status` 变成 500。
		cnt := counters.New(ac.Data, func() int64 { return int64(ledger.Len()) })
		hs.SetCounters(cnt.Sessions, cnt.Turns)
		// readiness 说的是"业务面能不能接活"，此刻业务监听已经 Serve（上面那行 goroutine），
		// 写链与认证面也已装好，所以真值就是 true。**必须在起管理面之前置真**：
		// 管理面一监听，`/readyz` 立刻可读；若等 80ms 探测之后再置真，就会出现
		// "healthz 已 200、readyz 仍 503" 的假不健康窗口（G-03 在负载较高的 runner 上撞到过）。
		hs.SetReady(true)
		adminCtx, adminCancel := context.WithCancel(context.Background())
		defer adminCancel()
		adminErr := make(chan error, 1)
		go func() { adminErr <- health.Serve(adminCtx, addr, hs) }()
		// 80ms 内起不来就说明地址被占或不可用：这属于"管理面没就位"，
		// 直接拒启比留一个查不到健康状态的 Server 好。
		select {
		case err := <-adminErr:
			if err != nil {
				stop()
				closeWrite()
				return fmt.Errorf("管理面启动失败: %w", err)
			}
		case <-time.After(80 * time.Millisecond):
		}
		fmt.Fprintf(out, "admin %s（/healthz /readyz /status）\n", addr)
	}

	select {
	case <-ctx.Done():
		// 先降 readiness 再停链路：外部在这一刻就停止发新活，而进程还在把手上回合做完。
		if hs != nil {
			hs.BeginDrain()
		}
		fmt.Fprintln(out, "收到退出信号，开始排空")
	case err := <-served:
		if err != nil {
			stop()
			closeWrite()
			return fmt.Errorf("接入循环失败: %w", err)
		}
	}
	stop()
	closeWrite()
	fmt.Fprintln(out, "已退出：端口已释放")
	return nil
}

// sceneRef 取场景定位串：读不到就退化为闭包 id。
//
// scene_ref 只是审计与契约的定位串，不能让「场景文件缺失」变成第二个启动门槛。
func sceneRef(repo, closureID string) string {
	raw, err := os.ReadFile(filepath.Join(repo, "scene.json"))
	if err != nil {
		return closureID
	}
	var sc struct {
		Name string `json:"name"`
	}
	if err := json.Unmarshal(raw, &sc); err != nil || strings.TrimSpace(sc.Name) == "" {
		return closureID
	}
	return sc.Name
}

// sceneDigest 取锁文件里锁定的场景摘要：心跳要比对的是部署时锁定的那份，
// 现算只会让锁文件被改而进程不知道。仓库根没有 closure.lock 时读 dist 下的那一份。
func sceneDigest(repo, closureID string) string {
	candidates := []string{
		filepath.Join(repo, "closure.lock"),
		filepath.Join(repo, "dist", closureID, "closure.lock"),
	}
	for _, p := range candidates {
		raw, err := os.ReadFile(p)
		if err != nil {
			continue
		}
		var lock struct {
			SceneDigest string `json:"scene_digest"`
		}
		if err := json.Unmarshal(raw, &lock); err != nil {
			continue
		}
		if lock.SceneDigest != "" {
			return lock.SceneDigest
		}
	}
	return ""
}

// toolsAllow 从闭包的 `effective.settings_flat["settings.tools.allow"]` 读允许的 slot 列表。
//
// 为什么读闭包：允许面是闭包合成后的生效值（规划 §5.4），在装配处再写一份常量
// 就等于给同一件事第二定义。读不到返回空表——空表即「不派发任何 slot」，是 fail-closed。
func toolsAllow(repo, closureID string) []string {
	raw, err := os.ReadFile(filepath.Join(repo, "dist", closureID, "closure.json"))
	if err != nil {
		return nil
	}
	var cl struct {
		Effective struct {
			SettingsFlat map[string]any `json:"settings_flat"`
		} `json:"effective"`
	}
	if err := json.Unmarshal(raw, &cl); err != nil {
		return nil
	}
	vals, ok := cl.Effective.SettingsFlat["settings.tools.allow"].([]any)
	if !ok {
		return nil
	}
	out := make([]string, 0, len(vals))
	for _, v := range vals {
		if s, ok := v.(string); ok && strings.TrimSpace(s) != "" {
			out = append(out, s)
		}
	}
	return out
}
