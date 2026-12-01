package nodeclient

// reconnect.go 是 P15.1 的断线重连：**重连 = 先试续连，续不上再重新认证 + 从续跑点接着跑**。
//
// 三条口径：
//
//  1. **重连先试 `resume`**（§6.5 第③段，N12）：上一次尝试留下了会话状态时，先发
//     `resume` 续上原会话（复用旧密钥与旧 `transcript`，`seq` 从上次发出处接着排）；
//     被拒（`error{resume_unknown|…}`）才关掉这条连接、重新建连走完整
//     `hello → challenge → auth → welcome → contract`。**不续连的会话不冒充续连。**
//  2. **已完成的回合不重发**：`Result.Turns` 的长度就是续跑点；重发只会拿到
//     `replay:<intent_id>`（Hub 侧幂等命中），正文不重放（正文不进链，§10.5）。
//  3. **不丢事件**：Hub 侧链上是单写事实，`intent_id` 24h 幂等保证"重发不重复落链"；
//     端侧本地账本（`turn.Journal`）记录已完成的摘要，供两侧比对。

import (
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"strings"
	"time"
)

// IntentID 是回合幂等键：`i-<设备号前 8 位>-<回合序号>`。
//
// 前缀取设备号而不是会话号：会话号每次重连都变，用它做键会让"重发"变成"新回合"。
func IntentID(deviceID, runID string, idx int) string {
	return fmt.Sprintf("i-%s-%s-%d", shortID(deviceID), runID, idx)
}

const DefaultReconnectDelay = 500 * time.Millisecond

// reconnectUnbounded 是源模式下的尝试上限：取一个大到不会在进程生命周期内耗尽的数。
//
// 不写成死循环（`for {}`）是为了保住"循环一定有个上界"这条可读性约定——真要退出时，
// 出口是 `ErrSourceStopped` 或不可重试错误，而不是靠数满次数。
const reconnectUnbounded = 1 << 30

// authenticateFn 是 `Run` 调用 `Authenticate` 的间接层。
//
// 存在的唯一理由是让"每次尝试拿到的是不是同一个 `runID`"可被单测断言（`F2`/`D-221`）：
// 这条判据此前只写在注释里（`reconnect.go` 第 2 条口径），而实现与注释相反——注释说
// "跨尝试稳定"，实现是每次 `Authenticate` 各生成一个。生产路径恒为 `Authenticate`，
// 测试替换后必须 `defer` 还原。
var authenticateFn = Authenticate

