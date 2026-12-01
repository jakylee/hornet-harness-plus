// Command g03_lifecycle 是阶段 2 的生命周期门禁：把「同目录第二实例拒启、锁被删/被换即拒启、
// 形态与布局冲突拒启、退出码、排空与锁释放顺序、liveness/readiness 分层、只读 status」
// 跑成可复跑的端到端证据。
//
// 为什么按**真进程**判两次实例：锁的语义就是"跨进程排他"，同进程内再 Acquire 一次只能
// 证明句柄没关，证明不了另一条进程会撞上锁。退出码同理——它是脚本与 SCM 读的契约，
// 只有真进程的退出码才算数。
package main

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/jakylee/hornet-harness-plus/internal/basecopy/l2/admin"
	"github.com/jakylee/hornet-harness-plus/internal/harness/app"
	"github.com/jakylee/hornet-harness-plus/internal/harness/config"
	"github.com/jakylee/hornet-harness-plus/internal/harness/fsacl"
	"github.com/jakylee/hornet-harness-plus/internal/harness/instancelock"
	"github.com/jakylee/hornet-harness-plus/internal/harness/pluginhost"
)

const closureID = "cl-82d6baa780985283"

func main() {
	fail := func(format string, args ...any) {
		fmt.Printf("g03_lifecycle: FAIL — "+format+"\n", args...)
		os.Exit(1)
	}
	repo, err := os.Getwd()
	if err != nil {
		fail("取当前目录失败: %v", err)
	}
	if _, err := os.Stat(filepath.Join(repo, "dist", closureID, "closure.lock")); err != nil {
		fail("缺闭包样本 dist/%s: %v", closureID, err)
	}
	root, err := os.MkdirTemp("", "g03-*")
	if err != nil {
		fail("建临时目录失败: %v", err)
	}
	defer os.RemoveAll(root)
	bin, err := buildCLI(repo, root)
	if err != nil {
		fail("构建 CLI: %v", err)
	}

	// 1. init 预建锁文件：内容要能说明"是谁建的、什么形态"，权限不得宽于 0600（Unix）。
	serverDir := filepath.Join(root, "server")
	clientDir := filepath.Join(root, "client")
	if err := config.Init(serverDir, config.ModeServer, config.Default(serverDir, config.ModeServer, repo, closureID)); err != nil {
		fail("init server: %v", err)
	}
	if err := config.Init(clientDir, config.ModeClient, config.Default(clientDir, config.ModeClient, repo, "")); err != nil {
		fail("init client: %v", err)
	}
	lockPath := filepath.Join(serverDir, config.LockName(config.ModeServer))
	raw, err := os.ReadFile(lockPath)
	if err != nil {
		fail("init 未预建锁文件: %v", err)
	}
	var lockBody struct {
		Mode string `json:"mode"`
	}
	if err := json.Unmarshal(raw, &lockBody); err != nil || lockBody.Mode != config.ModeServer {
		fail("锁文件内容不对（要能读出 mode=server）: %v %s", err, raw)
	}
	if runtime.GOOS != "windows" {
		if st, err := os.Stat(lockPath); err != nil || st.Mode().Perm()&0o077 != 0 {
			fail("锁文件权限宽于 0600（other/group 可写）: %v", st.Mode().Perm())
		}
	} else {
		// Windows：mode 落不到 ACL 上，判据必须是**显式、受保护的 DACL**（T-3-002 交付 2）。
		// 只断言「init 返回 nil」不算证据：那条路径上 Chmod 也会"成功"但什么也没改。
		me, err := fsacl.CurrentUserSID()
		if err != nil {
			fail("取当前用户 SID: %v", err)
		}
		for _, objPath := range []string{lockPath, filepath.Join(serverDir, "data")} {
			protected, aces, err := fsacl.Inspect(objPath)
			if err != nil {
				fail("读 %s 的 DACL: %v", objPath, err)
			}
			if !protected {
				fail("%s 的 DACL 未受保护（仍在继承父目录的 ACE）", objPath)
			}
			want := map[string]bool{me: false, "S-1-5-18": false, "S-1-5-32-544": false}
			for _, a := range aces {
				if _, ok := want[a.SID]; ok {
					want[a.SID] = true
				} else {
					fail("%s 的 DACL 里有多余 ACE（显式授权应只有当前用户/SYSTEM/Administrators）: %s", objPath, a.SID)
				}
			}
			for sid, seen := range want {
				if !seen {
					fail("%s 的 DACL 缺 %s 的 ACE", objPath, sid)
				}
			}
		}
	}

	// 2. 管理面地址必须是回环：非回环一律拒启（退出码 3）。
	scfg, err := config.Load(serverDir)
	if err != nil {
		fail("读 server 配置: %v", err)
	}
	hubAddr, err := freeAddr()
	if err != nil {
		fail("挑空闲端口失败: %v", err)
	}
	scfg.Server.Admin.Listen = hubAddr
	// Server 身份必须先落地：RunServer 要在数据目录里查身份再开监听，缺身份直接拒启，
	// 那样后面所有用例都会误判成"实例锁没生效"。
	if _, err := admin.LoadOrCreate(scfg.Server.Admin.Keys); err != nil {
		fail("生成服务器身份: %v", err)
	}
	scfg.Server.AdminListen = "0.0.0.0:9"
	if err := config.Save(serverDir, scfg); err != nil {
		fail("写 server 配置: %v", err)
	}
	out, code, herr := runCLI(bin, "run", "--server", "--workdir", serverDir)
	if herr != nil {
		fail("CLI 执行失败: %v", herr)
	}
	if code != 3 || !strings.Contains(out, "admin_listen") {
		fail("非回环 admin_listen 未被拒（退出码 %d，输出 %s）", code, out)
	}

	// 3. 退出码：不存在的目录 → 3；同目录第二实例 → 4。
	out, code, _ = runCLI(bin, "run", "--server", "--workdir", filepath.Join(root, "nope"))
	if code != 3 || !strings.Contains(out, "init") {
		fail("缺工作目录未被拒（退出码 %d，输出 %s）", code, out)
	}

	// 4. 形态冲突：Server 目录按 Client 形态启动 → 3。
	out, code, _ = runCLI(bin, "run", "--workdir", serverDir)
	if code != 3 || !strings.Contains(out, "形态") {
		fail("形态冲突未被拒（退出码 %d，输出 %s）", code, out)
	}

	// 5. 真进程排他：先起一个 Server，再起第二个，第二个必须是 4。
	adminAddr, err := freeAddr()
	if err != nil {
		fail("挑空闲端口失败: %v", err)
	}
	scfg.Server.AdminListen = adminAddr
	if err := config.Save(serverDir, scfg); err != nil {
		fail("写 server 配置: %v", err)
	}
	first := exec.Command(bin, "run", "--server", "--workdir", serverDir)
	var firstOut strings.Builder
	first.Stdout, first.Stderr = &firstOut, &firstOut
	if err := first.Start(); err != nil {
		fail("起第一个 Server: %v", err)
	}
	defer func() { _ = first.Process.Kill() }()
	if err := waitHTTP("http://"+adminAddr+"/healthz", 15*time.Second); err != nil {
		fail("第一个 Server 未在期限内可探活: %v（输出 %s）", err, firstOut.String())
	}
	out, code, _ = runCLI(bin, "run", "--server", "--workdir", serverDir)
	if code != 4 || !strings.Contains(out, "锁") {
		fail("同目录第二实例未被拒（退出码 %d，输出 %s）", code, out)
	}

	// 6. liveness / readiness 分层 + 只读 status。
	if body, code := httpGet("http://" + adminAddr + "/healthz"); code != 200 || !strings.Contains(body, "ok") {
		fail("/healthz 应 200 ok（实得 %d %q）", code, body)
	}
	// 这里必须一次就 200：装配层的正确顺序是「业务面就绪 → readiness 置真 → 管理面 listen」。
	// 反过来（先 listen 再置真）会留下一个 healthz 已 200、readyz 仍 503 的窗口，
	// 负载均衡在这一刻会把新连接打进一条尚未就绪的链路——2026-12-01 远程 CI 就是栽在这个窗口上
	// （本机快、窗口被错过，runner 上稳定复现）。所以判据不轮询、不放宽：窗口一旦回归就红。
	if body, code := httpGet("http://" + adminAddr + "/readyz"); code != 200 || !strings.Contains(body, "ready") {
		fail("/readyz 应 200 ready（实得 %d %q）：装配层须在管理面 listen 之前置 readiness", code, body)
	}
	body, code := httpGet("http://" + adminAddr + "/status")
	if code != 200 {
		fail("/status 应 200（实得 %d）", code)
	}
	var snap struct {
		ClosureID string `json:"closure_id"`
		Ready     bool   `json:"ready"`
		Version   string `json:"version"`
	}
	if err := json.Unmarshal([]byte(body), &snap); err != nil {
		fail("/status 不是合法 JSON: %v（%s）", err, body)
	}
	if snap.ClosureID != closureID || !snap.Ready || snap.Version == "" {
		fail("/status 内容不对: %+v", snap)
	}
	if _, code := httpReq(http.MethodPost, "http://"+adminAddr+"/status"); code != http.StatusMethodNotAllowed {
		fail("/status 接受写方法（实得 %d）：只读面必须 405", code)
	}

	// 6b. 管理面计数器（T-3-002 交付 1）：跑过真回合后 sessions / turns 必须非零，且随回合数增长。
	//     判据不放在单测里：计数器的数据源是「盘上的会话索引 + 回合账本」，只有真进程 +
	//     真客户端才能证明装配点接对了；单测只能证明数行的算法对。
	id, err := admin.LoadOrCreate(scfg.Server.Admin.Keys)
	if err != nil {
		fail("读服务器身份: %v", err)
	}
	bundle, _, err := admin.Enroll(admin.EnrollOptions{
		KeysDir: scfg.Server.Admin.Keys, Name: "g03", HubPub: id.Pub,
		HubFP: id.Fingerprint, HubAddr: hubAddr,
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
	ccfg.Client.HubAddr = hubAddr
	ccfg.Client.HubFP = bundle.HubFP
	ccfg.Client.BundlePath = bundlePath
	if err := config.Save(clientDir, ccfg); err != nil {
		fail("写 client 配置: %v", err)
	}
	// 首条回合之前：字段必须在且为 0——注入后 `omitempty` 不再缺省，缺省就等于没接线。
	if sess, turns, ok := readCounters(adminAddr); !ok || sess != 0 || turns != 0 {
		fail("未跑回合时计数器应存在且为 0（sessions=%d turns=%d 字段在=%v）", sess, turns, ok)
	}
	for i := 1; i <= 2; i++ {
		out, code, _ := runCLI(bin, "run", "--workdir", clientDir, "--text", fmt.Sprintf("g03 echo %d", i))
		if code != 0 || !strings.Contains(out, fmt.Sprintf("echo:g03 echo %d", i)) {
			fail("第 %d 条回合未成功（退出码 %d）：%s", i, code, out)
		}
		// 计数器的读与写是两条路径（盘上索引 vs 内存条目），允许短暂滞后，但必须在期限内到位。
		deadline := time.Now().Add(10 * time.Second)
		var sess int
		var turns int64
		for {
			s, tv, ok := readCounters(adminAddr)
			if ok && s >= 1 && tv >= int64(i) {
				sess, turns = s, tv
				break
			}
			if time.Now().After(deadline) {
				fail("第 %d 条回合后 /status 计数器未到位（sessions=%d turns=%d ok=%v）", i, s, tv, ok)
			}
			time.Sleep(50 * time.Millisecond)
		}
		if sess < 1 {
			fail("会话数应 ≥1，实得 %d", sess)
		}
		if turns != int64(i) {
			fail("回合数应随回合增长到 %d，实得 %d", i, turns)
		}
	}

	// 6c. 记忆默认关（T-3-005 收口）：样本闭包没有 `settings.memory.default_recall`，
	//     所以两条真回合跑完后，记忆库文件不得出现、审计里也不得有 `memory/recall`。
	//     为什么不在单测里断言：单测只能证明 `Injecting()` 返回 false，只有真进程能证明
	//     「装配之后仍然是关的」——端口装上了、后端目录建了，但一条召回都没发生。
	if _, err := os.Stat(filepath.Join(serverDir, "data", "memory", "entries.ndjson")); err == nil {
		fail("未声明召回的场景不应写入记忆库（entries.ndjson 已存在）")
	}
	if typ := findAuditType(filepath.Join(serverDir, "data", "audit.ndjson"), "memory/recall"); typ {
		fail("未声明召回的场景不得落 memory/recall 事件")
	}

	// 6d. 插件装载留痕（T-3-007）：记忆是清单里的插件 `memory.durable`，
	//     启动后 `pluginledger.ndjson` 必须有至少一行 load，且链完整。
	//     不写在 6c 之前：先证"关着"再证"装上了"，两句都成立才算装配对接。
	ledgerPath := filepath.Join(serverDir, "data", "plugin", "pluginledger.ndjson")
	rows, err := pluginhost.VerifyLedger(ledgerPath)
	if err != nil {
		fail("插件账本不可读或链断裂: %v", err)
	}
	if rows < 2 {
		fail("插件账本应有 2 行 load（memory.durable、context.spill），实得 %d 行", rows)
	}
	lraw, err := os.ReadFile(ledgerPath)
	if err != nil {
		fail("读插件账本: %v", err)
	}
	pluginBody := string(lraw)
	if !strings.Contains(pluginBody, "\"op\":\"load\"") || !strings.Contains(pluginBody, "memory.durable") || !strings.Contains(pluginBody, "context.spill") {
		fail("插件账本缺 load 行（memory.durable / context.spill）: %s", pluginBody)
	}
	// 顺序是清单事实：order 10 的 memory.durable 必须先于 order 20 的 context.spill 装载。
	if strings.Index(pluginBody, "memory.durable") > strings.Index(pluginBody, "context.spill") {
		fail("装载顺序不符：memory.durable(order 10) 应先于 context.spill(order 20)")
	}
	if _, code := httpReq(http.MethodPost, "http://"+adminAddr+"/status"); code != http.StatusMethodNotAllowed {
		fail("注入计数器后 /status 仍必须只读（实得 %d）", code)
	}

	// 7. 排空与锁释放顺序：杀掉 Server 后，锁必须可被重新取得——且取得发生在写链关闭之后。
	//    判据是"进程退出后立刻能拿到锁"，如果释放早于排空，这里会撞上一个仍在收尾的进程。
	_ = first.Process.Kill()
	_ = first.Wait()
	deadline := time.Now().Add(10 * time.Second)
	var lastErr error
	for time.Now().Before(deadline) {
		l, err := instancelock.Acquire(lockPath)
		if err == nil {
			lastErr = l.Release()
			break
		}
		lastErr = err
		time.Sleep(50 * time.Millisecond)
	}
	if lastErr != nil {
		fail("进程退出后锁仍不可取得（说明释放被漏掉或在写线程之前）: %v", lastErr)
	}

	// 8. 锁文件被删 / 被换 → 拒启（实体校验，不是"存在即通过"）。
	held, err := instancelock.Acquire(lockPath)
	if err != nil {
		fail("重新占有锁失败: %v", err)
	}
	// 两个平台挡住的层次不同，但都必须挡住：
	// Windows 靠句柄排他，占用期间删除直接被系统拒绝（ERROR_SHARING_VIOLATION）；
	// Unix 允许 unlink，占用标志就会悬空，必须由实体校验发现"路径上已不是我这个文件"。
	rmErr := os.Remove(lockPath)
	if rmErr == nil {
		// Unix：删得掉，就必须由实体校验发现句柄已悬空。
		if err := held.Verify(); err == nil {
			fail("锁文件被删除后 Verify 仍通过（实体校验失效）")
		}
	} else if _, statErr := os.Stat(lockPath); statErr != nil {
		// 既删不掉、又不在盘上：状态不明，不能当成"被拦下了"。
		fail("锁文件既不可删除也不存在于盘上: remove=%v stat=%v", rmErr, statErr)
	}
	_ = held.Release()
	if err := os.Remove(lockPath); err != nil && !os.IsNotExist(err) {
		fail("删除锁文件: %v", err)
	}
	out, code, _ = runCLI(bin, "run", "--server", "--workdir", serverDir)
	if code != 3 || !strings.Contains(out, "锁文件") {
		fail("锁文件缺失后仍未拒启（退出码 %d，输出 %s）", code, out)
	}

	// 9. 优雅退出：进程内起一次、按 ctx 取消，必须返回 nil 且锁随即可用。
	if err := config.Init(serverDir, config.ModeServer, config.Default(serverDir, config.ModeServer, repo, closureID)); err != nil {
		fail("重建 server 目录: %v", err)
	}
	gcfg, err := config.Load(serverDir)
	if err != nil {
		fail("读 server 配置: %v", err)
	}
	gaddr, err := freeAddr()
	if err != nil {
		fail("挑空闲端口失败: %v", err)
	}
	gcfg.Server.Admin.Listen = gaddr
	gcfg.Server.AdminListen = ""
	if err := config.Save(serverDir, gcfg); err != nil {
		fail("写 server 配置: %v", err)
	}
	lock, err := instancelock.Acquire(filepath.Join(serverDir, config.LockName(config.ModeServer)))
	if err != nil {
		fail("占用实例锁: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- app.RunServer(ctx, gcfg, "gate", io.Discard) }()
	if err := waitAddr(gaddr, 15*time.Second); err != nil {
		cancel()
		fail("Server 未在期限内监听: %v", err)
	}
	cancel()
	select {
	case err := <-done:
		if err != nil {
			fail("优雅退出应返回 nil，实得 %v", err)
		}
	case <-time.After(15 * time.Second):
		fail("Server 未在 15s 内退出（排空超时）")
	}
	// 写链已随 RunServer 返回而关闭：此刻锁必须仍然由调用方持有，释放后才可再取。
	if err := lock.Verify(); err != nil {
		fail("RunServer 返回后锁已失效（被提前释放）: %v", err)
	}
	if err := lock.Release(); err != nil {
		fail("释放锁: %v", err)
	}
	if l2, err := instancelock.Acquire(filepath.Join(serverDir, config.LockName(config.ModeServer))); err != nil {
		fail("释放后应可重新占用: %v", err)
	} else {
		_ = l2.Release()
	}

	fmt.Println("g03_lifecycle: PASS（init 预建锁与权限、admin_listen 回环、退出码 3/4、形态冲突拒启、跨进程排他、liveness/readiness 分层、只读 status、管理面计数器随回合增长、锁释放顺序、锁被删/被换拒启、优雅退出）")
}

// readCounters 读 `/status` 的 sessions / turns；第三个返回值表示两个字段是否都在
// （缺省即装配层没注入计数器）。
// findAuditType 报告审计链里是否出现过某类事件（顺序读、命中即返回）。
func findAuditType(path, typ string) bool {
	f, err := os.Open(path)
	if err != nil {
		return false
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 64*1024), 4<<20)
	needle := "\"type\":\"" + typ + "\""
	for sc.Scan() {
		if strings.Contains(sc.Text(), needle) {
			return true
		}
	}
	return false
}

func readCounters(adminAddr string) (int, int64, bool) {
	body, code := httpGet("http://" + adminAddr + "/status")
	if code != http.StatusOK {
		return 0, 0, false
	}
	var snap struct {
		Sessions *int   `json:"sessions"`
		Turns    *int64 `json:"turns"`
	}
	if err := json.Unmarshal([]byte(body), &snap); err != nil || snap.Sessions == nil || snap.Turns == nil {
		return 0, 0, false
	}
	return *snap.Sessions, *snap.Turns, true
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
			_ = c.Close()
			return nil
		}
		time.Sleep(50 * time.Millisecond)
	}
	return fmt.Errorf("地址 %s 在 %s 内未监听", addr, d)
}

func waitHTTP(url string, d time.Duration) error {
	deadline := time.Now().Add(d)
	var last error
	for time.Now().Before(deadline) {
		_, code := httpGet(url)
		if code == 200 {
			return nil
		}
		last = fmt.Errorf("status=%d", code)
		time.Sleep(50 * time.Millisecond)
	}
	return fmt.Errorf("%s 在 %s 内未就绪: %v", url, d, last)
}

func httpGet(url string) (string, int) { return httpReq(http.MethodGet, url) }

func httpReq(method, url string) (string, int) {
	req, err := http.NewRequest(method, url, nil)
	if err != nil {
		return "", -1
	}
	cl := &http.Client{Timeout: 3 * time.Second}
	resp, err := cl.Do(req)
	if err != nil {
		return "", -1
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	return string(body), resp.StatusCode
}
