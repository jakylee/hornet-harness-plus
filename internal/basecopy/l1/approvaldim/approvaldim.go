// Package approvaldim 实现 P7.1 的审批维：请求携带发起 user_id 与 approver，
// 裁决入口唯一（approval 端口），挂载点分离（《权威方案》§10.4、§10.3 审批维）。
//
// 本步只落地“契约 + 唯一入口 + 七个挂载点 + 超时/幂等/自审拦截”这几条判定；
// 审批 UI、通知、风险评分、白名单与代理规则属插件层（§10.4 末尾），不在基座实现。
//
// 与 P7.4 的分界：P7.4 接入 tools/pre-execute 与其余非工具挂载点的真实调用路径，
// 并把本包判据升级为门禁硬判据；P7.1 先把契约与挂载点声明钉死，避免 P7.4 另造入口。
package approvaldim

import (
	"strings"
	"time"

	"github.com/jakylee/hornet-harness-plus/internal/basecopy/l1/audit"
)

// 挂载点（§10.4 原文七处，字符串即契约字面量）。
const (
	MountToolsPreExecute   = "tools/pre-execute"
	MountLLMPreCall        = "llm/pre-call"
	MountMemoryPreCall     = "memory/pre-call"
	MountBudgetPreCall     = "budget/pre-call"
	MountReflectEscalate   = "reflect/escalate"
	MountActuatePreExecute = "actuate/pre-execute"
	MountTracePreCall      = "trace/pre-call"
)

// Mounts 返回全部挂载点（顺序固定，供门禁逐点核对）。
func Mounts() []string {
	return []string{
		MountToolsPreExecute, MountLLMPreCall, MountMemoryPreCall, MountBudgetPreCall,
		MountReflectEscalate, MountActuatePreExecute, MountTracePreCall,
	}
}

// ValidMount 判断挂载点是否属契约取值域。
func ValidMount(m string) bool {
	for _, x := range Mounts() {
		if x == m {
			return true
		}
	}
	return false
}

// 裁决取值（§10.4 approval/response.decision）。
const (
	DecisionAllow      = "allow"
	DecisionDeny       = "deny"
	DecisionAllowOnce  = "allow_once"
	DecisionAllowScope = "allow_scope"
)

// 结论码：沿用 §14.3 既有码；其余是本步的审计细节归类（对外仍是“未获批准”），不新增协议码。
const (
	CodeOK                  = "OK"
	CodeApprovalUnavailable = "APPROVAL_UNAVAILABLE"
	CodeApprovalRefInvalid  = "APPROVAL_REF_INVALID"
	CodeApprovalDenied      = "APPROVAL_DENIED"
	CodeApprovalTimeout     = "APPROVAL_TIMEOUT"
	CodeSelfDenied          = "APPROVAL_SELF_DENIED"
)

// Error 是审批契约本身的形态错误（缺字段/非法挂载点等），不是裁决结论。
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

// ErrBadRequest 表示请求不成形。
var ErrBadRequest = &Error{Code: "PROTO_BAD_REQUEST", Detail: "APPROVAL_REQUEST_MALFORMED"}

// Scope 是 allow_scope 的作用域（一次批准限定范围与有效期）。
type Scope struct {
	Caps      []string
	TTL       int
	MaxAmount *int64
}

// Request 是 approval/request 的契约字段（§10.4）。
type Request struct {
	RequestID      string
	TurnID         string
	UserID         string
	ApproverHint   string
	Method         string
	ParamsDigest   string
	SideEffect     string
	Mount          string
	BudgetContext  map[string]any
	Reason         string
	Deadline       time.Time
	IdempotencyKey string
	CreatedAt      time.Time
}

// Response 是 approval/response 的契约字段。
type Response struct {
	RequestID string
	Decision  string
	Approver  string
	Scope     *Scope
	Sig       string
	DecidedAt time.Time
}

// Verdict 是审批结论：Allowed 为假一律不执行（fail-closed）。
type Verdict struct {
	Allowed     bool
	Code        string
	Detail      string
	ApprovalRef string
	Scope       *Scope
}

// RequiresApproval 判断某档副作用是否需要审批；未知档位按最严处理。
func RequiresApproval(sideEffect string) bool {
	switch sideEffect {
	case audit.SideEffectReadOnly:
		return false
	case audit.SideEffectStateChange:
		return true
	default:
		return true
	}
}

