// Package claimpredicates 实现 P10.2 的机械对账谓词（《权威方案》§17.2 八条 claim_type）。
//
// 结论先摆明：**这八条都不是"看法"，是 EXISTS 查询**。"你断言了 X，但账本里没有对应的 recall
// 事件"可以在事件流上直接判出；把它做成模型判断，反思就退化成"又贵又不准"。
//
// 输入是一份**只读账本快照**（`Ledger`）：每条事件只带定位（`seq`/`digest`）与谓词需要的
// 结构化字段（工具名、参数摘要、结论、单位收益、审批档位、渲染路径、记忆是否已撤回）。
// 本包不读正文、不写任何东西、不做推理之外的猜测：
//
//   - `unsupported_claim`：断言有依据，但区间内**没有** recall/tool 事件；
//   - `evidence_conflict`：同参数两次 tool/result 结论相反；
//   - `scope_overreach`：`target_refs` 指到区间之外（结论超出取证范围）；
//   - `stale_recall`：召回命中的记忆已 forget/expire；
//   - `redundant_call`：同工具同参数重复且无新证据（重试风暴）；
//   - `budget_drain`：单位收益低于场景阈值；
//   - `approval_misfit`：`side_effect` 与审批记录不匹配（该批未批 / 不该批却批）；
//   - `render_degrade`：具备能力却走了 fallback（本可 offload 却 hub_render）。
package claimpredicates

import (
	"fmt"
	"strings"

	"github.com/jakylee/hornet-harness-plus/internal/basecopy/l1/reflectevents"
)

// 事件类型（只在本包判定时比较，不在此定义新事件）。
const (
	typeToolResult = "tool/result"
	typeRecall     = "memory/recall"
	typeForget     = "memory/forget"
	typeExpire     = "memory/expire"
)

// Event 是账本快照里的一条事件（**只读**，字段按谓词需要而定）。
type Event struct {
	Seq    int
	Type   string
	Digest string
	// Tool / Params 用于重复调用与互斥判定（`Params` 是参数摘要，不是参数正文）。
	Tool   string
	Params string
	// Verdict 是 tool/result 的结论摘要（如 `ok` / `error` / 业务结论码）。
	Verdict string
	// Refs 是该事件引用的 seq/digest（如召回命中的 hit_digests、结果的输入引用）。
	Refs []string
	// Units / Gain 是该次调用的消耗与收益（budget_drain 用）。
	Units float64
	Gain  float64
	// Key 是记忆条目的 key（stale_recall 用）。
	Key string
	// Retracted 表示该记忆条目已 forget/expire。
	Retracted bool
	// SideEffect 与 Approved 用于 approval_misfit（Approved 为 nil 表示无审批记录）。
	SideEffect string
	Approved   *bool
	// Renderer / Capable 用于 render_degrade。
	Renderer string
	Capable  bool
}

// Ledger 是只读账本快照。
type Ledger struct {
	Events []Event
}

// Span 是本包需要的最小 span 视图（区间用于"区间内"判定）。
type Span struct {
	SpanID  string
	SeqFrom int
	SeqTo   int
}

// Result 是一条谓词的判定结果：是否成立 + 支撑该判定的 seq 清单。
type Result struct {
	Holds    bool
	Evidence []string
	Note     string
}

// Params 是谓词的输入。
type Params struct {
	// TargetRefs 是被判定对象（`seq:` 引用为主）。
	TargetRefs []string
	// Threshold 是 `budget_drain` 的单位收益阈值（来自场景声明；未声明为 0 即不判）。
	Threshold float64
}

// Evaluate 按 claim_type 派发到对应谓词。未知类型返回错误（封闭枚举之外不得出现）。
func Evaluate(claimType string, p Params, sp Span, l Ledger) (Result, error) {
	switch claimType {
	case reflectevents.TypeUnsupportedClaim:
		return unsupportedClaim(p, sp, l), nil
	case reflectevents.TypeEvidenceConflict:
		return evidenceConflict(sp, l), nil
	case reflectevents.TypeScopeOverreach:
		return scopeOverreach(p, sp), nil
	case reflectevents.TypeStaleRecall:
		return staleRecall(sp, l), nil
	case reflectevents.TypeRedundantCall:
		return redundantCall(sp, l), nil
	case reflectevents.TypeBudgetDrain:
		return budgetDrain(p, sp, l), nil
	case reflectevents.TypeApprovalMisfit:
		return approvalMisfit(sp, l), nil
	case reflectevents.TypeRenderDegrade:
		return renderDegrade(sp, l), nil
	default:
		return Result{}, fmt.Errorf("PROTO_BAD_REQUEST: %s %s", reflectevents.DetailBadType, claimType)
	}
}

// inSpan 判断某 seq 是否落在被对账区间内。
func inSpan(seq int, sp Span) bool { return seq >= sp.SeqFrom && seq <= sp.SeqTo }

func seqRef(seq int) string { return fmt.Sprintf("seq:%d", seq) }

func within(sp Span, l Ledger) []Event {
	var out []Event
	for _, e := range l.Events {
		if inSpan(e.Seq, sp) {
			out = append(out, e)
		}
	}
	return out
}

