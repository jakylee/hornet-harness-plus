// Package renderplan 实现 P11.3 动作①：按 `node.capabilities` 逐 slot 的
// `offload → hub_render → skip` 决策与 `render/plan` 事件（《权威方案》§5.4、§14.4「render/plan」）。
//
// 结论前置：**决策是确定性函数，不是偏好**。同一份 (IR, 能力清单, 依据, 场景收紧链) 必须得到
// 同一份 plan 与同一个 `plan_digest`；任何"看当时负载挑一个"的实现都无法事后复核。
//
// 四条判定：
//
//  1. **一个 slot 一条决策**：IR 里出现的 slot 必须逐一落决策，无缺、无重、无多余；
//     这是"逐 slot 落 `render/plan`"的可判定形态（§5.4 最后一段）。
//  2. **优先序固定**：`offload` 命中即止，不再下探；`hub_render` 只在无 node 能力时使用；
//     `skip` 是终点。场景只能用 `capabilities.fallback_chain` 收紧（删项），不能改序（§5.4 末条）。
//  3. **依据可核**：`ir_schema_ref` 必须与 IR 逐字一致、`decision_rule` 必须为 `node.capabilities`，
//     否则 `COMPOSITION_MISMATCH`——依据对不上，整份决策就是别人的决策（§6.2）。
//  4. **能力漂移只重算 plan**：本包只读能力清单与依据，不返回也不修改授权面；
//     漂移重算后 `plan_digest` 变、`effective_caps` 不变（C12/I4）。
//
// 边界：本包不写事件流（Hub 单写由调用方在拿到 `Plan` 后追加 `render/plan`）；
// 不合成音频、不排布局（`hub_render` 只是"交给 Hub 渲染插件"这一决策，产物在 `ttshubrender`）。
package renderplan

import (
	"encoding/hex"
	"fmt"
	"sort"
	"strings"

	"github.com/jakylee/hornet-harness-plus/internal/basecopy/l1/capability"
	"github.com/jakylee/hornet-harness-plus/internal/basecopy/l1/irschema"
	"github.com/jakylee/hornet-harness-plus/internal/basecopy/protocol/jcs"
)

// 三种决策（§5.4 决策表逐字）。
const (
	DecisionOffload   = "offload"
	DecisionHubRender = "hub_render"
	DecisionSkip      = "skip"
)

// DecisionRule 是 `render_plan_basis.decision_rule` 的唯一合法值（§6.2）。
const DecisionRule = "node.capabilities"

// 结论码：沿用 §14.3 已登记码，不新增协议码。
const (
	CodeCompositionMismatch   = "COMPOSITION_MISMATCH"
	CodeConfigForbidden       = "CONFIG_FORBIDDEN"
	CodeCapabilityUnavailable = "CAPABILITY_UNAVAILABLE"
	CodeOffloadRedline        = "OFFLOAD_REDLINE_VIOLATION"
	CodeSchemaIncompatible    = "SCHEMA_INCOMPATIBLE"
)

// 归类码（detail，不进 `hbs/8`）。
const (
	DetailBasisRefMismatch = "RENDER_PLAN_BASIS_REF_MISMATCH"
	DetailRuleUnsupported  = "RENDER_PLAN_RULE_UNSUPPORTED"
	DetailSlotUndecided    = "RENDER_PLAN_SLOT_UNDECIDED"
	DetailSlotDuplicate    = "RENDER_PLAN_SLOT_DUPLICATE"
	DetailSlotUnknown      = "RENDER_PLAN_SLOT_UNKNOWN"
	DetailChainReorder     = "RENDER_PLAN_CHAIN_REORDERED"
	DetailChainSkipMissing = "RENDER_PLAN_CHAIN_SKIP_MISSING"
	DetailChainUnknown     = "RENDER_PLAN_CHAIN_UNKNOWN"
	DetailRequiredNoPath   = "RENDER_PLAN_REQUIRED_NO_PATH"
	DetailDigestMismatch   = "RENDER_PLAN_DIGEST_MISMATCH"
	DetailAuthzFieldMixed  = "RENDER_PLAN_AUTHZ_FIELD_MIXED"
	DetailAcceptanceBody   = "RENDER_PLAN_AUDIO_IN_PLAN"
)

