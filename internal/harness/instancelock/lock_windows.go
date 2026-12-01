//go:build windows

package instancelock

import (
	"errors"
	"os"
	"syscall"
)

// 共享冲突与拒绝访问是本平台「已被占用」的两种表现，与 Unix 的 EAGAIN 对位。
const (
	errSharingViolation = syscall.Errno(32)
	errAccessDenied     = syscall.Errno(5)
)

// openExclusive 以共享模式 0 打开锁文件：第二个进程拿不到句柄，
// 失败码是 ERROR_SHARING_VIOLATION（32），不是 Unix 风格的 EAGAIN。
func openExclusive(path string) (*os.File, error) {
	p, err := syscall.UTF16PtrFromString(path)
	if err != nil {
		return nil, err
	}
	h, err := syscall.CreateFile(p,
		syscall.GENERIC_READ|syscall.GENERIC_WRITE, 0, nil,
		syscall.OPEN_EXISTING, syscall.FILE_ATTRIBUTE_NORMAL, 0)
	if err != nil {
		if errors.Is(err, errSharingViolation) || errors.Is(err, errAccessDenied) {
			return nil, ErrAlreadyLocked
		}
		return nil, err
	}
	return os.NewFile(uintptr(h), path), nil
}

func closeExclusive(f *os.File) error { return f.Close() }

// entityMatches 比对卷序列号与文件索引：重命名或替换后索引会变。
func entityMatches(f *os.File, path string) (bool, error) {
	var held syscall.ByHandleFileInformation
	if err := syscall.GetFileInformationByHandle(syscall.Handle(f.Fd()), &held); err != nil {
		return false, err
	}
	p, err := syscall.UTF16PtrFromString(path)
	if err != nil {
		return false, err
	}
	h, err := syscall.CreateFile(p, 0,
		syscall.FILE_SHARE_READ|syscall.FILE_SHARE_WRITE|syscall.FILE_SHARE_DELETE,
		nil, syscall.OPEN_EXISTING, syscall.FILE_FLAG_BACKUP_SEMANTICS, 0)
	if err != nil {
		return false, err
	}
	defer syscall.CloseHandle(h)
	var now syscall.ByHandleFileInformation
	if err := syscall.GetFileInformationByHandle(h, &now); err != nil {
		return false, err
	}
	return held.VolumeSerialNumber == now.VolumeSerialNumber &&
		held.FileIndexHigh == now.FileIndexHigh &&
		held.FileIndexLow == now.FileIndexLow, nil
}
