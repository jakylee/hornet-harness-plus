package nodeclient

// auth.go 是 Node 侧的双向认证：客户端不仅"证明自己"，还要**认出服务端**。
//
// 认出服务端的三个证据缺一不可：
//   - `challenge.hub_sig` 用入网时下发的 hub 公钥验过（证明对方持有 hub 私钥）；
//   - `challenge.hub_pub` 与 bundle 里的公钥逐字节一致（防止"换一把钥、签得也对"）；
//   - `pintable.Fingerprint(hub_pub)` 与入网下发的 `hub_fp` 一致（人可核对的那一层）。
//
// 第三条不是前两条的装饰：指纹是为"人能核对"存在的（`enroll` 打印、客户端打印），
// 少了它，中间人只要拿到任一有效 hub 公钥就能过前两条。

import (
	"crypto/ed25519"
	"encoding/hex"
	"fmt"
	"sync"
	"time"

	"github.com/jakylee/hornet-harness-plus/internal/basecopy/l1/capability"
	"github.com/jakylee/hornet-harness-plus/internal/basecopy/l1/devcaps"
	"github.com/jakylee/hornet-harness-plus/internal/basecopy/l1/handshake"
	"github.com/jakylee/hornet-harness-plus/internal/basecopy/l1/kdf"
	"github.com/jakylee/hornet-harness-plus/internal/basecopy/l1/pintable"
	"github.com/jakylee/hornet-harness-plus/internal/basecopy/l1/secprofile"
	"github.com/jakylee/hornet-harness-plus/internal/basecopy/l1/sessionchain"
	"github.com/jakylee/hornet-harness-plus/internal/basecopy/l1/turn"
	"github.com/jakylee/hornet-harness-plus/internal/basecopy/l2/admin"
	"github.com/jakylee/hornet-harness-plus/internal/basecopy/l2/wire"
)

