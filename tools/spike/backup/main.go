// Command backup 是阶段 0 的 1 GB 静默备份 / 恢复吞吐 spike（S-04、G-06）。
//
// 它只测数据面：写入 1 GB 源文件并 fsync，复制到目标并 fsync，边复制边算
// SHA-256，最后给出耗时与吞吐。备份暂停窗口、manifest 与外部目标不在本 spike。
//
// 运行：go run ./tools/spike/backup/main.go
//
//	go run ./tools/spike/backup/main.go -size 268435456   # 256 MB
package main

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"time"
)

func main() {
	size := flag.Int64("size", 1<<30, "源文件字节数，默认 1 GiB")
	flag.Parse()

	dir, err := os.MkdirTemp("", "hornet-backup-*")
	if err != nil {
		fatal("创建临时目录失败: %v", err)
	}
	defer os.RemoveAll(dir)

	src := filepath.Join(dir, "source.bin")
	dst := filepath.Join(dir, "restore.bin")

	writeStart := time.Now()
	srcHash, err := writeFile(src, *size)
	if err != nil {
		fatal("写源文件失败: %v", err)
	}
	writeDur := time.Since(writeStart)

	copyStart := time.Now()
	dstHash, err := copyFile(src, dst)
	if err != nil {
		fatal("复制失败: %v", err)
	}
	copyDur := time.Since(copyStart)

	bytes := float64(*size)
	mib := bytes / (1024 * 1024)
	throughput := mib / copyDur.Seconds()

	enc := json.NewEncoder(os.Stdout)
	enc.SetIndent("", "  ")
	_ = enc.Encode(map[string]any{
		"spike":              "backup",
		"refs":               []string{"S-04", "G-06"},
		"size_bytes":         *size,
		"write_seconds":      round3(writeDur.Seconds()),
		"copy_seconds":       round3(copyDur.Seconds()),
		"copy_mib_per_sec":   round3(throughput),
		"source_sha256":      srcHash,
		"restore_sha256":     dstHash,
		"hashes_match":       srcHash == dstHash,
		"pause_window_proxy": round3(copyDur.Seconds()),
	})
	if srcHash != dstHash {
		os.Exit(1)
	}
}

func writeFile(path string, size int64) (string, error) {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	buf := make([]byte, 1<<20)
	var written int64
	for written < size {
		n := int64(len(buf))
		if size-written < n {
			n = size - written
		}
		if _, err := f.Write(buf[:n]); err != nil {
			return "", err
		}
		h.Write(buf[:n])
		written += n
	}
	if err := f.Sync(); err != nil {
		return "", err
	}
	return "sha256:" + hex.EncodeToString(h.Sum(nil)), nil
}

func copyFile(src, dst string) (string, error) {
	in, err := os.Open(src)
	if err != nil {
		return "", err
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return "", err
	}
	h := sha256.New()
	if _, err := io.Copy(io.MultiWriter(out, h), in); err != nil {
		_ = out.Close()
		return "", err
	}
	if err := out.Sync(); err != nil {
		_ = out.Close()
		return "", err
	}
	if err := out.Close(); err != nil {
		return "", err
	}
	return "sha256:" + hex.EncodeToString(h.Sum(nil)), nil
}

func round3(v float64) float64 {
	return float64(int64(v*1000+0.5)) / 1000
}

func fatal(format string, args ...any) {
	fmt.Fprintf(os.Stderr, format+"\n", args...)
	os.Exit(2)
}
