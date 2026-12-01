package nodeclient

// dispatch.go 是 P15.1 的端侧执行段：收到 `result/dispatch` → 用 `nodeexec` 执行 →
// 回报完整 `act/result`（《权威方案》§5.6 / §14.4）。
//
// 端侧只做"执行并回报"，不做审批、不写链：审批在 Hub 的 `actuate/pre-execute` 端口，
// 写 `tool/result` 是 Hub 的单写权（I-DOWN）。本文件把这两件事**不实现**，而不是
// "实现了但不信任"——类型边界比口头约定可靠。
//
// P15.2：派发里带了 `approval_ref` 时原样回填到 `act/result`。端侧**不校验也不使用**
// 这个审批号的含义——它只是"Hub 批准过的那次动作"的标识，核验在 Hub 侧；
// 端侧改写成别的值会被 Hub 的"与本次派发不符"判据拒掉。

import (
	"crypto/ed25519"
	"fmt"
	"time"

	"github.com/jakylee/hornet-harness-plus/internal/basecopy/l1/nodeexec"
	"github.com/jakylee/hornet-harness-plus/internal/basecopy/l1/turn"
	"github.com/jakylee/hornet-harness-plus/internal/basecopy/l2/wire"
)

// 端侧认识的 pin 表条目：与 Hub 侧 `hubsvc.ToolSlotEcho`/`ToolCapEcho`/`ActSlotAct`/`ActCapAct` 同字面。
const (
	DispatchSlotEcho = "echo.route"
	DispatchCapEcho  = "hbs.dev.tool.echo"
	// DispatchOutEcho 是 `echo.route` 的执行结果前缀：让 Hub 侧 `effects_digest` 有确定输入。
	DispatchOutEcho = "route:"

	// DispatchSlotAct 是受控执行 slot（P15.2）。
	DispatchSlotAct = "actuate.route"
	DispatchCapAct  = "hbs.dev.actuate.route"
	// DispatchOutAct 是受控执行的输出前缀；与只读前缀不同，便于在链上区分两类动作。
	DispatchOutAct = "act:"

	// ObserveCapID 是 T13 的旁观者角色声明 id（`kind=display_render`）。
	// 与 Hub 侧场景配置里的 `observe.capability_id` 同一个字面：改一处即两侧漂移，
	// 因此这里只作"端侧默认"，真正的门槛值由场景声明（`scene.json`）决定。
	ObserveCapID = "hbs.dev.display_render.viewer"

	// DispatchSlotMedia / DispatchCapMedia 是长动作（T16）：播放是一段持续状态，
	// 不是"一次叫就做完"的动作——所以它的回报必须分阶段。
	DispatchSlotMedia = "media.play"
	DispatchCapMedia  = "hbs.dev.tool.media"
	// DispatchOutMedia 是媒体执行结果前缀（摘要输入），与其余两类前缀分开。
	DispatchOutMedia = "media:"

	// MediaPlayDefault 是一次媒体播放的默认时长（端侧模拟，真实播放器由后续批次接）。
	// 它不是契约值：只是"这次播放多久"的端侧参数，由 `Options.MediaPlayMs` 覆盖。
	MediaPlayDefault = 300 * time.Millisecond
)

