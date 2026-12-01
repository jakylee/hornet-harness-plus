package hubsvc

// tool.go 是 P15.1 的 Hub 侧动作派发：`result/dispatch` 发出去、`act/result` 收回来、
// 核验通过才由 Hub 单写 `tool/result`（《权威方案》§5.6 / §14.4）。
//
// 结论前置：**只有场景允许、且端侧真的声明了该能力，才派发**。三者缺一即不派发，
// 也不记"跳过"事件——没有诉求就没有决策，和 P14.3 的语音口径一致。
//
// 四条判定：
//
//  1. **pin 表来自场景**：`settings.tools.allow` 含该 slot 才 pin；运行期不按端侧能力择优
//     （`nodeexec.PlanDispatch` 的第一条就是"slot 未 pin 即 CAPABILITY_UNAVAILABLE"）。
//  2. **回报必须带得住的证据**：`act/result` 的字段集按 §14.4 走，签名用会话里那把
//     **注册表公钥**验（P15.1 起 `act/result` 不再是"谁都能发的匿名字符串"）。
//  3. **摘要由 Hub 复算**：端侧把结果正文放在正文扩展 `effects_text` 里，Hub 用
//     `nodeexec.EffectsDigest` 复算；不复算就等于相信一个自称的摘要。
//  4. **核验不过不写 `tool/result`**：只落 `tool/denied` 并带码，让"没执行"和"执行了"可分辨。
//
// P15.2 增受控执行（`actuate.route`）：派发前先取审批（`approvals.ask` → `await`），
// 拿到 `approval_ref` 才派发；回报回来再用同一入口复核一次（`verifyActuate`）。
// 未过审、过期、回执验签不过一律 `tool/denied`，**不写 `tool/result`**。
//
// `result/dispatch` 的 `payload_ref` 取**正文摘要**，不是正文：端侧手里已有本轮 intent 的
// 原文，用它比对摘要即可执行，不必让 Hub 再回传一遍正文。

import (
	"time"

	"github.com/jakylee/hornet-harness-plus/internal/basecopy/l1/approvalqueue"
	"github.com/jakylee/hornet-harness-plus/internal/basecopy/l1/audit"
	"github.com/jakylee/hornet-harness-plus/internal/basecopy/l1/capability"
	"github.com/jakylee/hornet-harness-plus/internal/basecopy/l1/nodeexec"
	"github.com/jakylee/hornet-harness-plus/internal/basecopy/l2/wire"
)

// pin 表常量。`ToolSlotEcho`/`ActSlotAct` 与 `scene.json` 的 `settings.tools.allow` 同字面。
const (
	ToolSlotEcho = "echo.route"
	ToolCapEcho  = "hbs.dev.tool.echo"

	// ActSlotAct 是受控执行 slot（`side_effect = state_change`，必须过审批）。
	ActSlotAct = "actuate.route"
	ActCapAct  = "hbs.dev.actuate.route"

	// ToolWait 是一次派发的回执上限：超时即"没执行完"，不写 `tool/result`。
	ToolWait = 10 * time.Second

	// ToolWaitTimeoutDetail 是超时 classified 的 detail 字面量（T6）：超时不再是
	// "能力不可用"，而是"等到点还没回执"——两件事的处置完全不同。
	ToolWaitTimeoutDetail = "tool_wait_timeout"

	// pendingActCap / pendingActTTL 是"超时后仍可能到达的迟到回执"的登记上限与寿命（T6）：
	// 登记是为了把迟到回执认成"过期但合法"的结论，而不是记一条 unexpected。
	pendingActCap = 4
	pendingActTTL = 5 * time.Minute
)

// pendingAct 是一条"已派发、等到点没回执"的记录，供迟到的 `act/result` 对账。
type pendingAct struct {
	plan toolPlan
	at   time.Time
}

// toolWaitD 取本次等待窗口：测试注入更短值以复现超时，生产用 `ToolWait`。
func (l *turnLoop) toolWaitD() time.Duration {
	if l.toolWait > 0 {
		return l.toolWait
	}
	return ToolWait
}

// toolPlan 是一次派发的完整参数：两条 slot 共用同一段派发/核验逻辑，差异只在是否需要审批。
type toolPlan struct {
	turnID   string
	userID   string
	payload  string
	slot     string
	capID    string
	approval string
	params   string
}

