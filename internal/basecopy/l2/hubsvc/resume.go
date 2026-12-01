// resume.go 是 §6.5 续连在 Hub 侧的落地：判定（`internal/l1/resume`）+ 冷藏表 +
// 复用旧会话密钥 + 必要时重跑契约五步。
//
// 四条判定顺序与理由（顺序即证据，不得重排）：
//  1. **先查表再解析**：会话号是"能不能续"的第一问。查不到就不必验签——但对外仍只回
//     一个 `AUTH_FAILED`，细节（`resume_unknown` / `resume_expired` / `resume_sig`）
//     只进审计，理由与 §6.4「失败语义」一致：对外统一码，不喂探测基线。
//  2. **验签先于任何比对**：`session_id` 从帧里读得到，攻击者能读到的字段就能改。
//     不先验签就比对根摘要，等于让未认证的一方触发"根不一致 → 重跑契约"。
//     这一条与 `internal/l1/resume.Decide` 的内部顺序一致（它也是先 `VerifySig`）。
//  3. **根不一致不拒连、重跑契约**（`D-170` 的 `C①`）：`contract/reconcile` 这条消息
//     已被 `D-163` 明确不补，但 `contract/open→offer→plan→ack→ready` 五步本来就在。
//     续连后走同一段序列，得到的就是"强制对账"的事实，且审计链上看得见。
//  4. **续连成功也要落审计**：`session/resumed` 这条事件早就定义（§8.4"重连必须落审计"），
//     此前只有心跳恢复用它。续连落一条，才回答得了"这个会话是新的还是接上的"。
package hubsvc

import (
	"net"
	"time"

	"github.com/jakylee/hornet-harness-plus/internal/basecopy/l1/audit"
	"github.com/jakylee/hornet-harness-plus/internal/basecopy/l1/handshake"
	"github.com/jakylee/hornet-harness-plus/internal/basecopy/l1/rekey"
	"github.com/jakylee/hornet-harness-plus/internal/basecopy/l1/resume"
	"github.com/jakylee/hornet-harness-plus/internal/basecopy/l1/sessionchain"
	"github.com/jakylee/hornet-harness-plus/internal/basecopy/l1/snapcatchup"
	"github.com/jakylee/hornet-harness-plus/internal/basecopy/l2/wire"
)

// resumeWindow 是续连窗口：与 `resume.DefaultWindow` 同源，不再写第二份字面量。
// 表自己的 ttl 也取它——窗口判定与条目过期必须是同一个数，否则会出现
// "表里还在、判定说超窗"（或反过来）这种只能靠日志才能看出差别的状态。
func (a *Authenticator) resumeWindow() time.Duration {
	if a.res == nil || a.res.ttl <= 0 {
		return resume.DefaultWindow
	}
	return a.res.ttl
}

// hubRoots 取本端当前的三项闭包事实（与心跳载荷同一口径）。
//
// 空值用占位串补齐：`resume.Decide` 比的是"两侧的字符串是否相同"，若一侧留空、
// 另一侧用占位串，同一个"没有场景摘要"的状态会被判成漂移。
func (a *Authenticator) hubRoots() (contractRoot, compRoot, sceneDigest string) {
	contractRoot, _ = wire.ContractRoot(a.visibleCaps)
	compRoot = a.compRoot
	if compRoot == "" {
		compRoot = CompositionRootUnset
	}
	sceneDigest = a.sceneDigest
	if sceneDigest == "" {
		sceneDigest = SceneDigestUnset
	}
	return contractRoot, compRoot, sceneDigest
}

