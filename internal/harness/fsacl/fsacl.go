// Package fsacl 给工作目录与实例锁设置 Windows 显式 DACL（受保护、不继承父目录）。
//
// 为什么要显式 DACL（`docs/ops/stage2-exit-evidence.md` §四 的遗留）：
// 阶段 2 的结论是「独占句柄 + 目录 0700 + 锁文件 0600」组合达成同等效果。这条在 Unix 上
// 成立（mode 就是权限），在 Windows 上**不成立**：`os.Chmod` 只翻只读属性，0700/0600
// 落不到 ACL 上，实际生效的是从父目录继承来的 ACE。写用户目录时继承链恰好只给本人，
// 换到 `C:\ProgramData` 或服务账户场景，继承来的可能是「Authenticated Users 可读」。
//
// 因此这里显式把 DACL 换成「受保护 + 三条显式 ACE」：当前用户、SYSTEM、Administrators
// 完全控制，其他一律不给，并切断继承（`P` 标志 + `PROTECTED_DACL_SECURITY_INFORMATION`）。
//
// 为什么不用 `golang.org/x/sys`（T-3-002 的依赖裁决）：需要的三个调用
// （`ConvertStringSecurityDescriptorToSecurityDescriptorW`、`SetFileSecurityW`、
// `GetFileSecurityW`）都是 advapi32 的老接口，标准库 `syscall` 的 `NewLazyDLL` 足以
// 直连；为此引入一个新依赖，等于把「零外部依赖」的复制区与供应链面都换掉，收益不抵成本。
// 裁决记录见《项目规划方案》§19 `D-17`。
package fsacl

// Grants 是一次硬化之后的授权摘要（供日志与门禁断言用）。
type Grants struct {
	// Path 是对象路径。
	Path string
	// SIDs 是 DACL 里允许的 SID 列表（含当前用户、SYSTEM、Administrators）。
	SIDs []string
	// Protected 表示 DACL 已切断继承。
	Protected bool
}

// HardenDir 给目录设显式受保护 DACL（继承给子对象）。
func HardenDir(path string) (Grants, error) { return harden(path, true) }

// HardenFile 给文件设显式受保护 DACL（不设继承位：文件没有子对象）。
func HardenFile(path string) (Grants, error) { return harden(path, false) }
