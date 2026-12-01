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

// F-10（ADR-01 §2.6）：`min_client_version` 可选；一旦出现必须是严格 X.Y.Z，否则拒启。
//
// 判据放在装配前而不是握手期：配置写错是部署期问题，让 Server 起不来比让每一个客户端
// 在握手时被拒更像话——后者看起来像客户端的问题。
func TestValidateMinClientVersion(t *testing.T) {
	dir := t.TempDir()
	if err := Init(dir, ModeServer, Default(dir, ModeServer, dir, "cl-test")); err != nil {
		t.Fatal(err)
	}
	c, err := Load(dir)
	if err != nil {
		t.Fatal(err)
	}
	// 缺省 = 不限制。
	if err := c.ValidateFor(ModeServer, dir); err != nil {
		t.Fatalf("min_client_version 缺省应通过: %v", err)
	}
	for _, ok := range []string{"0.1.0", "1.2.3", "10.0.0"} {
		c.Server.MinClientVersion = ok
		if err := c.ValidateFor(ModeServer, dir); err != nil {
			t.Fatalf("合法值 %q 被拒: %v", ok, err)
		}
	}
	for _, bad := range []string{"1.2", "1.2.3.4", "01.2.3", "1.2.3-rc1", "v1.2.3"} {
		c.Server.MinClientVersion = bad
		if err := c.ValidateFor(ModeServer, dir); !errors.Is(err, ErrConfigMismatch) {
			t.Fatalf("非法值 %q 必须拒启，实际 %v", bad, err)
		}
	}
}

// TestValidateAdminListenLoopback：管理面只允许回环。`0.0.0.0`、空 host 与内网地址
// 都必须拒启——绑上去等于把 uptime、会话数与版本号对公网开放。
func TestValidateAdminListenLoopback(t *testing.T) {
	dir := t.TempDir()
	if err := Init(dir, ModeServer, Default(dir, ModeServer, dir, "cl-test")); err != nil {
		t.Fatal(err)
	}
	c, err := Load(dir)
	if err != nil {
		t.Fatal(err)
	}
	c.Server.AdminListen = ""
	if err := c.ValidateFor(ModeServer, dir); err != nil {
		t.Fatalf("不开放管理面应通过: %v", err)
	}
	for _, ok := range []string{"127.0.0.1:9444", "[::1]:9444", "localhost:9444"} {
		c.Server.AdminListen = ok
		if err := c.ValidateFor(ModeServer, dir); err != nil {
			t.Fatalf("回环地址 %q 被拒: %v", ok, err)
		}
	}
	for _, bad := range []string{"0.0.0.0:9444", ":9444", "192.168.1.5:9444", "example.com:9444"} {
		c.Server.AdminListen = bad
		if err := c.ValidateFor(ModeServer, dir); !errors.Is(err, ErrConfigMismatch) {
			t.Fatalf("非回环 %q 必须拒启，实际 %v", bad, err)
		}
	}
}
