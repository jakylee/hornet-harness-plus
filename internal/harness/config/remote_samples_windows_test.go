//go:build windows

package config

// remoteSamples 是 Windows 上会被判定为远程的样本：UNC 与网络映射盘。
func remoteSamples() []string {
	return []string{`\\server\share\hh`}
}
