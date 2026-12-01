// Package nodeexec 实现 P6.3 动作④：`host:node` 能力真实执行与结果回报链路
// （《权威方案》§5.6「Node 执行 action slot 后回报 `act/result`…Hub 核验后以唯一
// 事实源写入 `tool/result` 事件并落审计」、§14.4「`result/dispatch` / `act/result`」）。
//
// 本步只验证**执行与回报链路**，不实现审批路径（审批在 P7/P11 补齐）：
// `approval_ref` 只做"存在性"检查，不做签名与过期校验——那是 P7 的事。
//
// 链路分三段，每段都有可判定量：
//
//  1. **派发**：Hub 按已 pin 的能力对选 `capability_id`，产出 `result/dispatch`
//     （`{turn_id, slot, decision, capability_id, payload_ref, executor}`）。
//     未 pin 的 slot 即 `CAPABILITY_UNAVAILABLE`；命中下沉红线的能力即
//     `OFFLOAD_REDLINE_VIOLATION`（§5.7）。
//  2. **执行**：Node 执行并回报 `act/result`
//     （`{turn_id, action_id, outcome, effects_digest, approval_ref, executor:"node",
//     user_id, sig}`）。字段缺失、`executor` 不是 `node`、`effects_digest` 与执行
//     结果不符，一律拒收。
//  3. **回报**：Hub 核验通过后**单写** `tool/result`（Node 不写会话事件与审计链）。
//     `approval_ref` 缺失即 `APPROVAL_REF_INVALID`（§5.6，本步只判存在性）。
//
// 错误码纪律：全部复用 §14.3 既有码（`CAPABILITY_UNAVAILABLE` /
// `OFFLOAD_REDLINE_VIOLATION` / `APPROVAL_REF_INVALID`），不新增协议码。
package nodeexec

import (
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"sort"
	"time"

	"github.com/jakylee/hornet-harness-plus/internal/basecopy/l1/approvalgate"
	"github.com/jakylee/hornet-harness-plus/internal/basecopy/l1/redlineguard"
)

// 判定码：全部复用既有码。`CodeToolWaitTimeout` 是 Hub 侧"等回执超时"的专用码，
// 与 `CAPABILITY_UNAVAILABLE` 分开——超时说明"不知道端侧做了什么"，能力不可用说明
// "端侧根本不会做"，两者若共用一个码，事后就无法回答"到底卡在哪一段"。
const (
	CodeOK                  = "OK"
	CodeApprovalUnavailable = "APPROVAL_UNAVAILABLE"
	CodeCapabilityUnavail   = "CAPABILITY_UNAVAILABLE"
	CodeRedline             = "OFFLOAD_REDLINE_VIOLATION"
	CodeApprovalRefInvalid  = "APPROVAL_REF_INVALID"
	CodeInvalid             = "CONFIG_INVALID"
	CodeToolWaitTimeout     = "TOOL_WAIT_TIMEOUT"
	// CodeNodeDenied 是"端侧回报了 DENIED"时 Hub 落 `tool/denied` 的码：
	// 拒绝是端侧的结论，不是 Hub 的核验失败，因此不复用 `CONFIG_INVALID`。
	CodeNodeDenied = "NODE_DENIED"
)

// requiresApproval 判定该能力是否需要审批：`actuate` 与显式 state_change 一律需要。
// 未知档位按最严处理（与 `approvaldim.RequiresApproval` 同向）。
func requiresApproval(c Capability) bool {
	return c.Kind == "actuate" || c.SideEffect == "state_change"
}

// timeNow 是核验用的时钟；单独成函数便于向量与门禁固定基准时刻。
func timeNow() time.Time { return time.Now().UTC() }

// 执行方标识（§5.6 / §14.4 逐字取值）。
const (
	ExecutorNode = "node"
	ExecutorHub  = "hub"
)

// `act/result` 的 `outcome` 闭集（S31 裁决，D-159）：定义处是《权威方案》§5.6，
// 本包是代码侧唯一定义点。
//
//   - `OK`：执行成功；
//   - `FAILED`：执行了但没成（执行体报错）；产物类另有 `PLAYED`/`DISPLAYED`/`RENDERED`
//     （§14.4 完成回执口径，不在本闭集内）；
//   - `DENIED`：端侧拒绝执行（不具备能力、缺审批号、派发与本轮不符），**没有执行**。
//
// `FAILED` 与 `DENIED` 必须分开：前者说"做了没成"，后者说"没被允许做"，混成一个取值
// 会让链上无法区分权限问题与执行问题。
const (
	OutcomeOK     = "OK"
	OutcomeFailed = "FAILED"
	OutcomeDenied = "DENIED"
)

