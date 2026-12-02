//go:build !windows

package config

import (
	"errors"
	"strings"
)

// ErrRemotePath 表示数据根落到了远程挂载（非本地文件系统）。
var ErrRemotePath = errors.New("config: 数据根不能放在远程盘")

// IsRemotePath 在非 Windows 上只识别显式的网络挂载前缀。
//
// 不用 `statfs` 判类型：容器与 CI 里的 overlay/tmpfs 会被一律判成"非本地"，
// 那会让测试环境全红，而真正的网络盘在 Linux 上通常是 `/mnt`、`/net` 这类显式挂载前缀。
func IsRemotePath(path string) bool {
	remote := []string{"/net/", "/smb/", "/cifs/", "/nfs/"}
	for _, p := range remote {
		if strings.HasPrefix(path, p) {
			return true
		}
	}
	return false
}
