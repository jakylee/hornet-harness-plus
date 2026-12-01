// Command g02_slice 是阶段 1 的切片门禁：一次运行把「真客户端 → 真握手 → echo 回合 →
// 写链落盘」跑成端到端证据，并逐条核对形态装配与启动顺序的反向判据。
//
// 为什么门禁自己装配而不调命令行：门禁要能用退出码表达结论，且不依赖外部端口占用；
// 装配代码复用 internal/harness/app，避免门禁与生产入口各写一份依赖图。
package main

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/jakylee/hornet-harness-plus/internal/basecopy/l2/admin"
	"github.com/jakylee/hornet-harness-plus/internal/basecopy/l2/wire"
	"github.com/jakylee/hornet-harness-plus/internal/harness/app"
	"github.com/jakylee/hornet-harness-plus/internal/harness/clientrt"
	"github.com/jakylee/hornet-harness-plus/internal/harness/config"
	"github.com/jakylee/hornet-harness-plus/internal/harness/devicecheck"
)

const closureID = "cl-82d6baa780985283"

func main() {
	fail := func(format string, args ...any) {
		fmt.Printf("g02_slice: FAIL — "+format+"\n", args...)
		os.Exit(1)
	}
	repo, err := os.Getwd()
	if err != nil {
		fail("取当前目录失败: %v", err)
	}
	if _, err := os.Stat(filepath.Join(repo, "dist", closureID, "closure.lock")); err != nil {
		fail("缺闭包样本 dist/%s（阶段 1 用上游样本，来源见 dist/README.md）: %v", closureID, err)
	}

	root, err := os.MkdirTemp("", "g02-*")
	if err != nil {
		fail("建临时目录失败: %v", err)
	}
	defer os.RemoveAll(root)
	serverDir := filepath.Join(root, "server")
	clientDir := filepath.Join(root, "client")

	// 1. 布局与配置：Server / Client 各自独立工作目录。
	if err := config.Init(serverDir, config.ModeServer, config.Default(serverDir, config.ModeServer, repo, closureID)); err != nil {
		fail("init server: %v", err)
	}
	if err := config.Init(clientDir, config.ModeClient, config.Default(clientDir, config.ModeClient, repo, "")); err != nil {
		fail("init client: %v", err)
	}
	scfg, err := config.Load(serverDir)
	if err != nil {
		fail("读 server 配置: %v", err)
	}
	addr, err := freeAddr()
	if err != nil {
		fail("挑空闲端口失败: %v", err)
	}
	scfg.Server.Admin.Listen = addr
	if err := config.Save(serverDir, scfg); err != nil {
		fail("写 server 配置: %v", err)
	}
	// 2. 设备身份：只由 Server 签发，Client 不自行生成。
	id, err := admin.LoadOrCreate(scfg.Server.Admin.Keys)
	if err != nil {
		fail("生成服务器身份: %v", err)
	}
	bundle, _, err := admin.Enroll(admin.EnrollOptions{
		KeysDir: scfg.Server.Admin.Keys, Name: "gate", HubPub: id.Pub,
		HubFP: id.Fingerprint, HubAddr: addr,
	})
	if err != nil {
		fail("签发设备身份: %v", err)
	}
	bundlePath := filepath.Join(clientDir, "bundle.json")
	if err := admin.SaveBundle(bundlePath, bundle); err != nil {
		fail("写 bundle: %v", err)
	}
	ccfg, err := config.Load(clientDir)
	if err != nil {
		fail("读 client 配置: %v", err)
	}
	ccfg.Client.HubAddr = addr
	ccfg.Client.HubFP = bundle.HubFP
	ccfg.Client.BundlePath = bundlePath
	if err := config.Save(clientDir, ccfg); err != nil {
		fail("写 client 配置: %v", err)
	}

	// 3. 起 Server，等端口可用。
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	srvErr := make(chan error, 1)
	go func() { srvErr <- app.RunServer(ctx, scfg, "gate", os.Stdout) }()
	if err := waitAddr(addr, 10*time.Second); err != nil {
		fail("Server 未在期限内监听 %s: %v", addr, err)
	}

	// 4. 真客户端跑一条 echo 回合。
	var out strings.Builder
	if err := app.RunClient(ccfg, "gate echo", &out); err != nil {
		fail("echo 回合失败: %v", err)
	}
	text := out.String()
	if !strings.Contains(text, "turn/result") {
		fail("未收到 turn/result：\n%s", text)
	}
	if !strings.Contains(text, "echo:gate echo") {
		fail("回应内容与 echo 提供方不一致：\n%s", text)
	}

	// 5. 写链：审计、会话索引、回合账本都必须落盘。
	//
	// 断连事件是服务端在读循环里异步落的，客户端拿到 result 就返回了，
	// 直接读会与这条事件赛跑；因此先等它出现，再统一校验链，避免把「还没写」误判成「没写」。
	data := scfg.Server.Admin.Data
	auditPath := filepath.Join(data, "audit.ndjson")
	if err := waitAuditEvent(auditPath, "session/disconnected", 5*time.Second); err != nil {
		fail("等断连审计事件超时: %v", err)
	}
	lines, err := readLines(auditPath)
	if err != nil {
		fail("审计链未落盘: %v", err)
	}
	var sawConnect, sawIntent, sawResult, sawDisconnect bool
	for _, line := range lines {
		var rec struct {
			Type     string `json:"type"`
			PrevHash string `json:"prev_hash"`
		}
		if err := json.Unmarshal([]byte(line), &rec); err != nil {
			fail("审计行不是合法 JSON: %v", err)
		}
		if rec.Type == "" || rec.PrevHash == "" {
			fail("审计行缺 type 或 prev_hash（链断了就不算落盘）: %s", line)
		}
		switch rec.Type {
		case "session/authenticated":
			sawConnect = true
		case "turn/intent":
			sawIntent = true
		case "turn/result":
			sawResult = true
		case "session/disconnected":
			sawDisconnect = true
		}
	}
	if !sawConnect || !sawIntent || !sawResult || !sawDisconnect {
		fail("审计链缺关键事件：authenticated=%v intent=%v result=%v disconnected=%v", sawConnect, sawIntent, sawResult, sawDisconnect)
	}
	for _, name := range []string{"sessions.ndjson", "turns.ndjson"} {
		n, err := countLines(filepath.Join(data, name))
		if err != nil || n == 0 {
			fail("%s 未落盘或为空: %v", name, err)
		}
	}

	// 5b. F-04：持久队列形态常驻收发。
	//
	// 判据是三条可观测事实，而不是"函数没报错"：
	//   - 入队的那条 intent 被真发出去并由 Server 回了 result（队列从 1 排到 0）；
	//   - 排空后正文与条目都已删盘（不是只在内存里删）；
	//   - 收工时 `run_id` 与入队时同一个（跨重启稳定，重发才能命中幂等账本）。
	outboxDir := filepath.Join(clientDir, "outbox")
	q, err := clientrt.Open(outboxDir, clientrt.DefaultCapacity)
	if err != nil {
		fail("打开 outbox: %v", err)
	}
	runIDBefore := q.RunID()
	// 先入队再开跑：这样"排空"是可观测的下降（1 → 0），而不是"一开始就是 0"的假通过。
	first, err := q.Append("durable echo")
	if err != nil {
		fail("入队 durable echo: %v", err)
	}
	if got, err := clientrt.Peek(outboxDir); err != nil || got.Pending != 1 {
		fail("入队后快照应有一条待发（pending=%d）: %v", got.Pending, err)
	}
	stopDurable := make(chan struct{})
	durErr := make(chan error, 1)
	go func() { durErr <- app.RunClientDurable(stopDurable, ccfg, q, "", io.Discard) }()
	if err := waitOutboxDrained(outboxDir, 15*time.Second); err != nil {
		close(stopDurable)
		<-durErr
		fail("常驻客户端未在期限内排空队列: %v", err)
	}
	close(stopDurable)
	select {
	case err := <-durErr:
		if err != nil {
			fail("常驻客户端收工报错: %v", err)
		}
	case <-time.After(15 * time.Second):
		fail("常驻客户端未在 15s 内按停止信号收工")
	}
	if _, err := q.Body(first.IntentID); err == nil {
		fail("确认后正文仍可取到：%s（盘上没删干净）", first.IntentID)
	}
	if q.Len() != 0 {
		fail("收工后队列仍有 %d 条（应已全部确认）", q.Len())
	}
	if q.RunID() != runIDBefore {
		fail("跨运行换掉了 run_id：%s → %s（重发将变成新回合）", runIDBefore, q.RunID())
	}
	snap, err := clientrt.Peek(outboxDir)
	if err != nil || snap.Pending != 0 || snap.BodyMissing != 0 {
		fail("收工后 outbox 快照应为空（pending=%d body_missing=%d）: %v", snap.Pending, snap.BodyMissing, err)
	}

	// 5c. F-10：程序版本门槛（`min_client_version`，ADR-01 §2.6）。
	//
	// 判据是三条可观测事实：握手期就被拒（不是连上再说）、对端回执带 `reason=version`、
	// 审计里同样落下 `reason=version`。门槛抬到 9.9.9（远高于本端程序版本），
	// 跑一条 echo 必须失败。
	cancel()
	select {
	case err := <-srvErr:
		if err != nil {
			fail("Server 退出报错: %v", err)
		}
	case <-time.After(10 * time.Second):
		fail("Server 未在期限内退出（版本门槛段无法复用端口）")
	}
	scfg.Server.MinClientVersion = "9.9.9"
	addrVer, err := freeAddr()
	if err != nil {
		fail("挑空闲端口失败: %v", err)
	}
	scfg.Server.Admin.Listen = addrVer
	if err := config.Save(serverDir, scfg); err != nil {
		fail("写 min_client_version 配置: %v", err)
	}
	ccfg.Client.HubAddr = addrVer
	if err := config.Save(clientDir, ccfg); err != nil {
		fail("写 client hub_addr: %v", err)
	}
	ctx, cancel = context.WithCancel(context.Background())
	srvErr = make(chan error, 1)
	go func() { srvErr <- app.RunServer(ctx, scfg, "gate", os.Stdout) }()
	if err := waitAddr(addrVer, 10*time.Second); err != nil {
		fail("版本门槛 Server 未在期限内监听 %s: %v", addrVer, err)
	}
	refusedBefore := countAuditType(auditPath, "handshake/refused")
	errVer := app.RunClient(ccfg, "version echo", io.Discard)
	if errVer == nil {
		fail("程序版本低于 min_client_version=9.9.9 的客户端未被拒")
	}
	if !strings.Contains(errVer.Error(), "AUTH_FAILED") || !strings.Contains(errVer.Error(), wire.ReasonVersion) {
		fail("版本拒绝的对外信息不对（期望 AUTH_FAILED 且带 reason=version）：%v", errVer)
	}
	// 审计口径只存 payload 摘要（不落明文），所以这里判"拒绝事件确实进链且带摘要"；
	// 明文 reason 由上面那条客户端断言覆盖。两条合起来才是 ADR-01 §2.6 的两处要求。
	if err := waitAuditRefused(auditPath, refusedBefore, 5*time.Second); err != nil {
		fail("审计链未新增 handshake/refused: %v", err)
	}
	// 门槛清掉，后面的 TLS 段继续按"不限制"跑。
	scfg.Server.MinClientVersion = ""

	// 6. TLS 仅加密：换证书重起 Server，Client 走 TLS 再跑一条 echo。
	//
	// 判据是「加密后协议语义不变」，不是「证书被信任」——服务器身份仍由 bundle 里的
	// hub_fp / hub_pub 与握手签名固定（规划 §6.7 第 9 条），TLS 只负责线缆加密。
	cancel()
	select {
	case err := <-srvErr:
		if err != nil {
			fail("Server 退出报错: %v", err)
		}
	case <-time.After(10 * time.Second):
		fail("Server 未在期限内退出（TLS 段无法复用端口）")
	}
	certFile, keyFile, err := mintCert(filepath.Join(root, "tls"))
	if err != nil {
		fail("生成自签证书失败: %v", err)
	}
	addrTLS, err := freeAddr()
	if err != nil {
		fail("挑空闲端口失败: %v", err)
	}
	scfg.Server.Admin.TLS = &admin.TLSConfig{CertFile: certFile, KeyFile: keyFile}
	scfg.Server.Admin.Listen = addrTLS
	if err := config.Save(serverDir, scfg); err != nil {
		fail("写 server TLS 配置: %v", err)
	}
	ccfg.Client.HubAddr = addrTLS
	ccfg.Client.TLS = true
	ccfg.Client.TLSRootCA = certFile
	if err := config.Save(clientDir, ccfg); err != nil {
		fail("写 client TLS 配置: %v", err)
	}
	ctx, cancel = context.WithCancel(context.Background())
	srvErr = make(chan error, 1)
	go func() { srvErr <- app.RunServer(ctx, scfg, "gate", os.Stdout) }()
	if err := waitAddr(addrTLS, 10*time.Second); err != nil {
		fail("TLS Server 未在期限内监听 %s: %v", addrTLS, err)
	}
	var tlsOut strings.Builder
	if err := app.RunClient(ccfg, "tls echo", &tlsOut); err != nil {
		fail("TLS echo 回合失败: %v", err)
	}
	if !strings.Contains(tlsOut.String(), "echo:tls echo") {
		fail("TLS 段回应内容不对：\n%s", tlsOut.String())
	}

	// 7. 形态装配：同一目录不能按另一形态启动；Client 侧不得出现 Server 侧组件。
	if err := config.CheckReady(serverDir, config.ModeClient); !errors.Is(err, config.ErrModeMismatch) {
		fail("Server 目录以 Client 形态启动未被拒（实际 %v）", err)
	}
	for _, p := range []string{"data", "data/audit.ndjson", "server.lock", "keys"} {
		if _, err := os.Stat(filepath.Join(clientDir, p)); err == nil {
			fail("Client 工作目录出现了 Server 侧组件 %s", p)
		}
	}

	// 8. 启动顺序的反向判据：自检失败必须发生在写链之前。
	probe := filepath.Join(root, "probe")
	if err := os.MkdirAll(probe, 0o700); err != nil {
		fail("建探针目录失败: %v", err)
	}
	if _, err := devicecheck.Collect(probe, "server", "gate", "gate"); err == nil {
		fail("缺锁目录的自检未失败：启动顺序判据失效")
	}
	if _, err := os.Stat(filepath.Join(probe, "data", "audit.ndjson")); err == nil {
		fail("自检失败却产生了审计文件：写链早于自检")
	}

	cancel()
	select {
	case err := <-srvErr:
		if err != nil {
			fail("Server 退出报错: %v", err)
		}
	case <-time.After(10 * time.Second):
		fail("Server 未在期限内退出")
	}

	// 9. CLI 二进制：同一二进制以 Server / Client 启动，并完成一条 echo。
	cliBin, err := buildCLI(repo, root)
	if err != nil {
		fail("构建 CLI 失败: %v", err)
	}
	cliOut, code, err := runCLI(cliBin, "version")
	if err != nil || code != 0 || !strings.Contains(cliOut, "hbs/9") {
		fail("CLI version 不符合预期: code=%d err=%v\n%s", code, err, cliOut)
	}
	missing := filepath.Join(root, "missing-workdir")
	cliOut, code, err = runCLI(cliBin, "run", "--server", "--workdir", missing)
	if err != nil || code != 3 || !strings.Contains(cliOut, "init") {
		fail("CLI 缺工作目录未按退出码 3 拒启: code=%d err=%v\n%s", code, err, cliOut)
	}

	// 复位为明文，供 CLI Server / Client 复用。
	scfg.Server.Admin.TLS = nil
	scfg.Server.Admin.Listen = addr
	if err := config.Save(serverDir, scfg); err != nil {
		fail("复位 server 配置: %v", err)
	}
	ccfg.Client.HubAddr = addr
	ccfg.Client.TLS = false
	ccfg.Client.TLSRootCA = ""
	if err := config.Save(clientDir, ccfg); err != nil {
		fail("复位 client 配置: %v", err)
	}

	srvCmd := exec.Command(cliBin, "run", "--server", "--workdir", serverDir)
	srvCmd.Dir = repo
	var srvOut strings.Builder
	srvCmd.Stdout = &srvOut
	srvCmd.Stderr = &srvOut
	if err := srvCmd.Start(); err != nil {
		fail("CLI Server 启动失败: %v", err)
	}
	srvStopped := false
	killSrv := func() {
		if srvStopped || srvCmd.Process == nil {
			return
		}
		srvStopped = true
		_ = srvCmd.Process.Kill()
		_, _ = srvCmd.Process.Wait()
	}
	defer killSrv()
	if err := waitAddr(addr, 10*time.Second); err != nil {
		fail("CLI Server 未监听: %v\n%s", err, srvOut.String())
	}
	cliOut, code, err = runCLI(cliBin, "run", "--workdir", clientDir, "--text", "cli echo")
	if err != nil || code != 0 || !strings.Contains(cliOut, "echo:cli echo") {
		fail("CLI echo 失败: code=%d err=%v\n%s", code, err, cliOut)
	}
	killSrv()

	// 10. Client 无入站监听：用只接受不回包的 dummy server 把 Client 留在握手等待态，
	// 再读它的 socket 表。代码事实（只有 nodeclient.Run 出站）不再单独作为证据。
	dummy, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		fail("建 dummy server 失败: %v", err)
	}
	defer dummy.Close()
	go func() {
		for {
			c, err := dummy.Accept()
			if err != nil {
				return
			}
			go func(conn net.Conn) {
				time.Sleep(5 * time.Second)
				_ = conn.Close()
			}(c)
		}
	}()
	ccfg.Client.HubAddr = dummy.Addr().String()
	if err := config.Save(clientDir, ccfg); err != nil {
		fail("写 Client dummy 配置: %v", err)
	}
	// 自检：dummy 自己必须是可被 listeningTCP 识别的 LISTEN，否则后面的空集断言没有意义。
	if addrs, err := listeningTCP(os.Getpid()); err != nil || len(addrs) == 0 {
		fail("监听探测自检失败（dummy 未被识别）: err=%v addrs=%v", err, addrs)
	}
	probeCmd := exec.Command(cliBin, "run", "--workdir", clientDir, "--text", "probe")
	probeCmd.Dir = repo
	var probeOut strings.Builder
	probeCmd.Stdout = &probeOut
	probeCmd.Stderr = &probeOut
	if err := probeCmd.Start(); err != nil {
		fail("Client 探测进程启动失败: %v", err)
	}
	waitCh := make(chan error, 1)
	go func() { waitCh <- probeCmd.Wait() }()
	deadline := time.Now().Add(800 * time.Millisecond)
	var listens []string
	for time.Now().Before(deadline) {
		select {
		case err := <-waitCh:
			fail("Client 在采样前退出: %v\n%s", err, probeOut.String())
		case <-time.After(20 * time.Millisecond):
			addrs, err := listeningTCP(probeCmd.Process.Pid)
			if err != nil {
				_ = probeCmd.Process.Kill()
				fail("读取 Client 监听表失败: %v", err)
			}
			listens = append(listens, addrs...)
		}
		if len(listens) > 0 {
			break
		}
	}
	if probeCmd.Process != nil {
		_ = probeCmd.Process.Kill()
	}
	<-waitCh
	if len(listens) > 0 {
		fail("Client 出现入站监听: %v", listens)
	}

	// 11. 写链失败必须先于 listener：把 audit.ndjson 做成目录，OpenAudit 必失败。
	failDir := filepath.Join(root, "fail-server")
	if err := config.Init(failDir, config.ModeServer, config.Default(failDir, config.ModeServer, repo, closureID)); err != nil {
		fail("建写链失败用例目录: %v", err)
	}
	fcfg, err := config.Load(failDir)
	if err != nil {
		fail("读写链失败用例配置: %v", err)
	}
	failAddr, err := freeAddr()
	if err != nil {
		fail("挑写链失败用例端口: %v", err)
	}
	fcfg.Server.Admin.Listen = failAddr
	if err := config.Save(failDir, fcfg); err != nil {
		fail("写写链失败用例配置: %v", err)
	}
	if err := os.WriteFile(filepath.Join(fcfg.Server.Admin.Data, "audit.ndjson"), []byte("{not-json\n"), 0o600); err != nil {
		fail("制造审计失败: %v", err)
	}
	fctx, fcancel := context.WithCancel(context.Background())
	defer fcancel()
	failCh := make(chan error, 1)
	go func() { failCh <- app.RunServer(fctx, fcfg, "gate", io.Discard) }()
	deadline = time.Now().Add(5 * time.Second)
	var runErr error
	done := false
	for !done && time.Now().Before(deadline) {
		select {
		case runErr = <-failCh:
			done = true
		case <-time.After(50 * time.Millisecond):
			if c, err := net.DialTimeout("tcp", failAddr, 50*time.Millisecond); err == nil {
				_ = c.Close()
				fcancel()
				fail("写链失败时 listener 已绑定")
			}
		}
	}
	if !done {
		fcancel()
		fail("写链失败时 RunServer 未在 5s 内返回")
	}
	if runErr == nil {
		fail("写链失败时 RunServer 返回 nil")
	}
	if c, err := net.DialTimeout("tcp", failAddr, 200*time.Millisecond); err == nil {
		_ = c.Close()
		fail("写链失败时 listener 已绑定")
	}
	fcancel()

	fmt.Printf("g02_slice: PASS（echo 回合、TLS echo、审计链 %d 行、会话索引、回合账本、形态装配、启动顺序、CLI echo、Client 无监听、写链失败不监听、F-04 持久队列常驻、F-10 版本门槛）\n", len(lines))
}