// 生命周期阶段（T16/S29）：长动作的一次执行可能要报多次。
//
// 为什么不用 `outcome` 兼职：`outcome` 回答"做成了没有"，`stage` 回答"做到哪一步"。
// 把"正在播"塞进 outcome 会让 `OK` 同时表示"已起播（还要播三分钟）"和"已经完成"——
// 一条会随时间变假的事实（M2）。
const (
	StageStarted     = "started"
	StageCompleted   = "completed"
	StageInterrupted = "interrupted"
)

// StageOf 把线上取回的空值归一成 `completed`（历史形状＝一次应答即已完成），
// 并判定其余取值是否合法（闭集之外的 stage 一律拒，避免出现第三种"半完成"）。
func StageOf(s string) (string, bool) {
	switch s {
	case "":
		return StageCompleted, true
	case StageStarted, StageCompleted, StageInterrupted:
		return s, true
	default:
		return "", false
	}
}

// IsTerminalStage 判该阶段是否结束（`started` 之外都算结束）。
func IsTerminalStage(s string) bool {
	st, ok := StageOf(s)
	return ok && st != StageStarted
}

// 永不下沉的能力种类（§5.7 / I-DOWN）由 `redlineguard` 单点定义（P11.4 收口，
// AGENTS §3 单一事实源）。`actuate` 不在此列：它是"经 Hub 批准的受控执行"，
// 属允许下沉的受控执行，不是治理下沉。

// Capability 是一条已 pin 的 node 能力（来自 P6.2 的 pin 表）。
type Capability struct {
	ID         string   `json:"id"`
	Kind       string   `json:"kind"`
	InputTypes []string `json:"input_types"`
	SideEffect string   `json:"side_effect,omitempty"`
}

// Dispatch 是 Hub 侧派发请求。
type Dispatch struct {
	TurnID       string `json:"turn_id"`
	Slot         string `json:"slot"`
	CapabilityID string `json:"capability_id"`
	PayloadRef   string `json:"payload_ref,omitempty"`
	// PinnedSlots 是构建期 pin 表里可派的 slot 集合（运行期只读）。
	PinnedSlots []string `json:"pinned_slots"`
}

// DispatchResult 是 `result/dispatch` 帧的内容。
type DispatchResult struct {
	TurnID       string `json:"turn_id"`
	Slot         string `json:"slot"`
	Decision     string `json:"decision"`
	CapabilityID string `json:"capability_id"`
	PayloadRef   string `json:"payload_ref,omitempty"`
	Executor     string `json:"executor"`
}

// Verdict 是判定结果。
type Verdict struct {
	Code      string          `json:"code"`
	Field     string          `json:"field,omitempty"`
	Detail    string          `json:"detail,omitempty"`
	Retryable bool            `json:"retryable,omitempty"`
	Frame     *DispatchResult `json:"frame,omitempty"`
}

func deny(code, field, detail string, retryable bool) Verdict {
	return Verdict{Code: code, Field: field, Detail: detail, Retryable: retryable}
}

// PlanDispatch 判定一次下沉派发是否成立，成立则产出 `result/dispatch` 帧。
//
// 判定顺序：slot 是否已 pin → 能力是否越红线 → 帧字段齐备。
// slot 未 pin 放最前：它是"该能力是否在构建期被允许下沉"的唯一依据。
func PlanDispatch(cap Capability, d Dispatch) Verdict {
	if !contains(d.PinnedSlots, d.Slot) {
		return deny(CodeCapabilityUnavail, "slot",
			fmt.Sprintf("slot %q 未在构建期 pin（运行期不得按 node 能力择优）", d.Slot), true)
	}
	if redlineguard.IsRedline(cap.Kind) {
		return deny(CodeRedline, "kind",
			fmt.Sprintf("能力 kind=%q 属治理项，永不下沉（§5.7 / I-DOWN）", cap.Kind), false)
	}
	if d.TurnID == "" || d.CapabilityID == "" {
		return deny(CodeInvalid, "dispatch",
			"turn_id 与 capability_id 均不得为空", false)
	}
	if cap.ID != d.CapabilityID {
		return deny(CodeInvalid, "capability_id",
			fmt.Sprintf("派发的 capability_id %q 与已 pin 能力 %q 不一致", d.CapabilityID, cap.ID), false)
	}
	return Verdict{Code: CodeOK, Frame: &DispatchResult{
		TurnID: d.TurnID, Slot: d.Slot, Decision: "offload",
		CapabilityID: d.CapabilityID, PayloadRef: d.PayloadRef, Executor: ExecutorNode,
	}}
}

