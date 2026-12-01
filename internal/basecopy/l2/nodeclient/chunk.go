package nodeclient

// chunk.go 是 C2（D-191）的增量出口：把每一帧 `result` 分片在**到达当时**交给调用方，
// 而不是只在回合落定时给一段全文。
//
// 边界（诚实口径）：
//   - C7/N17：回调**不再**跑在读循环的 goroutine 上，而是经 `chunkPump` 的有界队列 +
//     单 worker 执行（见 `chunkPump` 的三条不变式）。旧口径（"同步调用、回调阻塞多久
//     心跳就延迟多久"）正是 N17 指出的"把 N9 搬走的阻塞搬回来"，已作废。
//   - `Text` 是"序号 0..idx 的连续前缀"，缺帧时为空串（由 `streamfanout.Assembler.Prefix`
//     判定）——不用拼接器里已有的非连续片段冒充累计正文。
//   - 广播帧（`broadcast=true`）只在 `Options.Observe` 为真时才走出口，`Origin` 填发起会话号；
//     自有回合 `Origin` 为空。

import "time"

// Chunk 是一帧分片在端侧的增量载荷。
type Chunk struct {
	TurnID string `json:"turn_id"`
	Origin string `json:"origin,omitempty"`
	Index  int    `json:"chunk_index"`
	Total  int    `json:"chunk_total"`
	Delta  string `json:"text_delta"`
	Text   string `json:"text"`
	Final  bool   `json:"final"`
}

// chunkSink 让"没设回调"与"设了回调"走同一条代码路径，调用点不写 nil 判断。
//
// C7/N17：这里**不再**是读循环里同步调用的唯一路径。生产路径走 `chunkPump`
// （有界队列 + 独立 worker），`chunkSink` 只留给单测与不需要解耦的调用点。
type chunkSink struct{ fn func(Chunk) }

func (s chunkSink) emit(c Chunk) {
	if s.fn != nil {
		s.fn(c)
	}
}

// chunkQueueCap 是增量队列容量（按帧计）。
//
// 64 的理由：一帧最多承载一个分片，正常回合的分片数是"个位数到几十"；64 足以吸收
// 一次 UI 卡顿（几十毫秒级的绘制）而不丢帧，又不至于把一个卡死的消费方变成一个
// 无限内存黑洞。它**不是**契约量，属实现参数，可随实测调整。
const chunkQueueCap = 64

// chunkDrainBudget 是回合收尾时等队列排空的上界。
//
// 末帧带全文，是调用方最需要的那一帧；留 2s 是为了让"慢一点但没卡死"的消费方拿到它。
// 超过预算仍未排空的帧按丢弃计（进 `Result.ChunkDrops`），不做无限等待——
// 那是把"端侧回调慢"升级成"整回合不返回"。
const chunkDrainBudget = 2 * time.Second

// chunkPump 是 C7/N17 的"增量出口出读循环"：读循环只入队，worker 串行回调。
//
// 它解决的是 N17（C2 把 N9 刚搬走的阻塞搬回来）：`onChunk` 若同步跑在读循环里，
// 回调慢多久，pong 与后续帧就等多久——心跳失联、回合被误判超时都由这里起。
//
// 三条不变式：
//  1. **顺序不变**：单 worker 串行执行，帧序与到达序一致（回调方不得依赖并发）。
//  2. **丢帧显式**：队列满时丢**最旧**的未消费帧并计数（末帧带全文，丢旧帧不害完整正文）；
//     收尾超预算未排空的也计数。绝不静默丢。
//  3. **入队方不阻塞**：`submit` 永不等待回调，只做一次非阻塞收发。
//
// 并发约束：`submit` 只在读循环那条 goroutine 上调用，`stop` 在读循环退出后、
// 同一个 goroutine 上调用——因此"关队列"与"入队"不会并发（不能在有并发写时 close）。
type chunkPump struct {
	on      func(Chunk)
	ch      chan Chunk
	exit    chan struct{}
	dropped int
}

// newChunkPump 起 worker；`on` 为 nil 时返回 nil（调用点零成本，`submit`/`stop` 都是空操作）。
func newChunkPump(on func(Chunk)) *chunkPump {
	if on == nil {
		return nil
	}
	p := &chunkPump{on: on, ch: make(chan Chunk, chunkQueueCap), exit: make(chan struct{})}
	go func() {
		defer close(p.exit)
		for c := range p.ch {
			p.on(c)
		}
	}()
	return p
}

// submit 入队一帧；队列满即丢最旧的一帧（丢弃数 +1），再放入本帧。
func (p *chunkPump) submit(c Chunk) {
	if p == nil {
		return
	}
	select {
	case p.ch <- c:
		return
	default:
	}
	// 满了：腾出最旧的一帧，再放本帧。两次非阻塞收发之间 worker 可能又取走一帧，
	// 所以第二次发送仍可能失败——那时只能把本帧记成丢弃，不能阻塞。
	select {
	case <-p.ch:
		p.dropped++
	default:
	}
	select {
	case p.ch <- c:
	default:
		p.dropped++
	}
}

// stop 关队列并等 worker 排空（上界 `chunkDrainBudget`）；返回累计丢弃数。
//
// 超预算时把仍在队列里的帧计入丢弃：它们确实没进回调，账要平。
// worker 若正卡在用户回调里，`exit` 不会在本函数返回前关闭——本函数只是不再等它，
// 不会因此阻塞回合收尾（回调自身的 goroutine 会随其返回自然退出）。
func (p *chunkPump) stop() int {
	if p == nil {
		return 0
	}
	close(p.ch)
	select {
	case <-p.exit:
	case <-time.After(chunkDrainBudget):
		for {
			select {
			case <-p.ch:
				p.dropped++
			default:
				return p.dropped
			}
		}
	}
	return p.dropped
}
