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
	"io"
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
	// 新建文件的目录项要落盘，否则崩溃后可能「内容已 sync、文件不存在」（F-07）。
	syncDirBestEffort(filepath.Dir(path))
	return &SessionIndex{path: path, f: f}, nil
}

// Path 返回索引文件路径。
func (s *SessionIndex) Path() string { return s.path }

// Append 追加一条并 fsync，失败返回错误（F-07）。
//
// 为什么不再吞错：索引的用途是「重启后能回答这个会话什么时候就绪」。写失败却返回成功，
// 等于让审计断点无法判定——链上说会话 ready，索引里没有这条，事后无法区分「丢了」
// 与「本来就没有」。调用方据此 fail-closed（拒绝把会话算作就绪）。
func (s *SessionIndex) Append(rec SessionRecord) error {
	if s == nil || s.f == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	raw, err := json.Marshal(rec)
	if err != nil {
		return err
	}
	b := append(raw, '\n')
	n, err := s.f.Write(b)
	if err != nil {
		return err
	}
	if n != len(b) {
		return io.ErrShortWrite
	}
	return s.f.Sync()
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
