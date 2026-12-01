// Package cognition 是认知端口（`ports.Cognition`）的实现：回合尾机械对账 + 受 scope 约束的记忆。
//
// 为什么不在 `hubsvc` 里（P18.2-b）：`D8` 把认知定为**纯函数端口**，实现属插件面。
// 留在骨架包里时，`hubsvc` 会拖进 `memory*`/`reflect*`/`claim*` 共 9 个实现包，
// `check_purity` 只能把它们挂在待清基线上。切出来之后骨架闭包少 9 项，基线从 27 降到 18。
//
// 三条边界（《权威方案》§17.1 / §17.2）逐字沿用：
//
//   - **反思的输入是账本，不是模型记忆**：`Settle` 只吃本回合 Hub 自己观察到的事件
//     （tool/result、memory/recall），谓词用 `claimpredicates` 复算，结论是
//     `checker@v1`，不引入任何"模型自述"。
//   - **无结论也是出口**：谓词全不成立时只落 `reflect/span`（`accept`），
//     不假装有结论，也不写空 claim。
//   - **正文不入链**：`reflect/span`/`reflect/claim`/`memory/write` 的审计载荷只有
//     id、类型、`seq:`/`digest` 引用；记忆正文留在后端，链上只有 digest。
//
// 只接一条确定性谓词 `redundant_call`（同工具同参数重复且无新证据）。其余七条谓词
// 已在 `claimpredicates` 有实现，但运行期触发条件需要场景声明或更强的证据面，
// 留待后续按需接入——不在此处造"看起来有"的判断。
package cognition

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jakylee/hornet-harness-plus/internal/basecopy/l1/audit"
	"github.com/jakylee/hornet-harness-plus/internal/basecopy/l1/claimpredicates"
	"github.com/jakylee/hornet-harness-plus/internal/basecopy/l1/memorygovernance"
	"github.com/jakylee/hornet-harness-plus/internal/basecopy/l1/memoryscopedim"
	"github.com/jakylee/hornet-harness-plus/internal/basecopy/l1/memorysession"
	"github.com/jakylee/hornet-harness-plus/internal/basecopy/l1/ports"
	"github.com/jakylee/hornet-harness-plus/internal/basecopy/l1/reflectevents"
	"github.com/jakylee/hornet-harness-plus/internal/basecopy/l1/reflectexit"
	"github.com/jakylee/hornet-harness-plus/internal/basecopy/l1/reflectionport"
	"github.com/jakylee/hornet-harness-plus/internal/basecopy/l1/textdigest"
)

// AuditSink 是本实现需要的审计链最小面：`hubsvc.AuditLog` 与门禁里的内存链都满足它。
//
// 只声明端口用得到的那一个方法，而不是 import 骨架的具体类型——否则实现包会反向依赖骨架，
// 端口化等于没做（`go list -deps` 会立刻把 `hubsvc` 拉回实现的闭包）。
type AuditSink interface {
	Append(rec audit.Record, payload any) (string, error)
}

// Options 构造认知服务。`Audit` 必填（缺链即 fail-closed）。
type Options struct {
	Audit     AuditSink
	SceneRef  string
	SceneID   string
	ClosureID string
	// Inject 对应场景 `settings.memory.default_recall`：默认 false 即不召回。
	Inject bool
	// DurableRecall 对应场景是否声明了 durable 后端；未声明时 durable 召回一律拒。
	DurableRecall bool
	// JudgeMaxPerTurn 对应 `perf.reflection_judge_max_per_turn`（0 = 不判语义）。
	JudgeMaxPerTurn int
	// MaxReflectionRounds 对应 `settings.loop.max_reflection_rounds`（0 视为 1）。
	MaxReflectionRounds int
	Now                 func() time.Time
}

// Cognition 是回合尾的反思与记忆入口。
type Cognition struct {
	gov      *memorygovernance.Port
	store    *memorysession.Store
	ref      *reflectionport.Port
	link     auditLink
	sceneRef string
	sceneID  string
	closure  string
	inject   bool
}

