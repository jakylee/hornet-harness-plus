package memrecall

import (
	"errors"
	"testing"
	"time"

	"github.com/jakylee/hornet-harness-plus/internal/basecopy/l1/audit"
	"github.com/jakylee/hornet-harness-plus/internal/basecopy/l1/memorygovernance"
	"github.com/jakylee/hornet-harness-plus/internal/basecopy/l1/memoryscopedim"
	"github.com/jakylee/hornet-harness-plus/internal/harness/memorystore"
)

type log struct {
	recs []audit.Record
	fail bool
}

func (l *log) Record(r audit.Record) error {
	if l.fail {
		return errors.New("audit 不可写")
	}
	l.recs = append(l.recs, r)
	return nil
}

func newBridge(t *testing.T, cfg Config) (*Bridge, *log) {
	t.Helper()
	st, err := memorystore.Open(memorystore.PathIn(t.TempDir()))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	l := &log{}
	port, err := memorygovernance.New(l, memorygovernance.Policy{
		WriterRole: memorygovernance.WriterHub, Inject: true, DurableRecall: true,
	}, time.Now, st)
	if err != nil {
		t.Fatalf("New port: %v", err)
	}
	return New(port, cfg), l
}

func write(t *testing.T, b *Bridge, key, body string) {
	t.Helper()
	if _, err := b.port.Write(memorygovernance.WriteRequest{
		Scope: memoryscopedim.Scope{UserID: "u1", SceneID: b.cfg.SceneID, Kind: memoryscopedim.KindDurable},
		Key:   key, Body: []byte(body), Reason: "explicit", UserID: "u1", SceneRef: b.cfg.SceneRef,
	}); err != nil {
		t.Fatalf("Write: %v", err)
	}
}

func TestUndelcaredRecallDoesNothing(t *testing.T) {
	b, l := newBridge(t, Config{SceneRef: "ref", SceneID: "s1", DefaultRecall: false})
	if b.Injecting() {
		t.Fatalf("未声明召回时 Injecting 必须为 false")
	}
	hits, err := b.Recall("u1", "s1", "anything")
	if err != nil || len(hits) != 0 {
		t.Fatalf("未声明召回不得有命中：%v %v", err, hits)
	}
	if len(l.recs) != 0 {
		t.Fatalf("未声明召回不得落事件，实得 %d 条", len(l.recs))
	}
}

func TestDeclaredRecallReturnsDigests(t *testing.T) {
	b, l := newBridge(t, Config{SceneRef: "ref", SceneID: "s1", DefaultRecall: true})
	write(t, b, "k1", "hello map")
	hits, err := b.Recall("u1", "s1", "map")
	if err != nil || len(hits) != 1 {
		t.Fatalf("召回不符：%v %v", err, hits)
	}
	if len(l.recs) == 0 || l.recs[len(l.recs)-1].Type != "memory/recall" {
		t.Fatalf("召回必须落 memory/recall 事件")
	}
	// 跨用户：空结果。
	if got, err := b.Recall("u2", "s1", "map"); err != nil || len(got) != 0 {
		t.Fatalf("跨用户应空：%v %v", err, got)
	}
}

func TestRecallFailsClosedOnAuditError(t *testing.T) {
	b, l := newBridge(t, Config{SceneRef: "ref", SceneID: "s1", DefaultRecall: true})
	write(t, b, "k1", "hello map")
	l.fail = true
	hits, err := b.Recall("u1", "s1", "map")
	if err == nil {
		t.Fatalf("审计不可写必须报错")
	}
	if len(hits) != 0 {
		t.Fatalf("审计不可写仍返回 %d 条摘要", len(hits))
	}
}

func TestSettleIsExplicitlyNotConnected(t *testing.T) {
	b, _ := newBridge(t, Config{SceneRef: "ref", SceneID: "s1", DefaultRecall: true})
	if _, err := b.Settle("t1", "u1", nil); !errors.Is(err, ErrReflectNotConnected) {
		t.Fatalf("Settle 必须显式报未接线，实得 %v", err)
	}
}
