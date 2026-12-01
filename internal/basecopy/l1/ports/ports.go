// Package ports 是《权威方案》§15.2 三分端口在 L1 的**骨架侧定义**，落实
// 《实施方案》P18.2 动作①与 `docs/三份骨架方案合判-2026-11-28.md` §7 D8。
//
// 二分口径（D8）：**纯函数型**按"同样输入必得同样输出、可用向量复算"判，
// **有状态型**按"携带跨回合状态、必须显式注入"判。两者都只描述**调用形状**，
// 不承载任何字节契约——字节契约的唯一事实源是《权威方案》§19 的向量与基线。
//
// 五端口（`记忆检索`不单独成端口，它是 `Cognition` 的 getter 面，见 §7 D8）：
//
//	纯函数型：Render（含 `irschema` 的渲染决策）、Cognition（含记忆检索）
//	有状态型：Session、Approval、TTS
//
// 两条硬约束：
//
//  1. **本包禁止 import 任何实现包**。`tools/checkpurity` 用 `go list -deps` 求差集，
//     端口包自身若依赖 `renderplan`/`tts*`/`approval*`，这些实现会经 ports 重新进入
//     骨架依赖闭包，白名单即失效（这正是 §8.1 反对"包名黑名单"的原因）。
//     故 Render/Approval 以序列化字节为界，形状不构成契约。
//  2. **定义不等于接线**。未接线的端口不得被描述成"已生效"：接线进度以
//     《实施方案》P18.2 状态行为唯一事实源。
package ports

import "errors"

// Category 是端口的二分归属（D8）。
type Category string

const (
	// Pure 表示纯函数型：无跨调用状态，可用向量复算。
	Pure Category = "pure"
	// Stateful 表示有状态型：携带跨回合状态，必须显式注入并显式释放。
	Stateful Category = "stateful"
)

// Descriptor 是一个端口的登记项，供门禁与文档核对。
type Descriptor struct {
	// Name 是端口名，逐字对应下文的接口名。
	Name string
	// Category 是二分归属。
	Category Category
	// Source 指向定义处，禁止写"见上文"这类相对指代。
	Source string
	// Wired 标记当前是否有生产接线点（false 时不得在任何文档里称"已生效"）。
	Wired bool
}

// Descriptors 是五端口登记表，顺序固定。
//
// 修改本表必须同批改《实施方案》P18.2 的端口清单，否则构成第二事实源。
func Descriptors() []Descriptor {
	return []Descriptor{
		{Name: "Render", Category: Pure, Source: "《权威方案》§15.2；《合判》§7 D8", Wired: false},
		{Name: "Cognition", Category: Pure, Source: "《权威方案》§17.1；《合判》§7 D8", Wired: true},
		{Name: "Session", Category: Stateful, Source: "《权威方案》§15.2", Wired: false},
		{Name: "Approval", Category: Stateful, Source: "《权威方案》§15.4", Wired: false},
		{Name: "TTS", Category: Stateful, Source: "《权威方案》§15.2", Wired: false},
	}
}

// 认知端口的口径常量。
//
// 这些值原先定义在 `hubsvc` 的认知实现里，但实现已按 `D8` 切到骨架之外
// （`internal/l3/cognition`），而骨架仍要读它们（回合装配、拒绝码判定）。
// 放在端口包里是唯一不产生"两份副本"的位置：实现与骨架都 import ports，互不 import。
const (
	// TraceToolResult 是本回合里"派发已执行且核验通过"的观察事件类型（与审计同名）。
	TraceToolResult = "tool/result"
	// TraceMemoryRecall 是已落链的召回事件类型（与审计同名）。
	TraceMemoryRecall = "memory/recall"
	// CognitionSpanPrefix 是回合 span 的 id 前缀：`rf-<turn_id>`。
	CognitionSpanPrefix = "rf-"
	// MemoryScopeDeniedDetail 是"跨场景读取"的拒绝明细（错误码复用既有 `CAP_DENIED`）。
	MemoryScopeDeniedDetail = "MEMORY_RECALL_OUT_OF_SCENE"
	// CodeAuditDegraded 是"链写不下去"的错误码（各端口实现共用；语义见 I6 fail-closed）。
	CodeAuditDegraded = "AUDIT_DEGRADED"
	// CodeMemoryScopeDenied 复用授权层的既有拒绝码：跨 scope 读取是"没这个权限"，不是协议错。
	CodeMemoryScopeDenied = "CAP_DENIED"
)