// 编译期断言：本实现满足端口形状。端口方法集变化而实现没跟上，构建即失败。
var _ ports.Cognition = (*Cognition)(nil)

// auditLink 把 `audit.Record` 接到调用方给的链上（续写，不另起链）。
type auditLink struct {
	a AuditSink
}

func (l auditLink) Record(rec audit.Record) error {
	if l.a == nil {
		return ports.ErrAuditWrite
	}
	if _, err := l.a.Append(rec, nil); err != nil {
		// 统一标记：调用方据此区分"链写不下去"（fail-closed）与"判断本身不成立"。
		return fmt.Errorf("%w: %v", ports.ErrAuditWrite, err)
	}
	return nil
}

// New 构造认知服务。缺审计链、缺场景归属即拒绝构造（不猜）。
func New(o Options) (*Cognition, error) {
	if o.Audit == nil {
		return nil, errors.New("cognition: 认知服务缺审计链")
	}
	if strings.TrimSpace(o.SceneID) == "" || strings.TrimSpace(o.SceneRef) == "" {
		return nil, errors.New("cognition: 认知服务缺场景归属")
	}
	now := o.Now
	if now == nil {
		now = time.Now
	}
	link := auditLink{a: o.Audit}
	store := memorysession.New()
	gov, err := memorygovernance.New(link, memorygovernance.Policy{
		WriterRole: "hub", Inject: o.Inject, DurableRecall: o.DurableRecall,
	}, now, store)
	if err != nil {
		return nil, fmt.Errorf("cognition: 记忆治理构造失败：%w", err)
	}
	ref, err := reflectionport.New(link, reflectionport.Limits{
		JudgeMaxPerTurn: o.JudgeMaxPerTurn, MaxReflectionRounds: o.MaxReflectionRounds,
	}, now)
	if err != nil {
		return nil, fmt.Errorf("cognition: 反思端口构造失败：%w", err)
	}
	return &Cognition{gov: gov, store: store, ref: ref, link: link,
		sceneRef: o.SceneRef, sceneID: o.SceneID, closure: o.ClosureID, inject: o.Inject}, nil
}

// Injecting 报告本场景是否声明了召回归。
func (c *Cognition) Injecting() bool { return c.inject }

// Recall 按"场景 + 用户"取召回命中，返回命中摘要（不返回正文）。
//
// 便利形态：scope 由调用方的归属推出（回合路径用会话用户）。需要显式传入 scope
// （例如验证跨用户隔离）时用 `RecallScoped`。
func (c *Cognition) Recall(requester, sceneID, query string) ([]string, error) {
	return c.RecallScoped(memoryscopedim.Scope{
		UserID: requester, SceneID: sceneID, Kind: memoryscopedim.KindSession,
	}, requester, query)
}

// RecallScoped 用给定 scope 取召回命中。
//
// 跨场景直接拒（`CAP_DENIED` + `MEMORY_RECALL_OUT_OF_SCENE`）；跨用户按 §17.1 的
// "空结果"形态拒——两种拒绝都不让任何命中离开本方法。
func (c *Cognition) RecallScoped(scope memoryscopedim.Scope, requester, query string) ([]string, error) {
	if scope.SceneID == "" {
		scope.SceneID = c.sceneID
	}
	if scope.SceneID != c.sceneID {
		// 跨场景读取：不是"查不到"，是"没这个 scope"，直接拒。
		return nil, &memorygovernance.Error{Code: ports.CodeMemoryScopeDenied, Detail: ports.MemoryScopeDeniedDetail}
	}
	hits, err := c.gov.Recall(memorygovernance.RecallRequest{
		Scope:     scope,
		Query:     query,
		Requester: requester,
		SceneRef:  c.sceneRef,
		SceneID:   c.sceneID,
	})
	if err != nil {
		return nil, err
	}
	out := make([]string, 0, len(hits))
	for _, h := range hits {
		out = append(out, h.Digest)
	}
	return out, nil
}

