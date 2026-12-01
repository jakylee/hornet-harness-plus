// Package pairing 实现 8 位配对码与 SAS 配对后的 pin 写入（《权威方案》§6.4）。
//
// 口径（《实施方案》P1.2 动作③）：配对码 8 位、TTL 300s、一次性、每分钟最多 5 次尝试。
// SAS 派生值（两侧比对的具体位串）口径未在定义处给出，本包**不臆造**，只接收调用方
// 已比对一致的 `TranscriptDigest`；派生算法随 P2.2 的正例向量固化（`<待确认>`）。
package pairing

import (
	"crypto/rand"
	"crypto/subtle"
	"errors"
	"fmt"
	"math/big"
	"sync"
	"time"

	"github.com/jakylee/hornet-harness-plus/internal/basecopy/l1/pintable"
)

const (
	// CodeLen 是配对码位数（§6.4）。
	CodeLen = 8
	// CodeTTL 是配对码有效期。
	CodeTTL = 300 * time.Second
	// RateWindow 是限速窗口。
	RateWindow = time.Minute
	// RateMax 是窗口内允许的尝试次数。
	RateMax = 5
)

var (
	// ErrCodeExpired 表示配对码已超 TTL。
	ErrCodeExpired = errors.New("pairing: 配对码已过期")
	// ErrCodeUsed 表示配对码已被使用（一次性）。
	ErrCodeUsed = errors.New("pairing: 配对码已使用")
	// ErrRateLimited 表示窗口内尝试次数超限。
	ErrRateLimited = errors.New("pairing: 尝试次数超限")
	// ErrCodeMismatch 表示输入码不匹配。
	ErrCodeMismatch = errors.New("pairing: 配对码不匹配")
	// ErrNotPaired 表示未完成 SAS 配对即请求写 pin。
	ErrNotPaired = errors.New("pairing: 未完成 SAS 配对")
)

// Session 是单次配对的状态：码值、签发时刻、消费标记与限速记录。
type Session struct {
	mu       sync.Mutex
	code     string
	issuedAt time.Time
	used     bool
	attempts []time.Time
}

// New 生成一个新的配对会话。
func New(now time.Time) (*Session, error) {
	code, err := newCode()
	if err != nil {
		return nil, err
	}
	return &Session{code: code, issuedAt: now}, nil
}

// Code 返回配对码明文（仅用于展示给用户，不参与日志）。
func (s *Session) Code() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.code
}

// Attempt 校验一次用户输入：限速 → TTL → 一次性 → 常量时间比对。
func (s *Session) Attempt(input string, now time.Time) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	s.attempts = prune(s.attempts, now.Add(-RateWindow))
	if len(s.attempts) >= RateMax {
		return ErrRateLimited
	}
	s.attempts = append(s.attempts, now)

	if s.used {
		return ErrCodeUsed
	}
	if now.Sub(s.issuedAt) > CodeTTL {
		return ErrCodeExpired
	}
	if subtle.ConstantTimeCompare([]byte(input), []byte(s.code)) != 1 {
		return ErrCodeMismatch
	}
	s.used = true
	return nil
}

// Paired 报告本次配对是否已成功。
func (s *Session) Paired() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.used
}

// Pin 在配对成功后写入 pin 表；未配对即拒绝，确保"pin 表仅在 SAS 通过后写入"。
// `digest` 是两侧一致的 SAS 比对摘要前缀，由调用方提供（本包不派生）。
func (s *Session) Pin(table *pintable.Table, hubPub []byte, digest []byte, now time.Time) error {
	if !s.Paired() {
		return ErrNotPaired
	}
	if len(digest) == 0 {
		return fmt.Errorf("pairing: SAS 摘要为空")
	}
	entry := pintable.Entry{
		HubFingerprint: pintable.Fingerprint(hubPub),
		HubPub:         append([]byte(nil), hubPub...),
		PinnedAt:       now.UTC(),
	}
	proof := pintable.SASProof{Verified: true, TranscriptDigest: append([]byte(nil), digest...)}
	return table.Pin(entry, proof)
}

func prune(ts []time.Time, cutoff time.Time) []time.Time {
	out := ts[:0]
	for _, t := range ts {
		if t.After(cutoff) {
			out = append(out, t)
		}
	}
	return out
}

func newCode() (string, error) {
	limit := new(big.Int).Exp(big.NewInt(10), big.NewInt(CodeLen), nil)
	n, err := rand.Int(rand.Reader, limit)
	if err != nil {
		return "", fmt.Errorf("pairing: 生成配对码失败: %w", err)
	}
	return fmt.Sprintf("%0*d", CodeLen, n.Int64()), nil
}
