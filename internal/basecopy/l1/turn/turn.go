// Package turn 是 P13.5 的最小回合编排：一次 `intent` 经提供方产出一条 `result`，
// 两侧只靠两个摘要对账（`text_digest` / `reply_digest`）。
//
// 边界：
//   - 只做"一次进、一次出"的顺序编排；排队、并发、重试属 P14 的多回合调度。
//   - 不持有连接、不写审计：落链由调用方（Hub 审计链 / Node 本地账本）做，
//     本包只产出可复算的记录，避免"编排层也写事实源"造成第二写者。
//   - 提供方必须是可替换的接口：`echo` 只是 P13.5 的占位实现，P14 换 LLM/TTS 时
//     不改回合协议，只换 Provider。
package turn

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"sync"
)

// ErrEmptyText 表示 intent 正文为空：空回合不是"合法但无内容"，而是请求错误。
var ErrEmptyText = errors.New("turn: intent 正文为空")

// ErrTurnInFlight 表示同一会话已有在途回合：不排队、不覆盖，直接拒。
var ErrTurnInFlight = errors.New("turn: 已有在途回合")

// Provider 是回合的提供方（P13.5 只有 echo）。
//
// 不传 error 之外的信号：超时、取消由调用方的连接/上下文决定，本层不吞。
type Provider interface {
	// ID 是可审计的提供方标识（`echo` / 将来的 `llm.<model>`）。
	ID() string
	// Provide 产出一条回复正文。
	Provide(text string) (string, error)
}

// Meta 是回合归属：P14.2 的计量与上下文按会话隔离，需要这三项。
type Meta struct {
	SessionID string
	// UserID 在单用户本地部署里取设备标识；有账号体系后换真用户。
	UserID   string
	SceneRef string
}

// Reply 是带计量信息的回复。零值等价于"只说正文"的旧 `Provide`。
type Reply struct {
	Text             string
	Provider         string
	Model            string
	PromptTokens     int
	CompletionTokens int
	DurationMS       int64
	// Fallback 与 FallbackReason 表示这次是回退产物：调用方不得按成功计量。
	Fallback       bool
	FallbackReason string
}

// Contextual 是能拿到回合归属的提供方。实现它的（如 `providers.Turn`）走 RunTurn；
// 只实现 Provider 的旧提供方（`echo`）继续走 Run，行为不变。
type Contextual interface {
	ID() string
	ProvideTurn(meta Meta, text string) (Reply, error)
}

// CtxContextual 是"能拿到取消信号"的提供方（B7①）。
//
// 与 `Contextual` 分开而不改它的签名：改一次会让所有实现方与测试同批改签名，
// 而"取消能不能真省钱"只需要多一条**可选**能力——没实现的提供方继续按旧路径跑，
// 代价是取消只能等到下一个检查点（不阻断正确性，只多花一次调用）。
// 实现方的义务：`ctx` 取消时**尽快返回**并把 `ctx.Err()` 原样带出，
// 不得把取消降级成"回退到 echo"（那会把用户已喊停的回合变成一条假回复）。
type CtxContextual interface {
	ID() string
	ProvideTurnCtx(ctx context.Context, meta Meta, text string) (Reply, error)
}

// EchoProvider 是 P13.5 的占位提供方：把正文原样回显并加 `echo:` 前缀。
type EchoProvider struct{}

// ID 返回提供方标识。
func (EchoProvider) ID() string { return "echo" }

// Provide 回显正文。
func (EchoProvider) Provide(text string) (string, error) {
	if strings.TrimSpace(text) == "" {
		return "", ErrEmptyText
	}
	return "echo:" + text, nil
}

// Record 是一次回合的可对账结果：两侧各存一份同样的摘要即可比对。
type Record struct {
	TurnID      string
	IntentID    string
	Provider    string
	TextDigest  string
	ReplyDigest string
	Reply       string

	// P14.2 的计量与回退事实：`Reply` 为空串以外的字段不参与摘要对账，
	// 只供 Hub 侧落 `cost/meter` 与回退事件；零值表示"没有这项信息"。
	Model            string
	PromptTokens     int
	CompletionTokens int
	DurationMS       int64
	Fallback         bool
	FallbackReason   string
}

// Digest 是正文摘要：`sha256:` + hex。与审计链同一口径，不另造算法。
func Digest(s string) string {
	sum := sha256.Sum256([]byte(s))
	return "sha256:" + hex.EncodeToString(sum[:])
}

// Runner 按会话串行执行回合：同一会话一次只允许一个在途回合（§14.3 的会话串行）。
//
// 在途闸按 `Meta.SessionID` 分桶：Hub 全局共用一个 Runner，若闸是全局布尔，
// 不同设备的回合会互踩 `ErrTurnInFlight`（P16 并发段随机拒回合的根因）。
// 旧接口 `Run` 无归属，仍共用一个 "anon" 桶，保持历史串行语义不变。
type Runner struct {
	provider Provider

	mu    sync.Mutex
	busy  map[string]bool
	turns int
}

