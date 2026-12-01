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
	"math/big"
	"net"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/jakylee/hornet-harness-plus/internal/basecopy/l2/admin"
	"github.com/jakylee/hornet-harness-plus/internal/harness/app"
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
	fmt.Printf("g02_slice: PASS（echo 回合、TLS echo 回合、审计链 %d 行、会话索引、回合账本、形态装配、启动顺序）\n", len(lines))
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