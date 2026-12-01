// Package ttsoffload 实现 P11.3 动作②前半：语音合成的下沉路径（《权威方案》§5.5 A 路径、§5.4 决策表首行）。
//
// 结论前置：**下沉路径的判据是"Hub 侧没有音频字节"，不是"帧很小"**。字节小是结果，
// 判据是帧里不存在任何音频载体（字节、分片、私有推导），因此本包只允许 text 摘要与
// `speak_hint` 下标量字段通过；其它键一律按越界拒。
//
// 四条判定：
//
//  1. **只下发 text 与 speak_hint**：帧的 slot 列表恒为 `["text","speak_hint"]`，
//     正文只带 `text_digest`（Node 本地合成用它校验拿到的是同一段文本）。
//  2. **音频字节不出 Node**：帧里不得出现 `audio`/`pcm`/`sample`/`bytes` 类键；
//     `act/result` 也只回 `outcome:"played"` 与 `executor:"node"`。
//  3. **能力必须在场**：只有当 node 声明了 `speak_tts` 能力（决策为 `offload`）才允许走这条路径；
//     否则调用方必须改走 `hub_render`（`ttshubrender`）。
//  4. **帧体量与分片同量级可比**：`SizeBytes()` 给出帧的 JCS 字节数，供门禁核对
//     "下沉帧 ≪ Hub 合成的音频分片"，而不是靠"数百字节"这类形容词。
//
// 边界：本包不合成音频、不播放、不写事件流；`act/result` 的落盘属 Hub（§5.6）。
package ttsoffload

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"sort"
	"strings"

	"github.com/jakylee/hornet-harness-plus/internal/basecopy/l1/capability"
	"github.com/jakylee/hornet-harness-plus/internal/basecopy/l1/irschema"
	"github.com/jakylee/hornet-harness-plus/internal/basecopy/protocol/jcs"
)

// 结论码：沿用 §14.3 已登记码。
const (
	CodeOffloadRedline      = "OFFLOAD_REDLINE_VIOLATION"
	CodeSchemaIncompatible  = "SCHEMA_INCOMPATIBLE"
	CodeCapabilityUnavail   = "CAPABILITY_UNAVAILABLE"
	CodeCompositionMismatch = "COMPOSITION_MISMATCH"
)

// 归类码（detail，不进 `hbs/8`）。
const (
	DetailFrameMalformed   = "TTS_OFFLOAD_FRAME_MALFORMED"
	DetailAudioInFrame     = "TTS_OFFLOAD_AUDIO_IN_FRAME"
	DetailCapabilityAbsent = "TTS_OFFLOAD_CAPABILITY_ABSENT"
	DetailResultInvalid    = "TTS_OFFLOAD_RESULT_INVALID"
	DetailTextMissing      = "TTS_OFFLOAD_TEXT_MISSING"
	DetailHintField        = "TTS_OFFLOAD_HINT_FIELD_UNKNOWN"
	// T15（S28）的两条判据各自的归类码。
	DetailSlotList      = "TTS_OFFLOAD_SLOT_LIST_MISMATCH"
	DetailRefNotDigest  = "TTS_OFFLOAD_REF_NOT_DIGEST"
	DetailActionRef     = "TTS_OFFLOAD_ACTION_REF_INVALID"
	DetailFrameTooLarge = "TTS_OFFLOAD_FRAME_TOO_LARGE"
)

// 帧类型与结果字面量（§5.5 A 路径逐字）。
const (
	FrameTypeResultIR = "result_ir"
	OutcomePlayed     = "played"
	ExecutorNode      = "node"
)

// speak_hint 允许的字段（§5.4 IR schema；多一个字段就是厂商私有指令）。
var hintFields = []string{"lang", "voice_hint", "rate_hint"}

// Error 是下沉路径的拒绝形态。
type Error struct {
	Code   string
	Detail string
	Msg    string
}