// Options 是一次连接的全部输入。
type Options struct {
	Addr   string
	Bundle *admin.Bundle

	// pending 是本会话的待发队列（C1/D-190）：`Run` 在多次尝试之间共享一个实例，
	// `Authenticate` 把它透传给回合循环。为空表示不做待发登记（单测与最小调用）。
	pending *pendingGate
	// OnChunk 是增量出口（C2/D-191）：每收到一帧 `result` 分片就回调一次。
	// 同步在读循环里调用——必须在亚毫秒级返回，慢回调会拖住心跳与后续帧。
	OnChunk func(Chunk)
	// Timeout 是整体预算；为 0 时取 20s。
	Timeout time.Duration
	// Profile 是本端请求的档位；为空时取 `standard`。
	Profile string
	// CompRoot 是 hello 声明的 composition_root；为空时取 bundle 里没有则留空（会被 hello 校验拒）。
	CompRoot string
	// UserID / UserPriv 是本端要**自证**的用户主体与其私钥（`hbs/8` 的用户自证，§6.3）。
	// 两两成对：只给 `UserID` 而不给私钥时按"无自证"处理（不签、不声明），
	// 免得出现"声明了用户、却拿设备钥签"的半吊子——那正是 I-USER 禁止的设备代签。
	UserID   string
	UserPriv ed25519.PrivateKey
	// ContinueAfterReject 为真时，一条被拒的 intent 只终结它自己，本连接继续发下一条（演练用）。
	//
	// 为什么需要这个开关：Hub 侧"连败到阈值才退避"这条判据，只有在**同一条连接上连被拒
	// N 次**时才成立；而真客户端被拒一次就退出，部署形态下永远只产生 1 次失败。要让这条
	// 阈值在进程边界上被测到，就必须有一个"明知被拒还接着发"的端侧——那正是本开关。
	// 生产路径恒为假（被拒即整轮结束），与 `DropAcks`/`ParamsDigestOverride` 同一类演练参数。
	ContinueAfterReject bool
	// TurnText 非空时，`ready` 后立刻发一条 intent 并读回 result（P13.3 的一问一答）。
	// 为空则保持 P13.2 行为：到 ready 即断开。
	TurnText string
	// Turns 是 P13.5 的多回合入口：按序在同一连接上逐条发 intent。
	// 与 TurnText 同时给出时，TurnText 排在 Turns 之前。
	Turns []string
	// Journal 非 nil 时，每完成一条回合就往本地账本追加两条事件（P13.5）。
	Journal *turn.Journal
	// HeartbeatWindow 非零时，`ready` 后在窗口内保持在线并应答心跳（P13.4）。
	// 窗口结束即正常断开；窗口内收不到任何帧按 `HeartbeatTimeout` 判超时。
	HeartbeatWindow time.Duration
	// HeartbeatTimeout 是客户端等待 Hub 下一帧的上限；为 0 时取 heartbeat 包常量。
	HeartbeatTimeout time.Duration
	// DeclareTTS 为真时，本端在 hello 与 contract/offer 里声明 `speak_tts`（P14.3 下沉路的前提）。
	DeclareTTS bool
	// DeclareAct 为真时，本端声明受控执行能力 `hbs.dev.actuate.route`（P15.2 审批面的前提）。
	DeclareAct bool
	// DeclareMedia 为真时，本端声明长动作能力 `hbs.dev.media.play`（T16 生命周期面）。
	DeclareMedia bool
	// TTSDir 非空时把收到的音频落到该目录（证据用）；默认不写盘。
	TTSDir string
	// DropAcks 为真时不回分片 ack（仅用于演练"缺片不算完成"的失败面）。
	DropAcks bool
	// ParamsDigestOverride 非空时用一个假摘要顶替回执里的 `params_digest`（T15）。
	//
	// 仅用于演练"端侧回报的参数摘要与下发不符"的失败面（Hub 必须因此降级并回退）；
	// 生产路径恒为空，回执里的摘要永远是帧上算出来的那个。
	ParamsDigestOverride string
	// CapsDigestOverride 非空时用一个假摘要顶替 pong 里的 `capability_digest`（T17）。
	//
	// 仅用于演练"端侧报的能力版本与 Hub 记下的不一致"的失败面（Hub 必须检出漂移并落
	// `contract/drift-detected`）；生产路径恒为空，pong 里报的永远是本次自举算出的摘要。
	CapsDigestOverride string
	// MediaPlayMs 是一次媒体播放的时长（T16）：为 0 时取 `MediaPlayDefault`。
	//
	// 它是端侧模拟"播放持续多久"的参数，不是契约值：真实播放器接入后由播放器给出。
	MediaPlayMs time.Duration
	// CompletionOutcome 非空时，收到每条 result 后回报**一条**完成回执（D-145 旧形状）。
	//
	// D-151 起这是兼容路径：客户端只有一个产物类（正文）时仍可用它，
	// 形状是 `<turn>:completion` + 三值宽松 outcome。需要按类分别回报时用 CompletionClasses。
	CompletionOutcome string
	// RekeyAfterFrames 是发起 `rekey/req` 的帧数阈值（§8.2 `rekey_after_frames`）。
	//
	// 为 0 取定义处的 2^31。只有门禁会把它压到个位数——生产路径上一条连接发不满
	// 21 亿帧，也就是说**这个默认值等于"生产上基本不会触发"**，而阈值是安全上界，
	// 契约给的就是这个数，不在实现里自作主张调小。
	RekeyAfterFrames uint32
	// CompletionClasses 是要按产物类分别回报的类名（D-151），取 wire.ClassText 等。
	//
	// 非空即进入"按类回执"模式：正文显示完一条（text）、语音播完一条（speech）……
	// 每类每回合各一条，hub 侧按 (turn_id, 类) 去重入链。为空则回到 CompletionOutcome 的
	// 单条旧路径（两者都空 = 不回执，历史行为）。
	CompletionClasses []string
	// CapsProfile 是设备能力文件原文（D-152，schema 见 `devcaps.Schema`）。
	//
	// 非空时**以它为准**（`-caps <path>` 的盘上内容），`DeclareTTS`/`DeclareAct` 被忽略；
	// 为空时用两者派生的默认清单。文件由 cmd 层读盘后传字节——nodeclient 不做文件 IO，
	// 这样自举逻辑可以在测试里用内存字节直接驱动。
	CapsProfile []byte
	// Observe 为真时接收同场景广播帧（D-150）：不认领回合、不回报完成标志，
	// 只按回合把分片拼回全文并计入 `Result.Observed`。
	//
	// 默认 false：不订阅的场景收到广播帧只计数（`BroadcastsIgnored`）后丢弃，
	// 既不报错也不当成自己的回合——否则打开 Hub 广播就会打断既有客户端。
	Observe bool
	// Reconnect 是断线后最多再试几次（0 = 不重连）。重连一律重新认证（P13.2 出口条件）。
	Reconnect int
	// TLS 为真时用原生 TLS 连接 Hub（P17.2；Hub 侧需配 tls.cert_file/key_file）。
	// 身份认证仍靠 bundle 里的 hub 公钥与 challenge 签名，TLS 只负责"线缆加密"。
	TLS bool
	// TLSRootCA 非空时按它校验服务端证书（PEM 文件）；为空则跳过证书链校验，
	// 由 hub_fp 固定完成身份判定（自签内网部署的默认姿势）。
	TLSRootCA string
	// TLSServerName 是校验证书用的名字；为空时取 Addr 的主机部分。
	TLSServerName string
	// ReconnectDelay 是两次尝试之间的等待；为 0 时取 500ms。
	ReconnectDelay time.Duration
	// RetryDelay 非空时顶替 ReconnectDelay（F-04）：退避策略归调用方所有，
	// 有界指数 + 抖动那条口径在 clientrt 里只写一遍，不在这里复制第二份。
	RetryDelay func(attempt int) time.Duration
	// Source 非空时，待发 intent 由这个持久队列供给（F-04），`Turns`/`TurnText` 被忽略。
	//
	// 一次进程生命周期只调一次 `Run`：`Source` 供给 + `Stop` 在场时回合循环常驻，
	// 队列暂时空不会收工（心跳照回）；`Stop` 缺省则退化成"发完就回"的一次性排空。
	Source Source
	// Stop 关闭时结束常驻循环并以 `ErrSourceStopped` 收口（优雅停止）。
	Stop <-chan struct{}
	// RunID 是调用方指定的运行代际（F-04：取自 `run.json`，跨进程稳定）。
	// 为空时由 `Run` 现场生成，行为与上游一致。
	RunID string
	// startAt 是本次尝试从第几条 intent 起发（由 Run 设置，调用方不填）。
	//
	// N13：这里曾叫 `resume`，与 §6.5 的续连帧 `resume` 撞名。两者在同一条重连路径上
	// 要用（先试续连帧、失败再全握手、然后按这个索引续跑），同名会让"resume 失败后
	// resume 从 0 开始"这类句子出现在代码里。改名后语义唯一：`startAt` 只指续跑点。
	startAt int
	// prev 是上一次尝试的会话事实（§6.5 第③段）：非 nil 时本次先试 `resume` 帧。
	// 由 Run 在重连时填入，调用方不填。
	prev *sessionState
	// runID 是本次运行的代际（由 Run 生成）：进 intent_id，使"同一设备再跑一次"不与上轮的
	// 幂等键撞车；同一次运行内的重连沿用同一个代际，重发仍能命中幂等。
	runID string
	// CreditWindow 是本端向 Hub 授予的窗口总量（B1/hbs/8，§14.2 的 credit）。
	//
	// 为 0 表示**不启授信面**：Hub 侧看不到任何 `credit`，按旧语义"写完即发"。
	// 非 0 时本端在 `ready` 后先授一整窗，之后每消费一帧就回补一格（凑批发送，避免
	// 每帧一帧控制面消息）。窗口取帧数，不取字节——分片帧的正文长度由 `stream_chunks` 决定。
	CreditWindow int
	// Features 是 hello 的可选特性声明（`hbs/8`/D-227，唯一入口 `handshake.WithFeatures`）。
	//
	// 缺省为空 → `features` 键不出现，字节与旧版逐字相同；未知特性由对端忽略。
	// 只有本端声明且 Hub 在 welcome 里回声确认的特性才算协商成功（见 Result.NegotiatedFeatures）。
	Features []string
	// FinalOnly 为真时，在 `credit.final_only` 已被双方协商成功的前提下，按"本回合只发末帧"
	// 授信（B11①）；未协商成功则静默回落到逐帧授信，不单方面发新键。
	FinalOnly bool
	// CancelAfterChunks 非零时，收到第 N 条分片后发一条 `turn/cancel`（B4 演练面）。
	//
	// 仅用于真机验证"流式 + 可中断"：生产接线由调用方决定何时取消（用户点停、超时放弃），
	// 这里只给一个可复现的触发点。
	CancelAfterChunks int
	// Proto 覆盖 `resume` 里声明的协议版本，仅演练用；为空时取 `ProtoVersion`。
	//
	// 存在的理由只有一个：验证"版本不一致的续连被 Hub 拒、随后回落全握手"这条路径。
	// 生产不设它——协议版本是构建期事实，不归调用方挑。
	Proto string
}