// 降级原因（`fallback_reason` 的闭集；非闭集值一律拒）。
const (
	ReasonNotRequired     = "not_required"
	ReasonDegradedToText  = "degraded_to_text"
	ReasonMediaUnrendered = "media_ref_unrendered"
	ReasonNoSpeakHint     = "no_speak_hint"
	ReasonCapabilityMiss  = "capability_missing"
	ReasonCapabilityDrift = "capability_drift"
	ReasonCapDenied       = "cap_denied"
	ReasonApprovalHold    = "approval_unavailable"
	ReasonCapFrozen       = "cap_frozen"
)

// 默认优先序（§5.4：固定为 offload → hub_render → skip）。
var DefaultChain = []string{DecisionOffload, DecisionHubRender, DecisionSkip}

// Error 是 render plan 的拒绝形态。
type Error struct {
	Code   string
	Detail string
	Msg    string
}

func (e *Error) Error() string { return fmt.Sprintf("%s(%s): %s", e.Code, e.Detail, e.Msg) }

func mismatch(detail, format string, args ...any) error {
	return &Error{Code: CodeCompositionMismatch, Detail: detail, Msg: fmt.Sprintf(format, args...)}
}

func forbidden(detail, format string, args ...any) error {
	return &Error{Code: CodeConfigForbidden, Detail: detail, Msg: fmt.Sprintf(format, args...)}
}

func unavailable(detail, format string, args ...any) error {
	return &Error{Code: CodeCapabilityUnavailable, Detail: detail, Msg: fmt.Sprintf(format, args...)}
}

// Basis 是 `welcome.render_plan_basis` 的本地视图（§6.2）。
//
// `IRSchemaRef` 与 IR 的 `schema_ref` 必须逐字一致；`HubRenderers` 是**已 pin** 的 Hub 侧
// 渲染插件清单（未 pin 的渲染器不得出现在依据里，§6.4 渲染依据校验）。`ShadowCostPolicy`
// 只作记录，不参与决策（影子成本属 P11.4）。
type Basis struct {
	IRSchemaRef      string        `json:"ir_schema_ref"`
	DecisionRule     string        `json:"decision_rule"`
	HubRenderers     []HubRenderer `json:"hub_renderers"`
	ShadowCostPolicy string        `json:"shadow_cost_policy,omitempty"`
}

// HubRenderer 是 Hub 侧渲染插件对某个 `kind` 的可用声明。
type HubRenderer struct {
	ID   string `json:"id"`
	Kind string `json:"kind"`
}

// NodeCapability 是 `node.capabilities[]` 在决策侧的投影（形状校验与摘要属 P11.1）。
type NodeCapability struct {
	ID   string `json:"id"`
	Kind string `json:"kind"`
}

// Decision 是一条逐 slot 决策（§14.4：`{slot, decision, capability_id, fallback_reason?}`）。
type Decision struct {
	Slot           string `json:"slot"`
	Decision       string `json:"decision"`
	CapabilityID   string `json:"capability_id"`
	FallbackReason string `json:"fallback_reason,omitempty"`
}

// Plan 是 `render/plan` 事件正文（§14.4 逐字段）。
type Plan struct {
	TurnID      string     `json:"turn_id"`
	SceneRef    string     `json:"scene_ref"`
	IRSchemaRef string     `json:"ir_schema_ref"`
	Decisions   []Decision `json:"decisions"`
	PlanDigest  string     `json:"plan_digest"`
	UserID      string     `json:"user_id"`
}

// Input 是一次决策的全部输入。`SlotValues` 是 IR 的 slot 视图（值只读，用来判 `speak_hint`
// 是否为空、`actions` 是否为空等"有没有内容要渲染"）。
type Input struct {
	TurnID        string
	UserID        string
	SceneRef      string
	Basis         Basis
	SchemaRef     string
	SlotValues    map[string]any
	Required      []string
	NodeCaps      []NodeCapability
	FallbackChain []string
}

