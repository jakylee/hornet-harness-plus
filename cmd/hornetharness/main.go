// Command hornetharness 是唯一入口：同一二进制按启动参数装配成 Server 或 Client，
// 不存在第二个二进制，也不存在运行期切换形态（规划 §1.2、§6.1）。
//
// 本文件只负责参数、启动顺序与退出码；装配细节在 internal/harness 下。
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"

	"github.com/jakylee/hornet-harness-plus/internal/basecopy/l2/wire"
	"github.com/jakylee/hornet-harness-plus/internal/harness/app"
	"github.com/jakylee/hornet-harness-plus/internal/harness/clientrt"
	"github.com/jakylee/hornet-harness-plus/internal/harness/config"
	"github.com/jakylee/hornet-harness-plus/internal/harness/devicecheck"
	"github.com/jakylee/hornet-harness-plus/internal/harness/instancelock"
)

// 退出码是契约的一部分：脚本与 SCM 靠它判断「该修配置」还是「该等」。
const (
	exitOK          = 0
	exitUsage       = 2
	exitRefused     = 3
	exitAlreadyRun  = 4
	exitNotWiredYet = 5
)

func main() {
	if len(os.Args) < 2 {
		usage(os.Stderr)
		os.Exit(exitUsage)
	}
	var code int
	switch os.Args[1] {
	case "init":
		code = runInit(os.Args[2:])
	case "run":
		code = runRun(os.Args[2:])
	case "enroll":
		code = runEnroll(os.Args[2:])
	case "status":
		code = runStatus(os.Args[2:])
	case "backup":
		code = runBackup(os.Args[2:])
	case "version", "-v", "--version":
		fmt.Printf("hornetharness %s（协议 %s）\n", version, wire.ProtoVersion)
		code = exitOK
	case "help", "-h", "--help":
		usage(os.Stdout)
		code = exitOK
	default:
		fmt.Fprintf(os.Stderr, "hornetharness: 未知子命令 %q\n", os.Args[1])
		usage(os.Stderr)
		code = exitUsage
	}
	os.Exit(code)
}

func usage(w io.Writer) {
	fmt.Fprint(w, `hornetharness — 同一个二进制，两种形态

用法：
  hornetharness init   [--server|--hub] [--workdir PATH] [--repo PATH] [--closure ID]
  hornetharness run    [--server|--hub] [--workdir PATH] [--text TEXT]
  hornetharness status [--server|--hub] [--workdir PATH]
  hornetharness backup --to DIR [--workdir PATH] [--keep N]
  hornetharness version

形态只由启动参数决定：带 --server（--hub 同义）即 Server，不带即 Client。
工作目录缺省：Server 为 ~/.hornetharness/server，Client 为 ~/.hornetharness/client。
run 不创建目录或锁文件，缺失即拒启并提示先执行 init。

backup 是离线快照：先独占 server.lock，Server 在跑即拒（退出码 4）。
退出码：0 正常；2 用法错误；3 拒启（配置/布局/自检）；4 实例锁被占用；5 装配未接线。
`)
}

// flags 是三个子命令共用的参数集合。一次 Parse 解析完整参数：
// 分两次解析会让后注册的旗标被前一次报成「未定义」。
type flags struct {
	server  bool
	hub     bool
	workdir string
	repo    string
	closure string
	text    string
	// durable 让 Client 以持久队列常驻（F-04）：入队 → 常驻收发 → 按信号收工。
	durable bool
}

