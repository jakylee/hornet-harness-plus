package hubsvc

// approval.go 是 P15.2 的审批端口接线：把 P7.4 已有的 `approvalport`/`approvalgate` 接进
// 回合的真实执行路径（《权威方案》§5.6 / §10.4 挂载点 `actuate/pre-execute`）。
//
// 结论前置：**有副作用的动作在 Hub 侧拿不到通过的裁决就不派发**，派发过的再回来也要
// 用同一个 `approval_ref` 复核一次——请求与回执两次都过关，才算"过了审批"。
//
// 三条判定：
//  1. **未过审不派发**：`Ask` 之后必须等到 `allow`；deny/超时一律落 `tool/denied`，
//     不写 `tool/result`（写 `tool/result` 就等于宣称动作执行了）。
//  2. **回执必须带得住签名**：Hub 只认 `approvers.ndjson` 里注册的公钥能验通的回执；
//     验不通按 `APPROVAL_REF_INVALID` 拒绝，而不是"文件存在就当真"。
//  3. **过期即拒**：请求过 `deadline` 未裁决 → `Expire` 结案，结论码 `APPROVAL_TIMEOUT`；
//     已裁但动作在执行前复核时验不过 → `APPROVAL_REF_INVALID`。
//
// 为什么不新开端口：管理面形态（S24）未拍板，先用文件队列（`approvalqueue`）；
// Hub 不监听新端口，审批人也不需要有网络可达的管理面。

import (
	"crypto/ed25519"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/jakylee/hornet-harness-plus/internal/basecopy/l1/approvaldim"
	"github.com/jakylee/hornet-harness-plus/internal/basecopy/l1/approvalgate"
	"github.com/jakylee/hornet-harness-plus/internal/basecopy/l1/approvalport"
	"github.com/jakylee/hornet-harness-plus/internal/basecopy/l1/approvalqueue"
	"github.com/jakylee/hornet-harness-plus/internal/basecopy/l1/audit"
)

// P15.2 的审批时限与轮询节奏（单一事实源；门禁与实测都按它们取基准）。
const (
	// ApprovalWait 是一次派发等在途裁决的上限；超时即"没批"，不派发。
	ApprovalWait = 60 * time.Second
	// ApprovalDeadline 是请求自身的有效期（写进请求并落盘，审批人错过即作废）。
	ApprovalDeadline = 90 * time.Second
	// approvalPoll 是轮询回执的间隔。
	approvalPoll = 200 * time.Millisecond
)

// approvalLink 把审批事件落进审计链（§10.5：请求与响应都入链）。
type approvalLink struct{ a *Authenticator }

func (l approvalLink) Record(ev approvalport.Event) error {
	if l.a == nil || l.a.audit == nil {
		return fmt.Errorf("approvalport: 审计链未配置")
	}
	_, err := l.a.audit.Append(audit.Record{
		Type: ev.Type, Actor: ev.Actor, Session: "", UserID: ev.UserID, SceneRef: l.a.sceneRef,
	}, map[string]any{
		"request_id": ev.RequestID, "decision": ev.Decision, "detail": ev.Detail,
	})
	return err
}

// approvalSvc 是 Hub 侧审批服务：唯一裁决端口 + 执行前核验器 + 回执队列。
type approvalSvc struct {
	port      *approvalport.Port
	gate      *approvalgate.Gate
	root      string
	approvers string
}

// newApprovalSvc 构造审批服务。`dataDir` 是 Hub 数据目录（队列落在它下面的 `approvals/`）。
func newApprovalSvc(a *Authenticator, dataDir string) (*approvalSvc, error) {
	port, err := approvalport.New(approvalLink{a})
	if err != nil {
		return nil, err
	}
	gate, err := approvalgate.New(port)
	if err != nil {
		return nil, err
	}
	return &approvalSvc{
		port: port, gate: gate, root: dataDir,
		approvers: filepath.Join(dataDir, approvalqueue.ApproversFile),
	}, nil
}

