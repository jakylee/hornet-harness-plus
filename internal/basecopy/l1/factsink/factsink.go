// Package factsink 提供**可 fsync 的本地落盘端**：把审计链记录与会话事件批
// 各写一条 append-only NDJSON 日志，每次提交返回前完成 `Sync`。
//
// 职责边界：本包只做"写下去并能读回来"，不判链是否连续、不判事件分类。
// 链连续性由 `audit.Verify` 与 `eventchain`（经 `factlayers.Runtime.Append`）
// 在**读回**时复算——这正是重启路径需要的证据：盘上的字节能被重新解释成
// 同一条链，而不是"进程内曾经有过"。
//
// 与 hbs/8 的关系：本地持久日志是部署期存储实现，不是协议字节；事件与审计
// 记录字段逐字取自既有结构，不新增契约字段。
package factsink

import (
	"bufio"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sync"

	"github.com/jakylee/hornet-harness-plus/internal/basecopy/l1/audit"
	"github.com/jakylee/hornet-harness-plus/internal/basecopy/l1/factlayers"
	"github.com/jakylee/hornet-harness-plus/internal/basecopy/l1/groupcommit"
)

// AuditLog 是一条落盘审计链。`Sync` 在每次 `Append` 返回前完成，
// 因此"调用返回成功"即"记录已过 fsync"（I6 不接受缓冲后的假成功）。
type AuditLog struct {
	mu   sync.Mutex
	path string
	f    *os.File
}

// OpenAudit 打开（必要时创建）审计链日志。
func OpenAudit(path string) (*AuditLog, error) {
	f, err := openAppend(path)
	if err != nil {
		return nil, err
	}
	return &AuditLog{path: path, f: f}, nil
}

// Sink 返回可直接交给 `audit.New` 的落盘端。
func (a *AuditLog) Sink() audit.Sink {
	return func(r audit.Record) error {
		a.mu.Lock()
		defer a.mu.Unlock()
		if a.f == nil {
			return fmt.Errorf("factsink: 审计日志已关闭")
		}
		line, err := json.Marshal(r)
		if err != nil {
			return fmt.Errorf("factsink: 审计记录编码失败: %w", err)
		}
		if _, err := a.f.Write(append(line, '\n')); err != nil {
			return fmt.Errorf("factsink: 审计记录写入失败: %w", err)
		}
		if err := a.f.Sync(); err != nil {
			return fmt.Errorf("factsink: 审计记录 fsync 失败: %w", err)
		}
		return nil
	}
}

// Close 关闭审计日志。已关闭时幂等。
func (a *AuditLog) Close() error {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.f == nil {
		return nil
	}
	err := a.f.Close()
	a.f = nil
	return err
}

// ReadAudit 读回整条审计链。返回的记录保持落盘顺序，可直接交给
// `audit.Verify` 复算 `prev_hash` 链。
func ReadAudit(path string) ([]audit.Record, error) {
	var out []audit.Record
	err := readLines(path, func(line []byte) error {
		var r audit.Record
		if err := json.Unmarshal(line, &r); err != nil {
			return fmt.Errorf("factsink: 审计记录解析失败: %w", err)
		}
		out = append(out, r)
		return nil
	})
	return out, err
}

// EventLog 是会话事件的落盘端：一批事件 + 该批 checkpoint 一次写入、一次 fsync。
//
// 批内容与 `groupcommit.Write` 逐字对应；checkpoint 也落盘，否则重启后
// "审计 checkpoint 落在哪条事件之后"无法从事件日志复现。
type EventLog struct {
	mu   sync.Mutex
	path string
	f    *os.File
}

// OpenEvents 打开（必要时创建）会话事件日志。
func OpenEvents(path string) (*EventLog, error) {
	f, err := openAppend(path)
	if err != nil {
		return nil, err
	}
	return &EventLog{path: path, f: f}, nil
}

