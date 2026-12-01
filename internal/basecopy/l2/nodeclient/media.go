package nodeclient

// media.go 是 T16 的端侧：长动作的分阶段回报与取消。
//
// 结论前置：**一次播放要回两条 `act/result`**——先 `started`（已起播），后 `completed`
// 或 `interrupted`（播完/被打断）。这不是"多回一条"，而是把"正在播"这个持续状态
// 如实说出来：Hub 只收到一条 `OK` 时，无法分辨"已经播完"和"还要播三分钟"。
//
// 三条判定：
//
//  1. **起播先回**：拿到派发就立刻回 `started`，不等播放结束。等结束再回，等于把
//     "已起播"押在"能播完"上：播到一半断线，Hub 就只能看见"没回执"。
//  2. **终态只回一条**：取消到达后回 `interrupted`，之后**不再**回 `completed`；
//     同一 action 两条终态会让链上出现自相矛盾的结论。
//  3. **取消不认识的 action 只计数**：Hub 取消一个本端不知道的动作（例如已被终态
//     清掉、或取消晚到），按"忽略但记账"处理——既不报错也不假装取消了。

import (
	"crypto/ed25519"
	"fmt"
	"time"

	"github.com/jakylee/hornet-harness-plus/internal/basecopy/l1/nodeexec"
	"github.com/jakylee/hornet-harness-plus/internal/basecopy/l2/wire"
)

// mediaAct 是一条在播记录；`canceled` 由取消帧置位，由定时器读。
type mediaAct struct {
	turnID   string
	payload  string
	canceled bool
}

// registerMedia 登记一次起播；返回 false 表示同一 action 已在播（不重复登记）。
func (r *Result) registerMedia(actionID, turnID, payload string) bool {
	r.mediaMu.Lock()
	defer r.mediaMu.Unlock()
	if r.media == nil {
		r.media = map[string]*mediaAct{}
	}
	if _, ok := r.media[actionID]; ok {
		return false
	}
	r.media[actionID] = &mediaAct{turnID: turnID, payload: payload}
	r.MediaStarted++
	return true
}

// cancelMedia 置取消标志；返回 false 表示本端没有这个在播动作（调用方只计数）。
func (r *Result) cancelMedia(actionID string) bool {
	r.mediaMu.Lock()
	defer r.mediaMu.Unlock()
	a, ok := r.media[actionID]
	if !ok {
		return false
	}
	a.canceled = true
	return true
}

// finishMedia 结算一条在播记录：摘掉登记并给出应回的终态。
//
// 返回的 stage 是 `interrupted`（被取消）或 `completed`（自然播完）；返回 ok=false
// 表示这条记录已经不在了（例如重复的定时器或早已被取消并结算）。
func (r *Result) finishMedia(actionID string) (turnID, payload, stage string, ok bool) {
	r.mediaMu.Lock()
	defer r.mediaMu.Unlock()
	a, found := r.media[actionID]
	if !found {
		return "", "", "", false
	}
	delete(r.media, actionID)
	if a.canceled {
		r.MediaInterrupted++
		return a.turnID, a.payload, nodeexec.StageInterrupted, true
	}
	r.MediaCompleted++
	return a.turnID, a.payload, nodeexec.StageCompleted, true
}

// startMedia 起播一次媒体：先回 `started`，再由定时器回终态。
func startMedia(f wire.DispatchFrame, res *Result, priv ed25519.PrivateKey, intentText string,
	send func(string, map[string]any) error, playMs time.Duration) error {
	if playMs <= 0 {
		playMs = MediaPlayDefault
	}
	payload := DispatchOutMedia + intentText
	actionID := wire.ActionID(f.TurnID, f.Slot)
	a := nodeexec.ActResult{
		TurnID: f.TurnID, ActionID: actionID, Outcome: nodeexec.OutcomeOK,
		EffectsDigest: nodeexec.EffectsDigest(payload), ApprovalRef: f.ApprovalRef,
		Executor: nodeexec.ExecutorNode, UserID: res.DeviceID, Payload: payload,
	}
	a.Sig = nodeexec.SignAct(priv, a)
	if !res.registerMedia(actionID, f.TurnID, payload) {
		// 同一动作重复派发：回 DENIED 而不是回第二条 started（两条起播记录无法区分）。
		return denyMedia(f, res, priv, "DUPLICATE_ACTION", "同一 action 已在播", send)
	}
	if err := send(wire.TypeActResult, wire.ActFullBodyWithStage(
		a.TurnID, a.ActionID, a.Outcome, a.EffectsDigest, a.ApprovalRef,
		a.Executor, a.UserID, a.Sig, a.Payload, nodeexec.StageStarted)); err != nil {
		return fmt.Errorf("%w：回 started 失败：%w", ErrStreamBroken, err)
	}
	res.ToolLastOutcome = a.Outcome
	// 终态由定时器发：真实播放时长在端侧，Hub 不该为它设等待窗口。
	time.AfterFunc(playMs, func() {
		turnID, payload, stage, ok := res.finishMedia(actionID)
		if !ok {
			return
		}
		t := nodeexec.ActResult{
			TurnID: turnID, ActionID: actionID, Outcome: nodeexec.OutcomeOK,
			EffectsDigest: nodeexec.EffectsDigest(payload), ApprovalRef: "",
			Executor: nodeexec.ExecutorNode, UserID: res.DeviceID, Payload: payload,
		}
		t.Sig = nodeexec.SignAct(priv, t)
		// 写失败即连接已断：没有接收方，也不必重试（重连后 Hub 会重新派发）。
		_ = send(wire.TypeActResult, wire.ActFullBodyWithStage(
			t.TurnID, t.ActionID, t.Outcome, t.EffectsDigest, t.ApprovalRef,
			t.Executor, t.UserID, t.Sig, t.Payload, stage))
	})
	return nil
}

// denyMedia 回一条媒体派的拒绝（与 `handleDispatch` 的 deny 同形状，正文=码|理由）。
func denyMedia(f wire.DispatchFrame, res *Result, priv ed25519.PrivateKey, code, detail string,
	send func(string, map[string]any) error) error {
	payload := code + "|" + detail
	a := nodeexec.ActResult{
		TurnID: f.TurnID, ActionID: wire.ActionID(f.TurnID, f.Slot),
		Outcome: nodeexec.OutcomeDenied, EffectsDigest: nodeexec.EffectsDigest(payload),
		ApprovalRef: f.ApprovalRef, Executor: nodeexec.ExecutorNode,
		UserID: res.DeviceID, Payload: payload,
	}
	a.Sig = nodeexec.SignAct(priv, a)
	res.Denied++
	if err := send(wire.TypeActResult, wire.ActFullBody(
		a.TurnID, a.ActionID, a.Outcome, a.EffectsDigest, a.ApprovalRef,
		a.Executor, a.UserID, a.Sig, a.Payload)); err != nil {
		return fmt.Errorf("%w：回 DENIED 回执失败：%w", ErrStreamBroken, err)
	}
	return nil
}

// handleCancel 处理 `act/cancel`：把在播动作标成取消（终态由定时器回 `interrupted`）。
//
// 不在播的取消只计数：取消晚到（已在上一刻播完）不是错误，但也不能当作"取消了"。
func handleCancel(body map[string]any, res *Result) error {
	f, err := wire.ParseCancel(body)
	if err != nil {
		return fmt.Errorf("%w：取消帧不合规：%v", ErrProtocol, err)
	}
	if !res.cancelMedia(f.ActionID) {
		res.CancelsIgnored++
	}
	return nil
}
