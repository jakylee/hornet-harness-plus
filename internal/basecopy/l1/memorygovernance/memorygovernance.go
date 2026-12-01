// Package memorygovernance 实现 P10.1 的 `memory_governance` 契约层（《权威方案》§17.1、§13.3、§10.3）。
//
// 分工（单一事实源）：scope 形态与四类事件的必填字段在 `memoryscopedim`（P7.1 定义）；
// 本包只加**运行期治理**五件事：
//
//  1. **单写者**：只有 Hub 角色可持有本端口；`policy.writer_role` 必须为 `hub`，否则构造即拒
//     （C10 / I-DOWN：Node 不得写事实源）。
//  2. **默认不召回**：`policy.inject` 未显式声明时，召回一律空结果、不落事件、不注入；
//     `durable` 召回另需 `policy.durable_recall` 显式声明（§17.1「默认 session 级、不召回」）。
//  3. **召回先落事件**：先向后端取命中（只为拿 digest），**落 `memory/recall` 成功后**才把命中
//     交给调用方注入；落链失败即 `AUDIT_DEGRADED` 且不返回任何命中（fail-closed）。
//  4. **跨用户隔离**：按 `memoryscopedim.RecallAllowed` 判定，跨用户返回空结果而不报错后放行；
//     尝试本身照实记事件（"谁试过召回别人的记忆"必须可举证）。
//  5. **删除级联**：`forget` 必须级联到**每一个**已注册副本，且回读确认零残留；
//     `expire` 由 Hub 定时触发并同样级联。不支持 forget 的后端在构造时即拒（§13.3 末行）。
//
// 正文不入事实源：本包只落 `hit_digests` 与 `backend_digest`，事件载荷一律走审计摘要。
package memorygovernance

import (
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/jakylee/hornet-harness-plus/internal/basecopy/l1/audit"
	"github.com/jakylee/hornet-harness-plus/internal/basecopy/l1/forgetcascade"
	"github.com/jakylee/hornet-harness-plus/internal/basecopy/l1/memoryscopedim"
)

// WriterHub 是唯一允许的记忆写者角色（§10.3 审计维、C10）。
const WriterHub = "hub"

// 结论码沿用 §14.3 既有码；Detail 只进审计与本地判定。
const (
	DetailNoLink            = "AUDIT_LINK_MISSING"
	DetailNotSingleWriter   = "MEMORY_WRITER_NOT_HUB"
	DetailNoCascade         = "MEMORY_FORGET_NO_CASCADE"
	DetailRecallDisabled    = "MEMORY_RECALL_NOT_DECLARED"
	DetailDurableUndeclared = "MEMORY_DURABLE_RECALL_NOT_DECLARED"
	DetailAuditFailed       = "MEMORY_AUDIT_FAILED"
	DetailCascadeIncomplete = "MEMORY_FORGET_INCOMPLETE"
	DetailCascadeResidual   = "MEMORY_FORGET_RESIDUAL"
)

// Error 是治理层的拒绝形态（Code 只取既有协议码）。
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
	ErrNoLink            = &Error{Code: "CONFIG_INVALID", Detail: DetailNoLink}
	ErrNotSingleWriter   = &Error{Code: "CONFIG_FORBIDDEN", Detail: DetailNotSingleWriter}
	ErrNoCascade         = &Error{Code: "BLOCK_DEP_UNRESOLVED", Detail: DetailNoCascade}
	ErrRecallDisabled    = &Error{Code: "CAP_DENIED", Detail: DetailRecallDisabled}
	ErrDurableUndeclared = &Error{Code: "CAP_DENIED", Detail: DetailDurableUndeclared}
	ErrAuditDegraded     = &Error{Code: "AUDIT_DEGRADED", Detail: DetailAuditFailed}
	ErrCascadeIncomplete = &Error{Code: "PROTO_BAD_REQUEST", Detail: DetailCascadeIncomplete}
	ErrCascadeResidual   = &Error{Code: "PROTO_BAD_REQUEST", Detail: DetailCascadeResidual}
)

