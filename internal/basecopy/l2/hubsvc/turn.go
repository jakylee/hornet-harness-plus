package hubsvc

// turn.go 是 P13.3 的业务帧分发：`ready` 之后不进"断开"，进"回合循环"。
//
// 四条不变量在这里落地：
//   - 只有 `ready` 会话能进循环（`runContract` 成功才调用本函数，状态机守门）；
//   - 未知消息名**回 `error` 帧并落审计**，不静默断开（否则对端只看见"连接没了"，
//     无从判断是自己发错还是被拒）；
//   - 幂等按 `intent_id` 去重：第二次同名 intent 不再落链、不再算新回合，只重放上次 `result`；
//   - 落链顺序固定 `intent → result`；任一步审计失败即 fail-closed（回 `AUDIT_DEGRADED` 后断开），
//     不允许"回了话但链上没有"。

import (
	"context"
	"errors"
	"net"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/jakylee/hornet-harness-plus/internal/basecopy/l1/audit"
	"github.com/jakylee/hornet-harness-plus/internal/basecopy/l1/heartbeat"
	"github.com/jakylee/hornet-harness-plus/internal/basecopy/l1/kdf"
	"github.com/jakylee/hornet-harness-plus/internal/basecopy/l1/nodeexec"
	"github.com/jakylee/hornet-harness-plus/internal/basecopy/l1/rekey"
	"github.com/jakylee/hornet-harness-plus/internal/basecopy/l1/sessionchain"
	"github.com/jakylee/hornet-harness-plus/internal/basecopy/l1/streamfanout"
	"github.com/jakylee/hornet-harness-plus/internal/basecopy/l1/turn"
	"github.com/jakylee/hornet-harness-plus/internal/basecopy/l2/wire"
	"github.com/jakylee/hornet-harness-plus/internal/basecopy/protocol/framecodec"
)

// TurnIdleTimeout 是回合循环的读超时：**任何帧**都没到才判空闲断开。
//
// 15s/45s 的心跳节奏属 P13.4，本步只保证"不会无限期挂着"；取 30s 是因为
// 客户端默认预算 30s（T18 把 20s 提到 2× 心跳周期），30s 留出一次重试的余量。
//
// H12：判据是"距最近一次成功读帧"而不是"距最近一条业务帧"——pong 不进帧通道，
// 若只有业务帧喂窗口，一条健康连接在 30s 内只要没派发就会被判空闲（实测 30.02s）。
// 三个时间阈值的主从关系见《权威方案》§8.2：`interval`(15s) < 空闲窗口(30s) < `timeout`(45s)，
// 且空闲窗口 ≥ 2×`interval`；`timeout` 是**心跳失联**判决，空闲窗口是"连心跳都没有"
// 的兜底——**两者不可互换**，实现处不得各自另取一个数。
const TurnIdleTimeout = 30 * time.Second

// effectiveIdle 取本连接的空闲窗口：注入值优先，0 时用契约默认。
//
// A10（H29）：它只管"多久没帧算死"，不再兼任"等授信等多久"——后者是 `creditWaitTimeout`。
func (l *turnLoop) effectiveIdle() time.Duration {
	if l.idleTimeout > 0 {
		return l.idleTimeout
	}
	return TurnIdleTimeout
}

// creditWaitTimeout 取"等对端授信"的上界：注入值优先，0 时与空闲窗口同源默认。
//
// A10（H29）：同源默认是为了运维只调一个数就有直觉；但**语义必须分开**——
// 空闲窗口管"多久没帧算死"，这里管"等对端授信最多等多久"。共用一个字段的后果是
// 调空闲窗口会顺手改掉等授信的上界，而这条连带在事故复盘里最难看出来
// （表现只是"某条慢连接的回合偶尔早断"）。注入面因此拆成两个。
func (l *turnLoop) creditWaitTimeout() time.Duration {
	if l.creditWait > 0 {
		return l.creditWait
	}
	return TurnIdleTimeout
}

// WriteBudgetDefault 是单帧写预算（T1，10s）。
//
// 为什么必须有预算：对端不读时内核发送缓冲写满，`conn.Write` 会**永久阻塞**，
// 而写路径持着 `writeMu`——心跳 `sendPing` 卡同一把锁，超时判定永不触发，
// 会话既不降级也不断开，槽位静默泄漏（`MaxSessions=16`，16 个即可让服务对外不可用）。
//
// 为什么是 10s：写一帧是"交给内核"，正常在毫秒级；等 10s 还没写完只能是对方不读或链路断。
// 注意它**不是**业务等待上限（派发回执 10s、审批 60s 是"等对方做事"，另有一套）。
const WriteBudgetDefault = 10 * time.Second

// 回合失败码。三者都是对外可读的唯一信息，细节只在审计里。
const (
	// CodeBadIntent 表示 intent 结构不合法（缺 `intent_id`、缺 `text`），或帧本身不合规。
	CodeBadIntent = "PROTO_BAD_REQUEST"
	// CodeAuditDegraded 表示落链失败，回合不再继续（I6）。
	CodeAuditDegraded = "AUDIT_DEGRADED"
)

// turnRecord 是一次回合在 hub 侧的缓存，只为幂等重放服务。
//
// 不缓存原文：重放给的是同一会话的对端，正文在它自己的请求里；
// hub 侧长期保存原文会让"链上只存摘要"的设计失效。
type turnRecord struct {
	turnID  string
	textSum string
	// replySum 为空表示"只落了 intent、还没结算"（重连被打断的回合）。
	// 这类重发必须续跑同一个 turn_id，而不是再落一条 turn/intent。
	replySum string
}

