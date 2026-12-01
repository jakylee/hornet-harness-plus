package hubsvc

// tts.go 是 P14.3 的 Hub 侧语音两路投递：`renderplan` 决策照旧，只按决策把帧发出去、
// 把确认收回来（《权威方案》§5.5 A/B 两条序列）。
//
// 结论前置：**决策与投递分离**。本文件不改变任何"该走哪条路"的判定（那是 `renderplan`
// 的职责），只回答"这条路有没有真的走完"：下沉路要端侧回 `act/result`，合成路要逐片 ack。
//
// 四条判定：
//
//  1. **缺片/超时不算播放完成**：合成路必须收齐 0..N-1 的 ack，下沉路必须收到端侧回报；
//     任一条不齐即落 `render/fallback`，不写 `tts/*` 完成事实。
//  2. **回退只往更依赖 Hub 的方向**：`offload → skip`、`hub_render → skip`，原因取闭集内
//     `capability_drift`（声明了能力却没兑现，等同能力漂移）。
//  3. **帧与回退都在链上留痕**：`render/plan` 记逐 slot 决策，`tts/offloaded` /
//     `tts/hub_rendered` 记完成，失败落 `render/fallback`——三者分开，事后能回答"哪一步断的"。
//  4. **音频只走下行**：合成路的片由 Hub 发、Node ack；下沉路帧里不得出现音频载体
//     （该判据在 `ttsoffload`，本文件只调用它的 `Build`/`Verify`）。

import (
	"fmt"
	"net"
	"os"
	"time"

	"github.com/jakylee/hornet-harness-plus/internal/basecopy/l1/audit"
	"github.com/jakylee/hornet-harness-plus/internal/basecopy/l1/capability"
	"github.com/jakylee/hornet-harness-plus/internal/basecopy/l1/irschema"
	"github.com/jakylee/hornet-harness-plus/internal/basecopy/l1/nodeexec"
	"github.com/jakylee/hornet-harness-plus/internal/basecopy/l1/renderfallback"
	"github.com/jakylee/hornet-harness-plus/internal/basecopy/l1/renderplan"
	"github.com/jakylee/hornet-harness-plus/internal/basecopy/l1/ttshubrender"
	"github.com/jakylee/hornet-harness-plus/internal/basecopy/l1/ttsoffload"
	"github.com/jakylee/hornet-harness-plus/internal/basecopy/l1/ttssynth"
	"github.com/jakylee/hornet-harness-plus/internal/basecopy/l2/wire"
)

// P14.3 的常量。`ttsSceneCap` 是场景声明的 caps 名（与 `scene.json` 的 caps 同口径）；
// `ttsHubRenderer` 是 Hub 合成插件在 plan 依据里的标识；`TTSWait` 是"等一次端侧确认"的墙钟上限。
const (
	ttsSceneCap    = "tts"
	ttsHubRenderer = "hub.speak_tts.local"
	ttsIRSchemaRef = "ir.minimal@1.0"
	// TTSWait 取一次确认的上限：超过即按"没走完"处理，不把等待当成功。
	TTSWait = 10 * time.Second
	// ttsMinRate 是"还算在走"的最低下行速率（B3）：8 KiB/s ≈ 64 kbps。
	//
	// 参照是实时播放速率（16 kHz / 16 bit ≈ 32 KB/s）：慢到它的 1/4 仍可能只是链路窄，
	// 再慢就不该继续等。确认窗口 = max(TTSWait, 总字节/ttsMinRate)，这样片数随字节涨时
	// 窗口跟着涨，而不是拿一个固定 10 s 去套任意长度的音频。
	ttsMinRate = 8 * 1024
)

// ttsLink 是投递所需的双向帧通道（生产实现是连接，测试可换成内存桩）。
type ttsLink interface {
	send(typ string, body map[string]any) error
	recv(want map[string]bool, d time.Duration) (string, map[string]any, error)
}

