package devicecheck

import (
	"os"
	"path/filepath"
	"testing"
)

func TestCollectRefusesMissingLock(t *testing.T) {
	dir := t.TempDir()
	if _, err := Collect(dir, "server", "v0.1.001", "self"); err == nil {
		t.Fatal("缺锁文件时自检必须失败（自检用来拦下「跑错目录」）")
	}
}

func TestCollectAndSaveInventory(t *testing.T) {
	dir := t.TempDir()
	for _, sub := range []string{"data", "keys", "logs", filepath.Join("device", "inventory")} {
		if err := os.MkdirAll(filepath.Join(dir, sub), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(dir, "server.lock"), []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	inv, err := Collect(dir, "server", "v0.1.001", "self")
	if err != nil {
		t.Fatalf("自检应通过: %v", err)
	}
	if inv.Mode != "server" || inv.Schema != Schema {
		t.Fatalf("清单形态或版本不对: %+v", inv)
	}
	path, err := Save(dir, inv)
	if err != nil {
		t.Fatalf("清单保存应成功: %v", err)
	}
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("清单文件不存在: %v", err)
	}
	latest := filepath.Join(dir, "device", "inventory", "latest.json")
	raw, err := os.ReadFile(latest)
	if err != nil {
		t.Fatalf("latest.json 未更新: %v", err)
	}
	if len(raw) == 0 {
		t.Fatal("latest.json 为空")
	}
}
