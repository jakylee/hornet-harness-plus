//go:build linux

// Command unixlock 是阶段 0 的 Unix 实例锁 spike（F-06）。
//
// 它验证：flock 独占、第二实例拒绝、fstat(fd) 与 stat(path) 的设备号 / inode 比对，
// 以及删除 / 替换锁文件后路径不再指向同一对象。Unix 允许 unlink 已打开文件，
// 因此实体校验是必需的，而不是可选的。
//
// 运行：go run ./tools/spike/unixlock/main.go
package main

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"syscall"
)

type result struct {
	Check  string `json:"check"`
	Passed bool   `json:"passed"`
	Detail string `json:"detail"`
}

func main() {
	dir, err := os.MkdirTemp("", "hornet-unixlock-*")
	if err != nil {
		fatal("创建临时目录失败: %v", err)
	}
	defer os.RemoveAll(dir)

	lockPath := filepath.Join(dir, "server.lock")
	if err := os.WriteFile(lockPath, []byte("hornet-harness-lock\n"), 0o600); err != nil {
		fatal("创建锁文件失败: %v", err)
	}

	var results []result

	f, err := openAndLock(lockPath)
	if err != nil {
		fatal("首次取锁失败: %v", err)
	}
	results = append(results, result{Check: "exclusive_lock_first", Passed: true, Detail: lockPath})

	f2, err := openAndLock(lockPath)
	if err == nil {
		_ = syscall.Flock(int(f2.Fd()), syscall.LOCK_UN)
		_ = f2.Close()
		results = append(results, result{Check: "second_instance_refused", Passed: false, Detail: "第二实例取得同一把锁"})
	} else {
		results = append(results, result{Check: "second_instance_refused", Passed: true, Detail: err.Error()})
	}

	// Unix 允许 unlink / rename 已打开文件；记录事实，并靠实体校验识别替换。
	replaced := filepath.Join(dir, "replacement.lock")
	if err := os.Rename(lockPath, replaced); err != nil {
		results = append(results, result{Check: "rename_while_locked", Passed: false, Detail: err.Error()})
	} else {
		results = append(results, result{Check: "rename_while_locked", Passed: true, Detail: "Unix 允许重命名已打开文件，必须靠实体校验识别"})
		if err := os.WriteFile(lockPath, []byte("replacement\n"), 0o600); err != nil {
			results = append(results, result{Check: "replacement_created", Passed: false, Detail: err.Error()})
		} else {
			fdInfo, err1 := f.Stat()
			pathInfo, err2 := os.Stat(lockPath)
			if err1 != nil || err2 != nil {
				results = append(results, result{Check: "entity_mismatch_detected", Passed: false, Detail: "stat 失败"})
			} else {
				a := fdInfo.Sys().(*syscall.Stat_t)
				b := pathInfo.Sys().(*syscall.Stat_t)
				same := a.Dev == b.Dev && a.Ino == b.Ino
				results = append(results, result{
					Check:  "entity_mismatch_detected",
					Passed: !same,
					Detail: fmt.Sprintf("fd dev/ino=%d/%d path dev/ino=%d/%d", a.Dev, a.Ino, b.Dev, b.Ino),
				})
			}
		}
	}

	_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
	_ = f.Close()

	failed := 0
	for _, r := range results {
		if !r.Passed {
			failed++
		}
	}
	enc := json.NewEncoder(os.Stdout)
	enc.SetIndent("", "  ")
	_ = enc.Encode(map[string]any{
		"spike":    "unixlock",
		"fork":     "F-06",
		"platform": "linux",
		"passed":   failed == 0,
		"failed":   failed,
		"results":  results,
	})
	if failed != 0 {
		os.Exit(1)
	}
}

func openAndLock(path string) (*os.File, error) {
	f, err := os.OpenFile(path, os.O_RDWR, 0)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		_ = f.Close()
		return nil, err
	}
	return f, nil
}

func fatal(format string, args ...any) {
	fmt.Fprintf(os.Stderr, format+"\n", args...)
	os.Exit(2)
}
