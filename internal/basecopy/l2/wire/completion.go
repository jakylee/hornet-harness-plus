package wire

// completion.go 是「回合完成回执」的定义处：客户端把某一类产物实际处理完之后，
// 向 Hub 回报一条完成标志。
//
// 契约口径（D-145 + D-151）：**复用 `act/result` 的完整字段形状**（§14.4 逐字字段集），
// 不新增消息名、不新增字段、不改 hbs/8 字节面。与同消息名的另两种形状靠两点区分：
//
//   - action_id 用专用 slot：`<turn_id>:completion` 或 `<turn_id>:completion.<class>`；
//     派发回报用 `echo.route`/`actuate.route`，语音回报用最小形状（无 action_id）。
//   - outcome 取白名单 `DISPLAYED`/`PLAYED`/`RENDERED`（大写完成标志）；
//     派发回报用 `OK`/`failed`，语音回报用小写 `played`，互不混淆。
//
// D-151：**一个回合可以产出多类结果，每类各出一条回执**——正文显示完是一条、
// 语音播完是一条、媒体放完是一条。类的区分放在 action_id 的 slot 段（`completion.<class>`），
// 不进新字段；outcome 仍取那三个值，**同值不同类不算冲突**（`speech` 与 `media` 都是 PLAYED，
// 但一个是播报读完、一个是音乐放完，链上靠 class 分开记）。
//
// 流式文本只算一类：分片是传输方式，不是产物种类。帧内完整性由 `chunk_total` +
// `cumulative_digest` + `final` 证明（D-146），"用户已看到完整正文"由一条 `text` 回执证明，
// 两者分工，不按帧出回执（否则链上会变成 O(帧数) 条重复事实）。
//
// 旧形状兼容：不带类的 `<turn>:completion` 仍被接受，按 `text` 类入账，且 outcome
// 保持 D-145 的三值宽松（历史客户端可能用 RENDERED 表示"正文渲染完"）；
// 只有带类的新形状才强制 (类, outcome) 矩阵。
//
// 签名沿用 `nodeexec.SignAct`（覆盖 turn_id/action_id/outcome/effects_digest/approval_ref），
// Hub 用注册表公钥 `VerifyActSig` 验收；完成回执无审批动作，approval_ref 留空。

import (
	"fmt"
	"strings"
)

// CompletionSlot 是完成回执专用 slot 的前缀；带类时形如 `completion.text`。
const CompletionSlot = "completion"

// 产物类（D-151）：一回合可能同时产出多类结果，每类各出一条回执。
//
// 闭集，定义处唯一。类名进 action_id 的 slot 段，**不新增字段、不新增消息名**。
const (
	// ClassText 是 `result` 正文（含流式分片）：整条流算一类，只出一条。
	ClassText = "text"
	// ClassSpeech 是语音（`result_ir` 下沉路与 `blob` 合成路同一类）。
	ClassSpeech = "speech"
	// ClassRender 是渲染产物（`display_render`）。
	ClassRender = "render"
	// ClassMedia 是媒体产物（音乐/视频等）**播放完毕**。
	//
	// 与 `speech` 同为 `PLAYED` 却单列一类：播报读完与音乐放完是两件事，
	// 共用一个类会让链上再也分不开"谁放完了"（D-151 的起因就是这个）。
	ClassMedia = "media"
)

// 完成回执的 outcome 白名单（大写完成标志，与派发/语音回报的小写取值区分）。
const (
	OutcomeDisplayed = "DISPLAYED"
	OutcomePlayed    = "PLAYED"
	OutcomeRendered  = "RENDERED"
)

// classOutcomes 是「类 → 允许的 outcome」矩阵；定义处唯一，其余各层一律调 ClassAccepts。
//
// 为什么不是"任意类 × 任意 outcome"：`text` 报 `PLAYED` 意味着"正文播完了"——
// 没有这种产物；允许它只会让链上出现无法解释的组合。
var classOutcomes = map[string][]string{
	ClassText:   {OutcomeDisplayed},
	ClassSpeech: {OutcomePlayed},
	ClassRender: {OutcomeRendered},
	ClassMedia:  {OutcomePlayed},
}

