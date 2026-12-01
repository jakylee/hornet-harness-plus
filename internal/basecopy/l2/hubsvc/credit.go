package hubsvc

// credit.go：控制面上的两类业务消息的 Hub 侧处理——`credit`（授信）与 `turn/cancel`（取消）。
//
// 为什么两者都在**读协程就地处理**（`readloop.go` 的 `KindControl` 分支）而不是进帧通道：
// 它们的生效时机都在"消费方正被阻塞"期间——授信要在发送方等额度时到达，取消要在流式
// 下发中途到达。进通道就得等消费方腾出手，而消费方此刻正在等它们。
//
// 状态全部用互斥量守护：读协程写（授信/取消），回合协程读（取额度/查取消），
// 两条协程之间不共享可变字段是这里的硬约束。

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jakylee/hornet-harness-plus/internal/basecopy/l1/audit"
	"github.com/jakylee/hornet-harness-plus/internal/basecopy/l2/wire"
)

// errTurnCanceled 表示"等额度期间收到取消"。
//
// 必须与"授信窗口耗尽"分开：前者是用户点了停，后者是对端不再授信。两类都让本帧发不出去，
// 但收口路径不同——取消要回 `result{canceled}`（正文是已发出的部分），窗口耗尽按
// `credit_exhausted` fail-closed。混成一个错误会让日志把"用户取消"记成"流控异常"。
var errTurnCanceled = errors.New("回合已被取消")

// initControlPlane 建立控制面业务消息的同步原语（幂等，由 `initFramePipe` 调用）。
func (l *turnLoop) initControlPlane() {
	if l.ctlSig == nil {
		// 容量 1：只做"有新状态了"的唤醒，不承载数值——数值在 `creditAvail` 里，
		// 唤醒信号丢了也只是让等待方多等一个 tick，不会漏记额度。
		l.ctlSig = make(chan struct{}, 1)
	}
}

// signalControl 唤醒可能正在等额度/等取消的回合协程（非阻塞）。
func (l *turnLoop) signalControl() {
	if l.ctlSig == nil {
		return
	}
	select {
	case l.ctlSig <- struct{}{}:
	default:
	}
}

// handleControlBusiness 处理一条控制面业务消息；返回 false 表示连接应当结束。
//
// 形状不合法一律按协议违例收尾（`PROTO_BAD_REQUEST`）：这两条消息都改发送行为，
// 一条算错的授信会让发送方在下一次流里发空帧或卡死，不值得"宽容一次再看"。
func (l *turnLoop) handleControlBusiness(typ string, body map[string]any) bool {
	switch typ {
	case wire.TypeCredit:
		grant, window, err := wire.ParseCredit(body)
		if err != nil {
			l.reject(CodeBadIntent, "credit 形状不合法："+err.Error())
			return false
		}
		// B11①：可选档只认布尔；非布尔按坏授信同一档收尾（D-227）。
		finalOnly, err := wire.FinalOnlyOf(body)
		if err != nil {
			l.reject(CodeBadIntent, "credit 形状不合法："+err.Error())
			return false
		}
		if err := l.grantCredit(grant, window); err != nil {
			l.reject(CodeBadIntent, err.Error())
			return false
		}
		l.setCreditFinalOnly(finalOnly)
		return true
	case wire.TypeTurnCancel:
		intentID, turnID, err := wire.ParseTurnCancel(body)
		if err != nil {
			l.reject(CodeBadIntent, "turn/cancel 形状不合法："+err.Error())
			return false
		}
		l.requestCancel(intentID, turnID)
		return true
	}
	// `IsControlPlane` 与这里的 switch 必须同步扩：走到这里说明闭集放行了一个没人处理的名字。
	l.reject(CodeBadIntent, "控制面业务消息无处理分支："+typ)
	return false
}

// grantCredit 记一笔授信：第一帧同时把"授信面已启用"打开。
//
// 为什么要有这个开关：授信是**接收方主动**开启的（§14.2「接收方按 `perf.max_fanout` 批量授予」）。
// 没收到过授信的连接（旧客户端、单测里的裸连接）按旧语义"写完即发"，
// 否则一次未协商的连接会在第一片流上无限等待，把兼容性缺陷伪装成卡死。
//
// A5（H22）：两条判据必须同时在场，缺一条窗口就只是个装饰。
//  1. `creditAvail` **必须裁到 `window`**：`grant` 是"这一次允许多少帧"，`window` 是
//     "最多能同时欠多少帧"。只加不裁的话 `window` 参与零判定、退化成只增计数器，
//     一次 `grant:1e6` 就把背压永久关掉，而审计里 `window` 仍显示 8——账面与实际分叉。
//  2. **同一连接 `window` 必须恒定**：窗口总量是协商值，中途变更意味着两端对"能欠多少"
//     的认知从此分叉，而 `credit` 没有"改窗口"的协议位。按坏授信同一档处理
//     （`PROTO_BAD_REQUEST` 收尾）：hbs/8 已定"坏授信即违例、不做宽容一次"，
//     这里宽容一次就正好制造那条被否决的认知分叉。
func (l *turnLoop) grantCredit(grant, window int) error {
	l.ctlMu.Lock()
	if l.creditOn && l.creditWin != window {
		prev := l.creditWin
		l.ctlMu.Unlock()
		return fmt.Errorf("credit.window 在同一连接上变更（%d → %d）：窗口总量是协商值，不允许中途改", prev, window)
	}
	l.creditOn = true
	l.creditWin = window
	l.creditAvail += grant
	if l.creditAvail > l.creditWin {
		l.creditAvail = l.creditWin
	}
	l.ctlMu.Unlock()
	l.signalControl()
	return nil
}

