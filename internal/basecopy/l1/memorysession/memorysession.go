// Package memorysession 是实现"默认 session 级记忆"的**最小真实后端**（《权威方案》§17.1、§13.3）。
//
// 为什么基座里要有一个后端：记忆的**治理**（事件、scope、级联、受控回溯）进基座，
// durable 后端与召回算法进插件（§17.1）。但"默认 session 级"这一档本身是基座职责——
// 若连一个 session 后端都不存在，"默认不召回、按 scope 隔离"就无处落地，只能停在文档里。
//
// 本包刻意做得**最小且不聪明**：key 精确匹配、正文只在内存里、进程退出即丢。
// 真正的召回算法（向量、排序、切分）与 durable 存储是插件的事，本包不预设。
package memorysession

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/jakylee/hornet-harness-plus/internal/basecopy/l1/memoryscopedim"
)

// ID 是本后端在级联清单里的稳定标识（`cascade:[backend_ids]` 用它）。
const ID = "session-mem"

type entry struct {
	key       string
	digest    string
	body      []byte
	scope     memoryscopedim.Scope
	expiresAt time.Time
}

// Store 是 session 级内存后端。
type Store struct {
	mu      sync.Mutex
	entries map[string]entry // key = backend 内唯一键（scope 由值携带）
}

// New 构造 session 后端。
func New() *Store {
	return &Store{entries: map[string]entry{}}
}

func (s *Store) ID() string { return ID }

// SupportsForget 恒 true：不支持 forget 的后端禁止注册（§13.3 末行）。
func (s *Store) SupportsForget() bool { return true }

// Put 写入一条记忆，返回正文摘要（正文本身不出本后端）。
func (s *Store) Put(key string, body []byte, scope memoryscopedim.Scope, ttl time.Duration, now time.Time) (string, error) {
	if strings.TrimSpace(key) == "" {
		return "", fmt.Errorf("memorysession: 空 key")
	}
	if err := scope.Validate(); err != nil {
		return "", err
	}
	sum := sha256.Sum256(body)
	d := "sha256:" + hex.EncodeToString(sum[:])
	e := entry{key: scopeKey(scope, key), digest: d, body: append([]byte(nil), body...), scope: scope}
	if ttl > 0 {
		e.expiresAt = now.Add(ttl)
	}
	s.mu.Lock()
	s.entries[e.key] = e
	s.mu.Unlock()
	return d, nil
}

// Find 按 key 精确召回；返回的只有 key 与摘要，**正文不出本方法**（§13.3「只带 hit_digests」）。
func (s *Store) Find(query string, scope memoryscopedim.Scope, now time.Time) []memoryscopedim.Hit {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []memoryscopedim.Hit
	for _, e := range s.entries {
		if e.scope != (memoryscopedim.Scope{UserID: scope.UserID, SceneID: scope.SceneID, Kind: scope.Kind}) {
			continue
		}
		if !strings.Contains(e.key, scopeKey(scope, query)) && !strings.HasSuffix(e.key, "|"+query) {
			// 精确匹配优先；非精确命中不算召回（"不聪明的后端"宁可漏，不可乱命中）。
			continue
		}
		if !e.expiresAt.IsZero() && !now.Before(e.expiresAt) {
			continue
		}
		out = append(out, memoryscopedim.Hit{Key: strings.TrimPrefix(e.key, scopePrefix(scope)), Digest: e.digest})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Digest < out[j].Digest })
	return out
}

// Forget 级联删除一条（按 key 跨 scope 全删）。
func (s *Store) Forget(key string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	n := 0
	for k := range s.entries {
		if strings.HasSuffix(k, "|"+key) {
			delete(s.entries, k)
			n++
		}
	}
	if n == 0 {
		return fmt.Errorf("memorysession: 未找到 %q 的副本", key)
	}
	return nil
}

// Expire 清理到期条目，返回被清理的 key（Hub 定时触发，§13.3 `memory/expire`）。
func (s *Store) Expire(now time.Time) []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []string
	for k, e := range s.entries {
		if !e.expiresAt.IsZero() && !now.Before(e.expiresAt) {
			out = append(out, e.key)
			delete(s.entries, k)
		}
	}
	sort.Strings(out)
	return out
}

// Resolve 是**受控接口**：只按 digest 取正文，不开放通用存储查询。
// 它只能被 `memoryresolve` 在审批通过后调用，不在治理层暴露给场景。
func (s *Store) Resolve(digest string) ([]byte, memoryscopedim.Scope, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, e := range s.entries {
		if e.digest == digest {
			return append([]byte(nil), e.body...), e.scope, true
		}
	}
	return nil, memoryscopedim.Scope{}, false
}

// Count 报告某 scope 下的副本数（门禁核对级联是否清空）。
func (s *Store) Count(scope memoryscopedim.Scope) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	n := 0
	for _, e := range s.entries {
		if e.scope == scope {
			n++
		}
	}
	return n
}

func scopePrefix(s memoryscopedim.Scope) string {
	return s.Kind + "|" + s.SceneID + "|" + s.UserID + "|"
}

func scopeKey(s memoryscopedim.Scope, key string) string {
	return scopePrefix(s) + key
}
