package devicecheck

import "os"

// syncDir 在 Unix 上对目录 fsync；Windows 上目录句柄不可 Flush，返回错误由调用方降级处理。
func syncDir(dir string) error {
	f, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer f.Close()
	return f.Sync()
}
