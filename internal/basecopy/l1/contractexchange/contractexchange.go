// Package contractexchange 实现契约五步消息序列（open→offer→plan→ack→ready）的字段与顺序校验，
// 以及兼容裁决（《权威方案》§7.2、§7.4、§7.7，P2.1 动作②③）。
package contractexchange

import (
	"errors"
	"fmt"
)

// Policy 是 `contract/open.contract_policy` 取值。
type Policy string

const (
	// PolicyCompat 为默认策略：按 policy 取交集、缺 schema 的能力不可见。
	PolicyCompat Policy = "compat"
	// PolicyStrict 为严格策略：任何 push/pull/conflict/unknown 均断链。
	PolicyStrict Policy = "strict"
)

// Verdict 是兼容裁决结果（§7.4）。
type Verdict string

const (
	VerdictCompatible   Verdict = "compatible"
	VerdictIncompatible Verdict = "incompatible"
	VerdictStrictFail   Verdict = "strict_fail"
	VerdictUnknown      Verdict = "unknown"
)

// Step 是五步消息。
type Step string

const (
	StepOpen  Step = "contract/open"
	StepOffer Step = "contract/offer"
	StepPlan  Step = "contract/plan"
	StepAck   Step = "contract/ack"
	StepReady Step = "contract/ready"
)

// Order 是五步的固定顺序。
var Order = []Step{StepOpen, StepOffer, StepPlan, StepAck, StepReady}

var (
	// ErrBadStep 表示消息缺必填字段。
	ErrBadStep = errors.New("contractexchange: 消息缺必填字段")
	// ErrBadOrder 表示五步顺序被破坏。
	ErrBadOrder = errors.New("contractexchange: 五步顺序被破坏")
	// ErrSchemaIncompatible 对应 `SCHEMA_INCOMPATIBLE` 断链。
	ErrSchemaIncompatible = errors.New("contractexchange: SCHEMA_INCOMPATIBLE")
)

// required 是 §7.2 各步必填字段（字段名逐字取自定义处）。
var required = map[Step][]string{
	StepOpen:  {"session_id", "scene_ref", "contract_policy", "hub_catalog_digest", "hub_catalog_entries"},
	StepOffer: {"node_catalog_digest", "node_catalog_entries", "node_caps", "nonce"},
	StepPlan:  {"verdict", "push", "pull", "conflict", "unknown", "visible_caps", "degraded_reason"},
	StepAck:   {"accepted", "sig", "session_contract_root"},
	StepReady: {"session_contract_root", "visible_caps", "granted_caps_by_user", "effective_caps_map", "ttl", "next_reconcile_hint"},
}

// ValidateStep 校验某一步消息含全部必填字段。
func ValidateStep(step Step, msg map[string]any) error {
	fields, ok := required[step]
	if !ok {
		return fmt.Errorf("%w：未知步骤 %s", ErrBadStep, step)
	}
	for _, f := range fields {
		v, present := msg[f]
		if !present {
			// degraded_reason 允许显式 null，但键必须存在（§7.2 契约形态）
			return fmt.Errorf("%w：%s 缺 %s", ErrBadStep, step, f)
		}
		_ = v
	}
	return nil
}

// CheckSequence 校验五步严格按 Order 出现；返回第一个破坏顺序的位置。
func CheckSequence(steps []Step) error {
	if len(steps) != len(Order) {
		return fmt.Errorf("%w：步数 %d ≠ %d", ErrBadOrder, len(steps), len(Order))
	}
	for i, s := range steps {
		if s != Order[i] {
			return fmt.Errorf("%w：第 %d 步应为 %s，实际 %s", ErrBadOrder, i+1, Order[i], s)
		}
	}
	return nil
}

// Decide 按 §7.4 给出裁决。
//
// 规则优先级：strict 且存在任何 push/pull/conflict/unknown → `strict_fail`（断链）；
// 其次存在 conflict（破坏性变更）→ `incompatible`；再其次存在 unknown（非 strict）→ `unknown`
// （记录不阻断）；否则 `compatible`。
func Decide(policy Policy, push, pull, conflict, unknown []string) Verdict {
	hasPush, hasPull := len(push) > 0, len(pull) > 0
	hasConflict, hasUnknown := len(conflict) > 0, len(unknown) > 0
	if policy == PolicyStrict && (hasPush || hasPull || hasConflict || hasUnknown) {
		return VerdictStrictFail
	}
	if hasConflict {
		return VerdictIncompatible
	}
	if hasUnknown {
		return VerdictUnknown
	}
	return VerdictCompatible
}

// Apply 把裁决映射为状态机动作：返回 (是否进入 DEGRADED, 是否断链)。
func Apply(policy Policy, push, pull, conflict, unknown []string) (Verdict, bool, error) {
	v := Decide(policy, push, pull, conflict, unknown)
	switch v {
	case VerdictStrictFail:
		return v, false, ErrSchemaIncompatible
	case VerdictIncompatible:
		return v, true, nil
	default:
		return v, false, nil
	}
}
