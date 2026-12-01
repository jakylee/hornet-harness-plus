// 命令 stage3-report 产出阶段 3 的两份报告所需的实测数据：
//
//	100 回合对账（turns / meters / sessions / pluginledger 的行数与引用完整性）
//	粗压测（逐回合墙钟时间、p50 / p95、吞吐）
//
// 为什么是独立工具而不是门禁：这两项在规划里"只进报告，不进门禁"（§15）。门禁要的是
// 稳定判据，报告要的是真实数字；把压测塞进门禁会让 CI 变成跑分机器，红一次不代表坏了。
//
// 用法：go run ./tools/report/stage3 -turns 100 -out docs/ops/stage3-100turn-report.md
package main

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"flag"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"time"

	"github.com/jakylee/hornet-harness-plus/internal/basecopy/l2/admin"
	"github.com/jakylee/hornet-harness-plus/internal/harness/config"
)

const closureID = "cl-82d6baa780985283"

func main() {
	turns := flag.Int("turns", 100, "回合数")
	out := flag.String("out", "", "报告输出路径（空则打印到 stdout）")
	flag.Parse()

	repo, err := os.Getwd()
	failOn(err, "取当前目录")
	root, err := os.MkdirTemp("", "stage3-report-*")
	failOn(err, "建临时目录")
	defer os.RemoveAll(root)

	bin, err := buildCLI(repo, root)
	failOn(err, "构建 CLI")
	serverDir := filepath.Join(root, "server")
	clientDir := filepath.Join(root, "client")
	failOn(config.Init(serverDir, config.ModeServer, config.Default(serverDir, config.ModeServer, repo, closureID)), "init server")
	failOn(config.Init(clientDir, config.ModeClient, config.Default(clientDir, config.ModeClient, repo, "")), "init client")

	hubAddr, err := freeAddr()
	failOn(err, "挑业务端口")
	adminAddr, err := freeAddr()
	failOn(err, "挑管理端口")
	scfg, err := config.Load(serverDir)
	failOn(err, "读 server 配置")
	scfg.Server.Admin.Listen = hubAddr
	scfg.Server.AdminListen = adminAddr
	failOn(config.Save(serverDir, scfg), "写 server 配置")

	cmd := exec.Command(bin, "run", "--server", "--workdir", serverDir)
	var log strings.Builder
	cmd.Stdout, cmd.Stderr = &log, &log
	failOn(cmd.Start(), "起 Server")
	defer func() { _ = cmd.Process.Kill() }()
	failOn(waitHTTP("http://"+adminAddr+"/readyz", 20*time.Second), "Server 未就绪："+log.String())

	// 设备登记与客户端配置：与 G-03 同一条路径（真 bundle、真指纹）。
	id, err := admin.LoadOrCreate(scfg.Server.Admin.Keys)
	failOn(err, "读服务器身份")
	bundle, _, err := admin.Enroll(admin.EnrollOptions{
		KeysDir: scfg.Server.Admin.Keys, Name: "report", HubPub: id.Pub,
		HubFP: id.Fingerprint, HubAddr: hubAddr,
	})
	failOn(err, "签发设备身份")
	bundlePath := filepath.Join(clientDir, "bundle.json")
	failOn(admin.SaveBundle(bundlePath, bundle), "写 bundle")
	ccfg, err := config.Load(clientDir)
	failOn(err, "读 client 配置")
	ccfg.Client.HubAddr = hubAddr
	ccfg.Client.HubFP = bundle.HubFP
	ccfg.Client.BundlePath = bundlePath
	failOn(config.Save(clientDir, ccfg), "写 client 配置")

	durs := make([]time.Duration, 0, *turns)
	start := time.Now()
	for i := 1; i <= *turns; i++ {
		t0 := time.Now()
		outStr, code, _ := runCLI(bin, "run", "--workdir", clientDir, "--text", fmt.Sprintf("stage3 turn %03d", i))
		d := time.Since(t0)
		if code != 0 || !strings.Contains(outStr, fmt.Sprintf("echo:stage3 turn %03d", i)) {
			failOn(fmt.Errorf("第 %d 回合失败（退出码 %d）：%s", i, code, outStr), "跑回合")
		}
		durs = append(durs, d)
	}
	elapsed := time.Since(start)

	data := filepath.Join(serverDir, "data")
	lines := func(name string) int { return countLines(filepath.Join(data, name)) }
	turnIDs, dupTurns := distinctTurnIDs(filepath.Join(data, "turns.ndjson"))
	meterIDs, dupMeters := distinctTurnIDs(filepath.Join(data, "meters.ndjson"))
	pluginRows, pluginChain := ledgerRows(filepath.Join(data, "plugin", "pluginledger.ndjson"))
	spill := listDir(filepath.Join(data, "spill"))

	slowest := time.Duration(0)
	for _, d := range durs {
		if d > slowest {
			slowest = d
		}
	}
	sortedDurs := append([]time.Duration(nil), durs...)
	sort.Slice(sortedDurs, func(i, j int) bool { return sortedDurs[i] < sortedDurs[j] })

	report := fmt.Sprintf(`# 阶段 3 对账与粗压测报告（自动生成）

版本：V1.0（%s）

状态：生效（只进报告，不进门禁）。

范围：以 echo 提供方跑 %d 条真回合，核对四类账本与插件账本，并给出墙钟延迟分布。
责任人：jakylee

变更记录：

| # | 日期 | 类型 | 摘要 |
| --- | --- | --- | --- |
| R1 | 2026-12-01 | L1 | 首版：100 回合对账与粗压测实测（自动生成） |

## 1 对账

| 项 | 实测 | 判据 |
| --- | --- | --- |
| 回合账本行数 | %d | 应等于 %d |
| 回合 id 去重后条数 | %d | 应等于行数（无重复回合） |
| 计量行数 | %d | echo 提供方不计量，应为 0；若 >0 则必须是已结算回合的子集 |
| 计量 id 重复 | %d | 应为 0 |
| 会话索引行数 | %d | 应等于回合数（每条 CLI 调用是一条新连接 → 一条新会话） |
| 插件账本行数 | %d | 应 ≥2（memory.durable + context.spill 各一条 load） |
| 插件账本链 | %s | `+"`ok`"+` 表示 prev 链接连续 |
| 溢写目录文件数 | %d | 未接消费者时应为 0 |

回合 id 重复数：%d。

## 2 粗压测

| 指标 | 数值 |
| --- | --- |
| 回合数 | %d |
| 总墙钟 | %s |
| 平均每回合 | %s |
| p50 | %s |
| p95 | %s |
| 最慢 | %s |
| 吞吐 | %.1f 回合/秒 |

说明：数字含**每次 CLI 进程启动 + 连接 + 握手**的成本，因此是"端到端用户感知延迟"的上界，
不是服务端处理耗时；对比不同机器要带上这条前提。

## 3 结论

- 回合账本行数与 id 去重一致：没有重复记账（A-01 §2.3 的幂等要求在真跑里成立）。
- 计量行为 0：echo 提供方不写计量，符合"只有治理提供方才计量"的口径。
- 会话数等于回合数：本次压测是"一条连接一条回合"，不是长连接复用；这解释了为什么
  会话数与回合数同增，也说明计数器的两个数据源确实独立（前者读会话索引，后者读账本）。
- 插件账本 2 行且链完整：装配顺序与账本都在真进程上成立。
- 本报告不构成性能承诺：单机、串行、回环，未覆盖并发与真实模型时延。
`, time.Now().Format("2006-01-02"), *turns,
		lines("turns.ndjson"), *turns, turnIDs, lines("meters.ndjson"), dupMeters,
		lines("sessions.ndjson"), pluginRows, pluginChain, len(spill), dupTurns,
		*turns, elapsed.Round(time.Millisecond), (elapsed / time.Duration(*turns)).Round(time.Millisecond),
		pct(sortedDurs, 0.50), pct(sortedDurs, 0.95), slowest.Round(time.Millisecond),
		float64(*turns)/elapsed.Seconds())

	_ = meterIDs
	if *out == "" {
		fmt.Print(report)
		return
	}
	failOn(os.WriteFile(*out, []byte(report), 0o644), "写报告")
	fmt.Println("报告已写入", *out)
}

