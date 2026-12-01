package wire

// dispatch.go 是 P15.1 的 `result/dispatch` 与 `act/result` 两条业务帧。
//
// 两帧的形状取自《权威方案》§14.4 的定义处，逐字不改字段名：
//
//	result/dispatch  {turn_id, slot, decision, capability_id, payload_ref, executor}
//	act/result       {turn_id, action_id, outcome, effects_digest, approval_ref,
//	                  executor:"node", user_id, sig}
//
// P14.3 已有 `ActResultBody`（只有 `turn_id/outcome/executor/audio_digest`），那是语音
// 播放回报的最小形状，不是 §14.4 的完整形状。本文件的 `ActFullBody` 才是完整字段集，
// 两者共存：语音回执照旧走最小形状，动作执行走完整形状，互不改写。

import (
	"fmt"
)

// TypeResultDispatch 是 Hub → Node 的派发帧。
const TypeResultDispatch = "result/dispatch"

// TypeActCancel 是 Hub → Node 的取消帧（T16/S29）：让在播的长动作停下来。
//
// 为什么单开一条帧而不是"再发一次派发"：派发的语义是"再执行一次"，用派发表达"停止"
// 会让端侧无从分辨；取消必须有独立的名字，才能说清"这次不是新动作"。
const TypeActCancel = "act/cancel"

// CancelFrame 是 `act/cancel` 的结构化视图。
type CancelFrame struct {
	TurnID   string
	ActionID string
	// Reason 是取消原因（`superseded`=被后来者顶掉，`user_stop`=用户停止）。
	// 它只用于解释，不参与任何判定：取消是 Hub 的决定，端侧只需照做并回报 `interrupted`。
	Reason string
}

// CancelBody 组 `act/cancel`。
func CancelBody(turnID, actionID, reason string) map[string]any {
	return map[string]any{"turn_id": turnID, "action_id": actionID, "reason": reason}
}

// ParseCancel 解 `act/cancel`；缺 `action_id` 即错（没有动作号的取消无从落地）。
func ParseCancel(body map[string]any) (CancelFrame, error) {
	f := CancelFrame{
		TurnID:   stringOf(body, "turn_id"),
		ActionID: stringOf(body, "action_id"),
		Reason:   stringOf(body, "reason"),
	}
	if f.ActionID == "" {
		return CancelFrame{}, fmt.Errorf("wire: act/cancel 缺 action_id")
	}
	if f.Reason == "" {
		f.Reason = "superseded"
	}
	return f, nil
}

// DecisionOffload 是 §5.4 决策表里"下沉执行"的取值。
const DecisionOffload = "offload"

// DispatchFrame 是 `result/dispatch` 的结构化视图。
//
// P15.2 增可选字段 `approval_ref`：受控动作（`side_effect ≥ state_change`）的审批号必须
// 随派发交给端侧，端侧再原样放进 `act/result`——否则 Hub 收到的回报无法与"批准过的那次动作"
// 对上。只读派发不写该字段（空值即"不需要审批"，与 §5.6 的口径一致）。
type DispatchFrame struct {
	TurnID       string
	Slot         string
	Decision     string
	CapabilityID string
	PayloadRef   string
	ApprovalRef  string
	Executor     string
}

// DispatchBody 组 `result/dispatch`。
func DispatchBody(turnID, slot, decision, capabilityID, payloadRef, approvalRef, executor string) map[string]any {
	b := map[string]any{
		"turn_id":       turnID,
		"slot":          slot,
		"decision":      decision,
		"capability_id": capabilityID,
		"executor":      executor,
	}
	if payloadRef != "" {
		b["payload_ref"] = payloadRef
	}
	if approvalRef != "" {
		b["approval_ref"] = approvalRef
	}
	return b
}

// ParseDispatch 解 `result/dispatch`；字段缺失即错，不做"取默认值"式宽容。
func ParseDispatch(body map[string]any) (DispatchFrame, error) {
	f := DispatchFrame{
		TurnID:       stringOf(body, "turn_id"),
		Slot:         stringOf(body, "slot"),
		Decision:     stringOf(body, "decision"),
		CapabilityID: stringOf(body, "capability_id"),
		PayloadRef:   stringOf(body, "payload_ref"),
		ApprovalRef:  stringOf(body, "approval_ref"),
		Executor:     stringOf(body, "executor"),
	}
	if f.TurnID == "" || f.Slot == "" || f.CapabilityID == "" {
		return DispatchFrame{}, fmt.Errorf("wire: result/dispatch 缺 turn_id/slot/capability_id")
	}
	if f.Decision == "" {
		f.Decision = DecisionOffload
	}
	return f, nil
}

