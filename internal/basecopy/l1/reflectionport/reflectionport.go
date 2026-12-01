// Package reflectionport 实现 P10.2 的 `reflection` 端口（《权威方案》§15.2、§17.2「端口与边界」）。
//
// 结论先摆明：**`check` 免费，`judge` 收费，`reground` 要开新 step**。这三件事必须在端口层分开，
// 否则"反思"就会变成"在 step 内偷偷调模型、偷偷调工具"的隐身放大器。
//
//   - `Check(span, claims)`：确定性对账。逐条 claim 用 `claimpredicates` 复算，核对声称的
//     `verdict`（不一致即 `REFLECT_VERDICT_MISMATCH`），落 `reflect/span` 与 `reflect/claim` 事件；
//     **不产生任何模型计量**、不受 `max_steps` 约束、可重放同判。
//   - `Judge(span, callback)`：语义反思。受 `perf.reflection_judge_max_per_turn` 限频（超限即
//     `BUDGET_HARD_STOP`），每次调用记一条 `cost/meter{source:reflection}`；**不发起外部工具调用**。
//   - `Reground(span)`：要读世界必须开新 step；在 `span=step` 内请求即 `REFLECT_OVERREACH`（I-REF）。
//   - `Outcome(claims)`：三态 `accept|revise|reground`；`revise` 受 `max_reflection_rounds` 限一次为限。
//
// 端口只落事件与计量，不做业务判断；判官实现（`llm@v1`）与策略属 L3（§17.1）。
package reflectionport

import (
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/jakylee/hornet-harness-plus/internal/basecopy/l1/audit"
	"github.com/jakylee/hornet-harness-plus/internal/basecopy/l1/claimguard"
	"github.com/jakylee/hornet-harness-plus/internal/basecopy/l1/claimpredicates"
	"github.com/jakylee/hornet-harness-plus/internal/basecopy/l1/reflectevents"
)

// 计量事件名与来源（§13.5、§11）。
const (
	EventMeter    = "cost/meter"
	SourceReflect = "reflection"
)

// 三态（§17.2）。
const (
	StateAccept   = "accept"
	StateRevise   = "revise"
	StateReground = "reground"
)

// 结论码：只沿用 §14.3 既有码。
const (
	CodeOK               = "OK"
	CodeBadRequest       = "PROTO_BAD_REQUEST"
	CodeOverreach        = "REFLECT_OVERREACH"
	CodeJudgeRateLimited = "BUDGET_HARD_STOP"
	CodeAuditDegraded    = "AUDIT_DEGRADED"
)

// 失败细节（只进审计与本地判定）。
const (
	DetailVerdictMismatch = "REFLECT_VERDICT_MISMATCH"
	DetailJudgeLimited    = "REFLECT_JUDGE_RATE_LIMITED"
	DetailRoundsExceeded  = "REFLECT_ROUNDS_EXCEEDED"
	DetailRegroundInStep  = "REFLECT_REGROUND_INSIDE_STEP"
	DetailAuditFailed     = "REFLECT_AUDIT_FAILED"
	DetailNoLink          = "AUDIT_LINK_MISSING"
)

// Error 是端口拒绝形态。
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
	ErrNoLink         = &Error{Code: "CONFIG_INVALID", Detail: DetailNoLink}
	ErrAuditDegraded  = &Error{Code: CodeAuditDegraded, Detail: DetailAuditFailed}
	ErrOverreach      = &Error{Code: CodeOverreach, Detail: DetailRegroundInStep}
	ErrRoundsExceeded = &Error{Code: CodeOverreach, Detail: DetailRoundsExceeded}
)

// Link 是审计链端口：写失败即拒绝（不 fail-open）。
type Link interface {
	Record(audit.Record) error
}

// JudgeFunc 是判官回调（语义反思）。入参是 span 与账本快照，返回备注与建议。
// 判官实现属 L3；本包只负责限频、计量与事件。
type JudgeFunc func(sp reflectevents.Span, l claimpredicates.Ledger) (note string, err error)

// Limits 是场景声明的上限（来自 `perf` 与 `settings.loop`）。
type Limits struct {
	// JudgeMaxPerTurn 对应 `perf.reflection_judge_max_per_turn`（0 表示未声明 → 一律拒 judge）。
	JudgeMaxPerTurn int
	// MaxReflectionRounds 对应 `settings.loop.max_reflection_rounds`（0 视为 1）。
	MaxReflectionRounds int
}

// Report 是一次 `check` 的结果。
type Report struct {
	SpanID    string
	Claims    int
	Holds     int
	Types     []string
	AuditHead string
}

// Outcome 是三态判定。
type Outcome struct {
	State string
	// Reason 取触发该态的 claim_id 或空（accept）。
	Reason string
}

