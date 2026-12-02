// Command g01_contract 是 G-01 的可执行入口。
//
// 它检查四件事：
//  1. 未登记的 basecopy 文件，按唯一 import 前缀改写后与源快照逐字一致；
//  2. 已登记 F 的 manifest / patch / regression 存在，且 patch 可从上游源**前向重放**
//     得到仓库内的当前字节（规划 §14.2 的「已登记 fork-manifest 与 patch 可重放」）；
//  3. contract/vectors 的字节哈希与 contract/freeze-baseline.json 一致；
//  4. hbs/9 差异清单只含 A-01 的三项。
//
// 两种模式：
//   - 缺省（full）：需要 build/gate-mount.json 指向的本机 hornet-base 挂载，四件全查；
//   - `-mode=ci`：CI 没有上游挂载，只跑与上游无关的两件（向量、差异清单）并显式打印
//     SKIP，绝不把「没查」说成「查过」。
//
// 运行：go run ./tools/gate/g01_contract [-mode=ci]
package main

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"os/exec"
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

// forkManifest 是单个 F 的清单：把「目标文件的当前字节」拆成「上游源 + 一段补丁」。
type forkManifest struct {
	Fork  string `json:"fork"`
	Files []struct {
		Target     string `json:"target"`
		Source     string `json:"source"`
		Change     string `json:"change"`
		Regression string `json:"regression"`
	} `json:"files"`
	Replay string `json:"replay"`
}

type baseline struct {
	VectorSHA256 map[string]string `json:"vector_sha256"`
	FaceDigest   map[string]string `json:"face_digest"`
	FaceStatus   string            `json:"face_digest_status"`
	Counts       struct {
		Faces int `json:"faces"`
	} `json:"counts"`
	Delta []struct {
		Item string `json:"item"`
	} `json:"delta"`
}

// conformanceResult 是 A/B 两侧 conformance 输出（`contract/conformance/*.json`）。
type conformanceResult struct {
	Impl    string `json:"impl"`
	AllPass bool   `json:"all_pass"`
	Faces   []struct {
		Face   string `json:"face"`
		Digest string `json:"digest"`
		Cases  []struct {
			ID   string `json:"id"`
			Pass bool   `json:"pass"`
		} `json:"cases"`
	} `json:"faces"`
}

// digestFace 独立重算一个面的摘要：`SHA256(face ‖ LF ‖ 每例 "id|true|false" ‖ LF)`。
//
// 这份实现与 A/B 两侧的实现在代码上互不共享（两侧各自写），所以「三方一致」
// 等价于「逐例判定相同」，而不是「读了同一个摘要字段」。
func digestFace(face string, cases []struct {
	ID   string `json:"id"`
	Pass bool   `json:"pass"`
}) string {
	var b strings.Builder
	b.WriteString(face)
	b.WriteString("\n")
	for _, c := range cases {
		b.WriteString(c.ID)
		b.WriteString("|")
		if c.Pass {
			b.WriteString("true")
		} else {
			b.WriteString("false")
		}
		b.WriteString("\n")
	}
	sum := sha256.Sum256([]byte(b.String()))
	return "sha256:" + hex.EncodeToString(sum[:])
}

func main() {
	repo := flag.String("repo", ".", "仓库根目录")
	mode := flag.String("mode", "full", "full=含上游挂载的全量判据；ci=无上游挂载，只跑离线判据")
	flag.Parse()

	full := *mode == "full"
	var problems []string
	if full {
		problems = append(problems, checkMount(*repo)...)
	} else {
		fmt.Println("SKIP 挂载检查与逐字比对（-mode=ci：CI 无 hornet-base 挂载）")
	}
	problems = append(problems, checkForks(*repo, full)...)
	// 复制区完整性：不管有没有上游挂载都可比——比的是仓库里的清单，
	// 它代表「登记那一刻的上游字节」。没有这一条，复制区改动在 CI 里无人发现。
	problems = append(problems, checkSliceManifest(*repo)...)
	problems = append(problems, checkVectors(*repo)...)
	problems = append(problems, checkFaces(*repo)...)
	problems = append(problems, checkDelta(*repo)...)

	if len(problems) > 0 {
		for _, p := range problems {
			fmt.Fprintf(os.Stderr, "FAIL %s\n", p)
		}
		fmt.Fprintf(os.Stderr, "g01_contract: %d 项失败\n", len(problems))
		os.Exit(1)
	}
	if full {
		fmt.Println("g01_contract: PASS（未登记文件逐字一致、F 清单完整且 patch 可重放、向量零 diff、七面 A/B 逐例一致、差异清单三项）")
		return
	}
	fmt.Println("g01_contract: PASS（复制区清单逐字一致、F 清单完整、向量零 diff、七面 A/B 逐例一致、差异清单三项；与上游的逐字比对与 patch 重放需 -mode=full 与 hornet-base 挂载）")
}