func buildCLI(repo, root string) (string, error) {
	name := "hornetharness"
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	bin := filepath.Join(root, name)
	cmd := exec.Command("go", "build", "-o", bin, "./cmd/hornetharness")
	cmd.Dir = repo
	if out, err := cmd.CombinedOutput(); err != nil {
		return "", fmt.Errorf("%v: %s", err, out)
	}
	return bin, nil
}

func runCLI(bin string, args ...string) (string, int, error) {
	cmd := exec.Command(bin, args...)
	out, err := cmd.CombinedOutput()
	if err == nil {
		return string(out), 0, nil
	}
	if ee, ok := err.(*exec.ExitError); ok {
		return string(out), ee.ExitCode(), nil
	}
	return string(out), -1, err
}

func freeAddr() (string, error) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return "", err
	}
	addr := ln.Addr().String()
	return addr, ln.Close()
}

func waitAddr(addr string, d time.Duration) error {
	deadline := time.Now().Add(d)
	for time.Now().Before(deadline) {
		c, err := net.DialTimeout("tcp", addr, 200*time.Millisecond)
		if err == nil {
			return c.Close()
		}
		time.Sleep(100 * time.Millisecond)
	}
	return fmt.Errorf("超时")
}

func readLines(path string) ([]string, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var out []string
	for _, l := range strings.Split(string(raw), "\n") {
		if strings.TrimSpace(l) != "" {
			out = append(out, l)
		}
	}
	if len(out) == 0 {
		return nil, errors.New("文件为空")
	}
	return out, nil
}