// rememberResumable 在连接退出时把会话冷藏进表（`D-170` 的 `B①`：密钥沿用）。
//
// 为什么在 `serveTurns` 的收尾做而不是在 `Handle` 里：只有走到回合循环，
// 密钥、收发序号与 `contract/offer` 留下的能力面才都成立。在更早的位置记，
// 记下的会是"半个会话"——能续上，但续上来没有能力面。
func (a *Authenticator) rememberResumable(sess *Session, l *turnLoop, rk *rekey.Manager) {
	if a.res == nil || sess == nil {
		return
	}
	tr, ok := sess.Transcript()
	if !ok {
		return
	}
	var sent uint32
	l.writeMu.Lock()
	sent = l.seq
	l.writeMu.Unlock()
	cr, comp, sd := a.hubRoots()
	recv := uint32(0)
	if l.recvSeq != nil {
		recv = l.recvSeq.Load()
	}
	granted := sess.Granted()
	devID, devName := sess.Device()
	// Q-P19-6：冷藏时把结果帧链头一起存下——续连判据要拿它和 Node 报的链头比，
	// 不存就只能"从 0 起算"，续连永远判不上。
	chain := l.chainHead()
	// `hbs/8`：保留段随会话冷藏，续连才补得出缺口；新连接接手同一个段继续登记。
	var retain *sessionchain.Retainer
	if l.retain != nil {
		retain = l.retain
	}
	a.res.Put(resumeState{
		sessID: sess.ID(), deviceID: devID, deviceName: devName,
		nodePub: sess.NodePub(), transcript: tr,
		rk:      rk,
		sentSeq: sent, recvSeq: recv,
		chain:           chain,
		retain:          retain,
		epoch:           resumeEpoch,
		contractRoot:    cr,
		compositionRoot: comp,
		sceneDigest:     sd,
		nodeCaps:        sess.NodeCaps(),
		granted:         append([]string(nil), granted...),
		observeGranted:  sess.ObserveGranted(),
	})
}

// resumeEpoch 是 Hub 侧写进 `challenge.epoch` 与续连比对的代次。
//
// 恒为 1 是**已知偏差**（`D-170` 的 `D①` 与 `Q-P19-2` 已记账）：真的"每次启动换一代"
// 会把 `challenge` 的摘要改掉，而 `challenge` 在 `transcript_hash` 覆盖区内、且同时是
// KDF salt——改它等于全部帧密钥变、全部向量重算。本步的兜底是"会话表里查不到就全握手"，
// 它在"Hub 重启"这一种因上与 `epoch` 等价（重启后表本就空了）。
const resumeEpoch uint64 = 1