// turnLoop 是一次 `ready` 连接的回合状态：序号、sealer、会话归属。
//
// 独立成结构而不是一堆参数，是为了让 `seq` 只有一处自增，写帧路径不出现两份计数。
type turnLoop struct {
	a    *Authenticator
	conn net.Conn
	sess *Session
	// sealer 是**当前代**的帧封装器（§14.1.1 `kid`）。
	//
	// 类型留成接口而不是 `rekey.Sealed`：单测与本连接都可能用一把固定密钥构造，
	// 此时它不携带 kid（`wire.kidOf` 按 0 处理）；切代只是把这个字段换成新一代的值。
	// 换句话说——**是否支持多代由值的类型决定，而不是由字段类型决定**。
	sealer framecodec.Sealer
	seq    uint32
	tag    [4]byte

	// rk 是本连接的会话密钥代次管理器（§14.1.1 rekey）。
	//
	// 为什么必须在结构上而不是当全局：代次是**连接级**状态，两条连接各自 rekey、
	// 互不影响；放进 `Authenticator` 会让一条连接的切代把另一条的 kid 也推着走，
	// 而帧上的 kid 是各连接自己填的，推错后表现为"偶发认证失败"。
	//
	// 为 nil 时表示本连接不启用 rekey（历史路径）：收帧只接受 kid=0。
	rk *rekey.Manager

	// recvSeq 是接收侧的 `seq` 水位（原子，读写跨协程：读协程推进、收尾读它冷藏）。
	//
	// 为什么要有它：`readFrames` 里的"seq 必须递增"原本是一个局部变量，从 0 起。
	// 续连后新连接的帧号接着上次排（不能回 0，否则 nonce 撞车），把水位留在
	// `turnLoop` 上才能既喂给判定、又写进冷藏记录。
	recvSeq *atomic.Uint32
	// recvFloor 是接收水位的初值：新建连接 0，续连时取原会话的 `recvSeq`。
	recvFloor uint32

	// chain 是本会话的结果帧链头（Q-P19-6）：每发一帧 `result` 折一格。
	//
	// 由 `writeMu` 守住（与 `seq` 同锁）：帧序号与链格必须一一对应，任何"先取号后折链"
	// 的并发缝隙都会让链与序号错位，从而在两侧折出不同的状态摘要。
	chain sessionchain.Head

	// retain 是结果帧的保留段（`hbs/8` 补尾）：发出去的每一格都留一份原始帧字节，
	// 续连时"缺口在保留段内"才能按原 `seq` 重发。由 `writeMu` 与 `chain` 同锁登记。
	retain *sessionchain.Retainer

	// writeMu 让回合回复与心跳 ping 共用一条连接时不出交错帧；seq 也由它守住。
	// C4 起它只管"seq 分配 + 编码"这一段临界区，真正写 socket 的先后由 `ws` 决定。
	writeMu sync.Mutex

	// ws 是本连接的写调度器（C4/D-189）：控制队列优先、数据队列满即拒。
	// 懒启动：单测里构造的 turnLoop 不写就不占协程。
	ws     *writeSched
	wsOnce sync.Once
	// hb 是本连接的心跳判定状态（§8：连续 miss → degraded → disconnect）。
	hb heartbeat.Tracker
	// hbMu 守住 Tracker：读循环（pong）与心跳协程（miss）都会改它。
	hbMu sync.Mutex
	// lastPongMs 是最近一次收到 pong 的墙钟毫秒，超时判定只比它（原子读写，跨协程）。
	lastPongMs int64
	// lastReadMs 是最近一次**成功读帧**的墙钟毫秒（T2）。
	//
	// 为什么要它：`lastPongMs` 只在 `handlePong` 里前进，而回合处理期间读循环被同步调用
	// 占住（模型、派发回执、语音确认、审批），pong 堆在内核缓冲里没人读——于是"我没读"
	// 被记成"对端没回"，健康会话被断。读有进展即证明连接还在动，不该计 miss。
	lastReadMs int64
	// readBlocked 是"当前阻塞期已记过 read_blocked"的标记（原子，0/1）：
	// 同一阻塞期只记一条，避免每 15s 刷一条审计。
	readBlocked int32
	// pipeDropped 是读协程因帧通道满而丢弃的帧数（A2）：只由读协程写，不加锁。
	pipeDropped int
	// deliverGrace 是通道满时给消费方排空的窗口（A2）；为 0 时取 deliverGraceDefault。
	deliverGrace time.Duration
	// writeBudget 是单帧写预算（T1）；为 0 时取 WriteBudgetDefault。
	writeBudget time.Duration
	// idleTimeout 是本连接的空闲窗口（H12）；为 0 时取 TurnIdleTimeout。
	idleTimeout time.Duration
	// creditWait 是"等对端授信"的上界（A10）；为 0 时与空闲窗口同源默认（TurnIdleTimeout）。
	// 与 idleTimeout 分开注入：调一个不该连带改另一个（H29）。
	creditWait time.Duration
	// writeFailOnce 保证"写失败"只记一条断连审计（多写点并发超时时不刷链）。
	writeFailOnce sync.Once
	// pending 是"语音投递期间提前到达的 intent"暂存区：Hub 在等 ack/act-result 时
	// 不能再处理新回合（S21 回合串行），但也不能把它当坏帧断开——先收下，投递结束再处理。
	pending []frameMsg
	// completions 是"尚未结算的完成回执"暂存区（D-145）：与 intent 分开存，
	// 因为回执属于刚结算的上一回合，必须先于新 intent 落账——否则对账会错配 turn_id。
	completions []frameMsg
	// pendingActs 是"等到点没回执"的派发登记（T6）：迟到回执靠它认领成
	// "过期但合法"的结论。只被本协程读写（runPlan 与主循环同一个 goroutine），不加锁。
	pendingActs map[string]pendingAct
	// toolWait 是派发回执的等待窗口；为 0 时取 `ToolWait`（测试注入更短值）。
	toolWait time.Duration
	// grantAbsentNoted 是 T21-A 的"空授予面已记账"标记：每会话只记一次，不按动作刷链。
	// 只被本协程读写（派发与扇出都在回合主循环里），不加锁。
	grantAbsentNoted bool
	// selfAssertFails 是本连接上**连续**的用户自证失败次数（Q-P20-3 的落地：只拒该条，
	// 到阈值才退避并结束会话）。只在回合主循环里读写，与 grantAbsentNoted 同一个协程，不加锁。
	selfAssertFails int
	// in 是读协程到消费方的帧通道（T8）；done 关闭即"本连接收尾"。
	//
	// 只有读协程往 in 里送、只有本协程从 in 里取：一个消费方，不需要额外锁。
	in        chan frameIn
	done      chan struct{}
	readOnce  sync.Once
	doneOnce  sync.Once
	readErr   error
	readErrMu sync.Mutex
	// pendingTurnID 是最近一次下发 result 的回合号：只用于诊断消息里的 "want" 提示
	// （D-151 起匹配改看 issued 窗口，不再只看这一个）。
	pendingTurnID string
	// issued 是本连接下发过 result 的回合窗口（D-151）。
	//
	// 为什么不能只认"最近一回合"：一个回合的产物类各有各的完成时刻——正文显示完在
	// 毫秒级，语音播完在秒级，媒体放完可能几十秒后；后者很可能在**下一轮 intent 之后**
	// 才到。只留一个 pendingTurnID 会把合法的晚到回执判成串回合，用户说的"音乐完毕
	// 也要上事实链"就永远落不了账。窗口内的回合号都是本连接自己下发的，不会错认。
	issued []*issuedTurn
	// trace 是本回合面向对账的观察事件（P15.3）：只由本协程写，回合尾结算后丢弃。
	trace []TraceEvent
	// mediaActs 是"已起播、还没收到终态"的媒体动作（T16）：按 action_id 记派发参数，
	// 供后续到达的 `act/result{stage}` 落成 `tool/result`。只被本协程读写。
	mediaActs map[string]toolPlan
	// playingAction 是当前正在播的那个 action_id（空＝没有在播）。
	//
	// 它是 M5（抢喇叭）的唯一输入：语音决策要靠它判断"喇叭被占着"，否则就会在音乐
	// 正在播的时候再叠一段播报。跨回合保留是刻意的——一次播放会跨越多个回合。
	playingAction string
	// mediaStageWait / mediaCancelWait 是媒体阶段与取消确认的等待窗口（测试注入更短值）。
	mediaStageWait  time.Duration
	mediaCancelWait time.Duration
	// canceledActs 是"已发出取消"的动作（T16）：它们的迟到回执不得再写成新事实。
	canceledActs map[string]bool
	// ctlMu 守住控制面业务消息的状态：`credit` 的额度与 `turn/cancel` 的标记。
	//
	// 读写跨协程：读协程就地记（`readloop.go` 的 `KindControl` 分支），回合协程取额度、
	// 查取消。放在这里而不是单独结构，是为了让"哪些状态属于这条连接"一眼可见。
	ctlMu       sync.Mutex
	creditOn    bool
	creditAvail int
	creditWin   int
	// finalOnly 是 B11① 单回合档位（credit.final_only）：由 ctlMu 保护，回合开始取一次即清。
	finalOnly    bool
	cancelIntent string
	cancelTurn   string
	// turnCancel 是**在途回合**的取消函数（B7①）：`turn/cancel` 到达时直接触发，
	// 让底层提供方（HTTP/SSE）当场断，而不是等它在下一个检查点发现"原来已被取消"。
	// nil 表示此刻没有在途回合（取消只记标记，交给下一回合开始前的检查点）。
	turnCancel context.CancelFunc
	// ctlSig 是控制面状态的唤醒信号（容量 1，只做通知不承载数值）。
	ctlSig chan struct{}
}

// frameMsg 是一帧暂存的业务消息。
type frameMsg struct {
	typ  string
	body map[string]any
}

// maxIssuedTurns 是完成回执可回看的回合窗口深度。
//
// 8 的理由：媒体类回执的迟到尺度是"一首歌"级，而回合间隔是"一句对话"级，8 轮足够覆盖
// 几十秒的晚到；再大只是让一个已断连的会话多留几条无用回合号（本结构随连接回收）。
const maxIssuedTurns = 8

// issuedTurn 是一个已下发 result 的回合及其已落账的产物类（D-151）。
//
// settled 的键是产物类名（wire.ClassText 等），值为"该类回执已入链"。去重放在这里
// 而不是审计链上：客户端重发同一回执（网络重试、端侧重连重放）不该在事实链上留下
// 两条一模一样的"播完了"。
type issuedTurn struct {
	id string
	// intent 是声明了这个回合号的那条 intent（`A16`/`D-212`）。
	//
	// `hbs/8` 起 `turn_id` 由端侧声明、进了 `intent_core`；去重表原来只记回合号，
	// 于是**另一条 intent** 复用同一个号时会静默继承前一条的 `settled` 集合，
	// 它的完成回执被当成重复吞掉。记下声明者，才能把"续跑复用"与"重号冒用"分开。
	intent string
	// settled 的键是产物类名（wire.ClassText 等），值为"该类回执已入链"。去重放在这里
	// 而不是审计链上：客户端重发同一回执（网络重试、端侧重连重放）不该在事实链上留下
	// 两条一模一样的"播完了"。
	settled map[string]bool
}

// issueTurn 记一个刚下发 result 的回合，并淘汰窗口外的旧回合。
func (l *turnLoop) issueTurn(turnID, intentID string) {
	for _, t := range l.issued {
		if t.id == turnID { // 续跑/重放不重复登记，已落账的类保持已落账
			return
		}
	}
	l.issued = append(l.issued, &issuedTurn{id: turnID, intent: intentID, settled: map[string]bool{}})
	if len(l.issued) > maxIssuedTurns {
		l.issued = l.issued[len(l.issued)-maxIssuedTurns:]
	}
}

// turnClaimedBy 返回窗口里声明了该回合号的 intent；窗口里没有则返回空串。
//
// `A16`：只判"另一个 intent 是否已经在用这个号"。同一个 intent 续跑复用是合法路径
// （端侧重发、Hub 按 `Recall` 复用 `turn_id`），必须放行——否则续连会被自己的重发打死。
func (l *turnLoop) turnClaimedBy(turnID string) string {
	if t := l.findIssued(turnID); t != nil {
		return t.intent
	}
	return ""
}

// findIssued 在窗口里找回合；找不到返回 nil（调用方按串回合处置）。
func (l *turnLoop) findIssued(turnID string) *issuedTurn {
	for _, t := range l.issued {
		if t.id == turnID {
			return t
		}
	}
	return nil
}

// pendingCap 是"投递期提前到达的 intent"暂存上限（H15）。
//
// 正常只会有 1 条（客户端在收到 result 后立刻发下一条），留 1 条余量覆盖端侧重发；
// 再多只可能来自对端灌帧，此时按"对端在攻击"拒绝并断连，与 recvIgnoreLimit 同档。
const pendingCap = 2

// buffer 暂存一条投递期到达的帧；超过上限返回 false，由调用方拒绝并断连。
func (l *turnLoop) buffer(typ string, body map[string]any) bool {
	if len(l.pending) >= pendingCap {
		return false
	}
	l.pending = append(l.pending, frameMsg{typ: typ, body: body})
	return true
}

func (l *turnLoop) pop() (string, map[string]any, bool) {
	if len(l.pending) == 0 {
		return "", nil, false
	}
	f := l.pending[0]
	l.pending = l.pending[1:]
	return f.typ, f.body, true
}

// bufferCompletion 暂存一条完成回执；与 intent 分队列，保证结算顺序。
func (l *turnLoop) bufferCompletion(body map[string]any) {
	l.completions = append(l.completions, frameMsg{typ: wire.TypeActResult, body: body})
}

func (l *turnLoop) popCompletion() (frameMsg, bool) {
	if len(l.completions) == 0 {
		return frameMsg{}, false
	}
	f := l.completions[0]
	l.completions = l.completions[1:]
	return f, true
}

