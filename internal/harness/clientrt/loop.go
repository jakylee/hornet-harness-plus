package clientrt

import (
	"context"
	"errors"
	"time"
)

// Turn 是「把一条 intent 发出去并拿到回复」的能力，由接线层提供。
//
// 为什么把它做成参数而不是在这里直连协议：队列语义（落盘、序号、确认、拒绝）与
// 传输语义（握手、重连、加密）是两件事，混在一起就没法只测其中一件。
type Turn func(ctx context.Context, it Intent) (reply string, err error)

// LoopDeps 是循环的依赖。
type LoopDeps struct {
	Queue   *Queue
	Turn    Turn
	Backoff *Backoff
	// OnResult 在一条 intent 拿到回复后回调（用于打印与观测），可为空。
	OnResult func(it Intent, reply string)
	// OnAckError 在「回复拿到了但本地记录删不掉」时回调；可为空。
	OnAckError func(it Intent, err error)
	// Idle 是队列空时的轮询间隔，缺省 200ms。
	Idle time.Duration
}

// Run 是队列驱动的常驻回合循环。
//
// 返回值只有三种：ctx 结束、遇到 Fatal、或队列本身出错。传输错误按有界退避重试同一 intent
// （重复投递由 Server 幂等账本收口），回合被拒不重放但继续下一条。
func Run(ctx context.Context, d LoopDeps) error {
	if d.Queue == nil {
		return Fatal(errors.New("clientrt: 缺少队列"))
	}
	if d.Turn == nil {
		return Fatal(errors.New("clientrt: 缺少 Turn 实现"))
	}
	bo := d.Backoff
	if bo == nil {
		bo = NewBackoff()
	}
	idle := d.Idle
	if idle <= 0 {
		idle = 200 * time.Millisecond
	}

	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		pending := d.Queue.Pending()
		if len(pending) == 0 {
			if err := Sleep(ctx, idle); err != nil {
				return err
			}
			continue
		}
		it := pending[0]
		reply, err := d.Turn(ctx, it)
		if err != nil {
			if ctxErr := ctx.Err(); ctxErr != nil {
				return ctxErr
			}
			switch KindOf(err) {
			case KindTransport:
				if serr := Sleep(ctx, bo.Next()); serr != nil {
					return serr
				}
				continue
			case KindRejected:
				// 拒绝不重放：标状态、继续下一条。标状态失败也要继续——否则一条坏记录
				// 会让整个队列卡死，而它的正确处置只是「下次别再发」。
				_ = d.Queue.MarkNoAutoReplay(it.IntentID)
				bo.Reset()
				continue
			default:
				return err
			}
		}
		bo.Reset()
		if d.OnResult != nil {
			d.OnResult(it, reply)
		}
		if err := d.Queue.Ack(it.IntentID); err != nil {
			// 记录删不掉就保留并告警：重发同一条由 Server 幂等账本收口，比丢回合安全。
			if d.OnAckError != nil {
				d.OnAckError(it, err)
			}
			if serr := Sleep(ctx, bo.Next()); serr != nil {
				return serr
			}
			continue
		}
	}
}
