package hubsvc

// audit.go 把 `internal/l1/audit` 的链接到一个文件上，并在重启后**接上同一条链**。
//
// 为什么不是每次启动 `audit.New`：`New` 恒以 `ZeroHash` 起链，重启会在同一文件里
// 出现第二个"首条"，`audit.Verify` 到第二段必然报 `prev_hash` 不符——等于每次重启
// 都把审计链弄断一次。所以启动时先 `factsink.ReadAudit` + `audit.Verify`，证明盘上
// 链完整，再把链头与条数交给 `audit.Resume`；盘上链断了就拒绝启动（`IDENTITY_INVALID`
// 不合适，用 `CLOSURE_INVALID` 也不对——这是数据目录的问题，归 `CONFIG_INVALID` 之外
// 的新码不在本轮，故用启动错误 `CONFIG_INVALID` 并在日志写明断链）。
//
// 落盘：一行一条 JSON，写后 fsync。`Sink` 返回 error 即 `AUDIT_DEGRADED`（audit 包
// 自己处理降级语义），本层不做重试与缓冲。

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sync"

	"github.com/jakylee/hornet-harness-plus/internal/basecopy/l1/audit"
	"github.com/jakylee/hornet-harness-plus/internal/basecopy/l1/factsink"
)

// AuditLog 是一条可续写的审计链 + 其落盘文件。
type AuditLog struct {
	mu    sync.Mutex
	path  string
	f     *os.File
	chain *audit.Chain
}

// OpenAudit 打开（或续上）`<path>` 的审计链。`profile` 决定 checkpoint 密度。
func OpenAudit(path, profile string) (*AuditLog, error) {
	if path == "" {
		return nil, fmt.Errorf("hubsvc: 审计路径为空")
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, err
	}
	a := &AuditLog{path: path}

	var head string
	var seq uint64
	if st, err := os.Stat(path); err == nil && st.Size() > 0 {
		recs, rerr := factsink.ReadAudit(path)
		if rerr != nil {
			return nil, fmt.Errorf("审计链不可读（%s）：%w", path, rerr)
		}
		h, verr := audit.Verify(recs)
		if verr != nil {
			return nil, fmt.Errorf("审计链已断（%s）：%w", path, verr)
		}
		head, seq = h, uint64(len(recs))
	} else if err != nil && !os.IsNotExist(err) {
		return nil, err
	}

	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return nil, err
	}
	a.f = f

	sink := func(rec audit.Record) error {
		raw, merr := json.Marshal(rec)
		if merr != nil {
			return merr
		}
		raw = append(raw, '\n')
		if _, werr := f.Write(raw); werr != nil {
			return werr
		}
		return f.Sync()
	}

	if seq == 0 {
		ch, cerr := audit.New(sink, profile)
		if cerr != nil {
			_ = f.Close()
			return nil, cerr
		}
		a.chain = ch
		return a, nil
	}
	ch, cerr := audit.Resume(sink, profile, head, seq)
	if cerr != nil {
		_ = f.Close()
		return nil, cerr
	}
	a.chain = ch
	return a, nil
}

// Path 返回审计文件路径。
func (a *AuditLog) Path() string { return a.path }

// Head / Seq 暴露链头，供日志与测试比对。
func (a *AuditLog) Head() string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.chain.Head()
}

// Seq 返回已落盘条数。
func (a *AuditLog) Seq() uint64 {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.chain.Seq()
}

// Append 追加一条审计记录。`payload` 只落摘要（`audit` 包的口径）。
func (a *AuditLog) Append(rec audit.Record, payload any) (string, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if payload != nil {
		d, err := audit.PayloadDigest(payload)
		if err != nil {
			return "", err
		}
		rec.PayloadDigest = d
	}
	if rec.Ts == 0 {
		rec.Ts = nowMs()
	}
	return a.chain.Append(rec)
}

// Degraded 报告链是否已不可信。
func (a *AuditLog) Degraded() bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.chain.Degraded()
}

// Close 关闭落盘文件。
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
