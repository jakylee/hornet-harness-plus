// Package capability 实现 P11.1 动作①③④：`node.capabilities[]` 声明形态、场景侧只声明
// 允许 `kind` 与能力配对，以及"能力 vs 目录"的口径分离（《权威方案》§5.3、§15.4「host:node」）。
//
// 结论前置：**能力声明是端侧的执行清单，不是授权面**。它回答"这台设备能做什么"，
// 授权面回答"这个用户被允许做什么"；两者混用会让"设备能力变多"被误读成"用户权限变大"（C15/I4）。
// 所以本包只做三件事：形状校验、`kind` 配对、与 `catalog_entries` 的分离核对。
//
// 三条判定：
//
//  1. **形状可判定**：`id` 形如 `<namespace>.<kind>.<name>` 且中段与 `kind` 一致；
//     `input_types`/`output_types` 非空、无空项；`side_effect` 取三值之一；`executor` 恒为 `node`。
//  2. **kind 是类型维度，不是封闭枚举**：只校验非空与 id 一致，具体能力名由 L3 插件声明、
//     经场景包 `pin` 锁定；场景包能做的事只有"声明允许哪些 kind 与哪些配对"（`SceneAllows`）。
//  3. **口径分离**：`node.capabilities[]` 与 `catalog_entries` 都进摘要、但不相混——
//     同名同 id 出现在两侧即拒（`CheckSeparation`）。
//
// 边界：本包不解析 `hello` 帧字节、不写事件流、不参与 `composition_root`（摘要与握手在
// `digest.go`；落运行事实 `node/capability` 由调用方写）。
package capability

import (
	"fmt"
	"sort"
	"strings"
)

// `kind` 的四个类型示例（§5.3 明示"示例，不是封闭枚举"）。
const (
	KindSpeakTTS      = "speak_tts"
	KindDisplayRender = "display_render"
	KindActuate       = "actuate"
	KindVoiceInputASR = "voice_input_asr"
)

// `side_effect` 三值（§5.3）。
const (
	SideEffectReadOnly     = "read_only"
	SideEffectStateChange  = "state_change"
	SideEffectIrreversible = "irreversible"
	ExecutorNode           = "node"
	CostUnitToken          = "token"
	CostUnitCall           = "call"
	CostUnitByte           = "byte"
	CostUnitMS             = "ms"
	minIDParts             = 3
)

// 结论码：沿用 §14.3 已登记的码；更细归类码是 detail，不进 `hbs/8`。
const (
	CodeAuthFailed            = "AUTH_FAILED"
	CodeSchemaIncompatible    = "SCHEMA_INCOMPATIBLE"
	CodeCapabilityUnavailable = "CAPABILITY_UNAVAILABLE"
)

// 归类码（detail，不进 `hbs/8`）。
const (
	DetailDeclareMalformed    = "CAPABILITY_DECLARE_MALFORMED"
	DetailIDFormat            = "CAPABILITY_ID_FORMAT"
	DetailKindMismatch        = "CAPABILITY_KIND_MISMATCH"
	DetailTypesEmpty          = "CAPABILITY_TYPES_EMPTY"
	DetailSideEffectInvalid   = "CAPABILITY_SIDE_EFFECT_INVALID"
	DetailExecutorNotNode     = "CAPABILITY_EXECUTOR_NOT_NODE"
	DetailCostHintInvalid     = "CAPABILITY_COST_HINT_INVALID"
	DetailDuplicateID         = "CAPABILITY_DUPLICATE_ID"
	DetailCatalogMixed        = "CAPABILITY_CATALOG_MIXED"
	DetailSceneKindNotAllowed = "CAPABILITY_SCENE_KIND_NOT_ALLOWED"
	DetailScenePinMismatch    = "CAPABILITY_SCENE_PIN_MISMATCH"
)

// Error 是能力声明拒绝形态。
type Error struct {
	Code   string
	Detail string
	Msg    string
}

func (e *Error) Error() string {
	return fmt.Sprintf("%s(%s): %s", e.Code, e.Detail, e.Msg)
}

func schema(detail, format string, args ...any) error {
	return &Error{Code: CodeSchemaIncompatible, Detail: detail, Msg: fmt.Sprintf(format, args...)}
}

// CostHint 是中性单位提示（§5.3：不绑定货币）。
type CostHint struct {
	Unit   string  `json:"unit"`
	PerUse float64 `json:"per_use"`
}

// Capability 是 `node.capabilities[]` 的一项（§5.3 逐字段）。
type Capability struct {
	ID          string   `json:"id"`
	Kind        string   `json:"kind"`
	InputTypes  []string `json:"input_types"`
	OutputTypes []string `json:"output_types"`
	SideEffect  string   `json:"side_effect"`
	CostHint    CostHint `json:"cost_hint"`
	Executor    string   `json:"executor"`
}