// Result 是认证 + 契约到 ready 的结论。
type Result struct {
	SessionID string
	DeviceID  string
	// RunID 是本次运行的代际（F2/`D-221`）：一次运行一个，跨重连尝试不变。
	//
	// 之前它只活在 `Options.runID`（由 `Authenticate` 各自生成、按值收在副本上），
	// 调用方与结果都看不到——于是"同一次运行发了几个不同的幂等键"无法被断言，
	// 每次重连都被 Hub 当成新回合重跑（`turn/intent` 多于 `turns`）。抬到结果里
	// 是为了让这件事可观测、可回归。
	RunID         string
	DeviceName    string
	HubFP         string
	Profile       string
	ContractReady bool
	Root          string
	VisibleCaps   []string
	// SceneDigest / Epoch / HubContractRoot 是**从 Hub 心跳载荷学到**的三项契约事实（N12）。
	//
	// 为什么让心跳承担这个角色：`resume` 的请求体要 `scene_digest`，而端侧没有别处能拿到它。
	// 定义处已明确"心跳载荷是 `resume` 的合法输入"（《权威方案》§6.5），这三个字段就是
	// 那句话的落地——只用于下一次续连，不参与本连接的任何判定。
	SceneDigest     string
	Epoch           uint64
	HubContractRoot string
	// Canceled 表示本次运行的最后一回合是**被取消**收口的（B4/hbs/8）。
	// 只描述最后一回合；中途被取消的回合逐条记在 `Turns[].Canceled` 里。
	Canceled bool
	// Rejected / LastRejectCode 统计**被拒**的回合数（演练路径 `ContinueAfterReject`）。
	//
	// 单独计数是为了让"只拒该条"成为可断言的事实：若 Hub 把连接掐了，第 2 条起会记成
	// 断链（`ErrStreamBroken`），`Rejected` 就停在 1——两条路径在结果上分得开。
	Rejected       int
	LastRejectCode string
	// Resumed 表示本次尝试是**续连**进来（`resume/ok` 成功），而不是完整握手。
	//
	// 留这个事实是为了让"这条回合序列里有没有一次真续连"可断言：Hub 那侧只有
	// `session/resumed` 审计，端侧自己也得说得清。
	Resumed bool
	// NegotiatedFeatures 是 welcome 回带、与 hello 声明求交后真正生效的可选特性（D-227）。
	//
	// 只有这里出现的特性才允许驱动可选键（当前仅 `credit.final_only`）。
	NegotiatedFeatures []string
	// ResumeVia / ResumeChainHead 是 `resume/ok` 的可选回带（B10①）：缺省为空表示对端未回带。
	// 回带只用于可观测与退化判定；`via=tail` 已被 D-229 禁止，端侧会退全握手。
	ResumeVia       string
	ResumeChainHead []byte
	// Granted 是 T13 的**设备级**授予面（`contract/plan.push`）：场景 allow ∩ 本端声明。
	//
	// 端侧此前完全不知道自己的授权（"我不被允许"与"我不会做"无从区分），这一步补上
	// 可读事实。它是**可见面，不是准入判决**：H11 未闭，端侧不得据此自行扩权或拒执行。
	Granted []string
	// Reply / TurnID 是 P13.3 的一问一答结果（多回合时取最后一条）；未发 intent 时为空。
	Reply  string
	TurnID string
	// Chain 是本端结果帧链的链头（Q-P19-6 / `hbs/8`）：下一次续连要把它报给 Hub，
	// Hub 用 `snapcatchup.Resolve` 判"能不能接着这条链往下收"。
	//
	// 只描述**本端收到过的 `result` 帧**，不掺发送帧：发送帧的链位置由 Hub 自己记，
	// 两边各记各收到的，才能判出"谁漏了帧"。
	Chain sessionchain.Head
	// Turns 是 P13.5 每条回合的结果（按发送顺序）。
	Turns []TurnResult
	// Heartbeats 是 P13.4 期间应答的 ping 次数；未开窗口时为 0。
	Heartbeats int
	// TTSOffloads / TTSRenders 是 P14.3 两条路径各自完成的播放次数（端侧此前的自报）。
	TTSOffloads int
	TTSRenders  int
	// TTSLastAudio 是最近一次播放的音频摘要，供与 Hub 侧 `audio_digest` 比对。
	TTSLastAudio string
	// ParamsDigest 是最近一次下沉帧里 `actions` 的合并摘要（T15）。
	//
	// 只在帧真带 actions 时非空；回执原样带回给 Hub，让"执行的参数"与"下发的参数"可比对。
	ParamsDigest string
	// FrameSlots / MediaRefs 是最近一次下沉帧**实际收到的** slot 列表与媒体引用（T15）。
	//
	// 留这两个字段是为了让"端侧收到了引用"成为可断言的事实，而不是靠 Hub 自述发过。
	FrameSlots []string
	MediaRefs  []string
	// Tools / ToolLastOutcome 是 P15.1 派发执行段的结果（成功一次计一次）。
	Tools           int
	ToolLastOutcome string
	// 媒体生命周期计数（T16）：让"端侧真的分阶段回报过"成为可断言的事实，
	// 而不是靠 Hub 侧链上自述。
	MediaStarted     int
	MediaCompleted   int
	MediaInterrupted int
	// CancelsIgnored 是"取消了一个本端不知道的动作"的次数（晚到/已终态的取消）。
	CancelsIgnored int
	// mediaMu 守住在播登记与上面四个计数：终态由定时器在后台写（T16）。
	mediaMu sync.Mutex
	media   map[string]*mediaAct
	// Denied 是 T5 之后"端侧拒绝执行"的次数：每次拒绝都回了一条 signed
	// `act/result{outcome:"DENIED"}`，因此这是"发出过拒绝结论"的事实，不是失败次数。
	Denied int
	// Frames 是本连接收到的业务帧类型序列（P15.1 客户端日志的最小事实）。
	Frames []string
	// StreamFrames 是 D-146 流式回合累计收到的分片数（非流回合为 0）。
	StreamFrames int
	// ChainedFrames 是续连补尾帧数（`hbs/8`）：Hub 按原 `seq` 重发的历史 `result` 格。
	//
	// 它们**只折链、不结算**：补上的是上次连接没送到的那几格，不是本回合的回复。
	// 单独计数是为了让"续连到底补了几格"可观测，而不是悄悄混进 `Frames` 里。
	ChainedFrames int
	// ChunkDrops 是 C7/N17 的"增量出口来不及消费而丢掉的帧数"（队列满 + 收尾未排空）。
	//
	// 它是**丢帧显式化**的唯一凭据：回调已移出读循环（不再压住 pong），代价是
	// 消费方跟不上时会丢；丢多少必须说得清，否则"少看了一段"没有账可查。
	// 丢的是**最旧**的未消费帧——末帧带全文，丢旧帧不会让调用方永远看不到完整正文。
	ChunkDrops int
	// AckFailures 是"结论已到手、但持久队列删不掉"的次数（F-04）。
	//
	// 它必须被记账而不是被吞掉：删除失败意味着这条 intent 下次还会重发（Hub 幂等吞掉
	// 重复），但盘上留下一条已完成条目本身就是需要人看的事实。
	AckFailures int
	// RejectMarkFailures 是"回合被拒、但盘上标不成 no_auto_replay"的次数（F-04）。
	//
	// 它意味着这条被拒的 intent 下次启动还会被自动发出（再被拒一次）；记账是为了让
	// "标不上"这件事浮出来，而不是让一次写失败悄悄变成反复重发。
	RejectMarkFailures int
	// StaleFrames 是**不属于本连接任何回合**的结果帧数（F-04 旧连接隔离）。
	//
	// 与 `ChainedFrames` 分开：补尾帧是"本运行早先回合的 body，续连时按原 seq 补发"，
	// 迟到帧是"这条连接上根本没发过的 intent_id"——旧连接的下半截、或者别的发起方。
	// 两者都不许覆盖当前回合，但成因不同，混成一个数就查不出是哪类问题。
	StaleFrames int
	// ReplayMarkers 是收到的**幂等标记**条数（`A11`/`D-212`）：Hub 对已结算的 intent 只回
	// `result{text: "replay:<intent_id>"}`，正文不重放。
	//
	// 单独计数有两个理由：① 它此前被误当成正文写进账本与完成回执，必须让"这类回合存在"
	// 变成可断言的事实；② 它不能再按补尾帧计（那是"补了几格"，语义不同）——此前它会让
	// `ChainedFrames` 虚高。看到它意味着**那一回合的正文已经取不回来**（Hub 侧只有摘要）。
	ReplayMarkers int
	// Observed 是 D-150 旁观到的**已完成**回合（同场景广播，按 turn_id 拼完一回合计一条）。
	Observed []TurnResult
	// ObservedFrames 是旁观帧总数（含未拼完的中间帧），用于区分"没收到"与"收了一半"。
	ObservedFrames int
	// BroadcastsIgnored 是未开 Observe 时丢弃的广播帧数（默认路径下应为 0）。
	BroadcastsIgnored int
	// UnexpectedFrames 是本端"不认识/不在期待集合内"而丢弃的业务帧数（T12）。
	//
	// 单列它是因为它以前等于"断连"：对端加一种新帧（A7）或并发广播落到等结果的连接上，
	// 旧客户端会直接断。现在一律记账 + 丢弃 + 继续等，这个计数就是"宽容了几次"的事实。
	UnexpectedFrames int
	// Rekeys 是本次连接已完成的密钥代次切换（§14.1.1 rekey）。
	//
	// 记它不只是给人看：门禁要断言"阈值压到 N 帧后确实切了一代"，而切代的唯一
	// 端侧痕迹就在这里——Hub 那侧只知道自己回了 resp，不知道 Node 是否也切了。
	Rekeys []Rekey
	// Completions 是 D-151 已发出的按类完成回执（按发出顺序，逐类一条）。
	//
	// 之所以要在结果里留痕：门禁要能断言"一个回合出了几条、分别是哪类"，
	// 而不是靠去 Hub 日志里数——端侧自己得说清自己做了什么。
	Completions []Completion
	// Caps / CapsSource / CapsDigest / CapsDropped 是 D-152 能力自举的结论：
	// 实际报给 Hub 的清单、取值来源（profile|default）、`capability_digest`、被丢弃的 id。
	//
	// 把这四样交回调用方，是为了让"这台设备报了哪份清单"成为可查事实——而不是只有
	// Hub 审计里那一份（端侧自己也得能复算，否则对账就只剩单方口径）。
	Caps        []capability.Capability
	CapsSource  string
	CapsDigest  string
	CapsDropped []string
	// ReconcileHint 是 `contract/ready.next_reconcile_hint` 的原文（T17）。
	//
	// 把它带回调用方，端侧与门禁就能直接断言"Hub 承诺了什么"，而不是去文档里读一句
	// 标语——承诺与实际能力脱节的地方，正是 H8 的成因。
	ReconcileHint string
	// Reconnects 是本次运行实际发生的重连次数（Run 才有意义）。
	Reconnects int
	// state 是本次尝试的可续连状态（Run 在重连时把它交给下一次尝试）。
	state *sessionState
}

