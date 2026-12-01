package nodeclient

// turn.go 是 P13.3/P13.4/P13.5 的客户端侧：`ready` 之后逐条发 `intent`、读 `result`，
// 并按 P13.4 回应 Hub 的 `ping`；P13.5 起支持同一连接连发多条 intent，且每条
// 都写进本地账本（`turn.Journal`），供与 Hub 审计逐条比对摘要。
//
// 仍不做排队与并发：多回合调度属 P14，本步只保证"同连接连续回合不串"。

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"
	"net"
	"sync"
	"time"

	"github.com/jakylee/hornet-harness-plus/internal/basecopy/l1/ecdh"
	"github.com/jakylee/hornet-harness-plus/internal/basecopy/l1/handshake"
	"github.com/jakylee/hornet-harness-plus/internal/basecopy/l1/heartbeat"
	"github.com/jakylee/hornet-harness-plus/internal/basecopy/l1/identity"
	"github.com/jakylee/hornet-harness-plus/internal/basecopy/l1/kdf"
	"github.com/jakylee/hornet-harness-plus/internal/basecopy/l1/nodeexec"
	"github.com/jakylee/hornet-harness-plus/internal/basecopy/l1/rekey"
	"github.com/jakylee/hornet-harness-plus/internal/basecopy/l1/sessionchain"
	"github.com/jakylee/hornet-harness-plus/internal/basecopy/l1/streamfanout"
	"github.com/jakylee/hornet-harness-plus/internal/basecopy/l1/turn"
	"github.com/jakylee/hornet-harness-plus/internal/basecopy/l2/wire"
	"github.com/jakylee/hornet-harness-plus/internal/basecopy/protocol/framecodec"
)

// RekeyAfterFrames 是发起 rekey 的帧数阈值（§8.2 `rekey_after_frames` = 2^31）。
//
// 取定义处的值而不是自选一个更小的：阈值是安全参数（密钥暴露窗口的上界），
// 调小会让"rekey 频率"变成实现偏好而非契约；需要更短的演练间隔时由 `turnOpts.rekeyAfter`
// 注入（门禁专用），生产路径永远走这里。
const RekeyAfterFrames uint32 = 1 << 31

// UnexpectedLimit 是单回合允许"不认识帧"的上限（T12）。
//
// 16 的依据：正常对端在一回合里一帧都不该多；并发广播最多几帧，协议演进一次也只多一两种。
// 超限只可能来自对端在灌垃圾帧，此时断连比继续读更安全（不无限占用读循环）。
const UnexpectedLimit = 16

// SessionKeys 从握手素材派生三把钥。//
// `shared` 必须是对端**临时**公钥（不是设备公钥）：PFS 依赖临时钥一次一换，
// 用设备静态钥派生就等于把前向安全交回去。
func SessionKeys(transcript [32]byte, shared []byte) (kdf.Keys, error) {
	return kdf.Derive(transcript, shared, 0)
}

// turnOpts 是一次会话的客户端行为参数。
type turnOpts struct {
	texts     []string
	window    time.Duration
	hbTimeout time.Duration
	journal   *turn.Journal
	// ttsDir 非空时把语音音频落盘（P14.3 证据）；默认不写。
	ttsDir string
	// dropAcks 为真时不回分片 ack（失败面演练）。
	dropAcks bool
	// paramsOverride 非空时用它顶替下沉帧的参数摘要（T15 失败面演练：让 Hub 遇到
	// "端侧回报的摘要与下发不符"）。生产路径恒为空。
	paramsOverride string
	// priv 是本端身份私钥：`act/result` 用它签名（P15.1 起 Hub 会验这把钥）。
	priv ed25519.PrivateKey
	// userID / userPriv 是 `hbs/8` 的用户自证钥对：非空时每条 intent 都带 `user_sig`。
	// 只给用户 id 不给私钥即"无自证"（不签、不声明），不会拿设备钥代签。
	userID   string
	userPriv ed25519.PrivateKey
	// continueAfterReject 为真时，`error` 帧只终结**这一条** intent，不终结本连接（演练用）。
	//
	// 生产路径恒为假：被拒是业务性结论，重发同一条只会再被拒，所以真客户端应当停下等人看。
	// 打这个开关的唯一理由是让"连败退避"这件事在**真双进程**下可造——否则一个老实客户端
	// 永远只会制造一次失败，Hub 那条阈值在进程边界上就永远测不到。
	continueAfterReject bool
	// completionOutcome 非空时，收到每条 result 后回报一条完成回执（D-145）：
	// 取白名单值 DISPLAYED/PLAYED/RENDERED，表示端侧已实际处理完该回合正文。
	// 为空则保持历史行为（只记账本、不发回执），不影响既有门禁与工具。
	completionOutcome string
	// classes 是按类回执模式要回报的产物类（D-151）；非空即取代 completionOutcome。
	classes []string
	// observe 为真时处理同场景广播帧（D-150）：拼回全文并计入 Result.Observed。
	// 为假时广播帧只计数后丢弃——既不认领也不报错（打开 Hub 广播不该打断旧客户端）。
	observe bool
	// startAt 是"从第几条 intent 开始"（断线重连后的续跑点），也是 intent_id 的序号基准。
	//
	// N13：改名前叫 `resume`，与 §6.5 的续连帧同名；两者在同一条重连路径上都要用。
	startAt int
	// onChunk 是增量出口（C2/D-191）；nil 表示只结算全文。`sink()` 把它们包成统一出口。
	onChunk func(Chunk)
	// gate 是本会话的待发队列（C1/D-190）：写 `intent` 之前登记、拿到结论后出队。
	// nil 表示不登记（单测与最小调用路径，以及 F-04 的持久源模式）。
	gate *pendingGate
	// source 非空时由它供给待发（F-04）：`texts` 退化为空切片，`gate` 不再登记。
	source Source
	// hold 为真时本连接常驻：队列暂时空不收工，继续读（心跳照回），等新条目进来。
	hold bool
	// stop 关闭时常驻循环以 `ErrSourceStopped` 收口；nil 表示不会主动停。
	stop <-chan struct{}
	// runID 是本次运行的代际（进 intent_id，隔开不同次运行）。
	runID string
	// mediaPlay 是一次媒体播放的时长（T16）；为 0 取 `MediaPlayDefault`。
	mediaPlay time.Duration
	// capsDigest 非空时用它顶替 pong 里的 `capability_digest`（T17 失败面演练：
	// 让 Hub 看到"端侧报的能力版本与它记下的不一致"）。生产路径恒为空。
	capsDigest string
	// transcript 是握手四条的摘要（§6.3）：rekey 派生新代要用同一份 salt。
	transcript [32]byte
	// hubPub 是 Hub 长期公钥（注册表来源，不是 hello 自称），用来验 `rekey/resp`。
	hubPub ed25519.PublicKey
	// rekeyAfter 是发起 rekey 的帧数阈值（§8.2 `rekey_after_frames`，默认 2^31）；
	// 为 0 取 `RekeyAfterFrames`。门禁把它压到个位数才能在真机上跑到一次 rekey。
	rekeyAfter uint32
	// creditWindow 是本端授予 Hub 的帧窗口（B1/hbs/8）；0 表示不启授信面。
	creditWindow int
	// finalOnly 为 true 时，授信帧带 `final_only`（B11①）；调用方只在协商成功时置位。
	finalOnly bool
	// cancelAfter 是"收到第 N 片后发 `turn/cancel`"（B4 演练面）；0 表示不取消。
	cancelAfter int
	// chain 是续连时接上的结果帧链头（Q-P19-6）：本次连接从它继续折叠，
	// 零值表示"从 genesis 起算"（新会话）。
	chain sessionchain.Head
}

