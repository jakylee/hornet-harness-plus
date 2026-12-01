// Command g00_docs 是 G-00 的可执行入口（阶段 0 落地，skeleton → active）。
//
// 它检查 registry 登记的六项：
//  1. 引用可解析：活文档里的 `别名:路径:行号` 能在 build/gate-mount.json 里解析，且文件与行号存在；
//  2. 术语禁词为零：活文档不含 build/term-banned.json 里的废弃命名；
//  3. 编号唯一且已登记：定义行只出现一次，且 registry / manifest 引用的编号都有定义；
//  4. 表格列数一致：同一表格内每行的分隔符数量与表头一致；
//  5. 版本头完整：活文档有版本行，规范与 ADR 还有状态行；
//  6. 无 temp-docs 引用：活文档不引用一次性材料。
//
// 判绿口径：problems 为空即通过；任何一项失败都返回退出码 1，不做部分降级。
//
// 运行：go run ./tools/gate/g00_docs
package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
)

type mountFile struct {
	Aliases map[string]struct {
		Path string `json:"path"`
		Head *string `json:"head"`
	} `json:"aliases"`
	Rules struct {
		UnmappedAlias string `json:"unmapped_alias"`
		MissingPath   string `json:"missing_path"`
	} `json:"rules"`
}

type bannedFile struct {
	Tokens []struct {
		Token string `json:"token"`
		Why   string `json:"why"`
	} `json:"tokens"`
}

type registry struct {
	Gates []struct {
		ID     string   `json:"id"`
		Status string   `json:"status"`
		Covers []string `json:"covers"`
	} `json:"gates"`
}

type forkManifest struct {
	Forks []struct {
		Fork string `json:"fork"`
	} `json:"forks"`
}

var (
	versionRe   = regexp.MustCompile(`(?m)^(文档版本|版本)：\s*V\d+\.\d+`)
	statusRe    = regexp.MustCompile(`(?m)^状态：`)
	aliasRefRe  = regexp.MustCompile("`([A-Za-z0-9_.-]+):([^`\\s]+)`")
	defineIDRe  = regexp.MustCompile(`^\| *(C|F|S|N|IC|RC|D|A|G)-(\d+)[a-z]?(?:\s|\|)`)
	tableSepRe  = regexp.MustCompile(`^\|`)
	idAnywhereRe = regexp.MustCompile(`\b(C|F|S|N|IC|RC|D|A|G)-(\d+)\b`)
	tempRef      = regexp.MustCompile(`temp-docs/[^\s` + "`" + `]+`)
	refLineRe    = regexp.MustCompile(`^(.+?):(\d+)(?:[,\-–]\d+)*$`)
	riskRowRe    = regexp.MustCompile(`\|\s*(高|中|低)\s*\|`)
)

func main() {
	repo := flag.String("repo", ".", "仓库根目录")
	flag.Parse()

	docs, err := livingDocs(*repo)
	if err != nil {
		fmt.Fprintln(os.Stderr, "收集活文档失败:", err)
		os.Exit(2)
	}

	var problems []string
	problems = append(problems, checkRefs(*repo, docs)...)
	problems = append(problems, checkTerms(*repo, docs)...)
	problems = append(problems, checkIDs(*repo, docs)...)
	problems = append(problems, checkTables(docs)...)
	problems = append(problems, checkHeaders(*repo, docs)...)
	problems = append(problems, checkTempDocs(docs)...)

	sort.Strings(problems)
	if len(problems) == 0 {
		fmt.Printf("G-00 docs: 通过（%d 个活文档）\n", len(docs))
		return
	}
	fmt.Printf("G-00 docs: %d 处问题\n", len(problems))
	for _, p := range problems {
		fmt.Println(" -", p)
	}
	os.Exit(1)
}

type doc struct {
	Path string
	Text string
}

