// Command g00_docs 是 G-00 的可执行入口。
//
// 检查项：版本头、术语禁词、表格列数、ADR 登记、门禁 registry 自洽、
// 以及 `hornet-base:` / `dsh:` 代码引用的路径与行号可解析。
//
// 代码引用在本地优先读快照源；源不可用时读 build/ref-snapshot.json。
// 首次或源更新后运行：
//
//	go run ./tools/gate/g00_docs -write-snapshot
package main

import (
	"bytes"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
)

type mount struct {
	Aliases map[string]struct {
		Path string `json:"path"`
	} `json:"aliases"`
}

type refSnapshot struct {
	Schema  string `json:"schema"`
	Aliases map[string]struct {
		Head  string         `json:"head,omitempty"`
		Files map[string]int `json:"files"`
	} `json:"aliases"`
}

type gateRegistry struct {
	Gates []struct {
		ID        string `json:"id"`
		Status    string `json:"status"`
		Subjudges []struct {
			ID     string `json:"id"`
			Status string `json:"status"`
		} `json:"subjudges"`
	} `json:"gates"`
	Summary struct {
		Gates      int `json:"gates"`
		Judgements int `json:"judgements"`
		Subjudges  int `json:"subjudges"`
		Active     int `json:"active"`
		Skeleton   int `json:"skeleton"`
		Planned    int `json:"planned"`
	} `json:"summary"`
}

var (
	versionRe = regexp.MustCompile(`(?:文档)?版本：`)
	refRe     = regexp.MustCompile("(hornet-base|dsh):([^\\s`\"')]+):(\\d+)(?:-(\\d+))?")
	codeSpan  = regexp.MustCompile("`[^`]*`")
	termRe    = regexp.MustCompile(`\b(Hub|Node)\b`)
)

func main() {
	repo := flag.String("repo", ".", "仓库根目录")
	writeSnapshot := flag.Bool("write-snapshot", false, "由本地快照源生成 build/ref-snapshot.json")
	flag.Parse()

	var problems []string
	problems = append(problems, checkHeaders(*repo)...)
	problems = append(problems, checkTerms(*repo)...)
	problems = append(problems, checkTables(*repo)...)
	problems = append(problems, checkNoTempDocs(*repo)...)
	problems = append(problems, checkStatus(*repo)...)
	problems = append(problems, checkADRRegistry(*repo)...)
	problems = append(problems, checkOpsRegistry(*repo)...)
	problems = append(problems, checkGateRegistry(*repo)...)

	refProblems, snapshot, err := checkRefs(*repo, *writeSnapshot)
	if err != nil {
		problems = append(problems, "代码引用检查失败: "+err.Error())
	}
	problems = append(problems, refProblems...)
	if *writeSnapshot && err == nil {
		if err := writeJSON(filepath.Join(*repo, "build", "ref-snapshot.json"), snapshot); err != nil {
			problems = append(problems, "写 ref-snapshot.json 失败: "+err.Error())
		} else {
			fmt.Println("g00_docs: 已写入 build/ref-snapshot.json")
		}
	}

	if len(problems) > 0 {
		for _, p := range problems {
			fmt.Fprintf(os.Stderr, "FAIL %s\n", p)
		}
		fmt.Fprintf(os.Stderr, "g00_docs: %d 项失败\n", len(problems))
		os.Exit(1)
	}
	fmt.Println("g00_docs: PASS（版本头、状态词表、禁词、表格、ADR 与 ops 登记、registry、代码引用）")
}

func mdFiles(repo string) []string {
	var out []string
	roots := []string{
		filepath.Join(repo, "docs"),
		filepath.Join(repo, "contract"),
	}
	for _, root := range roots {
		_ = filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
			if err != nil || d.IsDir() || !strings.HasSuffix(d.Name(), ".md") {
				return err
			}
			out = append(out, path)
			return nil
		})
	}
	out = append(out, filepath.Join(repo, "项目规划方案.md"))
	sort.Strings(out)
	return out
}

func scanDocs(repo string) []string {
	var out []string
	for _, p := range mdFiles(repo) {
		base := filepath.Base(p)
		if base == "engineering.md" || base == "项目规划方案.md" || base == "CHANGELOG.md" {
			continue
		}
		out = append(out, p)
	}
	return out
}