// turnSeed 是"接着跑"所需的全部差异（续连用），新建连接传 nil。
//
// 只有两项：**同一代次管理器**与**接收侧水位**。前者决定用哪把钥匙解帧（含上一代
// `kid`，轮换过的会话必须两代都能解），后者决定"哪些 seq 算倒退"。
// 写侧序号不从 seed 来——它由调用方写进 `*seq`，因为发 `resume/ok` 那一步就已经
// 要从 `rec.sentSeq` 往下排了。
type turnSeed struct {
	rk        *rekey.Manager
	recvFloor uint32
	// chain 是续连时接上的结果帧链头（Q-P19-6）：从它继续折叠，否则本次连接折出的
	// 链会从 genesis 起算，与 Node 记住的链头永远对不上，下一次续连必被拒。
	chain sessionchain.Head
	// retain 是上一条连接留下的保留段（`hbs/8` 补尾）：接着往里登记，续连才补得出下一段。
	// 为 nil 时本连接自建一个空段。
	retain *sessionchain.Retainer
	// replay 是本次续连要补的尾：按 `seq` 升序的原始帧，**逐字重发**、不折链、不动 `seq`。
	replay []sessionchain.Retained
}

// serveTurns 在 `ready` 之后接管连接，直到对端关闭或读超时。
func (a *Authenticator) serveTurns(conn net.Conn, seq *uint32, sess *Session, keys kdf.Keys) {
	a.serveTurnsWith(conn, seq, sess, &keys, nil)
}

// serveTurnsWith 是 `serveTurns` 的实现，多一个 `seed`：非 nil 时复用既有会话的
// 代次管理器与接收水位（§6.5 续连，`D-170` 的 `B①`）。
//
// `keys` 用指针是为了让"续连不需要新密钥"这件事在签名上就看得见：seed 非 nil 时它可以被忽略。
func (a *Authenticator) serveTurnsWith(conn net.Conn, seq *uint32, sess *Session, keys *kdf.Keys, seed *turnSeed) {
	var rk *rekey.Manager
	var sealer framecodec.Sealer
	if seed != nil && seed.rk != nil {
		// 续连：沿用原会话的代次管理器（当前代 + 上一代都在里面）。
		rk = seed.rk
		s, err := rk.Sealer()
		if err != nil {
			a.note(sess, "resume_sealer_failed", map[string]any{"err": err.Error()})
			_ = conn.Close()
			return
		}
		sealer = s
	} else {
		// §14.1.1 rekey：把已派生的 kid=0 密钥交给代次管理器接管（Adopt 不重算），
		// 之后本连接收发帧都从 `l.sealer` 取当前代——切代只换这一个字段。
		rk = rekey.New(func() [32]byte {
			tr, _ := sess.Transcript() // 未握手时为零值；serveTurns 只在 ready 之后调用
			return tr
		}(), wire.SidTag(sess.ID()))
		if keys == nil {
			a.note(sess, "serve_turns_no_keys", nil)
			_ = conn.Close()
			return
		}
		rk.Adopt(*keys)
		sealer = rekey.Wrap(*keys)
	}

	l := &turnLoop{
		a: a, conn: conn, sess: sess,
		sealer: sealer,
		rk:     rk,
		seq:    *seq,
		tag:    wire.SidTag(sess.ID()),
		// T1：写预算由装配注入（测试可缩短），0 时取 WriteBudgetDefault。
		writeBudget: a.writeBudget,
		// H12：空闲窗口同样由装配注入（门禁压到秒级），0 时取 TurnIdleTimeout。
		idleTimeout: a.idleTimeout,
		// A10：等授信的上界单独注入；0 时与空闲窗口同源默认。
		creditWait: a.creditWait,
	}
	l.recvSeq = &atomic.Uint32{}
	l.chain = sessionchain.Genesis()
	if seed != nil {
		l.recvFloor = seed.recvFloor
		l.recvSeq.Store(seed.recvFloor)
		if seed.chain.Complete() || seed.chain.Seq > 0 {
			l.chain = seed.chain
		}
	}
	defer func() {
		// 先关帧管道：读协程可能正卡在 `deliver`（通道满）或 `ReadSealed` 上，
		// 关 done 让它从 deliver 退出，随后的 conn.Close 解开 ReadSealed。
		l.closeReadPipe()
		// l.seq 的读取必须与广播写同锁：D-150 起本连接可能在别的 goroutine 里被
		// 扇出写帧（FanoutTurn 已取的组快照可能包含刚退出的自己），无锁读会撞上写。
		l.writeMu.Lock()
		*seq = l.seq
		l.writeMu.Unlock()
		// C4（D-189）：先停写调度器，再关连接——已排队的写请求回 errWriterStopped，
		// 等待者不会永久阻塞；`*seq` 已在上面落定，不影响续连的 nonce 口径。
		l.closeWriter()
		// §6.5：退出前把会话冷藏（`D-170` 的 `B①`）。必须放在 `*seq` 落定之后——
		// 记一个比实际发帧数小的序号，续连后就会撞上已用过的 nonce。
		a.rememberResumable(sess, l, rk)
		_ = conn.Close()
	}()

	// D-150：广播订阅**推迟到补尾之后**（`A15`/`D-212`）。登记早了，补尾期间任何扇入
	// 都会与本连接的补尾并发写同一条 socket——顺序问题在下面 `replayTail` 之后处理。

	l.initFramePipe()
	// P18.6（`D-220`①）：**补尾已从正确性路径移除**。
	//
	// 原实现按原 `seq` 逐字重发保留段，用"重传"补上端侧缺口；它带来的复杂度（跨代不可补、
	// 缺口长度上限、链头必须逐格连续、nonce 复用边界）远超收益。替代路径是一条：
	// **链头对不上就退回全握手**，由端侧重发 intent 重跑该回合，端侧凭 `chunk_index==0`
	// 重置拼装器（`B13①`）整批重收。代价是多一次认证与一次模型调用，收益是只有一条路径。
	// 保留段已无读者，本连接不再登记它（见 `rememberResumable` 的口径）。

	// D-150 + `A15`：补尾落完才登记广播订阅。摘除必须与登记成对——留下"已死的订阅者"
	// 会让后续每个回合白付一次写预算；defer 覆盖读失败/超时/对端关闭三条退出路径。
	if a.groups != nil {
		// T21-A：同一处登记"本连接是否被授予旁观角色"。扇出时只拿得到 session id，
		// 判"谁能看"要靠这张表；登记与摘除必须成对，否则会留下"已死的授予"。
		a.markObserve(sess.ID(), sess.ObserveGranted())
		if err := a.groups.Subscribe(a.sceneRef, streamfanout.Subscriber{
			ID:       sess.ID(),
			SendTurn: l.sendBroadcast,
		}); err != nil {
			a.clearObserve(sess.ID())
			a.note(sess, "broadcast_subscribe_failed", map[string]any{"err": err.Error()})
		} else {
			defer func() {
				a.groups.Unsubscribe(a.sceneRef, sess.ID())
				a.clearObserve(sess.ID())
			}()
		}
	}

	stopHB := l.startHeartbeat()
	defer stopHB()
	for {
		// 先消化投递期暂存的完成回执，再消化 intent：回执属于刚结算的上一回合，
		// 必须先落账，否则新一轮 intent 改写了 pendingTurnID 会让回执对不上。
		if msg, ok := l.popCompletion(); ok {
			if !l.handleCompletion(msg.body) {
				return
			}
			continue
		}
		if typ, body, ok := l.pop(); ok {
			if typ == wire.TypeIntent {
				if !l.handleIntent(body) {
					return
				}
			}
			continue
		}
		// T8：读帧与校验都在读协程里做，这里只等帧；空闲判定改成"消费侧超时"。
		//
		// 为什么空闲判定要放到消费侧：读侧一旦不再设读超时（它必须能一直读），
		// "多久没帧"就只有消费侧知道。超时即关连接，读协程随之退出。
		//
		// H12：窗口喂给"最近一次成功读帧"（`lastReadMs`），不是"最近一条业务帧"——
		// pong/ping/rekey 都在读协程就地处理、不进通道，按业务帧计时心跳不救场。
		fi, err := l.nextFrame(l.effectiveIdle())
		if err != nil {
			reason := "turn_read_failed"
			if errors.Is(err, os.ErrDeadlineExceeded) {
				reason = "turn_idle"
			}
			a.note(sess, reason, map[string]any{"err": err.Error()})
			a.event(audit.TypeSessionDisconnected, sess.DeviceID(), sess.ID(), "", map[string]any{
				"reason": reason,
			})
			return
		}

		typ, body := fi.typ, fi.body
		switch typ {
		case wire.TypeIntent:
			if !l.handleIntent(body) {
				return
			}
		case wire.TypeActResult:
			// D-145：完成回执（或误送的非完成形状回报）。非完成形状不是本通道的
			// 合法帧——派发/语音回报应由 handleIntent 内的 recv 同步消费，走到这里
			// 说明时序错乱，按未知消息处理（回错误帧、落审计、连接保留）。
			if wire.IsCompletion(body) {
				if !l.handleCompletion(body) {
					return
				}
			} else if l.settleMediaFrame(body) {
				// T16：这是回合外到达的媒体阶段回报（起播后的 `completed`/`interrupted`）。
				// 媒体播完的时刻通常在回合结束之后，所以必须在这里接，而不能只在
				// 派发的等待窗口里接——否则"播完了"这件事要到下一次派发才被看见。
			} else if l.settleLateAct(body) {
				// T6：这是"等到点没回执、后来又回了"的那条回执。把它认成一条
				// "过期但合法"的结论（写 `tool/result{late:...}`），而不是记
				// `unexpected_act_result`——后者会让链上只剩"帧来错了"这一句话。
			} else {
				l.a.event(audit.TypeSessionDegraded, l.sess.DeviceID(), l.sess.ID(), "", map[string]any{
					"reason": "unexpected_act_result", "type": typ,
				})
				_ = l.send(wire.TypeError, wire.ErrorBody(CodeBadIntent))
			}
		default:
			// 未知消息名：回帧 + 落审计，连接保留，让对端看到"发错了"而不是"掉了"。
			a.event(audit.TypeSessionDegraded, sess.DeviceID(), sess.ID(), "", map[string]any{
				"reason": "unknown_message", "type": typ,
			})
			_ = l.send(wire.TypeError, wire.ErrorBody(CodeBadIntent))
		}
	}
}

