// Package approvalref 是 `budget/pre-call` 审批回执的签发与核验：请求号稳定派生、
// 回执绑定调用参数、Ed25519 签名、有效期。
//
// 三条边界（A-02 §2.3）：
//  1. `approval_ref` 只能来自 Server 侧审批端口；客户端不得自带任意 ref——核验用 Hub
//     的公钥验签，伪造一个字符串过不了；
//  2. 回执绑定动作、provider、模型、参数摘要、额度与有效期；换 provider / 模型 / 参数 /
//     调用序号必须重新审批，不得复用上一次放行结果；
//  3. 本包不做计量：额度只用于**前置**判定与预占跟踪，金额真值仍在 `cost/meter`。
package approvalref

import (
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/jakylee/hornet-harness-plus/internal/basecopy/l1/budgetpre"
)

// ActionPreCall 是本包唯一签发的动作：模型调用前的预算审批挂载点。
const ActionPreCall = "budget/pre-call"

// RefPrefix 是 `approval_ref` 的格式前缀；换格式即换语义，必须同时改核验方。
const RefPrefix = "apr1."

// DefaultTTL 是回执缺省有效期。
//
// 取 5 分钟：它要覆盖「审批 → 预占 → HTTP 调用 → 结算」的正常耗时，但短到不足以被
// 长时间重放。过期回执一律拒绝，重新审批的代价只是一次本地签名。
const DefaultTTL = 5 * time.Minute

// ErrBudgetHardStop 是预算硬限：调用方据此在外发码上用 `BUDGET_HARD_STOP`。
var ErrBudgetHardStop = errors.New("approvalref: budget hard stop")

// ErrNoKey 表示缺少签发或验签材料：没有密钥就不签、不验，不降级为「不校验」。
var ErrNoKey = errors.New("approvalref: 缺少密钥")

// Request 是一次 `budget/pre-call` 审批请求。
type Request struct {
	IntentID     string
	TurnID       string
	CallIndex    int
	Provider     string
	Model        string
	ParamsDigest string
	UserID       string
	Quota        float64
}

// Receipt 是签发的回执内容（签名字段单独放，避免自引用）。
type Receipt struct {
	Version      int     `json:"v"`
	RequestID    string  `json:"request_id"`
	Action       string  `json:"action"`
	IntentID     string  `json:"intent_id"`
	TurnID       string  `json:"turn_id"`
	CallIndex    int     `json:"call_index"`
	Provider     string  `json:"provider"`
	Model        string  `json:"model"`
	ParamsDigest string  `json:"params_digest"`
	UserID       string  `json:"user_id"`
	Quota        float64 `json:"quota"`
	IssuedAtMS   int64   `json:"issued_at_ms"`
	ExpiresAtMS  int64   `json:"expires_at_ms"`
}

// RequestID 按 A-02 §2.3 的公式稳定派生请求号。
//
// 公式是契约的一部分：同一 (intent, turn, call, provider, model, params) 必须得到同一串，
// 否则「重放不重复结算」与「换参数必须重新审批」都没有可判定的锚点。
func RequestID(r Request) string {
	h := sha256.New()
	h.Write([]byte("hh|approval|"))
	parts := []string{
		r.IntentID, r.TurnID, fmt.Sprintf("%d", r.CallIndex),
		r.Provider, r.Model, r.ParamsDigest,
	}
	h.Write([]byte(strings.Join(parts, "|")))
	return hex.EncodeToString(h.Sum(nil)[:16])
}

// ParamsDigest 是调用参数的稳定摘要：模型名 + 提示正文（不含密钥）。
func ParamsDigest(model, prompt string) string {
	sum := sha256.Sum256([]byte("hh|params|" + model + "|" + prompt))
	return hex.EncodeToString(sum[:])
}

// Stats 是审批读数（诊断用）。
type Stats struct {
	Issued   int64
	Blocked  int64
	Settled  int64
	Released int64
	BadRefs  int64
}

// Port 是 Server 侧审批端口：签发回执、核验回执、跟踪额度占用。
type Port struct {
	key    ed25519.PrivateKey
	pub    ed25519.PublicKey
	ttl    time.Duration
	limits budgetpre.Limits
	now    func() time.Time

	mu       sync.Mutex
	spent    map[string]float64
	reserved map[string]float64
	issued   map[string]Receipt
	stats    Stats
}