// Validate 校验单项声明形状。`kind` 只校验非空与与 id 中段一致，不做封闭枚举。
func Validate(c Capability) error {
	if strings.TrimSpace(c.ID) == "" || strings.TrimSpace(c.Kind) == "" {
		return schema(DetailDeclareMalformed, "id 或 kind 为空")
	}
	parts := strings.Split(c.ID, ".")
	if len(parts) < minIDParts {
		return schema(DetailIDFormat, "id %q 不是 <namespace>.<kind>.<name> 三段式", c.ID)
	}
	for _, p := range parts {
		if strings.TrimSpace(p) == "" {
			return schema(DetailIDFormat, "id %q 含空段", c.ID)
		}
	}
	// `<namespace>` 可多段（如 `hbs.dev`），`kind` 恒为倒数第二段，`name` 为末段。
	kindSeg := parts[len(parts)-2]
	if kindSeg != c.Kind {
		return schema(DetailKindMismatch, "id %q 的 kind 段 %q 与 kind %q 不一致",
			c.ID, kindSeg, c.Kind)
	}
	if err := checkTypes("input_types", c.InputTypes); err != nil {
		return err
	}
	if err := checkTypes("output_types", c.OutputTypes); err != nil {
		return err
	}
	switch c.SideEffect {
	case SideEffectReadOnly, SideEffectStateChange, SideEffectIrreversible:
	default:
		// 缺省或非法值一律拒：`side_effect` 决定是否必须经 Hub 审批（S13/D-104），
		// 静默按"低风险"处理等于绕开审批。
		return schema(DetailSideEffectInvalid, "side_effect %q 不在三值内", c.SideEffect)
	}
	if c.Executor != ExecutorNode {
		return schema(DetailExecutorNotNode, "executor %q 必须是 node（能力清单描述端侧执行手段）", c.Executor)
	}
	switch c.CostHint.Unit {
	case CostUnitToken, CostUnitCall, CostUnitByte, CostUnitMS:
	default:
		return schema(DetailCostHintInvalid, "cost_hint.unit %q 不在 token|call|byte|ms 内", c.CostHint.Unit)
	}
	if c.CostHint.PerUse < 0 {
		return schema(DetailCostHintInvalid, "cost_hint.per_use 不得为负：%v", c.CostHint.PerUse)
	}
	return nil
}

func checkTypes(field string, types []string) error {
	if len(types) == 0 {
		return schema(DetailTypesEmpty, "%s 不得为空（render plan 按 slot 类型做匹配）", field)
	}
	for _, t := range types {
		if strings.TrimSpace(t) == "" {
			return schema(DetailTypesEmpty, "%s 含空项", field)
		}
	}
	return nil
}

// ValidateAll 校验整份清单：逐项 + id 唯一。空清单合法（该端没有可执行能力）。
func ValidateAll(caps []Capability) error {
	seen := map[string]bool{}
	for _, c := range caps {
		if err := Validate(c); err != nil {
			return err
		}
		if seen[c.ID] {
			return schema(DetailDuplicateID, "id %q 重复声明", c.ID)
		}
		seen[c.ID] = true
	}
	return nil
}

// SceneAllow 是场景侧能声明的东西：允许哪些 kind、以及允许哪些能力配对。
// 场景包不持有能力清单本体（清单由 node 侧 L3 声明、`node_pub` 锚定，S12）。
type SceneAllow struct {
	Kinds  []string `json:"kinds"`
	PinIDs []string `json:"pin_ids"`
}

// CheckScene 核对"场景只声明允许 kind 与能力配对"：
// 清单里每个 kind 必须在允许集合内、每个 id 必须在 pin 集合内；场景没声明即整份清单不成立（fail-closed）。
func CheckScene(caps []Capability, allow SceneAllow) error {
	kinds := map[string]bool{}
	for _, k := range allow.Kinds {
		kinds[strings.TrimSpace(k)] = true
	}
	pins := map[string]bool{}
	for _, p := range allow.PinIDs {
		pins[strings.TrimSpace(p)] = true
	}
	for _, c := range caps {
		if !kinds[c.Kind] {
			return schema(DetailSceneKindNotAllowed, "kind %q 未被场景允许（允许集 %v）", c.Kind, allow.Kinds)
		}
		if !pins[c.ID] {
			return schema(DetailScenePinMismatch, "id %q 未被场景 pin 锁定", c.ID)
		}
	}
	return nil
}

// CheckSeparation 核对"能力清单与目录条目不混"（§5.3 最后一条）：
// 两者都进摘要，但同 id 出现在两侧即拒——能力是"谁来做"，目录是"数据长什么样"。
func CheckSeparation(caps []Capability, catalogIDs []string) error {
	cat := map[string]bool{}
	for _, id := range catalogIDs {
		cat[strings.TrimSpace(id)] = true
	}
	for _, c := range caps {
		if cat[c.ID] {
			return schema(DetailCatalogMixed, "id %q 同时出现在 node.capabilities[] 与 catalog_entries", c.ID)
		}
	}
	return nil
}

// Normalize 返回规范化副本：按 id 排序、类型列表去重且按字典序，供摘要与比对使用。
// 声明里的顺序不构成语义，规范化后同一清单恒得同一摘要。
func Normalize(caps []Capability) []Capability {
	out := make([]Capability, len(caps))
	for i, c := range caps {
		n := c
		n.InputTypes = sortedUnique(c.InputTypes)
		n.OutputTypes = sortedUnique(c.OutputTypes)
		out[i] = n
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out
}

func sortedUnique(in []string) []string {
	set := map[string]bool{}
	for _, s := range in {
		s = strings.TrimSpace(s)
		if s != "" {
			set[s] = true
		}
	}
	out := make([]string, 0, len(set))
	for s := range set {
		out = append(out, s)
	}
	sort.Strings(out)
	return out
}