// prepareSpeech 先落 `render/plan` 决策，供回合主链路按固定顺序（render → dispatch → result）
// 走完；场景未声明 `tts` 时返回 ok=false（不投递，也不记"跳过"事件：没有诉求就没有决策）。
func (l *turnLoop) prepareSpeech(turnID, userID, text string) (renderplan.Plan, bool) {
	if !containsStr(l.a.visibleCaps, ttsSceneCap) {
		return renderplan.Plan{}, false
	}
	// T16（M5）：喇叭被媒体占着时不投递语音，并**落一条 media_busy 回退**。
	// 为什么不是"静默跳过"：跳过不留痕，事后无法解释"为什么这一轮没出声"；
	// 而 reason 用 media_busy 而不是 capability_drift，是为了把"设备在忙"与
	// "设备不行"分开——两者的运维处置完全不同。
	if l.mediaBusy() {
		l.skipSpeechForMedia(turnID)
		return renderplan.Plan{}, false
	}
	caps := l.sess.NodeCaps()
	plan, err := l.planSpeech(turnID, userID, text, caps)
	if err != nil {
		l.a.event(audit.TypeSessionDegraded, l.sess.DeviceID(), l.sess.ID(), userID, map[string]any{
			"reason": "render_plan_failed", "detail": err.Error(),
		})
		return renderplan.Plan{}, false
	}
	l.a.event(audit.TypeRenderPlan, l.sess.DeviceID(), l.sess.ID(), userID, plan.Frame())
	return plan, true
}

// deliverSpeech 在 `result` 之后按已落链的 plan 投递语音。返回值表示连接是否继续。
func (l *turnLoop) deliverSpeech(turnID, userID, text string, plan renderplan.Plan) bool {
	dec, ok := plan.DecisionOf(irschema.SlotSpeakHint)
	if !ok || dec.Decision == renderplan.DecisionSkip {
		return true
	}
	// T16（M5 第二道闸）：决策在回合开头做，投递在回合末尾；中间这一段正好是媒体派发
	// 的窗口。只在决策处判"有没有在播"会漏掉"就在这一回合起播"的那一刻——于是音乐响着，
	// 播报叠上去。占用的判定因此必须出现在**真正出声的那一步**。
	if l.mediaBusy() {
		l.skipSpeechForMedia(turnID)
		return true
	}
	caps := l.sess.NodeCaps()
	switch dec.Decision {
	case renderplan.DecisionOffload:
		return l.offloadSpeech(turnID, userID, text, dec, caps)
	case renderplan.DecisionHubRender:
		return l.renderSpeech(turnID, userID, text, dec)
	default:
		return true
	}
}

// planSpeech 只决策 `speak_hint` 所需的语音 slot；决策输入与 §5.4 表逐行一致。
func (l *turnLoop) planSpeech(turnID, userID, text string, caps []capability.Capability) (renderplan.Plan, error) {
	nr := make([]renderplan.NodeCapability, 0, len(caps))
	for _, c := range caps {
		nr = append(nr, renderplan.NodeCapability{ID: c.ID, Kind: c.Kind})
	}
	return renderplan.Build(renderplan.Input{
		TurnID: turnID, UserID: userID, SceneRef: l.a.sceneRef,
		Basis: renderplan.Basis{
			IRSchemaRef:  ttsIRSchemaRef,
			DecisionRule: renderplan.DecisionRule,
			HubRenderers: []renderplan.HubRenderer{{ID: ttsHubRenderer, Kind: capability.KindSpeakTTS}},
		},
		SchemaRef: ttsIRSchemaRef,
		SlotValues: map[string]any{
			irschema.SlotText:      text,
			irschema.SlotSpeakHint: map[string]any{"lang": "zh"},
		},
		Required: []string{irschema.SlotSpeakHint},
		NodeCaps: nr,
	})
}

