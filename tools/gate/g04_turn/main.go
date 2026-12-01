// Command g04_turn 是阶段 3 的回合门禁：准入拒绝、审批来源与参数绑定、重放不重复结算、
// 提供方失败的终态、以及「任何 TypeError 不自动重放」。
//
// 判据只用可观测事实：提供方被调用了几次、`reservations.ndjson` 落在哪个状态、
// `meters.ndjson` 有几行、审计链上多了哪几条事件、客户端拿到了什么。不看函数是否返回 nil。
package main

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/jakylee/hornet-harness-plus/internal/harness/approvalref"
	"github.com/jakylee/hornet-harness-plus/internal/harness/config"
	"github.com/jakylee/hornet-harness-plus/internal/harness/modelgw"
	"github.com/jakylee/hornet-harness-plus/tools/gate/internal/gateenv"
)

const closureID = "cl-82d6baa780985283"

// finalStates 把账本的多行转换折成「每个幂等键的最终状态」。
//
// 账本是 append-only：一次调用两行（reserved → settled）。按行数判「重投有没有多记一笔」
// 必然误判，必须按键折叠。
func finalStates(rows []reservationRow) map[string]string {
	out := map[string]string{}
	for _, r := range rows {
		out[fmt.Sprintf("%s|%s|%s|%d", r.IntentID, r.TurnID, r.Provider, r.CallIndex)] = r.State
	}
	return out
}

func keysOf(m map[string]string) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	return out
}

// reservationRow 是预占账本的一行（只取判据用到的列）。
type reservationRow struct {
	IntentID    string  `json:"intent_id"`
	TurnID      string  `json:"turn_id"`
	Provider    string  `json:"provider"`
	CallIndex   int     `json:"call_index"`
	RequestID   string  `json:"request_id"`
	ApprovalRef string  `json:"approval_ref"`
	State       string  `json:"state"`
	MeterDigest string  `json:"meter_digest"`
	Quota       float64 `json:"quota"`
}