// completionClasses 是类闭集的稳定顺序（文档、门禁与错误消息按它列出）。
var completionClasses = []string{ClassText, ClassSpeech, ClassRender, ClassMedia}

// IsCompletionOutcome 判 outcome 是否为合法完成标志（三值闭集）。
func IsCompletionOutcome(s string) bool {
	return s == OutcomeDisplayed || s == OutcomePlayed || s == OutcomeRendered
}

// IsCompletionClass 判类名是否在闭集内。
func IsCompletionClass(c string) bool {
	_, ok := classOutcomes[c]
	return ok
}

// ClassAccepts 判 (类, outcome) 组合是否合法。
func ClassAccepts(class, outcome string) bool {
	for _, o := range classOutcomes[class] {
		if o == outcome {
			return true
		}
	}
	return false
}

// CompletionClasses 返回类闭集（固定顺序）。
func CompletionClasses() []string { return append([]string(nil), completionClasses...) }

// SoleOutcome 返回某类唯一允许的完成标志（矩阵的逆查）。
//
// 端侧组回执时不该自己挑 outcome——挑错就是"用 PLAYED 报正文"，矩阵会拒。
// 这里要求"该类恰好一项"，一旦未来某类允许多项就返回 false，逼调用方显式指定，
// 不让"取第一项"这种隐式选择悄悄决定语义。
func SoleOutcome(class string) (string, bool) {
	outs := classOutcomes[class]
	if len(outs) != 1 {
		return "", false
	}
	return outs[0], true
}

// CompletionActionID 是不带类别的完成回执 action_id：`<turn_id>:completion`。
//
// 保留给"只有一个产物类"的旧路径（D-145 客户端）；带类的新路径用 CompletionActionIDFor。
// 两者在 Hub 侧等价：不带类即按 `text` 类入账，这样旧客户端零改动。
func CompletionActionID(turnID string) string { return ActionID(turnID, CompletionSlot) }

// CompletionActionIDFor 是带类别的完成回执 action_id：`<turn_id>:completion.<class>`。
func CompletionActionIDFor(turnID, class string) string {
	if class == "" {
		return CompletionActionID(turnID)
	}
	return ActionID(turnID, CompletionSlot+"."+class)
}

// completionSlotOf 取 action_id 里最后一个 `:` 之后的 slot 段。
//
// turn_id 不含 `:`（`t-` + intent_id，intent_id 由设备号/runID/序号拼成），
// 故用最后一个 `:` 切分即可，不必猜哪个冒号是分隔符。
func completionSlotOf(actionID string) string {
	i := strings.LastIndex(actionID, ":")
	if i < 0 || i+1 >= len(actionID) {
		return ""
	}
	return actionID[i+1:]
}

// isLegacyCompletionSlot 判是否 D-145 的不带类形状。
func isLegacyCompletionSlot(slot string) bool { return slot == CompletionSlot }

// classedSlot 判是否带类形状并返回类名；不是完成槽返回 ("", false)。
func classedSlot(slot string) (string, bool) {
	if !strings.HasPrefix(slot, CompletionSlot+".") {
		return "", false
	}
	return strings.TrimPrefix(slot, CompletionSlot+"."), true
}

// ClassOf 从 action_id 解出产物类（不带类的旧形状按 `text` 计）；不是完成槽返回 ok=false。
func ClassOf(actionID string) (string, bool) {
	slot := completionSlotOf(actionID)
	if slot == "" {
		return "", false
	}
	if isLegacyCompletionSlot(slot) {
		return ClassText, true
	}
	if c, ok := classedSlot(slot); ok {
		return c, true
	}
	return "", false
}

