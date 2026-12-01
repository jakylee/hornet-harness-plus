// userassert.go 是 `hbs/8` 的用户自证与**用户级授予面**（《权威方案》§6.3、§7.2、§10.1/§10.2）。
//
// 本文件回答两个问题，且都只用**验签后的真值**：
//
//  1. 这一条 `intent` 是不是它声明的用户发的？→ `l.selfAssertUser` 走
//     `identity.SelfAssert`（声明钥验签、设备代签拒绝、跨用户识别、坏签名）；
//  2. 这个用户在本会话里**还能**用哪些能力？→ `grantedCapsByUser` = 设备级授予面 ∩
//     场景按用户声明的清单（`grant.by_user`）。
//
// 为什么必须换掉原来的做法：`Session.userID` 恒为空时（`auth.go` 的 `MarkAuthenticated`
// 传空串），任何"按用户重算授予面"的实现都只能拿信封里的 `user_id` 当真，那违反 I-USER
// （"不接受信封声明即信"），做出来是**看起来更强、实际可绕过**的闸门。自证之后才重算，
// 才是同一件事的两半。
//
// 三态（与 `grantforce.go` 的 `grantGate` 一一对应）：
//   - **未声明**：场景没有 `grant.by_user`（或该用户不在表里）→ 用户级不判，
//     按 P3 放行，并**每会话每用户只记一条** `grant_user_surface_absent`；
//   - **已声明**：用户级清单非空 → 强制点必须同时满足设备级 ∩ 用户级，缺一即 `CAP_DENIED`
//     （detail 用 `GRANT_USER_SURFACE_NOT_COVERING` 与设备级的 detail 分开，便于归因）；
//   - **声明为空清单**：与"未声明"同等对待（空清单不是"什么都不给"，否则一次手滑就把用户锁死）。
//
// 无自证（`user_sig` 缺席）的旧 `intent` 仍然放行：那是单用户本地部署的既有形态，
// 用户级不判、按会话记账；有自证但验不过则**直接拒**，不退化成放行。
package hubsvc

import (
	"errors"
	"sort"
	"time"

	"github.com/jakylee/hornet-harness-plus/internal/basecopy/l1/audit"
	"github.com/jakylee/hornet-harness-plus/internal/basecopy/l1/identity"
	"github.com/jakylee/hornet-harness-plus/internal/basecopy/l2/wire"
)

// 用户自证失败时的审计 reason（只进审计，不透出到错误码之外）。
const (
	// ReasonUserSelfAssertFailed 是一次自证判定失败（带 code/detail/actor）。
	ReasonUserSelfAssertFailed = "user_self_assert_failed"
	// ReasonGrantUserSurfaceAbsent 是"用户级授予面未声明、按 P3 放行"的记账点。
	ReasonGrantUserSurfaceAbsent = "grant_user_surface_absent"
	// ReasonGrantUserMismatch 是用户级不覆盖强制点时的记账点（与设备级 detail 分开）。
	ReasonGrantUserMismatch = "grant_user_mismatch"
	// ReasonSelfAssertStreak 是"连续自证失败到阈值、按退避结束本会话"的记账点（Q-P20-3）。
	//
	// 它与 ReasonUserSelfAssertFailed 分工：后者记**每一条**被拒的 intent（含 code/detail），
	// 前者只在"计数到阈值、会话因此结束"时记一条，带 `streak` 与 `backoff_until`。
	// 分开记的理由：单条被拒是常态（端侧 bug、密钥轮换中的一帧），连败到封才是事件。
	ReasonSelfAssertStreak = "intent_self_assert_streak"
)

// selfAssertOutcome 是自证判定的三态：**"继续跑回合"与"连接还能留"是两件事**，
// 布尔量把它们压成一个，必然有一半错——这正是 `Q-P20-3` 之前"单条坏签掐整条连接"的根因。
type selfAssertOutcome int

const (
	// selfAssertProceed：验过（或无自证按 P3），本回合照跑。
	selfAssertProceed selfAssertOutcome = iota
	// selfAssertRejected：只拒这一条（错误帧已发），连接保留，调用方丢帧继续读。
	selfAssertRejected
	// selfAssertStop：连败到阈值、已进退避，调用方必须结束本会话。
	selfAssertStop
)

// GrantUserDeniedDetail 是用户级不覆盖的对外 detail（`CAP_DENIED` 的细分，§7.2）。
const GrantUserDeniedDetail = "GRANT_USER_SURFACE_NOT_COVERING"

// DetailIntentParamsMismatch 是"签名核里的参数摘要与信封正文不一致"的审计细节。
//
// 这条判据的意义：签名覆盖的是 `intent_core`，正文不参与摘要就会留下"核签得漂亮、
// 正文随便换"的口子；Hub 收到后自己按同一公式重算，就能把口子堵死。
const DetailIntentParamsMismatch = "INTENT_PARAMS_MISMATCH"

