// slice-manifest 生成 basecopy 复制区的字节清单（路径 → 摘要 + 大小）。
//
// 存在的理由（A-5 / P1-6）：G-01 的「逐字一致」只在有 hornet-base 挂载的机器上跑，
// CI 里一直是 SKIP——于是复制区被静默改动时，没有任何自动执行点会发现。
// 清单把「当时上游长什么样」固化成仓库里的一个文件：CI 只比对清单，
// 改动必须先重跑本工具，diff 就摆在评审面前。
//
// 用法：go run ./tools/slice-manifest [-out build/basecopy-manifest.json]
package main

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"sort"
)

type entry struct {
	Size   int64  `json:"size"`
	SHA256 string `json:"sha256"`
}

type manifest struct {
	Schema  string           `json:"schema"`
	Root    string           `json:"root"`
	Files   map[string]entry `json:"files"`
	Count   int              `json:"count"`
	TotalSz int64            `json:"total_bytes"`
}

func main() {
	out := flag.String("out", filepath.Join("build", "basecopy-manifest.json"), "输出路径")
	root := flag.String("root", filepath.Join("internal", "basecopy"), "复制区根目录")
	flag.Parse()

	m, err := scan(*root)
	if err != nil {
		fmt.Fprintf(os.Stderr, "slice-manifest: %v\n", err)
		os.Exit(1)
	}
	if err := os.MkdirAll(filepath.Dir(*out), 0o700); err != nil {
		fmt.Fprintf(os.Stderr, "slice-manifest: %v\n", err)
		os.Exit(1)
	}
	raw, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		fmt.Fprintf(os.Stderr, "slice-manifest: %v\n", err)
		os.Exit(1)
	}
	if err := os.WriteFile(*out, append(raw, '\n'), 0o600); err != nil {
		fmt.Fprintf(os.Stderr, "slice-manifest: %v\n", err)
		os.Exit(1)
	}
	fmt.Printf("slice-manifest: %d 文件 / %d 字节 → %s\n", m.Count, m.TotalSz, *out)
}

// Scan 供门禁复用：按同一口径算清单。
func scan(root string) (manifest, error) {
	m := manifest{Schema: "hornetharness-basecopy-manifest/1", Root: filepath.ToSlash(root), Files: map[string]entry{}}
	err := filepath.Walk(root, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		if info.IsDir() {
			return nil
		}
		raw, rerr := os.ReadFile(path)
		if rerr != nil {
			return rerr
		}
		sum := sha256.Sum256(raw)
		rel := filepath.ToSlash(path)
		m.Files[rel] = entry{Size: int64(len(raw)), SHA256: "sha256:" + hex.EncodeToString(sum[:])}
		m.Count++
		m.TotalSz += int64(len(raw))
		return nil
	})
	if err != nil {
		return m, err
	}
	// 键排序只为让输出稳定：map 序列化本身是排好序的，这里保留显式意图。
	keys := make([]string, 0, len(m.Files))
	for k := range m.Files {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return m, nil
}
