package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestResolveWorkdirRejectsRemote 覆盖 P1-11：远程盘上的数据根必须拒启。
func TestResolveWorkdirRejectsRemote(t *testing.T) {
	if _, err := ResolveWorkdir(ModeServer, `\\server\share\hh`); err == nil {
		t.Fatal("UNC 路径必须拒")
	}
	if _, err := ResolveWorkdir(ModeServer, "/net/share/hh"); err == nil && IsRemotePath("/net/share/hh") {
		t.Fatal("网络挂载前缀必须拒")
	}
	dir := t.TempDir()
	got, err := ResolveWorkdir(ModeServer, dir)
	if err != nil {
		t.Fatalf("本地目录应通过: %v", err)
	}
	if !strings.HasSuffix(got, filepath.Base(dir)) {
		t.Fatalf("返回值应是绝对路径，实得 %s", got)
	}
}

// TestSaveIsDurableAndClean 覆盖 P1-9：落盘后内容可读、临时文件不留。
func TestSaveIsDurableAndClean(t *testing.T) {
	dir := t.TempDir()
	cfg := Default(dir, ModeServer, "", "")
	if err := Save(dir, cfg); err != nil {
		t.Fatalf("落盘失败: %v", err)
	}
	raw, err := os.ReadFile(filepath.Join(dir, FileName))
	if err != nil {
		t.Fatalf("读回失败: %v", err)
	}
	if len(raw) == 0 || raw[len(raw)-1] != '\n' {
		t.Fatalf("落盘内容应以换行结尾: %q", string(raw))
	}
	if _, err := os.Stat(filepath.Join(dir, FileName+".tmp")); !os.IsNotExist(err) {
		t.Fatal("临时文件不应残留")
	}
}
