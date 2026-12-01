// Package budgetpre 实现 P7.2 预置的预算侧契约判定（**形状与裁决语义**，不含累计账本与
// 审批接线；累计账本、超限复用审批、`cost/meter` 落盘接线随 P8）。
//
// 口径（《权威方案》§11.1–§11.3、C17、I6）：
//   - `cost/meter` 事件字段齐备才合法；`source`/`unit`/`executor` 是枚举，未知取值即拒；
//   - 三级裁决：`soft_limit → soft_warn`（不阻断）、`hard_limit → hard_stop`（阻断新动作，
//     `BUDGET_HARD_STOP`）、`degrade_at → degrade`（部分），严格者优先；
//   - 声明任何 `cost/meter` source 时 `budget` 必须同时声明 `unit` 与 `per`（§11.4/I1，
//     缺一即构建失败）；**无 source 时 `budget` 可为 `null`**（§11.4 表第 3 行，D-086），
//     基座不凭空造一个计量口径。判定细则在 `budgetrequired`，本包只提供一处规则。
//
// 本包不绑定货币、不预置数值、不做定价（C17 边界）。
package budgetpre

import (
	"strings"
)

// 计量事件枚举（§11.2 表）。
const (
	SourceLLM        = "llm"
	SourceTool       = "tool"
	SourceMemory     = "memory"
	SourceReflection = "reflection"

	UnitToken = "token"
	UnitCall  = "call"
	UnitByte  = "byte"
	UnitMS    = "ms"

	ExecutorHub  = "hub"
	ExecutorNode = "node"

	ShadowBasisIfHubRender = "if_hub_render"
)

// 三级裁决结论（§11.3 表）：除 `soft_warn` 外都带阻断语义。
const (
	TierNone     = ""
	TierSoftWarn = "soft_warn"
	TierHardStop = "hard_stop"
	TierDegrade  = "degrade"
)

// 预算周期（`per` 取值域，§11.4）：累计窗口由它决定，账本据此取 scope。
// 取值域只在本处定义一次，`quota` 的账本与 P8.3 的槽位校验都引用这里。
const (
	PerTurn    = "turn"
	PerSession = "session"
	PerUser    = "user"
	PerScene   = "scene"
)

// 结论码：`BUDGET_HARD_STOP` 为 §14.3 既有协议码；形态错误用 `CONFIG_INVALID`；
// 放宽/封印后改写等基座守护禁止用 `CONFIG_FORBIDDEN`（§9.4、§11.4）。
const (
	CodeOK              = "OK"
	CodeBudgetHardStop  = "BUDGET_HARD_STOP"
	CodeConfigInvalid   = "CONFIG_INVALID"
	CodeConfigForbidden = "CONFIG_FORBIDDEN"
)

// Error 是判定失败：`Code` 可外发（仅 `BUDGET_HARD_STOP` 与 `CONFIG_INVALID`），`Detail` 只进审计。
type Error struct {
	Code   string
	Detail string
	Msg    string
}

func (e *Error) Error() string {
	s := e.Code
	if e.Detail != "" {
		s += ": " + e.Detail
	}
	if e.Msg != "" {
		s += " " + e.Msg
	}
	return s
}

// ShadowAmount 是影子成本的金额类型：**故意不同于** `Meter.Amount` 的 `float64`
// （D-087，修 R4）。
//
// 理由：影子成本只用于效率验收，永不计费。若它与实际用量同为 `float64`，
// "把 `Shadow.Amount` 顺手塞进账本"在类型上完全合法，只能靠注释约束。
// 独立命名类型后，任何要把它当用量使用的代码都必须写一次显式转换
// `float64(s.Amount)`——这一步可被评审看见、可被源码扫描拦住；
// `Ledger.Add(costmeter.Event)` 只接受 `Meter.Amount`，影子金额没有隐式通路。
type ShadowAmount float64

