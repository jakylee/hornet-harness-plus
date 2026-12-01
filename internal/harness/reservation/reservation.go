// Package reservation 是模型调用的预占账本：`reserved → settled | refunded | unknown`。
//
// 三条硬边界（A-02 §2.4、§2.5）：
//  1. 本账本只承载**控制状态**（请求号、预占额度、provider 幂等键、状态），不是计费依据；
//     金额真值只有 `cost/meter` 一处，这里不写第二套审计、也不累计金额；
//  2. 幂等键是 `(intent_id, turn_id, provider, call_index)`；每次转换幂等且可重放，
//     先写盘（append + fsync）再改内存；
//  3. 无法证明「未调用」或「已退款」的一律进 `unknown`，禁止自动重试与自动退款。
package reservation

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"time"
)

// State 是预占状态。
type State string

const (
	// Reserved 已预占、调用未结算。
	Reserved State = "reserved"
	// Settled 已结算：必须能在 `cost/meter` 里找到同回合、同摘要的一条。
	Settled State = "settled"
	// Refunded 已退款：只在可证明「未送达」或「提供方明确未受理」时使用。
	Refunded State = "refunded"
	// Unknown 无法判定：禁止自动重试、禁止自动退款，等对账或人工裁决。
	Unknown State = "unknown"
)

// Key 是结算幂等键。
type Key struct {
	IntentID  string `json:"intent_id"`
	TurnID    string `json:"turn_id"`
	Provider  string `json:"provider"`
	CallIndex int    `json:"call_index"`
}

// String 返回稳定的键串（日志与报告用）。
func (k Key) String() string {
	return fmt.Sprintf("%s|%s|%s|%d", k.IntentID, k.TurnID, k.Provider, k.CallIndex)
}

// Record 是一条预占记录。`MeterDigest` 是结算时写进 `cost/meter` 的事件摘要，
// IC-04 用它把 settled 与计量行连起来（契约不扩字段，摘要由三元组稳定派生）。
type Record struct {
	Key
	RequestID   string  `json:"request_id"`
	ApprovalRef string  `json:"approval_ref"`
	Quota       float64 `json:"quota"`
	State       State   `json:"state"`
	Reason      string  `json:"reason,omitempty"`
	Amount      float64 `json:"amount,omitempty"`
	MeterTurnID string  `json:"meter_turn_id,omitempty"`
	MeterDigest string  `json:"meter_digest,omitempty"`
	UpdatedAtMS int64   `json:"updated_at_ms"`
}

// ErrConflict 是状态机冲突：终结态不再接受其它转换。
var ErrConflict = errors.New("reservation: 状态机冲突")

// Ledger 是 append-only 的预占账本；一行一次转换。
type Ledger struct {
	mu   sync.Mutex
	path string
	f    *os.File
	m    map[string]Record
	rows int
}

// Open 打开（或新建）账本并重放最后状态。坏行按错误返回，不静默跳过。
func Open(path string) (*Ledger, error) {
	l := &Ledger{path: path, m: map[string]Record{}}
	raw, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return l, nil
	}
	if err != nil {
		return nil, err
	}
	sc := bufio.NewScanner(bytes.NewReader(raw))
	sc.Buffer(make([]byte, 0, 64*1024), 1<<20)
	n := 0
	for sc.Scan() {
		n++
		b := sc.Bytes()
		if len(b) == 0 {
			continue
		}
		var rec Record
		if err := json.Unmarshal(b, &rec); err != nil {
			return nil, fmt.Errorf("reservation: 第 %d 行不可解：%w", n, err)
		}
		if rec.IntentID == "" || rec.TurnID == "" || rec.Provider == "" {
			return nil, fmt.Errorf("reservation: 第 %d 行缺幂等键", n)
		}
		if !validState(rec.State) {
			return nil, fmt.Errorf("reservation: 第 %d 行状态非法 %q", n, rec.State)
		}
		l.m[rec.Key.String()] = rec
	}
	if err := sc.Err(); err != nil {
		return nil, err
	}
	l.rows = n
	return l, nil
}

// NewMemory 是不落盘的账本（单测与无数据目录装配用）。
func NewMemory() *Ledger { return &Ledger{m: map[string]Record{}} }

// Path 返回账本路径。
func (l *Ledger) Path() string { return l.path }

// Close 关掉常开句柄。
func (l *Ledger) Close() error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.f == nil {
		return nil
	}
	err := l.f.Close()
	l.f = nil
	return err
}

// Get 取一条记录。
func (l *Ledger) Get(k Key) (Record, bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	r, ok := l.m[k.String()]
	return r, ok
}

// All 按稳定顺序返回全部记录（报告用）。
func (l *Ledger) All() []Record {
	l.mu.Lock()
	defer l.mu.Unlock()
	out := make([]Record, 0, len(l.m))
	for _, r := range l.m {
		out = append(out, r)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Key.String() < out[j].Key.String() })
	return out
}