func checkHeaders(repo string) []string {
	var problems []string
	paths := append(mdFiles(repo), filepath.Join(repo, "docs", "standards", "engineering.md"))
	seen := map[string]bool{}
	for _, p := range paths {
		if seen[p] {
			continue
		}
		seen[p] = true
		if filepath.Base(p) == "CHANGELOG.md" {
			continue
		}
		raw, err := os.ReadFile(p)
		if err != nil {
			problems = append(problems, p+" 读取失败: "+err.Error())
			continue
		}
		head := string(raw)
		if len(head) > 4000 {
			head = head[:4000]
		}
		rel, _ := filepath.Rel(repo, p)
		if !versionRe.MatchString(head) {
			problems = append(problems, rel+" 缺版本头")
		}
		if !strings.Contains(head, "状态：") {
			problems = append(problems, rel+" 缺状态")
		}
		if !strings.Contains(head, "范围：") {
			problems = append(problems, rel+" 缺范围")
		}
		if !strings.Contains(head, "责任人：") {
			problems = append(problems, rel+" 缺责任人")
		}
	}
	return problems
}

func checkTerms(repo string) []string {
	var problems []string
	for _, p := range scanDocs(repo) {
		raw, err := os.ReadFile(p)
		if err != nil {
			continue
		}
		if inFence, lineNo := termHits(string(raw)); len(inFence) > 0 {
			rel, _ := filepath.Rel(repo, p)
			for _, ln := range inFence {
				problems = append(problems, fmt.Sprintf("%s:%d 使用禁用术语 Hub/Node", rel, ln))
			}
			_ = lineNo
		}
	}
	return problems
}

func termHits(body string) ([]int, int) {
	var hits []int
	inFence := false
	for i, line := range strings.Split(body, "\n") {
		if strings.HasPrefix(strings.TrimSpace(line), "```") {
			inFence = !inFence
			continue
		}
		if inFence {
			continue
		}
		clean := codeSpan.ReplaceAllString(line, "")
		if termRe.MatchString(clean) {
			hits = append(hits, i+1)
		}
	}
	return hits, 0
}

func checkTables(repo string) []string {
	var problems []string
	for _, p := range mdFiles(repo) {
		raw, err := os.ReadFile(p)
		if err != nil {
			continue
		}
		lines := strings.Split(string(raw), "\n")
		var block []string
		start := 0
		flush := func() {
			if len(block) < 2 {
				block = nil
				return
			}
			want := strings.Count(block[0], "|")
			for i, row := range block[1:] {
				if got := strings.Count(row, "|"); got != want {
					rel, _ := filepath.Rel(repo, p)
					problems = append(problems, fmt.Sprintf("%s:%d 表格列数不一致（%d != %d）", rel, start+i+1, got, want))
				}
			}
			block = nil
		}
		for i, line := range lines {
			if strings.HasPrefix(strings.TrimSpace(line), "|") {
				if len(block) == 0 {
					start = i + 1
				}
				block = append(block, line)
			} else {
				flush()
			}
		}
		flush()
	}
	return problems
}

func checkNoTempDocs(repo string) []string {
	var problems []string
	for _, p := range scanDocs(repo) {
		raw, err := os.ReadFile(p)
		if err != nil {
			continue
		}
		for i, line := range strings.Split(string(raw), "\n") {
			clean := codeSpan.ReplaceAllString(line, "")
			if strings.Contains(clean, "temp-docs/") {
				rel, _ := filepath.Rel(repo, p)
				problems = append(problems, fmt.Sprintf("%s:%d 引用了 temp-docs/", rel, i+1))
			}
		}
	}
	return problems
}

func checkADRRegistry(repo string) []string {
	var problems []string
	idx, err := os.ReadFile(filepath.Join(repo, "docs", "adr", "README.md"))
	if err != nil {
		return []string{"读取 ADR 索引失败: " + err.Error()}
	}
	files, _ := filepath.Glob(filepath.Join(repo, "docs", "adr", "A-*.md"))
	sort.Strings(files)
	for _, p := range files {
		base := filepath.Base(p)
		id := strings.SplitN(base, "-", 3)
		if len(id) < 2 {
			problems = append(problems, base+" 文件名缺少 A-xx 编号")
			continue
		}
		key := id[0] + "-" + id[1]
		if !strings.Contains(string(idx), "| "+key+" |") {
			problems = append(problems, base+" 未在 docs/adr/README.md 登记")
		}
		raw, _ := os.ReadFile(p)
		if !strings.HasPrefix(string(raw), "# "+key) {
			problems = append(problems, base+" 标题未以 # "+key+" 开头")
		}
	}
	return problems
}