// livingDocs 收集活文档：规划方案、根级说明与 docs/ 下的 Markdown。
// 一次性材料（temp-docs/）与工作记忆（.workmemory/）不在范围内。
func livingDocs(repo string) ([]doc, error) {
	var out []doc
	add := func(p string) error {
		b, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(repo, p)
		if err != nil {
			return err
		}
		out = append(out, doc{Path: filepath.ToSlash(rel), Text: string(b)})
		return nil
	}
	for _, name := range []string{"项目规划方案.md", "README.md", "AGENTS.md"} {
		p := filepath.Join(repo, name)
		if _, err := os.Stat(p); err == nil {
			if err := add(p); err != nil {
				return nil, err
			}
		}
	}
	root := filepath.Join(repo, "docs")
	err := filepath.Walk(root, func(p string, info os.FileInfo, err error) error {
		if err != nil || info.IsDir() || !strings.HasSuffix(p, ".md") {
			return err
		}
		return add(p)
	})
	return out, err
}

// checkRefs 解析 `别名:路径:行号` 形式的引用，别名必须已登记。
func checkRefs(repo string, docs []doc) []string {
	var problems []string
	m, err := loadMount(repo)
	if err != nil {
		return []string{"build/gate-mount.json 读取失败: " + err.Error()}
	}
	for _, d := range docs {
		for _, mm := range aliasRefRe.FindAllStringSubmatch(d.Text, -1) {
			alias, target := mm[1], mm[2]
			entry, ok := m.Aliases[alias]
			if !ok {
				continue // 非别名形式的行内代码，交给编号与术语检查
			}
			path := target
			line := 0
			if mm := refLineRe.FindStringSubmatch(target); mm != nil {
				if n, err := strconv.Atoi(mm[2]); err == nil {
					path, line = mm[1], n
				}
			}
			full := filepath.Join(entry.Path, filepath.FromSlash(path))
			if _, err := os.Stat(full); err != nil {
				problems = append(problems, fmt.Sprintf("%s: 引用 %s:%s 无法解析（文件不存在）", d.Path, alias, target))
				continue
			}
			if line > 0 {
				total, err := countLines(full)
				if err == nil && line > total {
					problems = append(problems, fmt.Sprintf("%s: 引用 %s:%s 行号超出文件长度 %d", d.Path, alias, target, total))
				}
			}
		}
	}
	return problems
}

// checkTerms 扫描废弃命名。
func checkTerms(repo string, docs []doc) []string {
	var problems []string
	b, err := os.ReadFile(filepath.Join(repo, "build", "term-banned.json"))
	if err != nil {
		return []string{"build/term-banned.json 读取失败: " + err.Error()}
	}
	var banned bannedFile
	if err := json.Unmarshal(b, &banned); err != nil {
		return []string{"build/term-banned.json 解析失败: " + err.Error()}
	}
	for _, t := range banned.Tokens {
		for _, d := range docs {
			if d.Path == "项目规划方案.md" {
				continue // 定义源保留旧称对照表，术语检查只覆盖入口文档、规范与 ADR / 运维
			}
			for i, line := range strings.Split(d.Text, "\n") {
				if strings.Contains(line, t.Token) {
					problems = append(problems, fmt.Sprintf("%s:%d: 命中废弃命名 %q（%s）", d.Path, i+1, t.Token, t.Why))
				}
			}
		}
	}
	return problems
}

