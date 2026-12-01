package hubsvc

// media.go 是 T16（S29）的 Hub 侧：长动作的生命周期与取消。
//
// 结论前置：**长动作不再是"一次应答"，而是"起播 → 播完 / 被打断"**。
//   - `OK` 只说明"这一刻做成了"；媒体播三分钟这件事，`OK` 立刻会变假（M2）。
//   - 回合结束后音乐还在播，就必须有地方存"正在播"（M4），否则下一回合无从判断
//     这是不是一次"再播一次"。
//   - 语音与媒体抢同一个喇叭，所以"在播"必须成为语音决策的输入（M5），
//     否则音乐响着的同一秒会再叠一段播报。
//
// 落链形态（§5.6 复用 `tool/result`，不新增审计事件名）：
//
//	tool/result {turn_id, action_id, outcome, capability_id, executor,
//	             effects_digest, approval_ref, stage}
//
// `stage` ∈ `started`/`completed`/`interrupted`。历史形状不带 `stage`，读作"completed"。
//
// 四条判定：
//
//  1. **起播即落链**：收到 `started` 就写一条 `tool/result{stage:started}`，
//     并记下"在播"。不等播完再写——那就等于把"已起播"的事实押在"能播完"上。
//  2. **终态只认一个**：`completed`/`interrupted` 任一到达即结算并清空"在播"；
//     同一 `action_id` 再来的终态不再写事实（落 `tool/denied{detail:receipt_after_cancel}`），
//     否则一次播放会在链上压出两条互相矛盾的结论。
//  3. **取消必须是 Hub 的决定**：新的媒体动作到来时，若已有在播者，先发 `act/cancel`，
//     等到 `interrupted` 才派新的；取消没被确认也要能继续（落一条超时结论，不留悬挂状态）。
//  4. **占用影响语音，不改授权**：媒体在播时语音落 `render/fallback{reason:media_busy, to:skip}`，
//     不写任何授权面字段（C12/I4）。

import (
	"time"

	"github.com/jakylee/hornet-harness-plus/internal/basecopy/l1/audit"
	"github.com/jakylee/hornet-harness-plus/internal/basecopy/l1/irschema"
	"github.com/jakylee/hornet-harness-plus/internal/basecopy/l1/nodeexec"
	"github.com/jakylee/hornet-harness-plus/internal/basecopy/l1/renderfallback"
	"github.com/jakylee/hornet-harness-plus/internal/basecopy/l1/renderplan"
	"github.com/jakylee/hornet-harness-plus/internal/basecopy/l2/wire"
)

// 媒体 slot / 能力 id 常量：与 `scene.json` 的 `settings.tools.allow`、端侧声明同字面。
const (
	// MediaSlotPlay 是长动作 slot（`media.play`）。S30：媒体动作若声明 `read_only`
	// 即按场景声明免批——播放不改变可审计的系统状态，但它**确实**要占喇叭，
	// 所以进入 M5 的判定，而不是当作"无副作用即无关"。
	MediaSlotPlay = "media.play"
	// MediaCapPlay 必须让 kind 段与能力种类一致：这里是 `tool`（只读工具面调用）。
	//
	// 为什么不是 `actuate`：`nodeexec.requiresApproval` 对 `kind=actuate` 一律要求
	// `approval_ref`，而播放没有审批单——硬报 actuate 就只能伪造一个引用。S30 的口径
	// 本来就是"只读（`side_effect=read_only`）的媒体动作按场景免批"，因此与 `tool` 一致。
	MediaCapPlay = "hbs.dev.tool.media"

	// speakTTSNodeCap 是端侧语音能力 id（与 `nodeclient` 同字面）：`media_busy` 回退里
	// 要指出"本来要用哪一项能力"。
	speakTTSNodeCap = "hbs.dev.speak_tts.local"

	// MediaStageWait 是派发后等**首个**回执的阶段窗口：起播迟迟不回就是没起播。
	MediaStageWait = 10 * time.Second
	// MediaCancelWait 是发取消后等 `interrupted` 的窗口：等不到也要继续，
	// 但要落一条"取消未确认"的结论，而不是让状态悬挂。
	MediaCancelWait = 3 * time.Second

	// CancelCodeSuperseded 是"在播动作被新动作顶掉"的归类码（进 `tool/denied` 的 `code`）。
	//
	// 不复用 `TOOL_WAIT_TIMEOUT`：那会让链上分不清"等回执超时"与"我主动取消了它"，
	// 而这两件事的责任方完全不同（一个是对端没回，一个是 Hub 让它停）。
	CancelCodeSuperseded = "ACT_SUPERSEDED"
)

