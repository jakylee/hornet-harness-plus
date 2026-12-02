package backup

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func writeFile(t *testing.T, path string, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

func seed(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, "audit.ndjson"), "{\"seq\":1}\n{\"seq\":2}\n")
	writeFile(t, filepath.Join(dir, "sessions.ndjson"), "{\"session\":\"s1\"}\n")
	writeFile(t, filepath.Join(dir, "turns.ndjson"), "{\"turn\":\"t1\"}\n")
	writeFile(t, filepath.Join(dir, "meters.ndjson"), "{\"turn\":\"t1\"}\n{\"turn\":\"t2\"}\n{\"turn\":\"t3\"}\n")
	writeFile(t, filepath.Join(dir, "memory", "entries.ndjson"), "{\"key\":\"k1\"}\n")
	writeFile(t, filepath.Join(dir, "spill", "b1.bin"), "chunk")
	writeFile(t, filepath.Join(dir, "plugin", "pluginledger.ndjson"), "{\"seq\":1}\n")
	return dir
}

func TestSnapshotAndVerify(t *testing.T) {
	src := seed(t)
	dst := filepath.Join(t.TempDir(), "backup-20261202T000000")
	now := time.Date(2026, 12, 2, 0, 0, 0, 0, time.UTC)

	m, err := Snapshot(src, dst, Options{Version: "0.4.11", Now: func() time.Time { return now }})
	if err != nil {
		t.Fatal(err)
	}
	if m.Schema != Schema || m.Version != "0.4.11" || m.CreatedAt != now.UnixMilli() {
		t.Fatalf("清单头不对：%+v", m)
	}
	if len(m.Files) != 7 {
		t.Fatalf("应备份 7 个文件，实得 %d：%+v", len(m.Files), m.Files)
	}
	if m.MeterEntries != 3 {
		t.Fatalf("meter_entries 应为 3，实得 %d", m.MeterEntries)
	}
	if err := Verify(dst, m); err != nil {
		t.Fatalf("刚备份完的目录应校验通过：%v", err)
	}
	// 清单落盘可回读。
	got, err := LoadManifest(dst)
	if err != nil {
		t.Fatal(err)
	}
	if got.MeterEntries != 3 || len(got.Files) != len(m.Files) {
		t.Fatalf("回读清单不一致：%+v", got)
	}
}

func TestVerifyDetectsTamper(t *testing.T) {
	src := seed(t)
	dst := filepath.Join(t.TempDir(), "backup-x")
	m, err := Snapshot(src, dst, Options{Version: "v"})
	if err != nil {
		t.Fatal(err)
	}
	// 等长改写：先撞摘要，别让"尺寸不符"替它先挡下来——两条判据都要各自成立。
	tampered := "{\"turn\":\"t1\"}\n{\"turn\":\"t2\"}\n{\"turn\":\"t4\"}\n"
	if err := os.WriteFile(filepath.Join(dst, "meters.ndjson"), []byte(tampered), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := Verify(dst, m); err == nil || !strings.Contains(err.Error(), "摘要不符") {
		t.Fatalf("改写应被摘要比对拦下，实得 %v", err)
	}
}

func TestVerifyDetectsMissingAndExtra(t *testing.T) {
	src := seed(t)
	dst := filepath.Join(t.TempDir(), "backup-y")
	m, err := Snapshot(src, dst, Options{Version: "v"})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(dst, "spill", "b1.bin")); err != nil {
		t.Fatal(err)
	}
	if err := Verify(dst, m); err == nil || !strings.Contains(err.Error(), "缺失") {
		t.Fatalf("少文件应被报出，实得 %v", err)
	}
	if err := os.WriteFile(filepath.Join(dst, "spill", "b1.bin"), []byte("chunk"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dst, "spill", "b2.bin"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := Verify(dst, m); err == nil || !strings.Contains(err.Error(), "清单外") {
		t.Fatalf("多文件应被报出，实得 %v", err)
	}
}

func TestSnapshotRequiresMeters(t *testing.T) {
	src := seed(t)
	if err := os.Remove(filepath.Join(src, "meters.ndjson")); err != nil {
		t.Fatal(err)
	}
	if _, err := Snapshot(src, filepath.Join(t.TempDir(), "backup-z"), Options{Version: "v"}); err == nil {
		t.Fatal("缺 meters.ndjson 时不应发布备份")
	}
}

// 从没跑过回合的 Server 没有 turns.ndjson：备份应照做，只是清单里少这一项。
func TestMissingOptionalFileStillBacks(t *testing.T) {
	src := seed(t)
	if err := os.Remove(filepath.Join(src, "turns.ndjson")); err != nil {
		t.Fatal(err)
	}
	dst := filepath.Join(t.TempDir(), "backup-opt")
	m, err := Snapshot(src, dst, Options{Version: "v"})
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range m.Files {
		if f.Path == "turns.ndjson" {
			t.Fatal("不存在的 turns.ndjson 不应出现在清单里")
		}
	}
	if err := Verify(dst, m); err != nil {
		t.Fatal(err)
	}
}

func TestTargetInsideSourceRejected(t *testing.T) {
	src := seed(t)
	if _, err := Snapshot(src, filepath.Join(src, "backup-inside"), Options{Version: "v"}); err == nil {
		t.Fatal("目标落在数据目录内应被拒")
	}
}

func TestPruneKeepsLatest(t *testing.T) {
	root := t.TempDir()
	for _, name := range []string{"backup-20261201T000000", "backup-20261202T000000", "backup-20261203T000000", "not-a-backup"} {
		if err := os.MkdirAll(filepath.Join(root, name), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	removed, err := Prune(root, 2)
	if err != nil {
		t.Fatal(err)
	}
	if len(removed) != 1 || removed[0] != "backup-20261201T000000" {
		t.Fatalf("应只删最早一份，实得 %v", removed)
	}
	if _, err := os.Stat(filepath.Join(root, "not-a-backup")); err != nil {
		t.Fatal("非 backup- 前缀的目录不应被删")
	}
	if _, err := Prune(root, 0); err == nil {
		t.Fatal("keep=0 应报配置错误")
	}
}

func TestCheckpointCountsLinesAndHead(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, "a.ndjson"), "one\ntwo\n")
	cp, err := checkpoint(dir, "a.ndjson")
	if err != nil {
		t.Fatal(err)
	}
	if cp.Lines != 2 || !strings.HasPrefix(cp.Head, "sha256:") {
		t.Fatalf("checkpoint 不对：%+v", cp)
	}
	if err := os.WriteFile(filepath.Join(dir, "b.ndjson"), []byte{}, 0o600); err != nil {
		t.Fatal(err)
	}
	cp, err = checkpoint(dir, "b.ndjson")
	if err != nil {
		t.Fatal(err)
	}
	if cp.Lines != 0 || cp.Head != "" {
		t.Fatalf("空文件应 0 行无 head：%+v", cp)
	}
}