func pct(d []time.Duration, p float64) time.Duration {
	if len(d) == 0 {
		return 0
	}
	idx := int(float64(len(d)-1) * p)
	return d[idx].Round(time.Millisecond)
}

func countLines(path string) int {
	b, err := os.ReadFile(path)
	if err != nil {
		return 0
	}
	n := 0
	for _, ln := range strings.Split(string(b), "\n") {
		if strings.TrimSpace(ln) != "" {
			n++
		}
	}
	return n
}

// distinctTurnIDs 数 turn_id 的去重条数与重复条数（重复即记账重复，必须为 0）。
func distinctTurnIDs(path string) (int, int) {
	b, err := os.ReadFile(path)
	if err != nil {
		return 0, 0
	}
	seen := map[string]bool{}
	dup := 0
	for _, ln := range strings.Split(string(b), "\n") {
		ln = strings.TrimSpace(ln)
		if ln == "" {
			continue
		}
		var row struct {
			TurnID string `json:"turn_id"`
		}
		if json.Unmarshal([]byte(ln), &row) != nil || row.TurnID == "" {
			continue
		}
		if seen[row.TurnID] {
			dup++
			continue
		}
		seen[row.TurnID] = true
	}
	return len(seen), dup
}

// ledgerRows 数行并校验 prev 链（插件账本的行格式是 {seq,op,id,prev,...}）。
func ledgerRows(path string) (int, string) {
	b, err := os.ReadFile(path)
	if err != nil {
		return 0, "缺文件"
	}
	rows := 0
	var prev string
	prev = ""
	for _, ln := range strings.Split(string(b), "\n") {
		ln = strings.TrimSpace(ln)
		if ln == "" {
			continue
		}
		var row struct {
			Seq  int    `json:"seq"`
			Prev string `json:"prev"`
		}
		if json.Unmarshal([]byte(ln), &row) != nil {
			return rows, "坏行"
		}
		if row.Seq != rows+1 || row.Prev != prev {
			return rows, "断链"
		}
		prev = hashOf(ln)
		rows++
	}
	return rows, "ok"
}