// Link 是审计链端口：写失败即拒绝（不 fail-open）。
type Link interface {
	Record(audit.Record) error
}

// Backend 是记忆后端插件的最小接口。召回算法与存储实现都在插件侧（§17.1）。
type Backend interface {
	ID() string
	SupportsForget() bool
	Put(key string, body []byte, scope memoryscopedim.Scope, ttl time.Duration, now time.Time) (string, error)
	Find(query string, scope memoryscopedim.Scope, now time.Time) []Hit
	Forget(key string) error
	Expire(now time.Time) []string
	Count(scope memoryscopedim.Scope) int
}

// Hit 是召回命中的归因形态（定义处见 `memoryscopedim.Hit`，此处仅别名，不另立口径）。
type Hit = memoryscopedim.Hit

// Policy 是场景声明（默认值即"最小暴露"）。
type Policy struct {
	// WriterRole 必须是 hub；空值视为未声明（拒绝，不猜）。
	WriterRole string
	// Inject 声明是否启用召回注入；默认 false。
	Inject bool
	// DurableRecall 声明是否允许 durable 召回；默认 false（durable 召回必须场景显式声明）。
	DurableRecall bool
}

// Port 是治理端口。零值不可用，用 New 构造。
type Port struct {
	mu       sync.Mutex
	link     Link
	policy   Policy
	backends []Backend
	now      func() time.Time
	records  []audit.Record
	seq      uint64
}

// New 构造治理端口。`policy.writer_role` 非 hub、缺审计链、或任一后端不支持 forget
// 都在此拒绝——这三种情况都不该"运行起来再报错"。
func New(link Link, policy Policy, now func() time.Time, backends ...Backend) (*Port, error) {
	if link == nil {
		return nil, ErrNoLink
	}
	if strings.TrimSpace(policy.WriterRole) != WriterHub {
		return nil, ErrNotSingleWriter
	}
	if len(backends) == 0 {
		return nil, fmt.Errorf("%w: 未注册任何后端", ErrNoCascade)
	}
	for _, b := range backends {
		if b == nil || strings.TrimSpace(b.ID()) == "" {
			return nil, fmt.Errorf("%w: 后端缺 id", ErrNoCascade)
		}
		if !b.SupportsForget() {
			return nil, fmt.Errorf("%w: 后端 %s", ErrNoCascade, b.ID())
		}
	}
	if now == nil {
		now = time.Now
	}
	return &Port{link: link, policy: policy, backends: backends, now: now}, nil
}

// Records 返回已写入的审计记录副本（供门禁核对）。
func (p *Port) Records() []audit.Record {
	p.mu.Lock()
	defer p.mu.Unlock()
	out := make([]audit.Record, len(p.records))
	copy(out, p.records)
	return out
}

// WriteRequest 是一次 `memory/write`。
type WriteRequest struct {
	Scope    memoryscopedim.Scope
	Key      string
	Body     []byte
	Reason   string
	UserID   string
	SceneRef string
	TTL      time.Duration
}

// Write 写入一条记忆到**每一个**已注册副本（级联的前提），返回正文摘要。
func (p *Port) Write(req WriteRequest) (string, error) {
	candidate := memoryscopedim.Scope{UserID: req.UserID, SceneID: req.Scope.SceneID, Kind: req.Scope.Kind}
	if err := candidate.Validate(); err != nil {
		return "", err
	}
	var digests []string
	for _, b := range p.backends {
		d, err := b.Put(req.Key, req.Body, req.Scope, req.TTL, p.now())
		if err != nil {
			return "", fmt.Errorf("后端 %s 写入失败：%w", b.ID(), err)
		}
		digests = append(digests, d)
	}
	sort.Strings(digests)
	// `memory/write` 的 `backend_digest` 只有写成功后才存在，故先写后成形再校验（§13.3）。
	ev := memoryscopedim.Event{Type: memoryscopedim.EventWrite, Scope: req.Scope,
		Keys: []string{req.Key}, Reason: req.Reason, SceneRef: req.SceneRef, UserID: req.UserID,
		BackendDigest: digests[0], HitDigests: digests}
	if err := memoryscopedim.ValidateEvent(ev); err != nil {
		return "", err
	}
	if _, err := p.appendEvent(req.SceneRef, req.UserID, ev); err != nil {
		return "", err
	}
	return digests[0], nil
}

