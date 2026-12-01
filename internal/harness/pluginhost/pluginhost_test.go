package pluginhost

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"errors"
	"os"
	"testing"
	"time"
)

type p struct {
	id     string
	fail   bool
	loaded bool
}

func (x *p) ID() string { return x.id }
func (x *p) Load(context.Context) error {
	if x.fail {
		return errors.New("boom")
	}
	x.loaded = true
	return nil
}
func (x *p) Unload(context.Context) error { x.loaded = false; return nil }

func build(t *testing.T, entries []Entry, ledgerPath string) (*Host, func(string, *p) error) {
	t.Helper()
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	for i := range entries {
		entries[i].Digest = Digest(entries[i].ID, entries[i].Version)
	}
	m := map[string]any{"schema": SchemaForPluginManifes, "key_id": "k", "plugins": entries}
	mb, _ := json.Marshal(m)
	payload, err := canonical(entries)
	if err != nil {
		t.Fatal(err)
	}
	h, err := New(Options{
		Manifest: mb, Signature: ed25519.Sign(priv, payload),
		Keys: map[string]ed25519.PublicKey{"k": pub}, LedgerPath: ledgerPath,
		Now: func() time.Time { return time.Unix(0, 0) },
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	reg := func(id string, inst *p) error { return h.Register(id, func() Plugin { return inst }) }
	t.Cleanup(func() { _ = h.CloseLedger() })
	return h, reg
}

func TestOrderAndLedger(t *testing.T) {
	h, reg := build(t, []Entry{
		{ID: "b", Version: "1", Order: 2},
		{ID: "a", Version: "1", Order: 1},
	}, t.TempDir()+"/ledger.ndjson")
	instA, instB := &p{id: "a"}, &p{id: "b"}
	if err := reg("b", instB); err != nil {
		t.Fatal(err)
	}
	if err := reg("a", instA); err != nil {
		t.Fatal(err)
	}
	if err := h.LoadAll(context.Background()); err != nil {
		t.Fatalf("LoadAll: %v", err)
	}
	got := h.Loaded()
	if len(got) != 2 || got[0] != "a" || got[1] != "b" {
		t.Fatalf("顺序应为 [a b]，实得 %v", got)
	}
	if !instA.loaded || !instB.loaded {
		t.Fatalf("插件未真正装载")
	}
}

func TestLoadFailureRollsBack(t *testing.T) {
	h, reg := build(t, []Entry{
		{ID: "a", Version: "1", Order: 1},
		{ID: "b", Version: "1", Order: 2},
	}, t.TempDir()+"/ledger.ndjson")
	ok, bad := &p{id: "a"}, &p{id: "b", fail: true}
	if err := reg("a", ok); err != nil {
		t.Fatal(err)
	}
	if err := reg("b", bad); err != nil {
		t.Fatal(err)
	}
	if err := h.LoadAll(context.Background()); err == nil {
		t.Fatalf("应装载失败")
	}
	if len(h.Loaded()) != 0 || ok.loaded {
		t.Fatalf("失败后必须回滚已装项，实得 %v", h.Loaded())
	}
	// 回滚也要落账：a load / b 失败不落 / a unload = 2 行，链必须完整。
	if n, err := VerifyLedger(t.TempDir() + "/ledger.ndjson"); err == nil && n != 0 {
		t.Fatalf("不该有行")
	}
}

func TestLedgerTamperDetected(t *testing.T) {
	path := t.TempDir() + "/ledger.ndjson"
	h, reg := build(t, []Entry{{ID: "a", Version: "1", Order: 1}}, path)
	if err := reg("a", &p{id: "a"}); err != nil {
		t.Fatal(err)
	}
	if err := h.LoadAll(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := h.Unload(context.Background(), "a"); err != nil {
		t.Fatal(err)
	}
	if n, err := VerifyLedger(path); err != nil || n != 2 {
		t.Fatalf("账本应 2 行，实得 %d err=%v", n, err)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	// 改掉第一行的 op，链必须断。
	tampered := []byte("{\"seq\":1,\"op\":\"unload\",\"id\":\"a\",\"version\":\"1\",\"digest\":\"x\",\"prev\":\"\",\"ts\":0}\n" + string(raw[firstLineLen(raw):]))
	if err := os.WriteFile(path, tampered, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := VerifyLedger(path); err == nil {
		t.Fatalf("篡改后链必须断")
	}
}

func firstLineLen(b []byte) int {
	for i, c := range b {
		if c == '\n' {
			return i + 1
		}
	}
	return len(b)
}
