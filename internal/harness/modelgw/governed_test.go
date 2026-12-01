package modelgw

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"path/filepath"
	"testing"
	"time"

	"github.com/jakylee/hornet-harness-plus/internal/basecopy/l1/budgetpre"
	"github.com/jakylee/hornet-harness-plus/internal/basecopy/l1/meterwriter"
	"github.com/jakylee/hornet-harness-plus/internal/basecopy/l1/turn"
	"github.com/jakylee/hornet-harness-plus/internal/harness/approvalref"
	"github.com/jakylee/hornet-harness-plus/internal/harness/reservation"
)

type harness struct {
	gov    *Governed
	ledger *reservation.Ledger
	port   *approvalref.Port
	sink   *MeterSink
	lease  Lease
}

func newHarness(t *testing.T, chain ...Provider) *harness {
	t.Helper()
	dir := t.TempDir()
	ledger, err := reservation.Open(reservation.PathIn(dir))
	if err != nil {
		t.Fatalf("打开账本失败: %v", err)
	}
	t.Cleanup(func() { _ = ledger.Close() })
	sink, err := OpenMeterSink(filepath.Join(dir, "meters.ndjson"))
	if err != nil {
		t.Fatalf("打开计量 sink 失败: %v", err)
	}
	t.Cleanup(func() { _ = sink.Close() })
	mw, err := meterwriter.New(meterwriter.Config{Role: meterwriter.RoleHub, Sink: sink})
	if err != nil {
		t.Fatalf("构造计量写者失败: %v", err)
	}
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("生成密钥失败: %v", err)
	}
	port, err := approvalref.New(priv, time.Minute, budgetpre.Limits{}, nil)
	if err != nil {
		t.Fatalf("构造审批端口失败: %v", err)
	}
	lease := Lease{
		ID: "lease-1", TurnID: "t-i-1", IntentID: "i-1", SessionID: "s1",
		UserID: "u1", SlotID: "slot-1", SceneRef: "scene", Expires: time.Now().Add(time.Minute),
	}
	gov, err := New(Config{
		Chain: chain, Approvals: port, Ledger: ledger, Meter: mw, Quota: 10,
		Leases: func(context.Context) (Lease, bool) { return lease, true },
	})
	if err != nil {
		t.Fatalf("构造治理层失败: %v", err)
	}
	return &harness{gov: gov, ledger: ledger, port: port, sink: sink, lease: lease}
}

func TestSuccessSettlesAndWritesMeter(t *testing.T) {
	p := NewFake("llm.fake", "fake-1", FakeStep{Kind: StepOK, Text: "hi", PromptTokens: 3, CompletionTokens: 4})
	h := newHarness(t, p)
	reply, err := h.gov.ProvideTurnCtx(context.Background(), turn.Meta{SessionID: "s1", UserID: "u1", SceneRef: "scene"}, "hello")
	if err != nil {
		t.Fatalf("调用应成功: %v", err)
	}
	if reply.Text != "hi" || reply.PromptTokens != 3 || reply.CompletionTokens != 4 {
		t.Fatalf("回复不符: %+v", reply)
	}
	if reply.Fallback {
		t.Fatal("主提供方成功不得标回退")
	}
	key := reservation.Key{IntentID: "i-1", TurnID: "t-i-1", Provider: "llm.fake", CallIndex: 0}
	rec, ok := h.ledger.Get(key)
	if !ok || rec.State != reservation.Settled {
		t.Fatalf("预占应结算: %+v %v", rec, ok)
	}
	if rec.MeterDigest == "" || rec.MeterTurnID != "t-i-1" || rec.Amount != 7 {
		t.Fatalf("结算记录缺计量关联: %+v", rec)
	}
	if p.Calls() != 1 {
		t.Fatalf("提供方应只被调用一次，实得 %d", p.Calls())
	}
	if !h.gov.Metered("llm.fake") {
		t.Fatal("治理提供方应被判定为已写计量")
	}
}