// selfAssertUser 在回合开始前做一次用户自证，并据此重算本会话的用户级授予面。
//
// 返回 false 表示本回合已按错误收口（错误帧已发出），调用方必须立刻结束本回合。
//
// 处置口径（`Q-P20-3` 拍板②，v0.1.201）：**验不过只拒这一条，不掐连接**。
// 理由：判据只看"这条 intent 的签名材料"，它证明不了整条连接不可信——一个字节抖动、
// 一次端侧密钥轮换中的残帧，都不该把同一连接上后续合法回合一起带走。
// 代价是"同一条连接可以反复试签"，所以必须配一个代价：每次失败进 `Failures`（与握手失败
// **同一张表、同一阈值、同一退避窗口**，见 `authfail.go` 顶部的理由），
// 连续到阈值即按退避结束本会话——这才是"只拒该条 + 坏签计数退避"。
func (l *turnLoop) selfAssertUser(body map[string]any, intentID, text string) selfAssertOutcome {
	_, hasSig := body["user_sig"]
	if !hasSig {
		// P3：无自证 → 用户级不判。清掉上一回合可能残留的用户面，避免"用户 A 的自证
		// 决定了用户 B 的回合"这种跨回合串味。
		l.sess.SetUser("", nil, false)
		l.noteUserSurfaceAbsent("", "")
		return selfAssertProceed
	}
	// 自证存在即必须成立：缺字段、方法不符、参数摘要对不上，一律拒，不回落放行。
	declared, _ := body["user_id"].(string)
	method, _ := body["method"].(string)
	if method != wire.IntentMethodTurn || declared == "" {
		l.reject(identity.CodeBadRequest, identity.DetailCoreIncomplete)
		return l.noteSelfAssertReject(intentID, identity.CodeBadRequest, identity.DetailCoreIncomplete)
	}
	if digest, _ := body["params_digest"].(string); digest == "" {
		l.reject(identity.CodeBadRequest, identity.DetailCoreIncomplete)
		return l.noteSelfAssertReject(intentID, identity.CodeBadRequest, identity.DetailCoreIncomplete)
	} else if want, err := wire.IntentParamsDigest(text); err != nil || want != digest {
		l.a.event(audit.TypeSessionDegraded, l.sess.DeviceID(), l.sess.ID(), "", map[string]any{
			"reason": ReasonUserSelfAssertFailed,
			"code":   identity.CodeBadRequest,
			"detail": DetailIntentParamsMismatch,
		})
		l.reject(identity.CodeBadRequest, DetailIntentParamsMismatch)
		return l.noteSelfAssertReject(intentID, identity.CodeBadRequest, DetailIntentParamsMismatch)
	}
	actor, ierr := identity.SelfAssert(body, identity.Options{
		Pinned:  l.a.users,
		NodePub: l.sess.NodePub(),
	})
	if ierr != nil {
		// 自证失败即拒：`Code` 可外发，`Detail`/`Actor` 只进审计（§10.1）。
		// 取不到 `*identity.Error` 时按坏签名处置（最保守的对外码），不编造 detail 以外的东西。
		var ier *identity.Error
		if !errors.As(ierr, &ier) {
			ier = &identity.Error{Code: identity.CodeAuthFailed, Detail: identity.DetailBadSignature}
		}
		l.a.event(audit.TypeSessionDegraded, l.sess.DeviceID(), l.sess.ID(), "", map[string]any{
			"reason": ReasonUserSelfAssertFailed,
			"code":   ier.Code,
			"detail": ier.Detail,
			"actor":  ier.Actor,
			"intent": intentID,
		})
		l.reject(ier.Code, ier.Detail)
		return l.noteSelfAssertReject(intentID, ier.Code, ier.Detail)
	}
	// 验签成立：连续失败计数归零（与握手成功同一个口径，见 `authfail.go` 的 `Succeed`）。
	// 不归零的后果很具体：一台偶发残帧的机器会在第 N 个"累计"失败上被封，而不是"连续"。
	l.selfAssertFails = 0
	if l.a.fails != nil {
		l.a.fails.Succeed(deviceBackoffKey(l.sess.DeviceID()))
	}
	// 验签成立：本回合的归属主体换成**断言出来的**用户，不再回落到设备标识。
	caps, declaredSurface := l.grantedCapsByUser(actor.UserID)
	l.sess.SetUser(actor.UserID, caps, declaredSurface)
	if !declaredSurface {
		l.noteUserSurfaceAbsent(actor.UserID, actor.Via)
	}
	return selfAssertProceed
}