func parse(args []string) (*flags, error) {
	f := &flags{}
	fs := flag.NewFlagSet("hornetharness", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	fs.BoolVar(&f.server, "server", false, "以 Server 形态启动")
	fs.BoolVar(&f.hub, "hub", false, "同 --server")
	fs.StringVar(&f.workdir, "workdir", "", "工作目录（缺省按形态取）")
	fs.StringVar(&f.repo, "repo", "", "仓库根（Server 装载闭包用）")
	fs.StringVar(&f.closure, "closure", "", "闭包 id（Server init 必填）")
	fs.StringVar(&f.text, "text", "", "Client 形态：echo 回合正文")
	fs.BoolVar(&f.durable, "durable", false, "Client 形态：以持久队列常驻（F-04），Ctrl-C 收工")
	if err := fs.Parse(args); err != nil {
		return nil, err
	}
	return f, nil
}

func (f *flags) mode() string {
	if f.server || f.hub {
		return config.ModeServer
	}
	return config.ModeClient
}

func runInit(args []string) int {
	f, err := parse(args)
	if err != nil {
		return exitUsage
	}
	mode := f.mode()
	dir, err := config.ResolveWorkdir(mode, f.workdir)
	if err != nil {
		return fail(exitRefused, err)
	}
	if mode == config.ModeServer && f.closure == "" {
		return fail(exitUsage, errors.New("init --server 需要 --closure <id>（闭包是 Server 的必填输入）"))
	}
	repo := f.repo
	if repo == "" {
		repo, err = os.Getwd()
		if err != nil {
			return fail(exitRefused, err)
		}
	}
	if err := config.Init(dir, mode, config.Default(dir, mode, repo, f.closure)); err != nil {
		return fail(exitRefused, err)
	}
	fmt.Printf("init: 形态 %s，工作目录 %s\n", mode, dir)
	if mode == config.ModeClient {
		fmt.Println("下一步：把 Server 端签发的设备 bundle 路径写进 config.json 的 bundle_path，并填 hub_addr / hub_fp")
	} else {
		fmt.Println("下一步：核对 config.json 的监听地址，再执行 hornetharness run --server")
	}
	return exitOK
}

// runRun 严格按 F-01 的顺序执行：布局 → 配置与形态一致性 → 自检与清单 → 实例锁 → 装配。
// 任何一步失败都不产生 listener、不写业务数据。
func runRun(args []string) int {
	f, err := parse(args)
	if err != nil {
		return exitUsage
	}
	mode := f.mode()
	dir, err := config.ResolveWorkdir(mode, f.workdir)
	if err != nil {
		return fail(exitRefused, err)
	}
	if err := config.CheckReady(dir, mode); err != nil {
		return fail(exitRefused, fmt.Errorf("%w（%s）", err, dir))
	}
	cfg, err := config.Load(dir)
	if err != nil {
		return fail(exitRefused, err)
	}
	if err := cfg.ValidateFor(mode, dir); err != nil {
		return fail(exitRefused, err)
	}
	self, err := os.Executable()
	if err != nil {
		self = os.Args[0]
	}
	inv, err := devicecheck.Collect(dir, mode, version, self)
	if err != nil {
		return fail(exitRefused, err)
	}
	invPath, err := devicecheck.Save(dir, inv)
	if err != nil {
		return fail(exitRefused, err)
	}
	fmt.Printf("自检通过，清单 %s\n", invPath)
	lock, err := instancelock.Acquire(filepath.Join(dir, config.LockName(mode)))
	if err != nil {
		if errors.Is(err, instancelock.ErrAlreadyLocked) {
			return fail(exitAlreadyRun, err)
		}
		return fail(exitRefused, err)
	}
	defer func() { _ = lock.Release() }()
	if err := lock.Verify(); err != nil {
		return fail(exitRefused, err)
	}
	fmt.Printf("实例锁 %s\n", lock.Path())
	if mode == config.ModeServer {
		ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
		defer stop()
		if err := app.RunServer(ctx, cfg, version, os.Stdout); err != nil {
			return fail(exitRefused, err)
		}
		return exitOK
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	// F-04：持久队列形态。队列目录固定在工作目录下的 outbox（与 status 读同一份）。
	if f.durable {
		q, err := clientrt.Open(filepath.Join(dir, "outbox"), clientrt.DefaultCapacity)
		if err != nil {
			return fail(exitRefused, fmt.Errorf("打开 outbox 失败: %w", err))
		}
		if err := app.RunClientDurable(ctx.Done(), cfg, q, f.text, os.Stdout); err != nil {
			return fail(exitRefused, err)
		}
		return exitOK
	}
	if err := app.RunClient(cfg, f.text, os.Stdout); err != nil {
		return fail(exitRefused, err)
	}
	return exitOK
}

func runStatus(args []string) int {
	f, err := parse(args)
	if err != nil {
		return exitUsage
	}
	mode := f.mode()
	dir, err := config.ResolveWorkdir(mode, f.workdir)
	if err != nil {
		return fail(exitRefused, err)
	}
	fmt.Printf("形态 %s\nworkdir %s\n", mode, dir)
	if err := config.CheckReady(dir, mode); err != nil {
		return fail(exitRefused, err)
	}
	cfg, err := config.Load(dir)
	if err != nil {
		return fail(exitRefused, err)
	}
	if mode == config.ModeServer && cfg.Server != nil {
		fmt.Printf("hub_listen %s\nadmin_listen %s\nclosure %s\n",
			cfg.Server.Admin.Listen, cfg.Server.AdminListen, cfg.Server.Admin.ClosureID)
	}
	if mode == config.ModeClient && cfg.Client != nil {
		fmt.Printf("hub_addr %s\nhub_fp %s\n", cfg.Client.HubAddr, cfg.Client.HubFP)
		// 只读快照：status 不建目录、不取锁、不改队列（阶段 2 的「管理面只读」口径）。
		snap, err := clientrt.Peek(cfg.Client.OutboxDir)
		if err != nil {
			return fail(exitRefused, err)
		}
		fmt.Printf("run_id %s\nnext_seq %d\noutbox_pending %d\noutbox_no_auto_replay %d\noutbox_body_missing %d\n",
			snap.RunID, snap.NextSeq, snap.Pending, snap.NoAutoReplay, snap.BodyMissing)
	}
	return exitOK
}

func fail(code int, err error) int {
	fmt.Fprintf(os.Stderr, "hornetharness: %v\n", err)
	return code
}

// enrollFlags 是 enroll 自己的参数集：它同时操作两个工作目录（Server 侧签发、Client 侧接收）。
type enrollFlags struct {
	workdir       string
	clientWorkdir string
	name          string
}

func parseEnroll(args []string) (*enrollFlags, error) {
	f := &enrollFlags{}
	fs := flag.NewFlagSet("hornetharness enroll", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	fs.StringVar(&f.workdir, "workdir", "", "Server 工作目录（签发方）")
	fs.StringVar(&f.clientWorkdir, "client-workdir", "", "Client 工作目录（接收方）")
	fs.StringVar(&f.name, "name", "", "设备名（日志与注册表靠它认人）")
	if err := fs.Parse(args); err != nil {
		return nil, err
	}
	if f.name == "" {
		return nil, errors.New("enroll 需要 --name")
	}
	if f.clientWorkdir == "" {
		return nil, errors.New("enroll 需要 --client-workdir")
	}
	return f, nil
}