// Run 在 `Authenticate` 外套一层重连。`Reconnect=0` 时行为与 `Authenticate` 完全一致。
func Run(o Options) (*Result, error) {
	attempts := o.Reconnect + 1
	if attempts < 1 {
		attempts = 1
	}
	if o.ReconnectDelay <= 0 {
		o.ReconnectDelay = DefaultReconnectDelay
	}
	// F-04（§6.7 第 1 条）：源模式是"一次进程生命周期只调一次 `Run`"。
	// 断线不是终点而是常态（网络会抖、Server 会重启），所以这里不设固定尝试次数，
	// 由 `Stop`（优雅停止）、不可重试错误、以及队列本身决定何时收工。
	unbounded := o.Source != nil
	if unbounded {
		attempts = reconnectUnbounded
	}

	var agg *Result
	startAt := 0
	// prev 是上一次尝试留下的可续连状态（§6.5 第③段）：下一次尝试先试 `resume`。
	var prev *sessionState
	var lastErr error
	// C1（D-190）：待发队列在多次尝试之间**共享同一个实例**——断线后同号重发
	// （`intent_id` 由 `runID`+索引派生、跨尝试稳定），Hub 侧 24h 幂等吞掉重复。
	// 只有调用方显式关掉（`o.pending == nil`）才不登记。
	//
	// F-04：源模式下待发在磁盘上，内存队列要是也建一份，出队就有两个事实源。
	if o.pending == nil && o.Source == nil {
		o.pending = newPendingGate()
	}
	// F2（`D-221`）：代际在**循环之前**定一次，随 `a := o` 下传。
	//
	// 为什么必须在这里：`Authenticate` 按值收 `Options`，它在自己的副本上生成 `runID`
	// 只对那一次尝试有效；`Run` 外层从不回填，于是每轮 `a := o` 都是空号 → 每次尝试
	// 新代际 → `IntentID` 全变 → 重发被 Hub 当新回合重跑（`F2`）。把生成提到循环之前
	// 才是"一次运行一个代际"。`Authenticate` 里的同名判断保留为兜底（直连调用方仍可用）。
	if o.runID == "" {
		id, err := randomHex(4)
		if err != nil {
			return nil, err
		}
		o.runID = id
	}
	for i := 0; i < attempts; i++ {
		a := o
		a.startAt = startAt
		a.prev = prev
		r, err := authenticateFn(a)
		if r != nil {
			if agg == nil {
				agg = r
			} else {
				mergeInto(agg, r)
			}
			agg.Reconnects = i
			startAt = len(agg.Turns)
			if r.state != nil {
				prev = r.state
			}
		}
		if err == nil {
			return agg, nil
		}
		// F-04：按信号停下是**正常**收口（退出码 0），不是失败也不是重连理由。
		if errors.Is(err, ErrSourceStopped) {
			return agg, nil
		}
		lastErr = err
		if !retryable(err) {
			return agg, err
		}
		if i+1 < attempts {
			// F-04：退避策略可以由调用方接管（有界指数 + 抖动）；缺省仍是上游的固定间隔。
			if o.RetryDelay != nil {
				time.Sleep(o.RetryDelay(i))
			} else {
				time.Sleep(o.ReconnectDelay)
			}
		}
	}
	return agg, lastErr
}