// slotKinds 是 slot → 所需能力 `kind` 的固定映射（§5.4 决策表逐行）。
//
// `text` 映射为空串：文本显示是降级底线，不需要任何能力即可 `offload`；
// 语音决策挂在 `speak_hint` 上，避免同一个音频在两个 slot 上各决策一次。
var slotKinds = map[string]string{
	irschema.SlotText:       "",
	irschema.SlotStructured: capability.KindDisplayRender,
	irschema.SlotMediaRef:   capability.KindDisplayRender,
	irschema.SlotActions:    capability.KindActuate,
	irschema.SlotSpeakHint:  capability.KindSpeakTTS,
}

// Build 产出确定性 `render/plan`。
func Build(in Input) (Plan, error) {
	if strings.TrimSpace(in.TurnID) == "" || strings.TrimSpace(in.UserID) == "" ||
		strings.TrimSpace(in.SceneRef) == "" {
		return Plan{}, forbidden(DetailBasisRefMismatch, "render plan 缺 turn_id/user_id/scene_ref")
	}
	// 依据可核：引用与规则都必须对得上，否则决策依据不属于这份 IR。
	if ref := strings.TrimSpace(in.Basis.IRSchemaRef); ref == "" || ref != in.SchemaRef {
		return Plan{}, mismatch(DetailBasisRefMismatch,
			"render_plan_basis.ir_schema_ref %q 与 IR.schema_ref %q 不一致", in.Basis.IRSchemaRef, in.SchemaRef)
	}
	if in.Basis.DecisionRule != DecisionRule {
		return Plan{}, forbidden(DetailRuleUnsupported,
			"decision_rule %q 不受支持：决策依据恒为 %q（§6.2）", in.Basis.DecisionRule, DecisionRule)
	}
	chain, err := ChainOf(in.FallbackChain)
	if err != nil {
		return Plan{}, err
	}
	allowed := map[string]bool{}
	for _, d := range chain {
		allowed[d] = true
	}

	required := map[string]bool{}
	for _, name := range in.Required {
		required[name] = true
	}
	caps := normalizeCaps(in.NodeCaps)

	names := make([]string, 0, len(in.SlotValues))
	for name := range in.SlotValues {
		if _, ok := slotKinds[name]; !ok {
			return Plan{}, forbidden(DetailSlotUnknown, "IR 出现未声明 slot %q", name)
		}
		names = append(names, name)
	}
	sort.Strings(names)
	// `text` 必填由 schema 保证；这里只判"决策覆盖完整"。
	if len(names) == 0 {
		return Plan{}, forbidden(DetailSlotUndecided, "IR 无任何 slot：plan 必须逐 slot 决策")
	}

	decisions := make([]Decision, 0, len(names))
	for _, name := range names {
		d, err := decide(name, in.SlotValues[name], required[name], allowed, caps, in.Basis.HubRenderers)
		if err != nil {
			return Plan{}, err
		}
		decisions = append(decisions, d)
	}

	plan := Plan{
		TurnID: in.TurnID, UserID: in.UserID, SceneRef: in.SceneRef,
		IRSchemaRef: in.SchemaRef, Decisions: decisions,
	}
	dg, err := digestOf(plan)
	if err != nil {
		return Plan{}, err
	}
	plan.PlanDigest = dg
	return plan, nil
}

// ChainOf 校验场景收紧链并返回规范化结果（构建期与运行期共用同一份判定）。
//
// 规则：必须是默认优先序 `offload → hub_render → skip` 的子序列——删项可以、改序不行；
// 且必须保留 `skip`（没有终点的链会退化成"必成"约定）。
func ChainOf(chain []string) ([]string, error) {
	if len(chain) == 0 {
		return DefaultChain, nil
	}
	seen := map[string]bool{}
	for _, d := range chain {
		if d != DecisionOffload && d != DecisionHubRender && d != DecisionSkip {
			return nil, forbidden(DetailChainUnknown, "fallback_chain 出现未知决策 %q", d)
		}
		seen[d] = true
	}
	if !seen[DecisionSkip] {
		return nil, forbidden(DetailChainSkipMissing,
			"fallback_chain 必须保留 %q：没有 skip 就没有终点，链会退化成「必成」的约定", DecisionSkip)
	}
	// 子序列判定：按默认序扫描，链里出现的项必须逐个命中且顺序一致。
	out := make([]string, 0, len(chain))
	i := 0
	for _, d := range DefaultChain {
		if i < len(chain) && chain[i] == d {
			out = append(out, d)
			i++
		}
	}
	if i != len(chain) {
		return nil, forbidden(DetailChainReorder,
			"fallback_chain %v 与默认优先序 %v 顺序不一致：场景只能收紧、不能改序（§5.4）",
			chain, DefaultChain)
	}
	return out, nil
}