// ActResult 是 Node 回报的 `act/result`（§5.6 逐字字段集，外加本步用于
// 校验 `effects_digest` 的 `payload`）。
type ActResult struct {
	TurnID        string `json:"turn_id"`
	ActionID      string `json:"action_id"`
	Outcome       string `json:"outcome"`
	EffectsDigest string `json:"effects_digest"`
	ApprovalRef   string `json:"approval_ref"`
	Executor      string `json:"executor"`
	UserID        string `json:"user_id"`
	Sig           string `json:"sig"`
	// Payload 是执行结果原文，仅用于本地复算 `effects_digest`，不进对外结果。
	Payload string `json:"-"`
}

// EffectsDigest 计算执行效果的摘要。域标签 `hbs/8|nodeexec|effects|` 属装载期/
// 执行期口径，不进 §7.8 冻结表（与本步不新增字节字段的裁决一致）。
func EffectsDigest(payload string) string {
	sum := sha256.Sum256([]byte("hbs/8|nodeexec|effects|" + payload))
	return "sha256:" + hex.EncodeToString(sum[:])
}

// VerifyActResult 是 Hub 侧对 Node 回报的验收入口。
//
// 判定顺序（先结构、后身份、后语义）：
//  1. 字段齐备（含 `executor:"node"`）→ 否则 `CONFIG_INVALID`；
//  2. `approval_ref` 存在（本步只判存在性，P7 再判签名与过期）→ 否则 `APPROVAL_REF_INVALID`；
//  3. `effects_digest` 与 payload 复算一致 → 否则 `CONFIG_INVALID`（结果被改）。
func VerifyActResult(a ActResult) Verdict {
	if a.TurnID == "" || a.ActionID == "" || a.Outcome == "" || a.UserID == "" || a.Sig == "" {
		return deny(CodeInvalid, "act_result",
			"turn_id/action_id/outcome/user_id/sig 均不得为空", false)
	}
	if a.Executor != ExecutorNode {
		return deny(CodeInvalid, "executor",
			fmt.Sprintf("act/result 的 executor 必须为 node（Node 不得代 Hub 回报），实得 %q", a.Executor), false)
	}
	if a.ApprovalRef == "" {
		return deny(CodeApprovalRefInvalid, "approval_ref",
			"缺 approval_ref：Node 不得自审自批（§5.6）", false)
	}
	if want := EffectsDigest(a.Payload); a.EffectsDigest != want {
		return deny(CodeInvalid, "effects_digest",
			fmt.Sprintf("effects_digest 与执行结果不符（期望 %s）", want), false)
	}
	return Verdict{Code: CodeOK}
}

// actCanonical 是 `act/result` 的签名原文（域标签 + 五个判定字段）。
//
// 不含 `sig` 自身：签名不能覆盖签名。`approval_ref` 必须进原文——它是"谁批的"，
// 被换掉就等于换了一次授权，必须能被签名钉住。
func actCanonical(a ActResult) []byte {
	return []byte("hbs/8|nodeexec|act|" + a.TurnID + "|" + a.ActionID + "|" +
		a.Outcome + "|" + a.EffectsDigest + "|" + a.ApprovalRef)
}

// SignAct 用 Node 身份私钥签 `act/result`（P15.1：回报要能被 Hub 认出是哪个设备发的）。
func SignAct(priv ed25519.PrivateKey, a ActResult) string {
	if len(priv) == 0 {
		return ""
	}
	return "ed25519:" + hex.EncodeToString(ed25519.Sign(priv, actCanonical(a)))
}

// VerifyActSig 在 Hub 侧用注册表里的 Node 公钥验 `act/result` 签名。
//
// 空签名、缺前缀、验签失败一律 false：不 fail-open。
func VerifyActSig(pub ed25519.PublicKey, a ActResult) bool {
	const prefix = "ed25519:"
	if len(pub) != ed25519.PublicKeySize || len(a.Sig) <= len(prefix) || a.Sig[:len(prefix)] != prefix {
		return false
	}
	raw, err := hex.DecodeString(a.Sig[len(prefix):])
	if err != nil {
		return false
	}
	return ed25519.Verify(pub, actCanonical(a), raw)
}

