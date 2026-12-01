// Package blockmanifest 实现 P3.1 的**声明层**校验：统一积木契约的八字段形状、
// `constraints` 的 null 语义、重复 `id@version` 与 digest 格式。
//
// 口径来源：《权威方案》§2.3（统一积木契约）、§15.1（L3 manifest 实例化）、
// §2.1–§2.2（四层谱系与 L0 边界）。职责边界（本步设计确认，decisions.md#D-047）：
// 本包**只判声明层**，不实现依赖环检测、多提供者 pin 裁决、digest 实测比对或
// 只收紧求交——那四类属 P3.2 求解器（§2.4 步骤 3/4/6/7），其向量在 P3.1
// 只落盘、标注 `pending_step: P3.2`，不在本包判定。
//
// 与 `hbs/8` 的关系：本包是构建期门禁，不产生也不校验任何字节契约字段；
// 七面 conformance 与冻结基线（D-046）不受本包影响。
package blockmanifest

import (
	"fmt"
	"regexp"
	"sort"
	"strings"
)

// 错误码。字符串即对外码，与《权威方案》§2.3 门禁列及 §19.4 对齐。
const (
	CodeOK                = "OK"
	CodeShapeInvalid      = "BLOCK_SHAPE_INVALID"
	CodeDuplicate         = "BLOCK_DUPLICATE"
	CodeDigestMismatchFmt = "BLOCK_DIGEST_MISMATCH" // 仅格式；实测比对归 P3.2
)

var (
	idPattern      = regexp.MustCompile(`^[A-Za-z0-9_.-]+\.[A-Za-z0-9_.-]+\.[A-Za-z0-9_.-]+$`)
	versionPattern = regexp.MustCompile(`^v[0-9]+\.[0-9]+\.[0-9]{3}$`)
	digestPattern  = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)
	servicePattern = regexp.MustCompile(`^.+\@.+`)
)

// Block 是 §2.3 的声明形状（L1/L2/L3 共用）。L3 附加字段见 L3Manifest。
type Block struct {
	ID          string                 `json:"id"`
	Type        string                 `json:"type"`
	Version     string                 `json:"version"`
	Provides    []Provide              `json:"provides"`
	Requires    []Require              `json:"requires"`
	Constraints map[string]interface{} `json:"constraints"`
	Digest      string                 `json:"digest"`
	PerfHint    PerfHint               `json:"perf_hint"`
}

type Provide struct {
	Key  string `json:"key"`
	Kind string `json:"kind"`
}

type Require struct {
	Key      string `json:"key"`
	Optional bool   `json:"optional"`
}

type PerfHint struct {
	ColdLoadMS   float64 `json:"cold_load_ms"`
	SteadyCost   string  `json:"steady_cost"`
	LazyLoadable bool    `json:"lazy_loadable"`
	Fanout       int     `json:"fanout"`
}

// L3Manifest 是 §15.1 在 Block 之上的 L3 实例化附加字段。
type L3Manifest struct {
	Block
	Kind           string                 `json:"kind"`
	Host           string                 `json:"host"`
	ConfigSchema   map[string]interface{} `json:"config_schema"`
	CatalogEntries []string               `json:"catalog_entries"`
	Integrity      map[string]interface{} `json:"integrity"`
}

// 枚举取值，逐字取 §2.3 / §15.1。
var (
	blockTypes   = map[string]bool{"L1": true, "L2": true, "L3": true}
	provideKinds = map[string]bool{"port": true, "capability": true, "slot": true}
	steadyCosts  = map[string]bool{"O(1)": true, "O(log n)": true, "O(n)": true}
	l3Kinds      = map[string]bool{
		"tool": true, "service": true, "llm": true, "channel": true, "policy": true,
		"host": true, "loop": true, "memory": true, "reflection": true, "evolver": true, "sandbox": true,
	}
	l3Hosts = map[string]bool{"hub": true, "node": true, "offline": true, "any": true}
)

// L0 四原语：§2.1 表 1，唯一不可插拔。谱系边界表的机器可读副本。
// 用于门禁核对"无功能误入 L0"——本表只列**允许**的四项，任何第五项即越界。
var L0Primitives = []string{"trust_root", "event_sequence", "block_loader", "frame_pump"}

// L0Forbidden 是 §2.1 边界纪律明令不得进入 L0 的功能（配置层叠、插件图、
// 事件总线、工具入口、echo、LLM、channel、approval、memory 与任何端口实现）。
var L0Forbidden = []string{
	"config_overlay", "plugin_graph", "event_bus", "tool_entry", "echo",
	"llm", "channel", "approval", "memory", "port_impl",
}

// Issue 是一条声明层违规。
type Issue struct {
	Code   string `json:"code"`
	Field  string `json:"field"`
	Detail string `json:"detail"`
}