// setCreditFinalOnly / takeCreditFinalOnly 是 B11① 的单回合档位。
//
// `final_only` 由端侧在 `credit` 帧上声明，作用范围是**下一条回合**：写它时不立即生效，
// 回合开始时 take 一次并清零，避免一条授信被后续回合无限复用（"本回合只发末帧"）。
// 与额度同居 ctlMu，防止读协程写档位与回合循环取档位撕裂。
func (l *turnLoop) setCreditFinalOnly(v bool) {
	l.ctlMu.Lock()
	l.finalOnly = v
	l.ctlMu.Unlock()
}

func (l *turnLoop) takeCreditFinalOnly() bool {
	l.ctlMu.Lock()
	defer l.ctlMu.Unlock()
	v := l.finalOnly
	l.finalOnly = false
	return v
}

// creditStatus 供审计/日志取当前额度（不加锁读会让排查看到撕裂值）。
func (l *turnLoop) creditStatus() (on bool, avail, win int) {
	l.ctlMu.Lock()
	defer l.ctlMu.Unlock()
	return l.creditOn, l.creditAvail, l.creditWin
}

// takeCredit 在发一帧流式数据之前消耗一格额度；授信面未启用时立即返回 nil。
//
// 额度耗尽时**等**（§14.2「窗口耗尽即等」），不是丢帧、也不是算超时失败：
// 丢帧会把"我还活着但你太慢"变成"数据缺片"，而缺片在客户端是拼装错误。
//
// 等待必须有界，且**必须认取消**（A6/H23）：这里等的是回合消费方，用户点了停之后
// 若还等到窗口期满，表现就是"取消按钮按了没反应"——而 `turn/cancel` 就在同一个
// 读协程里登记，等额度时本可以不看它却是白等。
// 取消与期限同时到达时按**取消**收口（先查取消再报窗口耗尽）：取消是用户意图，
// 期限只是兜底；顺序反了会把"用户取消"记成"对端不授信"，把归因指向错误的一端。
//
// 上界取 `creditWaitTimeout` 而不是空闲窗口（A10/H29）：两者同源默认但语义不同，
// 共用一个取值会让"调空闲窗口"顺手改掉"等授信多久"，而这种连带在事故复盘里最难看出来。
func (l *turnLoop) takeCredit(intentID, turnID string) error {
	for {
		if l.canceled(intentID, turnID) {
			return errTurnCanceled
		}
		l.ctlMu.Lock()
		if !l.creditOn {
			l.ctlMu.Unlock()
			return nil
		}
		if l.creditAvail > 0 {
			l.creditAvail--
			l.ctlMu.Unlock()
			return nil
		}
		l.ctlMu.Unlock()

		wait := l.creditWaitTimeout()
		t := time.NewTimer(wait)
		select {
		case <-l.ctlSig:
			t.Stop()
		case <-l.done:
			t.Stop()
			return fmt.Errorf("连接已收尾，授信等待中止")
		case <-t.C:
			if l.canceled(intentID, turnID) {
				return errTurnCanceled
			}
			l.a.event(audit.TypeSessionDegraded, l.sess.DeviceID(), l.sess.ID(), "", map[string]any{
				"reason": "credit_exhausted", "window": l.creditWinOrZero(), "wait_ms": wait.Milliseconds(),
			})
			return fmt.Errorf("授信窗口耗尽：%s 内未收到新的 credit", wait)
		}
	}
}

// creditWinOrZero 取窗口总量（无锁读会撕裂，这里走同一把锁）。
func (l *turnLoop) creditWinOrZero() int {
	l.ctlMu.Lock()
	defer l.ctlMu.Unlock()
	return l.creditWin
}

// requestCancel 记下"这批回合要停"。读协程调用，回合协程只读。
//
// 记 intent_id 与 turn_id 两个键：`turn/cancel` 可能在"只落了 intent"的阶段到达
// （此时还没有 turn_id），也可能在流式下发中途到达（此时 intent_id 与 turn_id 都在手里）。
func (l *turnLoop) requestCancel(intentID, turnID string) {
	l.ctlMu.Lock()
	l.cancelIntent = intentID
	l.cancelTurn = turnID
	stop := l.turnCancel
	l.ctlMu.Unlock()
	// B7①：在途回合的 ctx 当场取消——让它不必等提供方自己返回。
	// 锁外调用：取消函数会同步唤醒等待者，持锁调用等于把回合协程锁在门上。
	if stop != nil {
		stop()
	}
	l.signalControl()
}

// setTurnCancel 登记/清除在途回合的取消函数（B7①）。nil 表示"此刻没有在途回合"。
func (l *turnLoop) setTurnCancel(fn context.CancelFunc) {
	l.ctlMu.Lock()
	l.turnCancel = fn
	l.ctlMu.Unlock()
}

// canceled 判当前回合是否已被取消。任一键命中即算——两个键都来自同一条取消消息的
// 两个视角，不是两条独立判定。
func (l *turnLoop) canceled(intentID, turnID string) bool {
	l.ctlMu.Lock()
	defer l.ctlMu.Unlock()
	if l.cancelTurn != "" && turnID != "" && l.cancelTurn == turnID {
		return true
	}
	if l.cancelIntent != "" && intentID != "" && l.cancelIntent == intentID {
		return true
	}
	return false
}

// clearCancel 清掉取消标记：回合结算后必须清，否则下一回合会被上一次的取消误伤。
func (l *turnLoop) clearCancel() {
	l.ctlMu.Lock()
	l.cancelIntent, l.cancelTurn = "", ""
	l.ctlMu.Unlock()
}
