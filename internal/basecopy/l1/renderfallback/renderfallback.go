// Package renderfallback 实现 P11.3 动作③：能力缺失/漂移/`CAP_DENIED` 时的降级与
// `render/fallback` 事件（《权威方案》§5.7「降级」、§5.4 决策表）。
//
// 结论前置：**回退只能往"更依赖 Hub"的方向走，绝不能反向**。`hub_render → offload` 不是降级，
// 而是"等能力回来再下沉"的升级路径；把它写进 fallback 事件，会让审计看起来发生了降级、
// 实际却扩大了端侧执行面（C12/I4）。
//
// 四条判定：
//
//  1. **方向单向**：`from` 必须在 `to` 之前（按 `offload → hub_render → skip`），`to` 不得回指上游。
//  2. **原因闭集**：`capability_missing` / `capability_drift` / `cap_denied` /
//     `approval_unavailable` / `cap_frozen` 五种，未知原因一律拒（防止"随便写个理由"）。
//  3. **不携带授权面**：事件里出现 `effective_caps`/`granted_caps`/`caps` 类字段即
//     `CONFIG_FORBIDDEN`——漂移只重算 plan，不改授权（§5.7 末条）。
//  4. **可重算**：`Replan` 由事件推出该 slot 的新决策，供 `renderplan` 重算并落新的 `render/plan`。
//
// 边界：本包不写事件流、不改 plan；它只判"这次回退是否合法、如何记录"。
package renderfallback

import (
	"fmt"
	"strings"

	"github.com/jakylee/hornet-harness-plus/internal/basecopy/l1/renderplan"
)

// 结论码：沿用 §14.3 已登记码。
const (
	CodeConfigForbidden    = "CONFIG_FORBIDDEN"
	CodeSchemaIncompatible = "SCHEMA_INCOMPATIBLE"
	CodeCapabilityUnavail  = "CAPABILITY_UNAVAILABLE"
)

// 归类码（detail，不进 `hbs/8`）。
const (
	DetailDirectionInvalid = "RENDER_FALLBACK_DIRECTION_INVALID"
	DetailReasonUnknown    = "RENDER_FALLBACK_REASON_UNKNOWN"
	DetailSameState        = "RENDER_FALLBACK_SAME_STATE"
	DetailAuthzMutation    = "RENDER_FALLBACK_AUTHZ_MUTATION"
	DetailMalformed        = "RENDER_FALLBACK_MALFORMED"
)

// 六个原因（§5.7 与 §14.3 的失败语义；`media_busy` 由 T16/S29 补入）。
const (
	ReasonCapabilityMissing = "capability_missing"
	ReasonCapabilityDrift   = "capability_drift"
	ReasonCapDenied         = "cap_denied"
	ReasonApprovalHold      = "approval_unavailable"
	ReasonCapFrozen         = "cap_frozen"
	// ReasonMediaBusy 是"设备正在播媒体，这一轮不发声"（T16 的 M5 抢喇叭消解）。
	// 它是**占用**而不是能力问题：能力都在场，只是喇叭被占着，因此不能复用
	// `capability_drift`——那会让事后无法区分"设备不行"与"设备在忙"。
	ReasonMediaBusy = "media_busy"
)

// Reasons 是原因闭集。
var Reasons = []string{
	ReasonCapabilityMissing, ReasonCapabilityDrift, ReasonCapDenied,
	ReasonApprovalHold, ReasonCapFrozen, ReasonMediaBusy,
}

// Error 是回退判定的拒绝形态。
type Error struct {
	Code   string
	Detail string
	Msg    string
}

func (e *Error) Error() string { return fmt.Sprintf("%s(%s): %s", e.Code, e.Detail, e.Msg) }

func forbidden(detail, format string, args ...any) error {
	return &Error{Code: CodeConfigForbidden, Detail: detail, Msg: fmt.Sprintf(format, args...)}
}

