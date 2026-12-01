// Package meterwriter 实现 `cost/meter` 的 **Hub 单写计量子流**（《权威方案》§11.2、
// §5.8、§13.1「Hub 唯一 append」）。
//
// 三条不变式（与 §11.2 逐条对应）：
//  1. **只有 Hub 写**：`New` 只接受 `Role=hub`；Node 一侧拿不到 `Sink`，只能提交
//     `NodeReport`，由 Hub 落盘（`executor=node`）。`NodeReport` **没有** `executor`
//     字段——执行侧标注由写者按"上报路径"决定，而不是由上报者自述，故无法伪造。
//  2. **动作完成即落**：单次动作（`tool`/`memory`/`reflection`、Hub 侧非流式 `llm`）走
//     `Record`，立即 append；LLM 流式走 `Chunk` 累加、`EndTurn` 在回合结束时**合并为一条**
//     落盘，不逐 chunk 写事件（否则同一回合的同一笔账会被拆成上百条事实）。
//  3. **不新增事实源**：`duration_ms` 只随事件透传（遥测复用），不另建 profiling 栈；
//     本包无任何网络依赖，计量不上行请求，故"`soft_limit=null` 零额外往返"是结构性成立，
//     不是靠开关省下来的。
//
// 边界：**不含**累计账本与三级裁决（P8.2，`decisions.md#D-073`）。本包只决定"写什么、
// 谁写、什么时候写"，不决定"超没超"。
package meterwriter

import (
	"fmt"
	"sort"
	"strings"
	"sync"

	"github.com/jakylee/hornet-harness-plus/internal/basecopy/l1/budgetpre"
	"github.com/jakylee/hornet-harness-plus/internal/basecopy/l1/costmeter"
)

// Event 是落盘的计量事件，形状与 §11.2 一致（单点定义在 `budgetpre`）。
type Event = budgetpre.Meter

// NodeReport 是 Node 侧唯一可以提交的东西：数据，不是事件。
//
// 刻意不含 `executor`：`executor=node` 由写者按"经上报路径"给出，Node 无法把自己标成
// `hub`，也无法标成"不是自己算的"。`digest` 仍由调用方给出（事件摘要进审计链）。
type NodeReport struct {
	TurnID     string
	UserID     string
	Source     string
	Unit       string
	Amount     float64
	SceneRef   string
	SessionID  string
	TS         int64
	Digest     string
	DurationMS *int64
	Shadow     *budgetpre.ShadowCost
}

// Chunk 是流式累加的一小段：**不是事件**，故不带 `digest`（一条未完成的分片没有事件摘要，
// 给它编一个摘要等于凭空造事实）。回合结束时由 `EndTurn` 接收整回合的 `digest`。
type Chunk struct {
	TurnID     string
	UserID     string
	Source     string
	Unit       string
	Amount     float64
	SceneRef   string
	SessionID  string
	TS         int64
	DurationMS *int64
}

// 角色取值：写者只允许 Hub（§13.1），Node 侧不存在"写者"这一角色。
const RoleHub = "hub"

// 判定码：写者角色错用沿用 §13.1 的 `FACT_SECOND_WRITER`，不另造同义词；
// 形态错误一律 `CONFIG_INVALID`（与 §11.2 的既有码一致，不新增错误码）。
const (
	CodeOK            = budgetpre.CodeOK
	CodeSecondWriter  = "FACT_SECOND_WRITER"
	CodeConfigInvalid = budgetpre.CodeConfigInvalid
)

// 判定细节（只进审计与向量，不外发文案）。
const (
	DetailNotHub              = "METER_WRITER_NOT_HUB"
	DetailNoSink              = "METER_WRITER_NO_SINK"
	DetailMissingField        = budgetpre.DetailMissingField
	DetailChunkGap            = "METER_CHUNK_MISSING_FIELD"
	DetailChunkCtxMismatch    = "METER_CHUNK_CONTEXT_MISMATCH"
	DetailChunkNegativeAmount = "METER_CHUNK_NEGATIVE_AMOUNT"
)