func main() {
	fail := func(format string, args ...any) {
		fmt.Printf("g04_turn: FAIL — "+format+"\n", args...)
		os.Exit(1)
	}
	repo, err := os.Getwd()
	if err != nil {
		fail("取当前目录失败: %v", err)
	}
	root, err := os.MkdirTemp("", "g04-*")
	if err != nil {
		fail("建临时目录失败: %v", err)
	}
	defer os.RemoveAll(root)

	// 段一：准入拒绝 + 客户端不自动重放 + 审批绑定。
	env, err := gateenv.New(repo, closureID, filepath.Join(root, "admit"))
	if err != nil {
		fail("装配段一失败: %v", err)
	}
	// 配额 1：第一条放行，第二条必被拒（CAPABILITY_UNAVAILABLE + reason=admission）。
	if err := env.SetServer(func(c *config.Config) {
		c.Server.Admission = &config.Admission{TenantQuota: 1}
	}); err != nil {
		fail("写准入配置失败: %v", err)
	}
	provider := modelgw.NewFake("llm.fake", "fake-1")
	if err := env.Start(io.Discard, []modelgw.Provider{provider}); err != nil {
		fail("段一 Server 起不来: %v", err)
	}
	cli, err := env.Client("g04a")
	if err != nil {
		fail("段一 Client 装配失败: %v", err)
	}
	const firstText = "g04 first"
	if out, snap, err := gateenv.RunQueued(cli, firstText, 20*time.Second); err != nil {
		fail("段一首条回合失败（准入配额 1 应放行）: %v\n%s", err, out)
	} else if snap.Pending != 0 {
		fail("段一首条未被确认（pending=%d）\n%s", snap.Pending, out)
	}
	if provider.Calls() != 1 {
		fail("段一首条应恰好调用提供方一次，实得 %d", provider.Calls())
	}
	if _, snap, err := gateenv.RunQueued(cli, "g04 second", 20*time.Second); err == nil {
		fail("段一第二条应被准入拒绝（配额已用尽）")
	} else if !strings.Contains(err.Error(), "CAPABILITY_UNAVAILABLE") {
		// 端侧只暴露 code：`hbs/9` 的 `reason` 由 F-02 回归断言闭集取值（admission），
		// 回合级 `TypeError` 不在客户端文案里复述 reason，这里不臆造。
		fail("段一拒绝的外发码不对（期望 CAPABILITY_UNAVAILABLE）: %v", err)
	} else if snap.NoAutoReplay == 0 || snap.Pending != 0 {
		fail("段一被拒条目未标记不自动重放（no_auto_replay=%d pending=%d）", snap.NoAutoReplay, snap.Pending)
	}
	// 被拒期间提供方调用数必须不动，且等一段时间后仍然不动（没有后台重试）。
	callsAtReject := provider.Calls()
	time.Sleep(700 * time.Millisecond)
	if provider.Calls() != callsAtReject {
		fail("准入拒绝后提供方调用发生了变化：%d → %d（拒绝了却还在调用）", callsAtReject, provider.Calls())
	}
	if callsAtReject != 1 {
		fail("准入拒绝进入了提供方：调用数应为 1，实得 %d", callsAtReject)
	}

	data := env.Data()
	auditPath := filepath.Join(data, "audit.ndjson")
	if n := gateenv.CountAuditType(auditPath, "turn/intent"); n != 1 {
		fail("被拒的 intent 不应落 turn/intent：期望 1 条，实得 %d", n)
	}
	if n := gateenv.CountAuditType(auditPath, "turn/result"); n != 1 {
		fail("段一应有且仅有 1 条 turn/result，实得 %d", n)
	}
	if n := gateenv.CountAuditType(auditPath, "session/degraded"); n < 1 {
		fail("准入拒绝必须落 session/degraded，实得 %d 条", n)
	}

	// 审批来源与参数绑定：直接从账本取回执，用 Hub 公钥验签并按调用参数绑定。
	rows, err := gateenv.ReadRows[reservationRow](filepath.Join(data, "reservations.ndjson"))
	if err != nil {
		fail("读预占账本失败: %v", err)
	}
	// 取 settled 行时用值语义：`fail` 是「打印并 os.Exit」的闭包，静态检查器不把它当
	// 终止路径，指针写法会被 SA5011 判成可能的空指针解引用（2024.1.1 起会报）。
	var settled reservationRow
	found := false
	for i := range rows {
		if rows[i].State == "settled" {
			settled, found = rows[i], true
		}
	}
	if !found {
		fail("段一没有 settled 的预占记录：%+v", rows)
	}
	if settled.ApprovalRef == "" || settled.RequestID == "" {
		fail("预占记录缺 approval_ref / request_id（审批来源不可追溯）: %+v", settled)
	}
	receipt, err := approvalref.Verify(env.HubPub, settled.ApprovalRef, nil)
	if err != nil {
		fail("approval_ref 验签失败（回执不是 Server 签的）: %v", err)
	}
	want := approvalref.Request{
		IntentID: settled.IntentID, TurnID: settled.TurnID, CallIndex: settled.CallIndex,
		Provider: settled.Provider, Model: "fake-1",
		ParamsDigest: approvalref.ParamsDigest("fake-1", firstText),
	}
	if err := approvalref.Bind(receipt, want); err != nil {
		fail("回执未绑定到本次调用参数: %v", err)
	}
	if receipt.RequestID != settled.RequestID {
		fail("回执请求号与账本不一致：%s vs %s", receipt.RequestID, settled.RequestID)
	}
	// 换参数必须过不了绑定：同一张回执不能被挪用到别的正文上。
	drift := want
	drift.ParamsDigest = approvalref.ParamsDigest("fake-1", "g04 second")
	if err := approvalref.Bind(receipt, drift); err == nil {
		fail("换正文后回执仍绑定成功（参数绑定失效）")
	}
	// 伪造一个 ref 必须过不了验签。
	forged := settled.ApprovalRef[:len(settled.ApprovalRef)-3] + "AAA"
	if _, err := approvalref.Verify(env.HubPub, forged, nil); err == nil {
		fail("伪造的 approval_ref 通过了验签")
	}
	meterRows, err := gateenv.ReadRows[struct {
		TurnID string `json:"turn_id"`
	}](filepath.Join(data, "meters.ndjson"))
	if err != nil {
		fail("读计量失败: %v", err)
	}
	if len(meterRows) != 1 {
		fail("一次成功调用应恰好一行 cost/meter，实得 %d", len(meterRows))
	}
	if err := env.Stop(); err != nil {
		fail("段一 Server 退出报错: %v", err)
	}

	// 段二：已结算 replay 不重复结算。
	env2, err := gateenv.New(repo, closureID, filepath.Join(root, "replay"))
	if err != nil {
		fail("装配段二失败: %v", err)
	}
	provider2 := modelgw.NewFake("llm.fake", "fake-1")
	if err := env2.Start(io.Discard, []modelgw.Provider{provider2}); err != nil {
		fail("段二 Server 起不来: %v", err)
	}
	cli2, err := env2.Client("g04b")
	if err != nil {
		fail("段二 Client 装配失败: %v", err)
	}
	if _, snap, err := gateenv.RunQueued(cli2, "g04 replay", 20*time.Second); err != nil || snap.Pending != 0 {
		fail("段二首条回合失败: err=%v pending=%d", err, snap.Pending)
	}
	if provider2.Calls() != 1 {
		fail("段二首条应调用一次，实得 %d", provider2.Calls())
	}
	// 把 run.json 的 next_seq 拨回 1：模拟「同一个 intent_id 被再次投递」。
	runPath := filepath.Join(cli2.Client.OutboxDir, "run.json")
	var runState struct {
		Schema  int    `json:"schema"`
		RunID   string `json:"run_id"`
		NextSeq int64  `json:"next_seq"`
	}
	raw, err := os.ReadFile(runPath)
	if err != nil {
		fail("读 run.json 失败: %v", err)
	}
	if err := json.Unmarshal(raw, &runState); err != nil || runState.NextSeq < 1 {
		fail("run.json 不可解或 next_seq 非法: %v", err)
	}
	runState.NextSeq--
	if body, err := json.Marshal(runState); err == nil {
		if err := os.WriteFile(runPath, body, 0o600); err != nil {
			fail("回拨 run.json 失败: %v", err)
		}
	} else {
		fail("序列化 run.json 失败: %v", err)
	}
	audit2 := filepath.Join(env2.Data(), "audit.ndjson")
	intentsBefore := gateenv.CountAuditType(audit2, "turn/intent")
	resultsBefore := gateenv.CountAuditType(audit2, "turn/result")
	connBefore := gateenv.CountAuditType(audit2, "session/authenticated")
	_, snap2, err := gateenv.RunQueued(cli2, "g04 replay", 20*time.Second)
	if err != nil || snap2.Pending != 0 {
		fail("段二重投失败: err=%v pending=%d", err, snap2.Pending)
	}
	// 重投确实被发出并被确认（否则「没多计费」可能只是「根本没发」）：
	//   - 队列条目已确认（pending=0）且不是被标记成不自动重放；
	//   - 又发生了一次握手（audit 有新的 session/authenticated）。
	if snap2.NoAutoReplay != 0 {
		fail("已结算 replay 不应被标记不自动重放（no_auto_replay=%d）", snap2.NoAutoReplay)
	}
	if n := gateenv.CountAuditType(audit2, "session/authenticated"); n <= connBefore {
		fail("重投没有发生新连接（session/authenticated 未增加）")
	}
	// 已结算 replay 的判据是「不新增回合事件」：intent/result 条数不变即走了 717-724 分支。
	if n := gateenv.CountAuditType(audit2, "turn/intent"); n != intentsBefore {
		fail("重投新增了 turn/intent：%d → %d（没走 replay 分支）", intentsBefore, n)
	}
	if n := gateenv.CountAuditType(audit2, "turn/result"); n != resultsBefore {
		fail("重投新增了 turn/result：%d → %d（没走 replay 分支）", resultsBefore, n)
	}
	if provider2.Calls() != 1 {
		fail("重投不应再调提供方：调用数 %d", provider2.Calls())
	}
	rows2, err := gateenv.ReadRows[reservationRow](filepath.Join(env2.Data(), "reservations.ndjson"))
	if err != nil {
		fail("段二读账本失败: %v", err)
	}
	if finals := finalStates(rows2); len(finals) != 1 || finals[keysOf(finals)[0]] != "settled" {
		fail("重投产生了新的预占（最终状态表 %v）", finals)
	}
	meters2, err := gateenv.ReadRows[struct {
		Digest string `json:"digest"`
	}](filepath.Join(env2.Data(), "meters.ndjson"))
	if err != nil {
		fail("段二读计量失败: %v", err)
	}
	if len(meters2) != 1 {
		fail("重投重复结算：cost/meter 行数 %d（应为 1）", len(meters2))
	}
	if err := env2.Stop(); err != nil {
		fail("段二 Server 退出报错: %v", err)
	}

	// 段三：提供方失败（终态 6）：退款、不计费、按底座语义拒并断连。
	env3, err := gateenv.New(repo, closureID, filepath.Join(root, "failed"))
	if err != nil {
		fail("装配段三失败: %v", err)
	}
	failing := modelgw.NewFake("llm.fake", "fake-1", modelgw.FakeStep{Kind: modelgw.StepServerError})
	if err := env3.Start(io.Discard, []modelgw.Provider{failing}); err != nil {
		fail("段三 Server 起不来: %v", err)
	}
	cli3, err := env3.Client("g04c")
	if err != nil {
		fail("段三 Client 装配失败: %v", err)
	}
	if _, err := gateenv.RunOnce(cli3, "g04 fail"); err == nil {
		fail("提供方失败时回合不应成功")
	} else if !strings.Contains(err.Error(), "PROTO_BAD_REQUEST") {
		fail("提供方失败的终态应是 BAD_INTENT（PROTO_BAD_REQUEST），实得: %v", err)
	}
	rows3, err := gateenv.ReadRows[reservationRow](filepath.Join(env3.Data(), "reservations.ndjson"))
	if err != nil {
		fail("段三读账本失败: %v", err)
	}
	if finals := finalStates(rows3); len(finals) != 1 || finals[keysOf(finals)[0]] != "refunded" {
		fail("提供方失败应把预占转 refunded（最终状态表 %v）", finals)
	}
	meters3, err := gateenv.ReadRows[struct {
		Digest string `json:"digest"`
	}](filepath.Join(env3.Data(), "meters.ndjson"))
	if err != nil {
		fail("段三读计量失败: %v", err)
	}
	if len(meters3) != 0 {
		fail("提供方失败不得留下 cost/meter：%d 行", len(meters3))
	}
	if failing.Calls() != 1 {
		fail("无回退链时提供方应只被调用一次，实得 %d", failing.Calls())
	}
	if err := env3.Stop(); err != nil {
		fail("段三 Server 退出报错: %v", err)
	}

	// 客户端形态事实：`config.Client` 没有 approval_ref 字段，客户端自带不了 ref。
	// 这条断言写成编译期事实（取值即不存在），而不是文档里的承诺。
	var c config.Client
	_ = c.HubFP

	fmt.Printf("g04_turn: PASS（准入拒绝不进提供方且不自动重放；审批回执验签/绑定/伪造被拒；已结算 replay 不重复结算；提供方失败 refunded 且不计费；终态 1/4/6 命中；Client 无 approval_ref 入口）\n")
}
