package wire

// 产品帧命名空间（`hbs/8` 预备口径，P18.4-a）
//
// 定这条口径的原因：闭集只回答"这个名字我认识"，不回答"这条消息属于谁的能力面"。
// 不把归属定清，产品面就会继续寄生在骨架面上——`hbs/8` 的 26 条里，骨架 16、
// 会话 4、产品 6，而得出的第一版归属（下表）是 **骨架 20 / 会话 2 / 插件 4**：
// `blob`/`ack` 是投递机制不是能力（归会话），`result_ir`/`act_result`/`act_cancel`/
// `result_dispatch` 是能力面产物（归插件）。
//
// 本文件只落**归属表**，不改任何字节：`hbs/8` 真正改字节的仍是握手 `features[]`
// 与控制面两类拆分；归属表的作用是让"哪些消息属于哪一面"从注释变成可判定事实，
// 并让门禁能钉住三面条数（20 / 2 / 4 = 26）。
//
// 与 `knownMessages` 的分工：那张表判"认不认识"，这张表判"属于谁"。两张表必须
// 覆盖同一集合且互不重叠，缺一即门禁红（见 `namespace_test.go`）。

// Class 是产品帧的归属面。
type Class string

const (
	// ClassSkeleton 是骨架面：连接、契约、回合、恢复、心跳、授信与取消。
	ClassSkeleton Class = "skeleton"
	// ClassSession 是会话面：投递机制（分片载荷与确认），不表达任何能力。
	ClassSession Class = "session"
	// ClassPlugin 是插件面：能力产物的载体（渲染结果、动作结果、派发结果）。
	ClassPlugin Class = "plugin"
)

// classOf 是 26 条消息名到归属面的全表。
//
// 顺序无关；判定只认集合。新增消息必须同时进 `knownMessages` 与本表，并在
// 《实施方案》P18.4 的三处同步里登记。
var classOf = map[string]Class{
	// 骨架面 20 条
	TypeHello:         ClassSkeleton,
	TypeChallenge:     ClassSkeleton,
	TypeAuth:          ClassSkeleton,
	TypeWelcome:       ClassSkeleton,
	TypeError:         ClassSkeleton,
	TypeContractOpen:  ClassSkeleton,
	TypeContractOffer: ClassSkeleton,
	TypeContractPlan:  ClassSkeleton,
	TypeContractAck:   ClassSkeleton,
	TypeContractReady: ClassSkeleton,
	TypeIntent:        ClassSkeleton,
	TypeResult:        ClassSkeleton,
	TypeResume:        ClassSkeleton,
	TypeResumeOK:      ClassSkeleton,
	TypeRekeyReq:      ClassSkeleton,
	TypeRekeyResp:     ClassSkeleton,
	TypePing:          ClassSkeleton,
	TypePong:          ClassSkeleton,
	TypeCredit:        ClassSkeleton,
	TypeTurnCancel:    ClassSkeleton,

	// 会话面 2 条
	TypeBlob: ClassSession,
	TypeAck:  ClassSession,

	// 插件面 4 条
	TypeResultIR:       ClassPlugin,
	TypeResultDispatch: ClassPlugin,
	TypeActResult:      ClassPlugin,
	TypeActCancel:      ClassPlugin,
}

// NamespaceOf 返回一条消息的归属面（与 `completion.go` 的 `ClassOf`——动作完成通道——无关）；不认识的名字返回 false。
func NamespaceOf(typ string) (Class, bool) {
	c, ok := classOf[typ]
	return c, ok
}

// TypesOfClass 返回某一面的全部消息名（按固定顺序：骨架面用闭集次序，其余按声明次序）。
func TypesOfClass(c Class) []string {
	var out []string
	for _, typ := range messageOrder {
		if classOf[typ] == c {
			out = append(out, typ)
		}
	}
	return out
}

// messageOrder 是归属表的固定枚举次序，只用于稳定输出（供门禁与文档比对）。
var messageOrder = []string{
	TypeHello, TypeChallenge, TypeAuth, TypeWelcome, TypeError,
	TypeContractOpen, TypeContractOffer, TypeContractPlan, TypeContractAck, TypeContractReady,
	TypeIntent, TypeResult,
	TypeResume, TypeResumeOK, TypeRekeyReq, TypeRekeyResp,
	TypePing, TypePong,
	TypeCredit, TypeTurnCancel,
	TypeBlob, TypeAck,
	TypeResultIR, TypeResultDispatch, TypeActResult, TypeActCancel,
}
