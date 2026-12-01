// Package approvalpolicy 实现 P7.4 的审批策略要素（《权威方案》§10.4 契约要素表）：
// `allow_scope` 有效期与范围、代理字段、幂等键形态、超时方向。
//
// 分工：契约字段与裁决取值在 `approvaldim`（P7.1 定义，唯一事实源）；
// 运行期端口（Ask/Resolve/Expire 与入链）在 `approvalport`；本包只回答
// “一次已批准的范围还能不能用、代理是否成立、幂等键是否成形”这类**使用侧**问题。
package approvalpolicy

import (
	"strings"
	"time"

	"github.com/jakylee/hornet-harness-plus/internal/basecopy/l1/approvaldim"
)

// 结论码沿用 `approvaldim` 的既有码；`Detail` 是本包的使用侧归类。
const (
	DetailScopeExpired       = "SCOPE_EXPIRED"
	DetailScopeWithoutTTL    = "SCOPE_WITHOUT_TTL"
	DetailScopeEmpty         = "SCOPE_EMPTY"
	DetailScopeCapMiss       = "SCOPE_CAP_MISS"
	DetailScopeAmountExceed  = "SCOPE_AMOUNT_EXCEEDED"
	DetailIdempotencyMissing = "IDEMPOTENCY_KEY_MISSING"
	DetailDeadlineMissing    = "DEADLINE_MISSING"
)

// Grant 是一次 `allow_scope` 批准形成的可复用授权：范围 + 生效时刻（= `decided_at`）。
//
// 有效期从**裁决时刻**起算而不是从首次使用起算：否则一次批准可被无限续用，
// “到期自动失效、需重新审批”就落不住。
type Grant struct {
	Scope     approvaldim.Scope
	Approver  string
	DecidedAt time.Time
}

// Valid 判断授权在 now 是否仍生效（有效期是硬边界：`now` 等于到期时刻即已失效）。
func (g Grant) Valid(now time.Time) (bool, string) {
	if g.Scope.TTL <= 0 {
		return false, DetailScopeWithoutTTL
	}
	if now.Sub(g.DecidedAt) >= time.Duration(g.Scope.TTL)*time.Second {
		return false, DetailScopeExpired
	}
	if len(g.Scope.Caps) == 0 {
		return false, DetailScopeEmpty
	}
	return true, ""
}

// Allows 判断某个能力（可带金额）是否落在授权范围内。
// 空 `caps` 等于零能力（与 `tokenscope` 的空 scope 同口径），不解释为“全部”。
func (g Grant) Allows(cap string, amount *int64) (bool, string) {
	if len(g.Scope.Caps) == 0 {
		return false, DetailScopeEmpty
	}
	ok := false
	for _, c := range g.Scope.Caps {
		if c == cap {
			ok = true
			break
		}
	}
	if !ok {
		return false, DetailScopeCapMiss
	}
	if g.Scope.MaxAmount != nil && amount != nil && *amount > *g.Scope.MaxAmount {
		return false, DetailScopeAmountExceed
	}
	return true, ""
}

// Usable 是“有效期 + 范围”一次判定，顺序为 有效期 → 能力 → 金额。
func (g Grant) Usable(now time.Time, cap string, amount *int64) (bool, string) {
	if ok, d := g.Valid(now); !ok {
		return false, d
	}
	return g.Allows(cap, amount)
}

// IsProxy 判断这次响应是否由代理人给出（`approver_hint` 指定的审批人之外的人裁决）。
// 谁可代理由插件策略实现；基座只提供字段并把它记成独立事件（§10.4 代理审批行）。
func IsProxy(req approvaldim.Request, resp approvaldim.Response) bool {
	hint := strings.TrimSpace(req.ApproverHint)
	if hint == "" {
		return false
	}
	return strings.TrimSpace(resp.Approver) != hint
}

// RequireIdempotencyKey 规范并校验幂等键：要求审批的请求必须带键，
// 否则“多裁决者并发先到先得”无从成立。
func RequireIdempotencyKey(req approvaldim.Request) (string, error) {
	k := strings.TrimSpace(req.IdempotencyKey)
	if k == "" && approvaldim.RequiresApproval(req.SideEffect) {
		return "", &approvaldim.Error{Code: "PROTO_BAD_REQUEST", Detail: DetailIdempotencyMissing}
	}
	return k, nil
}

// RequireDeadline 校验截止时刻：超时默认 `ask → deny`，无截止时刻就没有“超时”，
// 请求会永久挂起，因此要求审批的请求必须带 `deadline`。
func RequireDeadline(req approvaldim.Request) error {
	if req.Deadline.IsZero() && approvaldim.RequiresApproval(req.SideEffect) {
		return &approvaldim.Error{Code: "PROTO_BAD_REQUEST", Detail: DetailDeadlineMissing}
	}
	return nil
}

// NormalizeCaps 规范 `allow_scope.caps`：去空白、去重、字典序。
// 这是**入向量**前的保守归一，不改变“精确匹配”口径（不做前缀或大小写折叠）。
func NormalizeCaps(caps []string) []string {
	seen := map[string]bool{}
	out := make([]string, 0, len(caps))
	for _, c := range caps {
		t := strings.TrimSpace(c)
		if t == "" || seen[t] {
			continue
		}
		seen[t] = true
		out = append(out, t)
	}
	sortStrings(out)
	return out
}

func sortStrings(s []string) {
	for i := 1; i < len(s); i++ {
		for j := i; j > 0 && s[j] < s[j-1]; j-- {
			s[j], s[j-1] = s[j-1], s[j]
		}
	}
}