// decide 是单 slot 决策：优先序命中即止。
func decide(slot string, value any, required bool, allowed map[string]bool,
	caps []NodeCapability, renderers []HubRenderer) (Decision, error) {
	kind := slotKinds[slot]

	// 空值 slot 不产生"需要渲染"的诉求：`speak_hint:null` 就是"不要语音"。
	if isEmptySlot(value) {
		return Decision{Slot: slot, Decision: DecisionSkip, CapabilityID: "", FallbackReason: ReasonNoSpeakHint}, nil
	}
	if kind == "" { // text：降级底线，与收紧链无关——没有文本，任何"降级"都不成立
		return Decision{Slot: slot, Decision: DecisionOffload, CapabilityID: ""}, nil
	}

	if allowed[DecisionOffload] {
		if id := pickCapability(caps, kind); id != "" {
			return Decision{Slot: slot, Decision: DecisionOffload, CapabilityID: id}, nil
		}
	}
	if allowed[DecisionHubRender] {
		if id := pickRenderer(renderers, kind); id != "" {
			return Decision{Slot: slot, Decision: DecisionHubRender, CapabilityID: id}, nil
		}
	}

	if slot == irschema.SlotActions && required {
		// 必需动作无执行方：跳过等于悄悄取消一次副作用，必须显式失败而不是 skip。
		return Decision{}, unavailable(DetailRequiredNoPath,
			"必需 slot %q 既无 node 能力也无 Hub 插件：动作不得静默跳过", slot)
	}
	reason := ReasonNotRequired
	if required {
		switch slot {
		case irschema.SlotMediaRef:
			reason = ReasonMediaUnrendered
		default:
			reason = ReasonDegradedToText
		}
	}
	return Decision{Slot: slot, Decision: DecisionSkip, CapabilityID: "", FallbackReason: reason}, nil
}

// pickCapability 按 id 字典序取第一个匹配 kind 的 node 能力：顺序不参与语义，选择必须可复现。
func pickCapability(caps []NodeCapability, kind string) string {
	best := ""
	for _, c := range caps {
		if c.Kind != kind {
			continue
		}
		if best == "" || c.ID < best {
			best = c.ID
		}
	}
	return best
}

func pickRenderer(list []HubRenderer, kind string) string {
	best := ""
	for _, r := range list {
		if r.Kind != kind {
			continue
		}
		if best == "" || r.ID < best {
			best = r.ID
		}
	}
	return best
}

// normalizeCaps 去重并按 id 排序：同一份能力清单恒得同一份决策。
func normalizeCaps(caps []NodeCapability) []NodeCapability {
	out := make([]NodeCapability, len(caps))
	copy(out, caps)
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	dedup := out[:0]
	for i, c := range out {
		if i > 0 && c.ID == out[i-1].ID {
			continue
		}
		dedup = append(dedup, c)
	}
	return dedup
}

func isEmptySlot(v any) bool {
	switch v := v.(type) {
	case nil:
		return true
	case string:
		return strings.TrimSpace(v) == ""
	case []any:
		return len(v) == 0
	case map[string]any:
		return len(v) == 0
	}
	return false
}

// digestOf 对"除 plan_digest 外的正文"求 `sha256(JCS(...))`：摘要字段自身不参与摘要。
func digestOf(p Plan) (string, error) {
	body := struct {
		TurnID      string     `json:"turn_id"`
		SceneRef    string     `json:"scene_ref"`
		IRSchemaRef string     `json:"ir_schema_ref"`
		Decisions   []Decision `json:"decisions"`
		UserID      string     `json:"user_id"`
	}{p.TurnID, p.SceneRef, p.IRSchemaRef, p.Decisions, p.UserID}
	sum, err := jcs.Hash(body)
	if err != nil {
		return "", forbidden(DetailDigestMismatch, "render plan 无法规范化：%v", err)
	}
	return "sha256:" + hex.EncodeToString(sum[:]), nil
}

