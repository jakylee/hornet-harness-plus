// Package outbox 实现 P5.3 的 Node 侧待发队列与 Hub 侧幂等去重（《权威方案》§13.2）：
// `outbox ≤200 条/会话；超限拒新 intent 并提示，不静默丢；重连按 intent_id 幂等
// 重放（Hub 24h 去重）`。
//
// 四条边界：
//  1. **满就拒，不淘汰**：容量满了拒**新** intent 并把错误交回调用方提示用户；
//     绝不为了腾位置丢掉已经在队列里的旧 intent——旧的那条用户已经看到"已提交"。
//  2. **落盘先行**：Durable 模式下先持久化候选态，写成功才换内存态。反过来
//     （先改内存再落盘）在崩溃时会丢一条用户以为已排队的 intent。
//  3. **写必须在线**：离线只允许只读缓存展示；写 intent 离线即拒（§13.2），
//     不和"排队等上线"混为一谈——排队是联网后 hub 不可达时的行为，不是离线编辑。
//  4. **去重窗是 Hub 侧的记忆**：Node 重放可能重复（ack 丢包），Hub 按 `intent_id`
//     记住 24h 内的 `seq`，重放命中即回原 `seq`、不新增事件。窗口按"边界即过期"
//     计算：`now - at >= window` 已滑出（与 P5.1 归因窗口同一口径）。
//
// 队列与去重都**不做业务判断**（不判审批、不判配额）：那是 Hub 写入路径的事。
package outbox

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/jakylee/hornet-harness-plus/internal/basecopy/protocol/jcs"
)

// 判定码。`SESSION_OUTBOX_FULL` / `SESSION_OFFLINE_WRITE` / `SESSION_OUTBOX_UNPERSISTED`
// 是本包新增的会话层拒绝码（不进 §14.3 协议错误码表，不动 `hbs/8` 字节）。
const (
	CodeOK             = "OK"
	CodeFull           = "SESSION_OUTBOX_FULL"
	CodeOfflineWrite   = "SESSION_OFFLINE_WRITE"
	CodeUnpersisted    = "SESSION_OUTBOX_UNPERSISTED"
	CodeConfigInvalid  = "CONFIG_INVALID"
	CodeBadRequest     = "PROTO_BAD_REQUEST"
	DefaultCapacity    = 200
	MaxCapacity        = 200
	DefaultDedupeSecs  = 86400
	MaxDedupeSecs      = 86400
	stateTagOutbox     = "hbs/8|sync|outbox|"
	stateTagDedupeHead = "hbs/8|sync|dedupe|"
)