// noteSelfAssertReject 记一次自证失败，并决定这条连接还能不能继续。
//
// 返回 true＝只拒本条（连接保留，调用方继续读帧）；false＝到达退避阈值，结束本会话。
//
// 计数与退避都复用 `Failures`（键＝设备号的退避键，与握手失败同一张表）：
//   - 每失败一次 `Fail`，连续到 `MaxConsecutiveFail` 时该调用返回非零 `until`；
//   - 阈值与窗口不在本文件另立一套——`authfail.go` 已写明"一套系统里两个不同阈值
//     会让运维无法解释"，这里照抄那个口径而不是新编一个数。
//
// 为什么退避要"结束会话"而不是"留在连接上空转"：进了退避意味着后续握手也会被挡，
// 留在连接上只是给攻击者一个不需要重连的读帧通道；而"退避"本身落在设备键上，
// 换连接也绕不开。
func (l *turnLoop) noteSelfAssertReject(intentID, code, detail string) selfAssertOutcome {
	l.selfAssertFails++
	var until time.Time
	if l.a.fails != nil {
		until = l.a.fails.Fail(deviceBackoffKey(l.sess.DeviceID()))
	}
	ev := map[string]any{
		"reason": ReasonSelfAssertStreak,
		"intent": intentID,
		"code":   code,
		"detail": detail,
		"streak": l.selfAssertFails,
	}
	if !until.IsZero() {
		ev["backoff_until"] = until.UTC().Format(time.RFC3339)
	}
	l.a.event(audit.TypeSessionDegraded, l.sess.DeviceID(), l.sess.ID(), "", ev)
	if until.IsZero() {
		return selfAssertRejected
	}
	return selfAssertStop
}

// grantedCapsByUser 算用户级授予面：场景按用户声明的清单 ∩ 设备级授予面。
//
// 交集而不是并集：设备级是"这台机器能给什么"，用户级是"这个人能拿什么"，
// 授权必须同时成立；取并集等于让场景声明形同虚设。
func (l *turnLoop) grantedCapsByUser(userID string) ([]string, bool) {
	declared := l.a.userGrantCaps(userID)
	if len(declared) == 0 {
		return nil, false
	}
	deviceCaps := l.sess.Granted()
	allow := make(map[string]bool, len(deviceCaps))
	for _, c := range deviceCaps {
		allow[c] = true
	}
	out := make([]string, 0, len(declared))
	for _, c := range declared {
		if allow[c] {
			out = append(out, c)
		}
	}
	sort.Strings(out)
	return out, true
}

// noteUserSurfaceAbsent 记一条"用户级未声明"或"用户级为空"的账，每会话每用户只记一次。
//
// 只记一次的理由：回合是高频事件，逐回合记会把审计淹掉；而"这台会话的用户级从没声明过"
// 这件事，记一次就足够归因。
func (l *turnLoop) noteUserSurfaceAbsent(userID, via string) {
	key := l.sess.ID() + "|" + userID
	if !l.a.noteUserSurface(key) {
		return
	}
	l.a.event(audit.TypeSessionDegraded, l.sess.DeviceID(), l.sess.ID(), "", map[string]any{
		"reason":  ReasonGrantUserSurfaceAbsent,
		"user_id": userID,
		"via":     via,
		"detail":  "用户级授予面未声明或为空，按 P3 放行（设备级仍生效）",
	})
}

// copyPin 复制 pin 表（`user_id → 公钥`），构造期一次拷定，运行期不再读写同一张 map。
//
// 公钥本身不可变，仍做副本是因为表可能被调用方复用；浅拷贝足够且不需要锁。
func copyPin(in identity.Pin) identity.Pin {
	if len(in) == 0 {
		return nil
	}
	out := make(identity.Pin, len(in))
	for k, v := range in {
		out[k] = v
	}
	return out
}

// copyUserCaps 复制场景的按用户清单（`grant.by_user`）。
func copyUserCaps(in map[string][]string) map[string][]string {
	if len(in) == 0 {
		return nil
	}
	out := make(map[string][]string, len(in))
	for k, v := range in {
		out[k] = append([]string(nil), v...)
	}
	return out
}

// userGrantCaps 返回某用户在本场景被声明的能力清单（副本）；未声明返回 nil。
func (a *Authenticator) userGrantCaps(userID string) []string {
	if userID == "" || len(a.userCaps) == 0 {
		return nil
	}
	return append([]string(nil), a.userCaps[userID]...)
}

// noteUserSurface 登记一次"该键已记过账"，首次返回 true。
func (a *Authenticator) noteUserSurface(key string) bool {
	a.userMu.Lock()
	defer a.userMu.Unlock()
	if a.userNotes == nil {
		a.userNotes = make(map[string]bool)
	}
	if a.userNotes[key] {
		return false
	}
	a.userNotes[key] = true
	return true
}
