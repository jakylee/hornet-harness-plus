package hubsvc

// readloop.go 是 T8 的读帧解耦：读连接独立成一个协程，回合处理只从通道取帧。
//
// 为什么必须解耦：以前读帧在回合处理路径里同步调用（主循环的 `ReadSealed` 与
// `tts.recv` 各读一次），于是"回合处理多久，读侧就停多久"——模型调用、派发回执等待、
// 审批等待（最长 60s）、语音确认都在读路径上同步阻塞。后果有三个：
//   - pong 堆在内核缓冲里没人读，心跳把"我没读"记成"对端没回"（T2 只是打了补丁）；
//   - 等待窗口里的读点不验 `sid_tag`、不验 `seq` 单调、不回填 `lastSeq`（H3）——
//     窗口内读到的帧可以原样重放并被主循环再次接受；
//   - 同一帧被两个读点各读一半的可能永远存在，只要有人新增一个读点就多一处漏检。
//
// 现在的分工：**只有读协程碰 `conn.Read`**，`sid_tag`/`seq`/通道与 kind 的校验也只在这里做；
// 心跳回调（pong/ping）在读协程内就地处理（它们不排队，否则等回合处理完才回 pong，
// 心跳判定还是会被"回合多久"绑架）；其余帧进通道，由回合循环与 `recv` 各自取用。

import (
	"errors"
	"fmt"
	"os"
	"sync/atomic"
	"time"

	"github.com/jakylee/hornet-harness-plus/internal/basecopy/l1/audit"
	"github.com/jakylee/hornet-harness-plus/internal/basecopy/l2/wire"
)

// frameInCap 是帧通道的缓冲深度。
//
// 取 16 的理由：一个回合的正常并发帧是"几片 ack + 一条回执"，远小于此；
// 缓冲再大只是把"对端灌帧"多接几帧才反压，没有收益。心跳帧不进这个通道，
// 所以缓冲满不会拖慢 pong。
const frameInCap = 16

// frameIn 是读协程交给消费方的一帧业务消息。
//
// 只带消息名与正文：信封校验（`sid_tag`、`seq`、通道/kind）已经在读协程里做完，
// 消费方拿到的必然是"本会话、单调、分道正确"的帧。这不是"信任上游"，而是
// **把校验收口到唯一读点**——校验散在多处时，新加的读点必然漏检（H3 就是这么来的）。
type frameIn struct {
	typ  string
	body map[string]any
}

// errTurnIdle 表示回合循环在空闲窗口内没等到任何帧。
var errTurnIdle = errors.New("turn idle timeout")

// initFramePipe 起读协程（幂等）：`serveTurns` 与直接调用 `recv` 的单测都走这里。
func (l *turnLoop) initFramePipe() {
	l.readOnce.Do(func() {
		l.in = make(chan frameIn, frameInCap)
		l.done = make(chan struct{})
		// B1/B4：控制面业务消息的唤醒信号必须早于读协程建立，否则首帧 credit
		// 落地时 `signalControl` 会空转（额度照记，但等待方要等到超时才看得到）。
		l.initControlPlane()
		// H12：先给空闲窗口一个起点（"进入回合循环的时刻"）。不设基线的话，
		// 从握手到第一帧之间的时间不进窗口，一条静默连接可以无限期挂着。
		l.touchRead()
		go l.readFrames()
	})
}