// RecallRequest 是一次 `memory/recall`。
type RecallRequest struct {
	Scope     memoryscopedim.Scope
	Query     string
	Requester string
	SceneRef  string
	SceneID   string
}

// Recall 先取命中（只为 digest），落 `memory/recall` 成功后才返回命中供注入。
//
// 三条拒绝都发生在"没有任何命中离开本方法"之前：
// 未声明召回、durable 未声明、跨用户。拒绝形态是空结果（不是"报错后放行"）。
func (p *Port) Recall(req RecallRequest) ([]Hit, error) {
	scope := req.Scope
	if scope.SceneID == "" {
		scope.SceneID = req.SceneID
	}
	ev := memoryscopedim.Event{Type: memoryscopedim.EventRecall, Scope: scope,
		QueryDigest: digestOf(req.Query), SceneRef: req.SceneRef, UserID: req.Requester}
	if err := memoryscopedim.ValidateEvent(ev); err != nil {
		return nil, err
	}
	if !p.policy.Inject {
		// 未声明召回：不落事件、不注入（"默认不召回"不是"召回了但不给看"）。
		return nil, nil
	}
	if scope.Kind == memoryscopedim.KindDurable && !p.policy.DurableRecall {
		return nil, ErrDurableUndeclared
	}
	allowed := memoryscopedim.RecallAllowed(req.Requester, scope)
	var hits []Hit
	if allowed {
		seen := map[string]bool{}
		for _, b := range p.backends {
			for _, h := range b.Find(req.Query, scope, p.now()) {
				if seen[h.Digest] {
					continue
				}
				seen[h.Digest] = true
				hits = append(hits, Hit{Key: h.Key, Digest: h.Digest})
			}
		}
		sort.Slice(hits, func(i, j int) bool { return hits[i].Digest < hits[j].Digest })
	}
	ev.HitDigests = nil
	for _, h := range hits {
		ev.HitDigests = append(ev.HitDigests, h.Digest)
	}
	if _, err := p.appendEvent(req.SceneRef, req.Requester, ev); err != nil {
		return nil, err
	}
	if !allowed {
		// 跨用户：事件已记（尝试可举证），但命中集为空。
		return nil, nil
	}
	return hits, nil
}

// ForgetRequest 是一次 `memory/forget`。
type ForgetRequest struct {
	Scope    memoryscopedim.Scope
	Keys     []string
	Reason   string
	UserID   string
	SceneRef string
}

// ForgetResult 记录级联结果。
type ForgetResult struct {
	Cascade  []string
	Residual int
}