// ErrAuditWrite 标记"认知事件没写进链"：调用方按 I6 fail-closed，与"谓词不成立"分开。
//
// 定义在端口侧是必须的：实现包返回它、骨架包用 `errors.Is` 判它，两边不能各造一个值，
// 否则 fail-closed 永远判不中。
var ErrAuditWrite = errors.New("AUDIT_DEGRADED")

// TraceEvent 是一次回合内面向对账的最小事件视图（认知端口的输入元素）。
//
// 只有 Hub 自己观察到的事实才进这里：`Params` 是参数摘要，`Verdict` 是结果结论码，
// `Refs` 是被该事件引用的 `seq:`/`digest`。`Approved` 用指针区分"不涉及审批"（nil）
// 与"批了/没批"，否则 `nil` 会被读成 `false`。
type TraceEvent struct {
	Type       string
	Tool       string
	Params     string
	Verdict    string
	SideEffect string
	Approved   *bool
	Refs       []string
}

// SettleResult 是一次回合尾对账的结论（认知端口的输出）。
type SettleResult struct {
	SpanID       string
	Claims       int
	ClaimIDs     []string
	State        string
	Exit         string
	LessonDigest string
}

// Cognition 是纯函数型认知端口：回合尾机械对账 + 记忆召回（只吃账本，不吃模型自述）。
//
// 方法集是实现的**子集**（实现可有额外方法，例如带显式 scope 的召回），
// 这样端口不因为实现演进被迫改形状。
type Cognition interface {
	// Injecting 报告本场景是否声明了召回归。
	Injecting() bool
	// Recall 按"场景 + 用户"取召回命中摘要（不返回正文）。
	Recall(requester, sceneID, query string) ([]string, error)
	// Settle 跑一次机械对账并把结论落链；落链失败即 fail-closed。
	Settle(turnID, userID string, ev []TraceEvent) (SettleResult, error)
}

// Render 是纯函数型渲染端口：IR + 场景声明 → render plan（含 `irschema` 决策）。
//
// 以序列化字节为界，理由见包注释第 1 条：端口不得把实现包拉回骨架依赖闭包。
// 形状不构成字节契约——合法取值由 `irschema` 与 §19 向量定义。
type Render interface {
	// Plan 由 IR 与场景声明算出 render plan；不合法输入返回错误而不是降级猜测。
	Plan(ir []byte, scene []byte) ([]byte, error)
}

// Session 是有状态型会话端口：一个已认证连接上的投递与关闭。
type Session interface {
	// Deliver 向该会话投递一帧已完成封装的业务帧。
	Deliver(turnID string, frame []byte) error
	// Close 关闭会话并给出原因；重复关闭必须幂等。
	Close(reason string) error
}

// Approval 是有状态型审批端口：挂起、裁决与超时。
//
// 以序列化字节为界，理由同 Render。
type Approval interface {
	// Ask 挂起一次审批请求；返回的判定可能立即为"待定"。
	Ask(req []byte) ([]byte, error)
	// Resolve 用端侧响应裁决一个挂起请求。
	Resolve(requestID string, resp []byte) ([]byte, error)
	// Pending 返回当前挂起数。
	Pending() int
}

// TTS 是有状态型语音端口：合成与分片。
//
// 有状态的理由：合成器持有语音预算与后端连接（§15.2 的 offload 路径），
// 不是纯函数；预算口径见 §14.3。
type TTS interface {
	// Synthesize 由文本合成音频字节；失败即返回错误，不返回静音占位。
	Synthesize(text string) ([]byte, error)
}
