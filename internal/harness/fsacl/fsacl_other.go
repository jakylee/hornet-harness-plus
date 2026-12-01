//go:build !windows

package fsacl

// 非 Windows 上不需要显式 ACL：`0700` / `0600` 就是权限本身，布局与实例锁已经按它建。
// 这里保留同签名的空实现，让装配点与判据在两侧长得一样（判据分叉比实现分叉更危险）。

// HardenDir 在非 Windows 上是空操作。
func HardenDir(path string) (Grants, error) {
	return Grants{Path: path, Protected: true}, nil
}

// HardenFile 在非 Windows 上是空操作。
func HardenFile(path string) (Grants, error) {
	return Grants{Path: path, Protected: true}, nil
}

// Inspect 在非 Windows 上不提供 ACL 视图（权限由 mode 表达）。
func Inspect(path string) (bool, []ACE, error) {
	return true, nil, nil
}
