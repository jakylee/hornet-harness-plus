//go:build windows

// Command winlock 是阶段 0 的 Windows 实例锁 spike（F-06、D-06）。
//
// 它只回答四个问题，不进入生产代码：
//  1. CreateFile(share=0) 能否阻止第二实例打开同一锁文件；
//  2. 持锁期间删除 / 重命名 / 替换是否被拒绝；
//  3. 卷序列号与文件索引能否读出；
//  4. 锁文件被替换后，路径重新打开能否识别出不同对象。
//
// 运行：go run ./tools/spike/winlock/main.go
package main

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"syscall"
	"time"
)

type result struct {
	Check    string `json:"check"`
	Passed   bool   `json:"passed"`
	Detail   string `json:"detail"`
	Errno    string `json:"errno,omitempty"`
	Expected string `json:"expected,omitempty"`
}

type identity struct {
	VolumeSerial uint32 `json:"volume_serial"`
	FileIndexHi  uint32 `json:"file_index_high"`
	FileIndexLo  uint32 `json:"file_index_low"`
}

func main() {
	dir, err := os.MkdirTemp("", "hornet-winlock-*")
	if err != nil {
		fatal("创建临时目录失败: %v", err)
	}
	defer os.RemoveAll(dir)

	lockPath := filepath.Join(dir, "server.lock")
	if err := os.WriteFile(lockPath, []byte("hornet-harness-lock\n"), 0o600); err != nil {
		fatal("创建锁文件失败: %v", err)
	}

	var results []result

	// 1. 独占打开。
	h, err := openExclusive(lockPath)
	if err != nil {
		fatal("首次独占打开失败: %v", err)
	}
	results = append(results, result{
		Check:  "exclusive_open_first",
		Passed: true,
		Detail: lockPath,
	})

	// 2. 第二实例必须失败。
	h2, err := openExclusive(lockPath)
	if err == nil {
		syscall.CloseHandle(h2)
		results = append(results, result{
			Check:    "second_instance_refused",
			Passed:   false,
			Detail:   "第二实例打开了同一锁文件",
			Expected: "sharing violation",
		})
	} else {
		results = append(results, result{
			Check:    "second_instance_refused",
			Passed:   true,
			Detail:   err.Error(),
			Errno:    errnoOf(err),
			Expected: "sharing violation",
		})
	}

	// 3. 持锁期间删除 / 重命名必须失败。
	if err := os.Remove(lockPath); err != nil {
		results = append(results, result{Check: "delete_while_locked_refused", Passed: true, Detail: err.Error(), Errno: errnoOf(err)})
	} else {
		results = append(results, result{Check: "delete_while_locked_refused", Passed: false, Detail: "持锁期间删除成功"})
	}
	if err := os.Rename(lockPath, lockPath+".moved"); err != nil {
		results = append(results, result{Check: "rename_while_locked_refused", Passed: true, Detail: err.Error(), Errno: errnoOf(err)})
	} else {
		results = append(results, result{Check: "rename_while_locked_refused", Passed: false, Detail: "持锁期间重命名成功"})
	}

	// 4. 卷序列号与文件索引。
	before, err := handleIdentity(h)
	if err != nil {
		results = append(results, result{Check: "identity_readable", Passed: false, Detail: err.Error()})
	} else {
		results = append(results, result{
			Check:  "identity_readable",
			Passed: before.VolumeSerial != 0 || before.FileIndexLo != 0 || before.FileIndexHi != 0,
			Detail: fmt.Sprintf("%+v", before),
		})
	}

	// 5. 释放后替换文件，路径重新打开必须得到不同对象。
	syscall.CloseHandle(h)
	time.Sleep(20 * time.Millisecond)
	if err := os.Remove(lockPath); err != nil {
		results = append(results, result{Check: "delete_after_unlock", Passed: false, Detail: err.Error()})
	} else if err := os.WriteFile(lockPath, []byte("replacement\n"), 0o600); err != nil {
		results = append(results, result{Check: "replace_after_unlock", Passed: false, Detail: err.Error()})
	} else {
		h3, err := openExclusive(lockPath)
		if err != nil {
			results = append(results, result{Check: "replace_detected", Passed: false, Detail: "替换后无法打开: " + err.Error()})
		} else {
			after, ierr := handleIdentity(h3)
			syscall.CloseHandle(h3)
			if ierr != nil {
				results = append(results, result{Check: "replace_detected", Passed: false, Detail: ierr.Error()})
			} else {
				same := before.VolumeSerial == after.VolumeSerial &&
					before.FileIndexHi == after.FileIndexHi &&
					before.FileIndexLo == after.FileIndexLo
				results = append(results, result{
					Check:    "replace_detected",
					Passed:   !same,
					Detail:   fmt.Sprintf("before=%+v after=%+v", before, after),
					Expected: "identity differs",
				})
			}
		}
	}

	failed := 0
	for _, r := range results {
		if !r.Passed {
			failed++
		}
	}
	out := map[string]any{
		"spike":    "winlock",
		"fork":     "F-06",
		"platform": "windows",
		"passed":   failed == 0,
		"failed":   failed,
		"results":  results,
	}
	enc := json.NewEncoder(os.Stdout)
	enc.SetIndent("", "  ")
	_ = enc.Encode(out)
	if failed != 0 {
		os.Exit(1)
	}
}

func openExclusive(path string) (syscall.Handle, error) {
	p, err := syscall.UTF16PtrFromString(path)
	if err != nil {
		return syscall.InvalidHandle, err
	}
	return syscall.CreateFile(
		p,
		syscall.GENERIC_READ|syscall.GENERIC_WRITE,
		0, // share=0：不共享读 / 写 / 删除
		nil,
		syscall.OPEN_ALWAYS,
		syscall.FILE_ATTRIBUTE_NORMAL,
		0,
	)
}

func handleIdentity(h syscall.Handle) (identity, error) {
	var info syscall.ByHandleFileInformation
	if err := syscall.GetFileInformationByHandle(h, &info); err != nil {
		return identity{}, err
	}
	return identity{
		VolumeSerial: info.VolumeSerialNumber,
		FileIndexHi:  info.FileIndexHigh,
		FileIndexLo:  info.FileIndexLow,
	}, nil
}

func errnoOf(err error) string {
	if pe, ok := err.(*os.PathError); ok {
		if e, ok := pe.Err.(syscall.Errno); ok {
			return fmt.Sprintf("%d", e)
		}
	}
	if e, ok := err.(syscall.Errno); ok {
		return fmt.Sprintf("%d", e)
	}
	return ""
}

func fatal(format string, args ...any) {
	fmt.Fprintf(os.Stderr, format+"\n", args...)
	os.Exit(2)
}
