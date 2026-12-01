package turn

// journal.go 是 Node 侧的本地回合账本：只追加、只记摘要，供"端到端摘要一致"
// 与"重跑不串"两类对账使用。
//
// 它不是事实源，也不做链式哈希：链在 Hub 审计里，Node 这份只回答"我这侧看到
// 的回合是哪几次、摘要是什么"。若把它也做成链，会形成第二事实源（§10）。

import (
	"bufio"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sync"
)

// 事件名与审计链同名，便于两侧逐字比对（不要另起别名）。
const (
	EventIntent = "turn/intent"
	EventResult = "turn/result"
)

// Journal 是只追加的 NDJSON 账本；零值不可用，用 `OpenJournal`。
type Journal struct {
	mu   sync.Mutex
	f    *os.File
	w    *bufio.Writer
	path string
}

// OpenJournal 打开（或创建）账本文件；目录不存在即建。
func OpenJournal(path string) (*Journal, error) {
	if path == "" {
		return nil, fmt.Errorf("turn: 账本路径为空")
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return nil, err
	}
	return &Journal{f: f, w: bufio.NewWriter(f), path: path}, nil
}

// Path 返回账本路径。
func (j *Journal) Path() string { return j.path }

// Append 写一条事实；`fields` 由调用方给（回合只放摘要与 id）。
func (j *Journal) Append(event, intentID, turnID string, fields map[string]any) error {
	if j == nil {
		return nil
	}
	j.mu.Lock()
	defer j.mu.Unlock()
	rec := map[string]any{"type": event, "intent_id": intentID, "turn_id": turnID}
	for k, v := range fields {
		// 空值不落行：`provider` 只有 Hub 侧知道，Node 不写空字段冒充"知道"。
		if v == "" {
			continue
		}
		rec[k] = v
	}
	line, err := json.Marshal(rec)
	if err != nil {
		return err
	}
	if _, err := j.w.Write(append(line, '\n')); err != nil {
		return err
	}
	return j.w.Flush()
}

// Record 把一次回合按固定顺序写两条（`turn/intent → turn/result`）。
func (j *Journal) Record(r Record) error {
	if err := j.Append(EventIntent, r.IntentID, r.TurnID, map[string]any{
		"text_digest": r.TextDigest, "provider": r.Provider,
	}); err != nil {
		return err
	}
	return j.Append(EventResult, r.IntentID, r.TurnID, map[string]any{
		"reply_digest": r.ReplyDigest,
	})
}

// Close 落盘并关闭。
func (j *Journal) Close() error {
	if j == nil {
		return nil
	}
	j.mu.Lock()
	defer j.mu.Unlock()
	if err := j.w.Flush(); err != nil {
		_ = j.f.Close()
		return err
	}
	return j.f.Close()
}
