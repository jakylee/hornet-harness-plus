package config

import (
	"errors"
	"strings"
	"syscall"
	"unsafe"
)

// ErrRemotePath 表示数据根落到了远程盘（UNC 或网络映射盘）。
var ErrRemotePath = errors.New("config: 数据根不能放在远程盘")

var (
	kernel32       = syscall.NewLazyDLL("kernel32.dll")
	procDriveTypeW = kernel32.NewProc("GetDriveTypeW")
)

const driveRemote = 4 // DRIVE_REMOTE

// IsRemotePath 判断路径是否落在远程盘上。
//
// 为什么按盘类型判而不是按字符串前缀：映射盘（`Z:\…`）看着和本地盘一模一样，
// 只有问系统才知道它在网上；而 UNC（`\\server\share`）连盘符都没有。
func IsRemotePath(path string) bool {
	if strings.HasPrefix(path, `\\`) {
		return true
	}
	if len(path) < 2 || path[1] != ':' {
		return false
	}
	root := path[:3] // 形如 `C:\`，GetDriveTypeW 要的是根
	p, err := syscall.UTF16PtrFromString(root)
	if err != nil {
		return false
	}
	t, _, _ := procDriveTypeW.Call(uintptr(unsafe.Pointer(p)))
	return int(t) == driveRemote
}