// checkSliceManifest 比对复制区与 build/basecopy-manifest.json。
//
// 清单缺失即失败：缺清单时的「通过」等于把完整性判据悄悄关掉。
func checkSliceManifest(repo string) []string {
	raw, err := os.ReadFile(filepath.Join(repo, "build", "basecopy-manifest.json"))
	if err != nil {
		return []string{"读不到 build/basecopy-manifest.json：先跑 go run ./tools/slice-manifest"}
	}
	var want struct {
		Files map[string]struct {
			Size   int64  `json:"size"`
			SHA256 string `json:"sha256"`
		} `json:"files"`
	}
	if err := json.Unmarshal(raw, &want); err != nil {
		return []string{"basecopy-manifest.json 不可解: " + err.Error()}
	}
	root := filepath.Join(repo, "internal", "basecopy")
	var problems []string
	seen := map[string]bool{}
	werr := filepath.Walk(root, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		if info.IsDir() {
			return nil
		}
		rel := filepath.ToSlash(path)
		if !strings.HasSuffix(rel, ".go") {
			return nil
		}
		w, ok := want.Files[rel]
		if !ok {
			problems = append(problems, "复制区新增未登记文件: "+rel)
			return nil
		}
		seen[rel] = true
		body, rerr := os.ReadFile(path)
		if rerr != nil {
			return rerr
		}
		sum := sha256.Sum256(body)
		if got := "sha256:" + hex.EncodeToString(sum[:]); got != w.SHA256 {
			problems = append(problems, "复制区文件与清单不一致: "+rel)
		} else if int64(len(body)) != w.Size {
			problems = append(problems, "复制区文件长度与清单不一致: "+rel)
		}
		return nil
	})
	if werr != nil {
		return append(problems, "扫描复制区失败: "+werr.Error())
	}
	for rel := range want.Files {
		if !seen[rel] && strings.HasSuffix(rel, ".go") {
			problems = append(problems, "清单里的文件已不存在: "+rel)
		}
	}
	sort.Strings(problems)
	if len(problems) == 0 {
		fmt.Printf("复制区清单一致（%d 个 .go 文件）\n", len(seen))
	}
	return problems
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

