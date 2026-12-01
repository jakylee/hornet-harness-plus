//go:build !windows

package fsacl

import "testing"

// 非 Windows 上权限由 mode 表达，硬化是空操作；但接口必须仍然可用，
// 否则装配点要按平台分叉，判据会跟着分叉。
func TestHardenIsNoopOutsideWindows(t *testing.T) {
	g, err := HardenDir("/tmp/whatever")
	if err != nil || !g.Protected {
		t.Fatalf("目录硬化应为空操作: %+v %v", g, err)
	}
	g, err = HardenFile("/tmp/whatever.lock")
	if err != nil || !g.Protected {
		t.Fatalf("文件硬化应为空操作: %+v %v", g, err)
	}
}