// sink 把增量出口包成统一调用点：没设回调时是空操作，调用点不写 nil 判断。
func (o turnOpts) sink() chunkSink { return chunkSink{o.onChunk} }

// N14 的两条上界：旁观拼装桶曾经"只增不减"——发起方半途断线时那桶永远等不到末帧，
// 既不会 `delete`，也没有任何超时，一条长连接里未拼完的桶随断线发起方数量线性上涨。
// 现在按"最后更新时间"过期清扫，并按个数封顶（超容量淘汰最旧）。
const (
	observedIdleTTL   = 60 * time.Second
	observedBucketCap = 32
	// sourcePoll 是常驻模式下队列空的轮询间隔（F-04）：它同时是这段时间的读截止，
	// 所以取 100ms——既让新条目秒级内被发出，又不至于把一条空闲连接刷成忙等。
	sourcePoll = 100 * time.Millisecond
)

// observedBucket 是旁观回合的一个拼接桶：拼装器 + 最后收到分片的时刻。
type observedBucket struct {
	asm *streamfanout.Assembler
	at  time.Time
}

// pruneObserved 清掉过期桶并按容量淘汰最旧的；返回（过期数, 淘汰数）。
//
// 半截桶没有正文可交，处置就是丢弃——它的到达事实已经记在 `ObservedFrames` 里，
// 而 `Observed` 只收拼完的整回合。
func pruneObserved(m map[string]*observedBucket, now time.Time) (expired, evicted int) {
	for id, b := range m {
		if now.Sub(b.at) > observedIdleTTL {
			delete(m, id)
			expired++
		}
	}
	for len(m) > observedBucketCap {
		oldest := ""
		var oldestAt time.Time
		for id, b := range m {
			if oldest == "" || b.at.Before(oldestAt) {
				oldest, oldestAt = id, b.at
			}
		}
		delete(m, oldest)
		evicted++
	}
	return expired, evicted
}

// dispatchJob 是一条已到手的派发：worker 只按到达顺序执行，正文与 intent 原文成对保留。
//
// `text` 在帧到达时就取走（`next-1` 是刚发的那条 intent）：延后取会让"下一个回合开始"后
// 拿错原文——派发与 intent 的配对必须由到达时刻决定，不能由执行时刻决定。
type dispatchJob struct {
	body map[string]any
	text string
}