func invalid(detail, format string, args ...any) error {
	return &Error{Code: CodeSchemaIncompatible, Detail: detail, Msg: fmt.Sprintf(format, args...)}
}

// Event 是 `render/fallback {turn_id, slot, from, to, reason, capability_id}`（§5.7）。
type Event struct {
	TurnID       string `json:"turn_id"`
	Slot         string `json:"slot"`
	From         string `json:"from"`
	To           string `json:"to"`
	Reason       string `json:"reason"`
	CapabilityID string `json:"capability_id"`
}

// Build 校验并产出回退事件。`capability_id` 为空仅允许 `capability_missing`：能力从未在场时
// 没有可指的 id；其余四种原因都必须指出是哪一项能力出了问题。
func Build(e Event) (Event, error) {
	if strings.TrimSpace(e.TurnID) == "" || strings.TrimSpace(e.Slot) == "" {
		return Event{}, invalid(DetailMalformed, "回退事件缺 turn_id/slot")
	}
	if _, ok := StepOf(e.From); !ok {
		return Event{}, invalid(DetailMalformed, "from %q 不在三值内", e.From)
	}
	if _, ok := StepOf(e.To); !ok {
		return Event{}, invalid(DetailMalformed, "to %q 不在三值内", e.To)
	}
	if e.From == e.To {
		return Event{}, invalid(DetailSameState, "from 与 to 相同（%q）：这不是回退", e.From)
	}
	fromIdx, _ := StepOf(e.From)
	toIdx, _ := StepOf(e.To)
	if toIdx < fromIdx {
		return Event{}, forbidden(DetailDirectionInvalid,
			"回退方向只能往后：%s → %s 是升级（扩大端侧执行面），不得记作 fallback", e.From, e.To)
	}
	if !inReasons(e.Reason) {
		return Event{}, forbidden(DetailReasonUnknown, "reason %q 不在闭集内", e.Reason)
	}
	if strings.TrimSpace(e.CapabilityID) == "" && e.Reason != ReasonCapabilityMissing {
		return Event{}, invalid(DetailMalformed, "reason %q 必须指出 capability_id", e.Reason)
	}
	return e, nil
}

// Frame 返回 §14.4 的事件形状。
func (e Event) Frame() map[string]any {
	return map[string]any{
		"turn_id": e.TurnID, "slot": e.Slot, "from": e.From, "to": e.To,
		"reason": e.Reason, "capability_id": e.CapabilityID,
	}
}

// Acceptance 校验"回退不携带授权面"：帧里出现授权字段即拒（漂移只重算 plan，§5.7）。
func Acceptance(m map[string]any) error {
	zones := []string{"caps", "effective", "granted", "authz", "scope", "role"}
	for k := range m {
		lk := strings.ToLower(k)
		for _, z := range zones {
			if strings.Contains(lk, z) {
				return forbidden(DetailAuthzMutation,
					"render/fallback 出现授权面字段 %q：回退不得改授权（C12/I4）", k)
			}
		}
	}
	return nil
}

// Replan 由回退事件推出该 slot 的新决策，供 `renderplan.Build` 重算整份 plan。
// `capability_id` 在 `skip` 下为空（skip 不指向任何能力）。
func Replan(e Event) renderplan.Decision {
	d := renderplan.Decision{Slot: e.Slot, Decision: e.To}
	if e.To == renderplan.DecisionSkip {
		d.FallbackReason = e.Reason
	} else {
		d.CapabilityID = e.CapabilityID
	}
	return d
}

// StepOf 返回决策在优先序中的位置（0/1/2）。
func StepOf(d string) (int, bool) {
	switch d {
	case renderplan.DecisionOffload:
		return 0, true
	case renderplan.DecisionHubRender:
		return 1, true
	case renderplan.DecisionSkip:
		return 2, true
	}
	return -1, false
}

func inReasons(r string) bool {
	for _, x := range Reasons {
		if x == r {
			return true
		}
	}
	return false
}