// handleDispatch 执行一次派发并回报 `act/result`。
//
// `intentText` 是本轮 intent 的原文：`payload_ref` 取它的摘要，端侧据此确认"派给我的是
// 这一轮"，而不是拿另一个回合的派发来复用回报。
//
// T5（S31/D-159）：**端侧拒绝也要回一条结论**。以前"不具备能力 / 缺审批号 / 派发与本轮
// 不符 / 执行被拒"一律 `return error`，于是 Hub 侧只看到"派发没有回报"，链上留下的是
// "不知道发生了什么"；现在统一回签名的 `act/result{outcome:"DENIED"}`，由 Hub 落
// `tool/denied{code:"NODE_DENIED"}`。只有**写帧失败**才返回 `ErrStreamBroken`（那是真断链）。
func handleDispatch(body map[string]any, res *Result, priv ed25519.PrivateKey, intentText string,
	send func(string, map[string]any) error, playMs time.Duration) error {
	f, err := wire.ParseDispatch(body)
	if err != nil {
		return fmt.Errorf("%w：派发帧不合规：%v", ErrProtocol, err)
	}
	// deny 回一条"我没做、原因如下"的结论。正文只放码与理由（Hub 复算摘要即取这段文本），
	// 不放派发参数——回执不是把 Hub 送来的东西再抄一遍。
	deny := func(r codeReason) error {
		payload := r.code + "|" + r.detail
		a := nodeexec.ActResult{
			TurnID: f.TurnID, ActionID: wire.ActionID(f.TurnID, f.Slot),
			Outcome: nodeexec.OutcomeDenied, EffectsDigest: nodeexec.EffectsDigest(payload),
			ApprovalRef: f.ApprovalRef, Executor: nodeexec.ExecutorNode,
			UserID: res.DeviceID, Payload: payload,
		}
		a.Sig = nodeexec.SignAct(priv, a)
		res.Denied++
		// DENIED 不进 ToolLastOutcome：那是"最后一个执行结论"，拒绝不是执行。
		if err := send(wire.TypeActResult, wire.ActFullBody(
			a.TurnID, a.ActionID, a.Outcome, a.EffectsDigest, a.ApprovalRef,
			a.Executor, a.UserID, a.Sig, a.Payload)); err != nil {
			return fmt.Errorf("%w：回 DENIED 回执失败：%w", ErrStreamBroken, err)
		}
		return nil
	}

	if f.PayloadRef != turn.Digest(intentText) {
		return deny(codeReason{"PAYLOAD_MISMATCH", "派发的 payload_ref 与本轮 intent 摘要不符"})
	}
	var (
		cap      nodeexec.Capability
		prefix   string
		approval string
		media    bool
	)
	switch {
	case f.Slot == DispatchSlotEcho && f.CapabilityID == DispatchCapEcho:
		cap = nodeexec.Capability{ID: DispatchCapEcho, Kind: "tool", InputTypes: []string{"text"}, SideEffect: "read_only"}
		prefix = DispatchOutEcho
	case f.Slot == DispatchSlotAct && f.CapabilityID == DispatchCapAct:
		if f.ApprovalRef == "" {
			// Hub 没给审批号却派了受控动作：不能执行，但也不能闷头断链——回 DENIED。
			return deny(codeReason{"APPROVAL_REF_INVALID", "受控派发缺 approval_ref（P15.2 起受控动作必须带审批号）"})
		}
		cap = nodeexec.Capability{ID: DispatchCapAct, Kind: "actuate", InputTypes: []string{"text"}, SideEffect: "state_change"}
		prefix = DispatchOutAct
		approval = f.ApprovalRef
	case f.Slot == DispatchSlotMedia && f.CapabilityID == DispatchCapMedia:
		// T16：媒体是 `read_only` 的持续动作（S30 按场景免批），因此不需要 approval_ref。
		cap = nodeexec.Capability{ID: DispatchCapMedia, Kind: "tool", InputTypes: []string{"text"}, SideEffect: "read_only"}
		prefix = DispatchOutMedia
		media = true
	default:
		return deny(codeReason{"SLOT_UNKNOWN", fmt.Sprintf("收到不认识的派发：slot=%q capability=%q", f.Slot, f.CapabilityID)})
	}
	if media {
		// 分阶段回报：先 `started`，终态由定时器回（见 media.go）。
		return startMedia(f, res, priv, intentText, send, playMs)
	}
	slot := f.Slot
	// P15.2：端侧用"受托执行"形态——审批裁决在 Hub，端侧不设第二入口，只要求 ref 非空。
	node := nodeexec.NewNodeDelegated([]string{cap.ID}, func(s, _ string) (string, error) {
		if s != slot {
			return "", fmt.Errorf("%w：未实现 slot %q", ErrProtocol, s)
		}
		return prefix + intentText, nil
	})
	d := nodeexec.Dispatch{
		TurnID: f.TurnID, Slot: f.Slot, CapabilityID: f.CapabilityID,
		PayloadRef: f.PayloadRef, PinnedSlots: []string{f.Slot},
	}
	a, v := node.Execute(cap, d, wire.ActionID(f.TurnID, f.Slot), res.DeviceID, "", approval)
	if v.Code != nodeexec.CodeOK {
		// 拒绝一个派发是业务性结论，不是链路故障（T5）：回 DENIED，连接继续。
		return deny(codeReason{codeOfVerdict(v.Code), v.Detail})
	}
	a.Sig = nodeexec.SignAct(priv, a)
	res.Tools++
	res.ToolLastOutcome = a.Outcome
	return send(wire.TypeActResult, wire.ActFullBody(
		a.TurnID, a.ActionID, a.Outcome, a.EffectsDigest, a.ApprovalRef,
		a.Executor, a.UserID, a.Sig, a.Payload))
}

// codeReason 是 DENIED 回执的"码 + 理由"，两者拼成回执正文（Hub 复算摘要即取这段文本）。
type codeReason struct{ code, detail string }

// codeOfVerdict 把 `nodeexec` 的判定码原样搬进回执正文：Hub 已能识别这些码，
// 端侧不再另造一套字面量（否则两套码表迟早对不上）。
func codeOfVerdict(code string) string {
	if code == "" {
		return nodeexec.CodeInvalid
	}
	return code
}