func checkForks(repo string, full bool) []string {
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
		if full {
			problems = append(problems, replayFork(repo, idx.ImportRewrite.From, idx.ImportRewrite.To, manifestPath)...)
		}
	}
	if len(problems) > 0 || !full {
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

// replayFork 做「上游源 + import 改写 + 前向应用 patch = 仓库当前字节」这一件事。
//
// 为什么不用「人工比对差异」：F 清单只说「改了什么」，只有把补丁真的打到上游源上，
// 才能证明仓库里的字节确实等于「上游 + 这段改动」，而不是某次手改漂移出去的结果。
//
// 一条实测坑：git apply 会按 core.autocrlf 改写行尾，Windows 上会把 LF 打成 CRLF，
// 于是「重放成功但字节全不一样」。因此这里显式 -c core.autocrlf=false。
func replayFork(repo, from, to, manifestPath string) []string {
	var m forkManifest
	if err := loadJSON(manifestPath, &m); err != nil {
		return []string{fmt.Sprintf("读取 %s 失败: %v", manifestPath, err)}
	}
	name := m.Fork
	if name == "" {
		name = filepath.Base(filepath.Dir(manifestPath))
	}
	if m.Replay == "" {
		return []string{name + " manifest 缺少 replay"}
	}
	patchPath, err := filepath.Abs(filepath.Join(repo, filepath.FromSlash(m.Replay)))
	if err != nil {
		return []string{name + " 解析 patch 路径失败: " + err.Error()}
	}
	if _, err := os.Stat(patchPath); err != nil {
		return []string{fmt.Sprintf("%s patch 缺失: %v", name, err)}
	}
	baseRoot := findBaseRoot(repo)
	if baseRoot == "" {
		return []string{name + " 无法定位 hornet-base 源路径"}
	}
	var problems []string
	tmp, err := os.MkdirTemp("", "g01-replay-")
	if err != nil {
		return []string{name + " 建临时目录失败: " + err.Error()}
	}
	defer os.RemoveAll(tmp)
	for _, f := range m.Files {
		if f.Regression != "" {
			if _, err := os.Stat(filepath.Join(repo, filepath.FromSlash(f.Regression))); err != nil {
				problems = append(problems, fmt.Sprintf("%s 回归测试缺失: %s", name, f.Regression))
			}
		}
		src, err := os.ReadFile(filepath.Join(baseRoot, filepath.FromSlash(f.Source)))
		if err != nil {
			problems = append(problems, fmt.Sprintf("%s 源文件缺失: %s (%v)", name, f.Source, err))
			continue
		}
		dst := filepath.Join(tmp, filepath.FromSlash(f.Target))
		if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
			problems = append(problems, fmt.Sprintf("%s 建目录失败: %v", name, err))
			continue
		}
		rewritten := strings.ReplaceAll(string(src), from, to)
		if err := os.WriteFile(dst, []byte(rewritten), 0o644); err != nil {
			problems = append(problems, fmt.Sprintf("%s 写前置文件失败: %v", name, err))
		}
	}
	if len(problems) > 0 {
		return problems
	}
	cmd := exec.Command("git", "-c", "core.autocrlf=false", "apply", "-p1", patchPath)
	cmd.Dir = tmp
	if out, err := cmd.CombinedOutput(); err != nil {
		msg := strings.TrimSpace(string(out))
		if len(msg) > 400 {
			msg = msg[:400] + "…"
		}
		return []string{fmt.Sprintf("%s patch 无法前向重放: %v %s", name, err, msg)}
	}
	for _, f := range m.Files {
		got, err := os.ReadFile(filepath.Join(tmp, filepath.FromSlash(f.Target)))
		if err != nil {
			problems = append(problems, fmt.Sprintf("%s 重放后缺文件: %s", name, f.Target))
			continue
		}
		want, err := os.ReadFile(filepath.Join(repo, filepath.FromSlash(f.Target)))
		if err != nil {
			problems = append(problems, fmt.Sprintf("%s 仓库文件缺失: %s", name, f.Target))
			continue
		}
		if string(got) != string(want) {
			problems = append(problems, fmt.Sprintf("%s 重放结果与仓库字节不一致: %s", name, f.Target))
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

// checkFaces 判 `face_digest`：基线、A 侧、B 侧三方必须一致，且每方摘要都能从 cases 重算出来。
//
// 为什么不是「比较两个 JSON 里的 digest 字段」：那只证明两份产物互相抄了同一个值。
// 这里从 cases 逐例重算，再与两侧声明比对，等价于「七面逐例判定相同」。
func checkFaces(repo string) []string {
	var b baseline
	if err := loadJSON(filepath.Join(repo, "contract", "freeze-baseline.json"), &b); err != nil {
		return []string{"读取 freeze-baseline.json 失败: " + err.Error()}
	}
	if len(b.FaceDigest) == 0 {
		return []string{"face_digest 为空（" + b.FaceStatus + "）：未完成 A/B conformance 前不得以估算值填充"}
	}
	if b.Counts.Faces != len(b.FaceDigest) {
		return []string{fmt.Sprintf("counts.faces = %d 与 face_digest 面数 %d 不一致", b.Counts.Faces, len(b.FaceDigest))}
	}
	sides := []struct {
		name string
		rel  string
	}{
		{"A", "contract/conformance/A.json"},
		{"B", "contract/conformance/B.json"},
	}
	var problems []string
	seen := map[string]string{}
	for _, s := range sides {
		var r conformanceResult
		if err := loadJSON(filepath.Join(repo, filepath.FromSlash(s.rel)), &r); err != nil {
			problems = append(problems, fmt.Sprintf("%s 侧 conformance 产物缺失或不可解: %v", s.name, err))
			continue
		}
		if !r.AllPass {
			problems = append(problems, s.name+" 侧 conformance 存在失败用例（all_pass=false）")
		}
		if len(r.Faces) != len(b.FaceDigest) {
			problems = append(problems, fmt.Sprintf("%s 侧面数 = %d，基线与 = %d", s.name, len(r.Faces), len(b.FaceDigest)))
		}
		for _, f := range r.Faces {
			computed := digestFace(f.Face, f.Cases)
			if computed != f.Digest {
				problems = append(problems, fmt.Sprintf("%s 侧 %s 声明摘要与 cases 重算不一致", s.name, f.Face))
			}
			want, ok := b.FaceDigest[f.Face]
			if !ok {
				problems = append(problems, fmt.Sprintf("%s 侧出现基线未登记的 face: %s", s.name, f.Face))
				continue
			}
			if computed != want {
				problems = append(problems, fmt.Sprintf("%s 侧 %s 与基线 face_digest 不一致", s.name, f.Face))
			}
			if prev, ok := seen[f.Face]; ok && prev != computed {
				problems = append(problems, fmt.Sprintf("%s 两侧逐例判定不同（A/B 摘要不一致）", f.Face))
			}
			seen[f.Face] = computed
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