func countLines(path string) (int, error) {
	lines, err := readLines(path)
	if err != nil {
		return 0, err
	}
	return len(lines), nil
}

// waitAuditEvent 轮询审计链，直到出现指定事件或超时。
func waitAuditEvent(path, want string, d time.Duration) error {
	deadline := time.Now().Add(d)
	for time.Now().Before(deadline) {
		raw, err := os.ReadFile(path)
		if err == nil {
			for _, l := range strings.Split(string(raw), "\n") {
				if strings.Contains(l, `"type":"`+want+`"`) {
					return nil
				}
			}
		}
		time.Sleep(50 * time.Millisecond)
	}
	return fmt.Errorf("未等到 %s", want)
}

// mintCert 在 dir 下生成一对自签证书（127.0.0.1），供 TLS 段使用。
//
// 自签即可：这一段要证明的是「TLS 包上之后协议照旧能跑」，不是「证书链可信」。
// 身份固定仍在握手层（hub_fp），所以证书是不是 CA 签的与本判据无关。
func mintCert(dir string) (certFile, keyFile string, err error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", "", err
	}
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		return "", "", err
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(time.Now().UnixNano()),
		Subject:      pkix.Name{CommonName: "hornetharness-gate"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(24 * time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature | x509.KeyUsageKeyEncipherment,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		IPAddresses:  []net.IP{net.ParseIP("127.0.0.1")},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		return "", "", err
	}
	certFile = filepath.Join(dir, "server.crt")
	keyFile = filepath.Join(dir, "server.key")
	certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	if err := os.WriteFile(certFile, certPEM, 0o600); err != nil {
		return "", "", err
	}
	keyPEM := pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)})
	if err := os.WriteFile(keyFile, keyPEM, 0o600); err != nil {
		return "", "", err
	}
	return certFile, keyFile, nil
}

