// Package gateenv 是阶段 3 门禁共用的装配夹具：建工作目录、签发设备身份、起停 Server、
// 跑一条真客户端回合。
//
// 抽出来的原因很实际：G-04 要跑五段场景、G-05 要跑三段，如果每段都复制一遍 60 行装配，
// 「同一个判据在两道门里写法不同」就会先发生。夹具只做装配，不藏判据。
package gateenv

import (
	"bufio"
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/jakylee/hornet-harness-plus/internal/basecopy/l2/admin"
	"github.com/jakylee/hornet-harness-plus/internal/harness/app"
	"github.com/jakylee/hornet-harness-plus/internal/harness/clientrt"
	"github.com/jakylee/hornet-harness-plus/internal/harness/config"
	"github.com/jakylee/hornet-harness-plus/internal/harness/modelgw"
)

// Env 是一套 Server + 若干 Client 的临时部署。
type Env struct {
	Repo      string
	Root      string
	ServerDir string
	Addr      string
	ServerCfg config.Config
	HubPub    ed25519.PublicKey
	HubFP     string

	cancel context.CancelFunc
	errCh  chan error
}

// New 建目录、挑端口、签发 Hub 身份并保存 Server 配置。Client 用 Client() 按需创建。
func New(repo, closureID, root string) (*Env, error) {
	if _, err := os.Stat(filepath.Join(repo, "dist", closureID, "closure.lock")); err != nil {
		return nil, fmt.Errorf("缺闭包样本 dist/%s: %w", closureID, err)
	}
	sd := filepath.Join(root, "server")
	if err := config.Init(sd, config.ModeServer, config.Default(sd, config.ModeServer, repo, closureID)); err != nil {
		return nil, fmt.Errorf("init server: %w", err)
	}
	scfg, err := config.Load(sd)
	if err != nil {
		return nil, err
	}
	addr, err := FreeAddr()
	if err != nil {
		return nil, err
	}
	scfg.Server.Admin.Listen = addr
	if err := config.Save(sd, scfg); err != nil {
		return nil, err
	}
	id, err := admin.LoadOrCreate(scfg.Server.Admin.Keys)
	if err != nil {
		return nil, fmt.Errorf("生成服务器身份: %w", err)
	}
	return &Env{Repo: repo, Root: root, ServerDir: sd, Addr: addr, ServerCfg: scfg, HubPub: id.Pub, HubFP: id.Fingerprint}, nil
}

// Client 建一个客户端工作目录与 bundle，返回指向本 Server 的配置。
func (e *Env) Client(name string) (config.Config, error) {
	cd := filepath.Join(e.Root, "client-"+name)
	if err := config.Init(cd, config.ModeClient, config.Default(cd, config.ModeClient, e.Repo, "")); err != nil {
		return config.Config{}, fmt.Errorf("init client: %w", err)
	}
	bundle, _, err := admin.Enroll(admin.EnrollOptions{
		KeysDir: e.ServerCfg.Server.Admin.Keys, Name: name, HubPub: e.HubPub,
		HubFP: e.HubFP, HubAddr: e.Addr,
	})
	if err != nil {
		return config.Config{}, fmt.Errorf("签发设备身份: %w", err)
	}
	bundlePath := filepath.Join(cd, "bundle.json")
	if err := admin.SaveBundle(bundlePath, bundle); err != nil {
		return config.Config{}, err
	}
	ccfg, err := config.Load(cd)
	if err != nil {
		return config.Config{}, err
	}
	ccfg.Client.HubAddr = e.Addr
	ccfg.Client.HubFP = bundle.HubFP
	ccfg.Client.BundlePath = bundlePath
	if err := config.Save(cd, ccfg); err != nil {
		return config.Config{}, err
	}
	return ccfg, nil
}

// SetServer 改 Server 配置并落盘。
func (e *Env) SetServer(mut func(*config.Config)) error {
	mut(&e.ServerCfg)
	return config.Save(e.ServerDir, e.ServerCfg)
}

// Data 返回 Server 数据目录。
func (e *Env) Data() string { return e.ServerCfg.Server.Admin.Data }

// Start 起 Server 并等到端口可用。`chain` 非空即覆盖由配置推出的提供方链。
func (e *Env) Start(out io.Writer, chain []modelgw.Provider) error {
	ctx, cancel := context.WithCancel(context.Background())
	e.cancel = cancel
	e.errCh = make(chan error, 1)
	go func() { e.errCh <- app.RunServerWith(ctx, e.ServerCfg, "gate", out, app.Options{Chain: chain}) }()
	if err := WaitAddr(e.Addr, 10*time.Second); err != nil {
		cancel()
		return fmt.Errorf("server 未在期限内监听 %s: %w", e.Addr, err)
	}
	return nil
}