// ActFullBody 组完整的 `act/result`（§14.4 字段集）。
func ActFullBody(turnID, actionID, outcome, effectsDigest, approvalRef, executor, userID, sig, effectsText string) map[string]any {
	return ActFullBodyWithStage(turnID, actionID, outcome, effectsDigest, approvalRef, executor, userID, sig, effectsText, "")
}

// ActFullBodyWithStage 在完整形状上带 `stage`（T16/S29）：`started`/`completed`/`interrupted`。
//
// `stage` 为空即不写该字段：历史形状（一次应答=已完成）保持逐字不变，旧端与旧门禁零影响。
func ActFullBodyWithStage(turnID, actionID, outcome, effectsDigest, approvalRef, executor, userID, sig,
	effectsText, stage string) map[string]any {
	b := map[string]any{
		"turn_id":        turnID,
		"action_id":      actionID,
		"outcome":        outcome,
		"effects_digest": effectsDigest,
		"approval_ref":   approvalRef,
		"executor":       executor,
		"user_id":        userID,
		"sig":            sig,
	}
	// P15.1：只读自主的结果正文放正文里（不进信封、不改信封形状），Hub 据它复算
	// `effects_digest`——不把"无法复算的摘要"当已验证。
	if effectsText != "" {
		b["effects_text"] = effectsText
	}
	if stage != "" {
		b["stage"] = stage
	}
	return b
}

// ActFrame 是完整 `act/result` 的结构化视图。
type ActFrame struct {
	TurnID        string
	ActionID      string
	Outcome       string
	EffectsDigest string
	ApprovalRef   string
	Executor      string
	UserID        string
	Sig           string
	// EffectsText 是执行结果正文，仅用于 Hub 复算摘要（§14.4 未定义此字段，属正文扩展）。
	EffectsText string
	// Stage 是生命周期阶段（T16）：`started`/`completed`/`interrupted`；空 = `completed`
	// （历史形状里"一次应答"就是已完成，不得把空值读成"未知"）。
	Stage string
}

// ParseActFull 解完整 `act/result`。
//
// `outcome` 的取值定义处未枚举（§5.6 示例用 "played"），本层只要求非空，不判枚举。
func ParseActFull(body map[string]any) (ActFrame, error) {
	f := ActFrame{
		TurnID:        stringOf(body, "turn_id"),
		ActionID:      stringOf(body, "action_id"),
		Outcome:       stringOf(body, "outcome"),
		EffectsDigest: stringOf(body, "effects_digest"),
		ApprovalRef:   stringOf(body, "approval_ref"),
		Executor:      stringOf(body, "executor"),
		UserID:        stringOf(body, "user_id"),
		Sig:           stringOf(body, "sig"),
		EffectsText:   stringOf(body, "effects_text"),
		Stage:         stringOf(body, "stage"),
	}
	if f.TurnID == "" || f.ActionID == "" || f.Outcome == "" || f.EffectsDigest == "" ||
		f.Executor == "" || f.UserID == "" || f.Sig == "" {
		return ActFrame{}, fmt.Errorf("wire: act/result 缺必需字段（turn_id/action_id/outcome/effects_digest/executor/user_id/sig）")
	}
	return f, nil
}

// stringOf 取字符串字段；数字帧（seq 等）不在此层用，故不设数值分支。
func stringOf(m map[string]any, k string) string {
	switch v := m[k].(type) {
	case string:
		return v
	case nil:
		return ""
	default:
		return ""
	}
}

// ActionID 是"回合内动作序号"的构造：`<turn_id>:<slot>`。
//
// 不用随机值：`action_id` 要能和 `result/dispatch` 对上，随机值会让"回报属于哪次派发"
// 无从核对；回合串行（S21）保证同一回合内 slot 不重名。
func ActionID(turnID, slot string) string { return turnID + ":" + slot }