// 状态词表按文档类别分（§2.3.1）。用并集会让「草稿」混进证据类，分路径判定才拦得住。
var statusByCategory = []struct {
	prefix  string // 相对仓库根的路径前缀
	exact   string // 精确匹配优先于前缀匹配
	allowed map[string]bool
}{
	// 索引属于说明类，不跟着所在目录的分类走。
	{exact: "docs/README.md", allowed: map[string]bool{"草案": true, "生效": true, "废弃": true}},
	{exact: "docs/adr/README.md", allowed: map[string]bool{"草案": true, "生效": true, "废弃": true}},
	{exact: "docs/ops/README.md", allowed: map[string]bool{"草案": true, "生效": true, "废弃": true}},
	{exact: "项目规划方案.md", allowed: map[string]bool{"草案": true, "生效": true, "废弃": true}},
	{prefix: "contract/", allowed: map[string]bool{"frozen": true, "draft": true}},
	{prefix: "docs/adr/", allowed: map[string]bool{"proposed": true, "accepted": true, "superseded": true}},
	{prefix: "docs/ops/", allowed: map[string]bool{
		"草案": true, "生效": true, "废弃": true,
		"accepted": true, "rejected": true, "issued": true, "superseded": true,
	}},
	{prefix: "docs/", allowed: map[string]bool{"草案": true, "生效": true, "废弃": true}},
}

func allowedStatuses(rel string) map[string]bool {
	slash := filepath.ToSlash(rel)
	for _, c := range statusByCategory {
		if c.exact != "" && slash == c.exact {
			return c.allowed
		}
		if c.prefix != "" && strings.HasPrefix(slash, c.prefix) {
			return c.allowed
		}
	}
	return nil
}

func checkStatus(repo string) []string {
	var problems []string
	for _, p := range mdFiles(repo) {
		raw, err := os.ReadFile(p)
		if err != nil {
			continue
		}
		rel, _ := filepath.Rel(repo, p)
		token, ok := statusToken(string(raw))
		if !ok {
			problems = append(problems, rel+" 缺状态行")
			continue
		}
		allowed := allowedStatuses(rel)
		if allowed == nil {
			continue
		}
		if !allowed[token] {
			problems = append(problems, fmt.Sprintf("%s 状态 %q 不在该类别词表（§2.3.1）", rel, token))
		}
	}
	return problems
}

// statusToken 取「状态：」后的第一个词，遇到中文括号、英文括号、句号或分号即止。
// 允许在括号里补判定人与日期，但不允许把判定句子放在前面。
func statusToken(body string) (string, bool) {
	head := body
	if len(head) > 4000 {
		head = head[:4000]
	}
	for _, line := range strings.Split(head, "\n") {
		line = strings.TrimSpace(line)
		if !strings.HasPrefix(line, "状态：") {
			continue
		}
		v := strings.TrimSpace(strings.TrimPrefix(line, "状态："))
		if i := strings.IndexAny(v, "（(。；;"); i >= 0 {
			v = v[:i]
		}
		return strings.TrimSpace(v), true
	}
	return "", false
}

// checkOpsRegistry 校验 docs/ops/ 下每份文档都在索引里出现过。
// ADR 早就有这条校验，ops 没有，于是 stage1-entry-review.md 漏登了整整一天。
func checkOpsRegistry(repo string) []string {
	raw, err := os.ReadFile(filepath.Join(repo, "docs", "ops", "README.md"))
	if err != nil {
		return []string{"读取 docs/ops/README.md 失败: " + err.Error()}
	}
	idx := string(raw)
	files, _ := filepath.Glob(filepath.Join(repo, "docs", "ops", "*.md"))
	sort.Strings(files)
	var problems []string
	for _, p := range files {
		base := filepath.Base(p)
		if base == "README.md" {
			continue
		}
		if !strings.Contains(idx, "`"+base+"`") {
			problems = append(problems, base+" 未在 docs/ops/README.md 登记")
		}
	}
	return problems
}

