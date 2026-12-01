//go:build windows

package main

import (
	"syscall"
	"unsafe"
)

const (
	movefileReplaceExisting = 0x1
	movefileWriteThrough    = 0x8
)

var procMoveFileExW = syscall.NewLazyDLL("kernel32.dll").NewProc("MoveFileExW")

// atomicRename 用 MoveFileEx + MOVEFILE_WRITE_THROUGH 完成原子替换并写入元数据。
// Windows 不支持目录 fsync（目录句柄 FlushFileBuffers 返回 Access denied），
// 因此以 WRITE_THROUGH 作为平台耐久替代。
func atomicRename(oldPath, newPath string) error {
	from, err := syscall.UTF16PtrFromString(oldPath)
	if err != nil {
		return err
	}
	to, err := syscall.UTF16PtrFromString(newPath)
	if err != nil {
		return err
	}
	r1, _, e1 := procMoveFileExW.Call(
		uintptr(unsafe.Pointer(from)),
		uintptr(unsafe.Pointer(to)),
		uintptr(movefileReplaceExisting|movefileWriteThrough),
	)
	if r1 == 0 {
		if e1 != syscall.Errno(0) {
			return e1
		}
		return syscall.EINVAL
	}
	return nil
}

func afterRenameSync(dir string) (string, error) {
	return "movefile_write_through", nil
}
