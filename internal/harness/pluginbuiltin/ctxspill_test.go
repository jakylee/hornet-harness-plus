package pluginbuiltin

import (
	"context"
	"strings"
	"testing"
)

func newSpill(t *testing.T) *ContextSpill {
	t.Helper()
	s := NewContextSpill(t.TempDir())
	if err := s.Load(context.Background()); err != nil {
		t.Fatalf("Load: %v", err)
	}
	t.Cleanup(func() { _ = s.Unload(context.Background()) })
	return s
}

func TestSmallBodyStaysInline(t *testing.T) {
	s := newSpill(t)
	ref, err := s.Put("tool.output", []byte("hello"))
	if err != nil {
		t.Fatalf("Put: %v", err)
	}
	if !ref.Inline || ref.Truncated || string(ref.Body) != "hello" {
		t.Fatalf("小正文必须内联，实得 %+v", ref)
	}
	if len(s.List()) != 0 {
		t.Fatalf("内联不应落盘")
	}
}

func TestLargeBodySpillsAndVerifies(t *testing.T) {
	s := newSpill(t)
	body := []byte(strings.Repeat("x", inlineLimit+100))
	ref, err := s.Put("tool.output", body)
	if err != nil {
		t.Fatalf("Put: %v", err)
	}
	if !ref.Truncated || ref.Inline || ref.ID == "" || !strings.HasPrefix(ref.Digest, "sha256:") {
		t.Fatalf("大正文必须溢写，实得 %+v", ref)
	}
	if len(ref.Preview) != previewBytes {
		t.Fatalf("预览应为 %d 字节，实得 %d", previewBytes, len(ref.Preview))
	}
	got, err := s.Get(ref.ID)
	if err != nil || len(got) != len(body) {
		t.Fatalf("取回失败: %v len=%d", err, len(got))
	}
	if used, _ := s.Used(); used != int64(len(body)) {
		t.Fatalf("占用应为 %d，实得 %d", len(body), used)
	}
}

func TestQuotaFailClosed(t *testing.T) {
	s := newSpill(t)
	s.quota = inlineLimit * 2
	if _, err := s.Put("tool.output", []byte(strings.Repeat("y", inlineLimit+1))); err != nil {
		t.Fatalf("第一段应成功: %v", err)
	}
	_, err := s.Put("tool.output", []byte(strings.Repeat("z", inlineLimit+1)))
	if err == nil || !strings.Contains(err.Error(), CodeSpillFull) {
		t.Fatalf("配额满必须返回 %s，实得 %v", CodeSpillFull, err)
	}
	// 失败不留下半截文件：旧证据不能因为新写入失败被挤掉。
	if len(s.List()) != 1 {
		t.Fatalf("配额满后应仍只有 1 个文件，实得 %v", s.List())
	}
}

func TestTamperedFileRejected(t *testing.T) {
	s := newSpill(t)
	ref, err := s.Put("tool.output", []byte(strings.Repeat("w", inlineLimit+10)))
	if err != nil {
		t.Fatalf("Put: %v", err)
	}
	path := s.root + "/" + ref.ID + ".bin"
	if err := writeFile(path, []byte("tampered")); err != nil {
		t.Fatalf("改写: %v", err)
	}
	if _, err := s.Get(ref.ID); err == nil {
		t.Fatalf("文件被改后必须拒绝取回")
	}
}
