package wire

// control.go 定义两类"控制面上的业务型消息"：`credit`（授信）与 `turn/cancel`（停一个在途回合）。
//
// 为什么它们必须走 `control` 而不是 `rpc`（§14.2 四通道）：
//   - `credit` 是**连接级流控**信号。它要能在"发送方正被自己回合阻塞"时被对端送达并生效；
//     挂在 `rpc` 上就得排队等回合处理，而它存在的意义恰恰是回合处理期间的还能量。
//   - `turn/cancel` 要能打断**正在下发**的流式回合。同理，进 `rpc` 队列等于"等这一回合
//     走完再取消"，那就不是取消。
//
// 与心跳的关系：同在 `ChanControl`、同为 `KindControl` 认证帧，但**消息名不同**。
// 心跳的四个名字由 `heartbeat` 包定义，本文件只负责"业务型控制消息"的名字与载荷形状。
// 读帧路径靠 `IsControlPlane` 区分"心跳面"与"业务型控制面"（`hubsvc/readloop.go`）。

import (
	"fmt"

	"github.com/jakylee/hornet-harness-plus/internal/basecopy/protocol/framecodec"
)

// TypeCredit 是授信消息名（§14.2：接收方按批授予发送方"还能发几帧"）。
const TypeCredit = "credit"

// TypeTurnCancel 是回合取消消息名（「流式 + 可中断」的最小面）。
const TypeTurnCancel = "turn/cancel"

// controlPlaneTypes 是允许走 `control` 通道的业务消息闭集。
//
// 只放"连接级、不参与回合串行"的消息。回合内的消息（`intent`/`result`/`act/result` 等）
// 仍必须走 `rpc`——把分道放开会让 §14.2 的"控制面永不背压"失去依据。
var controlPlaneTypes = map[string]bool{
	TypeCredit:     true,
	TypeTurnCancel: true,
}

// IsControlPlane 判一个消息名是否允许走 `control` 通道（**写帧面**）。
//
// 返回 true 只说明"这条消息属于控制面上的业务型"；发它的人仍必须用
// `KindControl` + `ChanControl`（`EncodeControl`），写错通道由读帧路径拒。
func IsControlPlane(typ string) bool { return controlPlaneTypes[typ] }

// controlNames 是"允许出现在 `control` 通道上"的全部消息名：心跳四条 + 业务型闭集。
//
// C6/N16（2026-11-27）：这是**单一事实源**。此前两端各维护一张自己的表——
// Hub 用 `IsControlPlane` + 心跳分支，端侧 switch 只认 `ping`/`rekey/resp`，
// 其余一律 `ErrProtocol` 断链。两端靠"Hub 从不发 `credit`/`turn/cancel`/`pong`"
// 的实现巧合才没炸；任何一侧加一条控制面消息，另一侧就会把合法帧判成违例。
//
// 与 `IsControlPlane` 的分工：那个是**写帧面**（只放业务型两条，回合内消息不许
// 借 control 绕开 §14.2 的串行约束）；这个是**读帧面**（收到这个名字时不得按
// "未知消息"断链——能不能处理是各自的事，认不认识是共同的事）。
var controlNames = []string{
	TypePing, TypePong, TypeRekeyReq, TypeRekeyResp,
	TypeCredit, TypeTurnCancel,
}

// ControlNames 返回读帧面的控制消息闭集（固定顺序，供两端与门禁比对）。
func ControlNames() []string {
	out := make([]string, len(controlNames))
	copy(out, controlNames)
	return out
}

// IsControlName 判一个消息名是否属于"control 通道上的合法名字"。
//
// 返回 true 只表示**不得按未知消息断链**；本条消息该不该现在处理、由哪个窗口处理，
// 仍由各自的分支判（端侧对暂不处理的合法名字按"忽略 + 一次性记账"处置）。
func IsControlName(typ string) bool {
	for _, n := range controlNames {
		if n == typ {
			return true
		}
	}
	return false
}

// EncodeControl 组一帧控制面业务消息（`kind=1`、`chan=control`）。
//
// 与心跳帧的唯一差别是消息名与 body：信封形状（`{"type","body"}`）完全一致，
// 因此 `MessageOf` 对两者通用，不需要第二套解析。
func EncodeControl(seq uint32, typ string, body map[string]any, sidTag [4]byte, sealer framecodec.Sealer) ([]byte, error) {
	if !IsControlPlane(typ) {
		return nil, fmt.Errorf("%w：%q 不是控制面业务消息", ErrEnvelope, typ)
	}
	return EncodeSealed(KindControl, seq, ChanControl, typ, body, sidTag, sealer)
}

// CreditBody 组授信载荷：`grant` 是本批授予的帧数，`window` 是接收方的窗口总量。
//
// `window` 只为可观测性（Hub 记审计、排查"到底给了多少"），不参与判定——
// 判定只看累计可用额度，不重算窗口。
func CreditBody(grant, window int) map[string]any {
	return map[string]any{"grant": grant, "window": window}
}

