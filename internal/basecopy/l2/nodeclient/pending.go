package nodeclient

// pending.go 是 C1（D-190）的第一期：把 §13.2 的**待发队列**接到真实发送路径上。
//
// 只做三件能被断言的事，不假装已经"补帧"：
//  1. **入队先于写帧**：`sendNext` 发 `intent` 之前先登记；队列满即拒**新** intent
//     （`§13.2`：满就拒、绝不淘汰已排队的旧条目），错误原样回到调用方提示用户；
//  2. **只在拿到结论后出队**：`pending` 落定（本回合收尾）才 `Ack`；
//     中途断线条目留着——"已提交但没回执"正是最需要记住的那条；
//  3. **给重放留接口**：`Pending()` 按 FIFO 给出未 ack 的条目，重放由 `Run` 的续跑点
//     （`startAt = len(agg.Turns)`，`intent_id` 由 `runID`+索引派生、跨尝试稳定）
//     保证同号重发，Hub 侧 `TurnLedger.Recall` 承担 24h 幂等。
//
// 容量取自 `outbox.DefaultCapacity`（定义处常量），本包不复制那个数字。

import (
	"fmt"
	"sync"

	"github.com/jakylee/hornet-harness-plus/internal/basecopy/l1/outbox"
)

// pendingGate 是一个会话视角的待发队列：outbox 记"哪条没回执"，texts 记"重放要发什么"。
//
// 为什么文本另存：`outbox.Entry` 只存 `payload_digest`（产物不进队列，§13.2），
// 重放要原文时无处可取；本进程内留一份内存映射即可，进程重启后由续跑点重取用户输入。
type pendingGate struct {
	mu    sync.Mutex
	ob    *outbox.Outbox
	texts map[string]string
}

// newPendingGate 构造待发队列；容量取定义处默认值（`outbox.DefaultCapacity`）。
func newPendingGate() *pendingGate {
	ob, err := outbox.New(outbox.DefaultCapacity)
	if err != nil {
		// 默认容量常量由定义处保证合法；真出错说明代码被改坏了，直接 panic 比静默降级诚实。
		panic("nodeclient: outbox 默认容量不可用：" + err.Error())
	}
	return &pendingGate{ob: ob, texts: map[string]string{}}
}

// Enqueue 在写 `intent` 之前登记。返回 `SESSION_OUTBOX_FULL` 时调用方必须把错误交回用户。
func (p *pendingGate) Enqueue(intentID, userID, text string, at int64) error {
	if p == nil {
		return nil
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if err := p.ob.Enqueue(outbox.Entry{
		IntentID: intentID, UserID: userID, Type: "intent", EnqueuedAt: at,
	}); err != nil {
		return fmt.Errorf("%w：%v", ErrOutboxRejected, err)
	}
	p.texts[intentID] = text
	return nil
}

// Ack 在拿到结论后出队；未知 id 视为已出队（幂等）。
func (p *pendingGate) Ack(intentID string) {
	if p == nil {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	_, _ = p.ob.Ack(intentID)
	delete(p.texts, intentID)
}

// Pending 按 FIFO 返回未 ack 的 (intent_id, 正文)；正文缺失时给空串（调用方按续跑点重取）。
func (p *pendingGate) Pending() []ReplayIntent {
	if p == nil {
		return nil
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	entries := p.ob.Pending()
	out := make([]ReplayIntent, 0, len(entries))
	for _, e := range entries {
		out = append(out, ReplayIntent{IntentID: e.IntentID, Text: p.texts[e.IntentID]})
	}
	return out
}

// Len 返回未 ack 条数（供门禁与运维视图断言）。
func (p *pendingGate) Len() int {
	if p == nil {
		return 0
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.ob.Len()
}

// ReplayIntent 是一条待重放的意图：`IntentID` 与 `Text`。
type ReplayIntent struct {
	IntentID string
	Text     string
}