// validIntentShape 只判"这一条 intent 的形状能不能进回合状态机"。
//
// 拆出来的理由（P18.2 遗留、D-223 改归 P18.4）：这是无副作用检查之外唯一会
// "只拒该条、保住连接"的分支（坏形状回 error 帧后 return true），与后面
// "会话不符即断链"的收尾口径不同，不能混在主流程里靠阅读分辨。
func (l *turnLoop) validIntentShape(body map[string]any) (ok, keepConn bool) {
	if bodyString(body, "intent_id") == "" || bodyString(body, "text") == "" {
		l.a.event(audit.TypeSessionDegraded, l.sess.DeviceID(), l.sess.ID(), "", map[string]any{
			"reason": "bad_intent",
		})
		_ = l.send(wire.TypeError, wire.ErrorBody(CodeBadIntent))
		return false, true
	}
	if sid := bodyString(body, "session_id"); sid != l.sess.ID() {
		l.reject(CodeBadIntent, "intent.session_id 与会话不符")
		return false, false
	}
	return true, true
}

// streamResult 把一份已落链的回复投递给本连接：流式分片或单帧，随后结算去重索引。
//
// 顺序不可换：B9① 规定"末帧写成功之后才 Settle"；把 Settle 放在循环前会让
// 写失败的重发被去重挡住，端侧永远等不到正文。返回 false 表示连接应当结束。
func (l *turnLoop) streamResult(intentID, turnID, owner, reply, textSum, replySum string,
	finalOnly bool, frameStart time.Time) bool {
	// D-146 阶段 B：streamChunks>0 时按累计正文切成多帧增量下发（result body 正文扩展，
	// 不新增消息名）；否则保持原样单帧。分片失败按 fail-closed 处理（不回半截回复）。
	if l.a.streamChunks > 0 {
		// B11①：`final_only` 用单帧全文等价实现"只发末帧"——帧上 `chunk_index=0`、
		// `chunk_total=1`、`final=true`，累计摘要覆盖全文，端侧 Assembler 照常收齐。
		// 这样慢链路只付一帧，且不引入第二套拼装口径。
		chunks := []streamfanout.Chunk{streamfanout.Single(reply)}
		var serr error
		if !finalOnly {
			chunks, serr = streamfanout.Split(reply, l.a.streamChunks)
		}
		if serr != nil {
			l.failClosed("流式分片失败: " + serr.Error())
			return false
		}
		soFar := ""
		sent := 0
		for _, c := range chunks {
			// B4（hbs/8）：取消在读协程就地登记，这里每帧前查一次——取消的意义是
			// "下一帧不再发"，而不是"整批发完再说"。
			if l.canceled(intentID, turnID) {
				return l.settleCanceled(intentID, turnID, owner, sent, soFar, chunks, frameStart)
			}
			// B1（hbs/8）：发流式帧之前先耗一格授信。未协商授信的连接立即放行（旧语义），
			// 授信面启用后窗口耗尽即等——丢帧会把"对端慢"变成客户端拼装缺片。
			//
			// A6（H23）：等额度也认取消。取消与期限同时到按取消收口，否则日志会把
			// "用户点了停"记成"对端不授信"，把归因指向错误的一端。
			if cerr := l.takeCredit(intentID, turnID); cerr != nil {
				if errors.Is(cerr, errTurnCanceled) {
					return l.settleCanceled(intentID, turnID, owner, sent, soFar, chunks, frameStart)
				}
				l.failClosed("授信等待失败: " + cerr.Error())
				return false
			}
			soFar += c.Delta
			// B2（hbs/8）：中间帧的信封正文只带本帧增量，末帧带全文。
			// 累计正文的校验凭据是 `cumulative_digest`（拼装器逐帧比它），信封的 `text`
			// 不承载累计值——"要不要在信封里重复累计"这件事定死在这里：只带增量。
			// 两处都给会让客户端分不清"text 是增量还是累计"，`hbs/8` 之前的老读法
			// 就是这么糊的（按累计读中间帧会看到正文变短，误判成"回复被截断"）。
			text := c.Delta
			if c.Final {
				text = reply
			}
			if serr := l.send(wire.TypeResult, wire.StreamResultBody(
				intentID, l.sess.ID(), turnID, text, c.Body())); serr != nil {
				return false
			}
			sent++
		}
		l.clearCancel()
		// D-150：同一批分片再扇出到同场景其它在线连接（来源连接已按权威序直发，不重复）。
		l.broadcastTurn(intentID, turnID, chunks)
	} else {
		_ = l.send(wire.TypeResult, wire.ResultBody(intentID, l.sess.ID(), turnID, reply))
		// 非流式回合同样广播：广播与分片是两件独立的事，不开分片的场景也要能扇出。
		l.broadcastTurn(intentID, turnID, []streamfanout.Chunk{streamfanout.Single(reply)})
	}
	// B9①（P18.5）：末帧已写成功，才把去重索引落盘。
	//
	// 位置的关键：`l.send` 返回 nil 只代表"进了写调度器的队列且写成功了"，
	// 所以结算点放在单帧分支与分片循环**之后**；任何一次 `return false`（写失败、
	// 取消收口走的是 `settleCanceled` 自己的结算路径）都不会走到这里。
	// 由此得到一条可判定的性质：**没有结算记录 ⇒ 端侧没收到完整正文**，重发即重来。
	if err := l.a.turns.Settle(intentID, turnID, textSum, replySum, time.Now()); err != nil {
		l.failClosed("去重索引落盘失败: " + err.Error())
		return false
	}
	return true
}

