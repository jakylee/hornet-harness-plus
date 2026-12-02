package modelgw

// metersink.go 是治理层写 `cost/meter` 的落盘面：一行一条、追加写、逐条 fsync。
//
// 为什么写点在这里（A-02 §2.5）：结算的顺序是「先写 cost/meter，再转 settled」，
// 两者不可交换。hubsvc 原有的写入点在回合末（`turn/result` 之后），若由它写，
// `settled` 会先于计量出现，IC-04 的「settled 必有 cost/meter」在窗口内不成立。
// 因此治理层在自己的结算点写，行形状与 `<data>/meters.ndjson` 既有行一致
// （字段口径见 hubsvc/meter.go 的 meterRow），hubsvc 对治理提供方跳过写。

import (
	"encoding/json"
	"os"
	"path/filepath"
	"sync"

	"github.com/jakylee/hornet-harness-plus/internal/basecopy/l1/meterwriter"
)

// MeterSink 是 append-only 的计量行写入器（实现 meterwriter.Sink）。
type MeterSink struct {
	mu   sync.Mutex
	f    *os.File
	path string
}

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

// OpenMeterSink 打开（或创建）`meters.ndjson`。
func OpenMeterSink(path string) (*MeterSink, error) {
	if path == "" {
		return nil, os.ErrInvalid
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return nil, err
	}
	return &MeterSink{f: f, path: path}, nil
}

// Append 落一条计量事件并 fsync；返回 nil 即已在盘上（实现 meterwriter.Sink）。
func (m *MeterSink) Append(ev meterwriter.Event) error {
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

// Close 关掉句柄。
// Path 返回计量文件路径（诊断与测试复核用）。
func (m *MeterSink) Path() string { return m.path }

func (m *MeterSink) Close() error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.f == nil {
		return nil
	}
	err := m.f.Close()
	m.f = nil
	return err
}