// ask 登记一次 `actuate` 审批请求并写进队列（供 `hornetctl approve` 读取）。
func (s *approvalSvc) ask(turnID, userID, slot, paramsDigest string, now time.Time) approvaldim.Verdict {
	req := approvaldim.Request{
		RequestID:      requestID(turnID, slot),
		TurnID:         turnID,
		UserID:         userID,
		Mount:          approvaldim.MountActuatePreExecute,
		Method:         slot,
		ParamsDigest:   paramsDigest,
		SideEffect:     audit.SideEffectStateChange,
		Reason:         "actuate 需审批（§5.6 / §10.4）",
		Deadline:       now.Add(ApprovalDeadline),
		IdempotencyKey: turnID + "|" + slot,
		CreatedAt:      now,
	}
	v, err := s.port.Ask(req, now)
	if err != nil {
		return approvaldim.Verdict{Code: approvaldim.CodeApprovalRefInvalid, Detail: "REQUEST_MALFORMED",
			ApprovalRef: req.RequestID}
	}
	if !v.Allowed {
		return v
	}
	if err := approvalqueue.WriteRequest(s.root, approvalqueue.Request{
		RequestID: req.RequestID, TurnID: req.TurnID, UserID: req.UserID, Mount: req.Mount,
		Method: req.Method, ParamsDigest: req.ParamsDigest, SideEffect: req.SideEffect,
		Reason: req.Reason, CreatedAt: req.CreatedAt, Deadline: req.Deadline,
	}); err != nil {
		return approvaldim.Verdict{Code: approvaldim.CodeApprovalUnavailable, Detail: "APPROVAL_QUEUE_UNWRITABLE",
			ApprovalRef: req.RequestID}
	}
	return v
}

// await 等回执并取裁决。回执签名验不过即拒；请求过期即 `Expire` 结案；等待超时即"没批"。
func (s *approvalSvc) await(ref string) approvaldim.Verdict {
	req, err := approvalqueue.ReadRequest(s.root, ref)
	if err != nil {
		return approvaldim.Verdict{Code: approvaldim.CodeApprovalRefInvalid, Detail: "REQUEST_FILE_MISSING",
			ApprovalRef: ref}
	}
	until := time.Now().Add(ApprovalWait)
	for {
		now := time.Now()
		if d, err := approvalqueue.ReadDecision(s.root, ref); err == nil {
			pub, ok := s.approverPub(d.Approver)
			if !ok {
				return approvaldim.Verdict{Code: approvaldim.CodeApprovalRefInvalid,
					Detail: "APPROVER_UNKNOWN", ApprovalRef: ref}
			}
			if !approvalqueue.Verify(pub, d) {
				return approvaldim.Verdict{Code: approvaldim.CodeApprovalRefInvalid,
					Detail: "RESPONSE_SIG_INVALID", ApprovalRef: ref}
			}
			return s.port.Resolve(ref, approvaldim.Response{
				RequestID: d.RequestID, Decision: d.Decision, Approver: d.Approver,
				DecidedAt: d.DecidedAt, Sig: d.Sig,
			})
		}
		if !now.Before(req.Deadline) {
			return s.expire(ref, now)
		}
		if !now.Before(until) {
			return approvaldim.Verdict{Code: approvaldim.CodeApprovalTimeout,
				Detail: "APPROVAL_WAIT_TIMEOUT", ApprovalRef: ref}
		}
		time.Sleep(approvalPoll)
	}
}

// expire 把过期的请求按超时结案，并取回结论（保证链上有 `approval/timed_out`）。
func (s *approvalSvc) expire(ref string, now time.Time) approvaldim.Verdict {
	for _, v := range s.port.Expire(now) {
		if v.ApprovalRef == ref {
			return v
		}
	}
	if _, v, _, ok := s.port.Lookup(ref); ok {
		return v
	}
	return approvaldim.Verdict{Code: approvaldim.CodeApprovalTimeout, Detail: "ASK_EXPIRED", ApprovalRef: ref}
}

// verifyActuate 在执行前后都用同一个入口复核：`approval_ref` 必须属于本挂载点、本动作，且仍可复用。
func (s *approvalSvc) verifyActuate(ref, paramsDigest string) approvaldim.Verdict {
	return s.gate.ActuatePreExecute(ref, approvalgate.Action{
		Method: "actuate", ParamsDigest: paramsDigest, SideEffect: audit.SideEffectStateChange,
	}, time.Now())
}

// approverPub 按名字取注册公钥；每次重读注册表，管理面加了审批人不用重启 Hub。
func (s *approvalSvc) approverPub(name string) (ed25519.PublicKey, bool) {
	m, err := approvalqueue.LoadApprovers(s.approvers)
	if err != nil {
		return nil, false
	}
	pub, ok := m[name]
	return pub, ok
}

// Pending 返回在途请求数（运维与门禁用）。
func (s *approvalSvc) Pending() int { return s.port.Pending() }

// requestID 是审批请求号的构造：`ap-<turn_id>-<slot>`。
// 用回合号而不是随机值：重连重发同一回合时命中同一请求（幂等键与请求号同源）。
func requestID(turnID, slot string) string { return "ap-" + turnID + "-" + slot }

// ensureQueueDirs 建队列目录（启动时一次；缺目录时审批人看不到在途请求，属可观测性缺陷）。
func (s *approvalSvc) ensureQueueDirs() error {
	for _, d := range []string{approvalqueue.DirRequests, approvalqueue.DirDecisions} {
		if err := os.MkdirAll(filepath.Join(s.root, d), 0o755); err != nil {
			return err
		}
	}
	return nil
}