// mediaStageD 取阶段窗口（测试注入更短值）。
func (l *turnLoop) mediaStageD() time.Duration {
	if l.mediaStageWait > 0 {
		return l.mediaStageWait
	}
	return MediaStageWait
}

// mediaCancelD 取取消确认窗口（测试注入更短值）。
func (l *turnLoop) mediaCancelD() time.Duration {
	if l.mediaCancelWait > 0 {
		return l.mediaCancelWait
	}
	return MediaCancelWait
}

// dispatchMedia 派发一次媒体动作并等首个阶段回报。
//
// 返回 false 只表示连接坏了；业务性结论（起播/失败/拒绝/超时）都落链后返回 true。
func (l *turnLoop) dispatchMedia(turnID, userID, text string) bool {
	if !containsStr(l.a.toolsAllow, MediaSlotPlay) {
		return true
	}
	if _, ok := findCap(l.sess.NodeCaps(), MediaCapPlay); !ok {
		return true
	}
	if l.refuseIfDegraded(turnID, MediaSlotPlay) {
		return true
	}
	// T21-B（S35/D-167）：授予面即闸门。判在取消之前——不覆盖就不该为它先打断在播的
	// 那一首：拒了还不影响正在播的东西，才叫"没派发"。
	if !l.grantGate(turnID, MediaSlotPlay, MediaCapPlay) {
		l.denied(turnID, userID, MediaSlotPlay, GrantDeniedCode, GrantDeniedDetail)
		return true
	}
	// 已有在播动作：先取消。不取消就派新的，等于同时"正在播两首"——端侧只能二选一，
	// 链上却会留下两条 started。
	if !l.cancelPlaying() {
		return false
	}
	p := toolPlan{turnID: turnID, userID: userID, payload: text, slot: MediaSlotPlay, capID: MediaCapPlay}
	cap, ok := findCap(l.sess.NodeCaps(), p.capID)
	if !ok {
		return true
	}
	payloadRef := digestOfText(text)
	d := nodeexec.Dispatch{
		TurnID: p.turnID, Slot: p.slot, CapabilityID: p.capID,
		PayloadRef: payloadRef, PinnedSlots: []string{p.slot},
	}
	if v := nodeexec.PlanDispatch(cap, d); v.Code != nodeexec.CodeOK {
		l.denied(p.turnID, p.userID, p.slot, v.Code, v.Detail)
		return true
	}
	l.a.event(audit.TypeToolDispatch, l.sess.DeviceID(), l.sess.ID(), p.userID, map[string]any{
		"turn_id": p.turnID, "slot": p.slot, "capability_id": p.capID,
		"payload_ref": d.PayloadRef, "decision": wire.DecisionOffload, "approval_ref": "",
	})
	dispatchAt := time.Now()
	if err := l.send(wire.TypeResultDispatch, wire.DispatchBody(
		p.turnID, p.slot, wire.DecisionOffload, p.capID, d.PayloadRef, "", nodeexec.ExecutorNode)); err != nil {
		return false
	}
	typ, body, err := l.recv(map[string]bool{wire.TypeActResult: true, wire.TypeError: true}, l.mediaStageD())
	if err != nil {
		if !isTimeout(err) {
			return false
		}
		// 起播都没回：这不是"播完了"，也不是"能力不可用"，按超时归类（与 T6 同口径）。
		l.notePendingAct(p)
		l.denied(p.turnID, p.userID, p.slot, nodeexec.CodeToolWaitTimeout, ToolWaitTimeoutDetail)
		return true
	}
	if typ == wire.TypeError {
		l.a.event(audit.TypeToolDenied, l.sess.DeviceID(), l.sess.ID(), p.userID, map[string]any{
			"turn_id": p.turnID, "slot": p.slot, "code": bodyStr(body, "code"),
		})
		return true
	}
	return l.settleMediaStage(p, cap, body, dispatchAt)
}

