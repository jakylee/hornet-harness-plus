// Package selfcheck 是阶段 3 的自洽检查与对账（IC-02～IC-04、RC-01、RC-03）。
//
// 本包**只读不写**：读审计链、`turns.ndjson`、`reservations.ndjson`、`meters.ndjson`，
// 输出三类计数与差异清单，不做任何修补、不自动退款、不改状态。原因很直接——对账工具的
// 一次误写会把「可复核的偏差」变成「查不清的账」。
//
// 能证明什么、不能证明什么（必须写在报告里，不能让人以为是全量校验）：
//   - 审计只存载荷摘要，不含 `intent_id`，因此 IC-02 只能做**计数级**配对
//     （`turn/intent` 条数 vs `turn/result` 条数）；逐 intent 的配对锚点在 `turns.ndjson`；
//   - 预占记录的 `meter_digest` 由 (turn_id, provider, call_index) 稳定派生，
//     因此 IC-04 的「同回合、同提供方、同调用序号」在不扩 `cost/meter` 契约字段的前提下，
//     用 (turn_id, digest) 两列即可判定。
package selfcheck

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"

	"github.com/jakylee/hornet-harness-plus/internal/basecopy/l1/audit"
)

// findingAction 是每条差异的处置口径：一律人工裁决，不做自动动作。
const findingAction = "人工裁决：先核对提供方账单，再决定退款或补记"

// Finding 是一条差异。
type Finding struct {
	Check  string
	Detail string
	Action string
}

// Report 是一次只读对账的结果。
type Report struct {
	DataDir string
	// Facts 是三类计数（RC-01 审计侧 / RC-03 计费侧 / 索引侧）。
	AuditIntents  int
	AuditResults  int
	AuditDegraded int
	SettledTurns  int
	SettledNoSum  int
	Reservations  map[string]int
	MeterRows     int
	Findings      []Finding
}

// OK 表示没有差异。
func (r Report) OK() bool { return len(r.Findings) == 0 }