// ValidateBlock 校验 §2.3 的统一契约形状。只判形状与格式，不比对实现内容。
func ValidateBlock(b Block) []Issue {
	var issues []Issue
	add := func(field, detail string) {
		issues = append(issues, Issue{Code: CodeShapeInvalid, Field: field, Detail: detail})
	}

	if !idPattern.MatchString(b.ID) {
		add("id", fmt.Sprintf("期望 <namespace.type.name>，实得 %q", b.ID))
	}
	if !blockTypes[b.Type] {
		add("type", fmt.Sprintf("期望 L1|L2|L3，实得 %q", b.Type))
	}
	if !versionPattern.MatchString(b.Version) {
		add("version", fmt.Sprintf("期望 vX.Y.ZZZ，实得 %q", b.Version))
	}
	if len(b.Provides) == 0 {
		add("provides", "至少一条服务声明")
	}
	for i, p := range b.Provides {
		if !servicePattern.MatchString(p.Key) {
			add(fmt.Sprintf("provides[%d].key", i), fmt.Sprintf("期望 <service-key>@<api-range>，实得 %q", p.Key))
		}
		if !provideKinds[p.Kind] {
			add(fmt.Sprintf("provides[%d].kind", i), fmt.Sprintf("期望 port|capability|slot，实得 %q", p.Kind))
		}
	}
	for i, r := range b.Requires {
		if !servicePattern.MatchString(r.Key) {
			add(fmt.Sprintf("requires[%d].key", i), fmt.Sprintf("期望 <service-key>@<api-range>，实得 %q", r.Key))
		}
	}
	// constraints 的 null 语义（§2.3 注）：键存在但值为 null 表示"不施加"，
	// 不是"关闭"；本校验只确认它不是非法的关闭字面量。冻结项的关闭
	// 由 §19.4 配置门禁判 CONFIG_FORBIDDEN，不在本包范围。
	for k, v := range b.Constraints {
		if s, ok := v.(string); ok && strings.EqualFold(s, "off") {
			add("constraints."+k, `"off" 是关闭字面量；null 才表示不施加（§2.3）`)
		}
	}
	if !digestPattern.MatchString(b.Digest) {
		issues = append(issues, Issue{Code: CodeDigestMismatchFmt, Field: "digest",
			Detail: `期望 sha256:<64 位小写 hex>，实得 ` + fmt.Sprintf("%q", b.Digest)})
	}
	if !steadyCosts[b.PerfHint.SteadyCost] {
		add("perf_hint.steady_cost", fmt.Sprintf("期望 O(1)|O(log n)|O(n)，实得 %q", b.PerfHint.SteadyCost))
	}
	if b.PerfHint.Fanout < 0 {
		add("perf_hint.fanout", "不得为负")
	}
	return issues
}

// ValidateL3 先做 Block 形状校验，再叠加 §15.1 的 L3 附加字段。
func ValidateL3(m L3Manifest) []Issue {
	issues := ValidateBlock(m.Block)
	add := func(field, detail string) {
		issues = append(issues, Issue{Code: CodeShapeInvalid, Field: field, Detail: detail})
	}
	if m.Type != "L3" {
		add("type", fmt.Sprintf("L3 manifest 的 type 必须为 L3，实得 %q", m.Type))
	}
	if !l3Kinds[m.Kind] {
		add("kind", fmt.Sprintf("未知 L3 kind %q", m.Kind))
	}
	if !l3Hosts[m.Host] {
		add("host", fmt.Sprintf("期望 hub|node|offline|any，实得 %q", m.Host))
	}
	if m.ConfigSchema == nil || m.ConfigSchema["$id"] == nil {
		add("config_schema.$id", "L3 manifest 必须声明 config/<namespace>.<id>")
	}
	if m.Integrity == nil || m.Integrity["sha256"] == nil || m.Integrity["signer"] == nil {
		add("integrity", "L3 manifest 必须带 sha256 与 signer")
	}
	return issues
}

// DuplicateIDs 返回重复 `id@version` 的键，按字节序排序以保证确定性报告。
// 同 id 不同 version 视为不同积木（§2.3），故只用 id+"@"+version 作身份。
func DuplicateIDs(blocks []Block) []string {
	seen := map[string]int{}
	for _, b := range blocks {
		seen[b.ID+"@"+b.Version]++
	}
	var dups []string
	for k, n := range seen {
		if n > 1 {
			dups = append(dups, k)
		}
	}
	sort.Strings(dups)
	return dups
}

// ValidateSet 校验一批声明：逐块形状 + 全局重复 id@version。
// 结果中重复项用 CodeDuplicate 标记，其余用 CodeShapeInvalid / CodeDigestMismatchFmt。
func ValidateSet(blocks []Block) []Issue {
	var issues []Issue
	for _, b := range blocks {
		for _, i := range ValidateBlock(b) {
			issues = append(issues, Issue{Code: i.Code, Field: b.ID + "." + i.Field, Detail: i.Detail})
		}
	}
	for _, dup := range DuplicateIDs(blocks) {
		issues = append(issues, Issue{Code: CodeDuplicate, Field: dup, Detail: "重复 id@version（§2.3）"})
	}
	return issues
}

// CheckL0Boundary 核对谱系边界表：L0 只允许四个原语，且不含任何 L0Forbidden 项。
// 输入是"被声明为 L0 的功能名"清单；返回越界项（既不在允许集、又命中禁止集）。
func CheckL0Boundary(declared []string) []string {
	allowed := map[string]bool{}
	for _, p := range L0Primitives {
		allowed[p] = true
	}
	forbidden := map[string]bool{}
	for _, p := range L0Forbidden {
		forbidden[p] = true
	}
	var bad []string
	for _, d := range declared {
		if !allowed[d] || forbidden[d] {
			bad = append(bad, d)
		}
	}
	sort.Strings(bad)
	return bad
}
