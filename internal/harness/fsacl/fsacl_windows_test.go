//go:build windows

package fsacl

import (
	"os"
	"path/filepath"
	"testing"
)

// mustUserSID 取当前测试进程的用户 SID（用例要断言它在 DACL 里）。
func mustUserSID(t *testing.T) string {
	t.Helper()
	sid, err := CurrentUserSID()
	if err != nil {
		t.Fatalf("取当前用户 SID: %v", err)
	}
	return sid
}

func TestHardenDirSetsProtectedDACL(t *testing.T) {
	me := mustUserSID(t)
	dir := filepath.Join(t.TempDir(), "server")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatalf("建目录: %v", err)
	}
	g, err := HardenDir(dir)
	if err != nil {
		t.Fatalf("硬目录失败: %v", err)
	}
	if !g.Protected {
		t.Fatalf("返回结果未标记为受保护")
	}
	protected, aces, err := Inspect(dir)
	if err != nil {
		t.Fatalf("读回 DACL 失败: %v", err)
	}
	if !protected {
		t.Fatalf("目录 DACL 未标记受保护（继承没切断）")
	}
	for _, sid := range []string{me, systemSID, adminsSID} {
		if !hasAllow(aces, sid) {
			t.Fatalf("DACL 缺 %s 的允许 ACE，实得 %+v", sid, aces)
		}
	}
	// 受保护的 DACL 里不该再出现「所有人」这类宽 ACE。
	for _, a := range aces {
		if a.SID == "S-1-1-0" || a.SID == "S-1-5-11" {
			t.Fatalf("DACL 仍对宽群体开放: %+v", a)
		}
	}
}

func TestHardenFileSetsProtectedDACL(t *testing.T) {
	me := mustUserSID(t)
	path := filepath.Join(t.TempDir(), "server.lock")
	if err := os.WriteFile(path, []byte("{}"), 0o600); err != nil {
		t.Fatalf("建文件: %v", err)
	}
	if _, err := HardenFile(path); err != nil {
		t.Fatalf("硬文件失败: %v", err)
	}
	protected, aces, err := Inspect(path)
	if err != nil {
		t.Fatalf("读回 DACL 失败: %v", err)
	}
	if !protected {
		t.Fatalf("文件 DACL 未标记受保护")
	}
	for _, sid := range []string{me, systemSID, adminsSID} {
		if !hasAllow(aces, sid) {
			t.Fatalf("DACL 缺 %s 的允许 ACE，实得 %+v", sid, aces)
		}
	}
}

// 子对象必须继承：目录上的 OI/CI 不是为了自己，是为了之后建的 data/keys/日志。
func TestHardenDirIsInheritedByChildren(t *testing.T) {
	me := mustUserSID(t)
	dir := filepath.Join(t.TempDir(), "data")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatalf("建目录: %v", err)
	}
	if _, err := HardenDir(dir); err != nil {
		t.Fatalf("硬目录失败: %v", err)
	}
	child := filepath.Join(dir, "audit.ndjson")
	if err := os.WriteFile(child, []byte("{}\n"), 0o600); err != nil {
		t.Fatalf("建子文件: %v", err)
	}
	// 子对象继承来的是「非受保护」的 DACL（继承位来自父级 ACE），但主体必须一致。
	_, aces, err := Inspect(child)
	if err != nil {
		t.Fatalf("读子文件 DACL: %v", err)
	}
	if !hasAllow(aces, me) || !hasAllow(aces, systemSID) {
		t.Fatalf("子文件没继承到父目录的 ACE: %+v", aces)
	}
}

func TestHardenIsIdempotent(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "again")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatalf("建目录: %v", err)
	}
	if _, err := HardenDir(dir); err != nil {
		t.Fatalf("首轮硬目录失败: %v", err)
	}
	if _, err := HardenDir(dir); err != nil {
		t.Fatalf("第二轮硬目录失败（必须幂等，init 会重跑）: %v", err)
	}
	protected, aces, err := Inspect(dir)
	if err != nil || !protected {
		t.Fatalf("第二轮后 DACL 异常: protected=%v err=%v", protected, err)
	}
	if len(aces) != 3 {
		t.Fatalf("ACE 条数应恒为 3（重复加固不应累加），实得 %d: %+v", len(aces), aces)
	}
}

func TestInspectMissingPathFails(t *testing.T) {
	if _, _, err := Inspect(filepath.Join(t.TempDir(), "nope")); err == nil {
		t.Fatalf("不存在的路径应报错（否则「读了但没读到」会被当成通过）")
	}
}