// Reserve 写一条预占。已存在且处于可重试状态时返回原记录（幂等）；
// 已终结（refunded / unknown）时返回冲突——那个键的调用已经下线，重试必须换 call_index。
func (l *Ledger) Reserve(rec Record) (Record, bool, error) {
	if rec.IntentID == "" || rec.TurnID == "" || rec.Provider == "" {
		return Record{}, false, fmt.Errorf("reservation: 缺幂等键")
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if prev, ok := l.m[rec.Key.String()]; ok {
		// 只有「已预占、未结算」可以复用：它代表同一次调用的续跑。
		// 已结算/已退款/unknown 都是终结态，重放必须被上层去重挡住，不能在这里悄悄再来一次。
		if prev.State == Reserved {
			return prev, false, nil
		}
		return prev, false, fmt.Errorf("%w: %s 已是 %s", ErrConflict, prev.Key.String(), prev.State)
	}
	rec.State = Reserved
	if rec.UpdatedAtMS == 0 {
		rec.UpdatedAtMS = time.Now().UnixMilli()
	}
	if err := l.appendLocked(rec); err != nil {
		return Record{}, false, err
	}
	l.m[rec.Key.String()] = rec
	return rec, true, nil
}

// Settle 把 reserved 转 settled。已 settled 幂等返回；其他状态冲突。
func (l *Ledger) Settle(k Key, amount float64, meterTurnID, meterDigest string) (Record, error) {
	return l.transition(k, Settled, func(r *Record) error {
		if r.State == Settled {
			return nil
		}
		if r.State != Reserved {
			return fmt.Errorf("%w: %s 处于 %s，不能结算", ErrConflict, k.String(), r.State)
		}
		r.Amount = amount
		r.MeterTurnID = meterTurnID
		r.MeterDigest = meterDigest
		r.Reason = ""
		return nil
	})
}

// Refund 把 reserved 转 refunded；原因只进审计。
func (l *Ledger) Refund(k Key, reason string) (Record, error) {
	return l.transition(k, Refunded, func(r *Record) error {
		if r.State == Refunded {
			return nil
		}
		if r.State != Reserved {
			return fmt.Errorf("%w: %s 处于 %s，不能退款", ErrConflict, k.String(), r.State)
		}
		r.Reason = reason
		return nil
	})
}

// MarkUnknown 把 reserved 转 unknown：无法证明未调用，等对账。
func (l *Ledger) MarkUnknown(k Key, reason string) (Record, error) {
	return l.transition(k, Unknown, func(r *Record) error {
		if r.State == Unknown {
			return nil
		}
		if r.State != Reserved {
			return fmt.Errorf("%w: %s 处于 %s，不能转 unknown", ErrConflict, k.String(), r.State)
		}
		r.Reason = reason
		return nil
	})
}

func (l *Ledger) transition(k Key, want State, apply func(*Record) error) (Record, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	cur, ok := l.m[k.String()]
	if !ok {
		return Record{}, fmt.Errorf("reservation: %s 未预占", k.String())
	}
	next := cur
	if err := apply(&next); err != nil {
		return cur, err
	}
	if cur.State == want {
		return cur, nil // 幂等：同状态不重复写盘
	}
	next.State = want
	next.UpdatedAtMS = time.Now().UnixMilli()
	if err := l.appendLocked(next); err != nil {
		return cur, err
	}
	l.m[k.String()] = next
	return next, nil
}

// appendLocked 追加一行并 fsync：返回成功即已在盘上。
func (l *Ledger) appendLocked(rec Record) error {
	if l.path == "" {
		return nil
	}
	if l.f == nil {
		if err := os.MkdirAll(filepath.Dir(l.path), 0o700); err != nil {
			return err
		}
		f, err := os.OpenFile(l.path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
		if err != nil {
			return err
		}
		l.f = f
	}
	raw, err := json.Marshal(rec)
	if err != nil {
		return err
	}
	if _, err := l.f.Write(append(raw, '\n')); err != nil {
		return err
	}
	if err := l.f.Sync(); err != nil {
		return err
	}
	l.rows++
	return nil
}

// Rows 返回盘上已写行数（诊断用）。
func (l *Ledger) Rows() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.rows
}

func validState(s State) bool {
	switch s {
	case Reserved, Settled, Refunded, Unknown:
		return true
	}
	return false
}

// Count 按状态计数（报告用）。
func (l *Ledger) Count() map[State]int {
	out := map[State]int{}
	for _, r := range l.All() {
		out[r.State]++
	}
	return out
}

// PathIn 是账本在数据目录下的固定位置。
func PathIn(dataDir string) string { return filepath.Join(dataDir, "reservations.ndjson") }