// deliver 把一帧交给消费方；连接收尾后不再送（避免读协程卡在通道上永远不退出）。
//
// A2（2026-11-27）：**不再无超时阻塞**。原来通道满时读协程就地卡住，pong 也就读不到，
// `lastReadMs` 停更 → 45 s 后按 `heartbeat_timeout` 断开：真因是本地停摆，报因是心跳失联。
// 现在给消费方一个短窗口排空（默认 250 ms），超时则丢弃本帧并记账；连续丢满
// `pipeDropLimit` 帧才判连接坏（原因写 `pipe_full`，不再冒用心跳）。
//
// 丢弃只可能落在业务帧：控制帧（ping/pong/rekey）在读协程里就地处理、从不进这个通道。
func (l *turnLoop) deliver(fi frameIn) error {
	select {
	case l.in <- fi:
		return nil
	case <-l.done:
		return nil
	default:
	}
	t := time.NewTimer(l.deliverGraceFor())
	defer t.Stop()
	select {
	case l.in <- fi:
		return nil
	case <-l.done:
		return nil
	case <-t.C:
	}
	// B6①（D-199）：帧类分级——`intent` 与完成回执（`act/result`）**不许丢**。
	//
	// 这两类是"链上事实"的载体：intent 丢了，回合永远不被受理（端侧以为发出去了，
	// 等一个永不到来的 result）；completion 丢了，回合永远不结算（上游以为还在跑）。
	// 其余帧（`result` 分片、blob 段、再加一条 `result`）丢了只是"这一次看到的不全"，
	// 有 resume/重放兜底。所以宁可**明确断链**（对端走 resume），也不许"链上少一条事实"
	// 被一帧帧静默吞掉。
	if undroppablePipe(fi.typ) {
		l.a.event(audit.TypeSessionDegraded, l.sess.DeviceID(), l.sess.ID(), "", map[string]any{
			"reason": "pipe_full_undroppable", "type": fi.typ,
		})
		return fmt.Errorf("%w：%s 在 %s 内未排空", errPipeFullUndroppable, fi.typ, l.deliverGraceFor())
	}
	l.pipeDropped++
	l.a.event(audit.TypeSessionDegraded, l.sess.DeviceID(), l.sess.ID(), "", map[string]any{
		"reason": "pipe_full", "type": fi.typ, "dropped": l.pipeDropped,
	})
	if l.pipeDropped > pipeDropLimit {
		return fmt.Errorf("帧管道持续满：已丢弃 %d 帧（最后一帧 %s）", l.pipeDropped, fi.typ)
	}
	return nil
}

// errPipeFullUndroppable 标"管道在排空窗口内没腾出空位，而这帧不许丢"。
var errPipeFullUndroppable = errors.New("hubsvc: 帧管道满且该帧不可丢弃")

// undroppablePipe 判一帧是否属于"丢了就等于链上少一条事实"的帧类（B6①）。
//
// 只列两条，且**不**把 `result` 放进来：结果分片丢了有重放与 resume 兜底，
// 而 intent/completion 丢了没有对应事实能补——它们正是"这条链上有过这件事"本身。
func undroppablePipe(typ string) bool {
	return typ == wire.TypeIntent || typ == wire.TypeActResult
}

// deliverGraceDefault / pipeDropLimit 是 A2 的两个口径。
//
// 250 ms：小于心跳间隔（15 s）的两个数量级，一次排空不该拖到下一次 ping 之后；
// 16 帧：与 `frameInCap` 同值，含义是"整整一管都没被消费"，已经不是抖动而是停摆。
const (
	deliverGraceDefault = 250 * time.Millisecond
	pipeDropLimit       = 16
)

// deliverGraceFor 返回生效的排空窗口（测试可注入毫秒级，生产走默认）。
func (l *turnLoop) deliverGraceFor() time.Duration {
	if l.deliverGrace > 0 {
		return l.deliverGrace
	}
	return deliverGraceDefault
}

// finishRead 记录终止错误并关闭帧通道：消费方从"通道已关"得知读侧结束，
// 再取错误看原因。关闭只能由读协程做，因此不需要额外同步。
func (l *turnLoop) finishRead(err error) {
	l.readErrMu.Lock()
	if l.readErr == nil {
		l.readErr = err
	}
	l.readErrMu.Unlock()
	close(l.in)
}

