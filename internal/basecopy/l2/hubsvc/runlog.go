package hubsvc

// runlog.go 是 Hub 的运行日志（`<data>/hub.log`，NDJSON 一行一条）。
//
// 它不是审计链：审计链只收 §10.5 已定义的事件名，新增事件名要走契约流程
// （`hbs/8`）。启动、锁接管、退出这类进程事实先落这里；等 P13.2 接入认证事件时，
// 认证成功/失败按既有 `auth/*` 类型进审计链，本日志只留排障用的运行事实。

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"time"
)

// RunLog 是追加写的运行日志。
type RunLog struct {
	mu   sync.Mutex
	f    *os.File
	path string
}

// OpenRunLog 打开（必要时创建）运行日志；目录须已存在。
func OpenRunLog(path string) (*RunLog, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return nil, err
	}
	return &RunLog{f: f, path: path}, nil
}

// Path 返回日志路径。
func (l *RunLog) Path() string { return l.path }

// Event 追加一条记录；字段平铺进顶层，避免每种事件一套嵌套结构。
func (l *RunLog) Event(level, event string, fields map[string]any) error {
	if l == nil {
		return nil
	}
	rec := map[string]any{
		"ts":    time.Now().UTC().Format(time.RFC3339Nano),
		"level": level,
		"event": event,
	}
	for k, v := range fields {
		if _, taken := rec[k]; taken {
			k = "field_" + k
		}
		rec[k] = v
	}
	line, err := json.Marshal(rec)
	if err != nil {
		return fmt.Errorf("hubsvc: 日志编码失败: %w", err)
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.f == nil {
		return fmt.Errorf("hubsvc: 运行日志已关闭")
	}
	if _, err := l.f.Write(append(line, '\n')); err != nil {
		return fmt.Errorf("hubsvc: 日志写入失败: %w", err)
	}
	return nil
}

// Close 关闭日志；已关闭时幂等。
func (l *RunLog) Close() error {
	if l == nil {
		return nil
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.f == nil {
		return nil
	}
	err := l.f.Close()
	l.f = nil
	return err
}
