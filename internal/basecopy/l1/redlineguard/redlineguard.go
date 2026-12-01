// Package redlineguard 实现 P11.4 动作②：I-DOWN 五项红线永不下沉的**单一判定点**
// （《权威方案》§5.7「下沉红线」表与图 5-2、§14.3「`OFFLOAD_REDLINE_VIOLATION` 不可重试」）。
//
// 结论前置：**红线是"谁拥有权力"的问题，不是"谁更快"的问题**。事实源写入、审批裁决、
// 信任根与密钥、契约对账、计量裁决这五件事，一旦允许端侧执行，单写者、人类确认、
// 信任锚、能力面与费用控制就同时失去唯一落点。所以它们在构建期就不允许被绑定到 `host:node`，
// 运行期越界帧一律拒收、写审计、**不可重试**。
//
// 四条判定：
//
//  1. **五项封闭**：`fact_append`/`approval_judge`/`trust_root`/`contract_recon`/`budget_judge`；
//     判据是"这件事属于这五项"，不是"这台设备恰好做不到"。
//  2. **构建期拒绑定**：`CheckBinding` 对 `host:node` 的五项绑定直接 `CONFIG_FORBIDDEN`——
//     等到运行期才拒，等于错误已经进了部署。
//  3. **运行期拒帧 + 审计**：`Reject` 返回 `OFFLOAD_REDLINE_VIOLATION` 且 `Retryable=false`，
//     并把越界帧摘要写进审计链（不落帧正文）。
//  4. **`actuate` 不在红线内**：它是"经 Hub 批准的受控执行"（§5.7 末段），
//     与治理下沉必须分开判定，否则要么误禁执行、要么放行治理。
//
// 边界：本包不派发、不执行、不改 pin 表；`nodeexec` 的派发判定引用本包，
// 保证"五项红线"只有一处定义（AGENTS §3 单一事实源）。
package redlineguard

import (
	"fmt"
	"sort"
	"strings"

	"github.com/jakylee/hornet-harness-plus/internal/basecopy/l1/audit"
	"github.com/jakylee/hornet-harness-plus/internal/basecopy/protocol/jcs"
)

// 五项红线（§5.7 表逐字，顺序与表一致）。
const (
	ZoneFactAppend    = "fact_append"    // 会话事实源写入（append event / 审计链）
	ZoneApprovalJudge = "approval_judge" // 审批裁决（approval 端口）
	ZoneTrustRoot     = "trust_root"    // 信任根 / 密钥（hub_pub pin、私钥、transcript 派生）
	ZoneContractRecon = "contract_recon" // 契约对账（catalog/contract ready、reconcile、回签）
	ZoneBudgetJudge   = "budget_judge"   // 计量裁决（三级配额、超限审批）
)

// HostNode / HostHub 是绑定归属（§15.1 `host` 取值域里与下沉相关的两项）。
const (
	HostNode = "node"
	HostHub  = "hub"
)

// 结论码：沿用 §14.3 已登记码。
const (
	CodeOffloadRedline = "OFFLOAD_REDLINE_VIOLATION"
	CodeConfigForbidden = "CONFIG_FORBIDDEN"
	CodeProtoBadRequest = "PROTO_BAD_REQUEST"
)

// 归类码（detail，不进 `hbs/8`）。
const (
	DetailBindingNode    = "OFFLOAD_REDLINE_BINDING"
	DetailFrameOffload   = "OFFLOAD_REDLINE_FRAME"
	DetailUnknownZone    = "OFFLOAD_REDLINE_UNKNOWN_ZONE"
	DetailMalformed      = "OFFLOAD_REDLINE_MALFORMED"
	DetailAuditFailed    = "OFFLOAD_REDLINE_AUDIT_FAILED"
	DetailZoneFromActor  = "OFFLOAD_REDLINE_ZONE_FROM_NODE"
)

// Zones 返回五项红线（顺序固定，供门禁逐项核对）。
func Zones() []string {
	return []string{ZoneFactAppend, ZoneApprovalJudge, ZoneTrustRoot, ZoneContractRecon, ZoneBudgetJudge}
}

// IsRedline 判断某 `kind` 是否属五项红线之一。判据是"这件事属于治理"，与设备能力无关。
func IsRedline(kind string) bool {
	for _, z := range Zones() {
		if z == kind {
			return true
		}
	}
	return false
}

// Error 是红线判定的拒绝形态。`Retryable` 恒 false：越红线不是"等一会儿再试"，
// 而是"这条路径本来就不该存在"（§14.3）。
type Error struct {
	Code   string
	Detail string
	Msg    string
}

func (e *Error) Error() string { return fmt.Sprintf("%s(%s): %s", e.Code, e.Detail, e.Msg) }

// Retryable 恒 false。
func (e *Error) Retryable() bool { return false }

func forbidden(detail, format string, args ...any) error {
	return &Error{Code: CodeConfigForbidden, Detail: detail, Msg: fmt.Sprintf(format, args...)}
}