func (e *Error) Error() string { return fmt.Sprintf("%s(%s): %s", e.Code, e.Detail, e.Msg) }

func redline(detail, format string, args ...any) error {
	return &Error{Code: CodeOffloadRedline, Detail: detail, Msg: fmt.Sprintf(format, args...)}
}

func invalid(detail, format string, args ...any) error {
	return &Error{Code: CodeSchemaIncompatible, Detail: detail, Msg: fmt.Sprintf(format, args...)}
}

func unavailable(detail, format string, args ...any) error {
	return &Error{Code: CodeCapabilityUnavail, Detail: detail, Msg: fmt.Sprintf(format, args...)}
}

// Frame 是下行帧（§5.5 A：`event {type:"result_ir", slots:["text","speak_hint"], text_digest,
// scene_ref, user_id, turn_id}`）。
//
// T15（S28）：slot 白名单放开到 `media_ref` 与 `actions`，但**判据仍是"不含字节"**——
// 这两个 slot 只允许放**引用**（blob 摘要、动作 id + 参数摘要），不允许放数据本体。
// 放开的原因是"引用"与"字节"被一条判据合并了：`media_ref` 的语义本来就是"摘要引用"，
// 却因为"任何非 text/speak_hint 的 slot 即判含音频"而连引用都发不出去。
type Frame struct {
	Type       string         `json:"type"`
	TurnID     string         `json:"turn_id"`
	UserID     string         `json:"user_id"`
	SceneRef   string         `json:"scene_ref"`
	Slots      []string       `json:"slots"`
	TextDigest string         `json:"text_digest"`
	Text       string         `json:"text"`
	SpeakHint  map[string]any `json:"speak_hint"`
	// MediaRef 是 `media_ref` slot 的取值：**blob 摘要**，不是媒体字节。
	MediaRef []string `json:"media_ref,omitempty"`
	// Actions 是 `actions` slot 的取值：动作引用与**参数摘要**（参数本体不下发，
	// 端侧按摘要核对"我执行的是这一组参数"）。
	Actions []ActionRef `json:"actions,omitempty"`
}

// ActionRef 是一条动作引用（IR schema `actions` slot 的 `id/method/params_digest/side_effect`，
// 外加 S13 要求的 `approval_ref`）。
//
// 边界：`params_digest` 是**摘要**，参数本体留在产出方；本包不搬运参数正文，
// 只保证"端侧拿到的参数摘要与 Hub 声明的一致"可被断言。
type ActionRef struct {
	ID           string `json:"id"`
	Method       string `json:"method"`
	ParamsDigest string `json:"params_digest"`
	SideEffect   string `json:"side_effect"`
	ApprovalRef  string `json:"approval_ref,omitempty"`
}

// MaxFrameBytes 是下沉帧的体量上限（JCS 字节）。
//
// 为什么要有上限：放开 slot 白名单后，"引用"与"数据"的界线只剩体量与形态两条。
// 引用应当极小（几个摘要字符串），一旦帧体量逼近音频分片，就说明有人把数据塞进了引用位。
// 8192 是取值的上界而非目标：正常帧（text + hint + 少量引用）远小于它。
const MaxFrameBytes = 8192

// Request 是一次下沉构建的输入。`Caps` 是该端声明的能力清单（只判 `kind` 是否在场）。
type Request struct {
	TurnID    string
	UserID    string
	SceneRef  string
	Text      string
	SpeakHint map[string]any
	// MediaRef / Actions 是 T15 的可选参数载体（只放引用，不放数据）。
	MediaRef []string
	Actions  []ActionRef
	Caps     []capability.Capability
}

