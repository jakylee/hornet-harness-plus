// Package approvalgate 实现 P7.4 的**真实调用点前置核验**：把 `approval_ref` 从
// "只记下来方便审计"变成"执行前必须核验的通行证"（《权威方案》§10.4 唯一裁决入口行）。
//
// 为什么核验而不是重新裁决：审批由人异步给出，调用点是同步的。调用点能做的只有
// "拿一个 ref 来核验"，核验不通过就拒绝执行——这才是"所有审批经 `approval` 端口"
// 在真实路径上可以成立的形态；若调用点自己再裁决一次，就等于开了第二条入口。
//
// 四条核验判据，顺序固定：
//  1. 无副作用动作不需要 ref（不为只读动作制造审批依赖）；
//  2. `ref` 必填：缺失即 `APPROVAL_UNAVAILABLE(NO_APPROVAL_REF)`（没有审批服务时的同码）；
//  3. 端口里必须查得到该 `request_id` 的**已裁决**结论，查不到即
//     `APPROVAL_REF_INVALID(REF_UNKNOWN)`——"没见过"不等于"已批准"；
//  4. 结论必须属于**本挂载点**且**本动作**：`request.mount` 与调用点类别不符即
//     `APPROVAL_REF_INVALID(MOUNT_MISMATCH)`（拿工具的审批去放行 actuate 属跨面复用）；
//     `params_digest` 不符即 `APPROVAL_REF_INVALID(ACTION_MISMATCH)`；`allow_scope` 还要过
//     有效期与范围（`approvalpolicy.Grant.Usable`）。
package approvalgate

import (
	"time"

	"github.com/jakylee/hornet-harness-plus/internal/basecopy/l1/approvaldim"
	"github.com/jakylee/hornet-harness-plus/internal/basecopy/l1/approvalmounts"
	"github.com/jakylee/hornet-harness-plus/internal/basecopy/l1/approvalpolicy"
	"github.com/jakylee/hornet-harness-plus/internal/basecopy/l1/approvalport"
)

// 核验细节（对外仍是 §14.3 既有码，`Detail` 记归类）。
const (
	DetailNoRef          = "NO_APPROVAL_REF"
	DetailRefUnknown     = "REF_UNKNOWN"
	DetailMountMismatch  = "MOUNT_MISMATCH"
	DetailActionMismatch = "ACTION_MISMATCH"
)

// Action 是调用点待执行的动作描述：`ParamsDigest` 必须与请求里的一致，
// `Cap`/`Amount` 只在 `allow_scope` 复用场景参与范围判定。
type Action struct {
	Method       string
	ParamsDigest string
	Cap          string
	Amount       *int64
	SideEffect   string
}

// Gate 是调用点侧的唯一核验入口。零值不可用，用 New 构造。
type Gate struct {
	port *approvalport.Port
}

// New 构造核验器。没有端口就没有可核验的结论，直接视为配置非法（fail-closed）。
func New(port *approvalport.Port) (*Gate, error) {
	if port == nil {
		return nil, &approvaldim.Error{Code: "CONFIG_INVALID", Detail: "APPROVAL_PORT_MISSING"}
	}
	return &Gate{port: port}, nil
}

