// Package approvalport 实现 P7.4 的 `approval` 端口：审批的**唯一裁决入口**与运行期编排。
//
// 分工（单一事实源）：契约字段、挂载点字面量、裁决取值在 `approvaldim`（P7.1 定义）；
// 裁决算法本身也只有一份，即 `approvaldim.Port.Decide`；本包只加运行期三件事——
// ① `Ask` 登记待裁决请求（并强制 `deadline`/`idempotency_key` 成形）；
// ② `Resolve` 把回执交给唯一裁决函数，并把**请求与响应都入链**（`actor=approver`、`user_id=发起者`）；
// ③ `Expire` 落实 `ask → deny`（超时未裁决一律拒绝，fail-closed）。
//
// 反例：直接拿 `approval/response` 去执行动作。这类“绕过入口”在本包表现为
// `Resolve` 一个从未 `Ask` 过的 `request_id` → 返回拒绝并写审计事件，而不是默认放行。
package approvalport

import (
	"sync"
	"time"

	"github.com/jakylee/hornet-harness-plus/internal/basecopy/l1/approvaldim"
	"github.com/jakylee/hornet-harness-plus/internal/basecopy/l1/approvalpolicy"
)

// 事件名（域/事件，过去式；§10.5 事件命名口径）。
const (
	EventRequested = "approval/requested"
	EventDecided   = "approval/decided"
	EventDenied    = "approval/denied"
	EventTimedOut  = "approval/timed_out"
	EventProxied   = "approval/proxied"
)

// 运行期归类（对外仍是 §14.3 既有码，`Detail` 记归类）。
const (
	DetailRequestNotAsked = "REQUEST_NOT_ASKED"
	DetailAskExpired      = "ASK_EXPIRED"
	DetailAuditDegraded   = "AUDIT_DEGRADED"
)

// Event 是审批入链事件。`Actor` 在请求事件里是发起者、在裁决事件里是审批人；
// `UserID` 始终是发起者（§10.4 审计行）。
type Event struct {
	Type      string
	RequestID string
	Actor     string
	UserID    string
	Decision  string
	Detail    string
	At        time.Time
}

// Link 是审计链端口。落链失败即 `AUDIT_DEGRADED`：此后有副作用动作一律拒绝（§10.5 不 fail-open）。
type Link interface {
	Record(Event) error
}

// Port 是唯一裁决入口的运行期形态。零值不可用，用 New 构造。
type Port struct {
	mu        sync.Mutex
	link      Link
	dec       *approvaldim.Port
	open      map[string]approvaldim.Request
	reqs      map[string]approvaldim.Request
	decided   map[string]approvaldim.Verdict
	decidedAt map[string]time.Time
	events    []Event
	requests  int
}

// New 构造端口。没有审计链就没有可举证的审批，因此缺链视为配置非法（fail-closed）。
func New(link Link) (*Port, error) {
	if link == nil {
		return nil, &approvaldim.Error{Code: "CONFIG_INVALID", Detail: "APPROVAL_LINK_MISSING"}
	}
	return &Port{
		link:      link,
		dec:       approvaldim.NewPort(),
		open:      map[string]approvaldim.Request{},
		reqs:      map[string]approvaldim.Request{},
		decided:   map[string]approvaldim.Verdict{},
		decidedAt: map[string]time.Time{},
	}, nil
}