// Port 是 `reflection` 端口的基座形态。零值不可用，用 New 构造。
type Port struct {
	mu      sync.Mutex
	link    Link
	limits  Limits
	now     func() time.Time
	records []audit.Record
	judged  map[string]int // turn/span_id → 已用 judge 次数
	revised map[string]int // turn/span_id → 已用 revise 次数
}

// New 构造端口。缺审计链即配置非法（fail-closed）。
func New(link Link, limits Limits, now func() time.Time) (*Port, error) {
	if link == nil {
		return nil, ErrNoLink
	}
	if now == nil {
		now = time.Now
	}
	return &Port{link: link, limits: limits, now: now,
		judged: map[string]int{}, revised: map[string]int{}}, nil
}

// Records 返回已写入的审计记录（供门禁核对）。
func (p *Port) Records() []audit.Record {
	p.mu.Lock()
	defer p.mu.Unlock()
	out := make([]audit.Record, len(p.records))
	copy(out, p.records)
	return out
}

// Check 做一次机械对账：逐条复算谓词、核对声称 verdict、落 `reflect/span` 与 `reflect/claim`。
//
// 判定顺序即契约：span 形态 → claim 与 span 配对 → 谓词复算 → verdict 一致 → 落链。
// 任一步不过都不落任何 claim 事件（span 事件也只在全部通过后才落，避免半截账本）。
func (p *Port) Check(sp reflectevents.Span, claims []reflectevents.Claim, l claimpredicates.Ledger,
	threshold float64) (Report, error) {
	if err := reflectevents.ValidateSpan(sp); err != nil {
		return Report{}, err
	}
	for _, c := range claims {
		if err := reflectevents.ValidatePair(sp, c); err != nil {
			return Report{}, err
		}
	}
	rep := Report{SpanID: sp.SpanID, Claims: len(claims)}
	for _, c := range claims {
		res, err := claimpredicates.Evaluate(c.ClaimType,
			claimpredicates.Params{TargetRefs: c.TargetRefs, Threshold: threshold},
			claimpredicates.Span{SpanID: sp.SpanID, SeqFrom: sp.SeqFrom, SeqTo: sp.SeqTo}, l)
		if err != nil {
			return Report{}, err
		}
		if err := claimguard.CheckVerdict(c, res.Holds); err != nil {
			p.audit(sp, reflectevents.EventClaim, map[string]any{
				"claim_id": c.ClaimID, "claim_type": c.ClaimType, "verdict": c.Verdict,
				"holds": res.Holds, "code": CodeBadRequest, "detail": DetailVerdictMismatch,
			})
			return Report{}, &Error{Code: CodeBadRequest, Detail: DetailVerdictMismatch,
				Msg: c.ClaimID}
		}
		if res.Holds {
			rep.Holds++
			rep.Types = append(rep.Types, c.ClaimType)
		}
	}
	head, err := p.auditOut(sp, reflectevents.EventSpan, map[string]any{
		"span_id": sp.SpanID, "parent_turn": sp.ParentTurn, "span": sp.Span,
		"seq_from": sp.SeqFrom, "seq_to": sp.SeqTo, "as_of_seq": sp.AsOfSeq,
		"claims": len(claims), "holds": rep.Holds,
	})
	if err != nil {
		return Report{}, err
	}
	for _, c := range claims {
		if _, err := p.auditOut(sp, reflectevents.EventClaim, map[string]any{
			"claim_id": c.ClaimID, "span_id": c.SpanID, "claim_type": c.ClaimType,
			"verdict": c.Verdict, "status": c.Status, "as_of_seq": c.AsOfSeq,
			"target_refs": len(c.TargetRefs), "evidence_refs": len(c.EvidenceRefs),
		}); err != nil {
			return Report{}, err
		}
	}
	rep.AuditHead = head
	return rep, nil
}

