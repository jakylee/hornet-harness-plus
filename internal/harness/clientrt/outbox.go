// Package clientrt 是 Client 的回合运行时：耐久 outbox、run_id 与序号、队列驱动循环。
//
// 本文件只负责「队列本身」——把一条 intent 的正文与条目原子地落盘、按序取出、
// 收到确认后删除。循环怎么跑（重连、退避、取消）在 loop.go，两者分开是为了
// 让「磁盘上到底有什么」可以被单独测试，不必起 Server。
//
// 为什么正文单独存：`outbox.Entry` 只有 `payload_digest`，重放需要原文；
// 正文与条目必须同一事务提交，不允许「队列有条目、正文缺失」（规划 §6.7 第 3 条）。
package clientrt

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	// FileRun 记 `run_id` 与下一个可用序号；编号只增不复用（规划 §6.7 第 5 条）。
	FileRun = "run.json"
	// DirEntries 存条目（只有摘要与状态），DirBodies 存 intent 正文。
	DirEntries = "entries"
	DirBodies  = "bodies"

	StatePending      = "pending"
	StateNoAutoReplay = "no_auto_replay"
	StateBodyMissing  = "body_missing"

	// DefaultCapacity 是队列深度上限。满即拒新 intent，不淘汰已排队项（§6.7 第 7 条）。
	DefaultCapacity = 64
)

// ErrQueueFull 对应协议码 `SESSION_OUTBOX_FULL` 的本地语义：满即拒、不淘汰。
var ErrQueueFull = errors.New("outbox 已满：拒绝新 intent（SESSION_OUTBOX_FULL）")

// ErrNotFound 表示队列里没有这条 intent（可能已被确认）。
var ErrNotFound = errors.New("outbox 中没有该 intent")

// Intent 是一条排队中的意图。ID 由 `(run_id, seq)` 派生，重启后不会变质。
type Intent struct {
	Seq         int64  `json:"seq"`
	IntentID    string `json:"intent_id"`
	TextDigest  string `json:"text_digest"`
	State       string `json:"state"`
	BodyMissing bool   `json:"body_missing,omitempty"`
	CreatedAtMS int64  `json:"created_at_ms"`
}

// runState 是 `run.json` 的形状。
type runState struct {
	Schema  int    `json:"schema"`
	RunID   string `json:"run_id"`
	NextSeq int64  `json:"next_seq"`
}

// Queue 是耐久 outbox。零值不可用，须经 Open。
type Queue struct {
	mu       sync.Mutex
	dir      string
	capacity int
	runID    string
	nextSeq  int64
	items    map[int64]*Intent
}

// Open 打开（或初始化）`<workdir>/outbox`：恢复 run.json 与既有条目。
//
// 恢复期的判定很关键：条目在、正文不在的记录不会被当成「可重放」，而是标成
// `body_missing`（IC-05 的本地标记）。把缺失当成空正文发出去，等于拿一条错 intent
// 换一个错结果，比拒发更糟。
func Open(dir string, capacity int) (*Queue, error) {
	if capacity <= 0 {
		capacity = DefaultCapacity
	}
	for _, d := range []string{dir, filepath.Join(dir, DirEntries), filepath.Join(dir, DirBodies)} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			return nil, fmt.Errorf("建 outbox 目录失败: %w", err)
		}
	}
	q := &Queue{dir: dir, capacity: capacity, items: map[int64]*Intent{}}
	if err := q.loadRun(); err != nil {
		return nil, err
	}
	if err := q.loadEntries(); err != nil {
		return nil, err
	}
	return q, nil
}

func (q *Queue) loadRun() error {
	raw, err := os.ReadFile(filepath.Join(q.dir, FileRun))
	if errors.Is(err, os.ErrNotExist) {
		id, rerr := newRunID()
		if rerr != nil {
			return rerr
		}
		q.runID = id
		q.nextSeq = 1
		return q.saveRunLocked()
	}
	if err != nil {
		return err
	}
	var st runState
	if err := json.Unmarshal(raw, &st); err != nil {
		return fmt.Errorf("run.json 不可解: %w", err)
	}
	if strings.TrimSpace(st.RunID) == "" || st.NextSeq < 1 {
		return errors.New("run.json 缺 run_id 或 next_seq 不合法")
	}
	q.runID, q.nextSeq = st.RunID, st.NextSeq
	return nil
}

func (q *Queue) saveRunLocked() error {
	body, err := json.Marshal(runState{Schema: 1, RunID: q.runID, NextSeq: q.nextSeq})
	if err != nil {
		return err
	}
	return writeAtomic(filepath.Join(q.dir, FileRun), append(body, '\n'))
}