// Verify 重算 `plan_digest` 并与声明比对：被改过的 plan 不得当作决策记录使用。
func Verify(p Plan) error {
	dg, err := digestOf(p)
	if err != nil {
		return err
	}
	if p.PlanDigest != dg {
		return mismatch(DetailDigestMismatch, "plan_digest 重算不符：声明 %s 实得 %s", p.PlanDigest, dg)
	}
	return nil
}

// CheckComplete 校验"逐 slot 完备"：决策覆盖 IR 的每个 slot 恰好一次，无多余项。
// 它与 `Build` 的覆盖判定互补——`Build` 保证生成时完备，本函数保证**拿到的** plan 完备。
func CheckComplete(p Plan, slotValues map[string]any) error {
	seen := map[string]int{}
	for _, d := range p.Decisions {
		if _, ok := slotKinds[d.Slot]; !ok {
			return forbidden(DetailSlotUnknown, "plan 含未声明 slot %q", d.Slot)
		}
		seen[d.Slot]++
		if seen[d.Slot] > 1 {
			return forbidden(DetailSlotDuplicate, "slot %q 出现多条决策", d.Slot)
		}
		if err := checkDecisionShape(d); err != nil {
			return err
		}
	}
	for name := range slotValues {
		if seen[name] == 0 {
			return forbidden(DetailSlotUndecided, "slot %q 没有决策：逐 slot 决策不得缺项", name)
		}
	}
	return nil
}

// checkDecisionShape 校验单条决策：枚举闭合、capability_id 与 decision 一致、skip 必须带原因。
func checkDecisionShape(d Decision) error {
	switch d.Decision {
	case DecisionOffload, DecisionHubRender:
		if d.FallbackReason != "" {
			return forbidden(DetailSlotUndecided, "slot %q 是 %s 却带 fallback_reason", d.Slot, d.Decision)
		}
	case DecisionSkip:
		if d.FallbackReason == "" {
			return forbidden(DetailSlotUndecided, "slot %q 被 skip 却没有 fallback_reason：跳过必须有理由", d.Slot)
		}
		if d.CapabilityID != "" {
			return forbidden(DetailSlotUndecided, "slot %q 被 skip 却指向能力 %q", d.Slot, d.CapabilityID)
		}
	default:
		return forbidden(DetailSlotUndecided, "slot %q 的 decision %q 不在三值内", d.Slot, d.Decision)
	}
	return nil
}

// Frame 返回 §14.4 的 `render/plan` 帧形状，供 Hub 单写追加事件日志。
func (p Plan) Frame() map[string]any {
	dec := make([]any, 0, len(p.Decisions))
	for _, d := range p.Decisions {
		m := map[string]any{
			"slot": d.Slot, "decision": d.Decision, "capability_id": d.CapabilityID,
		}
		if d.FallbackReason != "" {
			m["fallback_reason"] = d.FallbackReason
		}
		dec = append(dec, m)
	}
	return map[string]any{
		"turn_id": p.TurnID, "scene_ref": p.SceneRef, "ir_schema_ref": p.IRSchemaRef,
		"decisions": dec, "plan_digest": p.PlanDigest, "user_id": p.UserID,
	}
}

// DecisionOf 取某 slot 的决策（不存在时返回 false）。
func (p Plan) DecisionOf(slot string) (Decision, bool) {
	for _, d := range p.Decisions {
		if d.Slot == slot {
			return d, true
		}
	}
	return Decision{}, false
}

// Acceptance 校验"决策只谈可行性、不谈授权"：plan 帧出现授权面字段即拒（C12/I4）。
// 结构上 `Plan` 只有六字段，本函数防的是后续有人往帧里塞 `granted_caps`/`effective_caps`
// 这类"决策顺带改授权"的字段。
func Acceptance(p Plan) error {
	for k := range p.Frame() {
		switch k {
		case "turn_id", "scene_ref", "ir_schema_ref", "decisions", "plan_digest", "user_id":
		default:
			return forbidden(DetailAuthzFieldMixed, "render/plan 帧出现越界键 %q：决策不得携带授权面", k)
		}
	}
	return nil
}
