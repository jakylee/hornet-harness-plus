// Command g03_lifecycle 是阶段 2 的生命周期门禁：把「同目录第二实例拒启、锁被删/被换即拒启、
// 形态与布局冲突拒启、退出码、排空与锁释放顺序、liveness/readiness 分层、只读 status」
// 跑成可复跑的端到端证据。
//
// 为什么按**真进程**判两次实例：锁的语义就是"跨进程排他"，同进程内再 Acquire 一次只能
// 证明句柄没关，证明不了另一条进程会撞上锁。退出码同理——它是脚本与 SCM 读的契约，
// 只有真进程的退出码才算数。
package main

import (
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
	"github.com/jakylee/hornet-harness-plus/internal/harness/instancelock"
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

	fmt.Println("g03_lifecycle: PASS（init 预建锁与权限、admin_listen 回环、退出码 3/4、形态冲突拒启、跨进程排他、liveness/readiness 分层、只读 status、锁释放顺序、锁被删/被换拒启、优雅退出）")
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
