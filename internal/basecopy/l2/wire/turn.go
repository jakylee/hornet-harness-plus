package wire

// turn.go 是 P13.3 的业务帧：`intent` 进、`result` 出，走 `kind=0` 的认证帧。
//
// 与控制帧的差别只有三处，全部来自 `hbs/8` 的定义处：
//   - `kind = 0`（app），而不是控制面的 1；
//   - `flags` 必须置 `APP_SIGNED`（本步用 MAC；`APP_ENCRYPTED` 留到高档派生 k_app 后启用）；
//   - `nonce = seq‖kid‖sid_tag`，`sid_tag` 由 session_id 派生、跨 rekey 稳定。
//
// 信封形状与控制帧完全一致（`JCS({"type":…,"body":…})`），不为业务面另发明一种容器。

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"

	"github.com/jakylee/hornet-harness-plus/internal/basecopy/protocol/framecodec"
	"github.com/jakylee/hornet-harness-plus/internal/basecopy/protocol/jcs"
)

// 业务消息名。`intent` / `result` 取《权威方案》§14.3 的命名空间语义，逐字不缩写。
const (
	TypeIntent = "intent"
	TypeResult = "result"
)

// KindApp 是业务帧的 `kind` 字节（`hbs/8`：0=app，1=control）。
const KindApp uint8 = 0

// ChanRPC 是业务请求/响应走的通道编号（§14.2 四通道里的 `rpc`）。
const ChanRPC uint8 = 3

var (
	// ErrAppFrame 表示"不是业务帧"（kind 或 flags 不符）。
	ErrAppFrame = errors.New("wire: 不是业务认证帧")
	// ErrUnknownMessage 表示信封里的 `type` 不在本层认识的消息名集合。
	ErrUnknownMessage = errors.New("wire: 未知业务消息类型")
)

// IntentBody 组 `intent`：`intent_id` 幂等键、`session_id` 归属核对、`text` 载荷。
func IntentBody(intentID, sessionID, text string) map[string]any {
	return map[string]any{
		"intent_id":  intentID,
		"session_id": sessionID,
		"text":       text,
	}
}

// IntentMethodTurn 是回合意图的 `method` 取值（`intent_core.method`，`hbs/8`）。
//
// 为什么回合也要一个 `method`：`intent_core` 的五个字段在 §6.3 里是可签名的最小核，
// 缺任何一项都只能退化成"信封声明即信"。回合意图没有别的 method，取这一个常量，
// 好处是 `turn_id`/`params_digest` 都能被真值填满（见 `SignedIntentBody`）。
const IntentMethodTurn = "turn"

// SignedIntentBody 组**带用户自证**的 `intent`（`hbs/8`）：
// 在既有三个信封字段之上补齐 `intent_core` 五字段与 `user_sig`。
//
// 三个新字段的口径（都是**真值**，不是占位）：
//   - `turn_id` 由端侧声明、Hub 采纳（`"t-" + intent_id` 的历史口径也是它，端侧先算好再签名）；
//   - `params_digest` 是 `JCS{"text":text}` 的 `sha256:` 摘要（`IntentParamsDigest`），
//     Hub 收到后**自己重算**再比，防止"签名核里是一段、信封里另一段"；
//   - `user_sig` 是 `identity.SignIntent` 对 `intent_core` 的签名（base64 标准编码）。
//
// 不带自证的旧形状（`IntentBody`）仍然合法：那是"单用户本地部署、用户级不判"的路径，
// 由 Hub 按 §7.2 的 P3 口径放行并记账。
func SignedIntentBody(intentID, sessionID, text, userID, turnID, paramsDigest, userSig string) map[string]any {
	return map[string]any{
		"intent_id":     intentID,
		"session_id":    sessionID,
		"text":          text,
		"method":        IntentMethodTurn,
		"params_digest": paramsDigest,
		"user_id":       userID,
		"turn_id":       turnID,
		"user_sig":      userSig,
	}
}

// IntentParamsDigest 算回合意图的 `params_digest`：`JCS{"text":text}` 的 `sha256:` 摘要。
//
// 只覆盖 `text`：信封上的 `session_id` 归属另有握手与读侧核对，把它折进参数摘要会让
// "同一条意图在两个会话里"变成两种摘要，白白多一处口径。
func IntentParamsDigest(text string) (string, error) {
	raw, err := jcs.Canonicalize(map[string]any{"text": text})
	if err != nil {
		return "", fmt.Errorf("wire: intent 参数规范化失败: %w", err)
	}
	sum := sha256.Sum256(raw)
	return "sha256:" + hex.EncodeToString(sum[:]), nil
}

