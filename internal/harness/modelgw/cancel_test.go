package modelgw

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/jakylee/hornet-harness-plus/internal/basecopy/l1/budgetpre"
	"github.com/jakylee/hornet-harness-plus/internal/basecopy/l1/meterwriter"
	"github.com/jakylee/hornet-harness-plus/internal/basecopy/l1/turn"
	"github.com/jakylee/hornet-harness-plus/internal/harness/approvalref"
	"github.com/jakylee/hornet-harness-plus/internal/harness/reservation"
)

// cancelProv 模拟「调用已发出、随后用户取消」的提供方。
type cancelProv struct{ calls int }

func (p *cancelProv) ID() string    { return "llm.cancel" }
func (p *cancelProv) Model() string { return "c-model" }
func (p *cancelProv) Complete(context.Context, Request) (Completion, error) {
	p.calls++
	return Completion{}, &Error{Class: Uncertain, Reason: "provider_canceled", Err: context.Canceled}
}

// indexProv 记录调用拿到的 call_index，并成功返回。
type indexProv struct{ idx []int }

func (p *indexProv) ID() string    { return "llm.fake" }
func (p *indexProv) Model() string { return "fake-1" }
func (p *indexProv) Complete(_ context.Context, req Request) (Completion, error) {
	p.idx = append(p.idx, req.CallIndex)
	return Completion{Text: "ok", PromptTokens: 1, CompletionTokens: 1}, nil
}

func TestCancelAfterDispatchIsBilled(t *testing.T) {
	p := &cancelProv{}
	h := newHarness(t, p)
	_, err := h.gov.ProvideTurnCtx(context.Background(), turn.Meta{SessionID: "s1", SceneRef: "scene"}, "hello")
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("取消必须原样抛给调用方，实得 %v", err)
	}
	// owner 2026-12-02 裁决：已派发照计。额度 10（newHarness 的 Quota）应落在账本上。
	rec, ok := h.ledger.Get(reservation.Key{IntentID: "i-1", TurnID: "t-i-1", Provider: "llm.cancel", CallIndex: 0})
	if !ok || rec.State != reservation.Settled || rec.Amount != 10 {
		t.Fatalf("取消后应结算为额度：%+v ok=%v", rec, ok)
	}
	if st := h.gov.Stats(); st.Canceled != 1 || st.Unknown != 0 || st.Refunded != 0 {
		t.Fatalf("统计应为取消 1、未知 0、退款 0，实得 %+v", st)
	}
	if n := countMeterLines(t, h.sink); n != 1 {
		t.Fatalf("取消也要恰好一条计量，实得 %d", n)
	}
}

// TestRestartUsesLedgerCallIndex 覆盖 P0-1 的第二半：重启后 call_index 必须接着账本往下数，
// 否则新调用会撞上已结算的键（要么 const 冲突，要么把两次调用压成一次）。
func TestRestartUsesLedgerCallIndex(t *testing.T) {
	dir := t.TempDir()
	ledger, err := reservation.Open(reservation.PathIn(dir))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ledger.Close() })
	// 上一进程留下的「已预占」残骸：call_index 0 已被占用。
	if _, _, err := ledger.Reserve(reservation.Record{
		Key:       reservation.Key{IntentID: "i-1", TurnID: "t-i-1", Provider: "llm.fake", CallIndex: 0},
		RequestID: "old", Quota: 10,
	}); err != nil {
		t.Fatal(err)
	}
	sink, err := OpenMeterSink(filepath.Join(dir, "meters.ndjson"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = sink.Close() })
	mw, err := meterwriter.New(meterwriter.Config{Role: meterwriter.RoleHub, Sink: sink})
	if err != nil {
		t.Fatal(err)
	}
	_, priv, _ := ed25519.GenerateKey(rand.Reader)
	port, err := approvalref.New(priv, time.Minute, budgetpre.Limits{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	lease := Lease{ID: "l", TurnID: "t-i-1", IntentID: "i-1", SessionID: "s1", UserID: "u1", SceneRef: "scene",
		Expires: time.Now().Add(time.Minute)}
	p := &indexProv{}
	gov, err := New(Config{
		Chain: []Provider{p}, Approvals: port, Ledger: ledger, Meter: mw, Quota: 10,
		Leases: func(context.Context) (Lease, bool) { return lease, true },
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := gov.ProvideTurnCtx(context.Background(), turn.Meta{SceneRef: "scene"}, "hi"); err != nil {
		t.Fatalf("重启后的调用应成功: %v", err)
	}
	if len(p.idx) != 1 || p.idx[0] != 1 {
		t.Fatalf("重启后 call_index 应从 1 开始，实得 %v", p.idx)
	}
	if n := countMeterLines(t, sink); n != 1 {
		t.Fatalf("只应写一条计量（残骸不重发），实得 %d", n)
	}
	// 残骸仍是 reserved：交给启动对账处置，不由调用路径顺手改判。
	if rec, _ := ledger.Get(reservation.Key{IntentID: "i-1", TurnID: "t-i-1", Provider: "llm.fake", CallIndex: 0}); rec.State != reservation.Reserved {
		t.Fatalf("残骸不应被调用路径改写：%+v", rec)
	}
}

func countMeterLines(t *testing.T, sink *MeterSink) int {
	t.Helper()
	raw, err := os.ReadFile(sink.Path())
	if err != nil {
		t.Fatalf("读计量失败: %v", err)
	}
	n := 0
	for _, b := range raw {
		if b == '\n' {
			n++
		}
	}
	return n
}