// handleIntent 处理一次 intent；返回 false 表示连接应当结束。
func (l *turnLoop) handleIntent(body map[string]any) bool {
	if ok, keepConn := l.validIntentShape(body); !ok {
		return keepConn
	}
	intentID := bodyString(body, "intent_id")

	// 状态机守"同一会话第二个 intent 不覆盖第一个"：已有在途回合则拒。
	if err := l.sess.BeginTurn(); err != nil {
		l.reject(CodeBadIntent, "会话已在回合中："+err.Error())
		return false
	}
	defer l.sess.EndTurn()
	// B4：进入新回合先清掉上一次的取消标记——指向未开始回合的取消没有意义，
	// 留着只会在下一回合的流式循环里误伤。
	l.clearCancel()
	// P16：在线会话表记一笔回合数（只为运维视图，不参与判定）。
	l.a.table.turn(l.sess.ID())
	// B11①：`credit.final_only` 只作用于这一回合；取一次即清，避免一条授信
	// 被后续回合无限复用（"本回合只发末帧"的语义边界）。
	finalOnly := l.takeCreditFinalOnly()
	frameStart := time.Now()

	// resumedTurnID / resumedTextSum 是"上次只落了 intent"的续跑点。
	//
	// `hbs/8`：`turn_id` 优先采纳端侧声明的那个（它进了 `intent_core`，是签名覆盖的真值），
	// 缺省仍用 `"t-" + intent_id`（`wire.TurnIDForIntent`，与端侧同一条公式）。
	turnID := turnIDOf(body, intentID)
	// `A16`（`D-212`）：`hbs/8` 起 `turn_id` 由端侧声明（进了 `intent_core`，是签名覆盖的值）。
	// 另一个 intent 已在用这个号时，去重表会把前一条的 `settled` 集合借给它，它的完成回执
	// 被当重复静默吞掉——链上因此少一条"播完了"而没人知道。派发前判违例：只拒该条、保住
	// 连接、落一条降级事实。同一个 intent 续跑复用 `turn_id` 是合法路径（`Recall` 会复用
	// 上次的号），必须放行，否则续连会被自己的重发打死。
	if owner := l.turnClaimedBy(turnID); owner != "" && owner != intentID {
		l.a.event(audit.TypeSessionDegraded, l.sess.DeviceID(), l.sess.ID(), "", map[string]any{
			"reason": "turn_id_reused", "turn_id": turnID, "claimed_by": owner,
		})
		_ = l.send(wire.TypeError, wire.ErrorBody(CodeBadIntent))
		return true
	}
	text := bodyString(body, "text")
	// `hbs/8` 用户自证：有 `user_sig` 即必须验过；无则按 P3 不判用户级。
	// 放在 `Recall` 之前是刻意的：重放/续跑也不该绕过验签——先验，再谈有没有落过账。
	//
	// `Q-P20-3`（v0.1.201）：验不过**只拒这一条**（结束本回合、保住连接），
	// 连续到 `MaxConsecutiveFail` 次才按退避结束本会话。三态分开的理由见 `selfAssertOutcome`：
	// "这条不收"与"这条连接不要了"是两个决定，压成一个布尔量必有一半错。
	switch l.selfAssertUser(body, intentID, text) {
	case selfAssertRejected:
		return true
	case selfAssertStop:
		return false
	}
	// P15.3：本回合的观察事件从零开始（重放/续跑不继承上一回合的账本）。
	l.trace = l.trace[:0]
	resumedTurnID := ""
	resumedTextSum := ""
	if rec, dup := l.a.turns.Recall(intentID, time.Now()); dup {
		if rec.replySum != "" {
			// 已结算：不新增事件、不换 turn_id，只把上次的 result 重放一遍（正文不重放）。
			// `A11`（`D-212`）：标记的前缀与形状由 `wire.IsReplayMarker` 一处定义，
			// 端侧按同一判据识别——它**不是**回复正文，不得进账本/回执。
			_ = l.send(wire.TypeResult, wire.ResultBody(
				intentID, l.sess.ID(), rec.turnID, wire.ReplayMarkerPrefix+intentID))
			return true
		}
		resumedTurnID, resumedTextSum = rec.turnID, rec.textSum
		turnID = resumedTurnID
	}
	// P13.5：回合编排抽到 `internal/l1/turn`，Hub 只负责落链与回帧；
	// P14.2：带归属调用（会话/用户/场景），提供方实现 `Contextual` 时走 LLM。
	owner := l.sess.UserID()
	if owner == "" {
		owner = l.sess.DeviceID()
	}
	// F-02：HornetHarness 唯一准入检查点（规划 §6.2、ADR-01 §2.3）。
	//
	// 位置是钉死的：owner 解析之后、recallMemory 之前。往前挪会让同会话第二 intent 被
	// 误判成过载（`BeginTurn` 的断连语义在前面），往后挪会让拒绝发生在回合内——那属于
	// 未定义终态。已结算 replay 在上面就返回了，因此不经过这里，也不重复扣配额。
	//
	// 拒绝的三件事必须同时成立：落 `session/degraded`、回 `TypeError`、保住连接
	// （与 `turn_id` 复用分支同形）；不写幂等记录、不计费。
	lease, admitReject := l.a.admitTurn(l.sess, owner, intentID, turnID)
	if admitReject != nil {
		l.a.event(audit.TypeSessionDegraded, l.sess.DeviceID(), l.sess.ID(), owner, map[string]any{
			"reason": "admission", "detail": admitReject.Reason, "code": admitReject.Code,
			"intent_id": intentID, "turn_id": turnID,
		})
		_ = l.send(wire.TypeError, wire.ErrorBodyWithReason(admitReject.Code, admitReject.WireReason()))
		return true
	}
	// 租约必须在任何出口归还：槽位等 TTL 回收会让后续回合白等一个租约周期。
	defer l.a.releaseTurn(lease)
	// P15.3：召回只在场景声明了 `settings.memory.default_recall` 时才发生；
	// 命中摘要进本回合账本（这样"断言有依据"可被复算），正文仍留在记忆后端。
	l.recallMemory(owner, text)
	// B7①：本回合的取消信号。`turn/cancel` 由读协程就地登记，这里把它同时接到 ctx 上——
	// 只记标记的话，"取消"要等到提供方自己返回才生效，模型钱已经花了；接上 ctx 后
	// 取消能真断在途调用（HTTP/SSE），这是"取消能省钱"的唯一实现方式。
	ctx, cancelTurn := context.WithCancel(context.Background())
	// F-02：租约随 ctx 传进 `RunTurn` 与模型治理层；回退调用复用同一回合租约（A-02 §2.2）。
	ctx = ContextWithTurnLease(ctx, lease)
	l.setTurnCancel(cancelTurn)
	defer func() {
		l.setTurnCancel(nil)
		cancelTurn()
	}()
	rec, rerr := l.a.runner.RunTurn(ctx, turn.Meta{
		SessionID: l.sess.ID(), UserID: owner, SceneRef: l.a.sceneRef,
	}, intentID, text)
	if rerr != nil {
		// 取消导致的失败不是"编排失败"：它该收口成一条 `turn_canceled` 的回合，
		// 而不是把连接按 `BAD_INTENT` 掐掉（用户喊停 ≠ 请求非法）。
		if errors.Is(rerr, context.Canceled) && l.canceled(intentID, turnID) {
			textSum := turn.Digest(text)
			if err := l.a.appendTurn(audit.TypeTurnIntent, l.sess, intentID, turnID, textSum, ""); err != nil {
				l.failClosed("intent 落链失败: " + err.Error())
				return false
			}
			l.a.turns.MarkPending(intentID, turnID, textSum, time.Now())
			return l.settleCanceledUndispatched(intentID, turnID, owner, textSum, "", frameStart)
		}
		l.reject(CodeBadIntent, "回合编排失败："+rerr.Error())
		return false
	}
	turnID = rec.TurnID
	textSum := rec.TextDigest
	if resumedTurnID != "" {
		textSum = resumedTextSum
	}
	if resumedTurnID == "" {
		if err := l.a.appendTurn(audit.TypeTurnIntent, l.sess, intentID, turnID, textSum, ""); err != nil {
			l.failClosed("intent 落链失败: " + err.Error())
			return false
		}
		// 落一条"未结算"内存记录：只落了 intent 的连接被杀时，同一进程内的重发
		// 要能续跑同一 turn_id，而不是在链上再落一条 turn/intent（T11：不落盘）。
		l.a.turns.MarkPending(intentID, turnID, textSum, time.Now())
	}
	reply := rec.Reply
	replySum := rec.ReplyDigest
	// P15.1 固定顺序：render/plan → dispatch → tool/result → turn/result →（语音投递）。
	// 决策先落链再派发，是为了让"派发依据"可回溯；派发在 `turn/result` 之前，
	// 使"动作已执行"成为回合结果的一部分，而不是结果之后的可选附加。
	plan, hasPlan := l.prepareSpeech(turnID, owner, reply)
	// B7②（D-199）：派发**之前**再过一次取消。
	//
	// 取消由读协程就地登记，而此前的唯一检查点在流式循环里——那已经在三次派发之后了。
	// 危害最大的不是"多花一次模型钱"，是"用户已经喊停，受控动作照发"。
	// 这里只跳过三次派发，**落链与去重照做**：`turn/intent` 已落，若不落 `turn/result`，
	// 这条 intent 会留在 pending 里，同一 intent 重发就会再走一遍派发——重复执行比不执行更危险。
	if l.canceled(intentID, turnID) {
		return l.settleCanceledUndispatched(intentID, turnID, owner, textSum, replySum, frameStart)
	}
	// 动作的输入取用户原文：`echo.route` 路由的是这一轮用户说了什么，不是模型回复。
	if !l.dispatchTool(turnID, owner, text) {
		return false
	}
	// P15.2 受控执行在只读动作之后：它要等审批，串行保证同一回合不会并发两个动作。
	if !l.dispatchActuate(turnID, owner, text) {
		return false
	}
	// T16：媒体动作放在 `turn/result` 之前、且**只等起播**。等人播完会把整个回合成
	// 一段最长的媒体时长，而"正在播"本身就是回合的产物；播完的回执由主循环接住。
	if !l.dispatchMedia(turnID, owner, text) {
		return false
	}
	if err := l.a.appendTurn(audit.TypeTurnResult, l.sess, intentID, turnID, textSum, replySum); err != nil {
		l.failClosed("result 落链失败: " + err.Error())
		return false
	}
	// B9①（P18.5）：去重索引**不在这里**落盘。原写法在发帧之前就 `Settle`，
	// 后果是"索引已结算、帧没写出去"——同一 intent 的重发被去重索引挡在门外，
	// 端侧永远等不到那一回合的正文（表现为"重发了却什么都没有"）。
	// 现在改为末帧写成功之后再落盘（见本函数末尾），写失败即不结算。
	if rec.Fallback {
		// 回退不是成功：落回退事件、写 0 计量、结果正文带显式回退标记。
		l.a.event(audit.TypeProviderFallback, l.sess.DeviceID(), l.sess.ID(), owner, map[string]any{
			"turn_id": turnID, "provider": rec.Provider, "reason": rec.FallbackReason,
		})
	} else if err := l.a.recordTurnMeter(rec, owner, l.sess.ID()); err != nil {
		l.a.event(audit.TypeSessionDegraded, l.sess.DeviceID(), l.sess.ID(), owner, map[string]any{
			"reason": "meter_degraded", "detail": err.Error(),
		})
		_ = l.send(wire.TypeError, wire.ErrorBody("INTERNAL"))
		return false
	}

	// 投递与结算收口到 streamResult；B9① 的"写成功之后才 Settle"仍在同一处判定。
	if !l.streamResult(intentID, turnID, owner, reply, textSum, replySum, finalOnly, frameStart) {
		return false
	}
	// D-145：记下本回合号，供随后到达的完成回执对账（防串回合的回执被当成上一回合的）。
	// D-151：登记进窗口——一个回合的多个产物类回执可能分多条、且可能晚于下一轮 intent 到达。
	l.pendingTurnID = turnID
	l.issueTurn(turnID, intentID)
	// P16：帧级结构化日志（只落运行日志，不进审计链）。
	l.frame("intent", map[string]any{
		"intent_id": intentID, "turn_id": turnID, "code": "ok", "final_only": finalOnly,
	}, frameStart)
	// P15.3：`result` 之后结算反思——结论落链、lesson 出口写记忆；失败按 I6 处理。
	if !l.settleCognition(turnID, owner) {
		return false
	}
	// P14.3：`result` 之后按 render plan 投递语音；文本已送达，语音失败只落回退事件。
	if hasPlan && !l.deliverSpeech(turnID, owner, reply, plan) {
		return false
	}
	return true
}

