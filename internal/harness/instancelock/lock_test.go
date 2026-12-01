package instancelock

import (
	"errors"
	"path/filepath"
	"testing"
)

func TestSecondAcquireRefused(t *testing.T) {
	path := filepath.Join(t.TempDir(), "server.lock")
	if err := writeFile(path); err != nil {
		t.Fatal(err)
	}
	first, err := Acquire(path)
	if err != nil {
		t.Fatalf("首实例应取锁成功: %v", err)
	}
	defer func() { _ = first.Release() }()
	if _, err := Acquire(path); !errors.Is(err, ErrAlreadyLocked) {
		t.Fatalf("第二实例应被拒，实际 %v", err)
	}
	if err := first.Verify(); err != nil {
		t.Fatalf("持锁期间实体校验应通过: %v", err)
	}
}

func TestReleaseAllowsReacquire(t *testing.T) {
	path := filepath.Join(t.TempDir(), "client.lock")
	if err := writeFile(path); err != nil {
		t.Fatal(err)
	}
	l, err := Acquire(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := l.Release(); err != nil {
		t.Fatal(err)
	}
	again, err := Acquire(path)
	if err != nil {
		t.Fatalf("释放后应可再次取锁: %v", err)
	}
	_ = again.Release()
}