// takeReadErr 取读侧的终止错误；没有则给一个"连接关闭"的占位。
func (l *turnLoop) takeReadErr() error {
	l.readErrMu.Lock()
	defer l.readErrMu.Unlock()
	if l.readErr != nil {
		return l.readErr
	}
	return os.ErrClosed
}

// readFrames 是唯一的读点：读帧 → 校验 → 心跳就地处理 → 其余交通道。
func (l *turnLoop) readFrames() {
	// §6.5：续连时水位从原会话的 `recvSeq` 接着算，不是从 0——否则"重放窗口"在
	// 续连后整段失效（旧帧号全都大于 0，一路放行）。
	lastSeq := l.recvFloor
	for {
		// §14.1.1：帧上的 `kid` 决定用哪一代密钥解；选择器只认当前代与上一代
		// （`turnLoop.pickSealer`），超出即协议违例——不拿当前代硬解。
		f, err := wire.ReadSealedKID(l.conn, l.pickSealer, func(k uint8) bool {
			return k == wire.KindApp || k == wire.KindControl
		})
		if err != nil {
			l.finishRead(err)
			return
		}
		// T2：读出一帧就证明连接在动，刷新"读进展"。
		// 位置必须在任何校验之前：校验失败也会断开，但读侧确实有进展。
		l.touchRead()
		if f.SidTag != l.tag {
			l.reject(CodeBadIntent, "帧 sid_tag 与会话不符")
			l.finishRead(errFrameRejected)
			return
		}
		if f.Seq <= lastSeq {
			l.reject(CodeBadIntent, fmt.Sprintf("seq 倒退：%d ≤ %d", f.Seq, lastSeq))
			l.finishRead(errFrameRejected)
			return
		}
		lastSeq = f.Seq
		if l.recvSeq != nil {
			l.recvSeq.Store(lastSeq)
		}

		typ, body, err := wire.MessageOf(f)
		if err != nil {
			l.reject(CodeBadIntent, "信封不可解")
			l.finishRead(errFrameRejected)
			return
		}

		// 通道与 kind 必须匹配：业务帧走 rpc（kind=0），心跳走 control（kind=1）。
		// 两者串通道即视为不合规帧（§14.2 的分道是硬约束，不是建议）。
		if f.Kind == wire.KindControl {
			if f.Chan != wire.ChanControl {
				l.reject(CodeBadIntent, fmt.Sprintf("通道 %d 不承载控制帧", f.Chan))
				l.finishRead(errFrameRejected)
				return
			}
			switch typ {
			case wire.TypePong:
				if !l.handlePong(body) {
					l.finishRead(errFrameRejected)
					return
				}
			case wire.TypePing:
				if !l.replyPing(body) {
					l.finishRead(errFrameRejected)
					return
				}
			case wire.TypeRekeyReq:
				// rekey 就地处理而不进帧通道：它是**连接级**操作，进通道会被回合串行
				// 拖到"当前回合结束之后"，而 §14.1.1 的切换点是"收到 accept 的下一帧"，
				// 拖一轮就多一批待双窗口覆盖的在途帧。
				if !l.handleRekeyReq(body) {
					l.finishRead(errFrameRejected)
					return
				}
			default:
				// B1/B4（hbs/8）：控制面上的**业务型**消息（`credit`、`turn/cancel`）。
				//
				// 就地处理而不进帧通道，是与心跳同一条理由的延伸：授信要在发送方等额度
				// 的当口到达，取消要在流式下发中途到达——进通道就得排在消费方腾出手之后，
				// 而消费方此刻正卡在等它们上面（deadlock）。
				// 与心跳的差别只有一处：这些消息**有消失后果**（额度少了、取消迟了），
				// 所以形状不合法一律按协议违例收尾，不做"宽容一次"。
				if wire.IsControlPlane(typ) {
					if !l.handleControlBusiness(typ, body) {
						l.finishRead(errFrameRejected)
						return
					}
					continue
				}
				l.reject(CodeBadIntent, "控制面未知消息："+typ)
				l.finishRead(errFrameRejected)
				return
			}
			continue
		}
		if f.Chan != wire.ChanRPC {
			l.reject(CodeBadIntent, fmt.Sprintf("通道 %d 不承载业务帧", f.Chan))
			l.finishRead(errFrameRejected)
			return
		}
		if typ == wire.TypePing || typ == wire.TypePong {
			l.reject(CodeBadIntent, "心跳必须走 control 通道")
			l.finishRead(errFrameRejected)
			return
		}
		if err := l.deliver(frameIn{typ: typ, body: body}); err != nil {
			// A2：管道持续满已丢弃到上限——这是"消费侧停摆"，不是心跳问题，
			// 用 `pipe_full` 明确收尾，别让 45 s 后的 `heartbeat_timeout` 顶罪。
			l.reject(CodeBadIntent, err.Error())
			l.finishRead(err)
			return
		}
	}
}

