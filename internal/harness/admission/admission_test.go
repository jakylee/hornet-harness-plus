package admission

import (
	"errors"
	"testing"
	"time"
)

func req(sid, turn string) Request {
	return Request{SessionID: sid, UserID: "u1", IntentID: "i-" + turn, TurnID: turn, SceneRef: "scene"}
}

func TestRateLimitRejectsBeforeSlot(t *testing.T) {
	g := New(Config{RatePerSecond: 1, Burst: 1, MaxSlots: 4})
	if _, err := g.Check(req("s1", "t1")); err != nil {
		t.Fatalf("第一条应放行: %v", err)
	}
	_, err := g.Check(req("s1", "t2"))
	var rej *Reject
	if !errors.As(err, &rej) || rej.Reason != ReasonRateLimited {
		t.Fatalf("第二条应被限速拒，实得 %v", err)
	}
	if rej.Code != CodeCapabilityUnavailable {
		t.Fatalf("限速外发码应为 CAPABILITY_UNAVAILABLE，实得 %s", rej.Code)
	}
	if g.Stats().ActiveSlots != 1 {
		t.Fatalf("被拒不应占用槽位，实得 %d", g.Stats().ActiveSlots)
	}
}

func TestTenantQuota(t *testing.T) {
	g := New(Config{TenantQuota: 2, QuotaWindow: time.Minute, MaxSlots: 8})
	for i, turn := range []string{"t1", "t2"} {
		if _, err := g.Check(req("s1", turn)); err != nil {
			t.Fatalf("第 %d 条应放行: %v", i+1, err)
		}
	}
	_, err := g.Check(req("s1", "t3"))
	var rej *Reject
	if !errors.As(err, &rej) || rej.Reason != ReasonQuota {
		t.Fatalf("第三条应被配额拒，实得 %v", err)
	}
}

func TestSessionCapOnlyCountsNewSessions(t *testing.T) {
	g := New(Config{MaxSessions: 1, MaxSlots: 8})
	l1, err := g.Check(req("s1", "t1"))
	if err != nil {
		t.Fatalf("首会话应放行: %v", err)
	}
	// 同一会话的第二条不受会话上限影响（否则续跑会被误判成过载）。
	if _, err := g.Check(req("s1", "t2")); err != nil {
		t.Fatalf("同会话第二条不应被会话上限拒: %v", err)
	}
	_, err = g.Check(req("s2", "t3"))
	var rej *Reject
	if !errors.As(err, &rej) || rej.Reason != ReasonSessionCap {
		t.Fatalf("新会话应被上限拒，实得 %v", err)
	}
	g.Release(l1)
}

func TestSlotCapAndRelease(t *testing.T) {
	g := New(Config{MaxSlots: 1})
	if _, err := g.Check(req("s1", "t1")); err != nil {
		t.Fatalf("首个槽位应放行: %v", err)
	}
	_, err := g.Check(req("s2", "t2"))
	var rej *Reject
	if !errors.As(err, &rej) || rej.Reason != ReasonNoSlot {
		t.Fatalf("槽位满应拒，实得 %v", err)
	}
	g.Sweep()
	// 手动释放后再取必须成功。
	g2 := New(Config{MaxSlots: 1})
	l, err := g2.Check(req("s1", "t1"))
	if err != nil {
		t.Fatalf("首个槽位应放行: %v", err)
	}
	g2.Release(l)
	if _, err := g2.Check(req("s2", "t2")); err != nil {
		t.Fatalf("释放后应可再取: %v", err)
	}
}

func TestBudgetPrecheckBlocksWithHardStop(t *testing.T) {
	g := New(Config{MaxSlots: 2, Budget: func(string) error { return errors.New("额度用尽") }})
	_, err := g.Check(req("s1", "t1"))
	var rej *Reject
	if !errors.As(err, &rej) || rej.Code != CodeBudgetHardStop || rej.Reason != ReasonBudget {
		t.Fatalf("预算硬限应拒且码为 BUDGET_HARD_STOP，实得 %v", err)
	}
}

func TestLeaseExpiryReclaimsSlot(t *testing.T) {
	now := time.Unix(1700000000, 0)
	expired := make(chan Lease, 1)
	g := New(Config{
		MaxSlots: 1, LeaseTTL: 10 * time.Millisecond,
		Now:      func() time.Time { return now },
		OnExpire: func(l Lease) { expired <- l },
	})
	l, err := g.Check(req("s1", "t1"))
	if err != nil {
		t.Fatalf("首个槽位应放行: %v", err)
	}
	now = now.Add(20 * time.Millisecond)
	g.Sweep()
	select {
	case got := <-expired:
		if got.TurnID != "t1" {
			t.Fatalf("过期回调的回合号不符: %+v", got)
		}
	default:
		t.Fatal("过期租约未回调 OnExpire")
	}
	if g.Stats().ActiveSlots != 0 {
		t.Fatalf("过期后槽位应回收，实得 %d", g.Stats().ActiveSlots)
	}
	if !l.Expired(now) {
		t.Fatal("租约应判为过期")
	}
	if _, err := g.Check(req("s2", "t2")); err != nil {
		t.Fatalf("回收后应可再取: %v", err)
	}
}

func TestSameTurnReusesSlot(t *testing.T) {
	g := New(Config{MaxSlots: 4})
	l1, err := g.Check(req("s1", "t1"))
	if err != nil {
		t.Fatalf("首条应放行: %v", err)
	}
	l2, err := g.Check(req("s1", "t1"))
	if err != nil {
		t.Fatalf("同回合续跑应放行: %v", err)
	}
	if l1.SlotID != l2.SlotID {
		t.Fatalf("同回合续跑应复用槽位：%s vs %s", l1.SlotID, l2.SlotID)
	}
	if g.Stats().ActiveSlots != 1 {
		t.Fatalf("同回合续跑不应多占槽位，实得 %d", g.Stats().ActiveSlots)
	}
}

func TestStatsCounts(t *testing.T) {
	g := New(Config{MaxSlots: 1})
	if _, err := g.Check(req("s1", "t1")); err != nil {
		t.Fatalf("首条应放行: %v", err)
	}
	if _, err := g.Check(req("s2", "t2")); err == nil {
		t.Fatal("第二条应被拒")
	}
	st := g.Stats()
	if st.Admitted != 1 || st.Rejected != 1 || st.ByReason[ReasonNoSlot] != 1 {
		t.Fatalf("读数不对: %+v", st)
	}
}
