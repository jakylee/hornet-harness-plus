// Package reflectevents 实现 P10.2 的 `reflect/span` 与 `reflect/claim` 事件契约（《权威方案》§17.2、§13 事件表）。
//
// 结论先摆明：**反思的输入是账本，不是模型记忆**。这两个事件是反思唯一的落笔处，
// 因此本包只做一件事——把"落笔前必须成立的形态"钉死：
//
//   - `reflect/span` 圈定被对账的事件区间（`seq_range`）与判断所依据的账本位置（`as_of_seq`）；
//   - `reflect/claim` 必须指到具体 `seq/digest`（`target_refs` 与 `evidence_refs`），
//     且 `claim_type` 是**封闭枚举**的八条（§17.2 表）；
//   - claim 是**派生判断**：`status` 只有 `open|accepted|retracted`，`judge` 只有
//     `checker@v1|llm@v1`，`verdict` 只取 `hold|clear|inconclusive`。
//
// 三处补口径（记 R16，均不新增协议码）：① `verdict` 封闭枚举；② `derived` 布尔字段——
// 铁律 2「claim→claim 只允许深度 1 且必须标 `derived`」需要一个可判定的落点；
// ③ `judge` 取值域。除此之外不扩字段。
package reflectevents

import (
	"fmt"
	"regexp"
	"strings"
)

// 事件名（§13 事件表）。
const (
	EventSpan  = "reflect/span"
	EventClaim = "reflect/claim"
)

// span 取值域（§17.2）。
const (
	SpanPreStep = "pre_step"
	SpanStep    = "step"
	SpanTurn    = "turn"
)

// claim_type 封闭枚举（八条，§17.2 表逐字）。
const (
	TypeUnsupportedClaim = "unsupported_claim"
	TypeEvidenceConflict = "evidence_conflict"
	TypeScopeOverreach   = "scope_overreach"
	TypeStaleRecall      = "stale_recall"
	TypeRedundantCall    = "redundant_call"
	TypeBudgetDrain      = "budget_drain"
	TypeApprovalMisfit   = "approval_misfit"
	TypeRenderDegrade    = "render_degrade"
)

// verdict / severity / status / judge 取值域（R16 补口径）。
const (
	VerdictHold         = "hold"
	VerdictClear        = "clear"
	VerdictInconclusive = "inconclusive"

	SeverityLow    = "low"
	SeverityMedium = "medium"
	SeverityHigh   = "high"

	StatusOpen      = "open"
	StatusAccepted  = "accepted"
	StatusRetracted = "retracted"

	JudgeChecker = "checker@v1"
	JudgeLLM     = "llm@v1"
)

// 失败细节（只进审计/local 判定，不外发）。
const (
	DetailBadSpan     = "REFLECT_SPAN_MALFORMED"
	DetailBadSeqRange = "REFLECT_SEQ_RANGE_INVALID"
	DetailBadClaim    = "REFLECT_CLAIM_MALFORMED"
	DetailBadType     = "REFLECT_CLAIM_TYPE_INVALID"
	DetailBadVerdict  = "REFLECT_CLAIM_VERDICT_INVALID"
	DetailBadJudge    = "REFLECT_CLAIM_JUDGE_INVALID"
	DetailBadStatus   = "REFLECT_CLAIM_STATUS_INVALID"
	DetailNoEvidence  = "REFLECT_CLAIM_NO_EVIDENCE"
	DetailNoTarget    = "REFLECT_CLAIM_NO_TARGET"
)

// Error 是形态错误（对外按 §14.3 既有码 `PROTO_BAD_REQUEST`）。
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

// Span 是 `reflect/span` 的契约字段（§17.2 逐字）。
type Span struct {
	SpanID     string
	ParentTurn string
	Span       string
	SeqFrom    int
	SeqTo      int
	AsOfSeq    int
	ClosureID  string
	UserID     string
}

// Claim 是 `reflect/claim` 的契约字段（§17.2 + R16 的 `derived`）。
type Claim struct {
	ClaimID         string
	SpanID          string
	AsOfSeq         int
	ClaimType       string
	Verdict         string
	TargetRefs      []string
	EvidenceRefs    []string
	Severity        string
	SuggestedAction string
	Judge           string
	Supersedes      string
	Status          string
	// Derived 标记本条 claim 是否引用了他条 claim（铁律 2：深度 ≤1 且必须标 derived）。
	Derived bool
}

var (
	// refRe 是引用形态：`seq:<n>` 或 `sha256:<64 hex>`（正文不入账本，§9.5）。
	seqRefRe    = regexp.MustCompile(`^seq:[0-9]+$`)
	digestRefRe = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)
	claimRefRe  = regexp.MustCompile(`^claim:[A-Za-z0-9._@-]{1,64}$`)
	tokenRe     = regexp.MustCompile("^[A-Za-z0-9<>:/._@+=-]{1,96}$")
)

// Types 返回 claim_type 封闭枚举（顺序固定，与 §17.2 表一致）。
func Types() []string {
	return []string{TypeUnsupportedClaim, TypeEvidenceConflict, TypeScopeOverreach, TypeStaleRecall,
		TypeRedundantCall, TypeBudgetDrain, TypeApprovalMisfit, TypeRenderDegrade}
}

// ValidType 判断 claim_type 是否属取值域。
func ValidType(t string) bool {
	for _, x := range Types() {
		if x == t {
			return true
		}
	}
	return false
}

// ValidSpanKind 判断 span 是否属取值域。
func ValidSpanKind(s string) bool {
	return s == SpanPreStep || s == SpanStep || s == SpanTurn
}

// IsClaimRef 判断一个引用是否指向他条 claim（`claim:<id>`）。
func IsClaimRef(ref string) bool { return claimRefRe.MatchString(ref) }