// Stop 停 Server 并等它退出。
func (e *Env) Stop() error {
	if e.cancel == nil {
		return nil
	}
	e.cancel()
	e.cancel = nil
	select {
	case err := <-e.errCh:
		return err
	case <-time.After(10 * time.Second):
		return fmt.Errorf("server 未在 10s 内退出")
	}
}

// RunOnce 跑一条一问一答的客户端回合，返回客户端输出。
func RunOnce(cfg config.Config, text string) (string, error) {
	var out strings.Builder
	err := app.RunClient(cfg, text, &out)
	return out.String(), err
}

// RunQueued 用持久队列跑一条，等排空后按停止信号收工；返回客户端输出与最终快照。
//
// 用队列而不是 `RunOnce` 的原因：F-04 的「拒绝不自动重放」只有在队列形态下才可观测
// （条目被移出 / 标记 no_auto_replay），一问一答的客户端跑完就退，看不出这件事。
//
// 入队在这里先做（而不是交给 `RunClientDurable` 的 text 参数）：否则「刚入队」与
// 「首次轮询」会赛跑，轮询可能先看到 pending=0 就直接收工，把没发出去的当成发完了。
func RunQueued(cfg config.Config, text string, d time.Duration) (string, clientrt.Snapshot, error) {
	q, err := clientrt.Open(cfg.Client.OutboxDir, clientrt.DefaultCapacity)
	if err != nil {
		return "", clientrt.Snapshot{}, err
	}
	if text != "" {
		if _, err := q.Append(text); err != nil {
			return "", clientrt.Snapshot{}, err
		}
	}
	if q.Len() == 0 {
		return "", clientrt.Snapshot{}, fmt.Errorf("队列为空，无可发送条目")
	}
	var out strings.Builder
	stop := make(chan struct{})
	errCh := make(chan error, 1)
	go func() { errCh <- app.RunClientDurable(stop, cfg, q, "", &out) }()
	deadline := time.Now().Add(d)
	for time.Now().Before(deadline) {
		snap, perr := clientrt.Peek(cfg.Client.OutboxDir)
		if perr == nil && snap.Pending == 0 {
			break
		}
		time.Sleep(30 * time.Millisecond)
	}
	close(stop)
	runErr := <-errCh
	snap, _ := clientrt.Peek(cfg.Client.OutboxDir)
	return out.String(), snap, runErr
}

// FreeAddr 挑一个空闲回环端口。
func FreeAddr() (string, error) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return "", err
	}
	addr := ln.Addr().String()
	return addr, ln.Close()
}

// WaitAddr 等端口可连。
func WaitAddr(addr string, d time.Duration) error {
	deadline := time.Now().Add(d)
	for time.Now().Before(deadline) {
		c, err := net.DialTimeout("tcp", addr, 200*time.Millisecond)
		if err == nil {
			return c.Close()
		}
		time.Sleep(50 * time.Millisecond)
	}
	return fmt.Errorf("超时")
}

// ReadRows 读 NDJSON 到 []T；文件不存在返回空集，坏行报错。
func ReadRows[T any](path string) ([]T, error) {
	raw, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	sc := bufio.NewScanner(bytes.NewReader(raw))
	sc.Buffer(make([]byte, 0, 64*1024), 4<<20)
	out := []T{}
	n := 0
	for sc.Scan() {
		n++
		b := bytes.TrimSpace(sc.Bytes())
		if len(b) == 0 {
			continue
		}
		var row T
		if err := json.Unmarshal(b, &row); err != nil {
			return nil, fmt.Errorf("%s 第 %d 行不可解: %w", filepath.Base(path), n, err)
		}
		out = append(out, row)
	}
	return out, sc.Err()
}

// CountAuditType 数审计链里某类事件。
func CountAuditType(path, typ string) int {
	rows, err := ReadRows[struct {
		Type string `json:"type"`
	}](path)
	if err != nil {
		return 0
	}
	n := 0
	for _, r := range rows {
		if r.Type == typ {
			n++
		}
	}
	return n
}

// WaitAuditType 等某类事件条数超过基线。
func WaitAuditType(path, typ string, before int, d time.Duration) error {
	deadline := time.Now().Add(d)
	for {
		if CountAuditType(path, typ) > before {
			return nil
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("期限内 %s 未增加（基线 %d）", typ, before)
		}
		time.Sleep(30 * time.Millisecond)
	}
}
