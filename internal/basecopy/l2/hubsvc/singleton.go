// Package hubsvc 是 Hub 的运行期装配层：进程生命周期、单实例锁、监听与会话接入。
//
// P13.1 只交付"能起、能停、能被重复起而不双写"：配置已由 `admin` 校验、身份已装载、
// 闭包已校验，本层负责在**打开任何链之前**取得数据目录锁，然后监听。
// 会话接入（认证/帧交换/心跳）随 P13.2–P13.4 填进 `Handler`，本层不预置任何判定。
//
// 单实例口径（`decisions.md#D-124`、附录「单实例规则」表）：
//   - 锁的粒度是**每个数据目录一把**，不是每个端口——链、审计、落盘端都在数据目录下；
//   - 取得时机在装载闭包与打开链之前，失败即拒绝启动；
//   - 锁由 OS 承担（Unix `flock`、Windows 独占句柄）：进程崩溃即自动释放，
//     因此"陈旧锁"不需要人工删文件，也不需要猜 PID 是否复用；
//   - 文件系统不支持锁时不猜、不放行：返回 `ErrLockUnsupported`，拒绝启动。
package hubsvc

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"time"
)

// LockName 是数据目录下的锁文件名。
const LockName = "hub.lock"

var (
	// ErrAlreadyRunning 表示同数据目录已有活着的 Hub。
	ErrAlreadyRunning = errors.New("同数据目录已有 Hub 在运行")
	// ErrLockUnsupported 表示该文件系统/平台不支持可判活的文件锁。
	ErrLockUnsupported = errors.New("文件系统不支持可判活的文件锁，拒绝启动")
)

// Holder 是锁文件内容：给"谁占着"一个可读的答案，并支撑陈旧锁归档。
type Holder struct {
	PID       int       `json:"pid"`
	Host      string    `json:"host"`
	StartedAt time.Time `json:"started_at"`
	Version   string    `json:"version"`
	Listen    string    `json:"listen,omitempty"`
	Released  bool      `json:"released,omitempty"`
}

// AlreadyRunningError 携带持有者信息；上层用它打印"谁占着"。
//
// Holder 可能为空（锁被占时读不到文件内容，例如 Windows 独占句柄下）——
// 此时仍要拒绝启动，且不编造持有者。
type AlreadyRunningError struct {
	Path   string
	Holder *Holder
	Err    error
}

func (e *AlreadyRunningError) Error() string {
	if e.Holder == nil {
		return fmt.Sprintf("%v（%s，持有者不可读）", e.Err, e.Path)
	}
	return fmt.Sprintf("%v（pid=%d host=%s started=%s listen=%s）",
		e.Err, e.Holder.PID, e.Holder.Host, e.Holder.StartedAt.Format(time.RFC3339), e.Holder.Listen)
}

func (e *AlreadyRunningError) Unwrap() error { return e.Err }

// SingletonLock 是已持有的数据目录锁。
type SingletonLock struct {
	path string
	f    *os.File
	// StaleArchived 非空表示本次接管了上一个异常退出留下的锁文件，值为归档路径。
	StaleArchived string
}

// Path 返回锁文件路径。
func (l *SingletonLock) Path() string { return l.path }

// Holder 通过持锁句柄读回当前内容。
//
// 为什么不用 os.ReadFile：Windows 的独占句柄下，外部再打开一律失败（这正是锁生效
// 的方式），所以"读自己的锁文件"必须走已持有的句柄。
func (l *SingletonLock) Holder() *Holder {
	if l == nil || l.f == nil {
		return nil
	}
	return readFrom(l.f)
}

// Acquire 在 `dir` 下取得单实例锁；`dir` 必须已存在。
func Acquire(dir string, h Holder) (*SingletonLock, error) {
	if dir == "" {
		return nil, errors.New("hubsvc: 未给数据目录")
	}
	path := filepath.Join(dir, LockName)
	f, err := openLocked(path)
	if err != nil {
		if errors.Is(err, ErrAlreadyRunning) {
			return nil, &AlreadyRunningError{Path: path, Holder: readHolder(path), Err: ErrAlreadyRunning}
		}
		return nil, err
	}

	// 已拿到锁：文件里若还留着上一个进程的持有者信息，那是异常退出留下的现场。
	var archived string
	if prior := readFrom(f); prior != nil && !prior.Released {
		archived = fmt.Sprintf("%s.stale-%s", path, time.Now().UTC().Format("20060102T150405.000000000Z"))
		if raw, rerr := json.Marshal(prior); rerr == nil {
			// 归档失败不阻断启动，但要在返回值里体现（上层据此记日志）。
			if werr := os.WriteFile(archived, append(raw, '\n'), 0o600); werr != nil {
				archived = ""
			}
		}
	}

	if err := writeHolder(f, h); err != nil {
		_ = f.Close()
		return nil, fmt.Errorf("hubsvc: 写锁文件失败: %w", err)
	}
	return &SingletonLock{path: path, f: f, StaleArchived: archived}, nil
}

// Release 标记"正常退出"并释放锁。
//
// 刻意**不删除**锁文件：Windows 上句柄未关时删不掉，先关后删又会与"另一个进程
// 刚抢到锁"竞态，删除可能删掉别人的锁。改为写 `released:true`：下次启动读到
// 该标记即视为正常退出、不归档；锁本身由 OS 随进程退出释放。
func (l *SingletonLock) Release() error {
	if l == nil || l.f == nil {
		return nil
	}
	// 保留 pid/host 等信息，只加 released 标记：事后仍能看出"上一次是谁正常退出的"。
	h := Holder{PID: os.Getpid(), Released: true}
	if prior := readFrom(l.f); prior != nil {
		h = *prior
		h.Released = true
	}
	_ = writeHolder(l.f, h)
	cerr := l.f.Close()
	l.f = nil
	return cerr
}

func readHolder(path string) *Holder {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	return parseHolder(raw)
}

func readFrom(f *os.File) *Holder {
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return nil
	}
	raw, err := io.ReadAll(f)
	if err != nil {
		return nil
	}
	return parseHolder(raw)
}

func parseHolder(raw []byte) *Holder {
	var h Holder
	if err := json.Unmarshal(raw, &h); err != nil || h.PID == 0 {
		return nil
	}
	return &h
}

func writeHolder(f *os.File, h Holder) error {
	raw, err := json.Marshal(h)
	if err != nil {
		return err
	}
	raw = append(raw, '\n')
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return err
	}
	if _, err := f.Write(raw); err != nil {
		return err
	}
	// 截掉上次更长的内容：否则残留尾巴会让下次解析失败。
	if err := f.Truncate(int64(len(raw))); err != nil {
		return err
	}
	return f.Sync()
}