// ValidateSpan 校验 span 形态：枚举、区间、as_of 落点、闭包与用户在场。
func ValidateSpan(s Span) error {
	if strings.TrimSpace(s.SpanID) == "" || strings.TrimSpace(s.ParentTurn) == "" {
		return &Error{Code: "PROTO_BAD_REQUEST", Detail: DetailBadSpan, Msg: "缺 span_id/parent_turn"}
	}
	if !ValidSpanKind(s.Span) {
		return &Error{Code: "PROTO_BAD_REQUEST", Detail: DetailBadSpan, Msg: s.Span}
	}
	if s.SeqFrom <= 0 || s.SeqTo < s.SeqFrom {
		return &Error{Code: "PROTO_BAD_REQUEST", Detail: DetailBadSeqRange,
			Msg: fmt.Sprintf("[%d,%d]", s.SeqFrom, s.SeqTo)}
	}
	if s.AsOfSeq < s.SeqFrom || s.AsOfSeq > s.SeqTo {
		// as_of_seq 是"判断所依据的账本位置"，必须落在被对账区间内。
		return &Error{Code: "PROTO_BAD_REQUEST", Detail: DetailBadSeqRange,
			Msg: fmt.Sprintf("as_of_seq=%d 越出 [%d,%d]", s.AsOfSeq, s.SeqFrom, s.SeqTo)}
	}
	if strings.TrimSpace(s.ClosureID) == "" {
		return &Error{Code: "PROTO_BAD_REQUEST", Detail: DetailBadSpan, Msg: "缺 closure_id"}
	}
	if strings.TrimSpace(s.UserID) == "" {
		return &Error{Code: "PROTO_BAD_REQUEST", Detail: DetailBadSpan, Msg: "缺 user_id"}
	}
	if !tokenRe.MatchString(s.ClosureID) {
		return &Error{Code: "PROTO_BAD_REQUEST", Detail: DetailBadSpan, Msg: "closure_id 形态非法"}
	}
	return nil
}

// ValidateClaim 校验 claim 形态：八条枚举、verdict/severity/status/judge 取值域、
// `target_refs` 与 `evidence_refs` 非空且每条是 `seq:`/`sha256:`/`claim:` 之一。
//
// 注意：铁律 1（evidence 非空）在这里就拒，而不是留到写入；铁律 2 的深度检查在 `claimguard`。
func ValidateClaim(c Claim) error {
	if strings.TrimSpace(c.ClaimID) == "" || strings.TrimSpace(c.SpanID) == "" {
		return &Error{Code: "PROTO_BAD_REQUEST", Detail: DetailBadClaim, Msg: "缺 claim_id/span_id"}
	}
	if !ValidType(c.ClaimType) {
		return &Error{Code: "PROTO_BAD_REQUEST", Detail: DetailBadType, Msg: c.ClaimType}
	}
	switch c.Verdict {
	case VerdictHold, VerdictClear, VerdictInconclusive:
	default:
		return &Error{Code: "PROTO_BAD_REQUEST", Detail: DetailBadVerdict, Msg: c.Verdict}
	}
	switch c.Judge {
	case JudgeChecker, JudgeLLM:
	default:
		return &Error{Code: "PROTO_BAD_REQUEST", Detail: DetailBadJudge, Msg: c.Judge}
	}
	switch c.Severity {
	case SeverityLow, SeverityMedium, SeverityHigh:
	default:
		return &Error{Code: "PROTO_BAD_REQUEST", Detail: DetailBadClaim, Msg: "severity " + c.Severity}
	}
	switch c.Status {
	case StatusOpen, StatusAccepted, StatusRetracted:
	default:
		return &Error{Code: "PROTO_BAD_REQUEST", Detail: DetailBadStatus, Msg: c.Status}
	}
	if len(c.TargetRefs) == 0 {
		return &Error{Code: "PROTO_BAD_REQUEST", Detail: DetailNoTarget}
	}
	if len(c.EvidenceRefs) == 0 {
		// 铁律 1：没有证据就没有 claim（I-REF）。
		return &Error{Code: "PROTO_BAD_REQUEST", Detail: DetailNoEvidence}
	}
	for _, r := range append(append([]string{}, c.TargetRefs...), c.EvidenceRefs...) {
		if !validRef(r) {
			return &Error{Code: "PROTO_BAD_REQUEST", Detail: DetailBadClaim, Msg: "非法引用 " + r}
		}
	}
	if c.AsOfSeq <= 0 {
		return &Error{Code: "PROTO_BAD_REQUEST", Detail: DetailBadClaim, Msg: "缺 as_of_seq"}
	}
	return nil
}

// ValidatePair 校验 claim 与其 span 的一致性：claim 的 `span_id` 必须就是该 span、
// `as_of_seq` 不得超出 span 区间。
func ValidatePair(s Span, c Claim) error {
	if err := ValidateSpan(s); err != nil {
		return err
	}
	if err := ValidateClaim(c); err != nil {
		return err
	}
	if c.SpanID != s.SpanID {
		return &Error{Code: "PROTO_BAD_REQUEST", Detail: DetailBadClaim, Msg: "claim 的 span_id 与 span 不一致"}
	}
	if c.AsOfSeq < s.SeqFrom || c.AsOfSeq > s.SeqTo {
		return &Error{Code: "PROTO_BAD_REQUEST", Detail: DetailBadSeqRange,
			Msg: fmt.Sprintf("claim as_of_seq=%d 越出 [%d,%d]", c.AsOfSeq, s.SeqFrom, s.SeqTo)}
	}
	return nil
}

func validRef(r string) bool {
	return seqRefRe.MatchString(r) || digestRefRe.MatchString(r) || claimRefRe.MatchString(r)
}