// Forget 级联删除：委托 `forgetcascade`（逐个删 + 回读确认 + 清单留痕，单一实现）。
//
// 顺序是硬要求：**先校验形态、再删**。缺 `reason`/缺 `keys` 的 forget 不得产生任何删除动作
// （"先删再报参数错"等于已经把记忆毁掉了）。
func (p *Port) Forget(req ForgetRequest) (ForgetResult, error) {
	if err := precheckForget(req); err != nil {
		return ForgetResult{}, err
	}
	rep, cerr := forgetcascade.Forget(p.copies(), req.Keys, req.Scope)
	// 级联清单只有执行后才成形，故执行后补齐再整体校验（§13.3 要求 cascade 与 reason 同时在场）。
	ev := memoryscopedim.Event{Type: memoryscopedim.EventForget, Scope: req.Scope,
		Keys: req.Keys, Reason: req.Reason, SceneRef: req.SceneRef, UserID: req.UserID,
		Cascade: rep.Cascade}
	if err := memoryscopedim.ValidateEvent(ev); err != nil {
		if rep.Residual != 0 {
			return ForgetResult{Cascade: rep.Cascade, Residual: rep.Residual},
				fmt.Errorf("%w: %v", ErrCascadeResidual, err)
		}
		return ForgetResult{}, err
	}
	if _, err := p.appendEvent(req.SceneRef, req.UserID, ev); err != nil {
		return ForgetResult{Cascade: rep.Cascade, Residual: rep.Residual}, err
	}
	if cerr != nil {
		var e *Error
		if errors.As(cerr, &e) {
			return ForgetResult{Cascade: rep.Cascade, Residual: rep.Residual}, &Error{
				Code: e.Code, Detail: e.Detail, Msg: cerr.Error()}
		}
		return ForgetResult{Cascade: rep.Cascade, Residual: rep.Residual}, cerr
	}
	if rep.Residual != 0 {
		return ForgetResult{Cascade: rep.Cascade, Residual: rep.Residual},
			fmt.Errorf("%w: 残留 %d", ErrCascadeResidual, rep.Residual)
	}
	return ForgetResult{Cascade: rep.Cascade, Residual: 0}, nil
}

// Expire 由 Hub 定时触发：逐副本清理到期条目并落 `memory/expire`（委托同一套级联扫描）。
func (p *Port) Expire(scope memoryscopedim.Scope, sceneRef, userID string) ([]string, error) {
	expired := forgetcascade.Expire(p.copies(), p.now())
	if len(expired) == 0 {
		// 没有到期条目就不产生事件（空事件只会污染账本）。
		return nil, nil
	}
	ev := memoryscopedim.Event{Type: memoryscopedim.EventExpire, Scope: scope,
		Keys: expired, SceneRef: sceneRef, UserID: userID}
	if err := memoryscopedim.ValidateEvent(ev); err != nil {
		return nil, err
	}
	if _, err := p.appendEvent(sceneRef, userID, ev); err != nil {
		return nil, err
	}
	return expired, nil
}

func (p *Port) copies() []forgetcascade.Copy {
	out := make([]forgetcascade.Copy, 0, len(p.backends))
	for _, b := range p.backends {
		out = append(out, b)
	}
	return out
}

// precheckForget 是**删除前**的形态闸门：scope 合法、keys 非空、reason 非空、scene_ref 非空。
// 这里不查 cascade（它由副本清单决定，执行时成形）。
func precheckForget(req ForgetRequest) error {
	if err := req.Scope.Validate(); err != nil {
		return err
	}
	ev := memoryscopedim.Event{Type: memoryscopedim.EventForget, Scope: req.Scope,
		Keys: req.Keys, Reason: req.Reason, SceneRef: req.SceneRef, UserID: req.UserID,
		Cascade: []string{"precheck"}}
	return memoryscopedim.ValidateEvent(ev)
}

func (p *Port) appendEvent(sceneRef, actor string, ev memoryscopedim.Event) (string, error) {
	d, err := audit.PayloadDigest(ev)
	if err != nil {
		return "", fmt.Errorf("%w: %v", ErrAuditDegraded, err)
	}
	rec := audit.Record{Type: ev.Type, Actor: actor, Session: ev.Scope.SceneID,
		Ts: p.now().Unix(), PayloadDigest: d, SceneRef: sceneRef, UserID: actor}
	p.mu.Lock()
	defer p.mu.Unlock()
	if err := p.link.Record(rec); err != nil {
		return "", fmt.Errorf("%w: %v", ErrAuditDegraded, err)
	}
	p.records = append(p.records, rec)
	p.seq++
	return d, nil
}

func digestOf(s string) string {
	sum, _ := audit.PayloadDigest(map[string]any{"q": s})
	return sum
}

// IsAuditDegraded 便于门禁与调用方按错误类型分支。
func IsAuditDegraded(err error) bool {
	var e *Error
	return errors.As(err, &e) && e.Code == "AUDIT_DEGRADED"
}