// ShadowCost 是 `cost/meter.shadow_cost` 的估算口径（§11.2）。
type ShadowCost struct {
	Unit   string
	Amount ShadowAmount
	// Executor 恒为 `hub`，Basis 恒为 `if_hub_render`（别的组合不是估算，是第二事实）。
	Executor string
	Basis    string
}

// Meter 是一条 `cost/meter` 事件（字段名与 §11.2 契约一一对应）。
type Meter struct {
	TurnID     string
	UserID     string
	Source     string
	Unit       string
	Amount     float64
	SceneRef   string
	SessionID  string
	TS         int64
	Digest     string
	DurationMS *int64
	Executor   string
	Shadow     *ShadowCost
}

// 判定细节（只进审计）。
const (
	DetailMissingField   = "METER_MISSING_FIELD"
	DetailBadSource      = "METER_BAD_SOURCE"
	DetailBadUnit        = "METER_BAD_UNIT"
	DetailBadExecutor    = "METER_BAD_EXECUTOR"
	DetailNegativeAmount = "METER_NEGATIVE_AMOUNT"
	DetailShadowBadUnit  = "SHADOW_BAD_UNIT"
	DetailShadowBadOwner = "SHADOW_BAD_EXECUTOR"
	DetailShadowBadBasis = "SHADOW_BAD_BASIS"
	DetailShadowNoAmount = "SHADOW_BAD_AMOUNT"
	DetailBudgetUnitPer  = "BUDGET_UNIT_OR_PER_MISSING"
	DetailBadPer         = "BUDGET_BAD_PER"
	DetailShadowPolicy   = "SHADOW_BAD_POLICY"
)

// ValidateMeter 校验一条计量事件是否合法。
//
// 强约束：`turn_id`/`user_id` 必填（归因是硬要求）、`scene_ref`/`session_id` 必填（可回溯）、
// `digest` 必填（进审计链）、`amount ≥ 0`、三个枚举取值必须在域内。
func ValidateMeter(m Meter) error {
	if strings.TrimSpace(m.TurnID) == "" || strings.TrimSpace(m.UserID) == "" ||
		strings.TrimSpace(m.SceneRef) == "" || strings.TrimSpace(m.SessionID) == "" ||
		strings.TrimSpace(m.Digest) == "" {
		return &Error{Code: CodeConfigInvalid, Detail: DetailMissingField}
	}
	if !validSource(m.Source) {
		return &Error{Code: CodeConfigInvalid, Detail: DetailBadSource, Msg: m.Source}
	}
	if !validUnit(m.Unit) {
		return &Error{Code: CodeConfigInvalid, Detail: DetailBadUnit, Msg: m.Unit}
	}
	if !validExecutor(m.Executor) {
		return &Error{Code: CodeConfigInvalid, Detail: DetailBadExecutor, Msg: m.Executor}
	}
	if m.Amount < 0 {
		return &Error{Code: CodeConfigInvalid, Detail: DetailNegativeAmount}
	}
	if m.DurationMS != nil && *m.DurationMS < 0 {
		return &Error{Code: CodeConfigInvalid, Detail: "METER_NEGATIVE_DURATION"}
	}
	if m.Shadow != nil {
		if err := ValidateShadow(m.Shadow); err != nil {
			return err
		}
	}
	return nil
}

// ValidateShadow 校验 `cost/meter.shadow_cost` 的字段形态（§11.2）。
//
// 抽出为独立函数是让 `shadowcost` 采样门复用同一份形状规则——"不绑定货币"的取值域
// 只有 `validUnit` 一处定义，影子成本不得另写一份枚举（C17）。本函数只判形状，
// 不判该不该算、也不把金额交给任何计费/账本通路。
func ValidateShadow(s *ShadowCost) error {
	if s == nil {
		return nil
	}
	if s.Executor != ExecutorHub {
		return &Error{Code: CodeConfigInvalid, Detail: DetailShadowBadOwner}
	}
	if s.Basis != ShadowBasisIfHubRender {
		return &Error{Code: CodeConfigInvalid, Detail: DetailShadowBadBasis}
	}
	if !validUnit(s.Unit) {
		return &Error{Code: CodeConfigInvalid, Detail: DetailShadowBadUnit}
	}
	if s.Amount < 0 {
		return &Error{Code: CodeConfigInvalid, Detail: DetailShadowNoAmount}
	}
	return nil
}

