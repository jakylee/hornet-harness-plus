// resume.go 是 §6.5「续连（resume）」的线上形状：`resume` 与 `resume/ok`。
//
// 为什么这里要解释"哪些是定义处的、哪些是本轮补的"——`resume` 与 `rekey` 不同类：
// §14.1.1 把 `rekey` 两条帧的字段集写死了，本仓只是照抄；§6.5 只写了请求体
// `resume {session_id, epoch, last_seq, contract_root, composition_root, scene_digest, sig}`
// 与一张三行判定表，**响应帧、签名标签、通道密级都没写**。本轮由 owner 拍板
// （`decisions.md#D-170`，`open-questions.md#Q-P19-2` 四项建议全采纳）：
//
//   - **形状**：单帧 `resume` ＋ 一条接受帧 `resume/ok`；拒绝复用既有 `error` 帧
//     （`AUTH_FAILED`），Node 据此退回全握手。不新增 `resume/req`/`resume/resp` 对。
//   - **密级**：走 `kind=1` 明文帧（与 `hello`/`auth` 同档），`sig` 自证身份；
//     `sid_tag=0`。原因：走密文要先解封才知道 `session_id`，而选密钥又需要
//     `session_id`——循环依赖，解不开。
//   - **两个附加字段**：`proto` 与 `nonce`。§6.5 的请求体里没有它们，但 §14.1 对
//     "握手前明文帧"的要求是"必须带 `proto` 与 `nonce` 防重放"。本条按 §14.1 执行，
//     且 `nonce` 进签名（否则攻击者可换 nonce 重放同一条签名）。
//   - **`resume/ok` 为什么也签名**：不签名时，伪造一条 `resume/ok` 就能把 Node 的
//     收发序号带偏——不需要掌握密钥也能造成失步/拒绝服务。签名让它与 `rekey/resp`
//     同档（"两端均须签名"）。
//
// 编码沿用既有惯例：字节字段在 JCS 里是 base64（与 `hello.eph_pub_c` 同源），
// 整数字段按 `json.Number` 原文取（信封 `UseNumber`），不经 float64。
package wire

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
)

// resume 帧的消息名（§6.5）。闭集追加两条，依据是定义处既有文本。
const (
	// TypeResume 由 Node 发起：证明"我是刚才那个会话"，请求按 last_seq 续排。
	TypeResume = "resume"
	// TypeResumeOK 由 Hub 回应：接受续连，并给出 Hub 侧的发帧序号。
	TypeResumeOK = "resume/ok"
)

// ProtoVersion 是本端声明的协议版本，也是**版本一致性的唯一判据源**。
//
// `resume` 的 `proto` 字段与签名材料都取它（`nodeclient/resume.go` 与 `hubsvc/resume.go`
// 都指向这里，不各写一份字面）。同版字面还出现在 kdf 展开标签、两个空集域标签与
// 若干向量的期望值里——那些是**契约字面**，由向量与展示值钉住，不从本常量拼接。
//
// 为什么它是判据而不只是"记下来的字段"：`hbs/8` 起中间帧的 `text` 只带增量、
// 末帧才带全文，`hbs/3` 的客户端按"累计"读会得到错乱正文却**不断链**。只把版本
// 放进签名材料等于"记下你是谁、从不核对"，因此 Hub 在验签之后比对 `f.Proto`。
const ProtoVersion = "hbs/9"

// AppVersion 是本项目程序版本，随 hello 上报并进入握手签名材料（F-10）。
// 阶段 0 固定为 0.1.0；后续由构建期注入或由 cmd 入口覆盖，不在 wire 层重复解析。
const AppVersion = "0.1.0"

