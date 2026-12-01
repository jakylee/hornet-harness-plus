package hubsvc

// ledger.go 是 P13.3 的 `intent_id` 去重表，落 `turns.ndjson`。
//
// 为什么不只放内存：§14.3 要求 `intent_id` 去重窗 24h。只放内存时，Hub 重启后
// 同一 `intent_id` 会再落一条 `turn/intent`——对端重连重试是正常行为，链上留两条
// 就等于"消费者重启即可重放"，幂等不成立。
//
// 它不是事实源：事实源是审计链（`turn/intent` 与 `turn/result`）。本文件只是
// "这个 intent_id 已经结算过"的索引，丢了最多让去重退化，不会让归因失真。

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"time"
)

// TurnDedupWindow 是 §14.3 的去重窗；超过即可忘记，避免文件无界增长。
const TurnDedupWindow = 24 * time.Hour

// ledgerEntry 是一行索引；`ts` 是结算时刻（毫秒），用于窗口判定。
// P13.5 起同时记 `reply_digest`：两侧对账要"进、出"两个摘要，只存一个只能验一半。
type ledgerEntry struct {
	IntentID    string `json:"intent_id"`
	TurnID      string `json:"turn_id"`
	TextDigest  string `json:"text_digest"`
	ReplyDigest string `json:"reply_digest"`
	Ts          int64  `json:"ts"`
}

// TurnLedger 是去重索引。零值不可用，须经 `OpenTurnLedger` 或 `NewMemoryTurnLedger`。
//
// T11（H10）的三条收口：
//  1. **每回合只追加一行**：结算才落盘（`Settle`），落 intent 时只写内存（`MarkPending`）。
//     以前 intent 与结算各写一行，同一回合两行，文件长一倍。
//  2. **句柄常开**：以前每行都 open/write/close 一遍，且在全局锁内做文件 IO；现在
//     句柄在首次落盘时打开并保持，写入仍在锁内（顺序必须与内存一致），但不再每行开关文件。
//  3. **会轮转**：盘上行数超过内存有效条数的 4 倍即压缩重写（一回合一行、只剩窗口内的），
//     否则只追加的文件会随去重窗之外的历史无限变长。
//
// 代价（必须写清）：`MarkPending` 不落盘，因此**进程崩溃时"只落了 intent、还没结算"
// 的回合不在索引里**；该回合重发会被当成新回合再落一条 `turn/intent`。这与"每回合一行"
// 是同一个取舍的两面：文件只记结算过的回合。进程内的续跑（同一 Hub 存活期间）不受影响。
type TurnLedger struct {
	mu   sync.Mutex
	path string
	m    map[string]ledgerEntry
	// file 是常开的追加句柄（仅当 path 非空）。
	file *os.File
	// lines 是盘上当前行数，用于判定轮转。
	lines int
	// compactAt 是轮转阈值倍数（行数 > 倍数×有效条数即压缩）。
	compactAt int
}

// ledgerCompactFactor 是"盘上行数 / 有效条数"的压缩阈值。
//
// 取 4：一回合一行时该比值恒为 1；只有"同 intent 反复结算"（续跑、重试）才会涨。
// 到 4 倍说明本地已经积累了足够多的历史行，压缩一次的代价远小于继续按行扫。
const ledgerCompactFactor = 4