// mergeInto 把一次尝试的结果并进累计结果：回合按序追加，统计量相加，标识取最新。
//
// 为什么要逐个字段补齐（T4）：漏一个字段就等于"重连把这段事实抹掉了"——
// 比如 `StreamFrames` 不累加，跨重连的流式回合看起来像"没有分片"；
// `Observed` 不追加，旁观到的回合会整段消失。统计量必须**单调不减**。
func mergeInto(dst, src *Result) {
	dst.Turns = append(dst.Turns, src.Turns...)
	dst.Frames = append(dst.Frames, src.Frames...)
	dst.Heartbeats += src.Heartbeats
	dst.TTSOffloads += src.TTSOffloads
	dst.TTSRenders += src.TTSRenders
	dst.StreamFrames += src.StreamFrames
	// `hbs/8` 补尾帧数：跨尝试累加——它记的是"这条会话一共补了几格"，
	// 按尝试覆盖会让"补过又断"的那几格在最终报告里消失。
	dst.ChainedFrames += src.ChainedFrames
	// C7/N17：丢帧数是"这段连接上少看了几帧"的事实，跨尝试单调累加——
	// 不累加就会让重连后的丢弃数被抹成 0，正是 T4 要防的那种"重连把事实抹掉"。
	dst.ChunkDrops += src.ChunkDrops
	// F-04：出队失败数是"盘上留着已完成条目"的事实，跨尝试单调累加。
	dst.AckFailures += src.AckFailures
	// F-04：标不上 no_auto_replay 的次数与迟到帧数同理，跨尝试单调累加。
	dst.RejectMarkFailures += src.RejectMarkFailures
	dst.StaleFrames += src.StaleFrames
	// `A11`（`D-212`）：幂等标记条数同样跨尝试累加——它是"有几次回合只剩标记、正文取不回"
	// 的事实，按尝试覆盖会让"先见过标记、后重连"的那些消失。
	dst.ReplayMarkers += src.ReplayMarkers
	dst.Observed = append(dst.Observed, src.Observed...)
	dst.ObservedFrames += src.ObservedFrames
	dst.BroadcastsIgnored += src.BroadcastsIgnored
	dst.Completions = append(dst.Completions, src.Completions...)
	dst.Tools += src.Tools
	dst.Denied += src.Denied
	// T16：媒体三态是"发出过多少条"的事实，跨尝试累加；`Media`/`mediaMu` 不并（在播状态
	// 属于具体那条连接，合并两份登记会让取消落到已经断掉的那条上）。
	dst.MediaStarted += src.MediaStarted
	dst.MediaCompleted += src.MediaCompleted
	dst.MediaInterrupted += src.MediaInterrupted
	dst.CancelsIgnored += src.CancelsIgnored
	// N11：T4 写这份合并时还没有下面两个统计量（`Rekeys` 是 D-169、`UnexpectedFrames`
	// 是 T12 加的），因此它们曾跨重连静默少报。补上，并用反射单测把"新增字段必须进这里"
	// 变成判据（`TestMergeInto_CoversAllResultFields`），免得下次再漏。
	dst.Rekeys = append(dst.Rekeys, src.Rekeys...)
	dst.UnexpectedFrames += src.UnexpectedFrames
	// 续连事实（§6.5 第③段）：`Resumed` 取"任一次尝试走过 resume 路径"，
	// 学到的心跳契约值与续连状态取最新一次尝试。
	if src.Resumed {
		dst.Resumed = true
	}
	if src.SceneDigest != "" {
		dst.SceneDigest = src.SceneDigest
	}
	if src.Epoch != 0 {
		dst.Epoch = src.Epoch
	}
	if src.HubContractRoot != "" {
		dst.HubContractRoot = src.HubContractRoot
	}
	// B4：`Canceled` 描述"最后一回合是怎么收口的"，与 `Resumed` 同口径——任一次尝试
	// 以取消收口就算发生过，但不覆盖已为真的值（取消不是"状态"，是"发生过"）。
	if src.Canceled {
		dst.Canceled = true
	}
	// 被拒回合数（演练路径 `ContinueAfterReject`）：与 `Canceled` 同类——"发生过"就累加，
	// 不覆盖。被拒的次数是跨尝试的事实，抹成 0 会让"只拒该条"这条判据在重连后消失。
	dst.Rejected += src.Rejected
	if src.LastRejectCode != "" {
		dst.LastRejectCode = src.LastRejectCode
	}
	if src.state != nil {
		dst.state = src.state
	}
	// T13：授予面取最新一次尝试（与 `VisibleCaps` 同口径：它描述的是"当前这条契约"，
	// 累加或拼接会得到一份任何时候都不成立的清单）。
	if len(src.Granted) > 0 {
		dst.Granted = append([]string(nil), src.Granted...)
	}
	// D-227/B10①：握手协商结果与 `resume/ok` 回带都描述"当前这条会话"，
	// 与 Granted 同口径取最新一次非空；跨尝试拼接会产生一份从未成立过的混合视图。
	if len(src.NegotiatedFeatures) > 0 {
		dst.NegotiatedFeatures = append([]string(nil), src.NegotiatedFeatures...)
	}
	if src.ResumeVia != "" {
		dst.ResumeVia = src.ResumeVia
	}
	if len(src.ResumeChainHead) > 0 {
		dst.ResumeChainHead = append([]byte(nil), src.ResumeChainHead...)
	}
	if src.TTSLastAudio != "" {
		dst.TTSLastAudio = src.TTSLastAudio
	}
	if src.ToolLastOutcome != "" {
		dst.ToolLastOutcome = src.ToolLastOutcome
	}
	// 能力自举的结论取最新一次尝试：报出去的清单以最后那条连接为准。
	// `CapsDigest` 非空即表示这次尝试确实做过自举，被丢弃项随之一起换——
	// 只换摘要不换丢弃项会留下"上一次的丢弃项配这一次的清单"这种自相矛盾的组合。
	if src.CapsSource != "" {
		dst.CapsSource = src.CapsSource
	}
	// 「最近一次」类事实同样取最新非空（N11 同批）：`ParamsDigest`/`FrameSlots`/`MediaRefs`
	// 描述的是最近一条下沉帧，`ReconcileHint` 是最近一次契约 ready 的承诺；不接就会留下
	// "上一次连接的帧参数配这一次的会话"这种跨代错配。
	if src.ParamsDigest != "" {
		dst.ParamsDigest = src.ParamsDigest
	}
	if len(src.FrameSlots) > 0 {
		dst.FrameSlots = append([]string(nil), src.FrameSlots...)
	}
	if len(src.MediaRefs) > 0 {
		dst.MediaRefs = append([]string(nil), src.MediaRefs...)
	}
	if src.ReconcileHint != "" {
		dst.ReconcileHint = src.ReconcileHint
	}
	if src.CapsDigest != "" {
		dst.CapsDigest = src.CapsDigest
		dst.CapsDropped = src.CapsDropped
	}
	if src.Caps != nil {
		dst.Caps = src.Caps
	}
	// Q-P19-6：链头取**位置更靠后**的那条。链单调，跨尝试合并只能取最远的一处——
	// 取"最新一次"会把"这次连上后一帧都没收到"的 genesis 覆盖掉已折过的链。
	if src.Chain.Seq > dst.Chain.Seq {
		dst.Chain = src.Chain
	}
	dst.SessionID = src.SessionID
	// F2（`D-221`）：代际是"这条运行"的标识，不是"这次尝试"的——非空才覆盖，
	// 免得某次尝试因故没带号把已确定的代际抹掉。
	if src.RunID != "" {
		dst.RunID = src.RunID
	}
	dst.ContractReady = src.ContractReady
	dst.Root = src.Root
	dst.VisibleCaps = src.VisibleCaps
	dst.Profile = src.Profile
	if src.Reply != "" {
		dst.Reply = src.Reply
	}
	if src.TurnID != "" {
		dst.TurnID = src.TurnID
	}
}