// Error 是带判定码的拒绝；调用方按码判定，不看文案。
type Error struct {
	Code   string
	Detail string
}

func (e *Error) Error() string { return e.Code + ": " + e.Detail }

// CodeOf 取错误里的判定码；非本包错误返回空串。
func CodeOf(err error) string {
	if e, ok := err.(*Error); ok {
		return e.Code
	}
	return ""
}

// Sink 是 Hub 的 append-only 事实链写入口（运行期由事实源实现；向量里是内存桩）。
type Sink interface {
	Append(ev Event) error
}

// Config 是写者配置。
type Config struct {
	// Role 必须是 `hub`；Node 侧不构造写者，只构造 `NodeReport`。
	Role string
	// Sink 是 Hub 侧 append 入口；为空即拒绝构造（没有事实链就没有计量）。
	Sink Sink
}

// Metrics 是零开销证据的读数：`Appends` 与 `Chunks` 的比值说明"每回合一条"，
// `Rejected` 说明拒绝不是静默丢弃。
type Metrics struct {
	Appends  int
	Chunks   int
	Rejected int
	Turns    int
}

// groupKey 决定哪些分片可以合并：`source` 与 `unit` 任一不同就不可相加
// （`token` 与 `call` 相加没有意义，混单位求和等于伪造计量）。
type groupKey struct {
	Source string
	Unit   string
}

// pending 是一个回合内某（source, unit）组的累加状态。
type pending struct {
	userID     string
	sceneRef   string
	sessionID  string
	amount     float64
	ts         int64
	durationMS *int64
	chunks     int
}

// Writer 是 Hub 侧唯一写者。并发安全（同一 Hub 内多会话并发计量）。
type Writer struct {
	mu    sync.Mutex
	sink  Sink
	turns map[string]map[groupKey]*pending
	m     Metrics
	tally costmeter.Tally
}

// New 构造写者；非 Hub 角色或缺 Sink 一律拒绝（fail-closed，不做"降级成只读"）。
func New(cfg Config) (*Writer, error) {
	if cfg.Role != RoleHub {
		return nil, &Error{Code: CodeSecondWriter, Detail: DetailNotHub}
	}
	if cfg.Sink == nil {
		return nil, &Error{Code: CodeConfigInvalid, Detail: DetailNoSink}
	}
	return &Writer{sink: cfg.Sink, turns: map[string]map[groupKey]*pending{}}, nil
}

// Record 落一条"动作完成即落"的计量事件（`tool`/`memory`/`reflection` 与 Hub 侧非流式 `llm`）。
func (w *Writer) Record(ev Event) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.appendLocked(ev)
}

// Chunk 累加一段流式输出。上下文（用户/场景/会话）在同一回合的同一组内必须一致，
// 不一致即拒——否则合并出来的事件会同时属于两个人或两个场景。
func (w *Writer) Chunk(c Chunk) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if strings.TrimSpace(c.TurnID) == "" || strings.TrimSpace(c.UserID) == "" ||
		strings.TrimSpace(c.SceneRef) == "" || strings.TrimSpace(c.SessionID) == "" ||
		strings.TrimSpace(c.Source) == "" || strings.TrimSpace(c.Unit) == "" {
		w.m.Rejected++
		return &Error{Code: CodeConfigInvalid, Detail: DetailChunkGap}
	}
	if c.Amount < 0 {
		w.m.Rejected++
		return &Error{Code: CodeConfigInvalid, Detail: DetailChunkNegativeAmount}
	}
	groups, ok := w.turns[c.TurnID]
	if !ok {
		groups = map[groupKey]*pending{}
		w.turns[c.TurnID] = groups
	}
	k := groupKey{Source: c.Source, Unit: c.Unit}
	p, ok := groups[k]
	if !ok {
		p = &pending{userID: c.UserID, sceneRef: c.SceneRef, sessionID: c.SessionID, ts: c.TS}
		groups[k] = p
	} else if p.userID != c.UserID || p.sceneRef != c.SceneRef || p.sessionID != c.SessionID {
		w.m.Rejected++
		return &Error{Code: CodeConfigInvalid, Detail: DetailChunkCtxMismatch}
	}
	p.amount += c.Amount
	p.chunks++
	if p.ts == 0 {
		p.ts = c.TS
	}
	if c.DurationMS != nil {
		if p.durationMS == nil {
			v := *c.DurationMS
			p.durationMS = &v
		} else {
			*p.durationMS += *c.DurationMS
		}
	}
	w.m.Chunks++
	return nil
}