// Sink 返回可直接交给 `groupcommit.NewCommitter` 的落盘端。
func (e *EventLog) Sink() groupcommit.Sink {
	return groupcommit.SinkFunc(func(w groupcommit.Write) error {
		e.mu.Lock()
		defer e.mu.Unlock()
		if e.f == nil {
			return fmt.Errorf("factsink: 事件日志已关闭")
		}
		var buf []byte
		for _, ev := range w.Events {
			line, err := json.Marshal(wireLine{Kind: KindEvent, Event: &ev})
			if err != nil {
				return fmt.Errorf("factsink: 事件编码失败: %w", err)
			}
			buf = append(buf, line...)
			buf = append(buf, '\n')
		}
		for _, cp := range w.Checkpoints {
			line, err := json.Marshal(wireLine{Kind: KindCheckpoint, AfterSeq: cp.AfterSeq})
			if err != nil {
				return fmt.Errorf("factsink: checkpoint 编码失败: %w", err)
			}
			buf = append(buf, line...)
			buf = append(buf, '\n')
		}
		if len(buf) == 0 {
			return nil
		}
		if _, err := e.f.Write(buf); err != nil {
			return fmt.Errorf("factsink: 事件批写入失败: %w", err)
		}
		if err := e.f.Sync(); err != nil {
			return fmt.Errorf("factsink: 事件批 fsync 失败: %w", err)
		}
		return nil
	})
}

// Close 关闭事件日志。已关闭时幂等。
func (e *EventLog) Close() error {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.f == nil {
		return nil
	}
	err := e.f.Close()
	e.f = nil
	return err
}

// 日志行类别。事件与 checkpoint 同文件混排，读回时按 kind 分派。
const (
	KindEvent      = "event"
	KindCheckpoint = "checkpoint"
)

type wireLine struct {
	Kind     string            `json:"kind"`
	Event    *factlayers.Event `json:"event,omitempty"`
	AfterSeq uint64            `json:"after_seq,omitempty"`
}

// Batch 是从盘上读回的一批内容。
type Batch struct {
	Events      []factlayers.Event
	Checkpoints []uint64 // checkpoint 的 after_seq，保持落盘顺序
}

// ReadBatch 读回事件与会话 checkpoint。
func ReadBatch(path string) (Batch, error) {
	var out Batch
	err := readLines(path, func(line []byte) error {
		var w wireLine
		if err := json.Unmarshal(line, &w); err != nil {
			return fmt.Errorf("factsink: 事件行解析失败: %w", err)
		}
		switch w.Kind {
		case KindEvent:
			if w.Event == nil {
				return fmt.Errorf("factsink: event 行缺 event 字段")
			}
			out.Events = append(out.Events, *w.Event)
		case KindCheckpoint:
			out.Checkpoints = append(out.Checkpoints, w.AfterSeq)
		default:
			return fmt.Errorf("factsink: 未知行类别 %q", w.Kind)
		}
		return nil
	})
	return out, err
}

// Replay 把盘上的事件按顺序重放进运行事实。每条都经 `Runtime.Append` 的
// 链连续性校验；任一条接不上即返回错误且不静默跳过（重启后不得"从中间续写"）。
//
// 返回值是重放条数；调用方据此核对"盘上条数 == 链上条数"。
func Replay(rt *factlayers.Runtime, w *factlayers.Writer, path string) (int, error) {
	b, err := ReadBatch(path)
	if err != nil {
		return 0, err
	}
	for i, ev := range b.Events {
		if err := rt.Append(w, ev); err != nil {
			return i, fmt.Errorf("factsink: 第 %d 条事件重放失败: %w", i+1, err)
		}
	}
	return len(b.Events), nil
}

func openAppend(path string) (*os.File, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return nil, fmt.Errorf("factsink: 建目录失败: %w", err)
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR|os.O_APPEND, 0o644)
	if err != nil {
		return nil, fmt.Errorf("factsink: 打开 %s 失败: %w", path, err)
	}
	return f, nil
}

func readLines(path string, fn func([]byte) error) error {
	f, err := os.Open(path)
	if err != nil {
		return fmt.Errorf("factsink: 读取 %s 失败: %w", path, err)
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
	for sc.Scan() {
		line := sc.Bytes()
		if len(line) == 0 {
			continue
		}
		if err := fn(line); err != nil {
			return err
		}
	}
	return sc.Err()
}