func (q *Queue) loadEntries() error {
	ents, err := os.ReadDir(filepath.Join(q.dir, DirEntries))
	if err != nil {
		return err
	}
	for _, e := range ents {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".json") {
			continue
		}
		seq, err := strconv.ParseInt(strings.TrimSuffix(e.Name(), ".json"), 10, 64)
		if err != nil {
			return fmt.Errorf("条目文件名不是序号: %s", e.Name())
		}
		raw, err := os.ReadFile(filepath.Join(q.dir, DirEntries, e.Name()))
		if err != nil {
			return err
		}
		var it Intent
		if err := json.Unmarshal(raw, &it); err != nil {
			return fmt.Errorf("条目 %s 不可解: %w", e.Name(), err)
		}
		if it.IntentID == "" || it.Seq != seq {
			return fmt.Errorf("条目 %s 缺 intent_id 或序号不符", e.Name())
		}
		if _, err := os.Stat(q.bodyPath(seq)); errors.Is(err, os.ErrNotExist) {
			it.BodyMissing = true
			it.State = StateBodyMissing
		}
		if seq >= q.nextSeq {
			q.nextSeq = seq + 1
		}
		q.items[seq] = &it
	}
	return nil
}

// RunID 是本次 run 的标识；重连不换它（阶段 2 出口条件）。
func (q *Queue) RunID() string {
	q.mu.Lock()
	defer q.mu.Unlock()
	return q.runID
}

// Len 是当前排队条数（含不可重放项，便于观测积压）。
func (q *Queue) Len() int {
	q.mu.Lock()
	defer q.mu.Unlock()
	return len(q.items)
}

// Append 把一条 intent 落盘并返回它。正文先写、条目后写，两者都 fsync 后才更新
// run.json 的 next_seq：任何一步失败都不留「序号已用但条目不在」的洞。
func (q *Queue) Append(text string) (Intent, error) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if len(q.items) >= q.capacity {
		return Intent{}, ErrQueueFull
	}
	seq := q.nextSeq
	it := Intent{
		Seq:         seq,
		IntentID:    fmt.Sprintf("i-%s-%d", q.runID, seq),
		TextDigest:  digestText(text),
		State:       StatePending,
		CreatedAtMS: time.Now().UTC().UnixMilli(),
	}
	if err := writeAtomic(q.bodyPath(seq), []byte(text)); err != nil {
		return Intent{}, fmt.Errorf("写 intent 正文失败: %w", err)
	}
	raw, err := json.Marshal(it)
	if err != nil {
		return Intent{}, err
	}
	if err := writeAtomic(q.entryPath(seq), append(raw, '\n')); err != nil {
		return Intent{}, fmt.Errorf("写条目失败: %w", err)
	}
	q.nextSeq = seq + 1
	if err := q.saveRunLocked(); err != nil {
		return Intent{}, fmt.Errorf("推进 next_seq 失败: %w", err)
	}
	cp := it
	q.items[seq] = &cp
	return it, nil
}

// Body 读回 intent 正文；缺正文返回错误（调用方按 `body_missing` 处理）。
func (q *Queue) Body(intentID string) (string, error) {
	q.mu.Lock()
	defer q.mu.Unlock()
	it, ok := q.findLocked(intentID)
	if !ok {
		return "", ErrNotFound
	}
	raw, err := os.ReadFile(q.bodyPath(it.Seq))
	if err != nil {
		return "", fmt.Errorf("intent %s 正文缺失: %w", intentID, err)
	}
	return string(raw), nil
}

// Pending 按序号升序返回可重放的条目（`pending` 状态且正文在）。
func (q *Queue) Pending() []Intent {
	q.mu.Lock()
	defer q.mu.Unlock()
	out := make([]Intent, 0, len(q.items))
	for _, it := range q.items {
		if it.State == StatePending && !it.BodyMissing {
			out = append(out, *it)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Seq < out[j].Seq })
	return out
}

// Ack 确认一条 intent：先删盘上条目与正文，再删内存项。
//
// 顺序即语义：删除失败就返回错误并保留内存项，重复投递由 Server 幂等账本收口
// （§6.7 第 4 条「只有 Ack 状态持久化成功才删除本地记录」）。
func (q *Queue) Ack(intentID string) error {
	q.mu.Lock()
	defer q.mu.Unlock()
	it, ok := q.findLocked(intentID)
	if !ok {
		return ErrNotFound
	}
	if err := os.Remove(q.entryPath(it.Seq)); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("删条目失败: %w", err)
	}
	if err := os.Remove(q.bodyPath(it.Seq)); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("删正文失败: %w", err)
	}
	syncDirBestEffort(filepath.Join(q.dir, DirEntries))
	syncDirBestEffort(filepath.Join(q.dir, DirBodies))
	delete(q.items, it.Seq)
	return nil
}

// MarkNoAutoReplay 把条目标成不可自动重放（回合前被拒、`TypeError` 等）。
//
// 为什么不是直接删：留痕才能回答「这条 intent 后来怎样了」；重放决定只看这些状态，
// 不依赖调用方记忆。正文一并保留，便于人工核查。
func (q *Queue) MarkNoAutoReplay(intentID string) error {
	q.mu.Lock()
	defer q.mu.Unlock()
	it, ok := q.findLocked(intentID)
	if !ok {
		return ErrNotFound
	}
	it.State = StateNoAutoReplay
	raw, err := json.Marshal(it)
	if err != nil {
		return err
	}
	if err := writeAtomic(q.entryPath(it.Seq), append(raw, '\n')); err != nil {
		return fmt.Errorf("改状态失败: %w", err)
	}
	return nil
}