// dispatchTool 派发一次只读动作并收回报执。返回值表示连接是否继续。
//
// T10（H9）：**降级期不派发任何动作**。`heartbeat.Tracker.Degraded()` 以前没有任何
// 消费点，契约写的"降级即只读、工具面禁用"在实现里不生效；这里把它接上：
// 判据只在派发入口，不改授权面、不改 `effective_caps`（I4/C12）。
func (l *turnLoop) dispatchTool(turnID, userID, text string) bool {
	if !containsStr(l.a.toolsAllow, ToolSlotEcho) {
		return true
	}
	if _, ok := findCap(l.sess.NodeCaps(), ToolCapEcho); !ok {
		return true
	}
	if l.refuseIfDegraded(turnID, ToolSlotEcho) {
		return true
	}
	// T21-B（S35/D-167）：授予面即闸门——这台设备的授予面不覆盖该能力就不派。
	if !l.grantGate(turnID, ToolSlotEcho, ToolCapEcho) {
		l.denied(turnID, userID, ToolSlotEcho, GrantDeniedCode, GrantDeniedDetail)
		return true
	}
	return l.runPlan(toolPlan{turnID: turnID, userID: userID, payload: text, slot: ToolSlotEcho, capID: ToolCapEcho})
}

// sessionDegraded 读一次降级状态（`hb` 由心跳协程与读协程共同改，须持锁）。
func (l *turnLoop) sessionDegraded() bool {
	l.hbMu.Lock()
	defer l.hbMu.Unlock()
	return l.hb.Degraded()
}

// refuseIfDegraded 在降级期拒一次派发；返回 true 表示"已拒，调用方不要再派"。
//
// 为什么不写 `tool/denied`：这条路径根本没派发出去，写 denied 会让链上出现
// "没有 dispatch 却有 denied"的孤儿事实。降级事实本身已由心跳侧落
// `session/degraded{reason:"heartbeat_missed"}`，这里只补一条带 slot 的说明。
func (l *turnLoop) refuseIfDegraded(turnID, slot string) bool {
	if !l.sessionDegraded() {
		return false
	}
	l.a.event(audit.TypeSessionDegraded, l.sess.DeviceID(), l.sess.ID(), "", map[string]any{
		"reason": "dispatch_refused_degraded", "turn_id": turnID, "slot": slot,
	})
	return true
}

// dispatchActuate 派发一次受控动作：先取审批，再派发，回报回来再复核一次。
//
// 未配置审批服务（`approvals == nil`）时**不派发**：没有审批面就不存在"已批准"，
// 按 `APPROVAL_UNAVAILABLE` 落 `tool/denied`——这正是 §10.4 末行的 fail-closed。
func (l *turnLoop) dispatchActuate(turnID, userID, text string) bool {
	if !containsStr(l.a.toolsAllow, ActSlotAct) {
		return true
	}
	cap, ok := findCap(l.sess.NodeCaps(), ActCapAct)
	if !ok {
		return true
	}
	p := toolPlan{turnID: turnID, userID: userID, payload: text, slot: ActSlotAct, capID: ActCapAct}
	if l.refuseIfDegraded(turnID, ActSlotAct) {
		return true
	}
	// T21-B（S35/D-167）：授予面即闸门。放在审批之前——授予面是"这台设备有没有这个能力"，
	// 与"这次动作有没有被批"是两件事，先判授予面才不会把"没能力"记成"没批准"。
	if !l.grantGate(turnID, ActSlotAct, ActCapAct) {
		l.denied(turnID, userID, ActSlotAct, GrantDeniedCode, GrantDeniedDetail)
		return true
	}
	p.params = approvalqueue.ParamsDigest(turnID, wire.ActionID(turnID, ActSlotAct), digestOfText(text))
	d := nodeexec.Dispatch{
		TurnID: turnID, Slot: ActSlotAct, CapabilityID: ActCapAct,
		PayloadRef: digestOfText(text), PinnedSlots: []string{ActSlotAct},
	}
	if v := nodeexec.PlanDispatch(cap, d); v.Code != nodeexec.CodeOK {
		l.denied(turnID, userID, ActSlotAct, v.Code, v.Detail)
		return true
	}
	if l.a.approvals == nil {
		l.denied(turnID, userID, ActSlotAct, nodeexec.CodeApprovalUnavailable, "APPROVAL_SERVICE_MISSING")
		return true
	}
	av := l.a.approvals.ask(turnID, userID, ActSlotAct, p.params, time.Now())
	if !av.Allowed {
		l.denied(turnID, userID, ActSlotAct, av.Code, av.Detail)
		return true
	}
	p.approval = av.ApprovalRef
	av = l.a.approvals.await(p.approval)
	if !av.Allowed {
		l.denied(turnID, userID, ActSlotAct, av.Code, av.Detail)
		return true
	}
	return l.runPlan(p)
}

