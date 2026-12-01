package hubsvc

// writequeue.go 实现 C4（D-189）：**控制帧不排队在数据帧后面**。
//
// 问题（《权威方案》§14.2 的 X4）：契约写"`control` 通道不背压"，实现却是一条连接
// 一把 `writeMu` 加一条 FIFO——一次大 `result` 写（预算 10 s）+ 若干尚在排队的广播帧，
// 会把 `pong`/`ping` 排到它们后面。后果不是"慢"，而是**心跳超时把健康连接判死**：
// pong 是控制面保活帧，它迟到 45 s 就等于对端失联。
//
// 形状：一条连接一个写协程，两个队列——
//   - `ctrl`：心跳（ping/pong）、`error`、rekey 应答。**永不被数据帧挡住**；
//   - `data`：`result`/`ack`/广播帧。队列满即拒（背压落在数据面，控制面不受影响）。
//
// 顺序：同一连接上 seq 仍在 `writeMu` 里分配、写仍在同一协程里串行，
// 因此"seq 单调 + 帧不交错"两条既有保证不变；控制帧只是**插队**，不是并行写。
//
// 边界：插队只能保证"不等排队"，不能保证"不等正在写的那一帧"——那由每帧自己的
// 写预算兜（`WriteBudgetDefault` / `broadcastWriteBudget`）。

import (
	"errors"
	"sync"
	"sync/atomic"
	"time"
)

// 两个队列的容量。控制面容量小但保证有余量（心跳一次只需一格）；
// 数据面给到大帧不再排队即拒——丢数据帧是背压，丢控制帧是断连。
const (
	ctrlQueueCap = 32
	dataQueueCap = 32
	// ctrlQueueWait 是控制帧入队的最长等待（只为"队列被自己人写满"的极端情形兜底）。
	ctrlQueueWait = 2 * time.Second
)

// errWriteQueueFull 表示数据面队列满（调用方应当把它当成一次失败，而不是继续等）。
var errWriteQueueFull = errors.New("hubsvc: 写队列已满")

// errWriterStopped 表示写协程已停止（连接已收尾）。
var errWriterStopped = errors.New("hubsvc: 写协程已停止")

type writeReq struct {
	raw    []byte
	budget time.Duration
	done   chan error
}

// writeSched 是一条连接的写调度器。
//
// 真正的 socket 写仍交给注入的 `write`（即 `turnLoop.writeFrame`）——单帧置预算、
// 失败落断连事实、关连接这一套只在一处：调度器只管"谁先写"，不重写"怎么写"。
type writeSched struct {
	write func(raw []byte, budget time.Duration) error

	ctrl chan *writeReq
	data chan *writeReq
	stop chan struct{}

	once     sync.Once
	stopOnce sync.Once
	closed   atomic.Bool
}

func newWriteSched(write func(raw []byte, budget time.Duration) error) *writeSched {
	return &writeSched{
		write: write,
		ctrl:  make(chan *writeReq, ctrlQueueCap),
		data:  make(chan *writeReq, dataQueueCap),
		stop:  make(chan struct{}),
	}
}

// start 幂等启动写协程（第一次真正要写时才起，单测里构造的 turnLoop 不写就不占协程）。
func (s *writeSched) start() {
	s.once.Do(func() { go s.run() })
}

// run 是唯一真正写 socket 的协程：每次都先看控制队列，再等任一队列。
func (s *writeSched) run() {
	for {
		// 收尾判定放在每轮开头：`Close` 之后不再取新请求，只把还排着的逐个回错。
		// 放在 select 里会和"队列恰好也有货"随机对赌，测试与现场都会时过时不过。
		if s.closed.Load() {
			s.drain()
			return
		}
		select {
		case r := <-s.ctrl:
			s.do(r)
			continue
		default:
		}
		select {
		case r := <-s.ctrl:
			s.do(r)
		case r := <-s.data:
			s.do(r)
		case <-s.stop:
			s.drain()
			return
		}
	}
}

// do 把一帧交给注入的写函数并把结果交回等待者。
func (s *writeSched) do(r *writeReq) {
	r.done <- s.write(r.raw, r.budget)
}

// drain 收尾：把还排着的请求逐个回错，等待者不会永久阻塞。
func (s *writeSched) drain() {
	for {
		select {
		case r := <-s.ctrl:
			r.done <- errWriterStopped
		case r := <-s.data:
			r.done <- errWriterStopped
		default:
			return
		}
	}
}

// Close 停止写协程（连接收尾时调用）；重复调用安全。
func (s *writeSched) Close() {
	s.stopOnce.Do(func() {
		s.closed.Store(true)
		close(s.stop)
	})
}

// submit 入队并等结果。`ctrl=true` 走控制队列且愿意等（控制面不背压）；
// 数据面队列满立刻回 `errWriteQueueFull`，让调用方按失败处理，而不是把回合卡死。
func (s *writeSched) submit(raw []byte, budget time.Duration, ctrl bool) error {
	if s.closed.Load() {
		return errWriterStopped
	}
	s.start()
	r := &writeReq{raw: raw, budget: budget, done: make(chan error, 1)}
	if ctrl {
		timer := time.NewTimer(ctrlQueueWait)
		defer timer.Stop()
		select {
		case s.ctrl <- r:
		case <-s.stop:
			return errWriterStopped
		case <-timer.C:
			return errWriteQueueFull
		}
	} else {
		select {
		case s.data <- r:
		case <-s.stop:
			return errWriterStopped
		default:
			return errWriteQueueFull
		}
	}
	return <-r.done
}