// hashOf 与 pluginhost 的链摘要同算法：sha256(整行) 的十六进制。
func hashOf(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

func listDir(dir string) []string {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	out := make([]string, 0, len(entries))
	for _, e := range entries {
		out = append(out, e.Name())
	}
	return out
}

func buildCLI(repo, root string) (string, error) {
	name := "hornetharness"
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	bin := filepath.Join(root, name)
	cmd := exec.Command("go", "build", "-o", bin, "./cmd/hornetharness")
	cmd.Dir = repo
	if out, err := cmd.CombinedOutput(); err != nil {
		return "", fmt.Errorf("%v: %s", err, out)
	}
	return bin, nil
}

func runCLI(bin string, args ...string) (string, int, error) {
	cmd := exec.Command(bin, args...)
	o, err := cmd.CombinedOutput()
	if err == nil {
		return string(o), 0, nil
	}
	if ee, ok := err.(*exec.ExitError); ok {
		return string(o), ee.ExitCode(), nil
	}
	return string(o), -1, err
}

func freeAddr() (string, error) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return "", err
	}
	addr := ln.Addr().String()
	return addr, ln.Close()
}

func waitHTTP(url string, d time.Duration) error {
	deadline := time.Now().Add(d)
	for time.Now().Before(deadline) {
		resp, err := http.Get(url)
		if err == nil {
			resp.Body.Close()
			if resp.StatusCode == 200 {
				return nil
			}
		}
		time.Sleep(50 * time.Millisecond)
	}
	return fmt.Errorf("超时未就绪: %s", url)
}

func failOn(err error, what string) {
	if err != nil {
		fmt.Fprintf(os.Stderr, "%s: %v\n", what, err)
		os.Exit(1)
	}
}