// retryable 判定"这次失败是否值得重连再试"（T3：分类由哨兵携带，不由文案决定）。
//
// 只认**传输层**失败：连接被关、读帧断裂、等待超时。
// 业务性失败（派发被拒/端侧拒执行）与协议性失败（帧或摘要不合规）一律不重试——
// 重试只会把失败放大：前者的续跑点会重发同 `turn_id`，Hub 幂等不重复落链，但模型
// 调用会再跑一遍（重复计费）；后者重连一百次也还是那帧不合规。
func retryable(err error) bool {
	if err == nil {
		return false
	}
	// 先排除"明确不该重试"的两类：即使底层碰巧是 net 错误也不能翻案。
	if errors.Is(err, ErrDispatchRejected) || errors.Is(err, ErrProtocol) {
		return false
	}
	if errors.Is(err, ErrStreamBroken) {
		return true
	}
	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, net.ErrClosed) {
		return true
	}
	var ne net.Error
	if errors.As(err, &ne) && ne.Timeout() {
		return true
	}
	return false
}

// WriteLog 把一次运行的结构化日志追加到一个文件：一行一条，字段固定。
//
// 记什么：会话号、设备号、回合号、本回合收到的帧类型序列。不记正文——
// 客户端日志会被随手贴到工单里，正文不该跟着走。
func (r *Result) WriteLog(path string) error {
	if path == "" || r == nil {
		return nil
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()
	if _, err := fmt.Fprintf(f, "session=%s device=%s root=%s reconnects=%d frames=%s\n",
		r.SessionID, r.DeviceID, r.Root, r.Reconnects, strings.Join(r.Frames, ",")); err != nil {
		return err
	}
	for _, t := range r.Turns {
		if _, err := fmt.Fprintf(f, "turn=%s intent=%s\n", t.TurnID, t.IntentID); err != nil {
			return err
		}
	}
	return nil
}