func TestRejectedRefundsAndFallsBackWithNewApproval(t *testing.T) {
	primary := NewFake("llm.a", "a", FakeStep{Kind: StepServerError})
	backup := NewFake("llm.b", "b", FakeStep{Kind: StepOK, Text: "from-b", PromptTokens: 2, CompletionTokens: 3})
	h := newHarness(t, primary, backup)
	reply, err := h.gov.ProvideTurnCtx(context.Background(), turn.Meta{SessionID: "s1", UserID: "u1", SceneRef: "scene"}, "hello")
	if err != nil {
		t.Fatalf("回退应成功: %v", err)
	}
	if !reply.Fallback || reply.Provider != "llm.b" || reply.FallbackReason != "provider_5xx" {
		t.Fatalf("回退标记不符: %+v", reply)
	}
	first, ok := h.ledger.Get(reservation.Key{IntentID: "i-1", TurnID: "t-i-1", Provider: "llm.a", CallIndex: 0})
	if !ok || first.State != reservation.Refunded || first.Reason != "provider_5xx" {
		t.Fatalf("主提供方应退款: %+v", first)
	}
	second, ok := h.ledger.Get(reservation.Key{IntentID: "i-1", TurnID: "t-i-1", Provider: "llm.b", CallIndex: 1})
	if !ok || second.State != reservation.Settled {
		t.Fatalf("回退调用应结算: %+v", second)
	}
	if first.RequestID == second.RequestID {
		t.Fatal("换 provider / 换调用序号必须重新审批（请求号不得复用）")
	}
	if p := h.port.Stats(); p.Issued != 2 {
		t.Fatalf("两次调用应签发两张回执，实得 %d", p.Issued)
	}
}

func TestUncertainGoesUnknownWithoutRetry(t *testing.T) {
	p := NewFake("llm.fake", "fake-1", FakeStep{Kind: StepTimeout})
	h := newHarness(t, p)
	if _, err := h.gov.ProvideTurnCtx(context.Background(), turn.Meta{SessionID: "s1", SceneRef: "scene"}, "hello"); err == nil {
		t.Fatal("超时应失败")
	}
	rec, ok := h.ledger.Get(reservation.Key{IntentID: "i-1", TurnID: "t-i-1", Provider: "llm.fake", CallIndex: 0})
	if !ok || rec.State != reservation.Unknown {
		t.Fatalf("不确定失败应进 unknown: %+v", rec)
	}
	if p.Calls() != 1 {
		t.Fatalf("unknown 不得自动重试，提供方调用次数应为 1，实得 %d", p.Calls())
	}
}

func TestBadUsageGoesUnknown(t *testing.T) {
	p := NewFake("llm.fake", "fake-1", FakeStep{Kind: StepBadUsage})
	h := newHarness(t, p)
	if _, err := h.gov.ProvideTurnCtx(context.Background(), turn.Meta{SessionID: "s1", SceneRef: "scene"}, "hello"); err == nil {
		t.Fatal("用量缺失应失败（不能声称结算成功）")
	}
	rec, _ := h.ledger.Get(reservation.Key{IntentID: "i-1", TurnID: "t-i-1", Provider: "llm.fake", CallIndex: 0})
	if rec.State != reservation.Unknown {
		t.Fatalf("用量缺失应进 unknown: %+v", rec)
	}
}

func TestMissingLeaseFailsClosed(t *testing.T) {
	p := NewFake("llm.fake", "fake-1")
	h := newHarness(t, p)
	gov, err := New(Config{
		Chain: []Provider{p}, Approvals: h.port, Ledger: h.ledger,
		Meter: mustWriter(t, h.sink), Leases: func(context.Context) (Lease, bool) { return Lease{}, false },
	})
	if err != nil {
		t.Fatalf("构造失败: %v", err)
	}
	if _, err := gov.ProvideTurnCtx(context.Background(), turn.Meta{SessionID: "s1"}, "hello"); err == nil {
		t.Fatal("无租约必须拒绝")
	}
	if p.Calls() != 0 {
		t.Fatalf("无租约时提供方调用必须为 0，实得 %d", p.Calls())
	}
}

func TestExpiredLeaseFailsClosed(t *testing.T) {
	p := NewFake("llm.fake", "fake-1")
	h := newHarness(t, p)
	expired := h.lease
	expired.Expires = time.Now().Add(-time.Second)
	gov, err := New(Config{
		Chain: []Provider{p}, Approvals: h.port, Ledger: h.ledger, Meter: mustWriter(t, h.sink),
		Leases: func(context.Context) (Lease, bool) { return expired, true },
	})
	if err != nil {
		t.Fatalf("构造失败: %v", err)
	}
	if _, err := gov.ProvideTurnCtx(context.Background(), turn.Meta{SessionID: "s1"}, "hello"); err == nil {
		t.Fatal("过期租约必须拒绝")
	}
	if p.Calls() != 0 {
		t.Fatalf("过期租约时提供方调用必须为 0，实得 %d", p.Calls())
	}
}

func TestNewRequiresAllGovernanceParts(t *testing.T) {
	p := NewFake("llm.fake", "fake-1")
	if _, err := New(Config{Chain: []Provider{p}}); err == nil {
		t.Fatal("缺审批/账本/计量/租约时必须拒绝构造")
	}
}

func mustWriter(t *testing.T, sink meterwriter.Sink) *meterwriter.Writer {
	t.Helper()
	w, err := meterwriter.New(meterwriter.Config{Role: meterwriter.RoleHub, Sink: sink})
	if err != nil {
		t.Fatalf("构造计量写者失败: %v", err)
	}
	return w
}
