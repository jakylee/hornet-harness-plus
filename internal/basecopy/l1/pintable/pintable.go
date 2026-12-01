// Package pintable 实现 Hub 公钥 pin 表与失败封禁（《权威方案》§10.1、§6.4）。
//
// 口径：
//   - pin 表记录 `hub_fingerprint → hub_pub + pinned_at + rotated_from`；
//   - **仅在 SAS 通过后写入**：未带 SAS 证明的写入一律拒绝（`ErrPinRequiresSAS`）；
//   - `need:"pair"` 允许未 pin 的 `hub_pub`；`need:"auth"` 必须命中 pin 表，
//     否则 `UNPINNED_HUB`；命中但公钥不符（伪造 `hub_pub`）即 pin 不匹配；
//   - 连续 5 次失败封禁 10 分钟（以指纹为键）。
//
// 失败封禁的计数按"连续"语义：任一成功后清零。
package pintable

import (
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"sync"
	"time"
)

const (
	// MaxConsecutiveFail 是连续失败阈值（定义处 §10.1：连续 5 次失败）。
	MaxConsecutiveFail = 5
	// BlockWindow 是封禁时长（定义处 §10.1：封 10 分钟）。
	BlockWindow = 10 * time.Minute
)

var (
	// ErrPinRequiresSAS 表示写入缺乏 SAS 通过证明。
	ErrPinRequiresSAS = errors.New("pintable: pin 写入必须先通过 SAS")
	// ErrEmptyFingerprint 表示指纹为空。
	ErrEmptyFingerprint = errors.New("pintable: 指纹为空")
	// ErrEmptyPub 表示公钥为空。
	ErrEmptyPub = errors.New("pintable: 公钥为空")
	// ErrUnpinnedHub 表示 need=auth 但 pin 表无该指纹（UNPINNED_HUB）。
	ErrUnpinnedHub = errors.New("pintable: 未 pin 的 Hub（UNPINNED_HUB）")
	// ErrPinMismatch 表示 Hub 公钥与已 pin 的公钥不符（伪造 hub_pub）。
	ErrPinMismatch = errors.New("pintable: Hub 公钥与 pin 不符")
	// ErrBadNeed 表示 need 取值非法。
	ErrBadNeed = errors.New("pintable: need 只能是 pair 或 auth")
	// ErrBlocked 表示该指纹处于封禁窗口内。
	ErrBlocked = errors.New("pintable: 指纹处于封禁窗口")
)

// Entry 是 pin 表的一行。
type Entry struct {
	HubFingerprint string    `json:"hub_fingerprint"`
	HubPub         []byte    `json:"hub_pub"`
	PinnedAt       time.Time `json:"pinned_at"`
	RotatedFrom    string    `json:"rotated_from,omitempty"`
}

// SASProof 是 SAS 通过证明；未置 Verified 的写入一律拒绝。
type SASProof struct {
	Verified bool
	// PairingCode 是本次配对使用的 8 位码，仅用于审计，不参与裁决。
	PairingCode string
	// TranscriptDigest 是两侧比对一致的 SAS digest 前缀，空则视为未配对成功。
	TranscriptDigest []byte
}

// Table 是进程内 pin 表与封禁状态。
type Table struct {
	mu      sync.Mutex
	entries map[string]Entry
	fails   map[string]int
	blocked map[string]time.Time
}

// New 建立空表。
func New() *Table {
	return &Table{
		entries: make(map[string]Entry),
		fails:   make(map[string]int),
		blocked: make(map[string]time.Time),
	}
}

// Fingerprint 派生 Hub 指纹：base64url(sha256(hub_pub)[0:10])，无填充。
func Fingerprint(hubPub []byte) string {
	sum := sha256.Sum256(hubPub)
	return base64.RawURLEncoding.EncodeToString(sum[:10])
}