// Validate 校验请求契约形态：发起者必填、挂载点必属七处、副作用档位必填。
func Validate(req Request) error {
	if strings.TrimSpace(req.UserID) == "" {
		return &Error{Code: "PROTO_BAD_REQUEST", Detail: "MISSING_INITIATOR_USER_ID"}
	}
	if !ValidMount(req.Mount) {
		return &Error{Code: "PROTO_BAD_REQUEST", Detail: "UNKNOWN_MOUNT", Msg: req.Mount}
	}
	if strings.TrimSpace(req.SideEffect) == "" {
		return &Error{Code: "PROTO_BAD_REQUEST", Detail: "MISSING_SIDE_EFFECT"}
	}
	return nil
}

// Port 是唯一裁决入口。零值不可用，用 NewPort 构造。
// first 只存“已裁决”的首次结果，用于幂等：并发多裁决者先到先得，重复返回首次结果。
type Port struct {
	first map[string]Verdict
}

// NewPort 构造一个可用的裁决端口。
func NewPort() *Port {
	return &Port{first: map[string]Verdict{}}
}

// Unavailable 表示“没有审批服务”：side_effect ≥ state_change 一律拒绝（§10.4 末行 I5/I6）。
func Unavailable(req Request) Verdict {
	if !RequiresApproval(req.SideEffect) {
		return Verdict{Allowed: true, Code: CodeOK, Detail: "NO_APPROVAL_REQUIRED"}
	}
	return Verdict{Code: CodeApprovalUnavailable, Detail: "NO_APPROVAL_SERVICE"}
}

// Decide 对一次请求作出裁决。port 为 nil 等价于“没有审批服务”。
//
// 判定顺序即契约：请求形态 → 是否需要审批 → 响应归属 → 签名 → 幂等 → 自审拦截 →
// 超时 → 取值与作用域。任一步不过都返回拒绝，且不登记为“已批准”。
func (p *Port) Decide(req Request, resp Response) Verdict {
	if err := Validate(req); err != nil {
		return Verdict{Code: CodeApprovalRefInvalid, Detail: "REQUEST_MALFORMED", ApprovalRef: req.RequestID}
	}
	if !RequiresApproval(req.SideEffect) {
		return Verdict{Allowed: true, Code: CodeOK, Detail: "NO_APPROVAL_REQUIRED", ApprovalRef: req.RequestID}
	}
	if p == nil {
		return Unavailable(req)
	}
	if resp.RequestID != req.RequestID {
		return Verdict{Code: CodeApprovalRefInvalid, Detail: "REQUEST_ID_MISMATCH"}
	}
	if strings.TrimSpace(resp.Sig) == "" {
		return Verdict{Code: CodeApprovalRefInvalid, Detail: "RESPONSE_UNSIGNED", ApprovalRef: req.RequestID}
	}
	if req.IdempotencyKey != "" {
		if first, ok := p.first[req.IdempotencyKey]; ok {
			return first
		}
	}
	if strings.TrimSpace(resp.Approver) == "" {
		return Verdict{Code: CodeApprovalRefInvalid, Detail: "MISSING_APPROVER", ApprovalRef: req.RequestID}
	}
	if resp.Approver == req.UserID {
		return Verdict{Code: CodeSelfDenied, Detail: "SELF_APPROVAL", ApprovalRef: req.RequestID}
	}
	if !req.Deadline.IsZero() && !resp.DecidedAt.IsZero() && resp.DecidedAt.After(req.Deadline) {
		return Verdict{Code: CodeApprovalTimeout, Detail: "DECIDED_AFTER_DEADLINE", ApprovalRef: req.RequestID}
	}
	v, ok := decideValue(resp)
	if !ok {
		return Verdict{Code: CodeApprovalRefInvalid, Detail: "UNKNOWN_DECISION", ApprovalRef: req.RequestID}
	}
	if v.Allowed && resp.Decision == DecisionAllowScope {
		if resp.Scope == nil || resp.Scope.TTL <= 0 {
			return Verdict{Code: CodeApprovalRefInvalid, Detail: "SCOPE_WITHOUT_TTL", ApprovalRef: req.RequestID}
		}
	}
	v.ApprovalRef = req.RequestID
	if req.IdempotencyKey != "" {
		p.first[req.IdempotencyKey] = v
	}
	return v
}

func decideValue(resp Response) (Verdict, bool) {
	switch resp.Decision {
	case DecisionAllow, DecisionAllowOnce:
		return Verdict{Allowed: true, Code: CodeOK}, true
	case DecisionAllowScope:
		return Verdict{Allowed: true, Code: CodeOK, Scope: resp.Scope}, true
	case DecisionDeny:
		return Verdict{Code: CodeApprovalDenied, Detail: "APPROVER_DENY"}, true
	default:
		return Verdict{}, false
	}
}
