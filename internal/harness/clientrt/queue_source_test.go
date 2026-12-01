package clientrt

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"
)

// removeBody 删掉一条 intent 的正文文件、保留条目——这正是"强杀在正文与条目之间"
// 留下的形态，`Open` 必须把它认成 `body_missing` 而不是可重放。
func removeBody(dir string, it Intent) error {
	return os.Remove(filepath.Join(dir, "bodies", fmt.Sprintf("%020d.txt", it.Seq)))
}

// 源语义的四条判据（F-04）：取队首、正文成对、出队删盘、缺正文不发。
func TestQueueSourceNextFollowsQueueOrderAndBody(t *testing.T) {
	dir := t.TempDir()
	q, err := Open(dir, 8)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	a, err := q.Append("第一条")
	if err != nil {
		t.Fatalf("Append: %v", err)
	}
	b, err := q.Append("第二条")
	if err != nil {
		t.Fatalf("Append: %v", err)
	}
	src := NewQueueSource(q)

	it, ok := src.Next()
	if !ok || it.IntentID != a.IntentID || it.Text != "第一条" {
		t.Fatalf("队首应是 %s/第一条，实得 %+v ok=%v", a.IntentID, it, ok)
	}
	// 取而不确认：同一条应能被再取到（取源不等于出队，出队只发生在 Acked）。
	again, ok := src.Next()
	if !ok || again.IntentID != a.IntentID {
		t.Fatalf("未确认的条目应仍可取到，实得 %+v", again)
	}
	if err := src.Acked(a.IntentID); err != nil {
		t.Fatalf("Acked: %v", err)
	}
	it, ok = src.Next()
	if !ok || it.IntentID != b.IntentID || it.Text != "第二条" {
		t.Fatalf("确认后队首应推进到 %s，实得 %+v", b.IntentID, it)
	}
	if err := src.Acked(b.IntentID); err != nil {
		t.Fatalf("Acked: %v", err)
	}
	if _, ok := src.Next(); ok {
		t.Fatal("队列空时 Next 必须返回 ok=false（连接要继续回心跳，不能阻塞）")
	}
}

func TestQueueSourceSkipsBodyMissing(t *testing.T) {
	dir := t.TempDir()
	q, err := Open(dir, 4)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	it, err := q.Append("正文会被删掉")
	if err != nil {
		t.Fatalf("Append: %v", err)
	}
	// 删正文但留条目：Open 恢复时这正是 body_missing 的形态。
	if err := removeBody(dir, it); err != nil {
		t.Fatalf("removeBody: %v", err)
	}
	reopened, err := Open(dir, 4)
	if err != nil {
		t.Fatalf("重开: %v", err)
	}
	if _, ok := NewQueueSource(reopened).Next(); ok {
		t.Fatal("缺正文的条目不得被当成可发送（否则会把空正文发出去）")
	}
	snap, err := Peek(dir)
	if err != nil {
		t.Fatalf("Peek: %v", err)
	}
	if snap.BodyMissing != 1 {
		t.Fatalf("应记一条 body_missing，实得 %+v", snap)
	}
}

func TestRunNodeRejectsNilQueue(t *testing.T) {
	if _, err := RunNode(nil, RunOptions{}); err == nil {
		t.Fatal("缺队列必须报错，不能静默建一个空源")
	}
}

// 被拒的 intent：条目留着（证据），但不再出现在待发里——这正是"重连后不自动重放"。
func TestQueueSourceNoAutoReplayKeepsEntryOutOfPending(t *testing.T) {
	dir := t.TempDir()
	q, err := Open(dir, 4)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	it, err := q.Append("会被拒的那条")
	if err != nil {
		t.Fatalf("Append: %v", err)
	}
	src := NewQueueSource(q)
	if err := src.NoAutoReplay(it.IntentID); err != nil {
		t.Fatalf("NoAutoReplay: %v", err)
	}
	if _, ok := src.Next(); ok {
		t.Fatal("已标不自动重放的条目不得再被取出发送")
	}
	// 重开一次（模拟进程重启）：仍然不该被发出，但条目与正文都还在。
	reopened, err := Open(dir, 4)
	if err != nil {
		t.Fatalf("重开: %v", err)
	}
	if _, ok := NewQueueSource(reopened).Next(); ok {
		t.Fatal("重启后被拒条目不得自动重放")
	}
	if got, err := reopened.Body(it.IntentID); err != nil || got != "会被拒的那条" {
		t.Fatalf("被拒条目应保留正文作为证据，实得 %q err=%v", got, err)
	}
	snap, err := Peek(dir)
	if err != nil || snap.NoAutoReplay != 1 || snap.Pending != 0 {
		t.Fatalf("快照应记一条 no_auto_replay 且无待发，实得 %+v err=%v", snap, err)
	}
}