// handleResume 处理首帧为 `resume` 的连接。
//
// 返回后连接必被关闭：续连成功时它已经把控制权交给了 `serveTurnsWith`（那里自己收尾），
// 失败时没有任何可复用的状态。
func (a *Authenticator) handleResume(conn net.Conn, seq *uint32, body map[string]any) {
	remote := conn.RemoteAddr().String()
	sid := bodyString(body, wire.FieldSessionID)

	// H14：先 Peek（只读）再验签，最后 Claim（认领即删）。删的动作放到决策之后，
	// 否则"知道 session_id、拿不出正确签名"的一方也能把真设备的续连机会烧掉。
	rec, ok := a.res.Peek(sid)
	if !ok {
		// 会话不在窗口内（没连过 / 过期 / 已被另一条连接续走）：对外只回 AUTH_FAILED，
		// Node 据此退回全握手。用新会话号记审计——此时没有可信的会话身份可写。
		//
		// 这里**不计数**（H13）：请求体里只有 `session_id`，拒绝时还不知道是哪个设备；
		// 旧口径按来源 IP 计退避，5 条瞎猜的 `session_id` 就能把同一来源后面的合法设备
		// 挡在退避窗口外（`failKey` 的 `resume_unknown` 档）。
		a.refuse(conn, NewSession(newSessionID(), remote), "resume_unknown",
			"会话不在续连窗口内", map[string]any{"want_session": sid})
		return
	}

	sess := NewSession(rec.sessID, remote)
	defer func() { _ = sess.Transition(StateClosed) }()
	_ = conn.SetDeadline(time.Now().Add(handshakeBudget))

	f, err := wire.ParseResume(body)
	if err != nil {
		a.refuse(conn, sess, "resume_malformed", err.Error(),
			map[string]any{"node_id": rec.deviceID})
		return
	}
	// 帧里的 session_id 必须就是查表用的那一个（严格解析已保证非空，这里防"查 A 续 B"）。
	if f.SessionID != rec.sessID {
		a.refuse(conn, sess, "resume_mismatch", "帧内会话号与索引不符",
			map[string]any{"node_id": rec.deviceID})
		return
	}

	contractRoot, compRoot, sceneDigest := a.hubRoots()
	dec, drifted, derr := resume.Decide(resume.Input{
		Req: resume.Req{
			SessionID: f.SessionID, Epoch: f.Epoch, LastSeq: f.LastSeq,
			ContractRoot: f.ContractRoot, CompositionRoot: f.CompositionRoot,
			SceneDigest: f.SceneDigest,
		},
		Hub: resume.HubState{
			Epoch: rec.epoch, ContractRoot: contractRoot,
			CompositionRoot: compRoot, SceneDigest: sceneDigest,
			LastSeen: rec.at, Window: a.resumeWindow(),
		},
		Now: time.Now(),
		VerifySig: func(resume.Req) error {
			return handshake.VerifyResume(rec.nodePub,
				f.Proto, f.Nonce, f.SessionID, f.Epoch, f.LastSeq,
				f.SeenSeq, f.SeenHash, f.SeenState,
				f.ContractRoot, f.CompositionRoot, f.SceneDigest, f.Sig)
		},
	})
	if derr != nil {
		// 验签失败只在这里出现（窗口/代次/根不一致不返回 err）。
		a.refuse(conn, sess, "resume_sig", derr.Error(), map[string]any{"node_id": rec.deviceID})
		return
	}
	// 版本一致性：排在验签**之后**——未认证的帧不该换来"你版本不对"这种确认，
	// 而验签要用的 `proto` 正是本帧自报的值，所以顺序是"先自证、再核对"。
	//
	// 为什么必须核对而不是只记在签名里：`hbs/8` 的中间帧 `text` 只带增量（末帧才带全文），
	// `hbs/3` 的客户端按"累计"读会拿到错乱正文却不断链——一条看起来"成功续上"的会话，
	// 正在悄悄产出错内容。拒绝续连是可控的：Node 按 §6.5 退回全握手（拒绝 ≠ 失败），
	// 而全握手阶段不比对版本（`hello` 不带 `proto`，见 `Q-P19-8`），因此本判据只封住
	// "续连"这一条，不承诺"混跑一定被拒"。
	if f.Proto != wire.ProtoVersion {
		a.refuse(conn, sess, "resume_proto_mismatch", "帧内协议版本与本端不符",
			map[string]any{"node_id": rec.deviceID, "peer_proto": f.Proto})
		return
	}
	// Q-P19-6（`hbs/8` 起，`hbs/8` 扩补尾）：链位置判定。续连能不能"接着往下收"，
	// 取决于两侧结果帧链是否在同一位置、同一状态摘要——这是 §13.1 的快照追赶判定，
	// 不是帧序号比较。
	//
	// 判在 `dec == FullHandshake` 之前：代次不一致已经注定全握手，此时再联链没有意义
	// （那条记录的链已随重启作废）；先判会造成"版本/根都过了却被链判据拒"的误导性审计。
	var chk snapcatchup.Result
	if dec != resume.FullHandshake {
		var cerr error
		chk, cerr = a.resolveChain(rec, f)
		if cerr != nil {
			a.refuse(conn, sess, "resume_chain_malformed", cerr.Error(),
				map[string]any{"node_id": rec.deviceID})
			return
		}
		if chk.Code != snapcatchup.CodeOK {
			// 判不上就是"续连后的第一条事实无法被确认"：Node 可能漏了帧、或者根本是另一条链。
			// 这里不提供整段快照（本版没有快照帧），按 §13.1 的退化路径落到全握手——
			// 代价是多一次认证，收益是"不会一边接通一边产出对不上的正文"。
			a.refuse(conn, sess, "resume_chain_gap", "结果帧链接不上，要求全握手",
				map[string]any{"node_id": rec.deviceID, "chain_code": chk.Code, "via": chk.Via,
					"node_seq": f.SeenSeq, "hub_seq": rec.chain.Seq})
			return
		}
	}
	// `hbs/8`：判定给了 `via=tail` 就必须真发得出来。条数不符只可能是记录被并发改写，
	// 此时宁可退回全握手：接通一条"判得上却发不出"的续连，等于让对端链永远停在半路。
	// P18.6（`D-220`①）：补尾已从正确性路径移除。判定若要 `via=tail`，不再重发保留段，
	// 而是**退回全握手**：端侧重发 intent、该回合重跑、整批帧从 `chunk_index 0` 重新发出，
	// 端侧凭 `B13①` 重置拼装器整批重收。宁可多一次认证与一次模型调用，也不要两条并存路径。
	if chk.Via == snapcatchup.ViaTail {
		a.refuse(conn, sess, "resume_chain_gap", "补尾已移除，要求全握手",
			map[string]any{"node_id": rec.deviceID, "would_replay": chk.Applied,
				"hub_seq": rec.chain.Seq, "node_seq": f.SeenSeq})
		return
	}
	if dec == resume.FullHandshake {
		// 代次不一致 = 本端已重启过，密钥与内存态都失效。把记录丢弃是对的：
		// 拿回去也无法保证 nonce 不复用。丢弃只在这里发生，且是"已知设备"的决定。
		_ = a.res.Claim(sid)
		a.refuse(conn, sess, "resume_stale", "判定要求全握手",
			map[string]any{"node_id": rec.deviceID, "drifted": drifted})
		return
	}

	// 认领：并发续连只有一条能走到这里，另一条在 `Peek` 之后的 `Claim` 上失败。
	// 认领放"接管"之前、验签之后——这是唯一的删除点。
	if !a.res.Claim(sid) {
		a.refuse(conn, sess, "resume_unknown", "会话已被另一条连接续走",
			map[string]any{"node_id": rec.deviceID})
		return
	}

	// 到这里才开始"接管"：先把状态机与在线表恢复成 ready，再发 resume/ok。
	if err := sess.MarkAuthenticated(rec.deviceID, rec.deviceName, "", rec.transcript); err != nil {
		a.refuse(conn, sess, "resume_state", err.Error(), map[string]any{"node_id": rec.deviceID})
		return
	}
	sess.SetNodePub(rec.nodePub)
	// 能力面与授予面**照原样**恢复：续连不重新 `contract/offer`，这些事实没有第二次
	// 机会被写下（见 `resumeState` 的字段注释）。
	sess.SetNodeCaps(rec.nodeCaps)
	sess.SetGrant(rec.granted, rec.observeGranted)
	if err := sess.Transition(StateReady); err != nil {
		a.refuse(conn, sess, "resume_state", err.Error(), map[string]any{"node_id": rec.deviceID})
		return
	}

	// 在线表：与新建连接同一入口（容量/同设备顶号的口径不能有两条）。
	ok, detail, replaced := a.table.enter(sess.ID(), rec.deviceID, rec.deviceName, "", a.sceneRef, func() {
		_ = conn.Close()
	})
	if !ok {
		a.refuse(conn, sess, "session_limit", detail, map[string]any{"node_id": rec.deviceID})
		return
	}
	for _, old := range replaced {
		a.event(audit.TypeSessionDisconnected, rec.deviceID, old, "", map[string]any{
			"reason": "replaced_by_resume", "new_session": sess.ID(),
		})
	}
	defer a.table.leave(sess.ID())

	// 发帧序号从"上次发出的最后一帧"往下排：nonce = seq‖kid‖sid_tag，序号若回到 0
	// 就会与已用过的 nonce 撞车。这条不是洁癖，是复用密钥的代价。
	*seq = rec.sentSeq
	sig, serr := handshake.SignResumeOK(a.priv, sess.ID(), rec.epoch, rec.sentSeq)
	if serr != nil {
		a.refuse(conn, sess, "internal", serr.Error(), nil)
		return
	}
	// B10①：可选回带 `via`+`chain_head`（成对）。当前只有直连路径；
	// 补尾已按 D-229 删除，链头只供端侧观测与退化判定，不进签名材料。
	via := wire.ViaDirect
	head := []byte(rec.chain.Hash)
	okBody := wire.ResumeOKBodyChain(sess.ID(), rec.epoch, rec.sentSeq, sig, via, head)
	if okBody == nil {
		a.refuse(conn, sess, "internal", "resume/ok 可选回带不成对", nil)
		return
	}
	if err := sendStep(conn, seq, wire.TypeResumeOK, okBody); err != nil {
		a.note(sess, "write_resume_ok_failed", map[string]any{"err": err.Error()})
		return
	}

	fields := map[string]any{"node_id": rec.deviceID, "mode": dec.String()}
	if len(drifted) > 0 {
		fields["drifted"] = drifted
	}
	a.event(audit.TypeSessionResumed, rec.deviceID, sess.ID(), "", fields)
	if a.log != nil {
		_ = a.log.Event("info", "session/resumed", map[string]any{
			"session": sess.ID(), "node_id": rec.deviceID, "mode": dec.String(),
			"drifted": drifted, "last_seq": rec.sentSeq,
		})
	}

	if dec == resume.ResumeWithReconcile {
		// §6.5 第 3 步：根不一致 → 强制对账。走既有的五步，不新增消息。
		if err := a.runContract(conn, seq, sess, rec.nodePub); err != nil {
			a.refuse(conn, sess, "resume_contract", err.Error(), map[string]any{"node_id": rec.deviceID})
			return
		}
	}

	_ = conn.SetDeadline(time.Time{})
	a.serveTurnsWith(conn, seq, sess, nil,
		&turnSeed{rk: rec.rk, recvFloor: rec.recvSeq, chain: rec.chain,
			retain: rec.retain})
}

