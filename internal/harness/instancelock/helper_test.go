package instancelock

import "os"

// writeFile 建立空锁文件：init 只建文件，锁由 Acquire 取。
func writeFile(path string) error {
	return os.WriteFile(path, []byte("{}"), 0o600)
}