// Build 产出下沉帧。只有 node 具备 `speak_tts` 能力时才允许（否则必须回退 `hub_render`）。
func Build(r Request) (Frame, error) {
	if strings.TrimSpace(r.TurnID) == "" || strings.TrimSpace(r.SceneRef) == "" {
		return Frame{}, invalid(DetailFrameMalformed, "下沉帧缺 turn_id/scene_ref")
	}
	if strings.TrimSpace(r.Text) == "" {
		return Frame{}, invalid(DetailTextMissing, "下沉帧缺 text：语音内容无从合成")
	}
	if !hasKind(r.Caps, capability.KindSpeakTTS) {
		return Frame{}, unavailable(DetailCapabilityAbsent,
			"node 未声明 %q：不得走下沉路径，应回退 hub_render", capability.KindSpeakTTS)
	}
	hint, err := checkHint(r.SpeakHint)
	if err != nil {
		return Frame{}, err
	}
	sum, err := jcs.Hash(r.Text)
	if err != nil {
		return Frame{}, invalid(DetailFrameMalformed, "text 无法规范化：%v", err)
	}
	f := Frame{
		Type: FrameTypeResultIR, TurnID: r.TurnID, UserID: r.UserID, SceneRef: r.SceneRef,
		Slots:      slotsFor(len(r.MediaRef) > 0, len(r.Actions) > 0),
		TextDigest: "sha256:" + hex.EncodeToString(sum[:]),
		Text:       r.Text,
		SpeakHint:  hint,
		MediaRef:   append([]string(nil), r.MediaRef...),
		Actions:    append([]ActionRef(nil), r.Actions...),
	}
	// 构建期即自检：让"产出方写出了含字节的帧"在本侧就失败，而不是等到端侧拒收。
	if err := Verify(f); err != nil {
		return Frame{}, err
	}
	return f, nil
}

// checkHint 只接受 schema 声明的三个 hint 字段，且不得夹带音频载体。
func checkHint(in map[string]any) (map[string]any, error) {
	if in == nil {
		return nil, nil
	}
	lower := map[string]bool{}
	for _, f := range hintFields {
		lower[f] = true
	}
	for k := range in {
		lk := strings.ToLower(k)
		for _, hint := range []string{"audio", "pcm", "wave", "sample", "bytes"} {
			if strings.Contains(lk, hint) {
				return nil, redline(DetailAudioInFrame,
					"speak_hint 出现音频载体字段 %q：音频字节不得出现在下沉帧里（§5.5）", k)
			}
		}
		if !lower[k] {
			return nil, invalid(DetailHintField, "speak_hint 出现未声明字段 %q", k)
		}
	}
	return in, nil
}

// SizeBytes 返回帧的 JCS 字节数，供"下沉帧 ≪ 音频分片"的量级核对。
func (f Frame) SizeBytes() (int, error) {
	canon, err := jcs.Canonicalize(f)
	if err != nil {
		return 0, invalid(DetailFrameMalformed, "帧无法规范化：%v", err)
	}
	return len(canon), nil
}

// CarriesAudio 恒为 false：「含音频字节」现在由两条具体判据判定（T15/S28）。
//
// 老口径"任何非 text/speak_hint 的 slot 即含音频"把**引用**也判成了**字节**，于是
// `media_ref`（blob 摘要）连发都发不出去。两条新判据是：
//  1. 引用判据——`media_ref` 必须是 blob 摘要形态、`actions` 必须可定位且带参数摘要，
//     受控动作还要带 `approval_ref`（引用不可能"长得像字节"）；
//  2. 字节判据——帧的 JCS 体量不得超过 `MaxFrameBytes`，且 hint 里不得夹带音频字段。
func (f Frame) CarriesAudio() bool {
	if checkSlots(f) != nil || checkRefs(f.MediaRef, f.Actions) != nil {
		return true
	}
	if strings.TrimSpace(f.TextDigest) == "" {
		return true
	}
	if _, err := checkHint(f.SpeakHint); err != nil {
		return true
	}
	if n, err := f.SizeBytes(); err != nil || n > MaxFrameBytes {
		return true
	}
	return false
}