// Completion 是一条已发出的完成回执（D-151）：一个回合的每一类产物各一条。
type Completion struct {
	TurnID  string
	Class   string
	Outcome string
}

// TurnResult 是一条回合在客户端侧的落地结果。
type TurnResult struct {
	IntentID string
	TurnID   string
	Reply    string
	// Origin 是旁观回合的**发起方会话号**（D-150）：只有 `Observed` 里的条目才有值，
	// 本端自己发起的回合为空——两者不能混：混了就无法判"这段正文是谁的回合"。
	Origin string
	// MS 是本回合的端到端往返耗时（intent 写出 → result 读入，毫秒）。
	// P17 的压测口径就用它，不由外部再次包计时——包在外面会把排队与建连算进来。
	MS float64
	// Canceled 表示本回合是**被取消后收口**的（B4/hbs/8）：`Reply` 只是取消前已发出的部分，
	// 不是 Hub 记下的全文。这类回合不写本地账本、不回完成回执——
	// 取消不是"这一回合的产物已达成"，拿部分正文去对摘要只会制造一条假的"摘要不符"。
	Canceled bool
	// Rejected 表示本回合是**被 Hub 拒掉**的（`error` 帧），`RejectCode` 是帧上的对外码。
	//
	// 只在 `Options.ContinueAfterReject` 打开时出现（演练路径）：生产路径上被拒即整轮结束，
	// 该回合不会进 `Turns`——那才是"客户端只认一条结论"的正常形态。
	Rejected   bool
	RejectCode string
}