// Text 渲染成可直接贴进证据文档的文本。
func (r Report) Text() string {
	var b bytes.Buffer
	fmt.Fprintf(&b, "selfcheck（只读）data=%s\n", r.DataDir)
	fmt.Fprintf(&b, "审计侧：turn/intent=%d turn/result=%d session/degraded=%d\n", r.AuditIntents, r.AuditResults, r.AuditDegraded)
	fmt.Fprintf(&b, "索引侧：turns.ndjson 结算行=%d（缺回复摘要 %d）\n", r.SettledTurns, r.SettledNoSum)
	keys := make([]string, 0, len(r.Reservations))
	for k := range r.Reservations {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	fmt.Fprintf(&b, "计费侧：reservations=%d（", len(keys))
	for i, k := range keys {
		if i > 0 {
			b.WriteString(" ")
		}
		fmt.Fprintf(&b, "%s=%d", k, r.Reservations[k])
	}
	fmt.Fprintf(&b, "）cost/meter=%d\n", r.MeterRows)
	if r.OK() {
		b.WriteString("差异：无\n")
		return b.String()
	}
	b.WriteString("差异：\n")
	for _, f := range r.Findings {
		fmt.Fprintf(&b, "- [%s] %s → %s\n", f.Check, f.Detail, f.Action)
	}
	return b.String()
}

type auditRow struct {
	Type string `json:"type"`
}

type turnRow struct {
	IntentID    string `json:"intent_id"`
	TurnID      string `json:"turn_id"`
	ReplyDigest string `json:"reply_digest"`
}

type reservationRow struct {
	IntentID    string `json:"intent_id"`
	TurnID      string `json:"turn_id"`
	Provider    string `json:"provider"`
	CallIndex   int    `json:"call_index"`
	State       string `json:"state"`
	MeterTurnID string `json:"meter_turn_id"`
	MeterDigest string `json:"meter_digest"`
}

type meterRow struct {
	TurnID string `json:"turn_id"`
	Digest string `json:"digest"`
}

// Run 读四个文件并对账。数据目录不存在即错误；单个文件缺失按「空」处理
// （例如从未发生过模型调用时没有 reservations.ndjson）。
func Run(dataDir string) (Report, error) {
	rep := Report{DataDir: dataDir, Reservations: map[string]int{}}
	if st, err := os.Stat(dataDir); err != nil || !st.IsDir() {
		return rep, fmt.Errorf("数据目录不可读: %s", dataDir)
	}

	audits, err := readRows(filepath.Join(dataDir, "audit.ndjson"), func(raw []byte, out *auditRow) error {
		return json.Unmarshal(raw, out)
	})
	if err != nil {
		return rep, err
	}
	for _, a := range audits {
		switch a.Type {
		case audit.TypeTurnIntent:
			rep.AuditIntents++
		case audit.TypeTurnResult:
			rep.AuditResults++
		case audit.TypeSessionDegraded:
			rep.AuditDegraded++
		}
	}

	turns, err := readRows(filepath.Join(dataDir, "turns.ndjson"), func(raw []byte, out *turnRow) error {
		return json.Unmarshal(raw, out)
	})
	if err != nil {
		return rep, err
	}
	settledTurns := map[string]bool{}
	for _, t := range turns {
		if t.TurnID == "" {
			continue
		}
		settledTurns[t.TurnID] = true
		rep.SettledTurns++
		if t.ReplyDigest == "" {
			rep.SettledNoSum++
			rep.Findings = append(rep.Findings, Finding{
				Check:  "IC-03",
				Detail: fmt.Sprintf("回合 %s 已结算但缺回复摘要", t.TurnID),
				Action: findingAction,
			})
		}
	}

	reservations, err := readRows(filepath.Join(dataDir, "reservations.ndjson"), func(raw []byte, out *reservationRow) error {
		return json.Unmarshal(raw, out)
	})
	if err != nil {
		return rep, err
	}
	// 同一幂等键可能有多行（每次状态转换一行），最后一行才是当前状态。
	last := map[string]reservationRow{}
	for _, r := range reservations {
		last[fmt.Sprintf("%s|%s|%s|%d", r.IntentID, r.TurnID, r.Provider, r.CallIndex)] = r
	}

	meters, err := readRows(filepath.Join(dataDir, "meters.ndjson"), func(raw []byte, out *meterRow) error {
		return json.Unmarshal(raw, out)
	})
	if err != nil {
		return rep, err
	}
	meterSet := map[string]bool{}
	for _, m := range meters {
		rep.MeterRows++
		meterSet[m.TurnID+"|"+m.Digest] = true
	}

	keys := make([]string, 0, len(last))
	for k := range last {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		r := last[k]
		rep.Reservations[r.State]++
		switch r.State {
		case "settled":
			// IC-04：settled 必须能在 `cost/meter` 里找到同回合、同摘要的那一条。
			if r.MeterTurnID == "" || r.MeterDigest == "" || !meterSet[r.MeterTurnID+"|"+r.MeterDigest] {
				rep.Findings = append(rep.Findings, Finding{
					Check:  "IC-04",
					Detail: fmt.Sprintf("%s 已结算但找不到对应 cost/meter（turn=%s digest=%s）", k, r.MeterTurnID, r.MeterDigest),
					Action: findingAction,
				})
			}
			// IC-03：结算过就必须有回合结果（否则是「计了费却没有交付」）。
			if !settledTurns[r.TurnID] {
				rep.Findings = append(rep.Findings, Finding{
					Check:  "IC-03",
					Detail: fmt.Sprintf("%s 已结算，但 turns.ndjson 里没有该回合的结果", k),
					Action: findingAction,
				})
			}
		case "unknown":
			// RC-03：unknown 不自动退款、不自动重试，只进清单。
			rep.Findings = append(rep.Findings, Finding{
				Check:  "RC-03",
				Detail: fmt.Sprintf("%s 处于 unknown（调用结果不可判定）", k),
				Action: findingAction,
			})
		}
	}

	// IC-02（计数级）：每个开过的回合都要有结束事实；差一条就说明有 intent 悬空。
	if rep.AuditIntents != rep.AuditResults {
		rep.Findings = append(rep.Findings, Finding{
			Check:  "IC-02",
			Detail: fmt.Sprintf("turn/intent=%d 与 turn/result=%d 不成对（差 %d）", rep.AuditIntents, rep.AuditResults, rep.AuditIntents-rep.AuditResults),
			Action: findingAction,
		})
	}
	// RC-03：计量行数不得少于已结算条数（少一条就是「结算了但没记钱」）。
	if rep.MeterRows < rep.Reservations["settled"] {
		rep.Findings = append(rep.Findings, Finding{
			Check:  "RC-03",
			Detail: fmt.Sprintf("cost/meter=%d 少于 settled=%d", rep.MeterRows, rep.Reservations["settled"]),
			Action: findingAction,
		})
	}
	return rep, nil
}

// readRows 逐行解析 NDJSON；文件不存在返回空集，坏行按错误返回（不静默跳过）。
func readRows[T any](path string, decode func([]byte, *T) error) ([]T, error) {
	raw, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	sc := bufio.NewScanner(bytes.NewReader(raw))
	sc.Buffer(make([]byte, 0, 64*1024), 4<<20)
	out := []T{}
	n := 0
	for sc.Scan() {
		n++
		b := bytes.TrimSpace(sc.Bytes())
		if len(b) == 0 {
			continue
		}
		var row T
		if err := decode(b, &row); err != nil {
			return nil, fmt.Errorf("%s 第 %d 行不可解：%w", filepath.Base(path), n, err)
		}
		out = append(out, row)
	}
	if err := sc.Err(); err != nil {
		return nil, err
	}
	return out, nil
}