// offloadSpeech 走下路：只发文本摘要、说话提示与引用位，等端侧 `act/result`。
func (l *turnLoop) offloadSpeech(turnID, userID, text string, dec renderplan.Decision, caps []capability.Capability) bool {
	frame, err := ttsoffload.Build(ttsoffload.Request{
		TurnID: turnID, UserID: userID, SceneRef: l.a.sceneRef,
		Text: text, SpeakHint: map[string]any{"lang": "zh"}, Caps: caps,
		MediaRef: l.a.offloadMedia, Actions: l.a.offloadActions,
	})
	if err != nil {
		l.speechFallback(turnID, dec, dec.CapabilityID, renderfallback.ReasonCapabilityDrift)
		return true
	}
	// T15：帧里带 `media_ref`/`actions` 时按参数载体版本组帧，否则与老帧逐字一致。
	if err := l.send(wire.TypeResultIR, wire.ResultIRBodyWith(
		frame.TurnID, frame.UserID, frame.SceneRef, frame.Text, frame.TextDigest,
		frame.Slots, frame.SpeakHint, frame.MediaRef, actionsAny(frame.Actions))); err != nil {
		return false
	}
	wantParams, derr := frame.ParamsDigest()
	if derr != nil {
		// 自己都算不出参数摘要，就不该指望端侧回报一个能对上的值。
		l.speechFallback(turnID, dec, dec.CapabilityID, renderfallback.ReasonCapabilityDrift)
		return true
	}

	typ, body, err := l.recv(map[string]bool{wire.TypeActResult: true, wire.TypeError: true}, speechBudget(len(text)))
	if err != nil {
		if isTimeout(err) {
			l.speechFallback(turnID, dec, dec.CapabilityID, renderfallback.ReasonCapabilityDrift)
			return true
		}
		l.speechFallback(turnID, dec, dec.CapabilityID, renderfallback.ReasonCapabilityDrift)
		return false
	}
	if typ == wire.TypeError {
		l.speechFallback(turnID, dec, dec.CapabilityID, renderfallback.ReasonCapabilityDrift)
		return true
	}
	res := ttsoffload.Result{
		Type: typ, TurnID: bodyStr(body, "turn_id"), Outcome: bodyStr(body, "outcome"),
		Executor: bodyStr(body, "executor"), ParamsDigest: bodyStr(body, "params_digest"),
	}
	// T6：语音侧也要能表达"没播成"。端侧回报 `FAILED`/`DENIED` 时不能一律按
	// "未知结果 → 回退"处理：那会把"端侧说自己播不了"记成 `render/fallback`，
	// 事后无法区别"链路没走通"与"端侧明确报错"。先落一条带 outcome 的降级事实，
	// 再照原路径回退（回退本身仍必须发生，否则这一回合就没声音了）。
	if out := res.Outcome; out == nodeexec.OutcomeFailed || out == nodeexec.OutcomeDenied {
		l.a.event(audit.TypeSessionDegraded, l.sess.DeviceID(), l.sess.ID(), userID, map[string]any{
			"reason": "speech_receipt_failed", "turn_id": turnID, "outcome": out,
			"capability_id": dec.CapabilityID,
		})
	}
	if err := ttsoffload.VerifyResult(res); err != nil || res.TurnID != turnID {
		l.speechFallback(turnID, dec, dec.CapabilityID, renderfallback.ReasonCapabilityDrift)
		return true
	}
	// T15：参数载体落地之后，"播完了"不再等于"播的是这组参数"。
	// 回执里的 `params_digest` 必须与帧上的合并摘要一致；不一致说明端侧执行的
	// 不是本端下发的那组参数，这一回合的声音不能算作已落地事实。
	if wantParams != "" && res.ParamsDigest != wantParams {
		l.a.event(audit.TypeSessionDegraded, l.sess.DeviceID(), l.sess.ID(), userID, map[string]any{
			"reason": "params_digest_mismatch", "turn_id": turnID,
			"capability_id": dec.CapabilityID,
			"want_digest":   wantParams, "got_digest": res.ParamsDigest,
		})
		l.speechFallback(turnID, dec, dec.CapabilityID, renderfallback.ReasonCapabilityDrift)
		return true
	}
	l.a.event(audit.TypeTTSOffloaded, l.sess.DeviceID(), l.sess.ID(), userID, map[string]any{
		"turn_id": turnID, "capability_id": dec.CapabilityID, "executor": res.Executor,
		"text_digest": frame.TextDigest, "params_digest": wantParams,
	})
	return true
}

