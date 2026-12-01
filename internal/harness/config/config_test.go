package config

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestResolveWorkdirDefaultsByMode(t *testing.T) {
	home, err := os.UserHomeDir()
	if err != nil {
		t.Fatal(err)
	}
	for _, mode := range []string{ModeServer, ModeClient} {
		got, err := ResolveWorkdir(mode, "")
		if err != nil {
			t.Fatalf("%s: %v", mode, err)
		}
		want := filepath.Join(home, ".hornetharness", mode)
		if got != want {
			t.Fatalf("%s 缺省工作目录 = %s，期望 %s", mode, got, want)
		}
	}
	if _, err := ResolveWorkdir("worker", ""); err == nil {
		t.Fatal("未知形态必须报错：形态不能被猜")
	}
}

func TestInitBindsLayoutToMode(t *testing.T) {
	dir := t.TempDir()
	if err := Init(dir, ModeServer, Default(dir, ModeServer, dir, "cl-test")); err != nil {
		t.Fatalf("init server: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, LockServer)); err != nil {
		t.Fatalf("server 锁文件未建立: %v", err)
	}
	if err := Init(dir, ModeClient, Default(dir, ModeClient, dir, "")); !errors.Is(err, ErrModeMismatch) {
		t.Fatalf("同一目录改形态必须拒建，实际 %v", err)
	}
}

func TestCheckReadyRequiresLayout(t *testing.T) {
	dir := t.TempDir()
	if err := CheckReady(dir, ModeServer); !errors.Is(err, ErrLockMissing) {
		t.Fatalf("缺锁文件应返回 ErrLockMissing，实际 %v", err)
	}
	if err := CheckReady(filepath.Join(dir, "nope"), ModeServer); !errors.Is(err, ErrWorkdirMissing) {
		t.Fatalf("缺目录应返回 ErrWorkdirMissing，实际 %v", err)
	}
	if err := Init(dir, ModeServer, Default(dir, ModeServer, dir, "cl-test")); err != nil {
		t.Fatal(err)
	}
	if err := CheckReady(dir, ModeServer); err != nil {
		t.Fatalf("init 后应就绪: %v", err)
	}
	if err := CheckReady(dir, ModeClient); !errors.Is(err, ErrModeMismatch) {
		t.Fatalf("形态与布局不一致应拒绝，实际 %v", err)
	}
}

func TestValidateRejectsForeignDataRoot(t *testing.T) {
	dir := t.TempDir()
	if err := Init(dir, ModeServer, Default(dir, ModeServer, dir, "cl-test")); err != nil {
		t.Fatal(err)
	}
	c, err := Load(dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := c.ValidateFor(ModeServer, dir); err != nil {
		t.Fatalf("init 生成的配置应自洽: %v", err)
	}
	c.Server.Admin.Data = filepath.Join(dir, "other")
	if err := c.ValidateFor(ModeServer, dir); !errors.Is(err, ErrConfigMismatch) {
		t.Fatalf("data 与工作目录不一致必须拒启，实际 %v", err)
	}
	c2, _ := Load(dir)
	c2.Server.Admin.ClosureID = ""
	if err := c2.ValidateFor(ModeServer, dir); !errors.Is(err, ErrConfigMismatch) {
		t.Fatalf("缺 closure_id 必须拒启，实际 %v", err)
	}
}