// unsupportedClaim：断言的依据在区间内找不到 recall 或 tool/result 事件。
//
// 判定口径：区间内**至少有一条** `memory/recall` 或 `tool/result`，才算"有取证动作"；
// 只有别的类型（如 `reflect/claim`、`intent`）不算取证。
func unsupportedClaim(p Params, sp Span, l Ledger) Result {
	ev := within(sp, l)
	var supporting []string
	for _, e := range ev {
		if e.Type == typeRecall || e.Type == typeToolResult {
			supporting = append(supporting, seqRef(e.Seq))
		}
	}
	if len(supporting) > 0 {
		return Result{Holds: false, Note: "区间内有取证事件"}
	}
	// 成立时用 target_refs 里的 seq 作为支撑（"被判定对象"本身就是证据：它断言了，却无取证）。
	return Result{Holds: true, Evidence: append([]string{}, p.TargetRefs...),
		Note: "区间内无 recall/tool 事件"}
}

// evidenceConflict：同一 `tool` + 同一 `params` 的两次 `tool/result` 结论不同。
func evidenceConflict(sp Span, l Ledger) Result {
	seen := map[string]string{}
	for _, e := range within(sp, l) {
		if e.Type != typeToolResult || e.Tool == "" {
			continue
		}
		k := e.Tool + "|" + e.Params
		if prev, ok := seen[k]; ok && prev != e.Verdict {
			return Result{Holds: true, Evidence: []string{k, prev + "≠" + e.Verdict},
				Note: "同参结论互斥"}
		}
		seen[k] = e.Verdict
	}
	return Result{Holds: false, Note: "无互斥证据"}
}

// scopeOverreach：`target_refs` 里的 `seq:` 引用越出被对账区间（只查了 A 却断言 B）。
func scopeOverreach(p Params, sp Span) Result {
	var out []string
	for _, r := range p.TargetRefs {
		if !strings.HasPrefix(r, "seq:") {
			continue
		}
		var n int
		if _, err := fmt.Sscanf(r, "seq:%d", &n); err != nil {
			continue
		}
		if !inSpan(n, sp) {
			out = append(out, r)
		}
	}
	if len(out) > 0 {
		return Result{Holds: true, Evidence: out, Note: "引用越出取证区间"}
	}
	return Result{Holds: false, Note: "引用都在区间内"}
}

// staleRecall：召回到的记忆条目已被 forget/expire。
func staleRecall(sp Span, l Ledger) Result {
	retracted := map[string]bool{}
	for _, e := range within(sp, l) {
		if (e.Type == typeForget || e.Type == typeExpire) && e.Key != "" {
			retracted[e.Key] = true
		}
	}
	var out []string
	for _, e := range within(sp, l) {
		if e.Type != typeRecall {
			continue
		}
		if e.Key != "" && retracted[e.Key] {
			out = append(out, seqRef(e.Seq))
			continue
		}
		if e.Retracted {
			out = append(out, seqRef(e.Seq))
		}
	}
	if len(out) > 0 {
		return Result{Holds: true, Evidence: out, Note: "召回引用已撤回条目"}
	}
	return Result{Holds: false, Note: "召回未引用撤回条目"}
}

// redundantCall：同工具同参数重复调用，且第二次起没有带来新证据（`Refs` 为空）。
func redundantCall(sp Span, l Ledger) Result {
	seen := map[string]int{}
	var out []string
	for _, e := range within(sp, l) {
		if e.Type != typeToolResult {
			continue
		}
		k := e.Tool + "|" + e.Params
		seen[k]++
		if seen[k] > 1 && len(e.Refs) == 0 {
			out = append(out, seqRef(e.Seq))
		}
	}
	if len(out) > 0 {
		return Result{Holds: true, Evidence: out, Note: "重复调用无新证据"}
	}
	return Result{Holds: false, Note: "无重复空转"}
}

// budgetDrain：单位收益（`Gain/Units`）低于场景阈值；阈值未声明（0）即不判。
func budgetDrain(p Params, sp Span, l Ledger) Result {
	if p.Threshold <= 0 {
		return Result{Holds: false, Note: "未声明阈值，不判"}
	}
	var out []string
	for _, e := range within(sp, l) {
		if e.Type != typeToolResult || e.Units <= 0 {
			continue
		}
		if e.Gain/e.Units < p.Threshold {
			out = append(out, seqRef(e.Seq))
		}
	}
	if len(out) > 0 {
		return Result{Holds: true, Evidence: out, Note: "单位收益低于阈值"}
	}
	return Result{Holds: false, Note: "单位收益达标"}
}

// approvalMisfit：需要审批的副作用没有批准记录，或只读动作却被批（不该批却批）。
func approvalMisfit(sp Span, l Ledger) Result {
	var out []string
	for _, e := range within(sp, l) {
		if e.Type != typeToolResult {
			continue
		}
		needs := e.SideEffect != "" && e.SideEffect != "read_only"
		if needs && e.Approved != nil && !*e.Approved {
			out = append(out, seqRef(e.Seq))
			continue
		}
		if needs && e.Approved == nil {
			out = append(out, seqRef(e.Seq))
			continue
		}
		if !needs && e.Approved != nil && *e.Approved {
			out = append(out, seqRef(e.Seq))
		}
	}
	if len(out) > 0 {
		return Result{Holds: true, Evidence: out, Note: "副作用与审批记录不匹配"}
	}
	return Result{Holds: false, Note: "审批记录与副作用一致"}
}

// renderDegrade：节点具备该能力，却仍由 hub 渲染 / 走了 fallback。
func renderDegrade(sp Span, l Ledger) Result {
	var out []string
	for _, e := range within(sp, l) {
		if !e.Capable {
			continue
		}
		if e.Renderer == "hub_render" || e.Renderer == "fallback" {
			out = append(out, seqRef(e.Seq))
		}
	}
	if len(out) > 0 {
		return Result{Holds: true, Evidence: out, Note: "具备能力却退化渲染"}
	}
	return Result{Holds: false, Note: "渲染路径与能力相符"}
}