func checkGateRegistry(repo string) []string {
	var g gateRegistry
	if err := readJSON(filepath.Join(repo, "build", "gate-registry.json"), &g); err != nil {
		return []string{"读取 gate-registry.json 失败: " + err.Error()}
	}
	var problems []string
	if len(g.Gates) != 13 || g.Summary.Gates != 13 {
		problems = append(problems, "门禁编号数不是 13")
	}
	ids := map[string]bool{}
	active, skeleton, planned := 0, 0, 0
	sub := 0
	for _, gate := range g.Gates {
		if ids[gate.ID] {
			problems = append(problems, "门禁编号重复: "+gate.ID)
		}
		ids[gate.ID] = true
		if len(gate.Subjudges) > 0 {
			for _, s := range gate.Subjudges {
				switch s.Status {
				case "active":
					active++
				case "skeleton":
					skeleton++
				case "planned":
					planned++
				default:
					problems = append(problems, "非法子判据状态: "+s.Status)
				}
				sub++
			}
			continue
		}
		switch gate.Status {
		case "active":
			active++
		case "skeleton":
			skeleton++
		case "planned":
			planned++
		default:
			problems = append(problems, "非法门禁状态: "+gate.Status)
		}
	}
	if sub != 3 || g.Summary.Subjudges != 3 {
		problems = append(problems, "G-12 子判据数不是 3")
	}
	if active != g.Summary.Active || skeleton != g.Summary.Skeleton || planned != g.Summary.Planned {
		problems = append(problems, "registry summary 与实际状态计数不一致")
	}
	if active+skeleton+planned != 15 {
		problems = append(problems, "判定总数不是 15")
	}
	return problems
}

func checkRefs(repo string, write bool) ([]string, refSnapshot, error) {
	snap := refSnapshot{Schema: "hornet-ref-snapshot/1", Aliases: map[string]struct {
		Head  string         `json:"head,omitempty"`
		Files map[string]int `json:"files"`
	}{}}
	var m mount
	if err := readJSON(filepath.Join(repo, "build", "gate-mount.json"), &m); err != nil {
		return nil, snap, err
	}
	refs := map[string]map[string]int{}
	for _, p := range mdFiles(repo) {
		raw, err := os.ReadFile(p)
		if err != nil {
			continue
		}
		for _, match := range refRe.FindAllStringSubmatch(string(raw), -1) {
			alias, path := match[1], match[2]
			end, _ := parseInt(match[4])
			if end == 0 {
				end, _ = parseInt(match[3])
			}
			if refs[alias] == nil {
				refs[alias] = map[string]int{}
			}
			if end > refs[alias][path] {
				refs[alias][path] = end
			}
		}
	}
	old, _ := readSnapshot(filepath.Join(repo, "build", "ref-snapshot.json"))
	var problems []string
	for alias, files := range refs {
		base := m.Aliases[alias].Path
		if base != "" {
			if _, err := os.Stat(base); err != nil {
				base = ""
			}
		}
		entry := struct {
			Head  string         `json:"head,omitempty"`
			Files map[string]int `json:"files"`
		}{Files: map[string]int{}}
		for path, line := range files {
			if base != "" {
				full := filepath.Join(base, filepath.FromSlash(path))
				raw, err := os.ReadFile(full)
				if err != nil {
					problems = append(problems, fmt.Sprintf("%s:%s 路径不存在", alias, path))
					continue
				}
				n := bytes.Count(raw, []byte("\n")) + 1
				if line > n {
					problems = append(problems, fmt.Sprintf("%s:%s 行号 %d 超出文件行数 %d", alias, path, line, n))
				}
				entry.Files[path] = n
			} else {
				n, ok := old.Aliases[alias].Files[path]
				if !ok {
					problems = append(problems, fmt.Sprintf("%s:%s 无源路径且快照缺失", alias, path))
					continue
				}
				if line > n {
					problems = append(problems, fmt.Sprintf("%s:%s 行号 %d 超出快照行数 %d", alias, path, line, n))
				}
				entry.Files[path] = n
			}
		}
		snap.Aliases[alias] = entry
	}
	if write {
		for alias, entry := range snap.Aliases {
			entry.Head = ""
			snap.Aliases[alias] = entry
		}
	}
	return problems, snap, nil
}

func readSnapshot(path string) (refSnapshot, error) {
	var s refSnapshot
	err := readJSON(path, &s)
	return s, err
}

func parseInt(s string) (int, error) {
	var n int
	_, err := fmt.Sscanf(s, "%d", &n)
	return n, err
}

func readJSON(path string, v any) error {
	raw, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	return json.Unmarshal(raw, v)
}

func writeJSON(path string, v any) error {
	raw, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(path, append(raw, '\n'), 0o644)
}
