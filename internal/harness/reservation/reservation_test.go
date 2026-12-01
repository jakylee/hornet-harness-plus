package reservation

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func key(call int) Key {
	return Key{IntentID: "i-1", TurnID: "t-1", Provider: "llm.m1", CallIndex: call}
}

func record(call int) Record {
	return Record{Key: key(call), RequestID: "req", ApprovalRef: "apr1.x.y", Quota: 10}
}

func TestStateMachineTransitions(t *testing.T) {
	l := NewMemory()
	if _, _, err := l.Reserve(record(0)); err != nil {
		t.Fatalf("首次预占失败: %v", err)
	}
	// 幂等：重复预占返回原记录，不报错、不改状态。
	prev, created, err := l.Reserve(record(0))
	if err != nil || created || prev.State != Reserved {
		t.Fatalf("重复预占应幂等: %v %v %+v", err, created, prev)
	}
	if _, err := l.Settle(key(0), 12, "t-1", "sha256:x"); err != nil {
		t.Fatalf("结算失败: %v", err)
	}
	// 重复结算幂等。
	if _, err := l.Settle(key(0), 12, "t-1", "sha256:x"); err != nil {
		t.Fatalf("重复结算应幂等: %v", err)
	}
	if _, err := l.Refund(key(0), "late"); !errors.Is(err, ErrConflict) {
		t.Fatalf("已结算不得退款，实得 %v", err)
	}
	if _, _, err := l.Reserve(record(0)); !errors.Is(err, ErrConflict) {
		t.Fatalf("终结态不得重新预占，实得 %v", err)
	}
	got, _ := l.Get(key(0))
	if got.State != Settled || got.Amount != 12 || got.MeterDigest != "sha256:x" {
		t.Fatalf("结算记录不符: %+v", got)
	}
}

func TestRefundAndUnknown(t *testing.T) {
	l := NewMemory()
	if _, _, err := l.Reserve(record(1)); err != nil {
		t.Fatalf("预占失败: %v", err)
	}
	if _, err := l.Refund(key(1), "provider_5xx"); err != nil {
		t.Fatalf("退款失败: %v", err)
	}
	if _, err := l.Settle(key(1), 1, "t-1", "d"); !errors.Is(err, ErrConflict) {
		t.Fatalf("已退款不得结算，实得 %v", err)
	}
	if _, _, err := l.Reserve(record(2)); err != nil {
		t.Fatalf("预占失败: %v", err)
	}
	if _, err := l.MarkUnknown(key(2), "provider_timeout"); err != nil {
		t.Fatalf("转 unknown 失败: %v", err)
	}
	if _, err := l.Refund(key(2), "auto"); !errors.Is(err, ErrConflict) {
		t.Fatalf("unknown 不得自动退款，实得 %v", err)
	}
	got, _ := l.Get(key(2))
	if got.State != Unknown || got.Reason != "provider_timeout" {
		t.Fatalf("unknown 记录不符: %+v", got)
	}
}

func TestPersistAndReopenKeepsLastState(t *testing.T) {
	dir := t.TempDir()
	path := PathIn(dir)
	l, err := Open(path)
	if err != nil {
		t.Fatalf("打开失败: %v", err)
	}
	if _, _, err := l.Reserve(record(0)); err != nil {
		t.Fatalf("预占失败: %v", err)
	}
	if _, err := l.Settle(key(0), 7, "t-1", "d0"); err != nil {
		t.Fatalf("结算失败: %v", err)
	}
	if _, _, err := l.Reserve(record(1)); err != nil {
		t.Fatalf("预占失败: %v", err)
	}
	if _, err := l.MarkUnknown(key(1), "timeout"); err != nil {
		t.Fatalf("转 unknown 失败: %v", err)
	}
	if err := l.Close(); err != nil {
		t.Fatalf("关闭失败: %v", err)
	}
	if st, err := os.Stat(path); err != nil || st.Size() == 0 {
		t.Fatalf("账本未落盘: %v", err)
	}

	l2, err := Open(path)
	if err != nil {
		t.Fatalf("重开失败: %v", err)
	}
	defer l2.Close()
	if got, ok := l2.Get(key(0)); !ok || got.State != Settled || got.Amount != 7 {
		t.Fatalf("重开后结算状态丢失: %+v %v", got, ok)
	}
	if got, ok := l2.Get(key(1)); !ok || got.State != Unknown {
		t.Fatalf("重开后 unknown 状态丢失: %+v %v", got, ok)
	}
	counts := l2.Count()
	if counts[Settled] != 1 || counts[Unknown] != 1 {
		t.Fatalf("状态计数不符: %+v", counts)
	}
}

func TestBadLineFailsClosed(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "reservations.ndjson")
	if err := os.WriteFile(path, []byte("{\"intent_id\":\"i\"}\n"), 0o600); err != nil {
		t.Fatalf("写坏行失败: %v", err)
	}
	if _, err := Open(path); err == nil {
		t.Fatal("缺幂等键的行必须拒绝打开（不静默跳过）")
	}
}