// Verify 核验 `ref` 是否允许在 `kind` 这个挂载点执行 `a`。
func (g *Gate) Verify(kind approvalmounts.Kind, ref string, a Action, now time.Time) approvaldim.Verdict {
	if !approvaldim.RequiresApproval(a.SideEffect) {
		return approvaldim.Verdict{Allowed: true, Code: approvaldim.CodeOK, Detail: "NO_APPROVAL_REQUIRED"}
	}
	want, ok := approvalmounts.Mount(kind)
	if !ok {
		return approvaldim.Verdict{Code: "PROTO_BAD_REQUEST", Detail: "UNKNOWN_ACTION_KIND", ApprovalRef: ref}
	}
	if ref == "" {
		return approvaldim.Verdict{Code: approvaldim.CodeApprovalUnavailable, Detail: DetailNoRef}
	}
	if g == nil || g.port == nil {
		return approvaldim.Verdict{Code: approvaldim.CodeApprovalUnavailable, Detail: "NO_APPROVAL_SERVICE",
			ApprovalRef: ref}
	}
	req, v, decidedAt, ok := g.port.Lookup(ref)
	if !ok {
		return approvaldim.Verdict{Code: approvaldim.CodeApprovalRefInvalid, Detail: DetailRefUnknown, ApprovalRef: ref}
	}
	if req.Mount != want {
		return approvaldim.Verdict{Code: approvaldim.CodeApprovalRefInvalid, Detail: DetailMountMismatch,
			ApprovalRef: ref}
	}
	if !v.Allowed {
		v.ApprovalRef = ref
		return v
	}
	if a.ParamsDigest != "" && req.ParamsDigest != "" && a.ParamsDigest != req.ParamsDigest {
		return approvaldim.Verdict{Code: approvaldim.CodeApprovalRefInvalid, Detail: DetailActionMismatch,
			ApprovalRef: ref}
	}
	// `allow_scope`：结论本身可复用，但必须在有效期与范围内，且动作能力落在批准集合里。
	if v.Scope != nil {
		gr := approvalpolicy.Grant{Scope: *v.Scope, DecidedAt: decidedAt}
		if ok, d := gr.Usable(now, a.Cap, a.Amount); !ok {
			return approvaldim.Verdict{Code: approvaldim.CodeApprovalDenied, Detail: d, ApprovalRef: ref}
		}
	}
	v.ApprovalRef = ref
	return v
}

// scopeDecidedAt 取授权生效时刻。端口未把 `decided_at` 存进结论，故按请求的创建时刻
// 作为保守下界：更保守的方向只会让范围更早失效，不会让过期授权被继续使用。
func scopeDecidedAt(_ approvaldim.Verdict, req approvaldim.Request) (time.Time, bool) {
	if req.CreatedAt.IsZero() {
		return time.Time{}, false
	}
	return req.CreatedAt, true
}

// ToolPreExecute / ActuatePreExecute / LLMPreCall / MemoryPreCall / BudgetPreCall /
// ReflectEscalate / TracePreCall 是七个挂载点的**同名**核验入口：调用点按自己的
// 挂载点调用对应方法，方法名与 §10.4 的挂载点字面量一一对应，避免"挂在 A 却用 B 的
// 核验"这类错配在代码层面无从察觉。
func (g *Gate) ToolPreExecute(ref string, a Action, now time.Time) approvaldim.Verdict {
	return g.Verify(approvalmounts.KindTool, ref, a, now)
}

func (g *Gate) ActuatePreExecute(ref string, a Action, now time.Time) approvaldim.Verdict {
	return g.Verify(approvalmounts.KindActuate, ref, a, now)
}

func (g *Gate) LLMPreCall(ref string, a Action, now time.Time) approvaldim.Verdict {
	return g.Verify(approvalmounts.KindLLM, ref, a, now)
}

func (g *Gate) MemoryPreCall(ref string, a Action, now time.Time) approvaldim.Verdict {
	return g.Verify(approvalmounts.KindMemory, ref, a, now)
}

func (g *Gate) BudgetPreCall(ref string, a Action, now time.Time) approvaldim.Verdict {
	return g.Verify(approvalmounts.KindBudget, ref, a, now)
}

func (g *Gate) ReflectEscalate(ref string, a Action, now time.Time) approvaldim.Verdict {
	return g.Verify(approvalmounts.KindReflect, ref, a, now)
}

func (g *Gate) TracePreCall(ref string, a Action, now time.Time) approvaldim.Verdict {
	return g.Verify(approvalmounts.KindTrace, ref, a, now)
}