// IsCompletion 判一条 `act/result` body 是否算完成回执形状。
//
// 旧形状（不带类）沿用 D-145 的判据：slot 为 `completion` 且 outcome 是三值之一。
// 新形状（带类）额外要求类在闭集内、且 (类, outcome) 在矩阵内——`text+PLAYED`
// 这类无法解释的组合不进链。两个分支都要求 action_id 与 outcome 同时成立，
// 只看一个会让"错 outcome 的回执"漏进派发路径或反之。
func IsCompletion(body map[string]any) bool {
	a := stringOf(body, "action_id")
	o := stringOf(body, "outcome")
	if a == "" || o == "" {
		return false
	}
	slot := completionSlotOf(a)
	switch {
	case slot == "":
		return false
	case isLegacyCompletionSlot(slot):
		return IsCompletionOutcome(o)
	default:
		c, ok := classedSlot(slot)
		return ok && IsCompletionClass(c) && ClassAccepts(c, o)
	}
}

// CompletionBody 组不带类别的完成回执（旧路径，等价于 `text` 类）。
//
// effectsText 是客户端已处理正文（用于 Hub 复算 effects_digest）；为空时不写该字段，
// 此时 Hub 只能用签名里的摘要验真、不能复算正文——门禁要求带上正文。
func CompletionBody(turnID, outcome, effectsDigest, executor, userID, sig, effectsText string) map[string]any {
	return CompletionBodyFor(turnID, "", outcome, effectsDigest, executor, userID, sig, effectsText)
}

// CompletionBodyFor 组带类别的完成回执：字段集与 ActFullBody 完全一致，
// 只把 action_id 换成 `<turn>:completion.<class>`、outcome 换成该类允许的完成标志。
func CompletionBodyFor(turnID, class, outcome, effectsDigest, executor, userID, sig, effectsText string) map[string]any {
	return ActFullBody(turnID, CompletionActionIDFor(turnID, class),
		outcome, effectsDigest, "", executor, userID, sig, effectsText)
}

// CompletionFrame 是一条解析后的完成回执：完整字段集 + 产物类。
type CompletionFrame struct {
	ActFrame
	// Class 是产物类；不带类的旧形状解析为 `text`。
	Class string
	// Legacy 为真表示客户端用的是不带类的旧形状（链上仍按 Class 记账，便于统一）。
	Legacy bool
}

// ParseCompletion 解完成回执：先按完整 act/result 解，再校验 slot、类与 (类, outcome) 矩阵。
func ParseCompletion(body map[string]any) (CompletionFrame, error) {
	f, err := ParseActFull(body)
	if err != nil {
		return CompletionFrame{}, err
	}
	slot := completionSlotOf(f.ActionID)
	if slot == "" {
		return CompletionFrame{}, fmt.Errorf("wire: 完成回执 action_id %q 不是 `<turn>:completion[.<class>]` 形状",
			f.ActionID)
	}
	if isLegacyCompletionSlot(slot) {
		// 旧形状：与 D-145 逐字一致（三值任一 + 精确 action_id）。
		if !IsCompletionOutcome(f.Outcome) {
			return CompletionFrame{}, fmt.Errorf("wire: 完成回执 outcome %q 不在白名单", f.Outcome)
		}
		if f.ActionID != CompletionActionID(f.TurnID) {
			return CompletionFrame{}, fmt.Errorf("wire: 完成回执 action_id 应为 %q，实得 %q",
				CompletionActionID(f.TurnID), f.ActionID)
		}
		return CompletionFrame{ActFrame: f, Class: ClassText, Legacy: true}, nil
	}
	class, _ := classedSlot(slot)
	if !IsCompletionClass(class) {
		return CompletionFrame{}, fmt.Errorf("wire: 完成回执的产物类 %q 不在闭集内（%v）",
			class, completionClasses)
	}
	if !ClassAccepts(class, f.Outcome) {
		return CompletionFrame{}, fmt.Errorf("wire: 产物类 %q 不接受 outcome %q（允许 %v）",
			class, f.Outcome, classOutcomes[class])
	}
	// turn_id 与 action_id 必须自洽：action_id 由本回合号构造，多一个冒号少一个冒号都不行。
	if f.ActionID != CompletionActionIDFor(f.TurnID, class) {
		return CompletionFrame{}, fmt.Errorf("wire: 完成回执 action_id 应为 %q，实得 %q",
			CompletionActionIDFor(f.TurnID, class), f.ActionID)
	}
	return CompletionFrame{ActFrame: f, Class: class}, nil
}
