// Package groupcommit 实现 Hub 单写者路径上的**批提交**与**落盘完整性**
// （《权威方案》§12.3 F3 group commit、§13.1 会话事实源、§10.5 + I6 审计不 fail-open）。
//
// 两个文件两种职责：
//   - `groupcommit.go`：批提交。多条事件攒成一批，**一次 append、一次落盘**；
//     批内先做链连续预判，任一条不接即整批作废（链不动、盘不写），不允许
//     "写了一半"；
//   - `landing.go`：落盘完整性。`contract/ready`、计量、审批、审计等事件标为
//     **必落**（`Required`），落盘失败必须让动作失败，不允许静默丢；审计链
//     degraded 时拒高风险（`state_change`）动作，只读动作放行但显式记账。
//
// 三条不变式（本包的口径，A/B 双侧同源）：
//  1. **批不改字节**：批提交与逐条提交得到的 `seq/epoch/prev_hash/hash` 序列逐字相同，
//     运行事实摘要相同（F3 等价）。批只改"落盘次数"，不改"落成什么"。
//  2. **审计 checkpoint 不跳过**：批提交不得因"这一批只写一次盘"而少落 checkpoint。
//     checkpoint 位置由**审计记录条数**决定（不是事件条数），本包按同一密度算出
//     位置并随事件一起进同一次落盘；未审计的事件（degraded 下的只读动作）不推进
//     计数，避免位置漂移。
//  3. **失败即整批作废**：链断裂与落盘失败都不推进内存链、不部分落盘。批被拒时
//     由调用方决定重放（outbox 属 P5.3），本包不做"晚点补"。
package groupcommit

import (
	"fmt"
	"strings"

	"github.com/jakylee/hornet-harness-plus/internal/basecopy/l1/eventchain"
	"github.com/jakylee/hornet-harness-plus/internal/basecopy/l1/factlayers"
)

// 判定码。`FACT_COMMIT_FAILED` 是本包新增：它描述的是"批没落下去"，
// 与链断裂（`FACT_CHAIN_BREAK`）是两件事——前者盘坏了，后者输入错了。
const (
	CodeOK            = "OK"
	CodeChainBreak    = "FACT_CHAIN_BREAK"
	CodeCommitFailed  = "FACT_COMMIT_FAILED"
	CodeBadRequest    = "PROTO_BAD_REQUEST"
	CodeConfigInvalid = "CONFIG_INVALID"
	CodeAuditDegraded = "AUDIT_DEGRADED"
)

// checkpoint 密度（§9.2）：minimal 不 checkpoint，standard 每 1000 条，strict 每 100 条。
// 与 `internal/l1/audit` 的档位密度同值；本包不重新定义档位，只接收密度值。
const (
	DensityMinimal  uint64 = 0
	DensityStandard uint64 = 1000
	DensityStrict   uint64 = 100
)

// Error 是带判定码与断点分类的拒绝。
type Error struct {
	Code        string
	Break       string
	AtSeq       uint64
	ExpectedSeq uint64
	Detail      string
}

func (e *Error) Error() string { return e.Code + ": " + e.Detail }

func errf(code, format string, args ...any) *Error {
	return &Error{Code: code, Detail: fmt.Sprintf(format, args...)}
}

// CodeOf 取错误里的判定码；非本包错误返回空串。
func CodeOf(err error) string {
	if e, ok := err.(*Error); ok {
		return e.Code
	}
	return ""
}

// BreakOf 取错误里的断点类别；非链断裂返回空串。
func BreakOf(err error) string {
	if e, ok := err.(*Error); ok {
		return e.Break
	}
	return ""
}

// Checkpoint 是本批内应落的审计 checkpoint 位置：`AfterSeq` 那条事件之后。
//
// 用"之后"而不是"第几条"，是因为读者要能直接拿它与审计链上的
// `audit/checkpoint` 记录对位——审计记录里记的是事件 `seq`，不是批内下标。
type Checkpoint struct {
	AfterSeq uint64 `json:"after_seq"`
}

// Write 是一次落盘的全部内容：本批事件 + 本批应补的审计 checkpoint。
//
// 二者同属一次落盘，是 F3 与 I6 的交点：checkpoint 若单独再写一次盘，
// 批就失去"一次 fsync"的意义；若被批省略，审计链上就少一道锚点。
type Write struct {
	Events      []factlayers.Event
	Checkpoints []Checkpoint
}

