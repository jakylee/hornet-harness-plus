// Command g05_model 是阶段 3 的模型门禁：一次调用与一次回退各自的审批 / 预占 / 结算 / 退款、
// unknown 的对账口径、以及槽位上限。
//
// 判据全部落在盘上：`reservations.ndjson` 的最终状态、`meters.ndjson` 的行数、
// 提供方被调用几次、selfcheck 的差异清单。不看实现里的计数器自述。
package main

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/jakylee/hornet-harness-plus/internal/harness/config"
	"github.com/jakylee/hornet-harness-plus/internal/harness/modelgw"
	"github.com/jakylee/hornet-harness-plus/internal/harness/selfcheck"
	"github.com/jakylee/hornet-harness-plus/tools/gate/internal/gateenv"
)

const closureID = "cl-82d6baa780985283"

// reservationRow 只取判据用到的列。
type reservationRow struct {
	IntentID    string `json:"intent_id"`
	TurnID      string `json:"turn_id"`
	Provider    string `json:"provider"`
	CallIndex   int    `json:"call_index"`
	State       string `json:"state"`
	MeterDigest string `json:"meter_digest"`
}

func main() {
	fail := func(format string, args ...any) {
		fmt.Printf("g05_model: FAIL — "+format+"\n", args...)
		os.Exit(1)
	}
	repo, err := os.Getwd()
	if err != nil {
		fail("取当前目录失败: %v", err)
	}
	root, err := os.MkdirTemp("", "g05-*")
	if err != nil {
		fail("建临时目录失败: %v", err)
	}
	defer os.RemoveAll(root)

	// 段一：回退。主提供方明确失败（可退款），回退提供方成功（新 call_index、新审批）。
	env1, err := gateenv.New(repo, closureID, filepath.Join(root, "fallback"))
	if err != nil {
		fail("装配段一失败: %v", err)
	}
	primary := modelgw.NewFake("llm.primary", "primary-1", modelgw.FakeStep{Kind: modelgw.StepServerError})
	backup := modelgw.NewFake("llm.backup", "backup-1", modelgw.FakeStep{Kind: modelgw.StepOK, Text: "from-backup", PromptTokens: 2, CompletionTokens: 3})
	if err := env1.Start(io.Discard, []modelgw.Provider{primary, backup}); err != nil {
		fail("段一 Server 起不来: %v", err)
	}
	cli1, err := env1.Client("g05a")
	if err != nil {
		fail("段一 Client 装配失败: %v", err)
	}
	out1, err := gateenv.RunOnce(cli1, "g05 fallback")
	if err != nil {
		fail("回退回合应成功（主失败、备可用）: %v", err)
	}
	if !strings.Contains(out1, "from-backup") {
		fail("回退未采用备提供方的回复：\n%s", out1)
	}
	if primary.Calls() != 1 || backup.Calls() != 1 {
		fail("主/备调用次数应为 1/1，实得 %d/%d", primary.Calls(), backup.Calls())
	}
	rows1, err := gateenv.ReadRows[reservationRow](filepath.Join(env1.Data(), "reservations.ndjson"))
	if err != nil {
		fail("段一读账本失败: %v", err)
	}
	finals1 := finalStates(rows1)
	if len(finals1) != 2 {
		fail("回退应留下两条预占（主退款、备结算），实得 %v", finals1)
	}
	if got := stateOf(finals1, "llm.primary", 0); got != "refunded" {
		fail("主提供方的预占应 refunded，实得 %q（%v）", got, finals1)
	}
	if got := stateOf(finals1, "llm.backup", 1); got != "settled" {
		fail("回退调用的预占应 settled 且 call_index=1，实得 %q（%v）", got, finals1)
	}
	meters1, err := gateenv.ReadRows[struct {
		TurnID string `json:"turn_id"`
	}](filepath.Join(env1.Data(), "meters.ndjson"))
	if err != nil {
		fail("段一读计量失败: %v", err)
	}
	if len(meters1) != 1 {
		fail("回退成功只应写一条 cost/meter（失败那次不计费），实得 %d", len(meters1))
	}
	if n := gateenv.CountAuditType(filepath.Join(env1.Data(), "audit.ndjson"), "provider/fallback"); n < 1 {
		fail("回退必须落 provider/fallback 事件，实得 %d 条", n)
	}
	rep1, err := selfcheck.Run(env1.Data())
	if err != nil {
		fail("段一对账失败: %v", err)
	}
	if !rep1.OK() {
		fail("段一数据不应有对账差异：\n%s", rep1.Text())
	}
	if err := env1.Stop(); err != nil {
		fail("段一 Server 退出报错: %v", err)
	}

	// 段二：unknown。超时属于「已调用、结果不明」：转 unknown、不自动重试、不自动退款。
	env2, err := gateenv.New(repo, closureID, filepath.Join(root, "unknown"))
	if err != nil {
		fail("装配段二失败: %v", err)
	}
	timeout := modelgw.NewFake("llm.timeout", "timeout-1", modelgw.FakeStep{Kind: modelgw.StepTimeout})
	if err := env2.Start(io.Discard, []modelgw.Provider{timeout}); err != nil {
		fail("段二 Server 起不来: %v", err)
	}
	cli2, err := env2.Client("g05b")
	if err != nil {
		fail("段二 Client 装配失败: %v", err)
	}
	if _, err := gateenv.RunOnce(cli2, "g05 timeout"); err == nil {
		fail("超时回合不应成功")
	}
	rows2, err := gateenv.ReadRows[reservationRow](filepath.Join(env2.Data(), "reservations.ndjson"))
	if err != nil {
		fail("段二读账本失败: %v", err)
	}
	if finals := finalStates(rows2); len(finals) != 1 {
		fail("段二应只有一条预占，实得 %v", finals)
	} else if got := stateOf(finals, "llm.timeout", 0); got != "unknown" {
		fail("超时应转 unknown（既不能退款也不能结算），实得 %q", got)
	}
	if timeout.Calls() != 1 {
		fail("unknown 不得自动重试：提供方调用数应为 1，实得 %d", timeout.Calls())
	}
	time.Sleep(600 * time.Millisecond)
	if timeout.Calls() != 1 {
		fail("unknown 之后出现了重试：调用数 %d", timeout.Calls())
	}
	meters2, err := gateenv.ReadRows[struct {
		TurnID string `json:"turn_id"`
	}](filepath.Join(env2.Data(), "meters.ndjson"))
	if err != nil {
		fail("段二读计量失败: %v", err)
	}
	if len(meters2) != 0 {
		fail("unknown 不得留下 cost/meter，实得 %d 行", len(meters2))
	}
	// 对账口径：unknown 必须进清单，且清单里不许出现「自动退款」这种动作。
	rep2, err := selfcheck.Run(env2.Data())
	if err != nil {
		fail("段二对账失败: %v", err)
	}
	var sawUnknown bool
	for _, f := range rep2.Findings {
		if f.Check == "RC-03" && strings.Contains(f.Detail, "unknown") {
			sawUnknown = true
			if strings.Contains(f.Action, "自动退款") && !strings.Contains(f.Action, "禁止") {
				fail("unknown 的处置口径不得是自动退款：%s", f.Action)
			}
		}
	}
	if !sawUnknown {
		fail("对账未把 unknown 列进差异清单：\n%s", rep2.Text())
	}
	if err := env2.Stop(); err != nil {
		fail("段二 Server 退出报错: %v", err)
	}

	// 段三：槽位上限。慢提供方占住唯一槽位时，第二个会话必须在准入点被拒且不进提供方。
	env3, err := gateenv.New(repo, closureID, filepath.Join(root, "slots"))
	if err != nil {
		fail("装配段三失败: %v", err)
	}
	if err := env3.SetServer(func(c *config.Config) {
		c.Server.Admission = &config.Admission{MaxSlots: 1}
	}); err != nil {
		fail("写槽位配置失败: %v", err)
	}
	slow := modelgw.NewFake("llm.slow", "slow-1", modelgw.FakeStep{Kind: modelgw.StepSlow, Delay: 900 * time.Millisecond, Text: "slow-done"})
	if err := env3.Start(io.Discard, []modelgw.Provider{slow}); err != nil {
		fail("段三 Server 起不来: %v", err)
	}
	cliA, err := env3.Client("g05slot-a")
	if err != nil {
		fail("段三 Client A 装配失败: %v", err)
	}
	cliB, err := env3.Client("g05slot-b")
	if err != nil {
		fail("段三 Client B 装配失败: %v", err)
	}
	type res struct {
		out string
		err error
	}
	results := make([]res, 2)
	var wg sync.WaitGroup
	for i, cfg := range []config.Config{cliA, cliB} {
		wg.Add(1)
		go func(i int, cfg config.Config) {
			defer wg.Done()
			out, err := gateenv.RunOnce(cfg, fmt.Sprintf("g05 slot %d", i))
			results[i] = res{out: out, err: err}
		}(i, cfg)
	}
	wg.Wait()
	okCount, rejectCount := 0, 0
	for _, r := range results {
		switch {
		case r.err == nil:
			okCount++
		case strings.Contains(r.err.Error(), "CAPABILITY_UNAVAILABLE"):
			rejectCount++
		default:
			fail("槽位争用的失败既不是成功也不是准入拒绝: %v", r.err)
		}
	}
	if okCount != 1 || rejectCount != 1 {
		fail("槽位上限 1 时应一条成功一条被拒，实得成功 %d 拒绝 %d", okCount, rejectCount)
	}
	if slow.Calls() != 1 {
		fail("被拒的会话进入了提供方：调用数应 1，实得 %d", slow.Calls())
	}
	rows3, err := gateenv.ReadRows[reservationRow](filepath.Join(env3.Data(), "reservations.ndjson"))
	if err != nil {
		fail("段三读账本失败: %v", err)
	}
	if finals := finalStates(rows3); len(finals) != 1 || stateOf(finals, "llm.slow", 0) != "settled" {
		fail("槽位争用只应有一条已结算预占：%v", finals)
	}
	rep3, err := selfcheck.Run(env3.Data())
	if err != nil {
		fail("段三对账失败: %v", err)
	}
	if !rep3.OK() {
		fail("段三数据不应有对账差异：\n%s", rep3.Text())
	}
	if err := env3.Stop(); err != nil {
		fail("段三 Server 退出报错: %v", err)
	}

	// 对账报告作为门禁证据一并输出（G-11 会把同一份报告纳入自检判据）。
	fmt.Print("--- selfcheck（段二 unknown 场景）---\n")
	fmt.Print(rep2.Text())
	fmt.Printf("g05_model: PASS（回退重新审批/预占：主 refunded + 备 settled call_index=1、单条计量、provider/fallback 落链；unknown 不重试不退款且进对账清单；槽位上限 1 时一成功一准入拒绝且提供方只调一次）\n")
}

// finalStates 把 append-only 账本折成「幂等键 → 最终状态」。
func finalStates(rows []reservationRow) map[string]string {
	out := map[string]string{}
	for _, r := range rows {
		out[fmt.Sprintf("%s|%s|%s|%d", r.IntentID, r.TurnID, r.Provider, r.CallIndex)] = r.State
	}
	return out
}

// stateOf 按键的 (provider, call_index) 取最终状态；找不到返回空串。
func stateOf(m map[string]string, provider string, call int) string {
	for k, v := range m {
		if strings.Contains(k, "|"+provider+"|") && strings.HasSuffix(k, fmt.Sprintf("|%d", call)) {
			return v
		}
	}
	return ""
}
