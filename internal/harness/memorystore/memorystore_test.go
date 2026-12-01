package memorystore

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/jakylee/hornet-harness-plus/internal/basecopy/l1/memoryscopedim"
)

func open(t *testing.T) (*Store, string) {
	t.Helper()
	dir := t.TempDir()
	p := PathIn(dir)
	s, err := Open(p)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s, p
}

func TestPutFindForget(t *testing.T) {
	s, _ := open(t)
	sc := memoryscopedim.Scope{UserID: "u1", SceneID: "s1", Kind: "durable"}
	d, err := s.Put("k1", []byte("hello world"), sc, 0, time.Now())
	if err != nil || d == "" {
		t.Fatalf("Put: %v %q", err, d)
	}
	if got := s.Find("world", sc, time.Now()); len(got) != 1 || got[0].Digest != d {
		t.Fatalf("Find 命中不符：%v", got)
	}
	// 跨用户与不匹配 query 都不得命中。
	if got := s.Find("world", memoryscopedim.Scope{UserID: "u2"}, time.Now()); len(got) != 0 {
		t.Fatalf("跨用户不应命中：%v", got)
	}
	if got := s.Find("absent", sc, time.Now()); len(got) != 0 {
		t.Fatalf("无匹配不应命中：%v", got)
	}
	if err := s.Forget("k1"); err != nil {
		t.Fatalf("Forget: %v", err)
	}
	if s.Count(sc) != 0 {
		t.Fatalf("删除后 Count 应为 0")
	}
}

func TestReplaySurvivesRestart(t *testing.T) {
	s, p := open(t)
	sc := memoryscopedim.Scope{UserID: "u1", SceneID: "s1", Kind: "durable"}
	if _, err := s.Put("k1", []byte("alpha"), sc, 0, time.Now()); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Put("k2", []byte("beta"), sc, 0, time.Now()); err != nil {
		t.Fatal(err)
	}
	lines := s.Lines()
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	re, err := Open(p)
	if err != nil {
		t.Fatalf("重开：%v", err)
	}
	defer re.Close()
	if re.Lines() != lines || re.Count(sc) != 2 {
		t.Fatalf("重放后 lines=%d count=%d，应为 %d/2", re.Lines(), re.Count(sc), lines)
	}
}

func TestExpireDropsAndTombstones(t *testing.T) {
	s, p := open(t)
	sc := memoryscopedim.Scope{UserID: "u1", SceneID: "s1", Kind: "durable"}
	if _, err := s.Put("k1", []byte("x"), sc, time.Millisecond, time.Now()); err != nil {
		t.Fatal(err)
	}
	time.Sleep(5 * time.Millisecond)
	keys := s.Expire(time.Now())
	if len(keys) != 1 || keys[0] != "k1" {
		t.Fatalf("Expire 结果不符：%v", keys)
	}
	if s.Count(sc) != 0 {
		t.Fatalf("过期后 Count 应为 0")
	}
	// 关库重放后仍然是 0：必须靠 tombstone，而不是"内存里没删干净"。
	_ = s.Close()
	re, err := Open(p)
	if err != nil {
		t.Fatal(err)
	}
	defer re.Close()
	if re.Count(sc) != 0 {
		t.Fatalf("重放后过期条目复活")
	}
}

func TestCorruptLineRejects(t *testing.T) {
	dir := t.TempDir()
	p := PathIn(dir)
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte("{not json}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Open(p); err == nil {
		t.Fatalf("坏行必须拒绝启动")
	}
}
