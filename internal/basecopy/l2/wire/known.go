package wire

// 消息名闭集：本协议定义过的全部 `type` 名（§14.4 与各阶段扩展），共 26 条。
//
// `credit`（授信）与 `turn/cancel`（回合取消）是 `hbs/8` 批次新增的两条，都走
// `control` 通道（`controlPlaneTypes`，见 `control.go`）——闭集只判名字认不认识，
// 不判它该走哪条通道。
//
// 这张表的用途只有一处：把“这个名字我认识”与“此刻这条连接该不该收到它”分开。
// `IsKnownType` 只回答前者；后者是调用方的窗口语义（`recv` 的 `want`、主循环的
// 回合约束）。两者混在一起时，一条合法但“不是现在该来的”帧会被当成垃圾帧并
// 计入断连阈值——H18 就是这么产生的。
var knownMessages = map[string]bool{
	TypeHello:     true,
	TypeChallenge: true,
	TypeAuth:      true,
	TypeWelcome:   true,
	TypeError:     true,

	TypeContractOpen:  true,
	TypeContractOffer: true,
	TypeContractPlan:  true,
	TypeContractAck:   true,
	TypeContractReady: true,

	TypeIntent:         true,
	TypeResult:         true,
	TypeResultDispatch: true,
	TypeResultIR:       true,

	TypeActResult: true,
	TypeActCancel: true,
	TypeAck:       true,

	TypeResume:   true,
	TypeResumeOK: true,

	TypeRekeyReq:  true,
	TypeRekeyResp: true,

	TypeBlob: true,
	TypePing: true,
	TypePong: true,

	TypeCredit:     true,
	TypeTurnCancel: true,
}

// IsKnownType 判一个 `type` 名是否属于消息闭集。
//
// 返回 false 只说明“协议没定义过这个名字”，调用方可按“对端在乱发”处置；
// 返回 true 不代表方向正确、也不代表时序正确，方向与时序必须由各自窗口再判。
func IsKnownType(typ string) bool { return knownMessages[typ] }