// runTurn 逐条发 intent、等对应 result，并在 `window` 内持续应答心跳。
//
// 回合与心跳共用一条读循环：心跳帧随时可能到达，等待 result 期间也必须回 pong，
// 否则 Hub 会先把会话判失联、再谈回合。
//
// N9：派发执行不在读循环里跑（见循环前的 `dispCh`）。读循环只做协议层，
// 慢工具因此不再压住 pong。
func runTurn(conn net.Conn, seq *uint32, res *Result, keys kdf.Keys, o turnOpts) (err error) {
	tag := wire.SidTag(res.SessionID)
	// C7/N17：增量出口走有界队列 + 单 worker，回调不占读循环。
	// 收尾（无论成功失败）都排空队列并把丢弃数记进结果——"少看了几帧"必须有账。
	pump := newChunkPump(o.onChunk)
	defer func() { res.ChunkDrops += pump.stop() }()
	// Q-P19-6：本连接从 seed 链头继续折叠，收尾写回 `res.Chain` 供下次续连上报。
	chain := o.chain
	if chain.Seq == 0 && chain.Hash == "" && chain.State == "" {
		chain = sessionchain.Genesis()
	}
	defer func() { res.Chain = chain }()
	// §14.1.1 rekey：接管已派生的 kid=0 密钥；`sealer` 是**当前代**，切代时整体替换。
	// 两者同源（都从 `rk` 取），避免"换了密钥没换 kid"这种解不开却查不出的错。
	rk := rekey.New(o.transcript, tag)
	rk.Adopt(keys)
	sealer := rekey.Wrap(keys)
	// rekeyAfter 是阈值：0 取默认（§8.2 的 2^31）。
	rekeyAfter := o.rekeyAfter
	if rekeyAfter == 0 {
		rekeyAfter = RekeyAfterFrames
	}
	// pendingKID 非 0 表示"已发 req、等 resp"：期间不重复发起。
	var pendingKID uint32
	var pendingEph *ecdh.Pair
	// sinceRekey 是**当前代**已发出的帧数（切代即归零）。
	//
	// 为什么不用 `*seq >= rekeyAfter` 直接判：seq 是 32 位单调递增，一旦越过阈值，
	// 之后每一帧都满足条件——那不是"每 2^31 帧轮换一次"，而是"过线之后每帧换一次密钥"。
	// 按代内帧数计才与 §8.2 `rekey_after_frames` 的语义一致（该参数说明"帧 seq 过半强制
	// rekey"，即每个 seq 周期一次；代内计数在效果上等价，且不受 32 位回绕影响）。
	var sinceRekey uint32
	timeout := o.hbTimeout
	if timeout <= 0 {
		timeout = heartbeat.Timeout * time.Second
	}
	deadline := time.Now().Add(o.window)
	next := 0
	// sentTexts 是本次连接已发出的正文（按发出顺序），供派发与账本按 `next-1` 取原文。
	// 上游直接读 `o.texts`；F-04 的源模式没有这个切片，必须自己留一份。
	sentTexts := make([]string, 0, len(o.texts)+1)
	// sentIDs 是本次连接发过的 intent 号集合：用来把「续连补尾」与「本连接没发过的迟到帧」
	// 分开（两者都不得覆盖当前回合，但成因不同，见 `Result.StaleFrames`）。
	sentIDs := make(map[string]bool, len(o.texts)+1)
	// sourceDrained 表示"上一次取源时队列是空的"：源是消费性的，不能靠再取一次判空。
	sourceDrained := false
	pending := ""
	var sentAt time.Time
	// T12：本回合"不认识/不在期待集合内"的帧计数；每回合重新计。
	// 上限存在的意义是防对端用垃圾帧把连接灌满，而不是鼓励忽略——正常对端一帧都不该超。
	unexpected := 0
	audio := newHubAudio()
	// D-146：流式 result 的按序拼接器；只在收到带分片扩展的 result 时才启用，
	// 非流 result（默认路径）完全绕过，零回归。每条回合开始时重置。
	var stream streamfanout.Assembler
	streamActive := false
	// D-150：旁观回合按 turn_id 分桶拼接。不能共用上面那台拼接器——同一连接上可能
	// 交错收到两个发起方（两次处理并发）的广播帧，共用一个桶会把两段正文拼到一起。
	// N14：桶带"最后更新时间"，中途断线的发起方留下的半截桶会被 `pruneObserved` 清掉。
	observed := map[string]*observedBucket{}
	// wmu 守住"分配 seq + 写一帧"这一对动作（T16）。以前只有读循环一个写点，
	// 现在媒体终态由定时器在后台发（`completed`/`interrupted`），两个写点共用
	// 一条连接就必须先锁住 seq，否则会撞号、也会把两帧的字节交错写出去。
	var wmu sync.Mutex
	// pongCaps 是 pong 里要报的"本端能力版本"（T17）：优先取演练用的覆盖值，
	// 否则用本次自举算出的摘要（与 Hub 在 `contract/offer` 记下的是同一算法同一份输入）。
	// 两者都为空时留空，pong 就退化成"原样回声"——宁可不判漂移，也不编一个值。
	pongCaps := o.capsDigest
	if pongCaps == "" {
		pongCaps = res.CapsDigest
	}
	// pickSealer 是读帧路径的代次选择器（§14.1.1 的双窗口）。
	//
	// 从 `rk` 取而不是从 `sealer` 取：`sealer` 只是"当前代"的缓存，切代瞬间两者
	// 可能不同步；`rk` 是代次的唯一事实源，收帧必须问它。
	pickSealer := func(kid uint32) (framecodec.Sealer, error) {
		s, err := rk.SealerFor(kid)
		if err != nil {
			return nil, fmt.Errorf("%w：%v", ErrProtocol, err)
		}
		return s, nil
	}

	// maybeRekey 在帧数达到阈值时发起一次 `rekey/req`（§14.1.1，只有 Node 发起）。
	//
	// 放在"每次写帧之后"而不是定时器里：阈值是**帧数**，用时间触发会让实际切代点
	// 与契约参数脱钩；而每写一帧检查一次的成本是一次整数比较。
	maybeRekey := func() error {
		if o.hubPub == nil {
			// 没有 Hub 公钥就没法验 resp；宁可不发 req，也不要发出去然后只能忽略回应。
			return nil
		}
		if pendingKID != 0 || sinceRekey < rekeyAfter {
			return nil
		}
		cur, ok := rk.KID()
		if !ok {
			return nil
		}
		eph, err := ecdh.Generate()
		if err != nil {
			return fmt.Errorf("%w：生成 rekey ephemeral 失败：%v", ErrProtocol, err)
		}
		nonce := newRekeyNonce()
		wmu.Lock()
		lastSeq := *seq // 切代点之前的最后一帧序号，进签名，供 Hub 判断在途帧
		sig, serr := handshake.SignRekey(o.priv, cur+1, nonce, eph.Public(), lastSeq)
		if serr != nil {
			wmu.Unlock()
			return fmt.Errorf("%w：rekey/req 签名失败：%v", ErrProtocol, serr)
		}
		body := wire.RekeyReqBody(cur+1, nonce, eph.Public(), sig, lastSeq)
		*seq++
		raw, werr := wire.EncodeSealed(wire.KindControl, *seq, wire.ChanControl,
			wire.TypeRekeyReq, body, tag, sealer)
		if werr == nil {
			werr = writeFrame(conn, raw, WriteBudget)
		}
		wmu.Unlock()
		if werr != nil {
			return fmt.Errorf("%w：发 rekey/req 失败：%v", ErrStreamBroken, werr)
		}
		pendingKID, pendingEph = cur+1, eph
		sinceRekey = 0 // 已发起，帧数从零计；resp 回来后正式进入新一代
		return nil
	}

	// handleRekeyResp 结算 Hub 的回应：验签 → 派生 → 切代。
	//
	// 失败即返回错误让连接收尾（§14.1.1「失败：不降级、不沿用旧密钥」）：
	// 忽略一条坏 resp 会让本端停在旧 kid 而 Hub 已切新代，之后每帧都认证失败。
	handleRekeyResp := func(body map[string]any) error {
		f, perr := wire.ParseRekeyResp(body)
		if perr != nil {
			return fmt.Errorf("%w：rekey/resp 形状不合法：%v", ErrProtocol, perr)
		}
		if pendingKID == 0 {
			return fmt.Errorf("%w：收到未请求的 rekey/resp", ErrProtocol)
		}
		if f.KIDNext != pendingKID {
			return fmt.Errorf("%w：rekey/resp 的代次 %d 与请求 %d 不符", ErrProtocol, f.KIDNext, pendingKID)
		}
		if !f.Accept {
			return fmt.Errorf("%w：Hub 拒绝本次 rekey", ErrProtocol)
		}
		if verr := handshake.VerifyRekeyResp(o.hubPub, f.KIDNext, f.Nonce, f.EphPub, f.Sig); verr != nil {
			return fmt.Errorf("%w：rekey/resp 验签失败：%v", ErrProtocol, verr)
		}
		shared, serr := pendingEph.Shared(f.EphPub)
		if serr != nil {
			return fmt.Errorf("%w：rekey 计算共享密钥失败：%v", ErrProtocol, serr)
		}
		keys, rerr := rk.Rekey(shared, f.KIDNext)
		if rerr != nil {
			return fmt.Errorf("%w：rekey 派生新代失败：%v", ErrProtocol, rerr)
		}
		wmu.Lock()
		sealer = rekey.Wrap(keys) // 切代：之后所有写帧都用新 kid
		wmu.Unlock()
		res.Rekeys = append(res.Rekeys, Rekey{KIDFrom: f.KIDNext - 1, KIDTo: f.KIDNext})
		pendingKID, pendingEph = 0, nil
		return nil
	}

	sendTTS := func(typ string, body map[string]any) error {
		// 不用 defer 解锁：`maybeRekey` 自己也要拿 wmu，持锁调它就是自锁死。
		wmu.Lock()
		*seq++
		sinceRekey++
		raw, err := wire.EncodeApp(*seq, wire.ChanRPC, typ, body, tag, sealer)
		if err == nil {
			err = writeFrame(conn, raw, WriteBudget)
		}
		wmu.Unlock()
		if err != nil {
			return err
		}
		return maybeRekey()
	}

	sendNext := func() error {
		// F-04：取一条待发。持久源在场时由它供给（正文与条目同事务落盘、`intent_id` 由
		// `(run_id, seq)` 派生，跨进程重启稳定）；否则退回上游的 `texts` 切片路径。
		var intentID, text string
		if o.source != nil {
			it, ok := o.source.Next()
			if !ok {
				sourceDrained = true
				return nil
			}
			sourceDrained = false
			intentID, text = it.IntentID, it.Text
		} else {
			if next >= len(o.texts) {
				return nil
			}
			idx := next
			intentID = IntentID(res.DeviceID, o.runID, o.startAt+idx)
			text = o.texts[idx]
		}
		next++
		sentTexts = append(sentTexts, text)
		sentIDs[intentID] = true
		// C1（D-190）：写帧**之前**登记待发。队列满即拒新 intent（§13.2：满就拒、
		// 不淘汰旧条目），错误原样交回调用方提示用户；登记失败就不写这一帧，
		// 否则会出现"帧已出去、队列里没有"的账实不符。
		//
		// F-04：持久源模式下这条登记已经落盘（`Next` 取的就是磁盘上的条目），
		// 再往内存队列记一份只会多出一份永远不落盘的副本。
		if o.source == nil && o.gate != nil {
			if err := o.gate.Enqueue(intentID, res.DeviceID, text, time.Now().Unix()); err != nil {
				return err
			}
		}
		wmu.Lock()
		*seq++
		sinceRekey++
		body := wire.IntentBody(intentID, res.SessionID, text)
		// `hbs/8` 用户自证：有用户钥才签（签的是 `intent_core` 五键，`turn_id` 用同一条公式先算好）。
		// 拿不到摘要就不签、退回旧形状——宁可"这条不声明用户"，也不发一条签错的。
		if o.userID != "" && len(o.userPriv) == ed25519.PrivateKeySize {
			if dg, derr := wire.IntentParamsDigest(text); derr == nil {
				turnID := wire.TurnIDForIntent(intentID)
				core := identity.Core{
					IntentID: intentID, Method: wire.IntentMethodTurn,
					ParamsDigest: dg, UserID: o.userID, TurnID: turnID,
				}
				if sig, serr := identity.SignIntent(o.userPriv, core); serr == nil {
					body = wire.SignedIntentBody(intentID, res.SessionID, text,
						o.userID, turnID, dg, base64.StdEncoding.EncodeToString(sig))
				}
			}
		}
		raw, err := wire.EncodeApp(*seq, wire.ChanRPC, wire.TypeIntent, body, tag, sealer)
		if err == nil {
			err = writeFrame(conn, raw, WriteBudget)
		}
		wmu.Unlock()
		if err != nil {
			return err
		}
		if rkErr := maybeRekey(); rkErr != nil {
			return rkErr
		}
		pending = intentID
		sentAt = time.Now()
		unexpected = 0                    // 新回合：宽容计数从头算
		stream = streamfanout.Assembler{} // 新回合：清空上一回合的拼接状态
		streamActive = false
		return nil
	}

	// B1（hbs/8）：授信面由**接收方**开启。必须在第一条 intent 之前授一整窗——
	// 顺序反了，Hub 的前几片流会按"未协商"的旧语义直接发，窗口就不成立（只是事后生效）。
	sendControl := func(typ string, body map[string]any) error {
		wmu.Lock()
		*seq++
		sinceRekey++
		raw, err := wire.EncodeControl(*seq, typ, body, tag, sealer)
		if err == nil {
			err = writeFrame(conn, raw, WriteBudget)
		}
		wmu.Unlock()
		if err != nil {
			return fmt.Errorf("%w：发控制面消息 %s 失败：%v", ErrStreamBroken, typ, err)
		}
		return maybeRekey()
	}
	creditWin := o.creditWindow
	// B11①：`final_only` 只在双方握手协商成功后出现；缺省用 CreditBody 保持旧字节。
	creditBody := func() map[string]any {
		if o.finalOnly {
			return wire.CreditBodyFinalOnly(creditWin, creditWin)
		}
		return wire.CreditBody(creditWin, creditWin)
	}
	if creditWin > 0 {
		if err := sendControl(wire.TypeCredit, creditBody()); err != nil {
			return err
		}
	}
	// 回补：每消费够半窗就补一次。按批而不是按帧，避免"每收一帧发一条控制帧"把
	// 控制面自己撑成流量源；半窗保证窗口永远不会在回补前耗尽。
	creditBack := func() error {
		if creditWin <= 0 {
			return nil
		}
		if err := sendControl(wire.TypeCredit, creditBody()); err != nil {
			return err
		}
		return nil
	}
	consumed := 0
	backAt := creditWin / 2
	if backAt < 1 {
		backAt = 1
	}
	chargeCredit := func() error {
		if creditWin <= 0 {
			return nil
		}
		consumed++
		if consumed < backAt {
			return nil
		}
		consumed = 0
		return creditBack()
	}
	if err := sendNext(); err != nil {
		return err
	}

	// emitCompletion 发一条按产物类的完成回执（D-151）。
	//
	// outcome 不在这里挑：由 wire 的 (类, outcome) 矩阵逆查（SoleOutcome）取，
	// 端侧挑错就是"用 PLAYED 报正文"，矩阵会拒——与其让 Hub 拒，不如端侧根本没有选择权。
	// payload 是该类的证据（正文用 reply 原文，语音用音频摘要），Hub 复算摘要验真。
	emitCompletion := func(turnID, class, payload string) error {
		if !wantsClass(o.classes, class) {
			return nil
		}
		outcome, okl := wire.SoleOutcome(class)
		if !okl {
			return fmt.Errorf("%w：产物类 %q 没有唯一的完成标志（不该出现在回执模式里）", ErrProtocol, class)
		}
		a := nodeexec.ActResult{
			TurnID:        turnID,
			ActionID:      wire.CompletionActionIDFor(turnID, class),
			Outcome:       outcome,
			EffectsDigest: nodeexec.EffectsDigest(payload),
			ApprovalRef:   "", // 完成回执不是受控动作，无审批
			Executor:      nodeexec.ExecutorNode,
			UserID:        res.DeviceID,
			Payload:       payload,
		}
		a.Sig = nodeexec.SignAct(o.priv, a)
		if err := sendTTS(wire.TypeActResult, wire.CompletionBodyFor(
			a.TurnID, class, a.Outcome, a.EffectsDigest, a.Executor, a.UserID, a.Sig, a.Payload)); err != nil {
			return fmt.Errorf("%w：回报 %s 完成回执失败：%w", ErrStreamBroken, class, err)
		}
		res.Completions = append(res.Completions, Completion{TurnID: turnID, Class: class, Outcome: outcome})
		return nil
	}

	// P14.3：场景声明了 `tts` 时，最后一条 `result` 之后还要等语音帧（下沉合成或分片下发）。
	// 没有 tts 的场景不引入任何等待——不把"可能不来"的帧变成所有回合的固定延迟。
	// N9：派发执行下沉到 worker 协程，读循环只做协议层。
	//
	// 为什么必须下沉：`handleDispatch` 是真实执行点（工具/受控动作/媒体起播），
	// 以前它在读循环里同步跑，一次慢执行就把 pong 压在执行之后——Hub 侧记的是
	// "端侧没回心跳"，端侧记的是"我在干活"，两边都说不清。单协程队列保住另一半：
	// 派发按到达顺序执行，所以 `act/result` 的顺序与旧行为逐字一致。
	//
	// 失败面不变（T3/N8）：派发失败不可重试，worker 记错误并关连接让读循环退出，
	// 由下面 defer 汇总成 `ErrDispatchRejected`——调用方看到的错误类型与同步执行时相同。
	dispCh := make(chan dispatchJob, 1)
	var (
		dispMu  sync.Mutex
		dispErr error
		dispWG  sync.WaitGroup
	)
	dispWG.Add(1)
	go func() {
		defer dispWG.Done()
		for job := range dispCh {
			derr := handleDispatch(job.body, res, o.priv, job.text, sendTTS, o.mediaPlay)
			if derr == nil {
				continue
			}
			dispMu.Lock()
			if dispErr == nil {
				dispErr = derr
			}
			dispMu.Unlock()
			_ = conn.Close() // 让读循环以 ErrStreamBroken 退出，错误由 defer 汇总
			return
		}
	}()
	defer func() {
		close(dispCh)
		dispWG.Wait()
		dispMu.Lock()
		derr := dispErr
		dispMu.Unlock()
		// 只在"读侧因这次的关连接而退出"时替换错误：别的错误（协议违例、超时）
		// 有更准确的原因，不能被派发错误顶掉。
		if derr != nil && (err == nil || errors.Is(err, ErrStreamBroken)) {
			err = fmt.Errorf("%w：派发执行失败：%v", ErrDispatchRejected, derr)
		}
	}()

	ttsDeadline := time.Time{}
	ttsDone := false

	// ackTurn 是唯一的出队点（F-04）：内存队列（C1/D-190）与持久源都要在这一处收口，
	// 否则两条路径各自出队迟早会出现"内存里没了、盘上还在"。
	//
	// 持久源删不掉时只记账不中断：重发同一条由 Hub 幂等账本吞掉，比让整条连接停下来安全；
	// 但失败次数必须显式化（`Result.AckFailures`），"盘上留着一条已完成回合"是要人看的。
	ackTurn := func(intentID string) {
		if intentID == "" {
			return
		}
		if o.gate != nil {
			o.gate.Ack(intentID)
		}
		if o.source != nil {
			if aerr := o.source.Acked(intentID); aerr != nil {
				res.AckFailures++
			}
		}
	}
	// exhausted 判"这一轮还有没有活可干"：源模式下以最后一次取源结果为准，
	// 否则沿用上游的 texts 下标。
	exhausted := func() bool {
		if o.source != nil {
			return sourceDrained
		}
		return next >= len(o.texts)
	}

	for {
		// 常驻模式下队列空不是"收工"：这条连接要继续活着等新条目，心跳照回。
		if pending == "" && exhausted() {
			if !o.hold || o.source == nil {
				if o.window == 0 {
					if !containsStr(res.VisibleCaps, ttsSceneCap) {
						return nil
					}
					if ttsDone || (!ttsDeadline.IsZero() && !time.Now().Before(ttsDeadline)) {
						return nil
					}
				} else if time.Now().After(deadline) {
					return nil
				}
			}
		}
		// 优雅停止：常驻循环每轮看一次停止信号（轮询间隔见下面的 sourcePoll）。
		if o.stop != nil {
			select {
			case <-o.stop:
				return ErrSourceStopped
			default:
			}
		}
		// 源模式且当前没有在等的回合：每轮都试着取一条（空则不写帧，只等下一个轮询点）。
		if pending == "" && o.source != nil {
			if err := sendNext(); err != nil {
				return err
			}
		}
		wait := timeout
		if o.window > 0 {
			if left := time.Until(deadline); left < wait {
				wait = left
			}
		}
		// 常驻 + 队列空时把读截止压到轮询间隔：新条目要在几十毫秒内被发现，
		// 而这段时间里 Hub 的 ping 一样会被读到、pong 一样会回。
		if o.hold && o.source != nil && pending == "" && wait > sourcePoll {
			wait = sourcePoll
		}
		if pending == "" && !ttsDeadline.IsZero() && !ttsDone {
			if left := time.Until(ttsDeadline); left < wait {
				wait = left
			}
		}
		_ = conn.SetReadDeadline(time.Now().Add(wait))
		f, err := wire.ReadSealedKID(conn, pickSealer, func(k uint8) bool {
			return k == wire.KindApp || k == wire.KindControl
		})
		if err != nil {
			if o.window > 0 && time.Now().After(deadline) {
				return nil
			}
			if ne, ok := err.(net.Error); ok && ne.Timeout() {
				// 常驻模式下这次超时是本端为轮询队列自己设的短截止，不是心跳失联。
				if o.hold && o.source != nil && pending == "" {
					continue
				}
				// 等语音时超时属"这条回合没有语音"（决策 skip），不是心跳失联。
				if pending == "" && !ttsDone && !ttsDeadline.IsZero() {
					return nil
				}
				return fmt.Errorf("%w：心跳超时，%s 内未再收到 Hub 任何帧", ErrStreamBroken, timeout)
			}
			// 双 `%w`：既判得出"连接断了"，也保住底层 `io.EOF`/超时可被 errors.Is/As 识别。
			return fmt.Errorf("%w：读帧失败：%w", ErrStreamBroken, err)
		}
		if f.SidTag != tag {
			return fmt.Errorf("%w：帧的 sid_tag 与会话不符", ErrProtocol)
		}
		typ, body, err := wire.MessageOf(f)
		if err != nil {
			return fmt.Errorf("%w：信封不可解：%v", ErrProtocol, err)
		}
		res.Frames = append(res.Frames, typ)
		// Q-P19-6：`result` 帧进链——**先折后分发**，保证"链里有的帧就是分发看到的帧"，
		// 分支里任何 `continue`/早退都不会让链与事实错位。
		//
		// 折不动（载荷不能规范化）只跳过本站：链停在上一格，宁可下次续连被拒，
		// 也不能带着一格错摘要去判"我们能接上"。
		if f.Kind == wire.KindApp && typ == wire.TypeResult {
			if next, cerr := chain.Fold(f.Seq, body); cerr == nil {
				chain = next
			}
		}
		if f.Kind == wire.KindControl {
			switch typ {
			case wire.TypePing:
				if !replyPongLocked(conn, seq, tag, sealer, body, pongCaps, &wmu, res) {
					return fmt.Errorf("%w：回 pong 失败", ErrStreamBroken)
				}
				res.Heartbeats++
			case wire.TypeRekeyResp:
				// §14.1.1：收到 accept 之后**下一帧**起用新 kid——切代发生在
				// `handleRekeyResp` 内部，本循环的下一轮读帧就已用新代解。
				if err := handleRekeyResp(body); err != nil {
					return err
				}
			default:
				// C6/N16（D-199）：把"名字认不认识"与"本端此刻处不处理"分开。
				//
				// 旧写法 `default: ErrProtocol` 靠"Hub 只发 ping 与 rekey/resp"这一实现巧合
				// 成立——Hub 侧任何一次控制面扩写（`credit` 已存在、以后还会有别的）
				// 都会被端侧判成协议违例并断链。读帧面的闭集由 `wire.ControlNames()`
				// 单点定义：名在闭集内而本端暂无处理（`credit`/`turn/cancel`/`pong`
				// 目前只由 Node→Hub 方向使用）→ 忽略本帧、继续读；真不在闭集才是对端乱发。
				if wire.IsControlName(typ) {
					continue
				}
				return fmt.Errorf("%w：控制面收到未知消息：%s", ErrProtocol, typ)
			}
			continue
		}
		switch typ {
		case wire.TypeResultDispatch:
			// 派发先于 `result` 到达：端侧执行并回报 `act/result`（P15.1）。
			//
			// N9：只把活交给 worker，不在这里执行——读循环要继续读心跳。
			// 原文取 `next-1`（刚发的那条 intent），由到达时刻定，不由执行时刻定。
			dispCh <- dispatchJob{body: body, text: sentTexts[next-1]}
		case wire.TypeResult:
			// D-150：同场景广播帧先分流。它不属于本连接的回合（intent_id 是发起方的），
			// 不能被当成"我那条 result"——否则会记错账本，还会对别人的回合回完成回执。
			if wire.IsBroadcast(body) {
				res.ObservedFrames++
				if !o.observe {
					res.BroadcastsIgnored++
					continue
				}
				bturnID, _ := body["turn_id"].(string)
				origin, _ := body["session_id"].(string)
				if !wire.IsStreamChunk(body) {
					// 非流式广播：整段一帧，直接结算，不进拼接器。
					breply, _ := body["text"].(string)
					res.Observed = append(res.Observed, TurnResult{
						TurnID: bturnID, Reply: breply, Origin: origin,
					})
					continue
				}
				pruneObserved(observed, time.Now())
				b := observed[bturnID]
				if b == nil {
					b = &observedBucket{asm: &streamfanout.Assembler{}}
					observed[bturnID] = b
				}
				b.at = time.Now()
				idx, iok := wire.StreamInt(body, wire.FieldChunkIndex)
				total, tok := wire.StreamInt(body, wire.FieldChunkTotal)
				delta, _ := body[wire.FieldTextDelta].(string)
				cum, _ := body[wire.FieldCumDigest].(string)
				final, _ := body[wire.FieldFinal].(bool)
				if !iok || !tok || cum == "" {
					return fmt.Errorf("%w：广播帧字段不合法（%s）：idx=%d total=%d cum=%q", ErrProtocol, bturnID, idx, total, cum)
				}
				done, aerr := b.asm.Add(streamfanout.Chunk{
					Index: idx, Total: total, Delta: delta, Cum: cum, Final: final,
				})
				if aerr != nil {
					return fmt.Errorf("%w：广播帧拼装失败（%s）：%v", ErrProtocol, bturnID, aerr)
				}
				// C2（D-191）：旁观的流式广播也走增量出口，Origin 标明是谁的回合。
				// C7：入队而非同步回调（见 `chunkPump`）。
				if o.onChunk != nil {
					cumText, _ := b.asm.Prefix(idx)
					pump.submit(Chunk{
						TurnID: bturnID, Origin: origin, Index: idx, Total: total,
						Delta: delta, Text: cumText, Final: final,
					})
				}
				if !done {
					continue // 中间帧：等后续帧，心跳仍走上面的控制面分支
				}
				// B2（hbs/8）：广播末帧同样带全文——旁观路径与自有回合同一口径。
				if got, _ := body["text"].(string); got != b.asm.Text() {
					return fmt.Errorf("%w：广播末帧正文与拼装结果不符（%s）：信封 %d 字／拼装 %d 字",
						ErrProtocol, bturnID, len([]rune(got)), len([]rune(b.asm.Text())))
				}
				res.Observed = append(res.Observed, TurnResult{
					TurnID: bturnID, Reply: b.asm.Text(), Origin: origin,
				})
				delete(observed, bturnID)
				continue
			}
			// `A11`（`D-212`）：Hub 对**已结算**的 intent 只回一条幂等标记
			// `result{text: "replay:<intent_id>"}`，正文不重放。它既不是回复，也不是补尾帧。
			//
			// 必须判在补尾判据**之前**：重发同一 intent 时 `pending` 恰好等于标记里的号，
			// `isChainedResult` 判不出来，标记就会被当成正文写进 `Turns` 与本地账本，还会被
			// 签进 `effects_digest` 回执——审计链上因此多一条"播完了"，其摘要是标记串的摘要。
			if id, marker := wire.IsReplayMarker(body); marker {
				res.ReplayMarkers++
				if pending != "" && id == pending {
					// 本端在等的这条回合，正文已经取不回（Hub 侧只剩摘要）。只能把它从待发
					// 队列摘掉、往前推进：不写 Turns、不记账本、不回执——这三条任一做了，
					// 都会把"没收到过正文"伪装成"收到过"。
					streamActive = false
					stream = streamfanout.Assembler{}
					ackTurn(pending)
					pending = ""
					if err := sendNext(); err != nil {
						return err
					}
				}
				continue
			}
			// `hbs/8` 补尾帧：续连时 Hub 会按原 `seq` 逐字重发本端缺的几格。
			// 判据是**意图号对不上本回合挂起的 `pending`**——补尾帧属于更早的回合
			// （`pending` 为空时更是如此），上面已经折进链，这里只计数、不结算、不回执。
			//
			// 为什么不能让它走下面的正常结算：它会把上一个回合的正文记成"我这条回复"，
			// 本地账本与 `res.Turns` 都会多一条，而 Hub 那边根本没有这个回合。
			if isChainedResult(body, pending) {
				// F-04 旧连接隔离：号对不上当前回合的帧一律**不许**结算。再按"本连接发过没有"
				// 分成两类——发过的是续连补尾（Hub 按原 seq 重发的历史 body），没发过的是
				// 迟到帧（旧连接的下半截、或别的发起方）。两类都不覆盖 `res.Reply`。
				if id, _ := body["intent_id"].(string); sentIDs[id] {
					res.ChainedFrames++
				} else {
					res.StaleFrames++
				}
				continue
			}
			reply, _ := body["text"].(string)
			turnID, _ := body["turn_id"].(string)
			// B4（hbs/8）：被取消的回合结论——整段收口，不喂拼装器、不记本地账本、
			// 不回完成回执。`Reply` 是取消前已到的部分，与 Hub 侧"已发出多少"同口径。
			if wire.IsCanceled(body) {
				res.Turns = append(res.Turns, TurnResult{
					IntentID: pending, TurnID: turnID, Reply: reply, MS: turnMS(sentAt), Canceled: true,
				})
				res.Reply, res.TurnID, res.Canceled = reply, turnID, true
				streamActive = false
				ackTurn(pending)
				pending = ""
				if err := sendNext(); err != nil {
					return err
				}
				continue
			}
			// D-146 阶段 B / B2（hbs/8）：流式分片 result。`text` 中间帧是本帧增量、
			// 末帧是全文；累计正文由 `text_delta` 就地拼接、由 `cumulative_digest` 校验。
			// 非末帧只喂拼接器、不记账本、不发下一条 intent；末帧用拼接后的全文结算。
			if !wire.IsStreamChunk(body) && streamActive {
				return fmt.Errorf("%w：流式中途收到非分片 result（%s）：序列被打断", ErrProtocol, turnID)
			}
			if wire.IsStreamChunk(body) {
				streamActive = true
				res.StreamFrames++
				idx, iok := wire.StreamInt(body, wire.FieldChunkIndex)
				total, tok := wire.StreamInt(body, wire.FieldChunkTotal)
				delta, _ := body[wire.FieldTextDelta].(string)
				cum, _ := body[wire.FieldCumDigest].(string)
				final, _ := body[wire.FieldFinal].(bool)
				if !iok || !tok || cum == "" {
					return fmt.Errorf("%w：流帧字段不合法（%s）：idx=%d total=%d cum=%q", ErrProtocol, turnID, idx, total, cum)
				}
				// B2（hbs/8）：信封 `text` 的语义必须是"中间帧＝本帧增量、末帧＝全文"。
				// 这一条是契约断言而不是冗余校验：Hub 若退回累计语义，客户端会把它当成
				// "正文变短"或"重复拼接"，两种错误都只会表现为"回复看起来被截断"。
				// 末帧的期望值要等这一帧喂进拼装器才知道，放到下面 complete 分支比对。
				if got, _ := body["text"].(string); !final && got != delta {
					return fmt.Errorf("%w：中间帧 text 与 text_delta 不符（%s）：text=%q delta=%q",
						ErrProtocol, turnID, got, delta)
				}
				// B13①（P18.5）：同一回合的帧若**从 index 0 重新开始**，说明 Hub 正在做
				// 整回合回放（续连后重发整批分片，`seq` 已换新——那是重发，不是重传）。
				// 拼装器必须就地重置：否则旧前缀会与回放来的前缀叠加，`cumulative_digest`
				// 校验必挂，且用户会看到正文重复一遍。
				//
				// 判据用"已拼装出正文 + idx==0"而不是"第二次见到 idx==0"：一次尝试里
				// index 0 只会合法出现一次，所以这条判据不会误伤正常回合。
				if idx == 0 && stream.Text() != "" {
					stream = streamfanout.Assembler{}
				}
				c := streamfanout.Chunk{
					Index: idx, Total: total, Delta: delta, Cum: cum, Final: final,
				}
				complete, aerr := stream.Add(c)
				if aerr != nil {
					return fmt.Errorf("%w：流帧拼装失败（%s）：%v", ErrProtocol, turnID, aerr)
				}
				// C2（D-191）：中间的每一帧就到手即交——端侧不必等末帧才知道前文。
				// C7/N17：交到队列（worker 串行回调），读循环只做一次非阻塞入队。
				if o.onChunk != nil {
					cumText, _ := stream.Prefix(idx)
					pump.submit(Chunk{
						TurnID: turnID, Index: idx, Total: total,
						Delta: delta, Text: cumText, Final: final,
					})
				}
				// B1（hbs/8）：本帧消费完就回补额度（够半窗发一次，见 chargeCredit）。
				if cerr := chargeCredit(); cerr != nil {
					return cerr
				}
				// B4（hbs/8）：到点发一次取消。发完不退出——取消的结论仍要等 Hub 的
				// 那一帧 `result{canceled}` 才收口，端侧不能自己宣布"结束了"。
				if o.cancelAfter > 0 && res.StreamFrames == o.cancelAfter {
					if cerr := sendControl(wire.TypeTurnCancel, wire.TurnCancelBody(pending, turnID)); cerr != nil {
						return cerr
					}
				}
				if !complete {
					continue // 等下一帧；心跳仍在上面的控制面分支处理
				}
				// 末帧：用拼接结果替换累计 text；一致性已在 Assembler.Add 的
				// cumulative_digest 校验里验过，这里不再重复比对。
				// B2（hbs/8）：末帧信封里的 `text` 必须是**全文**——与拼装结果逐字相等，
				// 不等说明 Hub 把"增量语义"用错了地方（客户端据此判契约不成立）。
				if full := stream.Text(); reply != full {
					return fmt.Errorf("%w：末帧正文与拼装结果不符（%s）：信封 %d 字／拼装 %d 字",
						ErrProtocol, turnID, len([]rune(reply)), len([]rune(full)))
				}
				reply = stream.Text()
			}
			res.Turns = append(res.Turns, TurnResult{IntentID: pending, TurnID: turnID, Reply: reply, MS: turnMS(sentAt)})
			res.Reply, res.TurnID = reply, turnID
			// 本地账本按固定序写两条；两侧摘要同源（`turn.Digest`），供逐条比对。
			if err := o.journal.Record(turn.Record{
				TurnID: turnID, IntentID: pending,
				TextDigest: turn.Digest(sentTexts[next-1]), ReplyDigest: turn.Digest(reply),
			}); err != nil {
				return fmt.Errorf("本地回合账本写入失败：%w", err)
			}
			// D-151：按类回执模式——正文**整条流**算一类，末帧之后只发一条（不按帧出）。
			// D-145：旧单条路径保持不变，由 CompletionOutcome 驱动。
			if len(o.classes) > 0 {
				if err := emitCompletion(turnID, wire.ClassText, reply); err != nil {
					return err
				}
			} else if o.completionOutcome != "" {
				a := nodeexec.ActResult{
					TurnID:        turnID,
					ActionID:      wire.CompletionActionID(turnID),
					Outcome:       o.completionOutcome,
					EffectsDigest: nodeexec.EffectsDigest(reply),
					ApprovalRef:   "", // 完成回执不是受控动作，无审批
					Executor:      nodeexec.ExecutorNode,
					UserID:        res.DeviceID,
					Payload:       reply,
				}
				a.Sig = nodeexec.SignAct(o.priv, a)
				if err := sendTTS(wire.TypeActResult, wire.CompletionBody(
					a.TurnID, a.Outcome, a.EffectsDigest, a.Executor, a.UserID, a.Sig, a.Payload)); err != nil {
					return fmt.Errorf("%w：回报完成回执失败：%w", ErrStreamBroken, err)
				}
			}
			// C1（D-190）：本回合拿到结论才出队——中途断线的条目不 ack，
			// 它正是"已提交、没回执"的那条，要留给下一次续跑重放。
			ackTurn(pending)
			pending = ""
			if err := sendNext(); err != nil {
				return err
			}
			if exhausted() && containsStr(res.VisibleCaps, ttsSceneCap) {
				ttsDeadline = time.Now().Add(ttsGrace)
			}
		case wire.TypeResultIR:
			// 下沉路：核对摘要 → 本地合成 → 回报 executor=node。
			if err := handleResultIR(body, res, o.ttsDir); err != nil {
				return fmt.Errorf("%w：下沉路失败：%v", ErrProtocol, err)
			}
			// T15：回执带上帧的 `params_digest`（有 actions 才非空），让 Hub 能断言
			// "端侧执行的是同一组参数"，而不是只信自己发出去的那份。
			params := res.ParamsDigest
			if o.paramsOverride != "" {
				// 仅失败面演练：让 Hub 遇到"回报摘要 ≠ 下发摘要"。
				params = o.paramsOverride
			}
			if err := sendTTS(wire.TypeActResult, wire.ActResultBodyWithParams(
				res.TurnID, "played", "node", "", params)); err != nil {
				return fmt.Errorf("%w：回 act/result 失败：%w", ErrStreamBroken, err)
			}
			// D-151：语音这一产物类播完了。evidence 用音频摘要——正文摘要已在 text 回执里，
			// 这里要钉的是"放出来的确实是这一段音频"，重复带正文会让两条回执的证据分不开。
			if err := emitCompletion(res.TurnID, wire.ClassSpeech, res.TTSLastAudio); err != nil {
				return err
			}
			ttsDone = true
		case wire.TypeBlob:
			// 合成路：逐片核对与 ack；收齐后回报 executor=hub。
			complete, err := audio.handleBlob(body, res, o.ttsDir, o.dropAcks, sendTTS)
			if err != nil {
				// 写 ack 失败属链路断裂（内部已带 `ErrStreamBroken`），其余是分片/摘要不符。
				if errors.Is(err, ErrStreamBroken) {
					return err
				}
				return fmt.Errorf("%w：合成路失败：%v", ErrProtocol, err)
			}
			if complete {
				if err := sendTTS(wire.TypeActResult, wire.ActResultBody(
					audio.turnID, "played", "hub", res.TTSLastAudio)); err != nil {
					return fmt.Errorf("%w：回 act/result 失败：%w", ErrStreamBroken, err)
				}
				if err := emitCompletion(audio.turnID, wire.ClassSpeech, res.TTSLastAudio); err != nil {
					return err
				}
				ttsDone = true
			}
		case wire.TypeActCancel:
			// T16：取消只置标志，终态由定时器回 `interrupted`——取消是"让它停"，
			// 而不是"立刻宣告已经停了"；真正的停至少要等一次心跳周期。
			if err := handleCancel(body, res); err != nil {
				return err
			}
		case wire.TypeError:
			code, _ := body["code"].(string)
			if !o.continueAfterReject {
				// 对端回 error 帧：回合被拒是业务性结论，重连不会让它变通过（T3）。
				//
				// F-04：断连返错之前必须把它在**盘上**标成不自动重放。否则进程退出后，
				// 这条已判死的 intent 会在下次启动时被当作待发再发一遍，再被拒一次——
				// 「不自动重放」就只存在于单次进程的内存里。
				if o.source != nil {
					if rerr := o.source.NoAutoReplay(pending); rerr != nil {
						res.RejectMarkFailures++
					}
				}
				return fmt.Errorf("%w：%s：回合被拒（细节只在 hub 审计里）", ErrDispatchRejected, code)
			}
			// 演练路径（`continueAfterReject`）：**拒的是这一条，不是这条连接**。
			//
			// 这条分叉本身就是 `hbs/8` §6.3 处置口径的端侧对照：Hub 侧"只拒该条 + 连败计数"
			// 的前提是端侧真能接着发；端侧一发被拒就断连，Hub 的连败阈值在部署形态下无从触发，
			// 那条阈值就成了只存在于单测里的东西。
			//
			// 不写本地账本、不回完成回执：被拒的回合没有产物，记一条"回复"只会污染
			// 两侧摘要比对（与取消回合同一个理由，见上面的 `Canceled` 分支）。
			res.Turns = append(res.Turns, TurnResult{
				IntentID: pending, Rejected: true, RejectCode: code, MS: turnMS(sentAt),
			})
			res.Rejected++
			res.LastRejectCode = code
			// 出队：被拒是**终局结论**，留着它只会在下次续连时重发一个必然再被拒的 intent。
			ackTurn(pending)
			pending = ""
			streamActive = false
			if err := sendNext(); err != nil {
				return err
			}
			continue
		default:
			// T12（N6/A7）：**不认识一种帧不该打断整条连接**。协议要向前演进，端侧就必须
			// 容忍"多出来的帧"：记账 + 丢弃 + 继续等；只有连续超限才当协议破坏（防灌帧）。
			//
			// 以前这里 `return`：Hub 加一种消息（或 D-150 广播落到等结果的连接上）就等于
			// 让所有旧客户端断线，且断线后还会触发重连——把"演进"变成"故障"。
			if err := tolerateUnexpected(res, &unexpected, typ); err != nil {
				return err
			}
			continue
		}
	}
}

