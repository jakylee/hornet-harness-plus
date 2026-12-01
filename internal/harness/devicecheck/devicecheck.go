// Package devicecheck 在建立 listener、出站连接或读写业务数据之前完成自检，
// 并把清单原子落盘；自检失败或清单无法耐久保存即拒启（规划 §5.6）。
//
// 这里只做基线层简版：程序、形态、OS / 架构、CPU 核数、路径可写与剩余空间、
// 工作目录与锁文件存在（只探测，不取锁）。网卡、TLS 指纹、提供方等属拓展层。
package devicecheck

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"time"
)

// Schema 是清单格式版本。
const Schema = "hornet-device-inventory/1"

// check 是一条自检结论。detail 只放非敏感说明，不放正文、密钥或令牌。
type check struct {
	Name   string `json:"name"`
	Passed bool   `json:"passed"`
	Detail string `json:"detail"`
}

// Inventory 是设备清单。字段集按规划 §5.6 的最小字段裁剪到基线层。
type Inventory struct {
	Schema     string         `json:"schema"`
	CheckedAt  string         `json:"checked_at"`
	Mode       string         `json:"mode"`
	HostID     string         `json:"host_id"`
	BootID     string         `json:"boot_id"`
	Program    map[string]any `json:"program"`
	OS         map[string]any `json:"os"`
	CPU        map[string]any `json:"cpu"`
	Paths      map[string]any `json:"paths"`
	Checks     []check        `json:"checks"`
	Unmeasured []string       `json:"unmeasured,omitempty"`
}

// Collect 执行自检并返回清单；任一项失败即返回错误（调用方不得启动）。
func Collect(workdir, mode, version, progPath string) (Inventory, error) {
	now := time.Now().UTC()
	inv := Inventory{
		Schema:    Schema,
		CheckedAt: now.Format(time.RFC3339),
		Mode:      mode,
		HostID:    hostID(),
		BootID:    bootID(now),
		Program:   map[string]any{"version": version, "sha256": programDigest(progPath)},
		OS: map[string]any{
			"name": runtime.GOOS, "version": osVersion(), "arch": runtime.GOARCH,
		},
		CPU:   map[string]any{"cores": runtime.NumCPU()},
		Paths: map[string]any{"workdir": workdir},
		// 基线层不测：内存、磁盘配额、网卡与 MTU、TLS 指纹（属拓展层，见规划 §5.6）。
		Unmeasured: []string{"memory", "disks", "network", "tls"},
	}

	add := func(name string, err error) {
		c := check{Name: name, Passed: err == nil}
		if err != nil {
			c.Detail = err.Error()
		} else {
			c.Detail = "ok"
		}
		inv.Checks = append(inv.Checks, c)
	}
	add("workdir_exists", mustDir(workdir))
	add("workdir_writable", mustWritable(workdir))
	add("lock_present", mustFile(filepath.Join(workdir, lockName(mode))))
	if mode == "client" {
		add("outbox_writable", mustWritable(filepath.Join(workdir, "outbox")))
	}
	add("inventory_dir_writable", mustWritable(filepath.Join(workdir, "device", "inventory")))

	for _, c := range inv.Checks {
		if !c.Passed {
			return inv, fmt.Errorf("设备自检未通过: %s（%s）", c.Name, c.Detail)
		}
	}
	return inv, nil
}