// handleCompletion 结算一条客户端完成回执（D-145 / D-151）。
//
// 判定顺序（先结构、后签名、后对账、最后去重）：
//  1. ParseCompletion：完整字段 + 专用 completion slot（含产物类）+ (类, outcome) 矩阵；
//  2. VerifyActSig：用注册表里的设备公钥验签（不接受 hello 自称的公钥）；
//  3. issued 窗口：turn_id 必须是本连接下发过的回合（防串回合的回执）；
//  4. effects_digest 必须由回执自带正文复算一致（防"签了但正文被换"）；
//  5. 去重：同一 (turn_id, 类) 只入链一次（防重发在链上压出两条同样的"播完了"）。
//
// 为什么去重排在验真之后：先判重会把"重发的合法回执"和"伪造的重复帧"混成一件事，
// 伪造帧应当以摘要不符被点名，而不是被一句"重复"盖过去。
//
// 任一步不过：落 `session/degraded` 审计 + 回错误帧，连接保留（与未知消息同口径）。
// 全部通过：落一条 `audit.TypeToolResult`（复用既有事件类型，不扩事件闭集），
// turn_id/action_id/outcome/class 进 payload；不新增审计事件名（D-142 的 b 起步裁决）。
func (l *turnLoop) handleCompletion(body map[string]any) bool {
	f, err := wire.ParseCompletion(body)
	if err != nil {
		l.a.event(audit.TypeSessionDegraded, l.sess.DeviceID(), l.sess.ID(), "", map[string]any{
			"reason": "bad_completion", "detail": err.Error(),
		})
		_ = l.send(wire.TypeError, wire.ErrorBody(CodeBadIntent))
		return true
	}
	a := nodeexec.ActResult{
		TurnID: f.TurnID, ActionID: f.ActionID, Outcome: f.Outcome,
		EffectsDigest: f.EffectsDigest, ApprovalRef: f.ApprovalRef,
		Executor: f.Executor, UserID: f.UserID, Sig: f.Sig, Payload: f.EffectsText,
	}
	if !nodeexec.VerifyActSig(l.sess.NodePub(), a) {
		l.a.event(audit.TypeSessionDegraded, l.sess.DeviceID(), l.sess.ID(), "", map[string]any{
			"reason": "bad_completion_sig", "turn_id": f.TurnID, "class": f.Class,
		})
		_ = l.send(wire.TypeError, wire.ErrorBody(CodeBadIntent))
		return true
	}
	it := l.findIssued(f.TurnID)
	if it == nil {
		l.a.event(audit.TypeSessionDegraded, l.sess.DeviceID(), l.sess.ID(), "", map[string]any{
			"reason": "completion_turn_mismatch", "turn_id": f.TurnID, "want": l.pendingTurnID,
			"class": f.Class,
		})
		_ = l.send(wire.TypeError, wire.ErrorBody(CodeBadIntent))
		return true
	}
	if want := nodeexec.EffectsDigest(f.EffectsText); f.EffectsDigest != want {
		l.a.event(audit.TypeSessionDegraded, l.sess.DeviceID(), l.sess.ID(), "", map[string]any{
			"reason": "completion_digest_mismatch", "turn_id": f.TurnID, "class": f.Class,
		})
		_ = l.send(wire.TypeError, wire.ErrorBody(CodeBadIntent))
		return true
	}
	if it.settled[f.Class] {
		// 重复回执：不入链（否则"播完了"这条事实会有两条），但要留痕——
		// 重复本身说明端侧重发逻辑在动，运维视图要看得见。
		l.a.event(audit.TypeSessionDegraded, l.sess.DeviceID(), l.sess.ID(), "", map[string]any{
			"reason": "completion_duplicate", "turn_id": f.TurnID, "class": f.Class,
		})
		l.a.note(l.sess, "completion_duplicate", map[string]any{
			"turn_id": f.TurnID, "class": f.Class,
		})
		_ = l.send(wire.TypeError, wire.ErrorBody(CodeBadIntent))
		return true
	}
	it.settled[f.Class] = true
	l.a.event(audit.TypeToolResult, l.sess.DeviceID(), l.sess.ID(), f.UserID, map[string]any{
		"turn_id": f.TurnID, "action_id": f.ActionID, "outcome": f.Outcome,
		"executor": f.Executor, "effects_digest": f.EffectsDigest,
		"kind": "completion", "class": f.Class,
	})
	l.a.note(l.sess, "completion", map[string]any{
		"turn_id": f.TurnID, "outcome": f.Outcome, "action_id": f.ActionID,
		"class": f.Class,
	})
	return true
}

// appendTurn 落一条回合事实；正文只用摘要，原文不进链（§10.5）。
func (a *Authenticator) appendTurn(typ string, sess *Session, intentID, turnID, textSum, replySum string) error {
	if a.audit == nil {
		return nil
	}
	_, err := a.audit.Append(audit.Record{
		Type: typ, Actor: sess.DeviceID(), Session: sess.ID(), SceneRef: a.sceneRef,
	}, map[string]any{
		"intent_id": intentID, "turn_id": turnID, "text_digest": textSum, "reply_digest": replySum,
	})
	return err
}

// recallMemory 按场景声明做一次召回；命中摘要进本回合账本，正文不离开记忆后端。
//
// 未声明召回（`settings.memory.default_recall=false`，本场景即此）时**什么也不做**：
// "默认不召回"不是"召回了但不注入"（§17.1），所以这里不落事件、不产生账本噪声。
func (l *turnLoop) recallMemory(owner, text string) {
	c := l.a.cognition
	if c == nil || !c.Injecting() {
		return
	}
	digests, err := c.Recall(owner, l.a.sceneRef, text)
	if err != nil {
		l.a.event(audit.TypeSessionDegraded, l.sess.DeviceID(), l.sess.ID(), owner, map[string]any{
			"reason": "memory_recall_denied", "detail": err.Error(),
		})
		return
	}
	if len(digests) == 0 {
		return
	}
	l.trace = append(l.trace, TraceEvent{Type: TraceMemoryRecall, Refs: digests})
}

// settleCognition 结算本回合的反思：结论落链，lesson 出口写记忆。
//
// 落链失败按 I6 fail-closed（返回 false 结束连接）；其余错误只降级记录，
// 不把"判断不成立/范围外"当成"服务不可用"。
func (l *turnLoop) settleCognition(turnID, owner string) bool {
	c := l.a.cognition
	if c == nil {
		return true
	}
	res, err := c.Settle(turnID, owner, l.trace)
	if err != nil {
		if errors.Is(err, ErrAuditWrite) {
			l.failClosed("反思落链失败: " + err.Error())
			return false
		}
		l.a.event(audit.TypeSessionDegraded, l.sess.DeviceID(), l.sess.ID(), owner, map[string]any{
			"reason": "reflect_failed", "detail": err.Error(),
		})
		return true
	}
	l.a.note(l.sess, "reflect_settled", map[string]any{
		"turn_id": turnID, "span_id": res.SpanID, "claims": res.Claims,
		"state": res.State, "exit": res.Exit,
	})
	return true
}

// frame 记一条结构化帧日志：会话、设备、帧类型、耗时（毫秒）。
//
// 它不是审计（不落链）：帧级信息量太大，进链会把审计冲成流水。但它必须**能对上**——
// 会话 id 与设备名取自真实会话，耗时取自本帧起点，便于把"慢在哪"定位到具体帧。
func (l *turnLoop) frame(typ string, fields map[string]any, started time.Time) {
	if fields == nil {
		fields = map[string]any{}
	}
	fields["type"] = typ
	fields["device"] = l.sess.DeviceID()
	fields["ms"] = time.Since(started).Milliseconds()
	l.a.note(l.sess, "frame", fields)
}

// writeBudgetFor 返回生效的单帧写预算。
func (l *turnLoop) writeBudgetFor() time.Duration {
	if l.writeBudget > 0 {
		return l.writeBudget
	}
	return WriteBudgetDefault
}

// writeFrame 带预算写一帧；写失败即判"连接已坏"（T1）。
//
// 关连接是必须的：读循环可能正阻塞在同一连接上，只有关掉才能让它退出；
// 审计只记一条（`writeFailOnce`），因为多路写点可能同时超时。
func (l *turnLoop) writeFrame(raw []byte, budget time.Duration) error {
	if err := l.conn.SetWriteDeadline(time.Now().Add(budget)); err != nil {
		return err
	}
	_, err := l.conn.Write(raw)
	_ = l.conn.SetWriteDeadline(time.Time{})
	if err != nil {
		l.failWrite(err)
		return err
	}
	return nil
}

// failWrite 记一条"写不出去"的断连事实并关连接（每个连接一次）。
func (l *turnLoop) failWrite(err error) {
	l.writeFailOnce.Do(func() {
		reason := "write_failed"
		var ne net.Error
		if errors.As(err, &ne) && ne.Timeout() {
			reason = "write_timeout"
		}
		l.a.event(audit.TypeSessionDisconnected, l.sess.DeviceID(), l.sess.ID(), "", map[string]any{
			"reason": reason, "detail": err.Error(),
		})
		_ = l.conn.Close()
	})
}

// touchRead 记一次"读有进展"（T2）：任何成功读出的帧都算。
func (l *turnLoop) touchRead() {
	atomic.StoreInt64(&l.lastReadMs, time.Now().UnixMilli())
}

// send 回一帧业务消息；seq 只在这里自增，保证全连接单调。
func (l *turnLoop) send(typ string, body map[string]any) error {
	return l.enqueueFrame(typ, body, false)
}

// sendCtrl 同 send，但进**控制队列**（C4/D-189）：`error` 这类帧不该排在数据帧后面。
func (l *turnLoop) sendCtrl(typ string, body map[string]any) error {
	return l.enqueueFrame(typ, body, true)
}