// OpenTurnLedger 打开（或新建）索引文件；坏行按错误返回，不静默跳过。
//
// 坏行不能当"没记过"：那等于删文件就重放，与注册表同一条纪律。
func OpenTurnLedger(path string) (*TurnLedger, error) {
	l := &TurnLedger{path: path, m: map[string]ledgerEntry{}, compactAt: ledgerCompactFactor}
	raw, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return l, nil
	}
	if err != nil {
		return nil, err
	}
	sc := bufio.NewScanner(bytes.NewReader(raw))
	sc.Buffer(make([]byte, 0, 64*1024), 1<<20)
	line := 0
	for sc.Scan() {
		line++
		b := sc.Bytes()
		if len(b) == 0 {
			continue
		}
		var e ledgerEntry
		if err := json.Unmarshal(b, &e); err != nil {
			return nil, fmt.Errorf("turnledger: 第 %d 行不可解：%w", line, err)
		}
		if e.IntentID == "" || e.TurnID == "" {
			return nil, fmt.Errorf("turnledger: 第 %d 行缺 intent_id/turn_id", line)
		}
		l.m[e.IntentID] = e
	}
	if err := sc.Err(); err != nil {
		return nil, err
	}
	l.lines = line
	l.prune(time.Now())
	return l, nil
}

// NewMemoryTurnLedger 是不落盘的索引，供单测与无数据目录的装配使用。
func NewMemoryTurnLedger() *TurnLedger {
	return &TurnLedger{m: map[string]ledgerEntry{}, compactAt: ledgerCompactFactor}
}

// Close 关掉常开句柄（`Authenticator.Close` 调用）。
func (l *TurnLedger) Close() error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.file == nil {
		return nil
	}
	err := l.file.Close()
	l.file = nil
	return err
}

// Recall 查一条结算过的回合；超出窗口的条目视为未记过（并顺手清除）。
func (l *TurnLedger) Recall(intentID string, now time.Time) (turnRecord, bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	e, ok := l.m[intentID]
	if !ok {
		return turnRecord{}, false
	}
	if now.Sub(time.UnixMilli(e.Ts)) > TurnDedupWindow {
		delete(l.m, intentID)
		return turnRecord{}, false
	}
	return turnRecord{turnID: e.TurnID, textSum: e.TextDigest, replySum: e.ReplyDigest}, true
}

// MarkPending 记一条"已落 intent、尚未结算"的回合（只进内存，不落盘）。
//
// 它服务的是**进程内**续跑：同一连接被杀后重发同一 intent_id，要能拿回原 turn_id
// 继续跑，而不是在链上再落一条 `turn/intent`。跨进程不保留（见类型注释的取舍）。
func (l *TurnLedger) MarkPending(intentID, turnID, textSum string, now time.Time) {
	e := ledgerEntry{IntentID: intentID, TurnID: turnID, TextDigest: textSum, Ts: now.UnixMilli()}
	l.mu.Lock()
	defer l.mu.Unlock()
	// 已有结算记录时不回退：重发先到 intent 后到结算，内存不能被"未结算"覆盖。
	if old, ok := l.m[intentID]; ok && old.ReplyDigest != "" {
		return
	}
	l.m[intentID] = e
}