// Sink 是落盘端：一次调用对应一次 fsync。返回 error 表示整批没落下去。
//
// 与 `audit.Sink` 的分工：那是"一条审计记录"的 sink，这是"一批事件 + checkpoint"
// 的 sink；`landing.go` 把两者串成"审计先行、事件后落"。
type Sink interface {
	WriteBatch(Write) error
}

// SinkFunc 让普通函数满足 Sink。
type SinkFunc func(Write) error

// WriteBatch 实现 Sink。
func (f SinkFunc) WriteBatch(w Write) error { return f(w) }

// Report 是一次批提交的判定结果。`Writes` 是**累计**落盘次数，供向量核对
// "批大小只改变落盘次数、不改变落成内容"。
type Report struct {
	Code        string       `json:"code"`
	Break       string       `json:"break,omitempty"`
	AtSeq       uint64       `json:"at_seq,omitempty"`
	ExpectedSeq uint64       `json:"expected_seq,omitempty"`
	Committed   int          `json:"committed"`
	Rejected    int          `json:"rejected,omitempty"`
	Writes      uint64       `json:"writes"`
	Checkpoints []Checkpoint `json:"checkpoints,omitempty"`
}

type pendingEvent struct {
	ev      factlayers.Event
	audited bool
}

// Committer 是会话事实的批提交器：只由 Hub 侧持有，内部状态（待落批、checkpoint
// 计数、落盘次数）都在会话级锁内推进（调用方持锁，本包不加锁）。
type Committer struct {
	rt      *factlayers.Runtime
	w       *factlayers.Writer
	sink    Sink
	density uint64
	sinceCP uint64
	pending []pendingEvent
	writes  uint64
	cps     []Checkpoint
}

// NewCommitter 绑定运行事实、写者与落盘端。`density` 取审计档位密度
// （`DensityMinimal`/`DensityStandard`/`DensityStrict`，或与档位同值的自定义值）。
func NewCommitter(rt *factlayers.Runtime, w *factlayers.Writer, sink Sink, density uint64) (*Committer, error) {
	if rt == nil || w == nil {
		return nil, errf(CodeConfigInvalid, "批提交必须绑定运行事实与唯一写者")
	}
	if sink == nil {
		// 没有落盘端的批提交等于"内存里改一改就算数"，与 I6 相反，直接拒。
		return nil, errf(CodeConfigInvalid, "批提交必须有落盘端（sink 不得为空）")
	}
	return &Committer{rt: rt, w: w, sink: sink, density: density}, nil
}

// Density 返回 checkpoint 密度。
func (c *Committer) Density() uint64 { return c.density }

// Writes 返回累计落盘次数。
func (c *Committer) Writes() uint64 { return c.writes }

// Pending 返回待落批条数。
func (c *Committer) Pending() int { return len(c.pending) }

// Checkpoints 返回已随盘落下的 checkpoint 位置（累计）。
func (c *Committer) Checkpoints() []Checkpoint { return append([]Checkpoint{}, c.cps...) }

// Head 返回**含待落批**的链头：调用方据此派生下一条事件的 `seq/prev_hash`，
// 不必等落盘。
func (c *Committer) Head() eventchain.Head {
	if n := len(c.pending); n > 0 {
		last := c.pending[n-1].ev
		return eventchain.Head{Seq: last.Seq, Epoch: last.Epoch, Hash: last.Hash()}
	}
	return c.rt.ChainHead()
}

// Enqueue 把一条事件加入待落批。`audited` 表示这条事件是否会在审计链上留记录：
// checkpoint 位置按**审计记录**计数，未审计的事件不推进计数。
func (c *Committer) Enqueue(ev factlayers.Event, audited bool) error {
	if strings.TrimSpace(ev.Type) == "" || strings.TrimSpace(ev.SceneRef) == "" {
		return errf(CodeBadRequest, "事件缺 type 或 scene_ref")
	}
	c.pending = append(c.pending, pendingEvent{ev: ev, audited: audited})
	return nil
}