// Pin 写入或轮换一条 pin：必须带 SAS 通过证明。
func (t *Table) Pin(e Entry, proof SASProof) error {
	if e.HubFingerprint == "" {
		return ErrEmptyFingerprint
	}
	if len(e.HubPub) == 0 {
		return ErrEmptyPub
	}
	if !proof.Verified || len(proof.TranscriptDigest) == 0 {
		return ErrPinRequiresSAS
	}
	if got := Fingerprint(e.HubPub); got != e.HubFingerprint {
		return fmt.Errorf("%w: 指纹 %q 与公钥复算 %q 不符", ErrPinMismatch, e.HubFingerprint, got)
	}

	t.mu.Lock()
	defer t.mu.Unlock()
	if prev, ok := t.entries[e.HubFingerprint]; ok && e.RotatedFrom == "" {
		// 同指纹重复写入视为轮换：保留原 PinnedAt 作为 rotated_from 依据由调用方给定。
		e.RotatedFrom = prev.RotatedFrom
	}
	if e.PinnedAt.IsZero() {
		e.PinnedAt = time.Now().UTC()
	}
	cp := e
	cp.HubPub = append([]byte(nil), e.HubPub...)
	t.entries[e.HubFingerprint] = cp
	delete(t.fails, e.HubFingerprint)
	delete(t.blocked, e.HubFingerprint)
	return nil
}

// Lookup 查询 pin 表。
func (t *Table) Lookup(fingerprint string) (Entry, bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	e, ok := t.entries[fingerprint]
	return e, ok
}

// Entries 返回全部 pin 行副本（按指纹稳定输出由调用方排序）。
func (t *Table) Entries() []Entry {
	t.mu.Lock()
	defer t.mu.Unlock()
	out := make([]Entry, 0, len(t.entries))
	for _, e := range t.entries {
		cp := e
		cp.HubPub = append([]byte(nil), e.HubPub...)
		out = append(out, cp)
	}
	return out
}

// VerifyHub 按 §6.4 校验 Hub 认证：
//   - need="pair"：允许未 pin 的 hub_pub（SAS 通过后由 Pin 写入）；
//   - need="auth"：必须命中 pin 表，且公钥与 pin 一致。
//
// 无论哪种模式，处于封禁窗口内的指纹一律拒绝，且失败计入连续失败计数。
func (t *Table) VerifyHub(fingerprint string, hubPub []byte, need string, now time.Time) error {
	if need != "pair" && need != "auth" {
		return ErrBadNeed
	}
	if fingerprint == "" {
		return ErrEmptyFingerprint
	}
	if err := t.checkBlocked(fingerprint, now); err != nil {
		return err
	}

	e, ok := t.Lookup(fingerprint)
	if need == "auth" {
		if !ok {
			t.Fail(fingerprint, now)
			return ErrUnpinnedHub
		}
		if !bytesEqual(e.HubPub, hubPub) {
			t.Fail(fingerprint, now)
			return ErrPinMismatch
		}
	}
	if ok && !bytesEqual(e.HubPub, hubPub) {
		t.Fail(fingerprint, now)
		return ErrPinMismatch
	}
	t.Succeed(fingerprint)
	return nil
}

// Fail 记一次连续失败；达到阈值即进入封禁窗口。
func (t *Table) Fail(fingerprint string, now time.Time) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.fails[fingerprint]++
	if t.fails[fingerprint] >= MaxConsecutiveFail {
		t.blocked[fingerprint] = now.Add(BlockWindow)
		t.fails[fingerprint] = 0
	}
}

// Succeed 清零连续失败计数。
func (t *Table) Succeed(fingerprint string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	delete(t.fails, fingerprint)
}

// BlockedUntil 返回封禁截止时间；未封禁则 ok=false。
func (t *Table) BlockedUntil(fingerprint string, now time.Time) (time.Time, bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	until, ok := t.blocked[fingerprint]
	if !ok {
		return time.Time{}, false
	}

	if !now.Before(until) {
		delete(t.blocked, fingerprint)
		return time.Time{}, false
	}
	return until, true
}

func (t *Table) checkBlocked(fingerprint string, now time.Time) error {
	if until, ok := t.BlockedUntil(fingerprint, now); ok {
		return fmt.Errorf("%w: 至 %s", ErrBlocked, until.Format(time.RFC3339))
	}
	return nil
}

func bytesEqual(a, b []byte) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}
