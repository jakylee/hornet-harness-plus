package hubsvc

// sessions.go 是"会话索引"的落点：`<data>/sessions.ndjson`，一行一个会话。
//
// 为什么是追加文件而不是一会话一文件：会话是高频、可无限增长的事实，一文件一
// 会话会让 `sessions/` 目录在长期运行后变成负担；一行一条则天然按时间排序，且
// 可以被 `grep`/`tail` 直接看。P16 的多会话运维再决定是否加索引与轮转。
//
// 记什么：只记标识与时间，不记设备名之外的用户事实（设备名是运维自己填的）。

import (
	"encoding/json"
	"os"
	"path/filepath"
	"sync"
	"time"
)

// SessionRecord 是一条会话就绪事实。
type SessionRecord struct {
	Session string `json:"session"`
	NodeID  string `json:"node_id"`
	Device  string `json:"device"`
	Remote  string `json:"remote"`
	Root    string `json:"session_contract_root"`
	ReadyAt int64  `json:"ready_at_ms"`
	HubFP   string `json:"hub_fp"`
}

// SessionIndex 是会话索引的追加端。
type SessionIndex struct {
	mu   sync.Mutex
	path string
	f    *os.File
}

// OpenSessionIndex 打开（或创建）`<data>/sessions.ndjson`。
func OpenSessionIndex(dataDir string) (*SessionIndex, error) {
	path := filepath.Join(dataDir, "sessions.ndjson")
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return nil, err
	}
	return &SessionIndex{path: path, f: f}, nil
}

// Path 返回索引文件路径。
func (s *SessionIndex) Path() string { return s.path }

// Append 追加一条并 fsync。
func (s *SessionIndex) Append(rec SessionRecord) {
	if s == nil || s.f == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	raw, err := json.Marshal(rec)
	if err != nil {
		return
	}
	_, _ = s.f.Write(append(raw, '\n'))
	_ = s.f.Sync()
}

// Close 关闭文件。
func (s *SessionIndex) Close() error {
	if s == nil || s.f == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	err := s.f.Close()
	s.f = nil
	return err
}

func nowMs() int64 { return time.Now().UTC().UnixMilli() }
