package clientrt

// queue_source.go 把耐久 outbox 接成 `nodeclient.Source`（F-04，§6.7 第 1–5 条）。
//
// 这里是"盘上的队列"与"连接上的回合循环"之间唯一的接缝：
//   - 取一条：`Pending()` 的第一条 + 它的正文（正文独立落盘、与条目同事务写入）；
//   - 收一条：`Ack` 删盘，删不掉就把错误交回循环计入 `Result.AckFailures`；
//   - 代际：`RunID` 取自 `run.json`，跨进程重启不变，因此重发命中 Hub 幂等账本。
//
// 队列空时 `Next` 返回 false 而不是阻塞：连接要在这段时间里继续回心跳，
// 轮询节奏由回合循环的读截止（`sourcePoll`）决定，不在这一层自建定时器。

import (
	"time"

	"github.com/jakylee/hornet-harness-plus/internal/basecopy/l2/nodeclient"
)

// QueueSource 是 outbox 的 `nodeclient.Source` 实现。
type QueueSource struct {
	q *Queue
}

// NewQueueSource 把队列包成待发源。
func NewQueueSource(q *Queue) *QueueSource { return &QueueSource{q: q} }

// Next 取队首一条待发。
//
// 正文取不到（`body_missing`）时返回 false：`Open` 已经把它从 `Pending()` 里摘掉，
// 这里再兜一次是为了防"条目在、正文被外力删掉"的中间态被当成可发送。
func (s *QueueSource) Next() (nodeclient.Item, bool) {
	if s == nil || s.q == nil {
		return nodeclient.Item{}, false
	}
	pending := s.q.Pending()
	if len(pending) == 0 {
		return nodeclient.Item{}, false
	}
	it := pending[0]
	body, err := s.q.Body(it.IntentID)
	if err != nil || body == "" {
		return nodeclient.Item{}, false
	}
	return nodeclient.Item{IntentID: it.IntentID, Text: body}, true
}

// Acked 把已收口的 intent 从盘上删掉；失败原样交回（调用方保留重发并记账）。
func (s *QueueSource) Acked(intentID string) error {
	if s == nil || s.q == nil {
		return nil
	}
	return s.q.Ack(intentID)
}

// NoAutoReplay 把被拒的 intent 标成不自动重放：条目与正文都留着（这是"它被拒过"的证据），
// 只是 `Pending()` 不再返回它，下次启动不会拿一条必然再被拒的 intent 去打 Server。
func (s *QueueSource) NoAutoReplay(intentID string) error {
	if s == nil || s.q == nil {
		return nil
	}
	return s.q.MarkNoAutoReplay(intentID)
}

// RunOptions 是 `RunNode` 的参数。
type RunOptions struct {
	// Queue 是已经 `Open` 过的耐久队列。
	Queue *Queue
	// Client 是传输与身份配置；`Source`/`Stop`/`RunID`/`RetryDelay` 由 `RunNode` 填。
	Client nodeclient.Options
	// Backoff 是重连退避策略；nil 取默认（500ms 起、30s 封顶、带抖动）。
	Backoff *Backoff
}

// RunNode 是 F-04 的唯一入口：**一次进程生命周期只调一次 `nodeclient.Run`**。
//
// 它把三件事一次定死——待发来自哪个队列、代际取哪个 `run_id`、重连怎么退避——
// 让调用方没有机会写成"每条 intent 新建一次连接"。`stop` 关闭时循环以
// `ErrSourceStopped` 收口，`nodeclient.Run` 把它翻成正常返回（退出码 0）。
func RunNode(stop <-chan struct{}, o RunOptions) (*nodeclient.Result, error) {
	if o.Queue == nil {
		return nil, nodeclient.ErrProtocol
	}
	bo := o.Backoff
	if bo == nil {
		bo = NewBackoff()
	}
	c := o.Client
	c.Source = NewQueueSource(o.Queue)
	c.Stop = stop
	c.RunID = o.Queue.RunID()
	c.RetryDelay = func(int) time.Duration { return bo.Next() }
	return nodeclient.Run(c)
}