// enqueueFrame 是 send/sendCtrl 的共同实现：seq 与编码在 `writeMu` 内，
// 写 socket 交给写调度器（控制帧插队，数据帧队列满即失败）。
func (l *turnLoop) enqueueFrame(typ string, body map[string]any, ctrl bool) error {
	l.writeMu.Lock()
	l.seq++
	seq := l.seq // seq 在编码期就占住：写失败也不能重用（nonce = seq‖kid‖sid_tag）
	raw, err := wire.EncodeApp(seq, wire.ChanRPC, typ, body, l.tag, l.sealer)
	l.writeMu.Unlock()
	if err != nil {
		return err
	}
	// F4（D-219 判为事实级，D-230 落地）：链只在**写成功之后**前进。
	// 旧写法在 submit 前折链，写失败时 Hub 链多一格而端侧从未见到该帧，
	// 下次续连两侧链头必分叉（实测 hub_seq 76 / node_seq 71）。
	// submit 同步等写结果； folding 用编码期占住的 seq，编码失败与写失败都不入链。
	if err := l.writer().submit(raw, l.writeBudgetFor(), ctrl); err != nil {
		return err
	}
	if typ == wire.TypeResult {
		l.writeMu.Lock()
		l.chain = l.foldChain(seq, body)
		l.writeMu.Unlock()
	}
	return nil
}

// foldChain 把一帧 `result` 折进链；摘要算不出来就**保持原链**并记一条降级。
//
// 为什么不中断发送：发帧失败会把整次回合打掉，而链折不动只是"下次续连要全握手"。
// 用一个可恢复的损失换一个不可恢复的断连，不值得——但必须留痕，否则"怎么突然续不上了"无从追。
func (l *turnLoop) foldChain(seq uint32, body map[string]any) sessionchain.Head {
	next, err := l.chain.Fold(seq, body)
	if err != nil {
		// `A14`（`D-212`）：把"折不动"的原因分档记下来。`seq_regression` 与"载荷不能
		// 规范化"是两类完全不同的事：前者说明**到达序 ≠ 分配序**（写队列提交序与编码序
		// 相反），后者说明这一帧的载荷本身不合 JCF。混成一条 `err` 字符串，现场只能靠读日志猜。
		reason := "payload"
		if errors.Is(err, sessionchain.ErrSeqRegression) {
			reason = "seq_regression"
		}
		l.a.note(l.sess, "session_chain_fold_failed", map[string]any{
			"seq": seq, "reason": reason, "err": err.Error(),
		})
		return l.chain
	}
	return next
}

// chainHead 取当前链头（续连冷藏时用）。调用方不得持有返回值的引用语义——它是值拷贝。
func (l *turnLoop) chainHead() sessionchain.Head {
	l.writeMu.Lock()
	defer l.writeMu.Unlock()
	return l.chain
}

// writer 返回本连接的写调度器（首次使用时启动）。
func (l *turnLoop) writer() *writeSched {
	l.wsOnce.Do(func() { l.ws = newWriteSched(l.writeFrame) })
	return l.ws
}

// closeWriter 停止写调度器；只影响后续写（已排队的请求回 `errWriterStopped`）。
func (l *turnLoop) closeWriter() {
	if l.ws != nil {
		l.ws.Close()
	}
}

// broadcastWriteBudget 是一帧广播的写预算。
//
// 广播的接收方不是本回合的发起者：一条卡住的慢连接不能把发起方的回合拖成无界等待，
// 所以广播写带预算，超时即失败、随即被摘除订阅。取 2s 是因为同局域网内一帧 MTU 级的
// 写不该超过这个量级；真超过说明对端已经不读了（内核缓冲满），再等也没有意义。
const broadcastWriteBudget = 2 * time.Second

// settleCanceled 收口一个**已被取消**的回合：给发起方回 `canceled` 结果，再按"已发出的分片"
// 扇出到旁观者，然后登记回合号并返回（B4 的取消路径，A7 的广播收口）。
//
// 调用点有三个：流式循环每帧前的取消检查（取消先到）、`takeCredit` 返回
// `errTurnCanceled`（取消在等额度期间到达）、以及 `settleCanceledUndispatched`
// （B7②：取消早于三次派发）。三处必须走同一个收口函数——否则"取消从哪条路径进来"，
// 旁观者看到的正文就会不一样。
//
// A7（H25）：广播**只扇出已发出的前 `sent` 帧**，并用 `streamfanout.Truncate` 把它们
// 重排成一段完整可收的流（`chunk_total` 收敛到 `sent`、末帧置 `final`）。
// 旧实现传的是完整 `chunks`：发起方收到"取消于第 n 帧"，旁观者收到全文——同一回合
// 两种事实，而且两种都"看起来合法"，事后对账才发现对不上。
// 旁观者由此看到的正文与发起方逐字相同；"这一回合是被取消的"不广播——`canceled`
// 是 `result` 上的既有字段，但广播帧带它属于新的语义（`hbs/8` 窗口的裁决，`Q-P19-9`），
// 本批不擅自扩。
func (l *turnLoop) settleCanceled(intentID, turnID, owner string, sent int, soFar string, chunks []streamfanout.Chunk, frameStart time.Time) bool {
	l.a.event(audit.TypeSessionDegraded, l.sess.DeviceID(), l.sess.ID(), owner, map[string]any{
		"reason": "turn_canceled", "turn_id": turnID, "sent": len([]rune(soFar)),
	})
	// 用末帧位收口：客户端只认"收到一帧 final"，它不关心正文是否全长。
	// 正文带已发出的累计文本（取消不等于回空），并置 `canceled` 让对端能区分。
	if serr := l.send(wire.TypeResult, wire.CanceledResultBody(
		intentID, l.sess.ID(), turnID, soFar)); serr != nil {
		return false
	}
	l.clearCancel()
	l.broadcastTurn(intentID, turnID, streamfanout.Truncate(chunks, sent))
	l.pendingTurnID = turnID
	l.issueTurn(turnID, intentID)
	l.frame("intent", map[string]any{"intent_id": intentID, "turn_id": turnID, "code": "canceled"}, frameStart)
	return true
}

// settleCanceledUndispatched 收口"取消早于三次派发"的回合（B7②）。
//
// 只跳过派发、照常落 `turn/result` 与去重索引，理由见 `handleIntent` 里的调用点注释：
// 只落 intent 不落 result 会让这条 intent 一直停在 pending，重发即重跑派发。
// 结算完再走 `settleCanceled`（`sent=0`、正文空、无分片可扇出），
// 并**不**继续 `settleCognition` / `deliverSpeech`——两者的前提都是"回复已送达"。
func (l *turnLoop) settleCanceledUndispatched(intentID, turnID, owner, textSum, replySum string, frameStart time.Time) bool {
	if err := l.a.appendTurn(audit.TypeTurnResult, l.sess, intentID, turnID, textSum, replySum); err != nil {
		l.failClosed("result 落链失败: " + err.Error())
		return false
	}
	if err := l.a.turns.Settle(intentID, turnID, textSum, replySum, time.Now()); err != nil {
		l.failClosed("去重索引落盘失败: " + err.Error())
		return false
	}
	// 运行日志留一条：审计里的 `turn_canceled` 只说明"这回合被取消"，
	// 分不清"取消在派发前"还是"取消在流式第 n 帧"——这两个结论对运维不一样。
	l.a.note(l.sess, "turn_canceled_before_dispatch", map[string]any{
		"turn_id": turnID, "intent_id": intentID,
	})
	return l.settleCanceled(intentID, turnID, owner, 0, "", nil, frameStart)
}

// sendBroadcast 向本连接写一帧同场景广播 `result`（D-150）。
//
// 与 send 的差别只有三处，都是"接收方不是我发起的回合"带来的：
//   - body 置 `broadcast=true`，接收方据此走旁观路径（不记本人回合、不回完成回执）；
//   - `intent_id`/`session_id` 填**发起方**的，接收方不得据此认领回合；
//   - 写带预算，超时即失败（见 broadcastWriteBudget）。
//
// seq 与信封仍用本连接自己的：帧必须用接收连接的 sealer/tag 封，否则对端解不开。
func (l *turnLoop) sendBroadcast(ref streamfanout.TurnRef, c streamfanout.Chunk) error {
	// B2（hbs/8）：广播帧与直发帧同一口径——中间帧只带本帧增量，末帧带全文。
	// 旁观者若按"text 是累计"读，中途会看到正文变短；统一后两种接收路径对 text 的理解一致。
	text := c.Delta
	if c.Final {
		text = ref.Text
	}
	body := wire.BroadcastResultBody(ref.IntentID, ref.SessionID, ref.TurnID, text, c.Body())
	l.writeMu.Lock()
	l.seq++
	raw, err := wire.EncodeApp(l.seq, wire.ChanRPC, wire.TypeResult, body, l.tag, l.sealer)
	if err == nil {
		// Q-P19-6：广播帧同样是本连接**发出去的** `result`，接收方也会折它——
		// 这里不折，两侧链会在旁观路径上分道，续连判据随即假阳。
		l.chain = l.foldChain(l.seq, body)
		// P18.6：保留段已无读者，不再登记。
	}
	l.writeMu.Unlock()
	if err != nil {
		return err
	}
	// 广播帧走**数据队列**：队列满记为"本回合丢帧"（B5②：不立即摘订阅），
	// 其余（连接已关、写超时、封帧失败）是真失败，调用方按失败摘订阅。
	return broadcastDropErr(l.writer().submit(raw, broadcastWriteBudget, false))
}

