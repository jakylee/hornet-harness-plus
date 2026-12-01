package counters

import (
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
)

// writeSessions 覆盖写索引文件，模拟「已就绪若干会话」的盘上状态。
func writeSessions(t *testing.T, dir string, recs int) {
	t.Helper()
	var b strings.Builder
	for i := 0; i < recs; i++ {
		b.WriteString(`{"session":"s-`)
		b.WriteString(string(rune('a' + i%26)))
		b.WriteString(`"}` + "\n")
	}
	if err := os.WriteFile(filepath.Join(dir, "sessions.ndjson"), []byte(b.String()), 0o600); err != nil {
		t.Fatalf("准备会话索引失败: %v", err)
	}
}

func TestSessionsCountsCompleteRecords(t *testing.T) {
	dir := t.TempDir()
	c := New(dir, nil)
	if n := c.Sessions(); n != 0 {
		t.Fatalf("空目录应报 0，实得 %d", n)
	}
	writeSessions(t, dir, 3)
	if n := c.Sessions(); n != 3 {
		t.Fatalf("应数到 3 条，实得 %d", n)
	}
}

// 写入端一条记录一次 Write；读到「有内容但还没换行」的半行时不能算一条。
func TestSessionsIgnoresTrailingPartialLine(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "sessions.ndjson")
	if err := os.WriteFile(path, []byte("{\"session\":\"s-1\"}\n{\"session\":\"s-2\"}"), 0o600); err != nil {
		t.Fatalf("准备索引失败: %v", err)
	}
	if n := New(dir, nil).Sessions(); n != 1 {
		t.Fatalf("半行不算记录：应得 1，实得 %d", n)
	}
}

// 读数不得为读数建目录或建文件：布局由 init 负责（F-01 判据）。
func TestSessionsDoesNotCreateAnything(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "nope")
	if n := New(missing, nil).Sessions(); n != 0 {
		t.Fatalf("不存在的目录应报 0，实得 %d", n)
	}
	if _, err := os.Stat(missing); !os.IsNotExist(err) {
		t.Fatalf("读数创建了目录（应保持不存在）: err=%v", err)
	}
}

// 缓存必须随文件变化失效，否则 /status 会一直报第一次读到的数。
func TestSessionsCacheInvalidatedOnAppend(t *testing.T) {
	dir := t.TempDir()
	writeSessions(t, dir, 1)
	c := New(dir, nil)
	if n := c.Sessions(); n != 1 {
		t.Fatalf("首读应 1，实得 %d", n)
	}
	// 追加一条（模拟会话就绪）；大小与 mtime 都会变。
	f, err := os.OpenFile(filepath.Join(dir, "sessions.ndjson"), os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatalf("打开索引失败: %v", err)
	}
	if _, err := f.WriteString(`{"session":"s-2"}` + "\n"); err != nil {
		t.Fatalf("追加失败: %v", err)
	}
	if err := f.Close(); err != nil {
		t.Fatalf("关闭失败: %v", err)
	}
	if n := c.Sessions(); n != 2 {
		t.Fatalf("追加后应 2，实得 %d（缓存未失效）", n)
	}
}

// 读写并发：写端持续追加、读端持续读数，`-race` 下不得报竞态，读数不得倒退。
func TestSessionsConcurrentAppendAndRead(t *testing.T) {
	dir := t.TempDir()
	writeSessions(t, dir, 0)
	c := New(dir, nil)
	path := filepath.Join(dir, "sessions.ndjson")
	if n := c.Sessions(); n != 0 {
		t.Fatalf("初始应 0，实得 %d", n)
	}
	var stop atomic.Bool
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o600)
		if err != nil {
			t.Errorf("打开索引失败: %v", err)
			return
		}
		for i := 0; i < 200; i++ {
			if _, err := f.WriteString(`{"session":"x"}` + "\n"); err != nil {
				t.Errorf("追加失败: %v", err)
				break
			}
		}
		// best-effort: 关闭失败不影响断言
		_ = f.Close()
		stop.Store(true)
	}()
	last := 0
	for !stop.Load() {
		n := c.Sessions()
		if n < last {
			t.Fatalf("读数倒退：%d → %d", last, n)
		}
		last = n
	}
	wg.Wait()
	if n := c.Sessions(); n != 200 {
		t.Fatalf("最终应 200，实得 %d", n)
	}
}

func TestTurnsForwardsLedger(t *testing.T) {
	var v atomic.Int64
	c := New(t.TempDir(), v.Load)
	if c.Turns() != 0 {
		t.Fatalf("未注入数值应 0")
	}
	v.Store(7)
	if got := c.Turns(); got != 7 {
		t.Fatalf("应转发账本条目数 7，实得 %d", got)
	}
	if New(t.TempDir(), nil).Turns() != 0 {
		t.Fatalf("turns 为 nil 时应报 0")
	}
}