// runPlan 是两条 slot 共用的派发—回报—核验段。
func (l *turnLoop) runPlan(p toolPlan) bool {
	cap, ok := findCap(l.sess.NodeCaps(), p.capID)
	if !ok {
		return true
	}
	payloadRef := digestOfText(p.payload)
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
		"payload_ref": d.PayloadRef, "decision": wire.DecisionOffload, "approval_ref": p.approval,
	})
	dispatchAt := time.Now()
	if err := l.send(wire.TypeResultDispatch, wire.DispatchBody(
		p.turnID, p.slot, wire.DecisionOffload, p.capID, d.PayloadRef, p.approval, nodeexec.ExecutorNode)); err != nil {
		return false
	}

	typ, body, err := l.recv(map[string]bool{wire.TypeActResult: true, wire.TypeError: true}, l.toolWaitD())
	if err != nil {
		if !isTimeout(err) {
			// 连接坏：不写 `tool/result`，也不写 denied——"不知道"和"被拒"是两件事。
			return false
		}
		// T6：超时单独归类。以前复用 `CAPABILITY_UNAVAILABLE`，等于把"等到点没回"
		// 说成"端侧不会做"，事后无法区分该回退还是该查网络。同时把这次派发登记下来：
		// 迟到的回执如果合法，要能落成一条"过期但合法"的结论（见 settleLateAct）。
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
	f, perr := wire.ParseActFull(body)
	if perr != nil {
		l.denied(p.turnID, p.userID, p.slot, nodeexec.CodeInvalid, perr.Error())
		return true
	}
	if f.TurnID != p.turnID || f.ActionID != wire.ActionID(p.turnID, p.slot) {
		l.denied(p.turnID, p.userID, p.slot, nodeexec.CodeInvalid, "act/result 与本次派发不对应")
		return true
	}
	if p.approval != "" && f.ApprovalRef != p.approval {
		// 拿别的动作的审批号来回填，等于绕过审批：直接拒。
		l.denied(p.turnID, p.userID, p.slot, nodeexec.CodeApprovalRefInvalid, "approval_ref 与本次派发不符")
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
		// T5：端侧拒绝执行是**一条结论**，不是"没有结论"。落 `tool/denied` 而不是
		// `tool/result`：拒绝没有产物，写 tool/result 会让"执行了"与"被拒了"混淆。
		// 正文（端侧给的 `码|理由`）原样进 detail，便于事后回答"为什么没做"。
		l.denied(p.turnID, p.userID, p.slot, nodeexec.CodeNodeDenied, a.Payload)
		return true
	}
	if p.approval != "" {
		// 执行前复核一次：有效期、挂载点、动作摘要任一漂移都不认。
		if v := l.a.approvals.verifyActuate(p.approval, p.params); !v.Allowed {
			l.denied(p.turnID, p.userID, p.slot, v.Code, v.Detail)
			return true
		}
	}
	l.settleToolResult(p, cap, a, "", dispatchAt)
	return true
}

// settleToolResult 把一条"合法的执行结论"写成 `tool/result`（Hub 单写）。
//
// `late` 非空时表示这是一条迟到的回执（T6）：结论照写，但额外钉住"它晚于等待窗口"，
// 这样"超时"与"最终到底做了什么"两件事都能从链上读到，而不是二选一。
func (l *turnLoop) settleToolResult(p toolPlan, cap nodeexec.Capability, a nodeexec.ActResult,
	late string, dispatchAt time.Time) {
	fields := map[string]any{
		"turn_id": p.turnID, "action_id": a.ActionID, "outcome": a.Outcome,
		"capability_id": cap.ID, "executor": a.Executor, "effects_digest": a.EffectsDigest,
		"approval_ref": a.ApprovalRef,
	}
	if late != "" {
		fields["late"] = late
	}
	l.a.event(audit.TypeToolResult, l.sess.DeviceID(), l.sess.ID(), p.userID, fields)
	// P15.3：把"已执行且核验通过"的观察事实记进本回合账本，供回合尾机械对账。
	// 参数摘要取审批口径的 `params`（受控动作）或正文摘要（只读动作）；
	// 审批用指针区分"不涉及"（nil）与"批了/没批"。
	var approved *bool
	if p.approval != "" {
		ok := true
		approved = &ok
	}
	l.trace = append(l.trace, TraceEvent{
		Type: TraceToolResult, Tool: p.slot, Params: planParams(p),
		Verdict: a.Outcome, SideEffect: slotSideEffect(p.slot), Approved: approved,
	})
	// P16：派发往返的帧级耗时（进日志不进链），用于把"慢"定位到 slot。
	l.frame("result/dispatch", map[string]any{"slot": p.slot, "code": a.Outcome}, dispatchAt)
}