// New 构造审批端口。`key` 必须是 Hub 身份私钥：回执用 Hub 公钥验签，
// 客户端手里已有 `hub_pub`，不需要第二套信任根。
func New(key ed25519.PrivateKey, ttl time.Duration, limits budgetpre.Limits, now func() time.Time) (*Port, error) {
	if len(key) != ed25519.PrivateKeySize {
		return nil, ErrNoKey
	}
	if ttl <= 0 {
		ttl = DefaultTTL
	}
	if now == nil {
		now = time.Now
	}
	return &Port{
		key:      key,
		pub:      key.Public().(ed25519.PublicKey),
		ttl:      ttl,
		limits:   limits,
		now:      now,
		spent:    map[string]float64{},
		reserved: map[string]float64{},
		issued:   map[string]Receipt{},
	}, nil
}

// Public 返回验签用的公钥。
func (p *Port) Public() ed25519.PublicKey { return p.pub }

// PreTurn 是准入点的预算前置校验：只判硬限，不签发回执。
func (p *Port) PreTurn(userID string) error {
	if p == nil {
		return nil
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	used := p.spent[userID] + p.reserved[userID]
	v := budgetpre.Decide(used, 0, p.limits)
	if v.Blocked {
		p.stats.Blocked++
		return fmt.Errorf("%w: %s", ErrBudgetHardStop, v.Detail)
	}
	return nil
}

// Authorize 做前置裁决并签发回执，返回回执与 `approval_ref` 串。
//
// 幂等：同一请求号重复审批返回同一回执（Ed25519 确定性签名，字节相同），
// 不重复占用额度。
func (p *Port) Authorize(r Request) (Receipt, string, error) {
	if p == nil {
		return Receipt{}, "", ErrNoKey
	}
	if err := validateRequest(r); err != nil {
		return Receipt{}, "", err
	}
	requestID := RequestID(r)
	now := p.now()

	p.mu.Lock()
	defer p.mu.Unlock()
	if prev, ok := p.issued[requestID]; ok {
		ref, err := p.signLocked(prev)
		return prev, ref, err
	}
	used := p.spent[r.UserID] + p.reserved[r.UserID]
	if v := budgetpre.Decide(used, r.Quota, p.limits); v.Blocked {
		p.stats.Blocked++
		return Receipt{}, "", fmt.Errorf("%w: %s", ErrBudgetHardStop, v.Detail)
	}
	rec := Receipt{
		Version: 1, RequestID: requestID, Action: ActionPreCall,
		IntentID: r.IntentID, TurnID: r.TurnID, CallIndex: r.CallIndex,
		Provider: r.Provider, Model: r.Model, ParamsDigest: r.ParamsDigest,
		UserID: r.UserID, Quota: r.Quota,
		IssuedAtMS: now.UnixMilli(), ExpiresAtMS: now.Add(p.ttl).UnixMilli(),
	}
	ref, err := p.signLocked(rec)
	if err != nil {
		return Receipt{}, "", err
	}
	p.issued[requestID] = rec
	p.reserved[r.UserID] += r.Quota
	p.stats.Issued++
	return rec, ref, nil
}

// Settle 在结算后把预占换成实际用量：先释放预占，再记实际消费。
func (p *Port) Settle(requestID string, amount float64) {
	if p == nil {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	rec, ok := p.issued[requestID]
	if !ok {
		return
	}
	delete(p.issued, requestID)
	p.releaseLocked(rec)
	p.spent[rec.UserID] += amount
	p.stats.Settled++
}

// Release 在退款 / unknown 后释放预占（不记消费）。
func (p *Port) Release(requestID string) {
	if p == nil {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	rec, ok := p.issued[requestID]
	if !ok {
		return
	}
	delete(p.issued, requestID)
	p.releaseLocked(rec)
	p.stats.Released++
}

func (p *Port) releaseLocked(rec Receipt) {
	if rec.Quota <= 0 {
		return
	}
	if p.reserved[rec.UserID] >= rec.Quota {
		p.reserved[rec.UserID] -= rec.Quota
	} else {
		p.reserved[rec.UserID] = 0
	}
}

// Stats 返回读数。
func (p *Port) Stats() Stats {
	if p == nil {
		return Stats{}
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.stats
}

func (p *Port) signLocked(rec Receipt) (string, error) {
	payload, err := json.Marshal(rec)
	if err != nil {
		return "", err
	}
	sig := ed25519.Sign(p.key, payload)
	return RefPrefix +
		base64.RawURLEncoding.EncodeToString(payload) + "." +
		base64.RawURLEncoding.EncodeToString(sig), nil
}

func validateRequest(r Request) error {
	if strings.TrimSpace(r.IntentID) == "" || strings.TrimSpace(r.TurnID) == "" {
		return fmt.Errorf("approvalref: 缺 intent_id 或 turn_id")
	}
	if strings.TrimSpace(r.Provider) == "" || strings.TrimSpace(r.Model) == "" {
		return fmt.Errorf("approvalref: 缺 provider 或 model")
	}
	if strings.TrimSpace(r.ParamsDigest) == "" {
		return fmt.Errorf("approvalref: 缺参数摘要")
	}
	if r.CallIndex < 0 {
		return fmt.Errorf("approvalref: call_index 不能为负")
	}
	if r.Quota < 0 {
		return fmt.Errorf("approvalref: 额度不能为负")
	}
	return nil
}

// ErrVerify 是回执核验失败：错误只进审计，不外发文案。
var ErrVerify = errors.New("approvalref: 回执核验失败")

// Verify 验签、验有效期并返回回执内容。`now` 为 nil 时取 time.Now。
func Verify(pub ed25519.PublicKey, ref string, now func() time.Time) (Receipt, error) {
	if len(pub) != ed25519.PublicKeySize {
		return Receipt{}, ErrNoKey
	}
	if !strings.HasPrefix(ref, RefPrefix) {
		return Receipt{}, fmt.Errorf("%w: 前缀不符", ErrVerify)
	}
	body := strings.TrimPrefix(ref, RefPrefix)
	dot := strings.IndexByte(body, '.')
	if dot <= 0 || dot == len(body)-1 {
		return Receipt{}, fmt.Errorf("%w: 形状不符", ErrVerify)
	}
	payload, err := base64.RawURLEncoding.DecodeString(body[:dot])
	if err != nil {
		return Receipt{}, fmt.Errorf("%w: 载荷不可解", ErrVerify)
	}
	sig, err := base64.RawURLEncoding.DecodeString(body[dot+1:])
	if err != nil {
		return Receipt{}, fmt.Errorf("%w: 签名不可解", ErrVerify)
	}
	if !ed25519.Verify(pub, payload, sig) {
		return Receipt{}, fmt.Errorf("%w: 签名不符", ErrVerify)
	}
	var rec Receipt
	if err := json.Unmarshal(payload, &rec); err != nil {
		return Receipt{}, fmt.Errorf("%w: 载荷不是回执", ErrVerify)
	}
	if rec.Version != 1 || rec.Action != ActionPreCall {
		return Receipt{}, fmt.Errorf("%w: 版本或动作不符", ErrVerify)
	}
	if now == nil {
		now = time.Now
	}
	if now().UnixMilli() >= rec.ExpiresAtMS {
		return Receipt{}, fmt.Errorf("%w: 已过期", ErrVerify)
	}
	return rec, nil
}

// Bind 核验回执是否绑定到本次调用：动作、provider、模型、参数摘要、调用序号、请求号。
//
// 任何一项不同都按失败处理——这正是「换 provider / 模型 / 参数 / 调用序号必须重新审批」
// 的可执行形式。
func Bind(rec Receipt, want Request) error {
	if rec.Action != ActionPreCall {
		return fmt.Errorf("%w: 动作不符", ErrVerify)
	}
	if rec.RequestID != RequestID(want) {
		return fmt.Errorf("%w: 请求号不符", ErrVerify)
	}
	switch {
	case rec.Provider != want.Provider:
		return fmt.Errorf("%w: provider 不符", ErrVerify)
	case rec.Model != want.Model:
		return fmt.Errorf("%w: 模型不符", ErrVerify)
	case rec.ParamsDigest != want.ParamsDigest:
		return fmt.Errorf("%w: 参数摘要不符", ErrVerify)
	case rec.CallIndex != want.CallIndex:
		return fmt.Errorf("%w: 调用序号不符", ErrVerify)
	case rec.IntentID != want.IntentID || rec.TurnID != want.TurnID:
		return fmt.Errorf("%w: 回合归属不符", ErrVerify)
	}
	return nil
}
