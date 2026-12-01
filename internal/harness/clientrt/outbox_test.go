package clientrt

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestAppendPersistsBodyAndEntry(t *testing.T) {
	q, err := Open(t.TempDir(), 4)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	it, err := q.Append("第一条")
	if err != nil {
		t.Fatalf("Append: %v", err)
	}
	if it.Seq != 1 || it.State != StatePending {
		t.Fatalf("条目形状不对: %+v", it)
	}
	body, err := q.Body(it.IntentID)
	if err != nil || body != "第一条" {
		t.Fatalf("正文 = %q, %v", body, err)
	}
	if got := q.Pending(); len(got) != 1 || got[0].IntentID != it.IntentID {
		t.Fatalf("Pending = %+v", got)
	}
}

// 阶段 2 出口条件：进程重启后队列可恢复、序号不复用。
func TestReopenRecoversQueueAndSeq(t *testing.T) {
	dir := t.TempDir()
	q, err := Open(dir, 4)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	first, err := q.Append("a")
	if err != nil {
		t.Fatalf("Append a: %v", err)
	}
	if _, err := q.Append("b"); err != nil {
		t.Fatalf("Append b: %v", err)
	}

	re, err := Open(dir, 4)
	if err != nil {
		t.Fatalf("重开: %v", err)
	}
	if re.RunID() != q.RunID() {
		t.Fatalf("run_id 变了：%s → %s", q.RunID(), re.RunID())
	}
	if len(re.Pending()) != 2 {
		t.Fatalf("恢复后 Pending = %d，期望 2", len(re.Pending()))
	}
	third, err := re.Append("c")
	if err != nil {
		t.Fatalf("重开后 Append: %v", err)
	}
	if third.Seq <= 2 {
		t.Fatalf("序号被复用：%d（首条 %d）", third.Seq, first.Seq)
	}
}

func TestQueueFullRejectsWithoutEvicting(t *testing.T) {
	q, err := Open(t.TempDir(), 2)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	if _, err := q.Append("a"); err != nil {
		t.Fatalf("Append a: %v", err)
	}
	if _, err := q.Append("b"); err != nil {
		t.Fatalf("Append b: %v", err)
	}
	if _, err := q.Append("c"); !errors.Is(err, ErrQueueFull) {
		t.Fatalf("满队列应返回 ErrQueueFull，实得 %v", err)
	}
	if got := q.Pending(); len(got) != 2 {
		t.Fatalf("满队列不得淘汰已排队项，Pending = %d", len(got))
	}
}

// 阶段 2 出口条件：Ack 决定「删不删本地记录」，删除失败必须保留并报错。
func TestAckRemovesAndMissingIntentErrors(t *testing.T) {
	dir := t.TempDir()
	q, err := Open(dir, 2)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	it, err := q.Append("要确认的")
	if err != nil {
		t.Fatalf("Append: %v", err)
	}
	if err := q.Ack(it.IntentID); err != nil {
		t.Fatalf("Ack: %v", err)
	}
	if _, err := q.Body(it.IntentID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("确认后正文应不存在，实得 %v", err)
	}
	if err := q.Ack(it.IntentID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("重复 Ack 应返回 ErrNotFound，实得 %v", err)
	}
	if got := q.Pending(); len(got) != 0 {
		t.Fatalf("确认后 Pending 应为空，实得 %d", len(got))
	}
}

func TestMarkNoAutoReplayPersists(t *testing.T) {
	dir := t.TempDir()
	q, err := Open(dir, 2)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	it, err := q.Append("被拒的")
	if err != nil {
		t.Fatalf("Append: %v", err)
	}
	if err := q.MarkNoAutoReplay(it.IntentID); err != nil {
		t.Fatalf("MarkNoAutoReplay: %v", err)
	}
	if got := q.Pending(); len(got) != 0 {
		t.Fatalf("标记后不应再出现在 Pending，实得 %d", len(got))
	}
	re, err := Open(dir, 2)
	if err != nil {
		t.Fatalf("重开: %v", err)
	}
	if got := re.Pending(); len(got) != 0 {
		t.Fatalf("标记未持久化：重开后 Pending = %d", len(got))
	}
	if re.Len() != 1 {
		t.Fatalf("不可重放项仍应计入积压，Len = %d", re.Len())
	}
}

// IC-05：条目在、正文不在 → 标 body_missing，绝不当作可重放。
func TestEntryWithoutBodyIsNotReplayable(t *testing.T) {
	dir := t.TempDir()
	q, err := Open(dir, 2)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	it, err := q.Append("正文会被删掉")
	if err != nil {
		t.Fatalf("Append: %v", err)
	}
	if err := os.Remove(filepath.Join(dir, DirBodies, filepath.Base(q.bodyPath(it.Seq)))); err != nil {
		t.Fatalf("删正文: %v", err)
	}
	re, err := Open(dir, 2)
	if err != nil {
		t.Fatalf("重开: %v", err)
	}
	if got := re.Pending(); len(got) != 0 {
		t.Fatalf("缺正文的条目不得可重放，实得 %d", len(got))
	}
	if _, err := re.Body(it.IntentID); err == nil {
		t.Fatal("缺正文时 Body 应报错")
	}
}

func TestIntentIDDerivesFromRunAndSeq(t *testing.T) {
	q, err := Open(t.TempDir(), 2)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	it, err := q.Append("x")
	if err != nil {
		t.Fatalf("Append: %v", err)
	}
	want := "i-" + q.RunID() + "-1"
	if it.IntentID != want {
		t.Fatalf("intent_id = %s，期望 %s", it.IntentID, want)
	}
}

// status 的只读口径：查询不得建目录（建了就等于「查一次改一次状态」）。
func TestPeekIsReadOnly(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "outbox")
	snap, err := Peek(dir)
	if err != nil {
		t.Fatalf("Peek: %v", err)
	}
	if snap.Pending != 0 || snap.RunID != "" {
		t.Fatalf("空目录快照应全零: %+v", snap)
	}
	if _, err := os.Stat(dir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("Peek 不应建目录: %v", err)
	}
}

func TestPeekCountsStates(t *testing.T) {
	dir := t.TempDir()
	q, err := Open(dir, 4)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	a, _ := q.Append("a")
	if _, err := q.Append("b"); err != nil {
		t.Fatalf("Append b: %v", err)
	}
	if err := q.MarkNoAutoReplay(a.IntentID); err != nil {
		t.Fatalf("MarkNoAutoReplay: %v", err)
	}
	snap, err := Peek(dir)
	if err != nil {
		t.Fatalf("Peek: %v", err)
	}
	if snap.RunID != q.RunID() || snap.Pending != 1 || snap.NoAutoReplay != 1 {
		t.Fatalf("快照不对: %+v", snap)
	}
}