// NewRunner 构造编排器；`provider` 为 nil 时用 echo。
func NewRunner(provider Provider) *Runner {
	if provider == nil {
		provider = EchoProvider{}
	}
	return &Runner{provider: provider, busy: map[string]bool{}}
}

// bucket 返回在途闸的桶键：有会话归属则按会话隔离，无归属沿用单一 anon 桶。
func bucket(meta Meta) string {
	if meta.SessionID != "" {
		return "sid:" + meta.SessionID
	}
	return "anon"
}

// ProviderID 返回当前提供方标识。
func (r *Runner) ProviderID() string { return r.provider.ID() }

// RunTurn 是 Run 的带归属版本：提供方实现 Contextual 时把会话/场景传下去，
// 否则回落 Provide（旧提供方不需要改签名）。
//
// B7①：`ctx` 是取消信号。它是**真**信号而不是装饰——实现 `CtxContextual` 的提供方
// 会把它递给底层 HTTP/流式调用，取消即断，不再为该回合付费；没实现的提供方只能
// 在调用前看到一次 `ctx.Err()`（取消发生在调用中途时它照常跑完，这是可接受的降级，
// 不是"取消无效"）。`ctx` 传 nil 视同 `context.Background()`。
func (r *Runner) RunTurn(ctx context.Context, meta Meta, intentID, text string) (Record, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	// 在途闸之前先看一次：已经取消的请求根本不进闸、不排队、不花钱。
	if err := ctx.Err(); err != nil {
		return Record{}, err
	}
	// 无论提供方是否实现 Contextual，会话归属都必须传进在途闸：
	// echo（非 Contextual）在 Hub 里同样是全局共用一个 Runner，若回落 Run
	// 就会退化成全局闸，跨设备并发回合被误拒（D-128 两道门中的 Runner 门）。
	if cc, ok := r.provider.(CtxContextual); ok {
		return r.exec(meta, intentID, text, func() (Reply, error) {
			return cc.ProvideTurnCtx(ctx, meta, text)
		}, cc.ID())
	}
	cp, ok := r.provider.(Contextual)
	if !ok {
		return r.exec(meta, intentID, text, func() (Reply, error) {
			txt, err := r.provider.Provide(text)
			return Reply{Text: txt, Provider: r.provider.ID()}, err
		}, r.provider.ID())
	}
	return r.exec(meta, intentID, text, func() (Reply, error) {
		return cp.ProvideTurn(meta, text)
	}, cp.ID())
}

// Run 执行一次回合；返回的记录里 `TurnID = "t-" + intentID`。
func (r *Runner) Run(intentID, text string) (Record, error) {
	return r.exec(Meta{}, intentID, text, func() (Reply, error) {
		txt, err := r.provider.Provide(text)
		return Reply{Text: txt, Provider: r.provider.ID()}, err
	}, r.provider.ID())
}

// exec 是两条路径共用的串行守门与记录构造。
//
// 串行守门在 `mu` 上按会话分桶：同一会话的第二次调用若第一次未完，直接返回
// `ErrTurnInFlight`——不排队、不覆盖；不同会话互不阻塞（D-128 的 Session.BeginTurn
// 是另一道门，本门在编排层，二者互不替代）。
func (r *Runner) exec(meta Meta, intentID, text string, call func() (Reply, error), providerID string) (Record, error) {
	if intentID == "" {
		return Record{}, fmt.Errorf("turn: intent_id 为空")
	}
	if strings.TrimSpace(text) == "" {
		return Record{}, ErrEmptyText
	}
	key := bucket(meta)
	r.mu.Lock()
	if r.busy[key] {
		r.mu.Unlock()
		return Record{}, ErrTurnInFlight
	}
	r.busy[key] = true
	r.mu.Unlock()
	defer func() {
		r.mu.Lock()
		delete(r.busy, key)
		r.turns++
		r.mu.Unlock()
	}()

	reply, err := call()
	if err != nil {
		return Record{}, err
	}
	if strings.TrimSpace(reply.Text) == "" {
		return Record{}, ErrEmptyText
	}
	if reply.Provider == "" {
		reply.Provider = providerID
	}
	return Record{
		TurnID:           "t-" + intentID,
		IntentID:         intentID,
		Provider:         reply.Provider,
		TextDigest:       Digest(text),
		ReplyDigest:      Digest(reply.Text),
		Reply:            reply.Text,
		Model:            reply.Model,
		PromptTokens:     reply.PromptTokens,
		CompletionTokens: reply.CompletionTokens,
		DurationMS:       reply.DurationMS,
		Fallback:         reply.Fallback,
		FallbackReason:   reply.FallbackReason,
	}, nil
}

// Turns 返回已完成的回合数（诊断用）。
func (r *Runner) Turns() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.turns
}
