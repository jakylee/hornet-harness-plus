// Package memorystore 是长期记忆的 **durable 后端**：`<data>/memory/entries.ndjson`。
//
// 它只实现 `memorygovernance.Backend`（同时满足 `forgetcascade.Copy`）这一个契约，
// 召回算法与治理（谁可召回、召回落不落事件、跨用户隔离、删除级联）都在 `memory*` 治理端口，
// 这里不复制任何一条——**不得出现第二套召回协议**（G-12c 判据）。
//
// 为什么是追加日志而不是数据库：
//   - 写入必须是可举证的事实（put / del 各一行，带时间），崩溃后按行重放即可恢复；
//   - 删除不是"擦掉字节"，而是追加一条 tombstone：备份与审计还能说清"什么时候被谁删了"；
//   - 与 `sessions.ndjson` / `turns.ndjson` 同一套形态，运维不用学第二种文件语义。
//
// 边界：正文（body）落盘，因为 durable 记忆的定义就是"跨会话还在"；但审计链里只记摘要
// （由治理端口决定），本包不写审计。
package memorystore

import (
	"bufio"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/jakylee/hornet-harness-plus/internal/basecopy/l1/memoryscopedim"
)

// ID 是本后端的固定标识（进审计的 `backend_digest` / 级联清单）。
const ID = "durable.ndjson"

// row 是盘上的一行。
type row struct {
	Op     string `json:"op"` // put | del
	Key    string `json:"key"`
	UserID string `json:"user_id,omitempty"`
	Scene  string `json:"scene,omitempty"`
	Kind   string `json:"kind,omitempty"`
	Digest string `json:"digest,omitempty"`
	Body   string `json:"body,omitempty"` // base64
	Expire int64  `json:"expire_ms,omitempty"`
	Ts     int64  `json:"ts"`
}

// entry 是内存里的有效条目。
type entry struct {
	scope  memoryscopedim.Scope
	digest string
	body   []byte
	expire time.Time
}

// Store 是 durable 后端。零值不可用，须经 Open 构造。
type Store struct {
	mu    sync.Mutex
	path  string
	f     *os.File
	m     map[string]entry
	lines int
}

// PathIn 返回数据目录下的固定位置。
func PathIn(dataDir string) string {
	return filepath.Join(dataDir, "memory", "entries.ndjson")
}

// Open 打开（或创建）记忆库并重放历史行。
//
// 坏行按错误返回、拒绝启动：把坏行当"没记过"等于删文件即可清空记忆，
// 与账本 / 注册表同一条纪律。
func Open(path string) (*Store, error) {
	s := &Store{path: path, m: map[string]entry{}}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, fmt.Errorf("记忆目录不可用: %w", err)
	}
	raw, err := os.ReadFile(path)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	if len(raw) > 0 {
		sc := bufio.NewScanner(strings.NewReader(string(raw)))
		sc.Buffer(make([]byte, 0, 64*1024), 4<<20)
		line := 0
		for sc.Scan() {
			line++
			b := strings.TrimSpace(sc.Text())
			if b == "" {
				continue
			}
			var r row
			if err := json.Unmarshal([]byte(b), &r); err != nil {
				return nil, fmt.Errorf("memorystore: 第 %d 行不可解：%w", line, err)
			}
			if r.Key == "" {
				return nil, fmt.Errorf("memorystore: 第 %d 行缺 key", line)
			}
			s.apply(r)
		}
		if err := sc.Err(); err != nil {
			return nil, err
		}
		s.lines = line
	}
	return s, nil
}

// apply 把一行作用到内存索引（重放与运行期共用同一实现）。
func (s *Store) apply(r row) {
	if r.Op == "del" {
		delete(s.m, r.Key)
		return
	}
	body, _ := base64.StdEncoding.DecodeString(r.Body)
	e := entry{
		scope:  memoryscopedim.Scope{UserID: r.UserID, SceneID: r.Scene, Kind: r.Kind},
		digest: r.Digest,
		body:   body,
	}
	if r.Expire > 0 {
		e.expire = time.UnixMilli(r.Expire)
	}
	s.m[r.Key] = e
}