func (q *Queue) findLocked(intentID string) (*Intent, bool) {
	for _, it := range q.items {
		if it.IntentID == intentID {
			return it, true
		}
	}
	return nil, false
}

func (q *Queue) entryPath(seq int64) string {
	return filepath.Join(q.dir, DirEntries, fmt.Sprintf("%020d.json", seq))
}

func (q *Queue) bodyPath(seq int64) string {
	return filepath.Join(q.dir, DirBodies, fmt.Sprintf("%020d.txt", seq))
}

// writeAtomic 是「临时文件 → fsync → rename → 目录 fsync」的唯一实现。
//
// 目录 fsync 在 Windows 上不可用（规划 A-05），按尽力而为处理：内容已 fsync，
// 目录项丢失的后果是「重启后这行不在」，不会出现「文件在、内容半截」。
func writeAtomic(path string, data []byte) error {
	dir := filepath.Dir(path)
	f, err := os.CreateTemp(dir, ".tmp-*")
	if err != nil {
		return err
	}
	tmp := f.Name()
	defer os.Remove(tmp)
	if _, err := f.Write(data); err != nil {
		f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		return err
	}
	syncDirBestEffort(dir)
	return nil
}

func syncDirBestEffort(dir string) {
	f, err := os.Open(dir)
	if err != nil {
		return
	}
	// best-effort: 目录 fsync 降级（A-05），Linux 仍真做
	_ = f.Sync()
	_ = f.Close()
}

// newRunID 生成 run_id；熵源不可用即失败，不回退到时间戳。
//
// 时间戳可预测：两个客户端在同一纳秒撞上会得到同一个 run_id，outbox 的
// 「一次运行一条链」就退化成两条链共用编号——这是 §3.12 要求 fail closed 的原因。
// runRand 是 run_id 的熵源，单独抽出来是为了能在测试里注入失败（fail closed 必须可验证）。
var runRand = rand.Read

func newRunID() (string, error) {
	var b [6]byte
	if _, err := runRand(b[:]); err != nil {
		return "", fmt.Errorf("run_id 熵源不可用: %w", err)
	}
	return "r-" + hex.EncodeToString(b[:]), nil
}

// Snapshot 是 outbox 的只读视图，供 `status` 使用：Open 会建目录，查询不能建。
type Snapshot struct {
	RunID        string `json:"run_id"`
	NextSeq      int64  `json:"next_seq"`
	Pending      int    `json:"pending"`
	NoAutoReplay int    `json:"no_auto_replay"`
	BodyMissing  int    `json:"body_missing"`
}

// Peek 只读地统计 outbox：不改目录、不建文件、不取锁。
//
// 目录不存在时返回零值而不是错误：`status` 在一个还没跑过回合的 Client 上也该给出答案，
// 而不是把「没积压」说成「查不了」。
func Peek(dir string) (Snapshot, error) {
	var s Snapshot
	if _, err := os.Stat(dir); errors.Is(err, os.ErrNotExist) {
		return s, nil
	}
	if raw, err := os.ReadFile(filepath.Join(dir, FileRun)); err == nil {
		var st runState
		if err := json.Unmarshal(raw, &st); err != nil {
			return s, fmt.Errorf("run.json 不可解: %w", err)
		}
		s.RunID, s.NextSeq = st.RunID, st.NextSeq
	} else if !errors.Is(err, os.ErrNotExist) {
		return s, err
	}
	ents, err := os.ReadDir(filepath.Join(dir, DirEntries))
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return s, nil
		}
		return s, err
	}
	for _, e := range ents {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".json") {
			continue
		}
		raw, err := os.ReadFile(filepath.Join(dir, DirEntries, e.Name()))
		if err != nil {
			return s, err
		}
		var it Intent
		if err := json.Unmarshal(raw, &it); err != nil {
			return s, fmt.Errorf("条目 %s 不可解: %w", e.Name(), err)
		}
		switch it.State {
		case StatePending:
			// 条目文件里的状态是**写入时**的状态：`Open` 把"正文不在"判成 body_missing
			// 只落在内存里，不回写条目（回写会让只读查询变成一次写入）。
			// 因此这里必须自己看一眼正文在不在，否则 `status` 会把一条不可重放的
			// 条目报成"待发"——那正是崩溃后最需要看清的那一条。
			if _, err := os.Stat(filepath.Join(dir, DirBodies, fmt.Sprintf("%020d.txt", it.Seq))); errors.Is(err, os.ErrNotExist) {
				s.BodyMissing++
			} else {
				s.Pending++
			}
		case StateNoAutoReplay:
			s.NoAutoReplay++
		case StateBodyMissing:
			s.BodyMissing++
		}
	}
	return s, nil
}