// Error 是带判定码的拒绝；调用方按码判定，不看文案。
type Error struct {
	Code   string
	Detail string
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

// Entry 是一条待发的用户意图。`intent_id` 是幂等键，也是去重键。
type Entry struct {
	IntentID      string `json:"intent_id"`
	UserID        string `json:"user_id"`
	Type          string `json:"type"`
	PayloadDigest string `json:"payload_digest,omitempty"`
	// EnqueuedAt 是入队时刻（unix 秒）；用于诊断与"重放多久之后才算过期"的核对。
	EnqueuedAt int64 `json:"enqueued_at"`
}

// Store 是本地持久化端：返回 error 表示这条没写下去。
type Store func(state []byte) error

// Outbox 是一个会话的待发队列（FIFO）。零值不可用，须经 `New`/`NewDurable`。
type Outbox struct {
	capacity int
	store    Store
	entries  []Entry
}

// New 构造**内存态**队列（测试与只读演练用）。
func New(capacity int) (*Outbox, error) { return NewDurable(capacity, nil) }

// NewDurable 构造带持久化端的队列；`store` 为 nil 即内存态。
func NewDurable(capacity int, store Store) (*Outbox, error) {
	if capacity <= 0 {
		capacity = DefaultCapacity
	}
	if capacity > MaxCapacity {
		// §13.2 的 200 是硬上限：放宽就是换了一条产品规则，不是配置。
		return nil, errf(CodeConfigInvalid, "outbox 容量 %d 超过上限 %d（不可放宽）", capacity, MaxCapacity)
	}
	return &Outbox{capacity: capacity, store: store}, nil
}

// Len 返回当前条数。
func (o *Outbox) Len() int { return len(o.entries) }

// Capacity 返回容量。
func (o *Outbox) Capacity() int { return o.capacity }

// Full 报告是否已满。
func (o *Outbox) Full() bool { return len(o.entries) >= o.capacity }

// Pending 返回待发条目副本（FIFO 序）。
func (o *Outbox) Pending() []Entry { return append([]Entry{}, o.entries...) }

// Enqueue 入队一条 intent。
//
// 顺序：必填校验 → 重复 intent_id 幂等返回 → 容量判定 → 持久化候选态 → 换内存态。
// 重复入队**不改**已有条目的位置与时间：重试同一条 intent 不应把它排到队尾。
func (o *Outbox) Enqueue(e Entry) error {
	if strings.TrimSpace(e.IntentID) == "" {
		return errf(CodeBadRequest, "outbox 条目缺 intent_id")
	}
	if strings.TrimSpace(e.UserID) == "" {
		return errf(CodeBadRequest, "outbox 条目缺 user_id")
	}
	if strings.TrimSpace(e.Type) == "" {
		return errf(CodeBadRequest, "outbox 条目缺 type")
	}
	for _, old := range o.entries {
		if old.IntentID == e.IntentID {
			return nil
		}
	}
	if o.Full() {
		return errf(CodeFull, "outbox 已满（%d 条），拒绝新 intent %s；队列内容不淘汰", o.capacity, e.IntentID)
	}
	next := append(append([]Entry{}, o.entries...), e)
	if err := o.persist(next); err != nil {
		return err
	}
	o.entries = next
	return nil
}

// Ack 移除已被 Hub 确认的条目（Hub 回了 `ack {seq}`）。
//
// 返回 false 表示该 `intent_id` 不在队列里（重复 ack 或已被移除），不算错误。
// 持久化失败时**不移除**：宁可重放一次（Hub 去重兜底），也不能"内存里没了、盘上还在"。
func (o *Outbox) Ack(intentID string) (bool, error) {
	idx := -1
	for i, e := range o.entries {
		if e.IntentID == intentID {
			idx = i
			break
		}
	}
	if idx < 0 {
		return false, nil
	}
	next := append(append([]Entry{}, o.entries[:idx]...), o.entries[idx+1:]...)
	if err := o.persist(next); err != nil {
		return false, err
	}
	o.entries = next
	return true, nil
}

// persist 把候选态落到本地盘；内存态模式直接通过。
func (o *Outbox) persist(entries []Entry) error {
	if o.store == nil {
		return nil
	}
	body, err := encodeState(entries)
	if err != nil {
		return errf(CodeUnpersisted, "outbox 序列化失败：%v", err)
	}
	if err := o.store(body); err != nil {
		return errf(CodeUnpersisted, "outbox 落盘失败：%v", err)
	}
	return nil
}

// Digest 是队列内容摘要（落盘字节的摘要），供"重放前后队列一致"核对。
func (o *Outbox) Digest() string {
	body, err := encodeState(o.entries)
	if err != nil {
		return ""
	}
	sum := sha256.Sum256(append([]byte(stateTagOutbox), body...))
	return "sha256:" + hex.EncodeToString(sum[:])
}

func encodeState(entries []Entry) ([]byte, error) {
	list := make([]any, 0, len(entries))
	for _, e := range entries {
		m := map[string]any{
			"intent_id":   e.IntentID,
			"user_id":     e.UserID,
			"type":        e.Type,
			"enqueued_at": float64(e.EnqueuedAt),
		}
		if e.PayloadDigest != "" {
			m["payload_digest"] = e.PayloadDigest
		}
		list = append(list, m)
	}
	return jcs.Canonicalize(map[string]any{"entries": list})
}

// Admit 判定一次交互是否放行：写必须在线；只读可离线（§13.2）。
func Admit(online, write bool) error {
	if !write {
		return nil
	}
	if !online {
		return errf(CodeOfflineWrite, "写操作必须在线：离线只允许只读缓存展示")
	}
	return nil
}

// Dedupe 是 Hub 侧的 24h 幂等去重窗。
type Dedupe struct {
	window int64
	seen   map[string]dedupeEntry
}

type dedupeEntry struct {
	Seq uint64
	At  int64
}

// NewDedupe 构造去重窗（秒）。窗口只能收紧不能放宽：`> 86400` 即配置错。
func NewDedupe(window int64) (*Dedupe, error) {
	if window <= 0 {
		window = DefaultDedupeSecs
	}
	if window > MaxDedupeSecs {
		return nil, errf(CodeConfigInvalid, "去重窗 %ds 超过上限 %ds（不可放宽）", window, MaxDedupeSecs)
	}
	return &Dedupe{window: window, seen: map[string]dedupeEntry{}}, nil
}

// Window 返回窗口秒数。
func (d *Dedupe) Window() int64 { return d.window }

// Expired 判定一条记忆是否已滑出窗口：`now - at >= window` 即过期（边界即过期）。
func (d *Dedupe) Expired(at, now int64) bool { return now-at >= d.window }

// Lookup 查 `intent_id` 的原 `seq`；过期即视为未见过（并顺手清掉该条）。
func (d *Dedupe) Lookup(intentID string, now int64) (uint64, bool) {
	e, ok := d.seen[intentID]
	if !ok {
		return 0, false
	}
	if d.Expired(e.At, now) {
		delete(d.seen, intentID)
		return 0, false
	}
	return e.Seq, true
}

// Remember 记住一次已落链的提交。
func (d *Dedupe) Remember(intentID string, seq uint64, now int64) {
	if strings.TrimSpace(intentID) == "" {
		return
	}
	d.seen[intentID] = dedupeEntry{Seq: seq, At: now}
}

// Len 返回窗口内的记忆条数（先按 `now` 清理过期项）。
func (d *Dedupe) Len(now int64) int {
	for id, e := range d.seen {
		if d.Expired(e.At, now) {
			delete(d.seen, id)
		}
	}
	return len(d.seen)
}

// ReplayItem 是一条重放结果：`Replayed` 为真表示命中 Hub 去重、复用原 `seq`。
type ReplayItem struct {
	IntentID string `json:"intent_id"`
	Seq      uint64 `json:"seq"`
	Replayed bool   `json:"replayed"`
}

// Replay 按 FIFO 重放队列：命中去重的复用原 `seq`（不新增事件），否则占用
// `headSeq+1` 起的新位置并记入去重窗。返回逐条结果与重放后的链头位置。
//
// 这里**不删条目**：只有收到 Hub 的 `ack` 才移除（`Ack`），否则重放途中再次断线
// 会丢掉刚提交但未 ack 的 intent。
func Replay(entries []Entry, d *Dedupe, now int64, headSeq uint64) ([]ReplayItem, uint64) {
	items := make([]ReplayItem, 0, len(entries))
	for _, e := range entries {
		if seq, ok := d.Lookup(e.IntentID, now); ok {
			items = append(items, ReplayItem{IntentID: e.IntentID, Seq: seq, Replayed: true})
			continue
		}
		headSeq++
		d.Remember(e.IntentID, headSeq, now)
		items = append(items, ReplayItem{IntentID: e.IntentID, Seq: headSeq})
	}
	return items, headSeq
}

// DedupeDigest 是去重窗的摘要（窗口 + 条数），供审计与向量核对。
func (d *Dedupe) DedupeDigest(now int64) string {
	head := map[string]any{
		"window": float64(d.window),
		"count":  float64(d.Len(now)),
	}
	body, err := jcs.Canonicalize(head)
	if err != nil {
		return ""
	}
	sum := sha256.Sum256(append([]byte(stateTagDedupeHead), body...))
	return "sha256:" + hex.EncodeToString(sum[:])
}

// MarshalState 暴露队列序列化字节（供调用方自行落盘与核对）。
func (o *Outbox) MarshalState() ([]byte, error) { return encodeState(o.entries) }

// UnmarshalState 从持久化字节恢复队列（崩溃重启路径）：容量必须够装。
func (o *Outbox) UnmarshalState(raw []byte) error {
	var doc struct {
		Entries []Entry `json:"entries"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		return errf(CodeBadRequest, "outbox 状态解析失败：%v", err)
	}
	if len(doc.Entries) > o.capacity {
		return errf(CodeFull, "恢复的 outbox 有 %d 条，超过容量 %d", len(doc.Entries), o.capacity)
	}
	o.entries = doc.Entries
	return nil
}