// resume 帧的字段名。
const (
	FieldSessionID       = "session_id"
	FieldEpoch           = "epoch"
	FieldContractRoot    = "contract_root"
	FieldCompositionRoot = "composition_root"
	FieldSceneDigest     = "scene_digest"
	FieldProto           = "proto"
	FieldNonce           = "nonce"
	FieldResumeSig       = "sig"
	// FieldSeqHub 是 `resume/ok` 里 Hub 的**发帧**序号：Node 据此接上自己的接收窗口。
	FieldSeqHub = "seq"
	// FieldSeenSeq / FieldSeenHash / FieldSeenState 是 Node 侧"结果帧链"的链头
	// （Q-P19-6，`hbs/8`）：已折入的最后一帧 `seq`、该帧载荷摘要、累计状态摘要。
	// 三者一起上报，Hub 才能用 `snapcatchup.Resolve` 判"能不能接着这条链续"。
	FieldSeenSeq   = "seen_seq"
	FieldSeenHash  = "seen_hash"
	FieldSeenState = "seen_state"
)

// ResumeFrame 是 `resume` 帧的解析结果（§6.5 的六个判定字段 + 两个防重放字段）。
type ResumeFrame struct {
	// Proto 是本端协议版本（§14.1 要求握手前明文帧携带，用于拒跨版本重放）。
	Proto string
	// Nonce 是本帧的防重放随机串，进签名。
	Nonce string
	// SessionID 是待续连的会话号；Hub 用它查"还能不能续"。
	SessionID string
	// Epoch 是 Node 记下的 Hub 代次。Hub 重启不会改变它（见 D-170 的已知偏差），
	// 因此它不承担"识别重启"的职责——那由"会话查不到"兜底。
	Epoch uint64
	// LastSeq 是 Node **已发出**的最后一帧序号。Hub 用它把接收进度接上。
	LastSeq uint32
	// ContractRoot / CompositionRoot / SceneDigest 是 §6.5 第 3 步的三个比对项。
	ContractRoot    string
	CompositionRoot string
	SceneDigest     string
	// SeenSeq / SeenHash / SeenState 是 Node 侧结果帧链的链头（Q-P19-6）。
	//
	// 三者是**一组**：只报位置不报摘要，Hub 无法判"同一位置上是不是同一条链"；
	// 只报摘要不报位置，就无法判缺口。缺任一项即按结构不合法拒收。
	SeenSeq   uint32
	SeenHash  string
	SeenState string
	// Sig 是 Node 的 Ed25519 签名，覆盖上述十一个字段。
	Sig []byte
}

// ResumeBody 组 `resume`（§6.5 + §14.1 的两个防重放字段）。
func ResumeBody(f ResumeFrame) map[string]any {
	return map[string]any{
		FieldProto:           f.Proto,
		FieldNonce:           f.Nonce,
		FieldSessionID:       f.SessionID,
		FieldEpoch:           f.Epoch,
		FieldLastSeq:         f.LastSeq,
		FieldContractRoot:    f.ContractRoot,
		FieldCompositionRoot: f.CompositionRoot,
		FieldSceneDigest:     f.SceneDigest,
		FieldSeenSeq:         f.SeenSeq,
		FieldSeenHash:        f.SeenHash,
		FieldSeenState:       f.SeenState,
		FieldResumeSig:       f.Sig,
	}
}

// ParseResume 严格解析 `resume`：字段集恰好九个、未知字段拒、缺必填拒。
//
// 严格是必须的：`session_id` 拼错若被静默忽略，会变成"查不到会话 → 全握手"，
// 看起来像"续连窗口过期"，而不是一条能看出问题的错误。
func ParseResume(body map[string]any) (ResumeFrame, error) {
	want := []string{
		FieldProto, FieldNonce, FieldSessionID, FieldEpoch, FieldLastSeq,
		FieldSeenSeq, FieldSeenHash, FieldSeenState,
		FieldContractRoot, FieldCompositionRoot, FieldSceneDigest, FieldResumeSig,
	}
	if err := requireExactKeys(body, want, "resume"); err != nil {
		return ResumeFrame{}, err
	}
	epoch, err := uint64Field(body, FieldEpoch)
	if err != nil {
		return ResumeFrame{}, err
	}
	last, err := uint32Field(body, FieldLastSeq)
	if err != nil {
		return ResumeFrame{}, err
	}
	seenSeq, err := uint32Field(body, FieldSeenSeq)
	if err != nil {
		return ResumeFrame{}, err
	}
	sig, err := bytesField(body, FieldResumeSig, 64)
	if err != nil {
		return ResumeFrame{}, err
	}
	f := ResumeFrame{
		Proto:           bodyString(body, FieldProto),
		Nonce:           bodyString(body, FieldNonce),
		SessionID:       bodyString(body, FieldSessionID),
		Epoch:           epoch,
		LastSeq:         last,
		SeenSeq:         seenSeq,
		SeenHash:        bodyString(body, FieldSeenHash),
		SeenState:       bodyString(body, FieldSeenState),
		ContractRoot:    bodyString(body, FieldContractRoot),
		CompositionRoot: bodyString(body, FieldCompositionRoot),
		SceneDigest:     bodyString(body, FieldSceneDigest),
		Sig:             sig,
	}
	if f.Proto == "" || f.Nonce == "" || f.SessionID == "" {
		return ResumeFrame{}, fmt.Errorf("wire: resume 的 proto/nonce/session_id 不得为空")
	}
	// 链头三项必须同时给出：缺一项就无法判"接不接得上这条链"，比"报了个不完整的头"更危险。
	if f.SeenHash == "" || f.SeenState == "" {
		return ResumeFrame{}, fmt.Errorf("wire: resume 的 seen_hash/seen_state 不得为空")
	}
	return f, nil
}