// Limits 是三级裁决的槽位：三档都可为 `nil`（`nil` 视为"不施加"，与"显式声明"可区分）。
type Limits struct {
	Soft      *float64
	Hard      *float64
	DegradeAt *float64
}

// Verdict 是一次配额裁决：`Blocked` 为真时不得发起新 `llm/tool/memory/reflection` 调用。
type Verdict struct {
	Tier    string
	Blocked bool
	Code    string
	Detail  string
}

// Decide 计算本次调用的三级裁决（严格者优先：`hard_stop` > `degrade` > `soft_warn`）。
//
// `used` 与 `delta` 用同一 `unit`（`unit` 的换算属插件/计量侧，不在基座）；任一槽位为 `nil`
// 即该级不生效，不得用内部默认值替代"未声明"。
func Decide(used, delta float64, l Limits) Verdict {
	total := used + delta
	if l.Hard != nil && total > *l.Hard {
		return Verdict{Tier: TierHardStop, Blocked: true, Code: CodeBudgetHardStop, Detail: "HARD_LIMIT_EXCEEDED"}
	}
	if l.DegradeAt != nil && total >= *l.DegradeAt {
		return Verdict{Tier: TierDegrade, Code: CodeOK, Detail: "DEGRADE_AT_REACHED"}
	}
	if l.Soft != nil && total > *l.Soft {
		return Verdict{Tier: TierSoftWarn, Code: CodeOK, Detail: "SOFT_LIMIT_EXCEEDED"}
	}
	return Verdict{Tier: TierNone, Code: CodeOK}
}

// Declaration 是场景包 `settings.budget` 的声明。
type Declaration struct {
	Sources []string
	Unit    string
	Per     string
}

// ValidateDeclaration 校验预算声明与计量源的配套关系（§11.4 表、I1）。
//
// 规则：声明了任何 `cost/meter` source，就必须同时给出 `unit` 与 `per`；不是中性单位或
// 未声明周期都算构建期失败（基座不替场景补默认）。**空 source 不再算失败**（D-086）：
// §11.4 明定"无任何计量 source 时 `budget` 可为 `null`"，旧口径把"没声明 source"判成
// 错误，等于强制每个场景都记账，与`null` 预算零额外开销的出口条件冲突。
func ValidateDeclaration(d Declaration) error {
	for _, s := range d.Sources {
		if !validSource(s) {
			return &Error{Code: CodeConfigInvalid, Detail: DetailBadSource, Msg: s}
		}
	}
	if !validUnit(d.Unit) || strings.TrimSpace(d.Per) == "" {
		return &Error{Code: CodeConfigInvalid, Detail: DetailBudgetUnitPer}
	}
	if !ValidPer(d.Per) {
		return &Error{Code: CodeConfigInvalid, Detail: DetailBadPer, Msg: d.Per}
	}
	return nil
}

// ValidUnit 判定单位是否在中性单位域内（`token|call|byte|ms`）。
//
// 导出是为了让账本/槽位校验复用同一份取值域——枚举定义只在此处一份，
// 别的包不得再写一遍 switch（重复即第二定义处）。
func ValidUnit(u string) bool { return validUnit(u) }

// ValidPer 判定预算周期是否在域内（`turn|session|user|scene`）。
func ValidPer(p string) bool {
	switch p {
	case PerTurn, PerSession, PerUser, PerScene:
		return true
	}
	return false
}

func validSource(s string) bool {
	switch s {
	case SourceLLM, SourceTool, SourceMemory, SourceReflection:
		return true
	}
	return false
}

func validUnit(u string) bool {
	switch u {
	case UnitToken, UnitCall, UnitByte, UnitMS:
		return true
	}
	return false
}

func validExecutor(e string) bool {
	switch e {
	case ExecutorHub, ExecutorNode:
		return true
	}
	return false
}