// EndTurn 在回合结束时把该回合累加的分片**合并**为事件落盘，返回合并出的事件（按
// `source`、`unit` 排序，保证同输入同顺序）。
//
// 规则：
//   - 该回合没有分片时不产生事件（空回合不落空事件，否则计量流水里全是噪声）；
//   - `digest` 必填：整回合的事件摘要由调用方在完成时给出，分片没有摘要；
//   - 全部事件先构造并校验，再统一 append——校验失败不留半条；
//   - 二次 `EndTurn` 返回空（幂等），不重复落账。
func (w *Writer) EndTurn(turnID, digest string) ([]Event, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	groups, ok := w.turns[turnID]
	if !ok || len(groups) == 0 {
		delete(w.turns, turnID)
		return nil, nil
	}
	keys := make([]groupKey, 0, len(groups))
	for k := range groups {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool {
		if keys[i].Source != keys[j].Source {
			return keys[i].Source < keys[j].Source
		}
		return keys[i].Unit < keys[j].Unit
	})
	events := make([]Event, 0, len(keys))
	for _, k := range keys {
		p := groups[k]
		ev := Event{
			TurnID: turnID, UserID: p.userID, Source: k.Source, Unit: k.Unit, Amount: p.amount,
			SceneRef: p.sceneRef, SessionID: p.sessionID, TS: p.ts, Digest: digest,
			DurationMS: p.durationMS, Executor: budgetpre.ExecutorHub,
		}
		if err := costmeter.Validate(ev); err != nil {
			w.m.Rejected++
			return nil, asError(err)
		}
		events = append(events, ev)
	}
	for _, ev := range events {
		if err := w.sink.Append(ev); err != nil {
			w.m.Rejected++
			return nil, err
		}
		w.m.Appends++
		w.tally.Observe(ev)
	}
	delete(w.turns, turnID)
	w.m.Turns++
	return events, nil
}

// AdoptNodeReport 接收 Node 回报并**由 Hub 落盘**（`executor=node`）。
//
// 这是 `executor:node` 的唯一入口：Node 报数据、Hub 写事件，不新增事实源。
func (w *Writer) AdoptNodeReport(rep NodeReport) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	ev := Event{
		TurnID: rep.TurnID, UserID: rep.UserID, Source: rep.Source, Unit: rep.Unit,
		Amount: rep.Amount, SceneRef: rep.SceneRef, SessionID: rep.SessionID, TS: rep.TS,
		Digest: rep.Digest, DurationMS: rep.DurationMS, Executor: budgetpre.ExecutorNode,
		Shadow: rep.Shadow,
	}
	return w.appendLocked(ev)
}

// Metrics 返回当前读数（拷贝，不含内部状态）。
func (w *Writer) Metrics() Metrics {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.m
}

// Attribution 返回计量归因完整率读数（§11.4 指标）。
func (w *Writer) Attribution() (total, complete int, rate float64) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.tally.Report()
}

// appendLocked 校验后落盘；校验是写前门槛，不是事后统计。
func (w *Writer) appendLocked(ev Event) error {
	if err := costmeter.Validate(ev); err != nil {
		w.m.Rejected++
		return asError(err)
	}
	if err := w.sink.Append(ev); err != nil {
		w.m.Rejected++
		return err
	}
	w.m.Appends++
	w.tally.Observe(ev)
	return nil
}

// asError 把预算侧的判定错误折成本包错误，保持调用方只认一种错误类型。
func asError(err error) error {
	if e, ok := err.(*budgetpre.Error); ok {
		return &Error{Code: e.Code, Detail: e.Detail}
	}
	return &Error{Code: CodeConfigInvalid, Detail: fmt.Sprintf("UNCLASSIFIED:%v", err)}
}