// Settle 跑一次机械对账并把结论落链。
//
// 顺序固定：谓词 → `reflect/span`（+命中即 `reflect/claim`）→ 三态 → 出口 →
// `lesson` 出口写 `memory/write`。无 claim 时只落 span（`accept`），这就是"显式无结论出口"。
func (c *Cognition) Settle(turnID, userID string, ev []ports.TraceEvent) (ports.SettleResult, error) {
	ledger, claims := c.judgeTurn(turnID, ev)
	seqTo := len(ledger.Events)
	if seqTo == 0 {
		// 空回合也要有一个合法区间：`[1,1]`，as_of 取 1；账本为空，谓词不可能成立。
		seqTo = 1
	}
	sp := reflectevents.Span{
		SpanID: ports.CognitionSpanPrefix + turnID, ParentTurn: turnID, Span: reflectevents.SpanTurn,
		SeqFrom: 1, SeqTo: seqTo, AsOfSeq: seqTo, ClosureID: c.closure, UserID: userID,
	}
	res := ports.SettleResult{SpanID: sp.SpanID}
	if _, err := c.ref.Check(sp, claims, ledger, 0); err != nil {
		return res, auditWrite(err)
	}
	res.Claims = len(claims)
	out, err := c.ref.Outcome(sp, claims)
	if err != nil {
		return res, auditWrite(err)
	}
	res.State = out.State

	ids := make([]string, 0, len(claims))
	evid := make([]string, 0, len(claims))
	for _, cl := range claims {
		ids = append(ids, cl.ClaimID)
		evid = append(evid, cl.EvidenceRefs...)
	}
	res.ClaimIDs = ids
	a := reflectexit.Advice{WantLesson: len(claims) > 0, ClaimIDs: ids,
		LessonScope: reflectexit.ScopeSession, Derived: ids, Evidence: evid}
	// 出口口径：本接线在 `turn/result` 之后结算，答复已送达，"重生成答复"的窗口已关闭，
	// 所以即时出口 `revise` 在这里不可执行；hold 结论一律按**跨回合出口** `lesson` 落
	// （§17.2：lesson 是"可迁移教训"的回流处）。三态仍按 `Outcome` 记录，供日志与后续
	// 步骤判断"这条结论本来想要即时修正"。
	ex := reflectexit.Decide(reflectexit.StateAccept, a)
	if err := reflectexit.Validate(ex); err != nil {
		return res, err
	}
	res.Exit = ex.Kind
	if ex.Kind != reflectexit.ExitLesson {
		return res, nil
	}
	// lesson：每个 claim 一条记忆，`derived_from` 指回 claim，正文只有结论字段。
	for _, cl := range claims {
		body, merr := json.Marshal(map[string]any{
			"turn_id": turnID, "claim_id": cl.ClaimID, "claim_type": cl.ClaimType,
			"verdict": cl.Verdict, "evidence_refs": cl.EvidenceRefs,
		})
		if merr != nil {
			return res, merr
		}
		d, werr := c.gov.Write(memorygovernance.WriteRequest{
			Scope:  memoryscopedim.Scope{UserID: userID, SceneID: c.sceneID, Kind: memoryscopedim.KindSession},
			Key:    "lesson:" + cl.ClaimID,
			Body:   body,
			Reason: "reflect/lesson",
			UserID: userID, SceneRef: c.sceneRef, TTL: 0,
		})
		if werr != nil {
			return res, werr
		}
		if res.LessonDigest == "" {
			res.LessonDigest = d
		}
	}
	// `lesson` 出口的落笔事件就是 `memory/write`（`reflectexit.EventFor("lesson")` 同值），
	// 已由记忆治理端口随写入落链；这里不再补一条同类型记录，否则同一出口落两次。
	return res, nil
}

