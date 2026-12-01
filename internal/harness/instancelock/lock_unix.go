//go:build !windows

package instancelock

import (
	"errors"
	"os"
	"syscall"
)

func openExclusive(path string) (*os.File, error) {
	f, err := os.OpenFile(path, os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		// best-effort: 清理路径，失败不影响本次语义
		_ = f.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) || errors.Is(err, syscall.EAGAIN) {
			return nil, ErrAlreadyLocked
		}
		return nil, err
	}
	return f, nil
}

func closeExclusive(f *os.File) error {
	// best-effort: 进程退出前的解锁，失败不影响关闭
	_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
	return f.Close()
}

// entityMatches 比对句柄与路径的 dev/ino。Unix 允许重命名已打开文件，
// 只看路径会把「被换掉的锁文件」当成同一把锁。
func entityMatches(f *os.File, path string) (bool, error) {
	fi, err := f.Stat()
	if err != nil {
		return false, err
	}
	pi, err := os.Stat(path)
	if err != nil {
		return false, err
	}
	fs, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		return false, errors.New("无法读取句柄的设备号与索引")
	}
	ps, ok := pi.Sys().(*syscall.Stat_t)
	if !ok {
		return false, errors.New("无法读取路径的设备号与索引")
	}
	return fs.Dev == ps.Dev && fs.Ino == ps.Ino, nil
}