// Close 关闭常开句柄。
func (s *Store) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.f == nil {
		return nil
	}
	err := s.f.Close()
	s.f = nil
	return err
}

// ID 实现 `memorygovernance.Backend`。
func (s *Store) ID() string { return ID }

// SupportsForget 恒为真：本后端支持删除，否则治理端口会在构造时拒它（§13.3）。
func (s *Store) SupportsForget() bool { return true }

// Put 写入一条并 fsync，返回正文摘要。
func (s *Store) Put(key string, body []byte, scope memoryscopedim.Scope, ttl time.Duration, now time.Time) (string, error) {
	if strings.TrimSpace(key) == "" {
		return "", errors.New("memorystore: 空 key")
	}
	sum := sha256.Sum256(body)
	digest := "sha256:" + hex.EncodeToString(sum[:])
	r := row{
		Op: "put", Key: key, UserID: scope.UserID, Scene: scope.SceneID, Kind: scope.Kind,
		Digest: digest, Body: base64.StdEncoding.EncodeToString(body), Ts: now.UnixMilli(),
	}
	if ttl > 0 {
		r.Expire = now.Add(ttl).UnixMilli()
	}
	if err := s.append(r); err != nil {
		return "", err
	}
	return digest, nil
}

// Forget 追加 tombstone 并删除内存条目。
func (s *Store) Forget(key string) error {
	return s.append(row{Op: "del", Key: key, Ts: time.Now().UnixMilli()})
}

// Find 按子串匹配召回；scope 的空字段视为通配（由治理端口决定是否允许跨用户）。
func (s *Store) Find(query string, scope memoryscopedim.Scope, now time.Time) []memoryscopedim.Hit {
	s.mu.Lock()
	defer s.mu.Unlock()
	q := strings.TrimSpace(query)
	var out []memoryscopedim.Hit
	for k, e := range s.m {
		if expired(e, now) {
			continue
		}
		if !scopeMatch(e.scope, scope) {
			continue
		}
		if q != "" && !strings.Contains(string(e.body), q) {
			continue
		}
		out = append(out, memoryscopedim.Hit{Key: k, Digest: e.digest})
	}
	return out
}

// Expire 清掉到期条目并返回被清掉的 key。
func (s *Store) Expire(now time.Time) []string {
	s.mu.Lock()
	var keys []string
	for k, e := range s.m {
		if expired(e, now) {
			keys = append(keys, k)
		}
	}
	s.mu.Unlock()
	for _, k := range keys {
		// best-effort: 单条 tombstone 写失败时内存已删，重放后该条仍在（下次 expire 再删）
		_ = s.Forget(k)
	}
	return keys
}

// Count 返回匹配 scope 的有效条目数。
func (s *Store) Count(scope memoryscopedim.Scope) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := time.Now()
	n := 0
	for _, e := range s.m {
		if expired(e, now) {
			continue
		}
		if scopeMatch(e.scope, scope) {
			n++
		}
	}
	return n
}

func expired(e entry, now time.Time) bool {
	return !e.expire.IsZero() && now.After(e.expire)
}

// scopeMatch 的空字段是通配：调用方只填它关心的维度。
func scopeMatch(have, want memoryscopedim.Scope) bool {
	if want.UserID != "" && have.UserID != want.UserID {
		return false
	}
	if want.SceneID != "" && have.SceneID != want.SceneID {
		return false
	}
	if want.Kind != "" && have.Kind != want.Kind {
		return false
	}
	return true
}

// append 追加一行并 fsync（先落盘再改内存：写失败时内存不能被认为已生效）。
func (s *Store) append(r row) error {
	b, err := json.Marshal(r)
	if err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.f == nil {
		f, err := os.OpenFile(s.path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
		if err != nil {
			return err
		}
		s.f = f
	}
	if _, err := s.f.Write(append(b, '\n')); err != nil {
		return err
	}
	if err := s.f.Sync(); err != nil {
		return err
	}
	s.lines++
	s.apply(r)
	return nil
}

// Lines 返回盘上已读入的行数（供门禁核对"重启后确实重放了"）。
func (s *Store) Lines() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.lines
}