// VerifyActResultFor 是按能力档位决定"要不要 `approval_ref`"的验收口径（P15.1）。
//
// 与 `VerifyActResult` 的差别只有一条：**只读能力**（不需要审批的那些）不要求
// `approval_ref`——只读自主动作本来就没有审批单，硬要一个引用只会逼出伪造引用。
// 结构、executor、摘要三项校验与 `VerifyActResult` 完全一致，不放松。
func VerifyActResultFor(cap Capability, a ActResult) Verdict {
	if a.TurnID == "" || a.ActionID == "" || a.Outcome == "" || a.UserID == "" || a.Sig == "" {
		return deny(CodeInvalid, "act_result",
			"turn_id/action_id/outcome/user_id/sig 均不得为空", false)
	}
	if a.Executor != ExecutorNode {
		return deny(CodeInvalid, "executor",
			fmt.Sprintf("act/result 的 executor 必须为 node（Node 不得代 Hub 回报），实得 %q", a.Executor), false)
	}
	if requiresApproval(cap) && a.ApprovalRef == "" {
		return deny(CodeApprovalRefInvalid, "approval_ref",
			"受控执行缺 approval_ref：Node 不得自审自批（§5.6）", false)
	}
	if want := EffectsDigest(a.Payload); a.EffectsDigest != want {
		return deny(CodeInvalid, "effects_digest",
			fmt.Sprintf("effects_digest 与执行结果不符（期望 %s）", want), false)
	}
	return Verdict{Code: CodeOK}
}

// CommitFor 是 `Commit` 的按能力档位版本（P15.1 只读自主走这里）。
func (h *Hub) CommitFor(cap Capability, a ActResult) (Verdict, ToolResult, bool) {
	if v := VerifyActResultFor(cap, a); v.Code != CodeOK {
		return v, ToolResult{}, false
	}
	tr := ToolResult{
		TurnID: a.TurnID, ActionID: a.ActionID, Outcome: a.Outcome,
		CapabilityID: cap.ID, Executor: ExecutorNode, UserID: a.UserID,
		ApprovalRef: a.ApprovalRef,
	}
	h.events = append(h.events, tr)
	return Verdict{Code: CodeOK}, tr, true
}

// ToolResult 是 Hub 单写进会话事件日志的 `tool/result`。
type ToolResult struct {
	TurnID       string `json:"turn_id"`
	ActionID     string `json:"action_id"`
	Outcome      string `json:"outcome"`
	CapabilityID string `json:"capability_id"`
	Executor     string `json:"executor"`
	UserID       string `json:"user_id"`
	// ApprovalRef 保留引用以便审计回溯（不是裁决本身）。
	ApprovalRef string `json:"approval_ref"`
}

// Writer 是"Hub 单写"的抽象。Node 侧拿不到写入权——这是 §5.6 / I-DOWN 的
// 落点，本包用类型边界表达：只有 Hub 持有 `*Hub`，Node 侧只能产出 `ActResult`。
type Hub struct {
	events []ToolResult
}

// NewHub 建立 Hub 侧写入端。
func NewHub() *Hub { return &Hub{} }

// Commit 核验回报并单写 `tool/result`。核验不过即不写（不 fail-open）。
func (h *Hub) Commit(capID string, a ActResult) (Verdict, ToolResult, bool) {
	if v := VerifyActResult(a); v.Code != CodeOK {
		return v, ToolResult{}, false
	}
	tr := ToolResult{
		TurnID: a.TurnID, ActionID: a.ActionID, Outcome: a.Outcome,
		CapabilityID: capID, Executor: ExecutorNode, UserID: a.UserID,
		ApprovalRef: a.ApprovalRef,
	}
	h.events = append(h.events, tr)
	return Verdict{Code: CodeOK}, tr, true
}

// Events 返回已写入的 `tool/result`，按写入顺序（供审计核对单写与顺序）。
func (h *Hub) Events() []ToolResult {
	return append([]ToolResult(nil), h.events...)
}

// Executor 是 Node 侧执行器的签名：给定 IR slot 与载荷，返回结果原文。
// 真实实现由场景的能力积木提供；本步只验证链路。
type Executor func(slot, payload string) (string, error)

// Node 是 Node 侧执行端。它**不持有** `*Hub`，因此无法写会话事件（类型边界守住 I-DOWN）。
type Node struct {
	// Capabilities 是 Node 当前实际具备的能力 id（来自 `capability/announce`）。
	Capabilities []string
	exec         Executor
	// gate 是 `actuate/pre-execute` 的审批核验器（P7.4 真实接线）。
	// 零值（未接）时 actuate 一律拒绝：没有核验器就等于没有审批服务。
	gate *approvalgate.Gate
	// delegated 为真表示"审批裁决在 Hub，端侧只执行并原样回填 `approval_ref`"。
	// P15.2 的真实拓扑即此：端侧没有裁决存储，也无法核验别处作出的结论；
	// 端侧能做的只有"非空即受托执行"，核验由 Hub 在派发前后各做一次。
	delegated bool
}

