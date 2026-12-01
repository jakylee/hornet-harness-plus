// turn 级批提交（《权威方案》§12.3 F3 的 v2 形态，P9.1 动作①）。
//
// 与 `Committer.Commit`（批级）的分工：批级只保证"这一批一次落盘"，
// 一个 turn 内仍可能落盘 4 次（`contract/ready`、计量、审批、回复各一次）。
// turn 级把**同一 turn 的多阶段事件合并为一次落盘**，同时守住三条红线：
//
//  1. **阶段缝不得断链**：后一阶段首条事件的 `prev_hash` 必须等于前一阶段末条的
//     `hash`；不符即整 turn 作废（盘与链都不动），断点类别 `phase_seam`。
//  2. **审计 checkpoint 不被跳过**：位置仍由**审计记录条数**与密度决定
//     （`planCheckpoints` 同一口径），合并只改落盘次数，不改位置。
//  3. **计量与审计不 fail-open**：任一阶段含必落事件而落盘失败，整个 turn 失败，
//     不"先写一半、失败的那半算了"。
//
// 语义等价口径：同一组事件，按"每阶段一次落盘"与"turn 内一次落盘"两种走法，
// 得到的 `seq/prev_hash/hash` 序列、运行事实摘要与 checkpoint 位置逐字相同
// （`SequenceDigest` 供向量与门禁比对）。
package groupcommit

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"strings"

	"github.com/jakylee/hornet-harness-plus/internal/basecopy/l1/factlayers"
)

// 阶段名只用于报错定位与向量标注，不参与任何语义判定。
const (
	PhaseReady = "contract/ready"
	PhaseMeter = "cost/meter"
	PhaseReply = "reply"
)

// Phase 是一个阶段产生的事件批。`Audited` 与 `Events` 一一对应：审计链上是否留记录。
type Phase struct {
	Name    string
	Events  []factlayers.Event
	Audited []bool
}

// Turn 是一个 turn 内按发生顺序排列的阶段批。
type Turn struct {
	TurnID string
	Phases []Phase
}

func (t Turn) count() int {
	n := 0
	for _, p := range t.Phases {
		n += len(p.Events)
	}
	return n
}

// CommitTurn 把整 turn 的多阶段事件合并为**一次落盘**。
//
// 判定顺序：阶段缝连贯 → 逐条必填字段 → 逐条链连续 → （一次）落盘 → 一次 append。
// 前四步任一失败都不推进内存链、不部分落盘。
func (c *Committer) CommitTurn(t Turn) (Report, error) {
	n := t.count()
	if n == 0 {
		return Report{Code: CodeOK, Writes: c.writes}, nil
	}
	if err := CheckSeams(t.Phases); err != nil {
		return Report{Code: CodeChainBreak, Break: "phase_seam", Rejected: n, Writes: c.writes}, err
	}
	for _, p := range t.Phases {
		if len(p.Audited) != 0 && len(p.Audited) != len(p.Events) {
			return Report{Code: CodeBadRequest, Rejected: n, Writes: c.writes},
				errf(CodeBadRequest, "阶段 %s 的 audited 长度 %d 与事件数 %d 不一致",
					p.Name, len(p.Audited), len(p.Events))
		}
		audited := p.Audited
		if len(audited) == 0 {
			audited = make([]bool, len(p.Events))
			for i := range audited {
				audited[i] = true
			}
		}
		for i, ev := range p.Events {
			if err := c.Enqueue(ev, audited[i]); err != nil {
				c.pending = nil
				return Report{Code: CodeBadRequest, Rejected: n, Writes: c.writes}, err
			}
		}
	}
	return c.Commit()
}

// CheckSeams 校验阶段缝：后一阶段首条的 `prev_hash` 必须等于前一阶段末条的 `hash`。
// 任一阶段内部断链不在这里判（由 `Commit` 统一按链代数判），避免两套判序。
func CheckSeams(phases []Phase) error {
	var (
		last       factlayers.Event
		hasLast    bool
		lastPhase  string
		firstEmpty string
	)
	for _, p := range phases {
		if len(p.Events) == 0 {
			if firstEmpty == "" {
				firstEmpty = p.Name
			}
			continue
		}
		if hasLast {
			if got, want := p.Events[0].PrevHash, last.Hash(); got != want {
				return &Error{Code: CodeChainBreak, Break: "phase_seam", AtSeq: p.Events[0].Seq,
					ExpectedSeq: last.Seq + 1,
					Detail: fmt.Sprintf("阶段 %s 首条 prev_hash=%s 未接 %s 末条 hash=%s",
						p.Name, short(got), lastPhase, short(want))}
			}
		}
		for i := 1; i < len(p.Events); i++ {
			if p.Events[i].PrevHash != p.Events[i-1].Hash() {
				return &Error{Code: CodeChainBreak, Break: "phase_seam", AtSeq: p.Events[i].Seq,
					ExpectedSeq: p.Events[i-1].Seq + 1,
					Detail: fmt.Sprintf("阶段 %s 内第 %d 条 prev_hash 未接上一条", p.Name, i+1)}
			}
		}
		last, hasLast, lastPhase = p.Events[len(p.Events)-1], true, p.Name
	}
	_ = firstEmpty
	return nil
}

// PhaseAudit 把整 turn 的审计标记摊平成一维，顺序与 `PlanTurn` 的事件顺序一致。
func (t Turn) PhaseAudit() []bool {
	out := make([]bool, 0, t.count())
	for _, p := range t.Phases {
		if len(p.Audited) == 0 {
			for range p.Events {
				out = append(out, true)
			}
			continue
		}
		out = append(out, p.Audited...)
	}
	return out
}

// PlanTurn 离线算出整 turn 合并后的 checkpoint 位置与批后审计计数（不推进状态），
// 供门禁核对"turn 级合并与逐阶段提交的 checkpoint 位置逐字相同"。
func PlanTurn(t Turn, sinceCP, density uint64) ([]Checkpoint, uint64) {
	firstSeq := uint64(0)
	if n := t.count(); n > 0 && len(t.Phases) > 0 && len(t.Phases[0].Events) > 0 {
		firstSeq = t.Phases[0].Events[0].Seq
	}
	return CheckpointPositions(firstSeq, t.PhaseAudit(), sinceCP, density)
}

// SequenceDigest 把事件序列摘要成 `sha256:` 前缀的短摘要：
// 逐条取 `seq|epoch|prev_hash|hash`，串行拼接后取 SHA-256。
// 用途只有一个：比对"同一组事件在两种提交走法下落成的内容是否逐字相同"。
func SequenceDigest(events []factlayers.Event) string {
	h := sha256.New()
	for _, ev := range events {
		fmt.Fprintf(h, "%d|%d|%s|%s\n", ev.Seq, ev.Epoch, ev.PrevHash, ev.Hash())
	}
	return "sha256:" + hex.EncodeToString(h.Sum(nil))
}

func short(s string) string {
	if len(s) <= 17 {
		return s
	}
	return strings.TrimSpace(s[:17]) + "…"
}
