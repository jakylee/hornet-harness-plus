package reservation

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func openAt(t *testing.T, dir string) *Ledger {
	t.Helper()
	l, err := Open(PathIn(dir))
	if err != nil {
		t.Fatalf("开库失败: %v", err)
	}
	t.Cleanup(func() { _ = l.Close() })
	return l
}

func TestReserveReuseMustMatch(t *testing.T) {
	l := openAt(t, t.TempDir())
	rec := Record{Key: key(0), RequestID: "req-a", Quota: 10}
	if _, created, err := l.Reserve(rec); err != nil || !created {
		t.Fatalf("首次预占应成功: %v", err)
	}
	// 同内容续跑：幂等返回原记录。
	if prev, _, err := l.Reserve(rec); err != nil || prev.RequestID != "req-a" {
		t.Fatalf("同内容应幂等复用: %v", err)
	}
	// 换了 request_id 还压同一个键 → 冲突，不能悄悄当成同一次调用。
	if _, _, err := l.Reserve(Record{Key: key(0), RequestID: "req-b", Quota: 10}); !errors.Is(err, ErrConflict) {
		t.Fatalf("request_id 不一致应冲突，实得 %v", err)
	}
	// 额度对不上同理。
	if _, _, err := l.Reserve(Record{Key: key(0), RequestID: "req-a", Quota: 99}); !errors.Is(err, ErrConflict) {
		t.Fatalf("额度不一致应冲突，实得 %v", err)
	}
}

func TestReconcileNeverRedispatches(t *testing.T) {
	dir := t.TempDir()
	l := openAt(t, dir)
	// 两笔「已预占、未结算」的残留：一笔有计量证据，一笔没有。
	if _, _, err := l.Reserve(Record{Key: key(0), RequestID: "r0", Quota: 10}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := l.Reserve(Record{Key: key(1), RequestID: "r1", Quota: 10}); err != nil {
		t.Fatal(err)
	}
	evidence := func(k Key) (float64, bool) {
		if k.CallIndex == 0 {
			return 7, true
		}
		return 0, false
	}
	settled, unknown, err := l.Reconcile(evidence)
	if err != nil {
		t.Fatalf("对账失败: %v", err)
	}
	if settled != 1 || unknown != 1 {
		t.Fatalf("应 1 结算 1 unknown，实得 %d/%d", settled, unknown)
	}
	if r, _ := l.Get(key(0)); r.State != Settled || r.Amount != 7 {
		t.Fatalf("有证据的应结算，实得 %+v", r)
	}
	if r, _ := l.Get(key(1)); r.State != Unknown {
		t.Fatalf("没证据的应转 unknown，实得 %+v", r)
	}
	// 再对账一次不产生新行：Reserved 已归零。
	rows := l.Rows()
	if _, _, err := l.Reconcile(evidence); err != nil {
		t.Fatal(err)
	}
	if l.Rows() != rows {
		t.Fatalf("重复对账不应写盘：%d → %d", rows, l.Rows())
	}
}

func TestMaxCallIndexSurvivesReopen(t *testing.T) {
	dir := t.TempDir()
	l := openAt(t, dir)
	for i := 0; i < 3; i++ {
		if _, _, err := l.Reserve(Record{Key: key(i), RequestID: "r", Quota: 10}); err != nil {
			t.Fatal(err)
		}
	}
	next := l.MaxCallIndex()[key(0).TurnID]
	if next != 3 {
		t.Fatalf("下一个 call_index 应为 3，实得 %d", next)
	}
	_ = l.Close()
	reopened := openAt(t, dir)
	if got := reopened.MaxCallIndex()[key(0).TurnID]; got != 3 {
		t.Fatalf("重开库后应恢复为 3，实得 %d", got)
	}
}

func TestSettleStorageFailureIsTyped(t *testing.T) {
	dir := t.TempDir()
	l := openAt(t, dir)
	if _, _, err := l.Reserve(Record{Key: key(0), RequestID: "r", Quota: 10}); err != nil {
		t.Fatal(err)
	}
	_ = l.Close()
	// 把账本路径挪到一个「父级是普通文件」的位置：MkdirAll 必失败，写盘走 ErrStorage 分支。
	blocker := filepath.Join(dir, "blocker")
	if err := os.WriteFile(blocker, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	l.path = filepath.Join(blocker, "sub", "reservations.ndjson")
	if _, err := l.Settle(key(0), 5, "t", "d"); !errors.Is(err, ErrStorage) {
		t.Fatalf("写盘失败应带 ErrStorage，实得 %v", err)
	}
	if _, err := l.Settle(key(0), 5, "t", "d"); errors.Is(err, ErrConflict) {
		t.Fatalf("写盘失败不应被当成状态冲突")
	}
}