// tolerateUnexpected 记一次"不认识帧"并给出是否该终止（T12）。
//
// 抽成函数是为了让这条判定能被单测钉住：**前 `UnexpectedLimit` 次一律只记账**，
// 第 `UnexpectedLimit+1` 次才判协议破坏。判据写在这里，循环里不重复。
func tolerateUnexpected(res *Result, count *int, typ string) error {
	*count++
	if res != nil {
		res.UnexpectedFrames++
	}
	if *count > UnexpectedLimit {
		return fmt.Errorf("%w：连续 %d 帧不在期待集合内（最后一帧 %s）", ErrProtocol, *count, typ)
	}
	return nil
}

// turnMS 把"intent 写出 → result 读入"折成毫秒；发送时刻未记录（异常路径）记 0。
func turnMS(sentAt time.Time) float64 {
	if sentAt.IsZero() {
		return 0
	}
	return float64(time.Since(sentAt).Microseconds()) / 1000.0
}

// replyPong 把收到的 ping 换成 pong 发回：摘要原样带回，只改 `kind` 与 `server_time`。
// 唯一例外是 `capability_digest`（T17）：那是"端侧能力版本提示"，必须报**本端**的值，
// 照抄 Hub 的那份等于把"我在用哪个版本"换成"你记得我用哪个版本"，这个字段就永远
// 只能告诉 Hub 它自己知道的事。其余三个 root 仍原样回声：客户端凭空调值只会制造假漂移。
func shortID(id string) string {
	if len(id) >= 8 {
		return id[:8]
	}
	return id
}