// Ask 登记一次待裁决请求，并把 `approval/requested` 入链。
// 不需要审批的动作直接放行且不产生事件（不为无副作用动作制造审批依赖）。
// 形态错误（缺发起者、非法挂载点、缺截止时刻、缺幂等键、缺副作用档位）一律拒绝。
func (p *Port) Ask(req approvaldim.Request, now time.Time) (approvaldim.Verdict, error) {
	if err := approvaldim.Validate(req); err != nil {
		return approvaldim.Verdict{Code: approvaldim.CodeApprovalRefInvalid, Detail: "REQUEST_MALFORMED"}, err
	}
	if !approvaldim.RequiresApproval(req.SideEffect) {
		return approvaldim.Verdict{Allowed: true, Code: approvaldim.CodeOK, Detail: "NO_APPROVAL_REQUIRED"}, nil
	}
	if err := approvalpolicy.RequireDeadline(req); err != nil {
		return approvaldim.Verdict{Code: approvaldim.CodeApprovalRefInvalid, Detail: "REQUEST_MALFORMED"}, err
	}
	if _, err := approvalpolicy.RequireIdempotencyKey(req); err != nil {
		return approvaldim.Verdict{Code: approvaldim.CodeApprovalRefInvalid, Detail: "REQUEST_MALFORMED"}, err
	}
	if !req.Deadline.After(now) {
		// 登记前就已过期：直接按超时拒绝并留痕，不进待裁决表。
		p.mu.Lock()
		defer p.mu.Unlock()
		p.record(Event{Type: EventTimedOut, RequestID: req.RequestID, Actor: req.UserID, UserID: req.UserID,
			Detail: DetailAskExpired, At: now})
		return approvaldim.Verdict{Code: approvaldim.CodeApprovalTimeout, Detail: DetailAskExpired,
			ApprovalRef: req.RequestID}, nil
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.open[req.RequestID] = req
	p.reqs[req.RequestID] = req
	p.requests++
	if !p.record(Event{Type: EventRequested, RequestID: req.RequestID, Actor: req.UserID,
		UserID: req.UserID, At: now}) {
		delete(p.open, req.RequestID)
		return denyFor(req.RequestID, DetailAuditDegraded), nil
	}
	return approvaldim.Verdict{Allowed: true, Code: approvaldim.CodeOK, Detail: "ASKED",
		ApprovalRef: req.RequestID}, nil
}

// Resolve 交出回执并取裁决。必须是 `Ask` 过的请求；未登记即视为绕过入口，拒绝并审计。
// 同一 `request_id` 重复裁决返回首次结果（不重复入链，不翻案）。
func (p *Port) Resolve(requestID string, resp approvaldim.Response) approvaldim.Verdict {
	p.mu.Lock()
	defer p.mu.Unlock()
	if v, ok := p.decided[requestID]; ok {
		return v
	}
	req, open := p.open[requestID]
	if !open {
		v := denyFor(requestID, DetailRequestNotAsked)
		v.Code = approvaldim.CodeApprovalRefInvalid
		p.record(Event{Type: EventDenied, RequestID: requestID, Actor: resp.Approver, UserID: "",
			Detail: DetailRequestNotAsked, At: resp.DecidedAt})
		return v
	}
	delete(p.open, requestID)
	v := p.dec.Decide(req, resp)
	if v.ApprovalRef == "" {
		v.ApprovalRef = requestID
	}
	p.decided[requestID] = v
	p.decidedAt[requestID] = resp.DecidedAt
	evType := EventDenied
	if v.Allowed {
		evType = EventDecided
	}
	if !p.record(Event{Type: evType, RequestID: requestID, Actor: resp.Approver, UserID: req.UserID,
		Decision: resp.Decision, Detail: v.Detail, At: resp.DecidedAt}) && v.Allowed {
		v = denyFor(requestID, DetailAuditDegraded)
		p.decided[requestID] = v
		return v
	}
	if v.Allowed && approvalpolicy.IsProxy(req, resp) {
		p.record(Event{Type: EventProxied, RequestID: requestID, Actor: resp.Approver, UserID: req.UserID,
			Detail: "PROXY", At: resp.DecidedAt})
	}
	return v
}

// Expire 把已过截止时刻的待裁决请求全部按拒绝结案（`ask → deny`）。
// 返回每条的结论（按 `request_id` 排序），供上层审计与向量复算。
func (p *Port) Expire(now time.Time) []approvaldim.Verdict {
	p.mu.Lock()
	defer p.mu.Unlock()
	var out []approvaldim.Verdict
	for id, req := range p.open {
		if !req.Deadline.Before(now) {
			continue
		}
		v := approvaldim.Verdict{Code: approvaldim.CodeApprovalTimeout, Detail: DetailAskExpired, ApprovalRef: id}
		p.decided[id] = v
		p.decidedAt[id] = now
		delete(p.open, id)
		p.record(Event{Type: EventTimedOut, RequestID: id, Actor: req.UserID, UserID: req.UserID,
			Detail: DetailAskExpired, At: now})
		out = append(out, v)
	}
	sortVerdicts(out)
	return out
}

// Pending 返回待裁决数量（供门禁核对没有“挂起即通过”的残留）。
func (p *Port) Pending() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.open)
}

// Requests 返回累计登记数（含已被拒绝的形态错误不计）。
func (p *Port) Requests() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.requests
}

// Events 返回已入链的审批事件快照（顺序即发生顺序）。
func (p *Port) Events() []Event {
	p.mu.Lock()
	defer p.mu.Unlock()
	out := make([]Event, len(p.events))
	copy(out, p.events)
	return out
}

// Lookup 返回某次已裁决请求的原始请求与结论，供各挂载点在**执行前**核验 `approval_ref`。
// 未登记或尚未裁决一律返回 false：调用点不得把"没见过"当成"已批准"。
func (p *Port) Lookup(requestID string) (approvaldim.Request, approvaldim.Verdict, time.Time, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	req, ok := p.reqs[requestID]
	if !ok {
		return approvaldim.Request{}, approvaldim.Verdict{}, time.Time{}, false
	}
	v, ok := p.decided[requestID]
	if !ok {
		return approvaldim.Request{}, approvaldim.Verdict{}, time.Time{}, false
	}
	return req, v, p.decidedAt[requestID], true
}

// GrantOf 把一次 `allow_scope` 批准转成可复用的授权（有效期从裁决时刻起算）。
func GrantOf(resp approvaldim.Response, decidedAt time.Time) (approvalpolicy.Grant, bool) {
	if resp.Decision != approvaldim.DecisionAllowScope || resp.Scope == nil {
		return approvalpolicy.Grant{}, false
	}
	s := *resp.Scope
	s.Caps = approvalpolicy.NormalizeCaps(s.Caps)
	return approvalpolicy.Grant{Scope: s, Approver: resp.Approver, DecidedAt: decidedAt}, true
}

func denyFor(requestID, detail string) approvaldim.Verdict {
	return approvaldim.Verdict{Code: approvaldim.CodeApprovalDenied, Detail: detail, ApprovalRef: requestID}
}

// record 是落链的唯一出口；返回 false 表示链不可用（调用方必须按 AUDIT_DEGRADED 降级拒绝）。
func (p *Port) record(ev Event) bool {
	if err := p.link.Record(ev); err != nil {
		return false
	}
	p.events = append(p.events, ev)
	return true
}

func sortVerdicts(vs []approvaldim.Verdict) {
	for i := 1; i < len(vs); i++ {
		for j := i; j > 0 && vs[j].ApprovalRef < vs[j-1].ApprovalRef; j-- {
			vs[j], vs[j-1] = vs[j-1], vs[j]
		}
	}
}