// resolveChain 把两侧链头交给 §13.1 的追赶判定（Q-P19-6 的判定落点）。
//
// `hbs/8` 起**可以补尾**：把保留段里"对端缺的那几格"作为 `Tail` 交上去，判定因此在
// "缺口在保留段内"时给出 `OK`/`via=tail`，续连不必退回全握手。
//
// 三条边界（缺一条就会从"补得上"变成"补出错误状态"）：
//   - 尾部只取 `seq > 对端链头` 的格，且必须与 Hub 链头连续——条数不符由
//     `snapcatchup.Resolve` 判 `CATCHUP_BROKEN`，不在这里重算；
//   - 跨密钥代次（`kid` 不同或已出双窗口）时不给尾：重发必然解不开，回落全握手；
//   - 快照仍恒为 nil：本版不提供快照帧，"缺口超保留段"照旧落到 `CATCHUP_FAILED`。
//
// 一侧为空链（会话刚建立、还没发过 `result`）时，`Hash`/`State` 必须是 genesis 值——
// 这条由 `snapcatchup.validate` 强制，本函数不另立校验，避免两份规则漂移。
func (a *Authenticator) resolveChain(rec resumeState, f wire.ResumeFrame) (snapcatchup.Result, error) {
	epoch := rec.epoch
	hubHead := rec.chain
	if hubHead.Seq == 0 {
		hubHead = sessionchain.Genesis()
	}
	nodeHead := sessionchain.Head{Seq: f.SeenSeq, Hash: f.SeenHash, State: f.SeenState}
	in := snapcatchup.Input{
		Node: snapcatchup.Node{
			SessionID: f.SessionID, Epoch: epoch,
			LastSeq: uint64(nodeHead.Seq), LastHash: nodeHead.Hash, StateHash: nodeHead.State,
		},
		Hub: snapcatchup.Hub{
			Epoch: epoch, HeadSeq: uint64(hubHead.Seq),
			HeadHash: hubHead.Hash, StateHash: hubHead.State,
			Window: snapcatchup.DefaultWindow,
		},
	}
	if f.SeenSeq < hubHead.Seq {
		links, lerr := rec.retain.Links(f.SeenSeq, epoch, func(kid uint32) bool {
			return rec.rk == nil || rec.rk.Accepts(kid)
		})
		if lerr != nil {
			// 取不到可重发的尾（跨代次/加密钥已出窗）：不给 Tail，判定自然落到全握手。
			// 这里只留痕，不改判定——"补不上"是结论，不是异常。
			if a.log != nil {
				_ = a.log.Event("warn", "resume/tail_unavailable", map[string]any{
					"session": rec.sessID, "node_seq": f.SeenSeq, "hub_seq": hubHead.Seq,
					"err": lerr.Error(),
				})
			}
		} else {
			in.Tail = links
		}
	}
	return snapcatchup.Resolve(in)
}