// Settle 记一条结算：先落盘（每回合一行）再进内存，落盘失败即返回错误（调用方 fail-closed）。
//
// `replySum` 只进索引、不进事实源：链上仍是"正文摘要"，这里是索引副本，
// 供跨端对账读取（索引丢了最多退化对账能力，不影响审计链结论）。
func (l *TurnLedger) Settle(intentID, turnID, textSum, replySum string, now time.Time) error {
	e := ledgerEntry{IntentID: intentID, TurnID: turnID, TextDigest: textSum, ReplyDigest: replySum, Ts: now.UnixMilli()}
	b, err := json.Marshal(e)
	if err != nil {
		return err
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	// 同一回合重复结算（续跑后重发）仍只留一行：盘上追加的是"最新状态"，
	// 读回时按最后一行覆盖，这与"一行/回合"等价（压缩时也只留最后一行）。
	if err := l.appendLocked(append(b, '\n')); err != nil {
		return err
	}
	l.m[intentID] = e
	l.prune(now)
	return nil
}

// appendLocked 追加一段字节并按需轮转（调用方须持锁）。
func (l *TurnLedger) appendLocked(b []byte) error {
	if l.path == "" {
		return nil
	}
	if l.file == nil {
		f, err := os.OpenFile(l.path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
		if err != nil {
			return err
		}
		l.file = f
	}
	if _, err := l.file.Write(b); err != nil {
		return err
	}
	// F-07：追加必须 fsync 后才算落盘。少了这一步，Settle 返回成功只代表
	// 「写进了页缓存」，断电/强杀后这条去重记录消失，同一 intent_id 会被再跑一遍。
	if err := l.file.Sync(); err != nil {
		return err
	}
	l.lines += bytes.Count(b, []byte{'\n'})
	if l.lines > l.compactAt*len(l.m)+l.compactAt {
		return l.compactLocked()
	}
	return nil
}

// compactLocked 把文件重写为"一条有效记录一行"（先写临时文件再原子换名）。
//
// 为什么必须换名而不是原地截断：原地截断到一半崩溃会留下坏行，而本文件的坏行是
// **按错误返回、拒绝启动**的（不静默跳过，见 `OpenTurnLedger`）。临时文件 + rename
// 保证任何时刻盘上要么是旧文件、要么是新文件。
func (l *TurnLedger) compactLocked() error {
	if l.path == "" {
		return nil
	}
	tmp := l.path + ".compact"
	buf := &bytes.Buffer{}
	for _, e := range l.m {
		b, err := json.Marshal(e)
		if err != nil {
			return err
		}
		buf.Write(append(b, '\n'))
	}
	if err := os.WriteFile(tmp, buf.Bytes(), 0o600); err != nil {
		return err
	}
	// F-07：临时文件先 fsync 再换名，否则 rename 成功而内容为空是可能的（崩溃后
	// 打开会按坏行拒绝启动）。此处用手写 open/write/sync，os.WriteFile 不带 Sync。
	if err := syncAndClose(tmp, buf.Bytes()); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	if l.file != nil {
		if err := l.file.Close(); err != nil {
			return err
		}
		l.file = nil
	}
	if err := os.Rename(tmp, l.path); err != nil {
		return err
	}
	// rename 只改目录项，目录本身不 fsync 的话崩溃后可能回到旧文件（F-07）。
	syncDirBestEffort(filepath.Dir(l.path))
	f, err := os.OpenFile(l.path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return err
	}
	l.file = f
	l.lines = len(l.m)
	return nil
}

// syncAndClose 把 b 写进 path 并 fsync 关句柄。
func syncAndClose(path string, b []byte) error {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	if _, err := f.Write(b); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		return err
	}
	return f.Close()
}

// syncDirBestEffort 对目录做 fsync，失败只吞掉并留注释说明（F-07 的降级面）。
//
// Unix 上目录 fsync 让「刚新建 / 刚换名的文件」的目录项落盘，是崩溃后还能找到文件的
// 前提。Windows 上目录句柄不可 Flush（规划 A-05），调用必然返回 Access denied；
// 这里吞掉这个错误而不是让整个回合失败：目录项丢失的后果是「重启后该行不存在」，
// 而文件内容本身已 fsync，不会出现「文件在、内容半截」。
func syncDirBestEffort(dir string) {
	f, err := os.Open(dir)
	if err != nil {
		return
	}
	_ = f.Sync()
	_ = f.Close()
}

// prune 清掉超窗条目（只在内存里清；文件按 24h 由下次 `OpenTurnLedger` 重建）。
func (l *TurnLedger) prune(now time.Time) {
	for k, e := range l.m {
		if now.Sub(time.UnixMilli(e.Ts)) > TurnDedupWindow {
			delete(l.m, k)
		}
	}
}

// Len 是当前有效条目数，供门禁断言"重复请求没有长胖索引"。
func (l *TurnLedger) Len() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return len(l.m)
}

// TurnLedgerPath 是索引在数据目录下的固定位置。
func TurnLedgerPath(dataDir string) string {
	return filepath.Join(dataDir, "turns.ndjson")
}
