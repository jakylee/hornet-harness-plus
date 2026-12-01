//go:build windows

package hubsvc

import (
	"fmt"
	"os"
	"syscall"
)

// Windows 错误码：文件被另一句柄以不共享方式打开。
const (
	errSharingViolation = syscall.Errno(32)
	errLockViolation    = syscall.Errno(33)
)

// openLocked 用"独占句柄"取得排他锁：`dwShareMode = 0` 表示任何其它打开都会失败。
//
// 与 `flock` 的等价点：句柄随进程退出被系统关闭，锁随之释放，因此崩溃不需要
// 人工删锁。与 `flock` 的差别：锁是"文件不可再被打开"，所以占锁期间**读不到**
// 文件内容（`Holder` 可能为空），拒绝启动时仍不编造持有者。
func openLocked(path string) (*os.File, error) {
	name, err := syscall.UTF16PtrFromString(path)
	if err != nil {
		return nil, fmt.Errorf("%w: 路径非法: %v", ErrLockUnsupported, err)
	}
	h, err := syscall.CreateFile(
		name,
		syscall.GENERIC_READ|syscall.GENERIC_WRITE,
		0, // 不共享：第二个 CreateFile 必失败
		nil,
		syscall.OPEN_ALWAYS,
		syscall.FILE_ATTRIBUTE_NORMAL,
		0,
	)
	if err != nil {
		if err == errSharingViolation || err == errLockViolation {
			return nil, ErrAlreadyRunning
		}
		return nil, fmt.Errorf("%w: CreateFile 失败: %v", ErrLockUnsupported, err)
	}
	return os.NewFile(uintptr(h), path), nil
}