// EchoCaps 返回 P13.2 的最小能力声明（一个 `echo`），供 hello 使用。
//
// 为什么不是空清单：`hello.capability_digest` 必须绑定 `node_pub` 与非空清单，
// 空清单会让摘要退化成"常数"，P12.1 的漂移判定就失去比对对象。
func EchoCaps() []capability.Capability {
	return []capability.Capability{{
		ID:          "hbs.dev.tool.echo",
		Kind:        "tool",
		InputTypes:  []string{"text"},
		OutputTypes: []string{"text"},
		SideEffect:  capability.SideEffectReadOnly,
		CostHint:    capability.CostHint{Unit: capability.CostUnitCall, PerUse: 1},
		Executor:    capability.ExecutorNode,
	}}
}

// TTSCap 是 P14.3 的下沉能力声明：端侧能本地合成语音（`kind=speak_tts`）。
func TTSCap() capability.Capability {
	return capability.Capability{
		ID:          "hbs.dev.speak_tts.local",
		Kind:        capability.KindSpeakTTS,
		InputTypes:  []string{"text"},
		OutputTypes: []string{"audio"},
		SideEffect:  capability.SideEffectReadOnly,
		CostHint:    capability.CostHint{Unit: capability.CostUnitCall, PerUse: 1},
		Executor:    capability.ExecutorNode,
	}
}

// ActCap 是 P15.2 的受控执行能力声明：端侧能在拿到 `approval_ref` 后执行有副作用的动作。
//
// 为什么默认不声明：受控能力一旦在 hello 里出现，`capability_digest` 就变，
// 会牵动漂移判定与既有基线；需要演练审批面时用 `-act` 显式打开。
func ActCap() capability.Capability {
	return capability.Capability{
		ID:          "hbs.dev.actuate.route",
		Kind:        "actuate",
		InputTypes:  []string{"text"},
		OutputTypes: []string{"text"},
		SideEffect:  capability.SideEffectStateChange,
		CostHint:    capability.CostHint{Unit: capability.CostUnitCall, PerUse: 1},
		Executor:    capability.ExecutorNode,
	}
}

// ObserveCap 是 T13 的"旁观者角色"声明：端侧声明自己能作为显示器接收同场景回合。
//
// 为什么必须声明而不是只用 `-observe` 开关：没有声明，Hub 就无从判定"这台设备在扮演
// 第三种角色"，旁观门槛也就没有判定对象（S33 要求旁观另加场景门槛）。
func ObserveCap() capability.Capability {
	return capability.Capability{
		ID:          ObserveCapID,
		Kind:        capability.KindDisplayRender,
		InputTypes:  []string{"text"},
		OutputTypes: []string{"text"},
		SideEffect:  capability.SideEffectReadOnly,
		CostHint:    capability.CostHint{Unit: capability.CostUnitCall, PerUse: 0},
		Executor:    capability.ExecutorNode,
	}
}