// actionsAny 把动作引用序列化成帧体可承载的形态（map 逐项展开，不加壳）。
func actionsAny(acts []ttsoffload.ActionRef) []any {
	if len(acts) == 0 {
		return nil
	}
	out := make([]any, 0, len(acts))
	for _, a := range acts {
		m := map[string]any{
			"id": a.ID, "method": a.Method, "params_digest": a.ParamsDigest,
			"side_effect": a.SideEffect,
		}
		if a.ApprovalRef != "" {
			m["approval_ref"] = a.ApprovalRef
		}
		out = append(out, m)
	}
	return out
}

// renderSpeech 走合成路：Hub 合成音频 → 分片下发 → 逐片 ack → 等端侧回报。
func (l *turnLoop) renderSpeech(turnID, userID, text string, dec renderplan.Decision) bool {
	audio, err := ttssynth.WAV(text)
	if err != nil {
		l.speechFallback(turnID, dec, ttsHubRenderer, renderfallback.ReasonCapabilityDrift)
		return true
	}
	chunks, err := ttshubrender.Split(audio, l.a.sceneRef)
	if err != nil {
		l.speechFallback(turnID, dec, ttsHubRenderer, renderfallback.ReasonCapabilityDrift)
		return true
	}
	// 发给对端之前先自检：自己的分片表都不自洽，就不该占用下行带宽。
	payloads := make([][]byte, 0, len(chunks))
	off := 0
	for _, c := range chunks {
		payloads = append(payloads, audio[off:off+c.Bytes])
		off += c.Bytes
	}
	if err := ttshubrender.VerifyChunks(chunks, payloads); err != nil {
		l.speechFallback(turnID, dec, ttsHubRenderer, renderfallback.ReasonCapabilityDrift)
		return true
	}
	for i, c := range chunks {
		if err := l.send(wire.TypeBlob, wire.BlobBody(
			turnID, c.Index, c.Total, c.Bytes, c.Digest, c.AudioDgst, c.SceneRef, payloads[i])); err != nil {
			return false
		}
	}

	acks, gotResult, audioDgst, keep := l.collectAcks(turnID, len(chunks), speechBudget(len(audio)))
	if !keep {
		// 连接在等确认时断掉：片没收齐就是没走完，回退事件先落链再结束连接。
		l.speechFallback(turnID, dec, ttsHubRenderer, renderfallback.ReasonCapabilityDrift)
		return false
	}
	if err := ttshubrender.EnsureAcked(chunks, acks); err != nil {
		l.speechFallback(turnID, dec, ttsHubRenderer, renderfallback.ReasonCapabilityDrift)
		return true
	}
	if !gotResult {
		l.speechFallback(turnID, dec, ttsHubRenderer, renderfallback.ReasonCapabilityDrift)
		return true
	}
	if audioDgst != chunks[0].AudioDgst {
		l.speechFallback(turnID, dec, ttsHubRenderer, renderfallback.ReasonCapabilityDrift)
		return true
	}
	l.a.event(audit.TypeTTSHubRender, l.sess.DeviceID(), l.sess.ID(), userID, map[string]any{
		"turn_id": turnID, "capability_id": ttsHubRenderer, "chunks": len(chunks),
		"audio_digest": audioDgst,
	})
	return true
}

// speechBudget 按载荷字节算一次确认的墙钟上限（B3）：max(TTSWait, 总字节/ttsMinRate)。
//
// 为什么按字节：要走的帧数 ≈ 总字节/片大小，窄链路上耗时不会停在 10 s；固定窗口会把
// "慢但仍在走"的播放判成失败，`render/fallback` 随之误报。
func speechBudget(payloadBytes int) time.Duration {
	if payloadBytes <= 0 {
		return TTSWait
	}
	if d := time.Duration(payloadBytes) * time.Second / ttsMinRate; d > TTSWait {
		return d
	}
	return TTSWait
}