// ParseCredit 校验并读回授信载荷。`grant` 必须 ≥1、`window` 必须 ≥ grant：
// 授 0 帧等于不授，窗口小于本次授予说明对端自己算错了，两种都按协议违例。
func ParseCredit(body map[string]any) (grant int, window int, err error) {
	gi, ok := StreamInt(body, "grant")
	if !ok || gi < 1 {
		return 0, 0, fmt.Errorf("wire: credit.grant 必须是 ≥1 的整数，得到 %v", body["grant"])
	}
	wi, ok := StreamInt(body, "window")
	if !ok || wi < gi {
		return 0, 0, fmt.Errorf("wire: credit.window 必须是 ≥grant 的整数，得到 %v", body["window"])
	}
	return gi, wi, nil
}

// TurnCancelBody 组取消载荷：`turn_id` 为必填，`intent_id` 用于 Hub 在
// "还没下发过 result"时定位（只落了 intent 的回合没有 turn_id 可对）。
func TurnCancelBody(intentID, turnID string) map[string]any {
	return map[string]any{"intent_id": intentID, "turn_id": turnID}
}

// ParseTurnCancel 校验并读回取消载荷。
//
// 两者都不给等于没说要取消谁——这类帧按坏帧处置，不做"猜一个最近的回合"这种宽容。
func ParseTurnCancel(body map[string]any) (intentID, turnID string, err error) {
	intentID, _ = body["intent_id"].(string)
	turnID, _ = body["turn_id"].(string)
	if intentID == "" && turnID == "" {
		return "", "", fmt.Errorf("wire: turn/cancel 至少要有 intent_id 或 turn_id")
	}
	return intentID, turnID, nil
}

// ---------- 控制面两类（`hbs/8` 预备口径，P18.4-a）----------
//
// `hbs/8` 的控制面业务闭集只有两条（`credit`、`turn/cancel`），它们同属**会话控制**：
// 授信是连接级流量控制，取消是回合级中断，都不表达产品能力。
//
// `hbs/8` 要把这张表拆成两类，理由不是审美：闭集只判名字、窗口语义归调用方，
// 只要"会话控制"与"产品控制"混在一张表里，任何一条产品面动作都能以"它属于控制面"
// 为由绕开 `rpc` 的回合串行约束（§14.2 的"控制面永不背压"是以"控制面不承载产品动作"
// 为前提的）。
//
// 本文件只落分类：**产品控制类当前为空集**，这是事实而非占位——产品面消息
// （`result_ir`/`act_result`/`act_cancel`/`result_dispatch`）都在 `rpc` 上，
// 归插件面（见 `namespace.go`）。按 `D-221`⑤，空集不保留空声明，故此处只登记
// 分类函数与两个类的成员表，不新增任何"将来会用"的消息名。

// ControlClass 是控制面业务型的两个类。
type ControlClass string

const (
	// ControlSession 是会话控制：连接级动作（授信、取消），不表达产品能力。
	ControlSession ControlClass = "session"
	// ControlProduct 是产品控制：产品面动作。`hbs/8` 与 `hbs/8` 当前均无成员。
	ControlProduct ControlClass = "product"
)

// controlClassOf 是控制面业务型的分类全表。新增成员必须同时进 `controlPlaneTypes`。
var controlClassOf = map[string]ControlClass{
	TypeCredit:     ControlSession,
	TypeTurnCancel: ControlSession,
}

// ControlClassOf 返回一条控制面业务型的类；不是控制面成员时返回 false。
func ControlClassOf(typ string) (ControlClass, bool) {
	c, ok := controlClassOf[typ]
	return c, ok
}

// ControlTypesOfClass 返回某一类的全部成员（固定顺序，供门禁与文档比对）。
func ControlTypesOfClass(c ControlClass) []string {
	var out []string
	for _, typ := range []string{TypeCredit, TypeTurnCancel} {
		if controlClassOf[typ] == c {
			out = append(out, typ)
		}
	}
	return out
}

// ---------- 授信的可选档 final_only（B11①，`hbs/8` b2）----------
//
// 慢链路上一回合的回放代价 ≈ 帧数 × 往返；`final_only` 让授信方要求"本回合只发末帧"。
// 它是**可选键**：缺省即旧字节（逐帧发），故不改变任何既有向量的字节。
const FieldFinalOnly = "final_only"

// FeatureCreditFinalOnly 是 `features[]` 中的能力名：声明本端支持 B11① 的"只发末帧"授信档。
//
// 只有 hello 声明、welcome 回声确认之后，端侧才允许发 `credit.final_only`；
// Hub 侧也只在确认协商成功后才按"单帧全文"投递。缺省不协商 → 键不出现，旧字节。
const FeatureCreditFinalOnly = "credit.final_only"

// CreditBodyFinalOnly 组"只要末帧"的授信载荷。
func CreditBodyFinalOnly(grant, window int) map[string]any {
	return map[string]any{"grant": grant, "window": window, FieldFinalOnly: true}
}

// FinalOnlyOf 读回可选档；缺省 false（= 逐帧发，旧行为）。非布尔按协议违例。
func FinalOnlyOf(body map[string]any) (bool, error) {
	v, ok := body[FieldFinalOnly]
	if !ok {
		return false, nil
	}
	b, ok := v.(bool)
	if !ok {
		return false, fmt.Errorf("wire: credit.final_only 必须是布尔，得到 %T", v)
	}
	return b, nil
}