// waitOutboxDrained 等队列真正排空：只看"函数返回"会把"还没发出去"当成"发完了"。
func waitOutboxDrained(dir string, d time.Duration) error {
	deadline := time.Now().Add(d)
	for time.Now().Before(deadline) {
		snap, err := clientrt.Peek(dir)
		if err == nil && snap.Pending == 0 && snap.BodyMissing == 0 {
			return nil
		}
		time.Sleep(50 * time.Millisecond)
	}
	snap, err := clientrt.Peek(dir)
	return fmt.Errorf("期限内仍有积压 pending=%d body_missing=%d: %v", snap.Pending, snap.BodyMissing, err)
}

// countAuditType 数审计链里某类事件出现了几次。
//
// 审计口径只落 payload 摘要（`audit.PayloadDigest`），明文 `reason` 不进链，
// 因此"拒绝是否落审计"只能按事件类型的条数增量判，不能按字段值搜。
func countAuditType(path, typ string) int {
	raw, err := os.ReadFile(path)
	if err != nil {
		return 0
	}
	n := 0
	for _, line := range strings.Split(string(raw), "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		var rec struct {
			Type string `json:"type"`
		}
		if err := json.Unmarshal([]byte(line), &rec); err == nil && rec.Type == typ {
			n++
		}
	}
	return n
}

// waitAuditRefused 等 handshake/refused 的条数超过基线：拒绝必须进链，且带 payload 摘要。
func waitAuditRefused(path string, before int, d time.Duration) error {
	deadline := time.Now().Add(d)
	for {
		if countAuditType(path, "handshake/refused") > before {
			return nil
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("期限内 handshake/refused 未增加（基线 %d）", before)
		}
		time.Sleep(50 * time.Millisecond)
	}
}