// MediaCap 是 T16 的长动作声明：端侧声明"我能起播并分阶段回报"。
//
// `kind = tool` + `side_effect = read_only`：这是**免批的唯一合法组合**——
// `nodeexec.requiresApproval` 把 `kind=actuate` 一律要求审批号，而播放没有审批单；
// 若硬报 `actuate` 就只能伪造一个 `approval_ref`，那比"分类偏保守"更糟。
// 命名的诚实处在于：它确实是"一次只读的工具面调用"，只是耗时长、占喇叭。
func MediaCap() capability.Capability {
	return capability.Capability{
		ID:          DispatchCapMedia,
		Kind:        "tool",
		InputTypes:  []string{"text"},
		OutputTypes: []string{"text"},
		SideEffect:  capability.SideEffectReadOnly,
		CostHint:    capability.CostHint{Unit: capability.CostUnitCall, PerUse: 1},
		Executor:    capability.ExecutorNode,
	}
}

// caps 是本端**默认**能力清单（无能力文件时使用）：`echo` 恒在，`speak_tts` 视 `-tts` 而定，
// `actuate` 视 `-act` 而定（P15.2），旁观角色视 `-observe` 而定（T13），媒体视 `-media` 而定（T16）。
//
// D-152：这是默认源，不是最终清单——最终清单由 `devcaps.Bootstrap` 做执行体核对与定序。
// 有 `-caps` 文件时这里不参与（文件给了就以文件为准，不合并：两处拼起来就说不清是谁报的）。
func caps(declareTTS, declareAct, declareObserve, declareMedia bool) []capability.Capability {
	out := EchoCaps()
	if declareTTS {
		out = append(out, TTSCap())
	}
	if declareAct {
		out = append(out, ActCap())
	}
	if declareObserve {
		out = append(out, ObserveCap())
	}
	if declareMedia {
		out = append(out, MediaCap())
	}
	return out
}

// ExecutableIDs 返回本端**执行体**真正能执行的 capability id（谁实现谁登记）。
//
// 这份表与 `caps()` 是两件事：`caps()` 说"我打算报什么"，这里说"我确实能执行什么"。
// 自举拿它对账——没有执行体的声明会被丢弃并留痕，免得 Hub 的 render plan 建立在假事实上。
// 各条的实现：`dispatch.go`（echo 路由 / 受控执行 / 媒体起播）、`tts.go`（端侧合成）、
// `turn.go`（旁观：按 turn_id 拼回同场景回合，T13）。
func ExecutableIDs() []string {
	return []string{DispatchCapEcho, DispatchCapAct, TTSCap().ID, ObserveCap().ID, DispatchCapMedia}
}

// bootstrapCaps 做一次能力自举：有文件用文件、无文件用默认，然后对执行体、定序、算摘要。
//
// 返回 error 即**不连 Hub**：清单说不清就不该开始握手（fail-closed），
// 而不是"先连上、让对端拒"——后者的原因只留在对端审计里，端侧只看到一个 AUTH_FAILED。
func bootstrapCaps(o Options, nodePubHex string) (devcaps.Report, error) {
	return devcaps.Bootstrap(devcaps.Request{
		NodePub:   nodePubHex,
		Profile:   o.CapsProfile,
		Defaults:  caps(o.DeclareTTS, o.DeclareAct, o.Observe, o.DeclareMedia),
		Executors: ExecutableIDs(),
	})
}

// DefaultTimeout 是端侧等待上限（T18，30s）。
//
// 它必须**不小于 Hub 心跳周期（15s）的 2 倍**：Hub 每 15s 发一帧 ping，端侧在回合等待里
// 只要求"任意一帧到达"就续期；把窗口设在 20s（原值）意味着 Hub 侧一次写阻塞或一次慢
// 回合，端侧就先自断，把"Hub 忙"误判成"Hub 失联"，并触发一次 500ms 重连。
//
// 代码里不可直接引用 `heartbeat.Interval`（它是常量，取到的是数值而非约束），
// 因此这条关系由门禁 `go test ./internal/l2/nodeclient -run TestDefaultTimeoutCoversHeartbeat`
// 断言，别只改这里。
const DefaultTimeout = 30 * time.Second

