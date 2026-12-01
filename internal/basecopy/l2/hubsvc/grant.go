package hubsvc

// grant.go 是 T13（S33）的授权面最小闭环：把"场景允许什么 ∩ 设备声明什么"
// 算成一份**设备级授予面**，在 `contract/plan` 的 `push` 字段下发，并落进
// `contract/ready` 的载荷。
//
// 三条边界必须先说清，否则这份代码会被读成"授权已经做完"：
//
//  1. **这是设备级、不是用户级**。契约五步发生在握手之后、`intent` 之前，
//     此时本进程还没有用户身份（I-USER：用户身份逐 `intent` 自证）。因此
//     `granted_caps_by_user` 仍然为空，授予面落在 `push`；把设备授予面
//     写成"某用户被允许"就是伪造事实。
//  2. **H11 未闭**。同场景广播的收件人范围**仍然**由"是否入网 + 是否在同一
//     Hub"决定（D-150），本文件不下发、也不收缩广播订阅表。所以文档与对外
//     表述里**禁止**出现"已授权""已鉴权"这类词，只能说"授予面已上报，
//     强制点未落地"。
//  3. **只做声明级判定**。端侧拿不到授予面时不自行降级（它不认这份清单），
//     Hub 侧也不按授予面拒派发——本步只回答"这份声明是否被场景认可"，
//     并把它变成链上一个可复算的锚点。
//
// 观旁（旁观）另加一道场景门槛：端侧用一条专门的能力声明"我要看别人的回合"，
// 场景没声明允许就不授予（并留痕）。这条也不是强制——广播扇出未按它过滤。

import (
	"sort"
	"strings"

	"github.com/jakylee/hornet-harness-plus/internal/basecopy/l1/capability"
)

// GrantSourceSceneAllowCapNodeDeclare 是授予面的来源口径（进 `contract/ready` 载荷）。
const GrantSourceSceneAllowCapNodeDeclare = "scene_allow_cap_node_declare"

// 未授予的两类原因（`detail` 级，不进 `hbs/8` 码表）。
const (
	GrantDenyNotInSceneAllow   = "not_in_scene_allow"
	GrantDenyObserveNotAllowed = "observe_not_allowed"
	GrantDenyObserveCapAbsent  = "observe_cap_not_declared"
)

// grantOutcome 是一次授予判定。
type grantOutcome struct {
	// Granted 是被授予的能力 id（有序、去重）：场景 allow 与设备声明的交集。
	Granted []string
	// Observe 表示"旁观者角色"被授予（需要场景允许 + 端侧声明 + 在 allow 内）。
	Observe bool
	// Denied 是未授予项及其原因，形如 `<id>:<reason>`（有序）。
	// 为什么把"未授予"也记下来：只记授予面时，"设备声明了但没给"与"设备没声明"
	// 在链上长得一模一样，事后无法回答"它为什么看不到/做不到"。
	Denied []string
}

// computeGrant 算授予面。
//
// `sceneAllow` 是场景声明的可授予能力 id 集（空表示**不授予任何能力**——fail-closed，
// 与 `settings.tools.allow` 为空即不派发同一口径）；`observeAllowed` 是场景是否允许旁观；
// `observeCapID` 是"我是旁观者"那条能力声明的 id（空表示本场景没有这种角色）。
func computeGrant(sceneAllow []string, caps []capability.Capability, observeAllowed bool, observeCapID string) grantOutcome {
	allow := map[string]bool{}
	for _, id := range sceneAllow {
		if id = strings.TrimSpace(id); id != "" {
			allow[id] = true
		}
	}
	observeCapID = strings.TrimSpace(observeCapID)

	out := grantOutcome{Granted: []string{}, Denied: []string{}}
	seen := map[string]bool{}
	observeDeclared := false
	for _, c := range caps {
		id := strings.TrimSpace(c.ID)
		if id == "" || seen[id] {
			continue
		}
		seen[id] = true
		if observeCapID != "" && id == observeCapID {
			observeDeclared = true
		}
		if !allow[id] {
			out.Denied = append(out.Denied, id+":"+GrantDenyNotInSceneAllow)
			continue
		}
		out.Granted = append(out.Granted, id)
	}
	sort.Strings(out.Granted)
	sort.Strings(out.Denied)

	// 旁观角色的三档判定。为什么"声明了但场景不许"要单独记一条：这与"场景根本没
	// 定义这个角色"是两件事，前者是拒绝，后者是未定义。
	if observeCapID != "" {
		switch {
		case !observeDeclared:
			out.Denied = append(out.Denied, observeCapID+":"+GrantDenyObserveCapAbsent)
		case !observeAllowed:
			// 场景不许旁观即整条不授予：无论 allow 是否含它，拒绝都覆盖 allow 的结论。
			// 同一 id 只留一条原因（先删 allow 判过的那条），免得链上出现"两个理由"。
			out.Granted = removeID(out.Granted, observeCapID)
			out.Denied = removeID(out.Denied, observeCapID+":"+GrantDenyNotInSceneAllow)
			out.Denied = append(out.Denied, observeCapID+":"+GrantDenyObserveNotAllowed)
		default:
			// 声明了、场景允许、且仍在 allow 内才算授予。
			out.Observe = allow[observeCapID]
		}
		sort.Strings(out.Denied)
	}
	return out
}

// removeID 按元素整值删除（授予面用 id，未授予项用 `id:reason`，两种都按整值比）。
func removeID(items []string, drop string) []string {
	out := items[:0]
	for _, it := range items {
		if it != drop {
			out = append(out, it)
		}
	}
	return out
}