// Judge 做一次语义反思：受 `perf.reflection_judge_max_per_turn` 限频，每次记 `cost/meter`。
//
// 未声明上限（0）时一律拒——"没声明上限"不等于"无限次"。
// 超限与缺判官都用 `BUDGET_HARD_STOP`（§11 hard_stop 语义：拒绝新的 reflection 调用）。
func (p *Port) Judge(sp reflectevents.Span, fn JudgeFunc, l claimpredicates.Ledger) (string, error) {
	if err := reflectevents.ValidateSpan(sp); err != nil {
		return "", err
	}
	if p.limits.JudgeMaxPerTurn <= 0 {
		p.audit(sp, EventMeter, map[string]any{"source": SourceReflect, "units": 0,
			"code": CodeJudgeRateLimited, "detail": DetailJudgeLimited, "declared": false})
		return "", &Error{Code: CodeJudgeRateLimited, Detail: DetailJudgeLimited,
			Msg: "未声明 perf.reflection_judge_max_per_turn"}
	}
	p.mu.Lock()
	used := p.judged[sp.SpanID]
	if used >= p.limits.JudgeMaxPerTurn {
		p.mu.Unlock()
		p.audit(sp, EventMeter, map[string]any{"source": SourceReflect, "units": 0,
			"code": CodeJudgeRateLimited, "detail": DetailJudgeLimited, "used": used})
		return "", &Error{Code: CodeJudgeRateLimited, Detail: DetailJudgeLimited,
			Msg: fmt.Sprintf("%d/%d", used, p.limits.JudgeMaxPerTurn)}
	}
	p.judged[sp.SpanID] = used + 1
	p.mu.Unlock()
	if fn == nil {
		// 没有判官实现：等价于"判不了"，但仍计一次（避免用缺实现绕过限频）。
		if _, err := p.auditOut(sp, EventMeter, map[string]any{"source": SourceReflect,
			"units": 1, "detail": "JUDGE_ABSENT"}); err != nil {
			return "", err
		}
		return "", nil
	}
	note, err := fn(sp, l)
	if err != nil {
		// 判官失败也计一次：失败不退款，防止用报错刷限额。
		p.audit(sp, EventMeter, map[string]any{"source": SourceReflect, "units": 1, "failed": true})
		return "", err
	}
	if _, aerr := p.auditOut(sp, EventMeter, map[string]any{"source": SourceReflect, "units": 1}); aerr != nil {
		return "", aerr
	}
	return note, nil
}

// Reground 请求"读世界"：必须开新 step。`span=step` 内请求一律 `REFLECT_OVERREACH`。
func (p *Port) Reground(sp reflectevents.Span) error {
	if err := reflectevents.ValidateSpan(sp); err != nil {
		return err
	}
	if sp.Span == reflectevents.SpanStep {
		p.audit(sp, reflectevents.EventClaim, map[string]any{
			"span_id": sp.SpanID, "code": CodeOverreach, "detail": DetailRegroundInStep,
		})
		return ErrOverreach
	}
	return nil
}

// Outcome 由 claim 集合判三态：无 claim 或全 `clear` → `accept`；出现 `hold` 且建议 `reground`
// → `reground`；其余 `hold` → `revise`（一次为限，超限即 `REFLECT_ROUNDS_EXCEEDED`）。
func (p *Port) Outcome(sp reflectevents.Span, claims []reflectevents.Claim) (Outcome, error) {
	rounds := p.limits.MaxReflectionRounds
	if rounds <= 0 {
		rounds = 1
	}
	state := StateAccept
	var reason string
	for _, c := range claims {
		if c.Verdict != reflectevents.VerdictHold {
			continue
		}
		if c.SuggestedAction == StateReground {
			state = StateReground
			reason = c.ClaimID
			break
		}
		if state != StateReground {
			state = StateRevise
			reason = c.ClaimID
		}
	}
	if state == StateRevise {
		p.mu.Lock()
		used := p.revised[sp.SpanID]
		if used >= rounds {
			p.mu.Unlock()
			return Outcome{State: state, Reason: reason}, ErrRoundsExceeded
		}
		p.revised[sp.SpanID] = used + 1
		p.mu.Unlock()
	}
	return Outcome{State: state, Reason: reason}, nil
}

func (p *Port) audit(sp reflectevents.Span, typ string, payload map[string]any) string {
	head, _ := p.auditOut(sp, typ, payload)
	return head
}

func (p *Port) auditOut(sp reflectevents.Span, typ string, payload map[string]any) (string, error) {
	if _, ok := payload["span_id"]; !ok {
		payload["span_id"] = sp.SpanID
	}
	d, err := audit.PayloadDigest(payload)
	if err != nil {
		return "", fmt.Errorf("%w: %v", ErrAuditDegraded, err)
	}
	rec := audit.Record{Type: typ, Actor: "hub", Session: sp.ParentTurn,
		Ts: p.now().Unix(), PayloadDigest: d, SceneRef: sp.ClosureID, UserID: sp.UserID}
	p.mu.Lock()
	defer p.mu.Unlock()
	if err := p.link.Record(rec); err != nil {
		return "", fmt.Errorf("%w: %v", ErrAuditDegraded, err)
	}
	p.records = append(p.records, rec)
	return d, nil
}

// CodeOf 取错误结论码（便于门禁分支）。
func CodeOf(err error) string {
	var e *Error
	if errors.As(err, &e) {
		return e.Code
	}
	var cg *claimguard.Error
	if errors.As(err, &cg) {
		return cg.Code
	}
	var re *reflectevents.Error
	if errors.As(err, &re) {
		return re.Code
	}
	return ""
}

// DetailOf 取错误归类。
func DetailOf(err error) string {
	var e *Error
	if errors.As(err, &e) {
		return e.Detail
	}
	var cg *claimguard.Error
	if errors.As(err, &cg) {
		return cg.Detail
	}
	var re *reflectevents.Error
	if errors.As(err, &re) {
		return re.Detail
	}
	return ""
}