// Authenticate 建一条连接、完成双向认证与契约五步，然后关闭连接（P13.2 边界）。
func Authenticate(o Options) (*Result, error) {
	if o.Bundle == nil {
		return nil, fmt.Errorf("nodeclient: 缺入网材料（bundle）")
	}
	if o.Timeout <= 0 {
		o.Timeout = DefaultTimeout
	}
	if o.Profile == "" {
		o.Profile = "standard"
	}
	if o.runID == "" {
		// F2（`D-221`）兜底：正常路径由 `Run` 在循环前定好代际（一次运行一次）；
		// 只有直连调用 `Authenticate` 的方（单测、一次性诊断）才会走到这里。
		//
		// F-04：调用方指定了 `RunID`（取自持久队列 `run.json`）时以它为准——重启后的
		// 重发只有落在同一个 `run_id` 上才命中 Hub 的幂等账本，否则每条都会被当成新回合。
		if o.RunID != "" {
			o.runID = o.RunID
		} else {
			id, err := randomHex(4)
			if err != nil {
				return nil, err
			}
			o.runID = id
		}
	}
	id, err := o.Bundle.Identity()
	if err != nil {
		return nil, err
	}
	hubPub, err := o.Bundle.HubPublic()
	if err != nil {
		return nil, err
	}
	if o.CompRoot == "" {
		o.CompRoot = "sha256:node-side-unset"
	}

	// D-152：能力自举在**连 Hub 之前**做完。清单说不清就不建连接——
	// 握手五步本身一个字节都没改（帧序、字段集、判定都不动），变的只是"清单从哪来"。
	capRep, err := bootstrapCaps(o, hex.EncodeToString(id.Pub))
	if err != nil {
		return nil, err
	}

	// res 在握手前就建好：续连路径（§6.5 第③段）不经过 hello/welcome，也要把
	// "本次尝试属于哪台设备、报了哪份清单"填进去。
	res := &Result{
		DeviceID:   id.NodeID,
		DeviceName: o.Bundle.Name,
		HubFP:      o.Bundle.HubFP,
		// F2（`D-221`）：本次运行的代际原样交回——`intent_id` 由它派生，
		// 端侧与 Hub 侧对"这是同一次运行还是新一次"必须说得出同一个号。
		RunID: o.runID,
		// D-152：自举结论原样交回——"报了哪份清单"必须端侧自己也能复算。
		Caps:        capRep.Capabilities,
		CapsSource:  string(capRep.Source),
		CapsDigest:  capRep.Digest,
		CapsDropped: capRep.DroppedIDs(),
	}

	conn, err := dialHub(o)
	if err != nil {
		return nil, err
	}
	// 续连被拒时要换一条新连接：defer 闭包取变量，跟着最后那条走。
	defer func() { _ = conn.Close() }()
	_ = conn.SetDeadline(time.Now().Add(o.Timeout))

	// §6.5 第③段：上一次尝试留下可续连状态时，先试 `resume` 帧。
	// 被拒不是错误，是本端该退的那一步——换连接走全握手。
	var ad *adopted
	if o.prev.complete() {
		handled, a, rerr := tryResume(conn, o, res, id.Priv)
		if rerr != nil {
			return nil, rerr
		}
		if handled {
			ad = a
		} else {
			_ = conn.Close()
			conn, err = dialHub(o)
			if err != nil {
				return nil, err
			}
			_ = conn.SetDeadline(time.Now().Add(o.Timeout))
		}
	}

	var (
		tr   [32]byte
		keys kdf.Keys
		seq  uint32
		// seedChain 是续连进来的链头：本连接从它继续折叠，收尾再写回 Result/状态。
		// 全握手路径留零值，`runTurn` 内部会补成 genesis。
		seedChain sessionchain.Head
	)
	if ad != nil {
		// 续连：没有新握手，密钥与 transcript 沿用旧会话，发帧序号接着上次
		// （`nonce = seq‖kid‖sid_tag`，回 0 就撞车）。
		tr, keys, seq = ad.transcript, ad.keys, ad.seq
		seedChain = ad.chain
	} else {
		eph, err := generateEph()
		if err != nil {
			return nil, err
		}
		nonceC, err := randomHex(16)
		if err != nil {
			return nil, err
		}
		hello, err := wire.BuildHello(hex.EncodeToString(id.Pub), o.Profile, o.CompRoot, capRep.Capabilities, eph.Public(), nonceC)
		if err != nil {
			return nil, err
		}
		// D-227：hello 的可选特性只经唯一入口写入；空列表直接删键（旧字节不变）。
		handshake.WithFeatures(hello, o.Features)
		if err := wire.WriteMessage(conn, seq, wire.TypeHello, hello); err != nil {
			return nil, err
		}

		typ, challenge, err := wire.ReadMessage(conn)
		if err != nil {
			return nil, fmt.Errorf("读 challenge 失败：%w", err)
		}
		if typ == wire.TypeError {
			return nil, refuseErr(challenge)
		}
		if typ != wire.TypeChallenge {
			return nil, fmt.Errorf("期待 challenge，实得 %s", typ)
		}
		cpub, err := wire.ChallengeHubPub(challenge)
		if err != nil {
			return nil, err
		}
		if err := wire.NormalizeSignatures(challenge, "hub_sig"); err != nil {
			return nil, err
		}
		if !pubEqual(cpub, hubPub) {
			return nil, fmt.Errorf("challenge.hub_pub 与入网下发的 hub 公钥不一致（可能是中间人）")
		}
		if err := wire.VerifyChallenge(hubPub, hello, challenge); err != nil {
			return nil, fmt.Errorf("challenge 验签失败：%w", err)
		}
		chosen, _ := challenge["chosen"].(map[string]any)
		if err := handshake.ValidateSuite(chosen); err != nil {
			return nil, err
		}

		auth, err := wire.BuildAuth(id.Priv, hello, challenge, "", "")
		if err != nil {
			return nil, err
		}
		seq++
		if err := wire.WriteMessage(conn, seq, wire.TypeAuth, auth); err != nil {
			return nil, err
		}

		typ, welcome, err := wire.ReadMessage(conn)
		if err != nil {
			return nil, fmt.Errorf("读 welcome 失败：%w", err)
		}
		if typ == wire.TypeError {
			return nil, refuseErr(welcome)
		}
		if typ != wire.TypeWelcome {
			return nil, fmt.Errorf("期待 welcome，实得 %s", typ)
		}
		if err := wire.NormalizeSignatures(welcome, "sig"); err != nil {
			return nil, err
		}
		if err := wire.VerifyWelcome(hubPub, hello, challenge, auth, welcome); err != nil {
			return nil, fmt.Errorf("welcome 验签失败：%w", err)
		}
		// 指纹比对：验签之后、看档位之前——先认人，再谈条件。
		if got := pintable.Fingerprint(cpub); got != o.Bundle.HubFP {
			return nil, fmt.Errorf("hub 指纹不一致：入网下发 %s，实得 %s", o.Bundle.HubFP, got)
		}
		granted := ""
		if sec, ok := welcome["security"].(map[string]any); ok {
			granted, _ = sec["profile"].(string)
		}
		if _, err := secprofile.VerifyGranted(o.Profile, granted); err != nil {
			return nil, fmt.Errorf("协商档位低于声明：声明 %s，授予 %s（%w）", o.Profile, granted, err)
		}
		res.SessionID = stringField(challenge, "session_id")
		res.Profile = granted
		// D-227：welcome 回带的特性与本端 hello 声明求交，才是真正生效的协商结果。
		// 只有交集里的能力能驱动可选键；未知特性由 FeaturesOf/NegotiateFeatures 忽略。
		res.NegotiatedFeatures = handshake.NegotiateFeatures(o.Features, handshake.FeaturesOf(welcome))
		// `challenge.epoch` 是 Hub 的代次：记下来给下一次续连用（§6.5 第 2 步）。
		if v, ok := challenge["epoch"]; ok {
			if e, ok := uint64Of(v); ok {
				res.Epoch = e
			}
		}

		if err := runContract(conn, &seq, res, id.Priv, capRep.Capabilities); err != nil {
			return nil, err
		}
		res.ContractReady = true

		tr, err = handshake.TranscriptHash(hello, challenge, auth, welcome)
		if err != nil {
			return nil, err
		}
		peerS, err := wire.EphPub(challenge, "eph_pub_s")
		if err != nil {
			return nil, err
		}
		shared, err := eph.Shared(peerS)
		if err != nil {
			return nil, err
		}
		keys, err = SessionKeys(tr, shared)
		if err != nil {
			return nil, err
		}
	}
	// 握手预算到此为止：`SetDeadline` 连写截止一起设了，不清掉会让 20s 后的
	// 心跳 pong 写不出去（表现为"回 pong 失败"）。此后只由每帧读截止约束。
	_ = conn.SetDeadline(time.Time{})

	texts := make([]string, 0, len(o.Turns)+1)
	// F-04：源模式没有"待发正文"这个概念——正文在持久队列里，由 `Source.Next` 逐条交给
	// 回合循环。这里留空切片而不是留 nil，是为了让下游 `len(texts)` 的判据稳定为 0。
	if o.Source != nil {
		texts = nil
	} else {
		if o.TurnText != "" {
			texts = append(texts, o.TurnText)
		}
		texts = append(texts, o.Turns...)
	}
	// P15.1 续跑：重连后从 `startAt` 起发，已完成的回合不再重发（重发也只得到 replay 标记）。
	if o.startAt >= len(texts) {
		texts = nil
	} else if o.startAt > 0 {
		texts = texts[o.startAt:]
	}

	if len(texts) > 0 || o.Source != nil || o.HeartbeatWindow > 0 {
		// B11①：只有"本端请求 + 双方协商成功"两条同时在场才发 `credit.final_only`。
		finalOnly := o.FinalOnly
		if finalOnly {
			ok := false
			for _, f := range res.NegotiatedFeatures {
				if f == wire.FeatureCreditFinalOnly {
					ok = true
					break
				}
			}
			finalOnly = ok
		}
		// §14.1.1 rekey 要验 Hub 的 resp 签名：公钥取自**注册表**（`Bundle`），
		// 不是 hello 自称——与握手期验 `challenge.hub_pub` 同源同判据。
		hubPub, err := o.Bundle.HubPublic()
		if err != nil {
			return nil, err
		}
		terr := runTurn(conn, &seq, res, keys, turnOpts{
			texts: texts, window: o.HeartbeatWindow, hbTimeout: o.HeartbeatTimeout,
			journal: o.Journal, ttsDir: o.TTSDir, dropAcks: o.DropAcks,
			paramsOverride: o.ParamsDigestOverride,
			priv:           id.Priv, completionOutcome: o.CompletionOutcome, observe: o.Observe,
			userID: o.UserID, userPriv: o.UserPriv,
			continueAfterReject: o.ContinueAfterReject,
			classes:             o.CompletionClasses, mediaPlay: o.MediaPlayMs,
			capsDigest: o.CapsDigestOverride,
			startAt:    o.startAt, runID: o.runID, gate: o.pending, onChunk: o.OnChunk,
			source:     o.Source, hold: o.Source != nil && o.Stop != nil, stop: o.Stop,
			transcript: tr, hubPub: hubPub, rekeyAfter: o.RekeyAfterFrames,
			creditWindow: o.CreditWindow, finalOnly: finalOnly, cancelAfter: o.CancelAfterChunks,
			chain: seedChain,
		})
		// 断线也要把"可续连的状态"交回调用方：下一次尝试要靠它发 `resume`，
		// 而它同样靠回合循环跑过才知道 `scene_digest` 与 `last_seq`。
		res.state = captureState(o, res, tr, keys, seq)
		if terr != nil {
			// 已完成的回合也一并交回（重连的续跑点只能靠它）。
			return res, terr
		}
	}
	return res, nil
}

// refuseErr 把统一失败回执还原成一个错误，码是唯一的对外信息。
func refuseErr(body map[string]any) error {
	code, _ := body["code"].(string)
	if code == "" {
		code = "AUTH_FAILED"
	}
	// `hbs/9`（F-10）：错误回执可带 `reason`，闭集是 admission / backup_drain /
	// version / provider_failed。带上它的意义只有一条：让升级期那类"版本太低"的拒绝
	// 在客户端一眼可见，而不是让人去服务器审计里猜。
	//
	// 不带 reason 时措辞与上游逐字一致，也不会凭猜补一个值。
	if reason, _ := body["reason"].(string); reason != "" {
		return fmt.Errorf("%s(%s)：认证被拒（细节只在对端审计里）", code, reason)
	}
	return fmt.Errorf("%s：认证被拒（细节只在对端审计里）", code)
}

func pubEqual(a, b ed25519.PublicKey) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func stringField(m map[string]any, k string) string {
	s, _ := m[k].(string)
	return s
}
