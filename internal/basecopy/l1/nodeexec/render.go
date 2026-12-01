// `hub_render` 路径（《权威方案》§12.7「下沉语义等价」、「§5.7 / I-DOWN」边界）。
//
// 下沉语义等价的可判定形式：**同一能力无关 IR** 在 `offload`（Node 执行后回报）与
// `hub_render`（Hub 本地渲染）两种执行方下，用户可感知结果的内容摘要（`effects_digest`）
// 与 `outcome` 必须一致；只允许执行方、往返次数与成本分布不同。
//
// 本文件只补 Hub 本地渲染这一侧（`RenderLocal`）。Node 侧在 `nodeexec.go` 的
// `Node.Execute` 里，两侧共用 `EffectsDigest` 与 `Executor` 取值，避免"两套摘要口径"。
package nodeexec

import (
	"fmt"
)

// RenderResult 是 `hub_render` 的一次渲染产物：与 `ToolResult` 同形（Hub 单写），
// 外加内容摘要供等价性比对（`ToolResult` 本身只留引用与判定，不留正文摘要）。
type RenderResult struct {
	ToolResult
	// Digest 是渲染内容摘要（`EffectsDigest`），只用于等价性比对与审计回溯，
	// 不写入 `tool/result` 事件正文。
	Digest string
}

// RenderLocal 走 `hub_render`：Hub 本地按同一 IR（slot + 载荷）渲染，不派发到 Node。
//
// 三条边界：
//   - 结果由 **Hub 单写**（`*Hub` 持有写入权，Node 侧拿不到）；
//   - 不要求 `approval_ref`：本路径不产生 Node 侧自审自批问题，审批仍由调用方在
//     前置阶段完成（`RenderLocal` 不越过审批红线，它只是"谁来渲染"的选择）；
//   - 治理项（`fact_append`/`approval_judge`/`trust_root`/`contract_recon`/`budget_judge`）
//     本就在 Hub 侧，走本路径合法；不得因为"走了 hub_render"就把治理动作下沉。
//
// 执行器错误时仍产出结果事实（`outcome=failed`，摘要取空内容摘要），与 Node 侧一致。
func (h *Hub) RenderLocal(capID, turnID, actionID, userID, slot, payload string, exec Executor) (RenderResult, Verdict) {
	if capID == "" || turnID == "" || actionID == "" || userID == "" {
		return RenderResult{}, deny(CodeInvalid, "render_local",
			"capability_id/turn_id/action_id/user_id 均不得为空", false)
	}
	if exec == nil {
		return RenderResult{}, deny(CodeInvalid, "render_local", "缺少本地执行器", false)
	}
	out, err := exec(slot, payload)
	outcome := "OK"
	if err != nil {
		// 失败也要留事实：摘要取空内容摘要，outcome 走既有 `failed`。
		out = ""
		outcome = OutcomeFailed
	}
	digest := EffectsDigest(out)
	tr := ToolResult{
		TurnID: turnID, ActionID: actionID, Outcome: outcome,
		CapabilityID: capID, Executor: ExecutorHub, UserID: userID,
		// hub_render 不需要 node 的 approval_ref；字段留空即"无 node 回报"，
		// 不伪造一个引用（伪造引用等于把本地渲染伪装成受审执行）。
		ApprovalRef: "",
	}
	h.events = append(h.events, tr)
	return RenderResult{ToolResult: tr, Digest: digest}, Verdict{Code: CodeOK}
}

// SameSemantics 判断两条结果在"用户可感知语义"上是否等价（§12.7 下沉语义等价）：
// `outcome`、`capability_id`、`turn_id`、`action_id` 一致，且内容摘要一致；
// `executor` 允许不同（`node` vs `hub`），这正是"只改执行方"的落点。
func SameSemantics(a ToolResult, aDigest string, b ToolResult, bDigest string) error {
	if a.Outcome != b.Outcome {
		return fmt.Errorf("outcome 不一致: %s / %s", a.Outcome, b.Outcome)
	}
	if a.CapabilityID != b.CapabilityID {
		return fmt.Errorf("capability_id 不一致: %s / %s", a.CapabilityID, b.CapabilityID)
	}
	if a.TurnID != b.TurnID || a.ActionID != b.ActionID {
		return fmt.Errorf("turn/action 不一致: %s#%s / %s#%s", a.TurnID, a.ActionID, b.TurnID, b.ActionID)
	}
	if aDigest != bDigest {
		return fmt.Errorf("内容摘要不一致: %s / %s", aDigest, bDigest)
	}
	return nil
}