// ResumeOKBody 组 `resume/ok`。
//
// `seq` 是 Hub 已发出的最后一帧序号：Node 把接收窗口从 `seq+1` 接上。不带
// `last_seq`（那是 Node 的方向），也不回带根摘要——根的差异已经在判定里用掉了，
// 回显只会让"以谁为准"多出一份可疑的副本。
func ResumeOKBody(sessionID string, epoch uint64, seq uint32, sig []byte) map[string]any {
	return map[string]any{
		FieldSessionID: sessionID,
		FieldEpoch:     epoch,
		FieldSeqHub:    seq,
		FieldResumeSig: sig,
	}
}

// ResumeOK 是 `resume/ok` 的解析结果。
type ResumeOK struct {
	SessionID string
	Epoch     uint64
	Seq       uint32
	Sig       []byte
	// Via 与 ChainHead 是可选回带（B10①）；缺省为空，代表对端未回带。
	Via       string
	ChainHead []byte
}

// ParseResumeOK 严格解析 `resume/ok`。
func ParseResumeOK(body map[string]any) (ResumeOK, error) {
	want := []string{FieldSessionID, FieldEpoch, FieldSeqHub, FieldResumeSig}
	if err := requireKeys(body, want, []string{FieldVia, FieldChainHead}, "resume/ok"); err != nil {
		return ResumeOK{}, err
	}
	epoch, err := uint64Field(body, FieldEpoch)
	if err != nil {
		return ResumeOK{}, err
	}
	seq, err := uint32Field(body, FieldSeqHub)
	if err != nil {
		return ResumeOK{}, err
	}
	sig, err := bytesField(body, FieldResumeSig, 64)
	if err != nil {
		return ResumeOK{}, err
	}
	sid := bodyString(body, FieldSessionID)
	if sid == "" {
		return ResumeOK{}, fmt.Errorf("wire: resume/ok 缺 session_id")
	}
	// 可选回带成对判定：给了 via 就必须有 chain_head，反之亦然。
	// 按"键是否出现"判，而不是按解析后的值是否为空判：空串不能冒充"对端没回带"。
	_, hasVia := body[FieldVia]
	_, hasHead := body[FieldChainHead]
	if hasVia != hasHead {
		return ResumeOK{}, fmt.Errorf("wire: resume/ok 的 %q 与 %q 必须成对出现", FieldVia, FieldChainHead)
	}
	var via string
	var head []byte
	if hasVia {
		via = bodyString(body, FieldVia)
		// 线上字节字段经 JCS 后是 base64 字符串；内存态（构造器/单测）是 []byte。
		// 与 `sig` 一样复用 `NormalizeSignatures`，不在这里另立一套解码口径。
		m := map[string]any{FieldChainHead: body[FieldChainHead]}
		if err := NormalizeSignatures(m, FieldChainHead); err != nil {
			return ResumeOK{}, err
		}
		head, _ = m[FieldChainHead].([]byte)
		if via == "" || len(head) == 0 {
			return ResumeOK{}, fmt.Errorf("wire: resume/ok 的 %q 与 %q 必须成对出现", FieldVia, FieldChainHead)
		}
	}
	return ResumeOK{SessionID: sid, Epoch: epoch, Seq: seq, Sig: sig, Via: via, ChainHead: head}, nil
}

