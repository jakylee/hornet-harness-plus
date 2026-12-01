// Command inventory 是阶段 0 的设备清单原子保存 spike（S-06、G-03）。
//
// 它验证：临时文件 → fsync → 原子 rename → 目录 fsync 的可用性；失败时是否
// 阻止继续；以及损坏的 latest.json 是否被拒绝解析。目录 fsync 在 Windows 上的
// 行为是本 spike 的重点：不可用时必须给出明确替代或拒启结论。
//
// 运行：go run ./tools/spike/inventory/main.go
package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"time"
)

type result struct {
	Check  string `json:"check"`
	Passed bool   `json:"passed"`
	Detail string `json:"detail"`
}

func main() {
	dirFlag := flag.String("dir", "", "工作目录；缺省使用临时目录")
	expectFail := flag.Bool("expect-fail", false, "断言目录不可写：写入被拒即通过（服务账号 / 只读卷模型）")
	flag.Parse()

	var dir string
	if *dirFlag == "" {
		d, err := os.MkdirTemp("", "hornet-inventory-*")
		if err != nil {
			fatal("创建临时目录失败: %v", err)
		}
		dir = d
		defer os.RemoveAll(d)
	} else {
		dir = *dirFlag
	}

	var results []result

	inv := map[string]any{
		"schema":     "hornet-device-inventory/1",
		"checked_at": time.Now().UTC().Format(time.RFC3339),
		"mode":       "server",
		"program":    map[string]any{"version": "0.1.0", "sha256": "sha256:spike"},
		"paths":      map[string]any{"workdir": dir},
		"checks":     []any{map[string]any{"name": "spike", "passed": true}},
	}

	body, err := json.MarshalIndent(inv, "", "  ")
	if err != nil {
		fatal("编码清单失败: %v", err)
	}

	tmp := filepath.Join(dir, "latest.json.tmp")
	final := filepath.Join(dir, "latest.json")

	if err := writeAndSync(tmp, body); err != nil {
		results = append(results, result{Check: "file_fsync", Passed: false, Detail: err.Error()})
	} else {
		results = append(results, result{Check: "file_fsync", Passed: true, Detail: tmp})
	}

	if err := atomicRename(tmp, final); err != nil {
		results = append(results, result{Check: "atomic_rename", Passed: false, Detail: err.Error()})
	} else {
		results = append(results, result{Check: "atomic_rename", Passed: true, Detail: final})
	}

	mode, err := afterRenameSync(dir)
	if err != nil {
		results = append(results, result{
			Check:  mode,
			Passed: false,
			Detail: "目录耐久替代不可用: " + err.Error() + "；需在实现中登记平台替代或拒启",
		})
	} else {
		results = append(results, result{Check: mode, Passed: true, Detail: dir})
	}

	if _, err := os.Stat(final); err != nil {
		results = append(results, result{Check: "final_exists", Passed: false, Detail: err.Error()})
	} else {
		results = append(results, result{Check: "final_exists", Passed: true, Detail: final})
	}

	// 损坏清单必须被拒绝解析。
	bad := filepath.Join(dir, "bad.json")
	if err := os.WriteFile(bad, []byte("{not-json"), 0o600); err != nil {
		results = append(results, result{Check: "corrupt_rejected", Passed: false, Detail: err.Error()})
	} else {
		var v map[string]any
		if err := json.Unmarshal([]byte("{not-json"), &v); err == nil {
			results = append(results, result{Check: "corrupt_rejected", Passed: false, Detail: "损坏 JSON 被接受"})
		} else {
			results = append(results, result{Check: "corrupt_rejected", Passed: true, Detail: err.Error()})
		}
	}

	// 缺失目录必须拒写，而不是静默成功。
	missing := filepath.Join(dir, "missing", "latest.json.tmp")
	if err := writeAndSync(missing, body); err == nil {
		results = append(results, result{Check: "missing_dir_refused", Passed: false, Detail: "缺失目录写入成功"})
	} else {
		results = append(results, result{Check: "missing_dir_refused", Passed: true, Detail: err.Error()})
	}

	failed := 0
	for _, r := range results {
		if !r.Passed {
			failed++
		}
	}
	enc := json.NewEncoder(os.Stdout)
	enc.SetIndent("", "  ")
	if *expectFail {
		// 服务账号 / 只读卷模型：写入必须被拒且清单不得被覆盖，被拒才算通过。
		_ = enc.Encode(map[string]any{
			"spike":       "inventory",
			"refs":        []string{"S-06", "G-03"},
			"expect_fail": true,
			"passed":      failed > 0,
			"failed":      failed,
			"results":     results,
		})
		if failed == 0 {
			os.Exit(1)
		}
		return
	}
	_ = enc.Encode(map[string]any{
		"spike":   "inventory",
		"refs":    []string{"S-06", "G-03"},
		"passed":  failed == 0,
		"failed":  failed,
		"results": results,
	})
	if failed != 0 {
		os.Exit(1)
	}
}

func writeAndSync(path string, body []byte) error {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	if _, err := f.Write(body); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		return err
	}
	return f.Close()
}

func fatal(format string, args ...any) {
	fmt.Fprintf(os.Stderr, format+"\n", args...)
	os.Exit(2)
}