// TurnIDForIntent 是 `turn_id` 的缺省推导口径：`"t-" + intent_id`。
//
// 导出它是因为**端侧签名要用它**：端侧不知道 Hub 内部怎么起名，只能按同一条公式算；
// 写成函数是为了让"公式改了但端侧没跟上"能在编译期露出，而不是在运行期验签失败。
func TurnIDForIntent(intentID string) string { return "t-" + intentID }

// ReplayMarkerPrefix 是幂等标记的正文前缀（`A11`/`D-212`）。
//
// 标记只在"该 intent 已结算、但正文不重放"时出现：产出点唯一（`hubsvc` 的 `Recall` 分支），
// 消费也唯一（`nodeclient` 的读循环）。前缀与拼接公式放在这里，是为了让产出与消费同源——
// 此前它只是一个裸字面量，全仓没有解析方，端侧把标记当正文写进了账本与完成回执。
const ReplayMarkerPrefix = "replay:"

// IsReplayMarker 判一条 `result` 是否是幂等标记，返回标记里的 `intent_id`。
//
// 判据用**帧自带的 `intent_id`**，不用端侧当前 `pending`：两者的差别正是这条判据要修的地方
// ——重发同一 intent 时 `pending` 恰好等于标记里的号，按 `pending` 判会把标记当成正文。
func IsReplayMarker(body map[string]any) (string, bool) {
	id, _ := body["intent_id"].(string)
	text, _ := body["text"].(string)
	if id == "" || text != ReplayMarkerPrefix+id {
		return "", false
	}
	return id, true
}

// ResultBody 组 `result`：回显同一 `intent_id`，并带本次回合号。
func ResultBody(intentID, sessionID, turnID, text string) map[string]any {
	return map[string]any{
		"intent_id":  intentID,
		"session_id": sessionID,
		"turn_id":    turnID,
		"text":       text,
	}
}

// D-146 阶段 B：流式分片是 `result` body 的可选正文扩展（同 P15.1 effects_text 先例），
// 不新增消息名、不改帧头/信封/nonce/错误码。键名定义处统一在 streamfanout 包。
const (
	FieldChunkIndex = "chunk_index"
	FieldChunkTotal = "chunk_total"
	FieldTextDelta  = "text_delta"
	FieldCumDigest  = "cumulative_digest"
	FieldFinal      = "final"
)

// StreamResultBody 在既有 ResultBody 上叠加分片元数据；extra 为 streamfanout.Chunk.Body()。
//
// `text` 的语义（`hbs/8` 起）：**中间帧只带本帧增量**，**末帧带全文**。
// 累计正文的校验凭据是 `cumulative_digest`（`streamfanout.Assembler` 逐帧比对），
// 信封里不再承载累计文本。
// 为什么不再在信封里重复累计：两处都给会让客户端分不清"text 是增量还是累计"——
// `hbs/8` 的老读法把中间帧的 `text` 当累计，正文一变短就被误判成"回复被截断"。
func StreamResultBody(intentID, sessionID, turnID, text string, extra map[string]any) map[string]any {
	b := ResultBody(intentID, sessionID, turnID, text)
	for k, v := range extra {
		b[k] = v
	}
	return b
}

// FieldCanceled 标记"这一回合被客户端取消、正文是已发出的部分"。
//
// 它出现在 `result` 上而不是新增消息名：取消的结论仍是"这一回合的结果是什么"，
// 单独一条 `turn/canceled` 会让客户端要同时维护两条结束条件。
const FieldCanceled = "canceled"

// CanceledResultBody 组一帧被取消的回合结果：正文是**已发出的累计文本**，
// 不带分片字段（取消不是"最后一片"，客户端据此按整段收口，不喂拼装器）。
func CanceledResultBody(intentID, sessionID, turnID, text string) map[string]any {
	b := ResultBody(intentID, sessionID, turnID, text)
	b[FieldCanceled] = true
	return b
}

// IsCanceled 判 result 是否为"被取消的回合结论"。
func IsCanceled(body map[string]any) bool {
	v, _ := body[FieldCanceled].(bool)
	return v
}

// IsStreamChunk 判 result body 是否携带流式分片扩展（供客户端决定走拼接路径）。
func IsStreamChunk(body map[string]any) bool {
	_, hasTotal := body[FieldChunkTotal]
	_, hasDelta := body[FieldTextDelta]
	return hasTotal && hasDelta
}

