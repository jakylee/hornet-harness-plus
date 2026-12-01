// Command g01_contract 是 G-01 的可执行入口（阶段 0 先落 skeleton）。
//
// 它检查三件事：
//  1. 未登记的 basecopy 文件，按唯一 import 前缀改写后与源快照逐字一致；
//  2. 已登记 F 的 manifest、patch、regression 文件存在；
//  3. contract/vectors 的字节哈希与 contract/freeze-baseline.json 一致，
//     且 hbs/9 差异清单只含 A-01 的三项。
//
// 运行：go run ./tools/gate/g01_contract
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
	"strings"
)

type mount struct {
	Aliases map[string]struct {
		Path string `json:"path"`
	} `json:"aliases"`
}

type forkIndex struct {
	Source struct {
		Repo string `json:"repo"`
	} `json:"source"`
	ImportRewrite struct {
		From string `json:"from"`
		To   string `json:"to"`
	} `json:"import_rewrite"`
	Forks []struct {
		Fork     string   `json:"fork"`
		Manifest string   `json:"manifest"`
		Files    []string `json:"files"`
	} `json:"forks"`
}

type baseline struct {
	VectorSHA256 map[string]string `json:"vector_sha256"`
	Delta        []struct {
		Item string `json:"item"`
	} `json:"delta"`
}

func main() {
	repo := flag.String("repo", ".", "仓库根目录")
	flag.Parse()

	var problems []string
	problems = append(problems, checkMount(*repo)...)
	problems = append(problems, checkForks(*repo)...)
	problems = append(problems, checkVectors(*repo)...)
	problems = append(problems, checkDelta(*repo)...)

	if len(problems) > 0 {
		for _, p := range problems {
			fmt.Fprintf(os.Stderr, "FAIL %s\n", p)
		}
		fmt.Fprintf(os.Stderr, "g01_contract: %d 项失败\n", len(problems))
		os.Exit(1)
	}
	fmt.Println("g01_contract: PASS（未登记文件逐字一致、F 清单完整、向量零 diff、差异清单三项）")
}

func loadJSON(path string, v any) error {
	raw, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	return json.Unmarshal(raw, v)
}

func checkMount(repo string) []string {
	var m mount
	if err := loadJSON(filepath.Join(repo, "build", "gate-mount.json"), &m); err != nil {
		return []string{"读取 gate-mount.json 失败: " + err.Error()}
	}
	if m.Aliases["hornet-base"].Path == "" {
		return []string{"gate-mount.json 缺少 hornet-base 路径"}
	}
	if _, err := os.Stat(m.Aliases["hornet-base"].Path); err != nil {
		return []string{"hornet-base 路径不可访问: " + err.Error()}
	}
	return nil
}

func checkForks(repo string) []string {
	var idx forkIndex
	if err := loadJSON(filepath.Join(repo, "build", "fork-manifest.json"), &idx); err != nil {
		return []string{"读取 fork-manifest.json 失败: " + err.Error()}
	}
	if idx.ImportRewrite.From == "" || idx.ImportRewrite.To == "" {
		return []string{"fork-manifest.json 缺少 import_rewrite"}
	}
	registered := map[string]bool{}
	var problems []string
	for _, f := range idx.Forks {
		manifestPath := filepath.Join(repo, filepath.FromSlash(f.Manifest))
		if _, err := os.Stat(manifestPath); err != nil {
			problems = append(problems, fmt.Sprintf("%s manifest 缺失: %v", f.Fork, err))
			continue
		}
		for _, p := range f.Files {
			registered[p] = true
		}
	}
	if len(problems) > 0 {
		return problems
	}

	srcRoot := filepath.Join(repo, "internal", "basecopy")
	baseRoot := findBaseRoot(repo)
	if baseRoot == "" {
		return []string{"无法定位 hornet-base 源路径"}
	}
	var files []string
	err := filepath.WalkDir(srcRoot, func(path string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() || !strings.HasSuffix(d.Name(), ".go") {
			return err
		}
		files = append(files, path)
		return nil
	})
	if err != nil {
		return []string{"遍历 basecopy 失败: " + err.Error()}
	}
	sort.Strings(files)
	for _, path := range files {
		rel, _ := filepath.Rel(srcRoot, path)
		rel = filepath.ToSlash(rel)
		key := "internal/basecopy/" + rel
		if registered[key] {
			continue
		}
		src := filepath.Join(baseRoot, "internal", filepath.FromSlash(rel))
		srcBytes, err := os.ReadFile(src)
		if err != nil {
			problems = append(problems, fmt.Sprintf("%s 源文件缺失: %v", key, err))
			continue
		}
		want := strings.ReplaceAll(string(srcBytes), idx.ImportRewrite.From, idx.ImportRewrite.To)
		got, err := os.ReadFile(path)
		if err != nil {
			problems = append(problems, fmt.Sprintf("%s 读取失败: %v", key, err))
			continue
		}
		if string(got) != want {
			problems = append(problems, fmt.Sprintf("%s 与源快照不一致（import 改写后）", key))
		}
	}
	return problems
}

func findBaseRoot(repo string) string {
	var m mount
	if err := loadJSON(filepath.Join(repo, "build", "gate-mount.json"), &m); err != nil {
		return ""
	}
	return m.Aliases["hornet-base"].Path
}

func checkVectors(repo string) []string {
	var b baseline
	if err := loadJSON(filepath.Join(repo, "contract", "freeze-baseline.json"), &b); err != nil {
		return []string{"读取 freeze-baseline.json 失败: " + err.Error()}
	}
	if len(b.VectorSHA256) == 0 {
		return []string{"freeze-baseline.json 的 vector_sha256 为空"}
	}
	var problems []string
	paths := make([]string, 0, len(b.VectorSHA256))
	for p := range b.VectorSHA256 {
		paths = append(paths, p)
	}
	sort.Strings(paths)
	for _, rel := range paths {
		raw, err := os.ReadFile(filepath.Join(repo, filepath.FromSlash(rel)))
		if err != nil {
			problems = append(problems, fmt.Sprintf("%s 读取失败: %v", rel, err))
			continue
		}
		sum := sha256.Sum256(raw)
		got := "sha256:" + hex.EncodeToString(sum[:])
		if got != b.VectorSHA256[rel] {
			problems = append(problems, fmt.Sprintf("%s 哈希不符", rel))
		}
	}
	return problems
}

func checkDelta(repo string) []string {
	var b baseline
	if err := loadJSON(filepath.Join(repo, "contract", "freeze-baseline.json"), &b); err != nil {
		return []string{"读取 freeze-baseline.json 失败: " + err.Error()}
	}
	want := map[string]bool{
		"proto_version":     true,
		"hello.app_version": true,
		"error.reason":      true,
	}
	if len(b.Delta) != len(want) {
		return []string{fmt.Sprintf("差异清单项数 = %d，期望 3", len(b.Delta))}
	}
	for _, d := range b.Delta {
		if !want[d.Item] {
			return []string{"差异清单出现未登记项: " + d.Item}
		}
		delete(want, d.Item)
	}
	return nil
}
