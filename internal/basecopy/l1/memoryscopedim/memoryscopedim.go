// Package memoryscopedim 实现 P7.1 的**记忆维**：scope 增加 user 隔离维度与召回过滤。
//
// 口径（《权威方案》§13.3、§10.3 记忆维）：
//   - `scope = {user_id?, scene_id, kind}`，`kind ∈ {working, session, durable}`；
//   - 跨用户召回**默认拒绝**：scope 的 `user_id` 与请求者不符即返回空结果（不是报错后放行）；
//   - `memory/recall` 必须在 `prompt/assemble` 注入前落事件（否则"命中了什么"无法举证）；
//   - `memory/forget` 必须级联所有副本，且不支持 forget 的后端禁止注册；
//   - 正文不入审计：事件只带 key/hit 的 digest。
//
// 隔离契约进基座，后端与召回算法进插件（§13.3 末行）；本包不含任何后端实现。
package memoryscopedim

import "strings"

// 记忆层（§13.3 三行表）。
const (
	KindWorking = "working"
	KindSession = "session"
	KindDurable = "durable"
)

// 事件类型（§13.3 四类）。
const (
	EventWrite  = "memory/write"
	EventRecall = "memory/recall"
	EventForget = "memory/forget"
	EventExpire = "memory/expire"
)

// 失败细节（只进审计，不外发）。
const (
	DetailBadScope    = "MEMORY_SCOPE_INVALID"
	DetailBadKind     = "MEMORY_EVENT_KIND_INVALID"
	DetailNoCascade   = "MEMORY_FORGET_NO_CASCADE"
	DetailNoReason    = "MEMORY_FORGET_NO_REASON"
	DetailRecallOrder = "MEMORY_RECALL_NOT_BEFORE_INJECT"
	DetailNoSceneRef  = "MEMORY_EVENT_NO_SCENE_REF"
)

// Hit 是**召回命中的唯一归因形态**：key + 摘要，**不含正文**（§13.3 `hit_digests`）。
// 后端与治理层共用本类型，避免各自定义一份"命中"而口径漂移。
type Hit struct {
	Key    string
	Digest string
}

// Error 是记忆维校验失败。
type Error struct {
	Detail string
	Msg    string
}

func (e *Error) Error() string {
	s := "MEMORY_CONTRACT_VIOLATION: " + e.Detail
	if e.Msg != "" {
		s += " " + e.Msg
	}
	return s
}

// Scope 是记忆作用域：user 是隔离维度，scene 与 kind 是定位维度。
type Scope struct {
	UserID  string
	SceneID string
	Kind    string
}

// Validate 校验 scope 形态。
//
// `working`/`session` 允许缺 `user_id`（单 turn 内存与会话日志本身已隔离），
// 但 `durable` 跨会话共享后端，**必须**带 `user_id`，否则不同用户的数据会混在一个
// 无归因的命名空间里（§13.3）。
func (s Scope) Validate() error {
	if strings.TrimSpace(s.SceneID) == "" {
		return &Error{Detail: DetailBadScope, Msg: "缺 scene_id"}
	}
	switch s.Kind {
	case KindWorking, KindSession, KindDurable:
	case "":
		return &Error{Detail: DetailBadScope, Msg: "缺 kind"}
	default:
		return &Error{Detail: DetailBadKind, Msg: s.Kind}
	}
	if s.Kind == KindDurable && strings.TrimSpace(s.UserID) == "" {
		return &Error{Detail: DetailBadScope, Msg: "durable scope 必须带 user_id"}
	}
	return nil
}

// RecallAllowed 判断请求者能否召回该 scope 的内容。
//
// 只按 `scope.user_id` 判定：为空（共享 scope）时可召回，非空且与请求者不符即拒绝。
// 拒绝形态是**空结果**而非错误：调用方拿到空命中集，不得到"报错但已读到"的路径。
func RecallAllowed(requester string, s Scope) bool {
	if strings.TrimSpace(s.UserID) == "" {
		return true
	}
	return s.UserID == requester
}

// Event 是四类记忆事件的最小契约字段（正文不入审计，只带 digest）。
type Event struct {
	Type          string
	Scope         Scope
	Keys          []string
	QueryDigest   string
	HitDigests    []string
	BackendDigest string
	Cascade       []string
	Reason        string
	SceneRef      string
	UserID        string
}

// ValidateEvent 按事件类型校验必填字段。
func ValidateEvent(e Event) error {
	if err := e.Scope.Validate(); err != nil {
		return err
	}
	if strings.TrimSpace(e.SceneRef) == "" {
		return &Error{Detail: DetailNoSceneRef}
	}
	if strings.TrimSpace(e.UserID) == "" {
		// 所有记忆事件都带发起者归因（§10.3 审计维）。
		return &Error{Detail: DetailBadScope, Msg: "事件缺 user_id"}
	}
	switch e.Type {
	case EventWrite:
		if len(e.Keys) == 0 {
			return &Error{Detail: DetailBadKind, Msg: "write 缺 keys"}
		}
		if strings.TrimSpace(e.BackendDigest) == "" {
			return &Error{Detail: DetailBadKind, Msg: "write 缺 backend_digest"}
		}
	case EventRecall:
		if strings.TrimSpace(e.QueryDigest) == "" {
			return &Error{Detail: DetailBadKind, Msg: "recall 缺 query_digest"}
		}
	case EventForget:
		if len(e.Cascade) == 0 {
			return &Error{Detail: DetailNoCascade, Msg: "forget 必须级联所有副本"}
		}
		if strings.TrimSpace(e.Reason) == "" {
			return &Error{Detail: DetailNoReason}
		}
	case EventExpire:
		if len(e.Keys) == 0 {
			return &Error{Detail: DetailBadKind, Msg: "expire 缺 keys"}
		}
	default:
		return &Error{Detail: DetailBadKind, Msg: e.Type}
	}
	return nil
}

// CheckRecallOrder 校验"recall 先落事件、后注入"。
//
// `events` 是当前 turn 已落的事件序列，`injectAt` 是 prompt 注入的下标（注入发生在
// 该下标的动作之前）。要求存在 recall 事件且其下标 < injectAt。
func CheckRecallOrder(events []Event, injectAt int) error {
	if injectAt < 0 || injectAt > len(events) {
		return &Error{Detail: DetailRecallOrder, Msg: "注入点越界"}
	}
	for i := 0; i < injectAt; i++ {
		if events[i].Type == EventRecall {
			return nil
		}
	}
	return &Error{Detail: DetailRecallOrder}
}
