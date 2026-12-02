// backup.go 是 `hornetharness backup`：离线快照 + 清单 + 保留。
//
// 为什么是"离线"：本子命令先独占 server.lock，拿不到说明 Server 在跑，直接拒绝。
// 运行中协调备份（暂停接入 → 排空 → Sync → 快照 → 恢复接入）是 app 装配层的事，
// 属 T-4-007 的下一增量；这里先把"快照本身可信"立住——没有可信快照，协调层跑得再顺也没意义。
package main

import (
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/jakylee/hornet-harness-plus/internal/harness/backup"
	"github.com/jakylee/hornet-harness-plus/internal/harness/config"
	"github.com/jakylee/hornet-harness-plus/internal/harness/instancelock"
)

func runBackup(args []string) int {
	fs := flag.NewFlagSet("backup", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	workdir := fs.String("workdir", "", "Server 工作目录（缺省 ~/.hornetharness/server）")
	to := fs.String("to", "", "备份根目录：不得在数据目录内、不得是远程盘")
	keep := fs.Int("keep", 3, "保留最近几份（只清理 backup-* 子目录）")
	if err := fs.Parse(args); err != nil {
		return exitUsage
	}
	if *to == "" {
		fmt.Fprintln(os.Stderr, "hornetharness backup: 必须给 --to（备份根目录）")
		return exitUsage
	}
	wd, err := config.ResolveWorkdir(config.ModeServer, *workdir)
	if err != nil {
		fmt.Fprintf(os.Stderr, "hornetharness backup: %v\n", err)
		return exitRefused
	}
	cfg, err := config.Load(wd)
	if err != nil {
		fmt.Fprintf(os.Stderr, "hornetharness backup: %v\n", err)
		return exitRefused
	}
	if cfg.Server == nil {
		fmt.Fprintln(os.Stderr, "hornetharness backup: 工作目录不是 Server 形态")
		return exitRefused
	}

	// 独占锁：拿不到就是 Server 在跑。离线快照的边界写在这里，不靠"看起来没进程"。
	lock, err := instancelock.Acquire(filepath.Join(wd, config.LockServer))
	if err != nil {
		fmt.Fprintf(os.Stderr, "hornetharness backup: Server 正在运行（%v）；离线备份要求先停止 Server\n", err)
		return exitAlreadyRun
	}
	defer lock.Release()

	root, err := filepath.Abs(*to)
	if err != nil {
		fmt.Fprintf(os.Stderr, "hornetharness backup: %v\n", err)
		return exitUsage
	}
	name := "backup-" + time.Now().Format("20060102T150405")
	dst := filepath.Join(root, name)
	m, err := backup.Snapshot(cfg.Server.Admin.Data, dst, backup.Options{Version: version})
	if err != nil {
		fmt.Fprintf(os.Stderr, "hornetharness backup: %v\n", err)
		return exitRefused
	}
	bytes := int64(0)
	for _, f := range m.Files {
		bytes += f.Size
	}
	fmt.Printf("已发布备份 %s（%d 文件 / %d 字节 / meter %d 行 / 清单 %s）\n",
		name, len(m.Files), bytes, m.MeterEntries, filepath.Join(dst, "manifest.json"))

	removed, err := backup.Prune(root, *keep)
	if err != nil {
		fmt.Fprintf(os.Stderr, "hornetharness backup: 保留策略失败：%v\n", err)
		return exitRefused
	}
	if len(removed) > 0 {
		fmt.Printf("按保留 %d 份清理：%v\n", *keep, removed)
	}
	return exitOK
}