// NewNode 建立 Node 执行端（未接审批核验器：`actuate` 会被拒，只适合只读能力）。
func NewNode(caps []string, exec Executor) *Node {
	return &Node{Capabilities: caps, exec: exec}
}

// NewNodeGuarded 建立带审批核验的 Node 执行端（`actuate/pre-execute` 的真实接线）。
func NewNodeGuarded(caps []string, exec Executor, gate *approvalgate.Gate) *Node {
	return &Node{Capabilities: caps, exec: exec, gate: gate}
}

// NewNodeDelegated 建立"审批由 Hub 裁决"的 Node 执行端（P15.2 派发段使用）。
//
// 与 `NewNode` 的区别只有一个：受控动作**允许执行**，但要求 `approval_ref` 非空。
// 它不构成第二条裁决入口——端侧不判断放行与否，只把 Hub 给的 ref 原样回报，
// Hub 侧 `VerifyActResultFor` 与 `approvalgate` 仍会各核一次（缺 ref 或 ref 不是本次派发的都拒）。
func NewNodeDelegated(caps []string, exec Executor) *Node {
	return &Node{Capabilities: caps, exec: exec, delegated: true}
}

// Execute 执行一次派发并产出 `act/result`。
//
// 若 Node 当前不具备该能力 → `CAPABILITY_UNAVAILABLE`（可重试，由 Hub 按 §5.4 回退）。
// 这是"能力漂移"在链路层的落点：不假装执行成功，也不改 pin。
func (n *Node) Execute(cap Capability, d Dispatch, actionID, userID, sig, approvalRef string) (ActResult, Verdict) {
	if !contains(n.Capabilities, cap.ID) {
		return ActResult{}, deny(CodeCapabilityUnavail, "capability_id",
			fmt.Sprintf("Node 当前不具备能力 %q（须由 Hub 按 §5.4 回退）", cap.ID), true)
	}
	// `actuate/pre-execute` 的审批核验（P7.4 真实接线）：受控执行一律先核 `approval_ref`。
	// 判定顺序放在能力判定之后、执行之前：不具备能力不必谈审批，具备能力未获批不得执行。
	if requiresApproval(cap) {
		switch {
		case n.gate != nil:
			want := EffectsDigest(d.Slot + "|" + d.PayloadRef)
			v := n.gate.ActuatePreExecute(approvalRef, approvalgate.Action{
				Method: "actuate", ParamsDigest: want, SideEffect: "state_change"}, timeNow())
			if !v.Allowed {
				code := CodeApprovalRefInvalid
				if v.Code == CodeApprovalUnavailable {
					code = CodeApprovalUnavailable
				}
				return ActResult{}, deny(code, "approval_ref", v.Code+"/"+v.Detail, false)
			}
		case n.delegated:
			// 受托模式：只要求非空，不判断放行（裁决在 Hub，端侧不设第二入口）。
			if approvalRef == "" {
				return ActResult{}, deny(CodeApprovalRefInvalid, "approval_ref",
					"受控执行缺 approval_ref（Hub 未批准即不得执行）", false)
			}
		default:
			return ActResult{}, deny(CodeApprovalUnavailable, "approval_ref", "NO_APPROVAL_GATE", false)
		}
	}
	out, err := n.exec(d.Slot, d.PayloadRef)
	if err != nil {
		// 执行失败也是一条结果事实：仍产出 act/result，由 Hub 记录（outcome=FAILED）。
		return ActResult{
			TurnID: d.TurnID, ActionID: actionID, Outcome: OutcomeFailed,
			EffectsDigest: EffectsDigest(""), ApprovalRef: approvalRef,
			Executor: ExecutorNode, UserID: userID, Sig: sig, Payload: "",
		}, Verdict{Code: CodeOK}
	}
	return ActResult{
		TurnID: d.TurnID, ActionID: actionID, Outcome: OutcomeOK,
		EffectsDigest: EffectsDigest(out), ApprovalRef: approvalRef,
		Executor: ExecutorNode, UserID: userID, Sig: sig, Payload: out,
	}, Verdict{Code: CodeOK}
}

func contains(xs []string, want string) bool {
	for _, x := range xs {
		if x == want {
			return true
		}
	}
	return false
}

// SortedCaps 返回排序后的能力 id，供审计复现。
func SortedCaps(caps []string) []string {
	out := append([]string(nil), caps...)
	sort.Strings(out)
	return out
}
