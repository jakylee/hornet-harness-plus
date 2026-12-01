package hubsvc

// grantforce.go 是 S35（D-166/D-167）的**授予面判定**：T21-A 先做影子（只记账），
// T21-B 把同一条判定接上闸门（不覆盖即拒）。
//
// 判定本身没变，变的是"判完之后做什么"：影子期返回值只用于断言，强制期返回值就是
// 准入结论。这样两步之间不需要重写判据，也就不会出现"影子验的口径"与"闸门用的口径"
// 两份实现。
//
// 四条口径必须写在代码里，否则这份实现会被读成"用户级授权已经生效"：
//
//  1. **空授予面放行 + 记账**（S35）。场景没有声明授予面（`grant.allow` 为空）时，
//     不把"没声明"当成"禁止"——向后兼容优先。此时只记一条 `grant_surface_absent`
//     性质的说明（每会话一次，不是每个动作一条，否则链会被噪声淹掉），照常执行。
//  2. **判覆盖，且两侧都判**（`hbs/8` 起）。设备级回答"这台机器能给什么"，用户级回答
//     "这个人在本会话里还能拿什么"——用户级只有在 `intent` 的用户自证验过之后才有值
//     （`selfAssertUser` 的落点），所以这里判的是"验签后的主体"，不是信封里声明的字符串。
//     用户级未声明（P3）时不判；判了就必须两侧都覆盖。文档与对外表述禁止因此声称
//     "已授权"：覆盖 ≠ 已授权，授权仍需 `effective_caps`/redline 那一层。
//  3. **广播按旁观角色判**。旁观者收到别人的回合，靠的是旁观角色（`observe`）被授予，
//     不是靠"某个动作能力"被授予；判错对象会让"能看"与"能做"混成一件事。
//  4. **拒要有拒的凭据**。派发被拒落 `tool/denied{code:CAP_DENIED, detail:GRANT_SURFACE_NOT_COVERING}`，
//     被过滤的旁观者落 `session/degraded{reason:broadcast_filtered}` 并计入
//     `broadcast/delivered.filtered`——只数"少了几个"而说不清"少了谁"，事后无法对账。
//
// 查询授予面的入口是 `Session.Granted()` / `Session.ObserveGranted()`（T13 算好、
// `contract/plan.push` 下发的同一份结论），不在这里重算——重算等于造第二个事实源。

import (
	"strings"

	"github.com/jakylee/hornet-harness-plus/internal/basecopy/l1/audit"
)

// 判定结果的常量（`detail`/`reason` 级，不进 `hbs/8` 码表）。
const (
	// GrantShadowMismatchReason 是"授予面未声明"的说明原因值（`session/degraded.reason`）。
	GrantShadowMismatchReason = "grant_shadow_mismatch"
	// GrantDetailSurfaceAbsent 表示"场景根本没声明授予面"，与"声明了但没覆盖"要分开：
	// 前者是配置缺省，后者才是真差异。
	GrantDetailSurfaceAbsent = "grant_surface_absent"
	// BroadcastShadowSlot 是广播扇出的 slot 名（不是能力 id，扇出没有能力 id）。
	BroadcastShadowSlot = "broadcast"
	// BroadcastFilteredReason 是被授予面过滤掉一个旁观者时的降级原因。
	BroadcastFilteredReason = "broadcast_filtered"
	// BroadcastFanoutExceededReason 是"扇出目标数超过 `perf.max_fanout`、整次扇出被拒"时的
	// 降级原因（Q-P19-5 ①）。与 `broadcast_filtered` 分开：一个是"没人有权看"，
	// 一个是"人太多，按上限一个都不发"。
	BroadcastFanoutExceededReason = "broadcast_fanout_exceeded"
	// GrantDeniedCode 是派发被授予面拒绝时的 `tool/denied.code`。复用 `CAP_DENIED` 而不新造
	// `GRANT_DENIED`：§14.3 的错误码前缀是闭集，`CAP_` 已经承担"授权层拒绝"，新造前缀
	// 等于为一个拒法扩一族码，而 `detail` 足以区分是"授予面不覆盖"还是"令牌越 scope"。
	GrantDeniedCode = "CAP_DENIED"
	// GrantDeniedDetail 是派发被授予面拒绝时的 `tool/denied.detail`。
	GrantDeniedDetail = "GRANT_SURFACE_NOT_COVERING"
)

