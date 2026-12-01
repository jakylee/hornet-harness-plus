package hubsvc

// bcastdrop.go 实现 B5②（D-199）的"广播队列满：丢帧不摘订阅，连续 N 个回合才摘"。
//
// 旧口径（D-150 起）只有一条：写不出去就 `Unsubscribe`。它把两类完全不同的事归成一类——
//   - **对端真的坏了**：连接已关、写超时（2s 写不进一帧）、写函数报错；
//   - **对端只是慢了**：本连接的数据队列此刻满（`errWriteQueueFull`），下一帧可能就进得去。
//
// 慢连接被摘掉的代价不对称：它此后一帧广播都收不到，直到自己重连；而它原本只错过这一段。
// 更糟的是摘除发生在**旁观者的连接上**，发起方看不到任何异常——"我的同伴突然看不到回复了"
// 没有任何可见事实。
//
// 新口径：队列满 → 丢弃该订阅者本回合余下帧 + 落 `broadcast_dropped`；**连续 3 个回合**都丢
// 才摘订阅（落 `broadcast_failed`，reason 写明"连续丢帧"）。3 取心跳 fail 阈值的同量级：
// 一次抖动（GC 停顿、调度延迟）不该赔上一个订阅；连续三个回合仍进不去，说明它已经长期跟不上。

import (
	"errors"
	"fmt"
)

// broadcastDropLimit 是 B5② 的阈值：连续多少个回合"有帧没投递"才摘订阅。
//
// 只在"队列满"这一类失败上计数；写超时/连接关闭属于真失败，一次即摘（见 broadcastTurn）。
const broadcastDropLimit = 3

// errBroadcastDropped 标"该订阅者本回合有帧因队列满被丢弃"。
//
// 与真失败分开，是因为调用方对两者的处置不同（丢帧只计数、真失败即摘订阅）。
// 用哨兵错误而不是字符串前缀：`streamfanout` 把错误原样放进 `map[string]error`，
// 只有 `errors.Is` 能在 watcher 里可靠分辨。
var errBroadcastDropped = errors.New("hubsvc: 广播帧因队列满被丢弃")

// bcastDropNote 是一帧广播的处置结果，供审计载荷使用。
type bcastDropNote struct {
	// Streak 是该订阅者"连续丢帧回合数"（含本回合）。
	Streak int
	// Limit 是摘订阅阈值（进载荷，便于事后不看代码就能判断"为什么它被摘了"）。
	Limit int
}

// noteBroadcastDrop 记一次"本回合对这一订阅者丢帧"，返回连续回合数。
func (a *Authenticator) noteBroadcastDrop(id string) bcastDropNote {
	a.bcastDropMu.Lock()
	defer a.bcastDropMu.Unlock()
	if a.bcastDrop == nil {
		a.bcastDrop = map[string]int{}
	}
	a.bcastDrop[id]++
	n := a.bcastDrop[id]
	if n > broadcastDropLimit {
		// 已越过阈值：摘订阅由调用方做，这里只把计数留在原地供审计复算。
		return bcastDropNote{Streak: n, Limit: broadcastDropLimit}
	}
	return bcastDropNote{Streak: n, Limit: broadcastDropLimit}
}

// clearBroadcastDrop 清一个订阅者的连续丢帧计数（该回合投递成功，或订阅已被摘除）。
//
// 必须清：否则"上个月丢过一次"会和"这三回合连续丢"混成一件事，慢过一次的连接会被永久标记。
func (a *Authenticator) clearBroadcastDrop(id string) {
	a.bcastDropMu.Lock()
	delete(a.bcastDrop, id)
	a.bcastDropMu.Unlock()
}

// broadcastDropErr 把底层写错误包成可分辨的两类：队列满 → `errBroadcastDropped`；
// 其余（连接关闭、写超时、封帧失败）原样返回，交给调用方按真失败摘订阅。
func broadcastDropErr(err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, errWriteQueueFull) {
		return fmt.Errorf("%w: %v", errBroadcastDropped, err)
	}
	return err
}
