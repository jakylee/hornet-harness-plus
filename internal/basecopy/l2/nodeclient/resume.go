// resume.go 是 §6.5 续连在 **Node 侧**的落地（第③段）：保存会话事实、重连时先试
// `resume` 帧，被拒再退回全握手。
//
// 四条口径（顺序即证据）：
//  1. **先验后接**：`resume/ok` 必须用注册表里的 Hub 公钥验过（与 `rekey/resp` 同源），
//     验不过就当这条连接坏了——不签字的 `resume/ok` 能把收发序号带偏。
//  2. **密钥沿用、序号续排**：续连不重新握手，因此没有新的 `transcript`/`shared` 可派生；
//     密钥必须沿用旧会话的那一份，**发帧序号也必须接着上次**——`nonce = seq‖kid‖sid_tag`，
//     序号回到 0 就会与已用过的 nonce 撞车。这条与 Hub 侧 `*seq = rec.sentSeq` 是同一条约束的两端。
//  3. **`scene_digest` 只从 ping 学**（`N12` 的裁决 ①，《权威方案》§6.5）：心跳载荷是
//     `resume` 的合法输入；没学到就不发 `resume` 帧——宁可直接全握手，也不编一个摘要去赌
//     "会不会被判成漂移"。
//  4. **被拒 = 退回全握手，不是失败**：Hub 回 `error`（细节只在 Hub 审计里）时，
//     本端重开一条连接走 `hello`，调用方看到的仍是"重连成功"。
package nodeclient

import (
	"crypto/ed25519"
	"encoding/json"
	"fmt"
	"net"
	"time"

	"github.com/jakylee/hornet-harness-plus/internal/basecopy/l1/handshake"
	"github.com/jakylee/hornet-harness-plus/internal/basecopy/l1/sessionchain"
	"github.com/jakylee/hornet-harness-plus/internal/basecopy/l1/kdf"
	"github.com/jakylee/hornet-harness-plus/internal/basecopy/l2/wire"
)

// ProtoVersion 是 `resume` 帧里声明的协议版本（§14.1：握手前明文帧必须带 `proto`，
// 用于拒跨版本重放）。来源是 `wire.ProtoVersion`——Hub 比对同一份值，不另立字面量。
const ProtoVersion = wire.ProtoVersion

// sessionState 是一条已成立会话的可续连事实。
//
// 为什么连 `keys`、`transcript` 一起存：续连不重新握手，这两样是**唯一**能解开下一帧的东西；
// 只存会话号与根，续上之后也读不懂任何一帧。
type sessionState struct {
	sessID       string
	epoch        uint64
	contractRoot string
	compRoot     string
	sceneDigest  string
	transcript   [32]byte
	keys         kdf.Keys
	lastSent     uint32
	visibleCaps  []string
	granted      []string
	// chain 是本端结果帧链头（Q-P19-6）：续连时上报给 Hub，成功后作为新连接的起点。
	// 零值表示"从 genesis 起算"（还没收到过 `result`）。
	chain sessionchain.Head
}

// complete 判定这份状态够不够发 `resume`。
//
// 缺 `scene_digest` 就不够：它是 §6.5 第 3 步的三个比对项之一，编一个值等于让 Hub
// 去判"漂移"（然后重跑契约），比直接全握手更贵也更难归因。
func (s *sessionState) complete() bool {
	return s != nil && s.sessID != "" && s.sceneDigest != "" && len(s.keys.C2S) > 0
}

// adopted 是续连成功后被本次连接接管的东西。
type adopted struct {
	keys       kdf.Keys
	transcript [32]byte
	seq        uint32
	// chain 是续连前记住的链头：新连接从它继续折叠（不接，本次连接会从 genesis
	// 起算，下一次续连必被 Hub 拒）。
	chain sessionchain.Head
}

