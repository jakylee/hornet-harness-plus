package pluginbuiltin

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
)

// ContextSpillID 是上下文溢写插件的清单 id。
const ContextSpillID = "context.spill"

// 截断与溢写口径（T-3-008）：
//   - 正文小于 `inlineLimit` 就**不落盘**，直接原文返回——小结果写到磁盘只是把内存问题换成
//     IO 问题，没有任何收益；
//   - 超过阈值才溢写：落 `<data>/spill/<digest>.bin`，返回 `Ref`（摘要 + 字节数 + 前 512 字节预览），
//     调用方拿摘要去取，正文不再进上下文；
//   - 总量设上限并 fail-closed：溢写目录写满时返回 `SPILL_FULL` 而不是删旧文件——
//     "悄悄丢旧证据"比"这一轮降级"严重得多。
const (
	inlineLimit   = 4096
	previewBytes  = 512
	defaultQuota  = 64 << 20
	CodeSpillFull = "SPILL_FULL"
)

// ErrSpillFull 表示溢写配额已满。
var ErrSpillFull = errors.New(CodeSpillFull + ": 溢写配额已满")

// Ref 是一次截断/溢写的结果。
type Ref struct {
	Inline    bool   `json:"inline"`
	Truncated bool   `json:"truncated"`
	ID        string `json:"id,omitempty"`
	Digest    string `json:"digest,omitempty"`
	Bytes     int    `json:"bytes"`
	Preview   string `json:"preview,omitempty"`
	Body      []byte `json:"-"`
}

// ContextSpill 是 `context.spill` 插件：装卸只影响目录就绪与配额基线。
type ContextSpill struct {
	dataDir string
	quota   int64

	mu    sync.Mutex
	root  string
	used  int64
	ready bool
}

// NewContextSpill 构造插件。
func NewContextSpill(dataDir string) *ContextSpill {
	return &ContextSpill{dataDir: dataDir, quota: defaultQuota}
}

// ID 实现 `pluginhost.Plugin`。
func (s *ContextSpill) ID() string { return ContextSpillID }

// Load 建溢写目录并统计已有占用（重启后配额仍然连续，不会"重启就清零"）。
func (s *ContextSpill) Load(context.Context) error {
	root := filepath.Join(s.dataDir, "spill")
	if err := os.MkdirAll(root, 0o700); err != nil {
		return err
	}
	var used int64
	entries, err := os.ReadDir(root)
	if err != nil {
		return err
	}
	for _, e := range entries {
		if info, err := e.Info(); err == nil {
			used += info.Size()
		}
	}
	s.mu.Lock()
	s.root, s.used, s.ready = root, used, true
	s.mu.Unlock()
	return nil
}

// Unload 关闭插件：文件保留（证据不因卸载消失），只清就绪位。
func (s *ContextSpill) Unload(context.Context) error {
	s.mu.Lock()
	s.ready = false
	s.mu.Unlock()
	return nil
}

// Put 登记一段上下文：小则内联，大则溢写。
func (s *ContextSpill) Put(kind string, body []byte) (Ref, error) {
	s.mu.Lock()
	ready, root := s.ready, s.root
	s.mu.Unlock()
	if !ready {
		return Ref{}, errors.New("context.spill: 未装载")
	}
	if len(body) <= inlineLimit {
		return Ref{Inline: true, Bytes: len(body), Body: body}, nil
	}
	sum := sha256.Sum256(body)
	digest := hex.EncodeToString(sum[:])
	id := sanitize(kind) + "-" + digest[:16]
	s.mu.Lock()
	if s.used+int64(len(body)) > s.quota {
		s.mu.Unlock()
		return Ref{}, ErrSpillFull
	}
	s.used += int64(len(body))
	s.mu.Unlock()

	path := filepath.Join(root, id+".bin")
	if err := writeFile(path, body); err != nil {
		s.mu.Lock()
		s.used -= int64(len(body))
		s.mu.Unlock()
		return Ref{}, err
	}
	preview := body[:previewBytes]
	return Ref{
		Truncated: true, ID: id, Digest: "sha256:" + digest,
		Bytes: len(body), Preview: string(preview),
	}, nil
}

// Get 按 id 取回正文并校验摘要。
func (s *ContextSpill) Get(id string) ([]byte, error) {
	s.mu.Lock()
	root := s.root
	s.mu.Unlock()
	if strings.ContainsAny(id, `/\`) || id == "" {
		return nil, fmt.Errorf("context.spill: 非法 id %q", id)
	}
	b, err := os.ReadFile(filepath.Join(root, id+".bin"))
	if err != nil {
		return nil, err
	}
	sum := sha256.Sum256(b)
	if !strings.HasSuffix(id, hex.EncodeToString(sum[:])[:16]) {
		return nil, fmt.Errorf("context.spill: 摘要不符（文件被改过）")
	}
	return b, nil
}

// Used 返回已用字节与配额（运维与门禁自查用）。
func (s *ContextSpill) Used() (int64, int64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.used, s.quota
}

// List 返回溢写文件名（排序后），供运维核对。
func (s *ContextSpill) List() []string {
	s.mu.Lock()
	root := s.root
	s.mu.Unlock()
	entries, err := os.ReadDir(root)
	if err != nil {
		return nil
	}
	out := make([]string, 0, len(entries))
	for _, e := range entries {
		out = append(out, e.Name())
	}
	sort.Strings(out)
	return out
}

func sanitize(kind string) string {
	kind = strings.TrimSpace(kind)
	if kind == "" {
		return "ctx"
	}
	var b strings.Builder
	for _, r := range kind {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9', r == '-', r == '_':
			b.WriteRune(r)
		case r >= 'A' && r <= 'Z':
			b.WriteRune(r + 32)
		}
	}
	if b.Len() == 0 {
		return "ctx"
	}
	return b.String()
}

func writeFile(path string, body []byte) error {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	if _, err := f.Write(body); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		return err
	}
	return f.Close()
}