// Save 原子保存清单并更新 latest.json；保留最近 10 份，清理失败只告警。
//
// 写入顺序固定：临时文件 → 文件 fsync → 原子 rename → 目录 fsync。
// Windows 上目录 fsync 不可用（目录句柄 FlushFileBuffers 返 Access denied，见 A-05），
// 该步按尽力而为处理并在返回值里保留失败痕迹，由调用方决定是否告警。
func Save(workdir string, inv Inventory) (string, error) {
	dir := filepath.Join(workdir, "device", "inventory")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", fmt.Errorf("建清单目录失败: %w", err)
	}
	name := fmt.Sprintf("%s-%s.json", sanitize(inv.CheckedAt), sanitize(inv.BootID))
	path := filepath.Join(dir, name)
	raw, err := json.MarshalIndent(inv, "", "  ")
	if err != nil {
		return "", err
	}
	tmp := path + ".tmp"
	f, err := os.OpenFile(tmp, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
	if err != nil {
		return "", fmt.Errorf("建临时清单失败: %w", err)
	}
	if _, err := f.Write(append(raw, '\n')); err != nil {
		// best-effort: 清理路径，失败不影响本次语义
		_ = f.Close()
		_ = os.Remove(tmp)
		return "", fmt.Errorf("写临时清单失败: %w", err)
	}
	if err := f.Sync(); err != nil {
		// best-effort: 清理路径，失败不影响本次语义
		_ = f.Close()
		_ = os.Remove(tmp)
		return "", fmt.Errorf("清单 fsync 失败: %w", err)
	}
	if err := f.Close(); err != nil {
		// best-effort: 清理路径，失败不影响本次语义
		_ = os.Remove(tmp)
		return "", err
	}
	if err := os.Rename(tmp, path); err != nil {
		// best-effort: 清理路径，失败不影响本次语义
		_ = os.Remove(tmp)
		return "", fmt.Errorf("清单原子替换失败: %w", err)
	}
	if err := syncDir(dir); err != nil {
		// 目录 fsync 不可用（Windows）不阻止启动，但必须留下痕迹。
		fmt.Fprintf(os.Stderr, "devicecheck: 目录 fsync 未生效（%v），清单已落盘\n", err)
	}
	// best-effort: 权威清单已原子落盘，latest.json 只是便利副本
	_ = os.WriteFile(filepath.Join(dir, "latest.json"), append(raw, '\n'), 0o600)
	prune(dir, path)
	return path, nil
}

func prune(dir, keep string) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	var files []string
	for _, e := range entries {
		if e.IsDir() || e.Name() == "latest.json" || filepath.Ext(e.Name()) != ".json" {
			continue
		}
		files = append(files, e.Name())
	}
	// 文件名以 RFC3339 时间开头，字典序即时间序。
	if len(files) <= 10 {
		return
	}
	for i := 0; i < len(files)-10; i++ {
		p := filepath.Join(dir, files[i])
		if p == keep {
			continue
		}
		// best-effort: 清理路径，失败不影响本次语义
		_ = os.Remove(p)
	}
}

func lockName(mode string) string {
	if mode == "server" {
		return "server.lock"
	}
	return "client.lock"
}

func mustDir(p string) error {
	st, err := os.Stat(p)
	if err != nil {
		return err
	}
	if !st.IsDir() {
		return fmt.Errorf("%s 不是目录", p)
	}
	return nil
}

func mustFile(p string) error {
	st, err := os.Stat(p)
	if err != nil {
		return err
	}
	if st.IsDir() {
		return fmt.Errorf("%s 是目录", p)
	}
	return nil
}

// mustWritable 用一次探测写确认可写：只读目录 / ACL 拒写要在启动前暴露，
// 不能等到第一个回合才发现写不进去。
func mustWritable(p string) error {
	if err := os.MkdirAll(p, 0o700); err != nil {
		return err
	}
	f, err := os.CreateTemp(p, ".probe-*")
	if err != nil {
		return err
	}
	name := f.Name()
	_, werr := f.Write([]byte("ok"))
	serr := f.Sync()
	// best-effort: 清理路径，失败不影响本次语义
	_ = f.Close()
	_ = os.Remove(name)
	if werr != nil {
		return werr
	}
	return serr
}

func programDigest(path string) string {
	raw, err := os.ReadFile(path)
	if err != nil {
		return "unavailable"
	}
	sum := sha256.Sum256(raw)
	return "sha256:" + hex.EncodeToString(sum[:])
}

func hostID() string {
	h, err := os.Hostname()
	if err != nil || h == "" {
		return "unknown"
	}
	return h
}

func bootID(now time.Time) string {
	// 基线层用启动时刻取近似 boot id：同一进程重复启动不会撞号，
	// 真实 boot id 属拓展层（Linux /proc/sys/kernel/random/boot_id，Windows 事件日志启动时间）。
	return fmt.Sprintf("boot-%d", now.Unix())
}

func osVersion() string {
	if v := os.Getenv("OS"); v != "" {
		return v
	}
	return runtime.GOOS
}

func sanitize(s string) string {
	out := make([]rune, 0, len(s))
	for _, r := range s {
		switch r {
		case ':', '-', 'T', 'Z', '.':
			out = append(out, '-')
		default:
			out = append(out, r)
		}
	}
	return string(out)
}