// tryResume 在**已拨通但还没握手**的连接上试一次续连。
//
// 返回 handled=false 且 err=nil 表示"Hub 说不能续"（拒绝帧已读掉，连接不可再用，
// 调用方应重开一条连接全握手）；err 非 nil 表示传输层失败（可重试的那类）。
func tryResume(conn net.Conn, o Options, res *Result, priv ed25519.PrivateKey) (bool, *adopted, error) {
	st := o.prev
	nonce, err := randomHex(16)
	if err != nil {
		return false, nil, err
	}
	// `epoch` 取本端记住的那份（Hub 写进 challenge 的代次）；`last_seq` 是本端已发出的
	// 最后一帧——Hub 用它把接收进度接上。
	// `proto` 取 `Options.Proto` 的覆盖（演练用），默认就是 `ProtoVersion`。
	proto := o.Proto
	if proto == "" {
		proto = ProtoVersion
	}
	// Q-P19-6：链头三项必须**和签名里的一模一样**地进请求体——Hub 拿签名验的正是它，
	// 两边各写一份就给了"用 A 的摘要、签 B 的值"的空间。
	ch := st.chain
	if ch.Seq == 0 && ch.Hash == "" && ch.State == "" {
		ch = sessionchain.Genesis()
	}
	body := wire.ResumeBody(wire.ResumeFrame{
		Proto:           proto,
		Nonce:           nonce,
		SessionID:       st.sessID,
		Epoch:           st.epoch,
		LastSeq:         st.lastSent,
		SeenSeq:         ch.Seq,
		SeenHash:        ch.Hash,
		SeenState:       ch.State,
		ContractRoot:    st.contractRoot,
		CompositionRoot: st.compRoot,
		SceneDigest:     st.sceneDigest,
	})
	// 签名覆盖上述十一项（§14.1.1 补注：11 项、标签 `hbs-resume`）。
	sig, err := handshake.SignResume(priv, proto, nonce, st.sessID, st.epoch,
		st.lastSent, ch.Seq, ch.Hash, ch.State,
		st.contractRoot, st.compRoot, st.sceneDigest)
	if err != nil {
		return false, nil, fmt.Errorf("resume 签名失败：%w", err)
	}
	body[wire.FieldResumeSig] = sig

	_ = conn.SetDeadline(time.Now().Add(o.Timeout))
	if err := wire.WriteMessage(conn, 0, wire.TypeResume, body); err != nil {
		return false, nil, fmt.Errorf("%w：发 resume 失败：%v", ErrStreamBroken, err)
	}
	typ, reply, err := wire.ReadMessage(conn)
	if err != nil {
		return false, nil, fmt.Errorf("%w：读 resume 回应失败：%v", ErrStreamBroken, err)
	}
	if typ == wire.TypeError {
		// 拒绝是"这次不能续"，不是链路坏：调用方退回全握手。
		return false, nil, nil
	}
	if typ != wire.TypeResumeOK {
		return false, nil, fmt.Errorf("%w：期待 resume/ok，实得 %s", ErrProtocol, typ)
	}
	ok, err := wire.ParseResumeOK(reply)
	if err != nil {
		return false, nil, fmt.Errorf("%w：resume/ok 不可解：%v", ErrProtocol, err)
	}
	if ok.SessionID != st.sessID {
		return false, nil, fmt.Errorf("%w：resume/ok 的会话号与请求不符", ErrProtocol)
	}
	// 先验后接：Hub 的 `resume/ok` 与 `rekey/resp` 同档，都必须签名。
	hubPub, err := o.Bundle.HubPublic()
	if err != nil {
		return false, nil, err
	}
	if err := handshake.VerifyResumeOK(hubPub, ok.SessionID, ok.Epoch, ok.Seq, ok.Sig); err != nil {
		return false, nil, fmt.Errorf("%w：resume/ok 验签失败：%v", ErrProtocol, err)
	}
	// B10①/D-229：补尾退出正确性路径后，`via=tail` 不再是可续路径；见到就退全握手。
	// 判据放在验签之后，避免未认证字段直接驱动接管（拒绝本身是保守退化，不是失败）。
	if ok.Via == wire.ViaTail {
		return false, nil, nil
	}

	// 接管：会话号取自请求（Hub 已经证实它认得），根与能力面沿用旧会话——
	// 续连不会重新 `contract/offer`，这些事实没有第二次机会被写下。
	res.SessionID = st.sessID
	res.ContractReady = true
	res.Root = st.contractRoot
	res.VisibleCaps = append([]string(nil), st.visibleCaps...)
	res.Granted = append([]string(nil), st.granted...)
	res.Resumed = true
	res.Epoch = ok.Epoch
	// B10①：可选回带只用于可观测与退化判定，不进任何新判定口径。
	res.ResumeVia = ok.Via
	res.ResumeChainHead = append([]byte(nil), ok.ChainHead...)
	return true, &adopted{keys: st.keys, transcript: st.transcript, seq: st.lastSent, chain: st.chain}, nil
}

// captureState 把一条已成立会话的事实收进可续连的状态（供下一次尝试续连）。
//
// 放在 `runTurn` 返回之后调用：`lastSent` 只有跑过回合循环才准（握手期写的帧由
// Hub 自己的序号记着），`scene_digest` 也只有 ping 过才有值。
func captureState(o Options, res *Result, transcript [32]byte, keys kdf.Keys, lastSent uint32) *sessionState {
	if res == nil || res.SessionID == "" || len(keys.C2S) == 0 {
		return nil
	}
	comp := o.CompRoot
	if comp == "" {
		comp = "sha256:node-side-unset"
	}
	return &sessionState{
		sessID:       res.SessionID,
		epoch:        res.Epoch,
		contractRoot: res.Root,
		compRoot:     comp,
		sceneDigest:  res.SceneDigest,
		transcript:   transcript,
		keys:         keys,
		lastSent:     lastSent,
		visibleCaps:  append([]string(nil), res.VisibleCaps...),
		granted:      append([]string(nil), res.Granted...),
		// Q-P19-6：链头随状态一起冷藏——"这条会话收到过哪些结果帧"是续连的判据输入，
		// 不存就等于每次续连都从零起算。
		chain: res.Chain,
	}
}

// uint64Of 取一个非负整数字段（信封 `UseNumber`，因此 `json.Number` 是常态）。
//
// 与 wire 层的解析同判据：只接受整数、拒绝负值；解析不出来就当"没这个字段"，
// 由调用方决定兜底——`epoch` 的兜底是 0，`resume` 的 `complete()` 会因此拦住续连。
func uint64Of(v any) (uint64, bool) {
	switch n := v.(type) {
	case uint64:
		return n, true
	case uint32:
		return uint64(n), true
	case int:
		if n < 0 {
			return 0, false
		}
		return uint64(n), true
	case int64:
		if n < 0 {
			return 0, false
		}
		return uint64(n), true
	case json.Number:
		i, err := n.Int64()
		if err != nil || i < 0 {
			return 0, false
		}
		return uint64(i), true
	case float64:
		if n < 0 || n != float64(uint64(n)) {
			return 0, false
		}
		return uint64(n), true
	}
	return 0, false
}