// cancelPlaying 取消当前在播动作并等 `interrupted` 回来；返回 false 表示连接坏了。
func (l *turnLoop) cancelPlaying() bool {
	actionID := l.playingAction
	if actionID == "" {
		return true
	}
	p, ok := l.mediaActs[actionID]
	if !ok {
		// 只记了一半状态（例如登记被清空）：清掉"在播"，不假装取消成功。
		l.playingAction = ""
		return true
	}
	if l.canceledActs == nil {
		l.canceledActs = map[string]bool{}
	}
	l.canceledActs[actionID] = true
	if err := l.send(wire.TypeActCancel, wire.CancelBody(p.turnID, actionID, "superseded")); err != nil {
		return false
	}
	l.a.event(audit.TypeToolDenied, l.sess.DeviceID(), l.sess.ID(), p.userID, map[string]any{
		"turn_id": p.turnID, "slot": p.slot, "code": CancelCodeSuperseded,
		"detail": "superseded_by_new_media",
	})
	typ, body, err := l.recv(map[string]bool{wire.TypeActResult: true, wire.TypeError: true}, l.mediaCancelD())
	if err != nil {
		// 取消没确认：清掉本地"在播"仍要继续（否则一个没回来的回执会把喇叭永久锁死），
		// 但账上要留一条"没确认"，而不是当作取消了。
		l.playingAction = ""
		delete(l.mediaActs, actionID)
		l.denied(p.turnID, p.userID, p.slot, nodeexec.CodeToolWaitTimeout, "cancel_unconfirmed")
		if isTimeout(err) {
			return true
		}
		return false
	}
	if typ == wire.TypeError {
		l.playingAction = ""
		delete(l.mediaActs, actionID)
		return true
	}
	cap, ok := findCap(l.sess.NodeCaps(), p.capID)
	if !ok {
		l.playingAction = ""
		delete(l.mediaActs, actionID)
		return true
	}
	return l.settleMediaStage(p, cap, body, time.Now())
}

// settleMediaStage 核验一条 `act/result` 的阶段回报并落链。
//
// 判据顺序与 `runPlan` 一致（结构 → 动作号 → 签名 → 能力），只多一条"阶段闭集"：
// 阶段不在闭集内即拒——"半完成"这种取值会让链上出现无法判定的结论。
func (l *turnLoop) settleMediaStage(p toolPlan, cap nodeexec.Capability, body map[string]any,
	dispatchAt time.Time) bool {
	f, err := wire.ParseActFull(body)
	if err != nil {
		l.denied(p.turnID, p.userID, p.slot, nodeexec.CodeInvalid, err.Error())
		return true
	}
	stage, ok := nodeexec.StageOf(f.Stage)
	if !ok {
		l.denied(p.turnID, p.userID, p.slot, nodeexec.CodeInvalid, "act/result 的 stage 不在闭集内")
		return true
	}
	if f.TurnID != p.turnID || f.ActionID != wire.ActionID(p.turnID, p.slot) {
		l.denied(p.turnID, p.userID, p.slot, nodeexec.CodeInvalid, "act/result 与本次派发不对应")
		return true
	}
	a := nodeexec.ActResult{
		TurnID: f.TurnID, ActionID: f.ActionID, Outcome: f.Outcome,
		EffectsDigest: f.EffectsDigest, ApprovalRef: f.ApprovalRef, Executor: f.Executor,
		UserID: f.UserID, Sig: f.Sig, Payload: f.EffectsText,
	}
	if !nodeexec.VerifyActSig(l.sess.NodePub(), a) {
		l.denied(p.turnID, p.userID, p.slot, nodeexec.CodeInvalid, "act/result 签名不符（不是本设备）")
		return true
	}
	if v := nodeexec.VerifyActResultFor(cap, a); v.Code != nodeexec.CodeOK {
		l.denied(p.turnID, p.userID, p.slot, v.Code, v.Detail)
		return true
	}
	if a.Outcome == nodeexec.OutcomeDenied {
		l.denied(p.turnID, p.userID, p.slot, nodeexec.CodeNodeDenied, a.Payload)
		return true
	}
	if a.Outcome == nodeexec.OutcomeFailed {
		// 失败也是终态：落它，然后清空"在播"——失败不会留下一个在播的动作。
		l.writeMediaFact(p, cap, a, stage)
		l.clearPlaying(f.ActionID)
		return true
	}
	l.writeMediaFact(p, cap, a, stage)
	switch stage {
	case nodeexec.StageStarted:
		if l.mediaActs == nil {
			l.mediaActs = map[string]toolPlan{}
		}
		l.mediaActs[f.ActionID] = p
		l.playingAction = f.ActionID
	default:
		l.clearPlaying(f.ActionID)
	}
	l.frame("result/dispatch", map[string]any{"slot": p.slot, "stage": stage}, dispatchAt)
	return true
}