// notePendingAct 登记一条"等到点没回执"的派发，供迟到的回执对账（T6）。
//
// 只登记、不阻塞：主循环继续跑下一回合；迟到的 `act/result` 走到主循环时由
// `settleLateAct` 认领。上限 `pendingActCap` 且按最旧淘汰——迟到回执是异常路径，
// 让它挤占内存就是"用一个错误换另一个错误"。
func (l *turnLoop) notePendingAct(p toolPlan) {
	if l.pendingActs == nil {
		l.pendingActs = map[string]pendingAct{}
	}
	if len(l.pendingActs) >= pendingActCap {
		oldest, oldestAt := "", time.Time{}
		for k, v := range l.pendingActs {
			if oldest == "" || v.at.Before(oldestAt) {
				oldest, oldestAt = k, v.at
			}
		}
		if oldest != "" {
			delete(l.pendingActs, oldest)
		}
	}
	l.pendingActs[wire.ActionID(p.turnID, p.slot)] = pendingAct{plan: p, at: time.Now()}
}

// settleLateAct 尝试把一条迟到的 `act/result` 认成"过期但合法"的结论（T6）。
//
// 返回 true 表示"已处理"（无论结论是写了 `tool/result` 还是把不合法的迟到回执判成
// `tool/denied`）；返回 false 表示"不是我在等的回执"，交给主循环按未知帧处理。
//
// 判据顺序与正常路径一致（签名 → 结构 → 摘要），只是多了一条"登记里有没有它"：
// 过期不等于可以伪造，也不等于可以静默丢弃。
func (l *turnLoop) settleLateAct(body map[string]any) bool {
	f, err := wire.ParseActFull(body)
	if err != nil {
		return false
	}
	pa, ok := l.pendingActs[f.ActionID]
	if !ok {
		return false
	}
	delete(l.pendingActs, f.ActionID)
	if time.Since(pa.at) > pendingActTTL {
		// 太旧：登记已经过期，不再认领。落一条"没有结论"的反面事实更诚实——
		// 这里仍写 denied，因为"我确实派过、也确实没拿到结果"本身就是结论。
		l.denied(f.TurnID, pa.plan.userID, pa.plan.slot, nodeexec.CodeToolWaitTimeout,
			"late_act_result_expired")
		return true
	}
	a := nodeexec.ActResult{
		TurnID: f.TurnID, ActionID: f.ActionID, Outcome: f.Outcome,
		EffectsDigest: f.EffectsDigest, ApprovalRef: f.ApprovalRef, Executor: f.Executor,
		UserID: f.UserID, Sig: f.Sig, Payload: f.EffectsText,
	}
	cap, ok := findCap(l.sess.NodeCaps(), pa.plan.capID)
	if !ok {
		l.denied(f.TurnID, pa.plan.userID, pa.plan.slot, nodeexec.CodeCapabilityUnavail,
			"late_act_result_capability_gone")
		return true
	}
	if !nodeexec.VerifyActSig(l.sess.NodePub(), a) ||
		nodeexec.VerifyActResultFor(cap, a).Code != nodeexec.CodeOK {
		l.denied(f.TurnID, pa.plan.userID, pa.plan.slot, nodeexec.CodeInvalid,
			"late_act_result_unverified")
		return true
	}
	if a.Outcome == nodeexec.OutcomeDenied {
		l.denied(f.TurnID, pa.plan.userID, pa.plan.slot, nodeexec.CodeNodeDenied, a.Payload)
		return true
	}
	l.settleToolResult(pa.plan, cap, a, "late_after_timeout", pa.at)
	return true
}

// planParams 取本次派发的参数摘要：受控动作用带 turn/action/payload 的 `params`，
// 只读动作用正文摘要（两者都已是 digest，不含正文）。
func planParams(p toolPlan) string {
	if p.params != "" {
		return p.params
	}
	return digestOfText(p.payload)
}

// slotSideEffect 按 slot 给出副作用口径：只有 `actuate.route` 是 `state_change`。
func slotSideEffect(slot string) string {
	if slot == ActSlotAct {
		return "state_change"
	}
	return "read_only"
}

// denied 记一条"核验没过"：没有 `tool/result` 就必须有它，否则链上只看见派发。
func (l *turnLoop) denied(turnID, userID, slot, code, detail string) {
	l.a.event(audit.TypeToolDenied, l.sess.DeviceID(), l.sess.ID(), userID, map[string]any{
		"turn_id": turnID, "slot": slot, "code": code, "detail": detail,
	})
}

// toolDenied 是 P15.1 单 slot 版本的兼容入口（语义同上，slot 固定为 `echo.route`）。
func (l *turnLoop) toolDenied(turnID, userID, code, detail string) {
	l.denied(turnID, userID, ToolSlotEcho, code, detail)
}

// findCap 在声明清单里找指定 id 的能力；找不到即 false（不按 kind 猜）。
func findCap(caps []capability.Capability, id string) (nodeexec.Capability, bool) {
	for _, c := range caps {
		if c.ID == id {
			return nodeexec.Capability{
				ID: c.ID, Kind: c.Kind, InputTypes: c.InputTypes, SideEffect: c.SideEffect,
			}, true
		}
	}
	return nodeexec.Capability{}, false
}