// collectAcks 收到齐 acks 且拿到一次 `act/result` 为止；返回 keep=false 表示连接已坏。
func (l *turnLoop) collectAcks(turnID string, total int, budget time.Duration) ([]ttshubrender.Ack, bool, string, bool) {
	acks := make([]ttshubrender.Ack, 0, total)
	var audioDgst string
	if budget <= 0 {
		budget = TTSWait
	}
	deadline := time.Now().Add(budget)
	for {
		left := time.Until(deadline)
		if left <= 0 {
			return acks, false, audioDgst, true
		}
		typ, body, err := l.recv(map[string]bool{
			wire.TypeAck: true, wire.TypeActResult: true, wire.TypeError: true,
		}, left)
		if err != nil {
			if isTimeout(err) {
				return acks, false, audioDgst, true
			}
			return acks, false, audioDgst, false
		}
		switch typ {
		case wire.TypeAck:
			idx, err := wire.ParseChunkAck(body)
			if err == nil {
				acks = append(acks, ttshubrender.Ack{Index: idx})
			}
		case wire.TypeActResult:
			if bodyStr(body, "turn_id") != turnID {
				return acks, false, audioDgst, true
			}
			res := ttshubrender.Result{
				Type: typ, TurnID: bodyStr(body, "turn_id"), Outcome: bodyStr(body, "outcome"),
				Executor: bodyStr(body, "executor"), AudioDgst: bodyStr(body, "audio_digest"),
			}
			if err := ttshubrender.VerifyResult(res); err != nil {
				return acks, false, audioDgst, true
			}
			if len(acks) >= total {
				return acks, true, res.AudioDgst, true
			}
			// 先收到回报、后收到尾片 ack：继续收到齐为止。
			audioDgst = res.AudioDgst
		case wire.TypeError:
			return acks, false, audioDgst, true
		}
	}
}

// speechFallback 落一条 `render/fallback`：方向只能是"往更依赖 Hub 的方向"，终点取 skip。
func (l *turnLoop) speechFallback(turnID string, dec renderplan.Decision, capID, reason string) {
	ev, err := renderfallback.Build(renderfallback.Event{
		TurnID: turnID, Slot: irschema.SlotSpeakHint, From: dec.Decision,
		To: renderplan.DecisionSkip, Reason: reason, CapabilityID: capID,
	})
	if err != nil {
		return
	}
	l.a.event(audit.TypeRenderFallback, l.sess.DeviceID(), l.sess.ID(), "", ev.Frame())
}

// 注：发帧复用 `turn.go` 的 `send`（同一把 `writeMu`、同一个 `seq`），这里不再另写一份。

