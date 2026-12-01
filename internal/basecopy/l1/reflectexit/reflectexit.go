// Package reflectexit 实现 P10.3 的三态与四出口（《权威方案》§17.2「三态与四出口」）。
//
// 结论先摆明：**"有后果"是反思的验收条件，不是反思的副产品**。所以本包把"判定态"与
// "怎么落地"分成两步，并把每一步的门槛写成可判定的拒绝码：
//
//   - `accept` 无后果；`revise` 即时、工具面不变；`reground` 必须开新 step 且过
//     `tools/pre-execute`；`lesson` 写 `memory/write` 必须带 `derived_from` 与 `evidence_refs`；
//     `proposal` 只进离线管线，**不得触闭包**。
//   - 三态 → 出口的优先序固定（`reground` > `revise` > `lesson` > `proposal` > `accept`），
//     避免"同一次反思既想重查又想记教训"时出口不确定。
//   - `retract` 是"可反驳"的落地：新证据在更晚 `as_of_seq` 上复算后改判，旧 claim 自动置
//     `retracted`，新 claim 带 `supersedes`；改判而无变化即 `REFLECT_RETRACT_NO_CHANGE`。
package reflectexit

import (
	"errors"

	"github.com/jakylee/hornet-harness-plus/internal/basecopy/l1/reflectevents"
)

// 出口取值域（§17.2 表逐字）。
const (
	ExitAccept   = "accept"
	ExitRevise   = "revise"
	ExitReground = "reground"
	ExitLesson   = "lesson"
	ExitProposal = "proposal"
)

// 三态（与 `reflectionport` 同值，§17.2）。
const (
	StateAccept   = "accept"
	StateRevise   = "revise"
	StateReground = "reground"
)

// 出口落点的事件名（§13 事件表既有名）。
const (
	EventLesson   = "memory/write"
	EventProposal = "improvement/proposal"
)

// lesson 允许的 scope（可 forget 级联，§17.1）。
const (
	ScopeSession = "session"
	ScopeDurable = "durable"
)

// 结论码与失败归类（只沿用 §14.3 既有码）。
const (
	CodeBadRequest      = "PROTO_BAD_REQUEST"
	CodeConfigForbidden = "CONFIG_FORBIDDEN"
	CodeOverreach       = "REFLECT_OVERREACH"

	DetailExitMalformed      = "REFLECT_EXIT_MALFORMED"
	DetailReviseToolsChanged = "REFLECT_REVISE_TOOLS_CHANGED"
	DetailRegroundInsideStep = "REFLECT_REGROUND_INSIDE_STEP"
	DetailRegroundNoPreExec  = "REFLECT_REGROUND_NOT_PREEXECUTED"
	DetailLessonNoDerived    = "REFLECT_LESSON_NO_DERIVED"
	DetailLessonScope        = "REFLECT_LESSON_SCOPE_INVALID"
	DetailProposalToClosure  = "REFLECT_PROPOSAL_TOUCHES_CLOSURE"
	DetailRetractNoChange    = "REFLECT_RETRACT_NO_CHANGE"
	DetailRetractBadSeq      = "REFLECT_RETRACT_AS_OF_NOT_LATER"
)

// Error 是出口拒绝形态。
type Error struct {
	Code   string
	Detail string
	Msg    string
}

func (e *Error) Error() string {
	s := e.Code + ": " + e.Detail
	if e.Msg != "" {
		s += " " + e.Msg
	}
	return s
}

var (
	ErrExitMalformed      = &Error{Code: CodeBadRequest, Detail: DetailExitMalformed}
	ErrReviseToolsChanged = &Error{Code: CodeConfigForbidden, Detail: DetailReviseToolsChanged}
	ErrRegroundInsideStep = &Error{Code: CodeOverreach, Detail: DetailRegroundInsideStep}
	ErrRegroundNoPreExec  = &Error{Code: CodeOverreach, Detail: DetailRegroundNoPreExec}
	ErrLessonNoDerived    = &Error{Code: CodeBadRequest, Detail: DetailLessonNoDerived}
	ErrLessonScope        = &Error{Code: CodeBadRequest, Detail: DetailLessonScope}
	ErrProposalToClosure  = &Error{Code: CodeConfigForbidden, Detail: DetailProposalToClosure}
	ErrRetractNoChange    = &Error{Code: CodeBadRequest, Detail: DetailRetractNoChange}
	ErrRetractBadSeq      = &Error{Code: CodeBadRequest, Detail: DetailRetractBadSeq}
)

// Advice 是调用方对"下一步想干什么"的声明（三态之外的可选意图）。
type Advice struct {
	// WantLesson 表示有可迁移教训要回流（`memory/write`）。
	WantLesson bool
	// WantProposal 表示要提跨世代改进（`improvement/proposal`）。
	WantProposal bool
	// ClaimIDs 是引发本次出口的 claim 集合。
	ClaimIDs []string
	// LessonScope 是 lesson 的写入 scope（只允许 `session|durable`）。
	LessonScope string
	// Derived 是 lesson 的 `derived_from`（必须是 claim_id，非空）。
	Derived []string
	// Evidence 是 lesson 的 `evidence_refs`（非空）。
	Evidence []string
}

