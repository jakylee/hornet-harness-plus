package hubsvc

// meter.go 是 P14.2 的计量落盘面：每回合成功调用模型后写一条 `cost/meter`
// 到 `<data>/meters.ndjson`，与审计链并存但**不是**链的一部分。
//
// 为什么另开文件而不是塞审计：审计只存 `payload_digest`，金额与 token 数进去就
// 读不回来；而计量要能按场景/会话/回合查。语义上 `meters.ndjson` 与 `turns.ndjson`
// 同属"索引"，事实源仍是审计链的 `turn/intent`→`turn/result`。

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/jakylee/hornet-harness-plus/internal/basecopy/l1/budgetpre"
	"github.com/jakylee/hornet-harness-plus/internal/basecopy/l1/meterwriter"
	"github.com/jakylee/hornet-harness-plus/internal/basecopy/l1/turn"
)

// meterIndex 是 meterwriter 的文件 sink：一行一条、追加写、逐条 fsync。
type meterIndex struct {
	mu sync.Mutex
	f  *os.File
}

// openMeterIndex 打开（或创建）计量索引文件。
func openMeterIndex(path string) (*meterIndex, error) {
	if path == "" {
		return nil, errors.New("hubsvc: 计量路径为空")
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return nil, err
	}
	return &meterIndex{f: f}, nil
}

// meterRow 是 `meters.ndjson` 的一行：字段名用 snake_case，便于 `jq` 直接查。
// 不直接序列化 `budgetpre.Meter`：那份结构是契约形状（PascalCase 字段），
// 改它的 JSON tag 会牵动向量与既有读取方。
type meterRow struct {
	TurnID     string  `json:"turn_id"`
	UserID     string  `json:"user_id"`
	SessionID  string  `json:"session_id"`
	SceneRef   string  `json:"scene_ref"`
	Source     string  `json:"source"`
	Unit       string  `json:"unit"`
	Amount     float64 `json:"amount"`
	Executor   string  `json:"executor"`
	TS         int64   `json:"ts"`
	Digest     string  `json:"digest"`
	DurationMS *int64  `json:"duration_ms,omitempty"`
}

// Append 实现 meterwriter.Sink：落一条后 fsync，返回前已在盘上。
func (m *meterIndex) Append(ev meterwriter.Event) error {
	row := meterRow{
		TurnID: ev.TurnID, UserID: ev.UserID, SessionID: ev.SessionID, SceneRef: ev.SceneRef,
		Source: ev.Source, Unit: ev.Unit, Amount: ev.Amount, Executor: ev.Executor,
		TS: ev.TS, Digest: ev.Digest, DurationMS: ev.DurationMS,
	}
	raw, err := json.Marshal(row)
	if err != nil {
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, err := m.f.Write(append(raw, '\n')); err != nil {
		return err
	}
	return m.f.Sync()
}

// Close 关闭文件。
func (m *meterIndex) Close() error {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.f.Close()
}

// recordMeter 把一次**成功**的模型调用写成 `cost/meter`。
//
// 三条不落：未配置计量、提供方不是 `llm.`（echo 无消费）、上游没给 token 数
// （`Amount` 只能是 0，写进去等于伪造"零消费成功"）。回退由调用方先判，
// 本函数只处理已成功的回合。
func (a *Authenticator) recordMeter(rec turn.Record, userID, sessionID string) error {
	if a.meter == nil || !strings.HasPrefix(rec.Provider, "llm.") {
		return nil
	}
	if rec.Fallback {
		// 双保险：调用方已先判回退，这里再判一次，防止将来接线改动把回退记成成功消费。
		return nil
	}
	tokens := rec.PromptTokens + rec.CompletionTokens
	if tokens <= 0 {
		return nil
	}
	dur := rec.DurationMS
	ev := budgetpre.Meter{
		TurnID: rec.TurnID, UserID: userID, Source: budgetpre.SourceLLM,
		Unit: budgetpre.UnitToken, Amount: float64(tokens),
		SceneRef: a.sceneRef, SessionID: sessionID,
		TS: time.Now().UnixMilli(), Digest: rec.ReplyDigest,
		Executor: budgetpre.ExecutorHub, DurationMS: &dur,
	}
	return a.meter.Record(ev)
}
