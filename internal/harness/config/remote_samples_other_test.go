//go:build !windows

package config

// remoteSamples 是非 Windows 上会被判定为远程的样本：显式网络挂载前缀。
// 不用 UNC 样本：`\\server\share` 在 Linux 上只是一个普通相对路径。
func remoteSamples() []string {
	return []string{"/net/share/hh"}
}