// recv 等到 `want` 里的消息为止；等待期的心跳、未知帧、暂存帧都由读协程与这里配合处理。
//
// T8 起 `recv` **不再直接读连接**：读连接只有读协程一处（`readloop.go`），
// 本函数只从帧通道取已校验的帧。这样等待窗口里的帧同样过了 `sid_tag`/`seq`/通道校验
// （H3 的"绕过主循环校验"随之消失：不是补了校验，而是根本不再有第二个读点）。
//
// T12（A7 的 `recv` 实例）：**不认识也不在 `want` 里的帧不再直接判连接坏**。
//
// H18（本文件 2026-11-27 更正）：这里原来把两类帧混成一件：**协议没定义过**的帧
// （真垃圾）与**定义过但不属于本窗口**的帧（合法输入走错了窗口）。判据只能是后者
// 之外的那一类——`wire.IsKnownType` 回答"这个名字认识不认识"，`want` 回答"此刻
// 等不等它"，两者都不等于"该断连"。
func (l *turnLoop) recv(want map[string]bool, d time.Duration) (string, map[string]any, error) {
	deadline := time.Now().Add(d)
	ignored := 0
	foreign := 0
	for {
		left := time.Until(deadline)
		if left <= 0 {
			// 超时用 `os.ErrDeadlineExceeded`：它满足 `net.Error`，调用方沿用 `isTimeout` 判定。
			return "", nil, os.ErrDeadlineExceeded
		}
		fi, err := l.nextFrame(left)
		if err != nil {
			return "", nil, err
		}
		typ, body := fi.typ, fi.body
		if typ == wire.TypeError {
			return typ, body, nil
		}
		// D-145：完成回执与派发/语音回报同用 `act/result` 消息名。等待期若收到
		// 完成回执（action_id 以 :completion 结尾 + outcome 在白名单），不能当成
		// 本次派发的回报吞掉——先暂存，投递结束后由主读循环专门处理。
		if typ == wire.TypeActResult && wire.IsCompletion(body) {
			l.bufferCompletion(body)
			continue
		}
		if want[typ] {
			return typ, body, nil
		}
		if typ == wire.TypeIntent {
			// 客户端在上一条 `result` 之后立刻发下一条 intent：先存下，投递结束再处理。
			// H15：暂存有上限，超限说明对端在灌帧——拒绝并断连，不无限占内存。
			if !l.buffer(typ, body) {
				l.reject(CodeBadIntent, fmt.Sprintf("投递期暂存的 intent 已达上限 %d 条", pendingCap))
				return "", nil, fmt.Errorf("投递期暂存 intent 超上限 %d", pendingCap)
			}
			continue
		}
		// H18：`act/result` 是已知帧，回合外也可能合法（媒体阶段回报、迟到回执）。
		// 先走主循环同一套结算路径；认不出才落到下面的"已知但不属于本窗口"。
		if typ == wire.TypeActResult && (l.settleMediaFrame(body) || l.settleLateAct(body)) {
			continue
		}
		// H18：已知但非本窗口的帧——记账、继续等，**不计入断连阈值**（另设宽上限防灌帧）。
		if wire.IsKnownType(typ) {
			foreign++
			l.a.event(audit.TypeSessionDegraded, l.sess.DeviceID(), l.sess.ID(), "", map[string]any{
				"reason": "recv_foreign_frame", "type": typ, "count": foreign,
			})
			if foreign > recvForeignLimit {
				return "", nil, fmt.Errorf("语音等待期连续 %d 帧不属于本窗口（最后一帧 %s）", foreign, typ)
			}
			continue
		}
		// T12：协议没定义过的消息名——记账、丢弃、继续等，超限才判连接坏。
		ignored++
		l.a.event(audit.TypeSessionDegraded, l.sess.DeviceID(), l.sess.ID(), "", map[string]any{
			"reason": "recv_ignored_frame", "type": typ, "count": ignored,
		})
		if ignored > recvIgnoreLimit {
			return "", nil, fmt.Errorf("语音等待期连续 %d 帧不在等待集合内（最后一帧 %s）", ignored, typ)
		}
	}
}

// recvIgnoreLimit 是语音/派发等待期允许"**协议未定义**帧"的上限（T12/H18）。
//
// 口径只对"这个名字不认识"成立；`wire.IsKnownType` 为真的帧走 `recvForeignLimit`，
// 不再共享这条阈值——把两者并进来等于用"窗口错位"判死健康连接（H18）。
const recvIgnoreLimit = 16

// recvForeignLimit 是等待期允许"已知但非本窗口"帧的上限（H18）。
//
// 取 64：合法错位是逐个位的（一条迟到回执、一条媒体阶段回报），64 远大于正常并发；
// 真灌帧仍会被这条上限收住，只是不再由"一条错位帧"承担断连的代价。
const recvForeignLimit = 64

func isTimeout(err error) bool {
	if ne, ok := err.(net.Error); ok && ne.Timeout() {
		return true
	}
	return false
}

func containsStr(list []string, v string) bool {
	for _, s := range list {
		if s == v {
			return true
		}
	}
	return false
}

func bodyStr(m map[string]any, k string) string {
	s, _ := m[k].(string)
	return s
}
