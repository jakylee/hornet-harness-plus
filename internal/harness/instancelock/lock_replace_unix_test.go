//go:build !windows

package instancelock

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

// TestVerifyDetectsReplacement 覆盖 Unix 的特有情形：允许重命名已打开文件，
// 因此必须在重命名后靠 dev/ino 认出「路径上已经不是同一把锁」。
func TestVerifyDetectsReplacement(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "server.lock")
	if err := writeFile(path); err != nil {
		t.Fatal(err)
	}
	l, err := Acquire(path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = l.Release() }()
	if err := os.Rename(path, path+".old"); err != nil {
		t.Fatal(err)
	}
	if err := writeFile(path); err != nil {
		t.Fatal(err)
	}
	if err := l.Verify(); !errors.Is(err, ErrEntityChanged) {
		t.Fatalf("锁文件被替换后应识别为 EntityChanged，实际 %v", err)
	}
}
