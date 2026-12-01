//go:build !windows

package hubsvc

import (
	"errors"
	"fmt"
	"os"
	"syscall"
)

// openLocked 用 `flock(LOCK_EX|LOCK_NB)` 取得排他锁；进程退出（含崩溃）由内核释放。
//
// 返回 `ErrAlreadyRunning` 表示锁被另一个进程（或同进程另一 fd）持有；
// 返回 `ErrLockUnsupported` 表示该文件系统不支持锁（如部分网络文件系统），
// 此时不退回 PID 探测——判不了活就拒，是 `decisions.md#D-124` 的口径。
func openLocked(path string) (*os.File, error) {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrLockUnsupported, err)
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		_ = f.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) || errors.Is(err, syscall.EAGAIN) {
			return nil, ErrAlreadyRunning
		}
		// ENOLCK/ENOTSUP：文件系统不支持锁。
		if errors.Is(err, syscall.ENOLCK) || errors.Is(err, syscall.ENOTSUP) {
			return nil, fmt.Errorf("%w: %v", ErrLockUnsupported, err)
		}
		return nil, fmt.Errorf("%w: flock 失败: %v", ErrLockUnsupported, err)
	}
	return f, nil
}