// bodyString 取一个字符串字段；非字符串按空串处理（严格性由调用方判空）。
func bodyString(body map[string]any, key string) string {
	s, _ := body[key].(string)
	return s
}

// uint64Field 取一个非负整数字段。
//
// 与 `uint32Field` 同一套接受面（原生整数 + `json.Number` + 整值 float64），
// 只是上界放宽到 2^63-1：`epoch` 是 64 位，将来若改成"启动毫秒"，32 位装不下。
func uint64Field(body map[string]any, key string) (uint64, error) {
	switch v := body[key].(type) {
	case uint64:
		return v, nil
	case uint:
		return uint64(v), nil
	case uint32:
		return uint64(v), nil
	case int:
		if v < 0 {
			return 0, fmt.Errorf("wire: %s 不得为负: %d", key, v)
		}
		return uint64(v), nil
	case int64:
		if v < 0 {
			return 0, fmt.Errorf("wire: %s 不得为负: %d", key, v)
		}
		return uint64(v), nil
	case json.Number:
		n, err := v.Int64()
		if err != nil {
			return 0, fmt.Errorf("wire: %s 不是整数: %v", key, err)
		}
		if n < 0 {
			return 0, fmt.Errorf("wire: %s 不得为负: %d", key, n)
		}
		return uint64(n), nil
	case float64:
		if v < 0 || v != float64(uint64(v)) {
			return 0, fmt.Errorf("wire: %s 不是合法非负整数: %v", key, v)
		}
		return uint64(v), nil
	default:
		return 0, fmt.Errorf("wire: %s 类型应为整数", key)
	}
}

// ---------- resume/ok 的可选回带：`via` 与 Hub 链头（B10①，`hbs/8` b2）----------
//
// `via` 说明本会话当前走的是哪条路径（直接连接/经中继），`chain_head` 让端侧能算
// "差几条"并上报降级。两者**成对出现**：只给其一说明构造方错了，构造器直接返回 nil。
// 都是可选键，缺省即旧字节。
const (
	FieldVia       = "via"
	FieldChainHead = "chain_head"
	// ViaDirect 是当前唯一实现路径（直连）；ViaTail 是历史补尾路径，D-229 起端侧见到即退全握手。
	ViaDirect = "direct"
	ViaRelay  = "relay"
	ViaTail   = "tail"
)

// ResumeOKBodyChain 组"回带降级标记与 Hub 链头"的 `resume/ok` 载荷。
func ResumeOKBodyChain(sessionID string, epoch uint64, seq uint32, sig []byte, via string, head []byte) map[string]any {
	if via == "" || len(head) == 0 {
		return nil
	}
	body := ResumeOKBody(sessionID, epoch, seq, sig)
	body[FieldVia] = via
	// 字节字段在线上是 base64 字符串（与 `sig`、`eph_pub_*` 同口径）。显式编码而不
	// 依赖 `json.Marshal([]byte)` 的隐式行为，是为了让构造器产生的 map 与它编码后再
	// 解出的 map 形状一致——解析器只需一种口径。
	body[FieldChainHead] = base64.StdEncoding.EncodeToString(head)
	return body
}

// requireKeys 判"必填齐备 + 未声明键为零"：必填缺失或出现未登记键都算违例。
// 与 `requireExactKeys` 的差别只在一处：本函数允许一组**可选键**（成对/可缺席）。
func requireKeys(body map[string]any, required, optional []string, name string) error {
	allow := make(map[string]bool, len(required)+len(optional))
	for _, k := range required {
		allow[k] = true
		if _, ok := body[k]; !ok {
			return fmt.Errorf("wire: %s 缺字段 %q", name, k)
		}
	}
	for _, k := range optional {
		allow[k] = true
	}
	for k := range body {
		if !allow[k] {
			return fmt.Errorf("wire: %s 有未登记字段 %q", name, k)
		}
	}
	return nil
}