// D-150：同场景多客户端广播也是 `result` body 的可选正文扩展，不新增消息名。
//
// 为什么必须显式标记：非广播 result 的 `intent_id` 必然是"本连接刚发的那条"，
// 客户端可以据此判定串回合；广播帧的 `intent_id` 属于**发起方**，本连接没发过它。
// 靠"对不上就当广播"会把真串回合的故障吞掉，所以用一个显式位区分两者。
const FieldBroadcast = "broadcast"

// BroadcastResultBody 组一帧广播 `result`：形状与普通 result 完全一致
// （`session_id` 是**来源会话**、`intent_id`/`turn_id` 是发起方回合），
// 另置 `broadcast=true` 与流式分片扩展。
func BroadcastResultBody(intentID, originSessionID, turnID, cumulativeText string, extra map[string]any) map[string]any {
	b := StreamResultBody(intentID, originSessionID, turnID, cumulativeText, extra)
	b[FieldBroadcast] = true
	return b
}

// IsBroadcast 判 result body 是否为同场景广播帧（来源不是本连接的回合）。
func IsBroadcast(body map[string]any) bool {
	v, _ := body[FieldBroadcast].(bool)
	return v
}

// StreamInt 取流式分片的整数字段（信封用 UseNumber 保留数字原文，故兼容 json.Number）。
// 定义处唯一：客户端不自行猜数字形态，避免 float64/json.Number 两种解码口径漂移。
func StreamInt(body map[string]any, key string) (int, bool) {
	switch v := body[key].(type) {
	case json.Number:
		n, err := v.Int64()
		return int(n), err == nil
	case float64:
		return int(v), true
	case int:
		return v, true
	}
	return 0, false
}

// ErrorBody 是失败回执：只有一个 `code`（§14.3 的"唯一对外信息"）。
//
// 与控制帧的 `error` 共用同一形状，业务面的拒绝也用它，不另造 `turn_error`。
func ErrorBody(code string) map[string]any {
	return ErrorBodyWithReason(code, "")
}

// ErrorBodyWithReason 是 hbs/9 的错误回执：`code` 必填，`reason` 可选。
// reason 只在需要区分同类拒绝时出现；缺省时字节形状与 hbs/8 的 {"code"} 一致。
// reason 取值必须来自 ADR-01 的闭集，禁止在此处接受任意字符串。
func ErrorBodyWithReason(code, reason string) map[string]any {
	m := map[string]any{"code": code}
	if reason != "" {
		m["reason"] = reason
	}
	return m
}

// SidTag 计算 `sid_tag = SHA256("hbs/8|sid|" ‖ session_id)[0:4]`（§14.1）。
func SidTag(sessionID string) [4]byte {
	sum := sha256.Sum256([]byte("hbs/8|sid|" + sessionID))
	var t [4]byte
	copy(t[:], sum[:4])
	return t
}

// EncodeApp 把业务消息编成认证帧（`kind=0`、`flags=APP_SIGNED`）。
func EncodeApp(seq uint32, chanID uint8, typ string, body map[string]any, sidTag [4]byte, sealer framecodec.Sealer) ([]byte, error) {
	return EncodeSealed(KindApp, seq, chanID, typ, body, sidTag, sealer)
}

// ReadApp 从连接上读一帧业务消息（只接受 `kind=0`）。
func ReadApp(r io.Reader, sealer framecodec.Sealer) (framecodec.Frame, error) {
	return ReadSealed(r, sealer, func(k uint8) bool { return k == KindApp })
}

// MessageOf 解一封业务帧的信封。数字保留原文，理由同 `Decode`（摘要对形态敏感）。
func MessageOf(f framecodec.Frame) (string, map[string]any, error) {
	return decodeEnvelope(f.Payload)
}

// decodeEnvelope 解信封；数字保留原文，理由同 `Decode`（签名/摘要对形态敏感）。
func decodeEnvelope(payload []byte) (string, map[string]any, error) {
	dec := json.NewDecoder(bytes.NewReader(payload))
	dec.UseNumber()
	var env map[string]any
	if err := dec.Decode(&env); err != nil {
		return "", nil, fmt.Errorf("wire: 信封不是对象：%w", err)
	}
	typ, _ := env["type"].(string)
	body, ok := env["body"].(map[string]any)
	if typ == "" || !ok {
		return "", nil, ErrEnvelope
	}
	return typ, body, nil
}