// judgeTurn 把本回合的观察事件转成账本，并只取确定性成立的结论。
func (c *Cognition) judgeTurn(turnID string, ev []ports.TraceEvent) (claimpredicates.Ledger, []reflectevents.Claim) {
	l := claimpredicates.Ledger{Events: make([]claimpredicates.Event, 0, len(ev))}
	for i, e := range ev {
		l.Events = append(l.Events, claimpredicates.Event{
			Seq: i + 1, Type: e.Type, Tool: e.Tool, Params: e.Params, Verdict: e.Verdict,
			SideEffect: e.SideEffect, Approved: e.Approved, Refs: append([]string(nil), e.Refs...),
		})
	}
	// 只接 `redundant_call`：同一 tool + params 的两次 tool/result，且两次都没有新证据。
	seen := map[string][]int{}
	for _, e := range l.Events {
		if e.Type != ports.TraceToolResult {
			continue
		}
		k := e.Tool + "|" + e.Params
		seen[k] = append(seen[k], e.Seq)
	}
	var claims []reflectevents.Claim
	for _, seqs := range seen {
		if len(seqs) < 2 {
			continue
		}
		refs := make([]string, 0, len(seqs))
		orphan := false
		for _, s := range seqs {
			refs = append(refs, fmt.Sprintf("seq:%d", s))
			if len(l.Events[s-1].Refs) > 0 {
				// 有证据的重复不算空转：本条谓词要求"没有新证据"。
				orphan = true
			}
		}
		if orphan {
			continue
		}
		claims = append(claims, reflectevents.Claim{
			ClaimID:      "cl-" + shortHex(turnID+"|"+strings.Join(refs, ",")) + "-redundant",
			SpanID:       ports.CognitionSpanPrefix + turnID,
			AsOfSeq:      len(l.Events),
			ClaimType:    reflectevents.TypeRedundantCall,
			Verdict:      reflectevents.VerdictHold,
			TargetRefs:   refs,
			EvidenceRefs: append([]string(nil), refs...),
			Severity:     reflectevents.SeverityMedium,
			// 不预设即时出口：`suggested_action` 一旦给 `revise` 就会把三态抬成 revise
			// （优先序 reground > revise > lesson），而本回合答复已发出、无法在账本内重生成。
			// 留空让 `Outcome` 停在 `accept`，再由 `Settle` 按"有 claim 即 lesson"落出口。
			SuggestedAction: "",
			Judge:           reflectevents.JudgeChecker,
			Status:          reflectevents.StatusOpen,
		})
	}
	return l, claims
}

// shortHex 取正文摘要的前 12 位作 id 片段（不用原文，避免把正文拼进 id）。
func shortHex(s string) string {
	return strings.TrimPrefix(textdigest.Of(s), textdigest.Prefix)[:12]
}

// auditWrite 把"链写不下去"统一标成 `ports.ErrAuditWrite`（I6 fail-closed 的唯一判据）。
//
// 为什么需要这一层：`reflectionport`/`memorygovernance` 用各自的 `Error{Code:"AUDIT_DEGRADED"}`
// 表达同一件事，而骨架侧判的是 `errors.Is(err, ports.ErrAuditWrite)`。不翻译的话，
// 落链失败会被骨架当成"判断不成立"降级放过——fail-closed 名义上在、实际不触发。
func auditWrite(err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, ports.ErrAuditWrite) {
		return err
	}
	var ge *memorygovernance.Error
	if errors.As(err, &ge) && ge.Code == ports.CodeAuditDegraded {
		return fmt.Errorf("%w: %v", ports.ErrAuditWrite, err)
	}
	var re *reflectionport.Error
	if errors.As(err, &re) && re.Code == ports.CodeAuditDegraded {
		return fmt.Errorf("%w: %v", ports.ErrAuditWrite, err)
	}
	return err
}