func redline(detail, format string, args ...any) error {
	return &Error{Code: CodeOffloadRedline, Detail: detail, Msg: fmt.Sprintf(format, args...)}
}

// Binding 是一条"能力 → 执行归属"的绑定声明（构建期检查对象）。
type Binding struct {
	ID   string `json:"id"`
	Kind string `json:"kind"`
	Host string `json:"host"`
}

// CheckBinding 构建期判定：五项红线绑定到 `host:node` 一律拒；未知 host 亦拒。
func CheckBinding(b Binding) error {
	if strings.TrimSpace(b.Kind) == "" || strings.TrimSpace(b.Host) == "" {
		return forbidden(DetailMalformed, "绑定缺 kind/host（id=%q）", b.ID)
	}
	if b.Host != HostNode && b.Host != HostHub {
		return forbidden(DetailMalformed, "绑定 host=%q 不在 node|hub 内", b.Host)
	}
	if IsRedline(b.Kind) && b.Host == HostNode {
		return forbidden(DetailBindingNode,
			"红线 %q 绑定到 host:node（id=%q）：治理项永不下沉，构建期即拒（§5.7）", b.Kind, b.ID)
	}
	return nil
}

// CheckBindings 逐个检查绑定，并按 id 排序保证报错可复现。
func CheckBindings(list []Binding) error {
	sorted := make([]Binding, len(list))
	copy(sorted, list)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i].ID < sorted[j].ID })
	for _, b := range sorted {
		if err := CheckBinding(b); err != nil {
			return err
		}
	}
	return nil
}

// Frame 是一条运行期分派/回报帧的判定视图。
//
// `Actor` 是帧的来源方（`node`/`hub`）：治理区帧只能由 Hub 产生；
// `To` 是去向方：治理区帧去 node 视为下沉。
type Frame struct {
	Type     string `json:"type"`
	Kind     string `json:"kind"`
	Actor    string `json:"actor"`
	To       string `json:"to"`
	TurnID   string `json:"turn_id"`
	UserID   string `json:"user_id"`
	Session  string `json:"session"`
	SceneRef string `json:"scene_ref"`
}

// CheckFrame 运行期判定：治理项下沉到 node、或治理区帧来自 node，一律按越红线拒。
func CheckFrame(f Frame) error {
	if strings.TrimSpace(f.Type) == "" || strings.TrimSpace(f.Kind) == "" {
		return forbidden(DetailMalformed, "帧缺 type/kind")
	}
	if !IsRedline(f.Kind) {
		return nil
	}
	if f.To == HostNode {
		return redline(DetailFrameOffload,
			"治理项 %q 被分派到 node（type=%q）：越红线即越界（§5.7）", f.Kind, f.Type)
	}
	if f.Actor == HostNode {
		return redline(DetailZoneFromActor,
			"治理项 %q 的帧来自 node（type=%q）：治理区只允许 Hub 产生", f.Kind, f.Type)
	}
	return nil
}

// Reject 判定并落审计：越红线即写一条 `config/forbidden` 记录（只记帧摘要，不落正文），
// 返回 `ErrAuditFailed` 时调用方仍必须以拒收处理（fail-closed，不因审计失败放行）。
//
// 返回的摘要可与 `CheckFrame` 的错误一同交审计/日志；未越线时返回空串与 nil。
func Reject(chain *audit.Chain, f Frame, ts int64) (string, error) {
	if err := CheckFrame(f); err != nil {
		if chain == nil {
			return "", err
		}
		digest, aerr := audit.PayloadDigest(map[string]any{
			"type": f.Type, "kind": f.Kind, "actor": f.Actor, "to": f.To,
		})
		if aerr != nil {
			return "", &Error{Code: CodeProtoBadRequest, Detail: DetailAuditFailed, Msg: aerr.Error()}
		}
		_, aerr = chain.Append(audit.Record{
			Type: audit.TypeConfigForbidden, Actor: f.Actor, Session: f.Session, Ts: ts,
			PayloadDigest: digest, SceneRef: f.SceneRef, UserID: f.UserID,
		})
		if aerr != nil {
			return "", &Error{Code: CodeProtoBadRequest, Detail: DetailAuditFailed, Msg: aerr.Error()}
		}
		return digest, err
	}
	return "", nil
}

// AllowedOn 判断某个 `kind` 是否允许出现在 `host` 上（供派发与绑定共用同一判定）。
func AllowedOn(kind, host string) bool {
	if !IsRedline(kind) {
		return host == HostNode || host == HostHub
	}
	return host == HostHub
}

// FrameDigest 返回帧判定视图的摘要（便于门禁把"同一条越界尝试"两次判定对齐）。
func FrameDigest(f Frame) (string, error) {
	sum, err := jcs.Hash(f)
	if err != nil {
		return "", forbidden(DetailMalformed, "帧无法规范化：%v", err)
	}
	return fmt.Sprintf("sha256:%x", sum), nil
}
