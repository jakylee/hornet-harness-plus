//go:build !windows

package main

import "os"

func atomicRename(oldPath, newPath string) error {
	return os.Rename(oldPath, newPath)
}

func afterRenameSync(dir string) (string, error) {
	return "dir_fsync", syncDir(dir)
}

func syncDir(path string) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	return f.Sync()
}