// Verify 复核帧：类型/槽位/摘要形态/引用判据/字节判据。
func Verify(f Frame) error {
	if f.Type != FrameTypeResultIR {
		return invalid(DetailFrameMalformed, "帧 type 应为 %q，实得 %q", FrameTypeResultIR, f.Type)
	}
	if err := checkSlots(f); err != nil {
		return err
	}
	if !strings.HasPrefix(f.TextDigest, "sha256:") || len(f.TextDigest) != len("sha256:")+64 {
		return invalid(DetailFrameMalformed, "text_digest 形态不符：%q", f.TextDigest)
	}
	// text 与摘要必须同源：端侧靠它校验"合成的是同一段文本"，摘要对不上就等于换了内容。
	if strings.TrimSpace(f.Text) == "" {
		return invalid(DetailTextMissing, "帧缺 text：端侧无从合成")
	}
	sum, err := jcs.Hash(f.Text)
	if err != nil {
		return invalid(DetailFrameMalformed, "text 无法规范化：%v", err)
	}
	if got := "sha256:" + hex.EncodeToString(sum[:]); got != f.TextDigest {
		return invalid(DetailFrameMalformed, "text_digest 与 text 不符：声明 %s 实得 %s", f.TextDigest, got)
	}
	if _, err := checkHint(f.SpeakHint); err != nil {
		return err
	}
	if err := checkRefs(f.MediaRef, f.Actions); err != nil {
		return err
	}
	n, err := f.SizeBytes()
	if err != nil {
		return err
	}
	if n > MaxFrameBytes {
		return redline(DetailFrameTooLarge,
			"帧体量 %d 字节超过上限 %d：引用位里塞进了数据本体（§5.5 只允许引用）", n, MaxFrameBytes)
	}
	return nil
}

// slotsFor 按规范序给出 slot 列表：`text` 与 `speak_hint` 恒在，`media_ref`/`actions` 有值才出现。
func slotsFor(hasMedia, hasActions bool) []string {
	out := []string{irschema.SlotText, irschema.SlotSpeakHint}
	if hasMedia {
		out = append(out, irschema.SlotMediaRef)
	}
	if hasActions {
		out = append(out, irschema.SlotActions)
	}
	return out
}

// checkSlots 校验 slot 列表：必须是规范序的等价序列。
//
// 为什么"有值才出现"：slot 列表是端侧的解码清单。列了却没有值，等于让端侧去读一个不存在的
// 字段；有值却不列，等于夹带私货——两种都会让"端侧收到的东西"与"Hub 声明的东西"对不上。
func checkSlots(f Frame) error {
	want := slotsFor(len(f.MediaRef) > 0, len(f.Actions) > 0)
	if len(f.Slots) != len(want) {
		return invalid(DetailSlotList, "slot 列表应与载荷一致 %v，实得 %v", want, f.Slots)
	}
	for i := range want {
		if f.Slots[i] != want[i] {
			return invalid(DetailSlotList, "slot 列表应与载荷一致 %v，实得 %v", want, f.Slots)
		}
	}
	return nil
}

// checkRefs 是"引用判据"：引用必须是可复算的摘要或结构化引用，不得携带数据本体。
func checkRefs(media []string, actions []ActionRef) error {
	for i, m := range media {
		if !isDigestRef(m) {
			return redline(DetailRefNotDigest,
				"media_ref[%d]=%q 不是 blob 摘要（应形如 sha256:<64hex>）：引用位不得放数据", i, m)
		}
	}
	for i, a := range actions {
		if strings.TrimSpace(a.ID) == "" || strings.TrimSpace(a.Method) == "" {
			return invalid(DetailActionRef, "actions[%d] 缺 id/method：动作引用必须可定位", i)
		}
		if !isDigestRef(a.ParamsDigest) {
			return redline(DetailRefNotDigest,
				"actions[%d].params_digest=%q 不是摘要：参数本体不得进下沉帧", i, a.ParamsDigest)
		}
		switch a.SideEffect {
		case capability.SideEffectReadOnly:
			if strings.TrimSpace(a.ApprovalRef) != "" {
				return invalid(DetailActionRef, "actions[%d] 是只读动作却带 approval_ref：审批号只给受控动作", i)
			}
		case capability.SideEffectStateChange, capability.SideEffectIrreversible:
			// S13/D-104：受控动作必须带审批号，否则端侧无从证明"这次是被批准的"。
			if strings.TrimSpace(a.ApprovalRef) == "" {
				return invalid(DetailActionRef, "actions[%d] side_effect=%q 缺 approval_ref（S13/D-104）", i, a.SideEffect)
			}
		default:
			return invalid(DetailActionRef, "actions[%d] side_effect=%q 不在三值内", i, a.SideEffect)
		}
	}
	return nil
}