// Exit 是一个待校验/待执行的出口。
type Exit struct {
	Kind     string
	ClaimIDs []string
	// State 是来源三态（`accept|revise|reground`）。
	State string
	// NewStep 表示该出口是否开了新 step（`reground` 必须为 true）。
	NewStep bool
	// PreExecuted 表示是否已过 `tools/pre-execute`（`reground` 必须为 true）。
	PreExecuted bool
	// ToolsUnchanged 表示工具面是否未变（`revise` 必须为 true）。
	ToolsUnchanged bool
	// Offline 表示只进离线管线（`proposal` 必须为 true）。
	Offline bool
	// LessonScope / Derived / Evidence 是 lesson 出口的落笔字段。
	LessonScope string
	Derived     []string
	Evidence    []string
}

// Decide 按三态与意图定出口。优先序固定：reground > revise > lesson > proposal > accept。
func Decide(state string, a Advice) Exit {
	e := Exit{ClaimIDs: a.ClaimIDs, State: state, NewStep: false, PreExecuted: false,
		ToolsUnchanged: true, LessonScope: a.LessonScope, Derived: a.Derived, Evidence: a.Evidence}
	switch state {
	case StateReground:
		e.Kind = ExitReground
		return e
	case StateRevise:
		e.Kind = ExitRevise
		return e
	}
	if a.WantLesson {
		e.Kind = ExitLesson
		return e
	}
	if a.WantProposal {
		e.Kind = ExitProposal
		e.Offline = true
		return e
	}
	e.Kind = ExitAccept
	return e
}

// Validate 校验出口门槛。四出口各有"必须成立"的条件，缺一即拒。
func Validate(e Exit) error {
	switch e.Kind {
	case ExitAccept:
		return nil
	case ExitRevise:
		if !e.ToolsUnchanged {
			// `revise` 只在账本内改答复，不得顺手换工具面。
			return ErrReviseToolsChanged
		}
		return nil
	case ExitReground:
		if !e.NewStep {
			// step 内读世界即越界（I-REF）。
			return ErrRegroundInsideStep
		}
		if !e.PreExecuted {
			// 开新 step 也必须过 `tools/pre-execute`（有 side_effect 的回审批）。
			return ErrRegroundNoPreExec
		}
		return nil
	case ExitLesson:
		if len(e.Derived) == 0 || len(e.Evidence) == 0 {
			// lesson 必须可沿 `derived_from` 追回原始证据（归因链不断）。
			return ErrLessonNoDerived
		}
		switch e.LessonScope {
		case ScopeSession, ScopeDurable:
		default:
			// 只有可 forget 级联的 scope 才允许落 lesson。
			return ErrLessonScope
		}
		return nil
	case ExitProposal:
		if !e.Offline {
			// 提案只进离线管线，运行期闭包不得被它碰到。
			return ErrProposalToClosure
		}
		return nil
	}
	return ErrExitMalformed
}

// Retract 把"新证据改判"落成两条 claim 的关系：旧 claim 置 `retracted`，新 claim 带 `supersedes`。
//
// 要求：同一 `claim_id` 的旧/新两版、新 `as_of_seq` 严格更晚、`verdict` 确实变了。
func Retract(prev, next reflectevents.Claim) (reflectevents.Claim, error) {
	if prev.ClaimID == "" || prev.ClaimID != next.ClaimID {
		return reflectevents.Claim{}, ErrExitMalformed
	}
	if next.AsOfSeq <= prev.AsOfSeq {
		// 没有"更晚的账本位置"就没有新证据。
		return reflectevents.Claim{}, ErrRetractBadSeq
	}
	if next.Verdict == prev.Verdict {
		return reflectevents.Claim{}, ErrRetractNoChange
	}
	next.Supersedes = prev.ClaimID
	next.Status = reflectevents.StatusOpen
	return next, nil
}

// Retracted 返回旧 claim 的 retracted 版本（供调用方落账）。
func Retracted(prev reflectevents.Claim) reflectevents.Claim {
	p := prev
	p.Status = reflectevents.StatusRetracted
	return p
}

// Reachable 返回四出口（不含 `accept`），用于"四出口是否可达"的探测。
func Reachable() []string {
	return []string{ExitRevise, ExitReground, ExitLesson, ExitProposal}
}

// EventFor 返回出口的落点事件名（`accept`/`revise`/`reground` 无独立落点）。
func EventFor(kind string) string {
	switch kind {
	case ExitLesson:
		return EventLesson
	case ExitProposal:
		return EventProposal
	}
	return ""
}

// CodeOf / DetailOf 便于门禁分支判断。
func CodeOf(err error) string {
	var e *Error
	if errors.As(err, &e) {
		return e.Code
	}
	var re *reflectevents.Error
	if errors.As(err, &re) {
		return re.Code
	}
	return ""
}

func DetailOf(err error) string {
	var e *Error
	if errors.As(err, &e) {
		return e.Detail
	}
	var re *reflectevents.Error
	if errors.As(err, &re) {
		return re.Detail
	}
	return ""
}