// Commit 把待落批一次写入盘并一次追加进内存链。
//
// 判定顺序：批内必填字段 → 批内链连续（任一不接即整批拒）→ 一次落盘 → 一次 append。
// 前两步失败时盘与链都不动；落盘失败同样不推进链（否则下一条会指向一条没落盘的
// 记录，链上出现无法验证的空洞）。
func (c *Committer) Commit() (Report, error) {
	n := len(c.pending)
	if n == 0 {
		// 空批不落盘：一次空 fsync 只买来日志噪音。
		return Report{Code: CodeOK, Writes: c.writes}, nil
	}

	head := c.rt.ChainHead()
	for i, p := range c.pending {
		if strings.TrimSpace(p.ev.Type) == "" || strings.TrimSpace(p.ev.SceneRef) == "" {
			c.pending = nil
			return Report{Code: CodeBadRequest, Rejected: n, Writes: c.writes},
				errf(CodeBadRequest, "批内第 %d 条事件缺 type 或 scene_ref", i+1)
		}
		next, er, err := eventchain.Append(head, eventchain.Link{
			Seq:      p.ev.Seq,
			Epoch:    p.ev.Epoch,
			PrevHash: p.ev.PrevHash,
			Hash:     p.ev.Hash(),
		})
		if err != nil {
			c.pending = nil
			rep := Report{Code: CodeChainBreak, Break: er.Break, AtSeq: er.AtSeq,
				ExpectedSeq: er.ExpectedSeq, Rejected: n, Writes: c.writes}
			return rep, &Error{Code: CodeChainBreak, Break: rep.Break, AtSeq: rep.AtSeq,
				ExpectedSeq: rep.ExpectedSeq, Detail: fmt.Sprintf("批内第 %d 条断链: %s", i+1, err.Error())}
		}
		head = next
	}

	cps, newSince := c.planCheckpoints()

	wr := Write{Events: make([]factlayers.Event, n), Checkpoints: cps}
	for i := range c.pending {
		wr.Events[i] = c.pending[i].ev
	}
	if err := c.sink.WriteBatch(wr); err != nil {
		c.pending = nil
		return Report{Code: CodeCommitFailed, Rejected: n, Writes: c.writes, Checkpoints: cps},
			errf(CodeCommitFailed, "整批 %d 条未落盘：%v", n, err)
	}

	for _, p := range c.pending {
		if err := c.rt.Append(c.w, p.ev); err != nil {
			// 预判已过，走到这里意味着两次判定口径不一致（实现错误）。
			return Report{Code: CodeChainBreak, Rejected: n, Writes: c.writes},
				errf(CodeChainBreak, "落盘后追加失败（预判与追加口径不一致）：%v", err)
		}
	}
	c.writes++
	c.sinceCP = newSince
	c.cps = append(c.cps, cps...)
	c.pending = nil
	return Report{Code: CodeOK, Committed: n, Writes: c.writes, Checkpoints: cps}, nil
}

// planCheckpoints 算出本批应落的 checkpoint 位置与批后计数（不推进状态）：
// 每累计到 `density` 条**审计记录**落一个，位置取那条事件的 `seq`。
func (c *Committer) planCheckpoints() ([]Checkpoint, uint64) {
	if c.density == 0 {
		return nil, 0
	}
	var out []Checkpoint
	since := c.sinceCP
	for _, p := range c.pending {
		if !p.audited {
			continue
		}
		since++
		if since >= c.density {
			out = append(out, Checkpoint{AfterSeq: p.ev.Seq})
			since = 0
		}
	}
	return out, since
}

// CheckpointPositions 按同一口径**离线**算出一段事件的 checkpoint 位置，
// 供门禁与审计链上的实际 `audit/checkpoint` 记录交叉核对（不推进任何状态）。
//
// `firstSeq` 是这段事件首条的 `seq`，`audited` 与逐条事件的审计与否一一对应。
func CheckpointPositions(firstSeq uint64, audited []bool, sinceCP, density uint64) ([]Checkpoint, uint64) {
	if density == 0 {
		return nil, 0
	}
	var out []Checkpoint
	since := sinceCP
	for i, a := range audited {
		if !a {
			continue
		}
		since++
		if since >= density {
			out = append(out, Checkpoint{AfterSeq: firstSeq + uint64(i)})
			since = 0
		}
	}
	return out, since
}

// Digest 返回运行事实摘要（与 `factlayers.Runtime.Digest` 同口径），
// 供门禁核对"批提交前后摘要一致"。
func (c *Committer) Digest() string { return c.rt.Digest() }
