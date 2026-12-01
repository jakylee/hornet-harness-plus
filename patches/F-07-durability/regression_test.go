package f07test

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	hubsvc "github.com/jakylee/hornet-harness-plus/internal/basecopy/l2/hubsvc"
)

// F-07 的判据是「写失败必须能被观察到」。这里能直接断言的是签名与失败路径：
// 只要 Append 又变回不返回 error，这个赋值就不成立，编译失败即回归被捉住。
func TestF07_SessionAppendReturnsError(t *testing.T) {
	dir := t.TempDir()
	idx, err := hubsvc.OpenSessionIndex(dir)
	if err != nil {
		t.Fatalf("OpenSessionIndex: %v", err)
	}
	defer idx.Close()
	var check error = idx.Append(hubsvc.SessionRecord{Session: "s-1", ReadyAt: time.Now().UnixMilli()})
	if check != nil {
		t.Fatalf("Append 正常路径返回错误: %v", check)
	}
	raw, err := os.ReadFile(idx.Path())
	if err != nil {
		t.Fatalf("读索引: %v", err)
	}
	if len(raw) == 0 || raw[len(raw)-1] != '\n' {
		t.Fatalf("索引不是「一行一条」形状: %q", raw)
	}
}

func TestF07_SessionAppendAfterCloseIsNoop(t *testing.T) {
	idx, err := hubsvc.OpenSessionIndex(t.TempDir())
	if err != nil {
		t.Fatalf("OpenSessionIndex: %v", err)
	}
	if err := idx.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if err := idx.Append(hubsvc.SessionRecord{Session: "s-2"}); err != nil {
		t.Fatalf("关闭后的 Append 应为 no-op，实得 %v", err)
	}
}

// 账本落盘失败必须上抛：打开时路径还不存在（允许），结算前把它变成一个目录，
// 追加句柄就打不开了。
func TestF07_TurnLedgerSettleFailsOnUnwritablePath(t *testing.T) {
	dir := t.TempDir()
	path := hubsvc.TurnLedgerPath(dir)
	l, err := hubsvc.OpenTurnLedger(path)
	if err != nil {
		t.Fatalf("OpenTurnLedger: %v", err)
	}
	if err := os.Mkdir(path, 0o700); err != nil {
		t.Fatalf("占位目录: %v", err)
	}
	if err := l.Settle("i-1", "t-1", "sum-in", "sum-out", time.Now()); err == nil {
		t.Fatal("Settle 在不可写路径上应返回错误，实得 nil")
	}
}

// 压缩路径要留下可重开的文件、且不留临时文件（F-07 的 rename + 目录 fsync 面）。
func TestF07_TurnLedgerCompactLeavesReadableFile(t *testing.T) {
	dir := t.TempDir()
	l, err := hubsvc.OpenTurnLedger(hubsvc.TurnLedgerPath(dir))
	if err != nil {
		t.Fatalf("OpenTurnLedger: %v", err)
	}
	now := time.Now()
	// compactAt=4：行数 > 4×有效条数+4 才压缩；反复结算同一 intent 即可触发。
	for i := 0; i < 20; i++ {
		if err := l.Settle("i-1", "t-1", "sum-in", "sum-out", now); err != nil {
			t.Fatalf("Settle #%d: %v", i, err)
		}
	}
	if err := l.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if _, err := os.Stat(hubsvc.TurnLedgerPath(dir) + ".compact"); !os.IsNotExist(err) {
		t.Fatalf("压缩临时文件残留: %v", err)
	}
	re, err := hubsvc.OpenTurnLedger(hubsvc.TurnLedgerPath(dir))
	if err != nil {
		t.Fatalf("重开压缩后的账本: %v", err)
	}
	defer re.Close()
	if _, ok := re.Recall("i-1", now); !ok {
		t.Fatal("压缩后去重记录丢失")
	}
	if n := re.Len(); n != 1 {
		t.Fatalf("有效条数 = %d，期望 1", n)
	}
	if _, err := os.Stat(filepath.Join(dir, "turns.ndjson")); err != nil {
		t.Fatalf("账本文件不存在: %v", err)
	}
}