// broadcastTurn 把本回合的分片扇出到同场景其它在线连接；未开广播时是空操作。
//
// 顺序：本连接直发（权威序，见 handleIntent）→ 再扇出。发起方延迟不受广播影响；
// 反过来，"广播成功"也从不参与本回合的成功判定——投递到别的设备是附带效果，
// 不该让发起方因为别人的连接不好而失败。
//
// A3（D-188）：扇出**并发**且**不等待**，返回的通道在 watcher 落完事实后关闭。
// 生产路径丢弃它（发起方不该等）；单测用它把"事实已落链"变成可断言的点。
func (l *turnLoop) broadcastTurn(intentID, turnID string, chunks []streamfanout.Chunk) <-chan struct{} {
	g := l.a.groups
	fin := make(chan struct{})
	if g == nil || len(chunks) == 0 {
		close(fin)
		return fin
	}
	targets := g.GroupSize(l.a.sceneRef) - 1 // 减去来源连接自己（它在组里）
	if targets <= 0 {
		close(fin)
		return fin
	}
	// T21-B（S35/D-167）：广播扇出的授予面闸门。判的是**旁观角色**（能不能看），不是
	// "能不能做"；未授予的连接既不收帧，也不留在投递目标里——它进来只该进 filtered。
	// 只在场景声明了授予面时才判：空授予面按 S35 放行（`grant_surface_absent` 说明由
	// 派发路径记，扇出没有动作可记）。
	skip := map[string]bool{}
	// 先把"进入投递目标的连接 id"取出来。两个用途：
	//  1. 授予面过滤（T21-B）；
	//  2. B5② 的成功清零——扇出只回失败者，投递成功的订阅者不在返回表里，
	//     没有这份快照就无法把"上一回合丢过"的计数清掉。
	memberIDs := make([]string, 0, len(g.Members(l.a.sceneRef)))
	for _, s := range g.Members(l.a.sceneRef) {
		if s.ID == l.sess.ID() {
			continue
		}
		memberIDs = append(memberIDs, s.ID)
	}
	if l.a.grantDeclared() {
		for _, id := range memberIDs {
			if granted, present := l.a.observeOf(id); present && !granted {
				skip[id] = true
				l.a.event(audit.TypeSessionDegraded, l.sess.DeviceID(), l.sess.ID(), "", map[string]any{
					"reason": BroadcastFilteredReason, "slot": BroadcastShadowSlot,
					"capability_id": l.a.observeCap, "turn_id": turnID, "subscriber": id,
				})
			}
		}
	}
	// subscribers 是"进入投递目标的连接数"：组内除来源、除被过滤者。全部被过滤时仍落
	// 投递事实（subscribers=0、filtered=n）——"这一回合没人有权看"本身就是要记的结论，
	// 按"没人可发"直接返回会让它从链上消失。
	targets -= len(skip)
	// Q-P19-5 ①：扇出上界。判在"进入投递目标的连接数"上，并且**拒绝整次扇出**而不是截断
	// 前 N 个——截断会让"谁收到"取决于组内顺序，同一回合在不同设备上看到的正文不一致，
	// 比整次不投更坏。本回合因此不落 `broadcast/delivered`（没有任何投递发生），
	// 只落一条 `session/degraded{reason:broadcast_fanout_exceeded}`（§10.5 有此一行）。
	if l.a.maxFanout > 0 && targets > l.a.maxFanout {
		l.a.event(audit.TypeSessionDegraded, l.sess.DeviceID(), l.sess.ID(), "", map[string]any{
			"reason":      BroadcastFanoutExceededReason,
			"turn_id":     turnID,
			"subscribers": targets,
			"max_fanout":  l.a.maxFanout,
		})
		close(fin)
		return fin
	}
	// A3（D-188）：扇出**并发**且**不等待**——发起方（本连接）的临界路径只到"入队"为止，
	// 不再为别人的慢连接付 N×M×2s。发送逻辑仍在 `streamfanout` 一处，事实在 worker 全
	// 部结束后由 watch 协程落链（同一回合仍只一条 `broadcast/delivered`）。
	done := g.FanoutAsync(l.a.sceneRef, l.sess.ID(), skip, streamfanout.TurnRef{
		IntentID: intentID, TurnID: turnID, SessionID: l.sess.ID(),
	}, chunks)
	deviceID, sessionID := l.sess.DeviceID(), l.sess.ID()
	noteTargets, noteFiltered, noteChunks := targets, len(skip), len(chunks)
	go func() {
		defer close(fin)
		errs := <-done
		for id, err := range errs {
			// B5②（D-199）：队列满只是"慢了"，不是"坏了"。丢帧 + 记连续回合数；
			// 连续 `broadcastDropLimit` 个回合都丢才摘订阅（走同一个 Unsubscribe 收口）。
			// 旧口径"一丢即摘"的代价不对称：旁观者此后一帧都收不到，而它原本只错过这一段，
			// 且发起方看不到任何异常——"同伴突然看不到回复了"没有可见事实。
			if errors.Is(err, errBroadcastDropped) {
				note := l.a.noteBroadcastDrop(id)
				l.a.event(audit.TypeSessionDegraded, deviceID, sessionID, "", map[string]any{
					"reason": "broadcast_dropped", "subscriber": id, "turn_id": turnID,
					"streak": note.Streak, "limit": note.Limit,
				})
				if note.Streak < note.Limit {
					continue
				}
				// 连续丢满阈值：与真失败同样摘掉——它已经长期跟不上，留着只会每回合白付一次写预算。
				g.Unsubscribe(l.a.sceneRef, id)
				l.a.clearBroadcastDrop(id)
				l.a.event(audit.TypeSessionDegraded, deviceID, sessionID, "", map[string]any{
					"reason": "broadcast_failed", "subscriber": id, "turn_id": turnID,
					"detail": "连续 " + strconv.Itoa(note.Streak) + " 个回合队列满落丢帧（阈值 " + strconv.Itoa(note.Limit) + "）",
				})
				continue
			}
			// 发不出去就摘掉：它已经跟不上（慢连接/半死连接），留着只会让后续每个回合
			// 白付一次写预算。它自己的读循环会独立发现连接不好并收尾。
			g.Unsubscribe(l.a.sceneRef, id)
			l.a.clearBroadcastDrop(id)
			l.a.event(audit.TypeSessionDegraded, deviceID, sessionID, "", map[string]any{
				"reason": "broadcast_failed", "subscriber": id, "turn_id": turnID,
				"detail": err.Error(),
			})
		}
		// B5②：本回合投递成功的目标清零连续丢帧计数——成功一次就证明它跟得上，
		// 不清零会让"上个月丢过"与"这三回合连续丢"混成一件事。
		for _, id := range memberIDs {
			if skip[id] {
				continue
			}
			if _, failed := errs[id]; failed {
				continue
			}
			l.a.clearBroadcastDrop(id)
		}
		// T20（S34/D-164）：投递事实。`turn/result` 已在广播之前落链，这里记的是它的附带效果。
		//
		// 字段口径（改动须同批改 §10.5 与 check_broadcast C 段）：
		//   - subscribers：进入投递目标的连接数（含写失败者），不是组大小；
		//   - filtered：被授予面过滤掉的连接数（T21-B 起为真值；每个被过滤者另落一条
		//     `session/degraded{reason:broadcast_filtered}`，只数不说清是谁就无法对账）；
		//   - failed / failed_ids：**本回合未投递**的连接数与按字典序排列的 id（排序是为了
		//     摘要可复算）。B5② 起"未投递"含两类：队列满被丢弃（该连接仍在订阅，另落
		//     `broadcast_dropped`）与真失败即摘订阅（另落 `broadcast_failed`）——
		//     判别看同回合的那两条降级事实，不看 `failed_ids` 本身。
		//   - chunks：每个目标收到的帧数。
		l.a.event(audit.TypeBroadcastDelivered, deviceID, sessionID, "", map[string]any{
			"turn_id": turnID, "subscribers": noteTargets, "filtered": noteFiltered,
			"failed": len(errs), "failed_ids": sortedIDs(errs), "chunks": noteChunks,
		})
		l.a.note(l.sess, "broadcast", map[string]any{
			"turn_id": turnID, "chunks": noteChunks,
			"subscribers": noteTargets, "filtered": noteFiltered, "failed": len(errs),
		})
	}()
	return fin
}

// sortedIDs 把失败连接 id 按字典序取出，供 `broadcast/delivered.failed_ids` 使用。
//
// 必须排序：载荷摘要由 JCS 逐字节算，map 迭代顺序随机会让同一事实每次算出不同摘要，
// 复算断言随之变成"有时过有时不过"。
func sortedIDs(errs map[string]error) []string {
	if len(errs) == 0 {
		return []string{}
	}
	ids := make([]string, 0, len(errs))
	for id := range errs {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	return ids
}

// reject 是"拒一帧"的统一出口：先落审计、再回错误帧、然后结束连接。
func (l *turnLoop) reject(code, detail string) {
	l.a.event(audit.TypeSessionDegraded, l.sess.DeviceID(), l.sess.ID(), "", map[string]any{
		"reason": "turn_rejected", "code": code, "detail": detail,
	})
	_ = l.sendCtrl(wire.TypeError, wire.ErrorBody(code))
}

// failClosed 对应 I6：链写不下去就不许继续服务。
func (l *turnLoop) failClosed(detail string) {
	l.a.event(audit.TypeSessionDegraded, l.sess.DeviceID(), l.sess.ID(), "", map[string]any{
		"reason": "audit_degraded", "detail": detail,
	})
	_ = l.sendCtrl(wire.TypeError, wire.ErrorBody(CodeAuditDegraded))
}

func bodyString(m map[string]any, k string) string {
	v, _ := m[k].(string)
	return v
}

// turnIDOf 决定本回合的 `turn_id`（`hbs/8`）：端侧声明优先，缺省按同一公式回落。
//
// 为什么端侧声明优先：`turn_id` 进了 `intent_core`，端侧签名时必须先有一个确定值；
// Hub 若单方面改名，端侧签出来的核就永远验不过。缺省回落 `"t-" + intent_id` 是为了
// 兼容不带自证的旧形状——那条路径上没人声明，Hub 自己起名即可。
//
// 空白串按"未声明"处理：`" "` 不是合法回合号，收下它只会让审计里出现一个不可检索的键。
func turnIDOf(body map[string]any, intentID string) string {
	if v, ok := body["turn_id"].(string); ok {
		if s := strings.TrimSpace(v); s != "" {
			return s
		}
	}
	return wire.TurnIDForIntent(intentID)
}