// grantDeclared 判本场景是否声明了授予面（`grant.allow` 非空）。
//
// 判"是否声明"与判"声明了什么"必须分开：前者决定"要不要按授予面判"，后者决定"覆盖
// 不覆盖"。把两者混在一起，空场景就会被读成"什么都不许"，与新场景的默认行为相反。
func (a *Authenticator) grantDeclared() bool {
	for _, id := range a.grantAllow {
		if strings.TrimSpace(id) != "" {
			return true
		}
	}
	return false
}

// markObserve / clearObserve / observeOf 维护"session → 是否被授予旁观角色"。
//
// 广播扇出拿到的是 session id（订阅表里只有 id），不是会话对象；判"这个人能不能看"
// 需要这张表。missing 与 false 必须分开返回：直连 registry 的假订阅者不在表里，
// 那种情况**不判**（不判 ≠ 未授予）。
func (a *Authenticator) markObserve(id string, granted bool) {
	if a.obsGrant == nil {
		return
	}
	a.obsMu.Lock()
	defer a.obsMu.Unlock()
	a.obsGrant[id] = granted
}

func (a *Authenticator) clearObserve(id string) {
	if a.obsGrant == nil {
		return
	}
	a.obsMu.Lock()
	defer a.obsMu.Unlock()
	delete(a.obsGrant, id)
}

func (a *Authenticator) observeOf(id string) (granted, present bool) {
	if a.obsGrant == nil {
		return false, false
	}
	a.obsMu.Lock()
	defer a.obsMu.Unlock()
	g, ok := a.obsGrant[id]
	return g, ok
}

// grantCovers 判授予面是否覆盖某个能力 id。
//
// 传空 id 一律不覆盖：空 id 无法被任何清单"包含"，把它当覆盖会让判据在缺值时恒真。
func grantCovers(granted []string, capID string) bool {
	capID = strings.TrimSpace(capID)
	if capID == "" {
		return false
	}
	for _, id := range granted {
		if strings.TrimSpace(id) == capID {
			return true
		}
	}
	return false
}

// grantGate 在派发前判授予面覆盖，返回"是否准入"（T21-B 起这个返回值就是闸门）。
//
// 未声明授予面 → 放行（每会话记一次说明，不是每动作一条）；已声明且覆盖 → 放行；
// 已声明但不覆盖 → 返回 false，**不在这里写 `tool/denied`**：拒绝的落点带 `slot`/`user_id`，
// 而这些只有调用方手上才有（广播连 slot 都不是 `tool/*` 语义）。判据与凭据分开写，
// 才不会出现"两处各写一份拒绝、字段还不一致"。
func (l *turnLoop) grantGate(turnID, slot, capID string) bool {
	if !l.a.grantDeclared() {
		// 场景没声明授予面：放行 + 每会话记一次（不是每动作记一次）。
		if !l.grantAbsentNoted {
			l.grantAbsentNoted = true
			l.a.event(audit.TypeSessionDegraded, l.sess.DeviceID(), l.sess.ID(), "", map[string]any{
				"reason": GrantShadowMismatchReason, "slot": slot, "capability_id": capID,
				"detail": GrantDetailSurfaceAbsent, "turn_id": turnID,
			})
		}
		return true
	}
	if !grantCovers(l.sess.Granted(), capID) {
		return false
	}
	// `hbs/8`：用户级是**第二道**，与设备级取交集。未声明用户级（P3）不判；
	// 已声明则不覆盖即拒，detail 与设备级分开，便于归因到"哪一侧"。
	userCaps, declared := l.sess.UserGrant()
	if !declared {
		return true
	}
	if grantCovers(userCaps, capID) {
		return true
	}
	l.noteUserMismatch(slot, capID, turnID)
	return false
}

// noteUserMismatch 记一条"用户级不覆盖"的账（每会话每能力一次）。
//
// 与设备级的 `grant_shadow_mismatch` 分开记：同一个 `CAP_DENIED` 可能来自两侧，
// 事后对账必须能看出是哪一侧拦的，否则"设备给不了"与"这个人不该拿"分不开。
func (l *turnLoop) noteUserMismatch(slot, capID, turnID string) {
	if !l.a.noteUserSurface(l.sess.ID() + "|mismatch|" + capID) {
		return
	}
	l.a.event(audit.TypeSessionDegraded, l.sess.DeviceID(), l.sess.ID(), "", map[string]any{
		"reason": ReasonGrantUserMismatch, "slot": slot, "capability_id": capID,
		"detail": GrantUserDeniedDetail, "turn_id": turnID,
	})
}