// writeMediaFact 写一条带 `stage` 的 `tool/result`（Hub 单写）。
func (l *turnLoop) writeMediaFact(p toolPlan, cap nodeexec.Capability, a nodeexec.ActResult, stage string) {
	l.a.event(audit.TypeToolResult, l.sess.DeviceID(), l.sess.ID(), p.userID, map[string]any{
		"turn_id": p.turnID, "action_id": a.ActionID, "outcome": a.Outcome,
		"capability_id": cap.ID, "executor": a.Executor, "effects_digest": a.EffectsDigest,
		"approval_ref": a.ApprovalRef, "stage": stage,
	})
}

// clearPlaying 摘掉一个动作的在播状态（不论它是播完还是被打断）。
func (l *turnLoop) clearPlaying(actionID string) {
	delete(l.mediaActs, actionID)
	if l.playingAction == actionID {
		l.playingAction = ""
	}
}

// settleMediaFrame 在回合主循环里接住一条**回合外**到达的媒体阶段回报（T16）。
//
// 返回 true 表示"已处理"；false 表示这不是媒体回报，交给既有分支（迟到派发/未知帧）。
//
// 为什么要在主循环接：媒体播完的时刻通常在回合结束之后（M4），同步等会把回合卡住，
// 只在等待窗口内接就等于"能播完才记账"。
func (l *turnLoop) settleMediaFrame(body map[string]any) bool {
	f, err := wire.ParseActFull(body)
	if err != nil {
		return false
	}
	p, ok := l.mediaActs[f.ActionID]
	if !ok {
		if l.canceledActs[f.ActionID] {
			// 取消之后的同类回执：不得再写成新事实（一次播放只能有一个终态）。
			l.denied(f.TurnID, "", MediaSlotPlay, nodeexec.CodeInvalid, "receipt_after_cancel")
			return true
		}
		return false
	}
	cap, ok := findCap(l.sess.NodeCaps(), p.capID)
	if !ok {
		l.denied(p.turnID, p.userID, p.slot, nodeexec.CodeCapabilityUnavail, "media_act_capability_gone")
		l.clearPlaying(f.ActionID)
		return true
	}
	return l.settleMediaStage(p, cap, body, time.Now())
}

// mediaBusy 判当前是否有媒体在播（语音决策的 M5 输入）。
func (l *turnLoop) mediaBusy() bool { return l.playingAction != "" }

// skipSpeechForMedia 落一条 `media_busy` 回退：喇叭被占，这一轮不发声。
//
// `from` 取 `offload`（端侧合成的常规路）：占用与能力无关，因此不能记成
// `capability_drift`——那会让事后无法区分"设备不行"与"设备在忙"。
func (l *turnLoop) skipSpeechForMedia(turnID string) {
	ev, err := renderfallback.Build(renderfallback.Event{
		TurnID: turnID, Slot: irschema.SlotSpeakHint,
		From: renderplan.DecisionOffload, To: renderplan.DecisionSkip,
		Reason: renderfallback.ReasonMediaBusy, CapabilityID: speakTTSNodeCap,
	})
	if err != nil {
		return
	}
	l.a.event(audit.TypeRenderFallback, l.sess.DeviceID(), l.sess.ID(), "", ev.Frame())
}