// isDigestRef 判断一个串是不是摘要引用（`sha256:` + 64 位小写 hex）。
func isDigestRef(s string) bool {
	if !strings.HasPrefix(s, "sha256:") || len(s) != len("sha256:")+64 {
		return false
	}
	for _, r := range s[len("sha256:"):] {
		if (r < '0' || r > '9') && (r < 'a' || r > 'f') {
			return false
		}
	}
	return true
}

// ParamsDigest 是 `actions` 的合并摘要：端侧回执带上它，Hub 据此断言"执行的是同一组参数"。
//
// 没有 actions 时返回空串——没有参数就没有"参数已对齐"这回事，空摘要不得冒充对齐结论。
func (f Frame) ParamsDigest() (string, error) {
	if len(f.Actions) == 0 {
		return "", nil
	}
	canon, err := jcs.Canonicalize(f.Actions)
	if err != nil {
		return "", invalid(DetailFrameMalformed, "actions 无法规范化：%v", err)
	}
	// 摘要必须落在**规范化字节**上：把 canon 再当字符串哈希一次，等于哈希了带引号的
	// JSON 字面量，两端永远对不上（T15 落地时踩过）。
	sum := sha256.Sum256(canon)
	return "sha256:" + hex.EncodeToString(sum[:]), nil
}

// Result 是 Node 回报（§5.5 A：`act/result {outcome:"played", executor:"node", turn_id}`）。
type Result struct {
	Type     string `json:"type"`
	TurnID   string `json:"turn_id"`
	Outcome  string `json:"outcome"`
	Executor string `json:"executor"`
	// ParamsDigest 是端侧回报的参数摘要（T15）：`actions` 的合并摘要。
	// 不下发 actions 时为空，`VerifyResult` 不强制要求——"没有参数"就不该有对齐结论。
	ParamsDigest string `json:"params_digest,omitempty"`
}

// VerifyResult 只接受"播放完成 + 端侧执行"，其它形态一律拒：
// 下沉路径的回报不得夹带裁决或事实写入（那属 Hub，§5.6）。
func VerifyResult(r Result) error {
	if r.Type != "act/result" {
		return invalid(DetailResultInvalid, "回报 type 应为 act/result，实得 %q", r.Type)
	}
	if r.TurnID == "" {
		return invalid(DetailResultInvalid, "回报缺 turn_id")
	}
	if r.Outcome != OutcomePlayed {
		return invalid(DetailResultInvalid, "outcome 应为 %q，实得 %q", OutcomePlayed, r.Outcome)
	}
	if r.Executor != ExecutorNode {
		return invalid(DetailResultInvalid, "executor 应为 %q（音频在端侧合成），实得 %q", ExecutorNode, r.Executor)
	}
	return nil
}

func hasKind(caps []capability.Capability, kind string) bool {
	for _, c := range caps {
		if c.Kind == kind {
			return true
		}
	}
	return false
}

// SlotsFor 返回某条 `offload` 决策应下发的 slot 列表；决策不是 offload 时返回空。
func SlotsFor(d string) []string {
	if d != "offload" {
		return nil
	}
	out := []string{irschema.SlotText, irschema.SlotSpeakHint}
	sort.Strings(out)
	return out
}