func replyPong(conn net.Conn, seq *uint32, tag [4]byte, sealer framecodec.Sealer, body map[string]any) bool {
	return replyPongLocked(conn, seq, tag, sealer, body, "", nil, nil)
}

// replyPongLocked 与 `replyPong` 同义，但可共用一把写锁（T16：媒体终态由后台定时器发，
// pong 与它必须排在同一把锁上，否则 seq 会撞号）。
//
// `capsDigest` 非空时顶替载荷里的 `capability_digest`（T17）：这一项报本端版本，
// 不是回声；其余字段照旧原样带回。
//
// `res` 非 nil 时顺手把 ping 里的 `scene_digest` / `contract_root` / `epoch` 记下来
// （N12 的裁决 ①：心跳载荷是 `resume` 的合法输入）。这是**学**一个契约值，不是判活：
// 记下来只用于下一次续连的 `resume` 请求体，不参与本连接的判定。
func replyPongLocked(conn net.Conn, seq *uint32, tag [4]byte, sealer framecodec.Sealer,
	body map[string]any, capsDigest string, mu *sync.Mutex, res *Result) bool {
	p, err := wire.ParseHeartbeat(body)
	if err != nil {
		return false
	}
	if res != nil {
		if p.SceneDigest != "" {
			res.SceneDigest = p.SceneDigest
		}
		if p.Epoch != 0 {
			res.Epoch = p.Epoch
		}
		if p.ContractRoot != "" {
			res.HubContractRoot = p.ContractRoot
		}
	}
	if capsDigest != "" {
		p.CapabilityDigest = capsDigest
	}
	if mu != nil {
		mu.Lock()
		defer mu.Unlock()
	}
	p.Kind = heartbeat.KindPong
	p.ServerTime = time.Now().UnixMilli()
	*seq++
	p.SeqHint = uint64(*seq)
	raw, err := wire.EncodeHeartbeat(p, *seq, tag, sealer)
	if err != nil {
		return false
	}
	if err := writeFrame(conn, raw, WriteBudget); err != nil {
		return false
	}
	return true
}