// errFrameRejected 表示读侧因协议不合规终止（审计已由 `reject` 落过）。
var errFrameRejected = errors.New("frame rejected")

// nextFrame 等下一帧：`d > 0` 时"距最近一次成功读帧超过 d"才返回 `os.ErrDeadlineExceeded`
// （满足 `net.Error`，调用方沿用 `isTimeout` 判定）；`d == 0` 表示"等到读侧结束或连接收尾"。
//
// H12 为什么不再用一次性定时器：`lastReadMs` 是读协程在**任何帧**（含 pong/ping/rekey）
// 成功读出后刷新的时间戳（T2），而 pong 就地处理、从不进 `l.in`。按"等一帧最多 d"
// 计时，等于把"心跳帧没进通道"记成"连接空闲"，健康会话 30s 必断（实测 30.02s）。
// 现在按时间戳判定：只要读侧还在读帧，窗口就一直在前进；真·无帧才到期。
// 轮询间隔取 250ms（对 d 只有一个上限：d 更小时按其一半取），单连接开销可忽略。
func (l *turnLoop) nextFrame(d time.Duration) (frameIn, error) {
	l.initFramePipe()
	if d <= 0 {
		select {
		case fi, ok := <-l.in:
			if !ok {
				return frameIn{}, l.takeReadErr()
			}
			return fi, nil
		case <-l.done:
			return frameIn{}, os.ErrClosed
		}
	}
	tick := 250 * time.Millisecond
	if d < tick*4 {
		tick = d / 4
	}
	if tick <= 0 {
		tick = time.Millisecond
	}
	t := time.NewTicker(tick)
	defer t.Stop()
	for {
		select {
		case fi, ok := <-l.in:
			if !ok {
				return frameIn{}, l.takeReadErr()
			}
			return fi, nil
		case <-t.C:
			if l.readIdleFor() >= d {
				return frameIn{}, os.ErrDeadlineExceeded
			}
		case <-l.done:
			return frameIn{}, os.ErrClosed
		}
	}
}

// readIdleFor 是"距最近一次成功读帧"的时长；`lastReadMs` 未初始化时按 0 起算。
func (l *turnLoop) readIdleFor() time.Duration {
	last := atomic.LoadInt64(&l.lastReadMs)
	if last == 0 {
		return 0
	}
	return time.Since(time.UnixMilli(last))
}

// closeReadPipe 在连接收尾时关掉 done，让读协程与消费方一起退出。
//
// 若读协程从未起过（纯单测直接调 `recv`），这里只准备通道并关 done：
// 之后的 `nextFrame` 会立刻返回 `os.ErrClosed`，不会挂住。
func (l *turnLoop) closeReadPipe() {
	l.readOnce.Do(func() {
		l.in = make(chan frameIn, frameInCap)
		l.done = make(chan struct{})
	})
	l.doneOnce.Do(func() { close(l.done) })
	// 读协程若已启动，它的 `ReadSealed` 由随后的 `conn.Close` 解开。
}