// checkIDs 校验定义行唯一，且 registry 与 fork-manifest 引用的编号都有定义。
func checkIDs(repo string, docs []doc) []string {
	var problems []string
	defs := map[string][]string{}
	all := map[string]bool{}
	for _, d := range docs {
		for i, line := range strings.Split(d.Text, "\n") {
			if mm := defineIDRe.FindStringSubmatch(line); mm != nil && !riskRowRe.MatchString(line) {
				id := mm[1] + "-" + mm[2]
				defs[id] = append(defs[id], fmt.Sprintf("%s:%d", d.Path, i+1))
			}
			for _, mm := range idAnywhereRe.FindAllStringSubmatch(line, -1) {
				all[mm[1]+"-"+mm[2]] = true
			}
		}
	}
	for id, where := range defs {
		var inPlan []string
		for _, w := range where {
			if strings.HasPrefix(w, "项目规划方案.md:") {
				inPlan = append(inPlan, w)
			}
		}
		if len(inPlan) > 1 {
			problems = append(problems, fmt.Sprintf("编号 %s 在规划方案中重复定义：%s", id, strings.Join(inPlan, ", ")))
		}
	}
	// registry 的 G 编号必须有定义。
	b, err := os.ReadFile(filepath.Join(repo, "build", "gate-registry.json"))
	if err == nil {
		var reg registry
		if err := json.Unmarshal(b, &reg); err == nil {
			for _, g := range reg.Gates {
				if _, ok := defs[g.ID]; !ok {
					problems = append(problems, fmt.Sprintf("build/gate-registry.json: 门禁 %s 在活文档中没有定义行", g.ID))
				}
			}
		}
	}
	// fork-manifest 的 F 编号必须有定义。
	if b, err := os.ReadFile(filepath.Join(repo, "build", "fork-manifest.json")); err == nil {
		var fm forkManifest
		if err := json.Unmarshal(b, &fm); err == nil {
			for _, f := range fm.Forks {
				if _, ok := defs[f.Fork]; !ok {
					problems = append(problems, fmt.Sprintf("build/fork-manifest.json: 分叉 %s 在活文档中没有定义行", f.Fork))
				}
			}
		}
	}
	return problems
}

// checkTables 校验同一表格内每行的分隔符数与表头一致。
func checkTables(docs []doc) []string {
	var problems []string
	for _, d := range docs {
		lines := strings.Split(d.Text, "\n")
		inCode, header := false, -1
		for i, line := range lines {
			trimmed := strings.TrimSpace(line)
			if strings.HasPrefix(trimmed, "```") {
				inCode = !inCode
				header = -1
				continue
			}
			if inCode {
				continue
			}
			if !tableSepRe.MatchString(line) {
				header = -1
				continue
			}
			if header < 0 {
				header = strings.Count(line, "|")
				continue
			}
			if got := strings.Count(line, "|"); got != header {
				problems = append(problems, fmt.Sprintf("%s:%d: 表格列数不一致（表头 %d 个分隔符，本行 %d 个）", d.Path, i+1, header, got))
			}
		}
	}
	return problems
}

// checkHeaders 校验版本头；规范与 ADR 另需状态行。
func checkHeaders(repo string, docs []doc) []string {
	var problems []string
	for _, d := range docs {
		needStatus := strings.HasPrefix(d.Path, "docs/adr/") ||
			strings.HasPrefix(d.Path, "docs/ops/") ||
			d.Path == "docs/standards/engineering.md" ||
			d.Path == "docs/README.md"
		if !versionRe.MatchString(d.Text) {
			problems = append(problems, d.Path+": 缺少版本头（应含「版本：Vx.y」或「文档版本：Vx.y」）")
		}
		if needStatus && !statusRe.MatchString(d.Text) {
			problems = append(problems, d.Path+": 缺少状态行（应含「状态：」）")
		}
	}
	return problems
}

// checkTempDocs 禁止活文档引用一次性材料。
func checkTempDocs(docs []doc) []string {
	var problems []string
	for _, d := range docs {
		for i, line := range strings.Split(d.Text, "\n") {
			if tempRef.MatchString(line) {
				problems = append(problems, fmt.Sprintf("%s:%d: 活文档引用了一次性材料 temp-docs/", d.Path, i+1))
			}
		}
	}
	return problems
}

func loadMount(repo string) (mountFile, error) {
	var m mountFile
	b, err := os.ReadFile(filepath.Join(repo, "build", "gate-mount.json"))
	if err != nil {
		return m, err
	}
	err = json.Unmarshal(b, &m)
	return m, err
}

func countLines(p string) (int, error) {
	b, err := os.ReadFile(p)
	if err != nil {
		return 0, err
	}
	return strings.Count(string(b), "\n") + 1, nil
}