// Rekey 是一次已完成的密钥代次切换（端侧自述，供门禁与 `Result` 回答"我切过几次"）。
type Rekey struct {
	KIDFrom uint32
	KIDTo   uint32
}

// newRekeyNonce 生成本次 rekey 的防重放随机串（base64url，与 `hello.nonce_c` 同形态）。
//
// 随机源失败时返回空串：调用方（`maybeRekey`）把它当"这次不发"，而不是用一个
// 可预测的 nonce 去签名——nonce 的作用就是防重放，退化成常量等于没有。
func newRekeyNonce() string {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		return ""
	}
	return base64.RawURLEncoding.EncodeToString(b)
}

// signedIntentBody 组一条回合 `intent` 的帧体（`hbs/8`：有用户钥就带自证）。
//
// 单独成函数是为了让"端侧到底发了什么"可被单测直接钉住——发送路径嵌在回合循环里，
// 只有把组装抽出来，"五键齐不齐、`turn_id` 用哪条公式、正文摘要是否覆盖原文"
// 才能在不启动整条连接的前提下断言。
//
// 三条保守规则：
//   - 没有用户 id 或私钥长度不对 → 不发自证（**不**用设备钥代签）；
//   - 摘要算不出来 → 同样退回旧形状：宁可"这条不声明用户"，也不发一条签错的；
//   - 签名失败 → 同上。
func signedIntentBody(o turnOpts, intentID, sessionID, text string) map[string]any {
	if o.userID == "" || len(o.userPriv) != ed25519.PrivateKeySize {
		return wire.IntentBody(intentID, sessionID, text)
	}
	dg, err := wire.IntentParamsDigest(text)
	if err != nil {
		return wire.IntentBody(intentID, sessionID, text)
	}
	turnID := wire.TurnIDForIntent(intentID)
	sig, err := identity.SignIntent(o.userPriv, identity.Core{
		IntentID: intentID, Method: wire.IntentMethodTurn,
		ParamsDigest: dg, UserID: o.userID, TurnID: turnID,
	})
	if err != nil {
		return wire.IntentBody(intentID, sessionID, text)
	}
	return wire.SignedIntentBody(intentID, sessionID, text, o.userID, turnID, dg,
		base64.StdEncoding.EncodeToString(sig))
}

// isChainedResult 判一条 `result` 是否是**补尾帧**（`hbs/8`）：意图号对不上本回合挂起的 `pending`。
//
// 抽成函数而不是写在分支里，是因为这条判据的失败后果很隐蔽：把上一回合的正文记成
// "我这条回复"，本地账本与 `res.Turns` 都会多一条，而 Hub 那边根本没有这个回合。
// 单独成函数才能被单测直接钉住（含"`pending` 为空时任何帧都不是本回合"这一态）。
func isChainedResult(body map[string]any, pending string) bool {
	id, _ := body["intent_id"].(string)
	return id != pending
}
