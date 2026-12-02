package modelgw

// governed.go 是唯一调用入口：核验租约与审批 → 预占 → 调用 → 计量 → 结算 / 退款 / unknown。
//
// 回退语义（A-02 §2.6）：换 provider / 模型必须重新审批、重新预占，并产生新的 `call_index`。
// 回退不是"同一次调用再试一遍"，所以不复用上一次的放行结果。

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/jakylee/hornet-harness-plus/internal/basecopy/l1/budgetpre"
	"github.com/jakylee/hornet-harness-plus/internal/basecopy/l1/meterwriter"
	"github.com/jakylee/hornet-harness-plus/internal/basecopy/l1/turn"
	"github.com/jakylee/hornet-harness-plus/internal/harness/approvalref"
	"github.com/jakylee/hornet-harness-plus/internal/harness/reservation"
)

// Lease 是回合级槽位租约在治理层的视图（由准入点签发，经 ctx 传入）。
type Lease struct {
	ID        string
	TurnID    string
	IntentID  string
	SessionID string
	UserID    string
	SlotID    string
	SceneRef  string
	Expires   time.Time
}

// Expired 判定租约是否仍有效。
func (l Lease) Expired(now time.Time) bool { return !now.Before(l.Expires) }

// LeaseSource 从 ctx 取租约；第二个返回值为 false 即拒绝放行（fail closed）。
type LeaseSource func(ctx context.Context) (Lease, bool)

// Config 是治理层装配参数。
type Config struct {
	// Chain 是提供方链：第一个为主，其余为回退，逐个重新审批与预占。
	Chain []Provider
	// Leases 是租约来源；nil 时一切调用都被拒（没有准入就没有治理）。
	Leases LeaseSource
	// Approvals 是 Server 侧审批端口。
	Approvals *approvalref.Port
	// Ledger 是预占账本。
	Ledger *reservation.Ledger
	// Meter 是 `cost/meter` 单写者（RoleHub）。
	Meter *meterwriter.Writer
	// Quota 是单次调用的预占额度（token 估算）；0 表示不预占额度（仍要求审批）。
	Quota float64
	// Now 是时钟注入点。
	Now func() time.Time
}

// Stats 是治理读数。
type Stats struct {
	Calls    int64
	Settled  int64
	Refunded int64
	Unknown  int64
	Blocked  int64
	// Canceled 是「已派发但被取消、按额度照计」的次数（含在 Settled 里）。
	Canceled int64
}

// Governed 是所有真实模型调用的唯一入口，实现 `turn.CtxContextual`。
type Governed struct {
	cfg Config

	mu    sync.Mutex
	calls map[string]int
	stats Stats

	// poisoned 记录「账本写不进去」这个事实。一旦置位，本进程不再发出任何调用：
	// 继续调用等于在盘点不清的账上继续花钱。
	poisoned error
}

// New 构造治理包装。缺链、缺租约来源、缺审批、缺账本、缺计量任一即拒绝构造：
// 少一件就等于存在一条不受治理的调用路径。
func New(cfg Config) (*Governed, error) {
	if len(cfg.Chain) == 0 {
		return nil, fmt.Errorf("modelgw: 缺提供方")
	}
	if cfg.Leases == nil {
		return nil, fmt.Errorf("modelgw: 缺租约来源")
	}
	if cfg.Approvals == nil {
		return nil, fmt.Errorf("modelgw: 缺审批端口")
	}
	if cfg.Ledger == nil {
		return nil, fmt.Errorf("modelgw: 缺预占账本")
	}
	if cfg.Meter == nil {
		return nil, fmt.Errorf("modelgw: 缺计量写者")
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	if cfg.Quota < 0 {
		return nil, fmt.Errorf("modelgw: 预占额度不能为负")
	}
	// call_index 从账本恢复：重启后从 0 重发会与已结算的键撞车。
	calls := cfg.Ledger.MaxCallIndex()
	if calls == nil {
		calls = map[string]int{}
	}
	return &Governed{cfg: cfg, calls: calls}, nil
}

// ID 返回主提供方标识（审计与回退事件用）。
func (g *Governed) ID() string { return g.cfg.Chain[0].ID() }

// Provide 是 `turn.Provider` 的旧签名：治理层没有上下文就拿不到租约，因此一律拒绝。
//
// 这条路径正常永远不会被走到（`turn.Runner` 优先用 `CtxContextual`）；留着它是为了让
// 「缺 ctx」表现为一个显式错误，而不是编译期不兼容后被静默换回 echo。
func (g *Governed) Provide(string) (string, error) {
	return "", fmt.Errorf("modelgw: 治理提供方只接受带回合上下文的调用")
}

// Metered 判定某个提供方标识是否由本治理层写计量。hubsvc 用它跳过回合末的重复写入。
func (g *Governed) Metered(providerID string) bool {
	for _, p := range g.cfg.Chain {
		if p.ID() == providerID {
			return true
		}
	}
	return false
}

// Stats 返回读数。
func (g *Governed) Stats() Stats {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.stats
}

// ProvideTurnCtx 执行一次受治理的回合调用。
func (g *Governed) ProvideTurnCtx(ctx context.Context, meta turn.Meta, text string) (turn.Reply, error) {
	if err := g.broken(); err != nil {
		return turn.Reply{}, err
	}
	lease, ok := g.cfg.Leases(ctx)
	if !ok {
		return turn.Reply{}, fmt.Errorf("modelgw: 本回合没有准入租约，拒绝调用")
	}
	now := g.cfg.Now()
	if lease.Expired(now) {
		return turn.Reply{}, fmt.Errorf("modelgw: 准入租约已过期（turn=%s）", lease.TurnID)
	}
	if lease.TurnID == "" || lease.IntentID == "" {
		return turn.Reply{}, fmt.Errorf("modelgw: 租约缺 turn_id / intent_id")
	}

	fallbackReason := ""
	var lastErr error
	for _, p := range g.cfg.Chain {
		callIndex := g.nextCall(lease.TurnID)
		paramsDigest := approvalref.ParamsDigest(p.Model(), text)
		areq := approvalref.Request{
			IntentID: lease.IntentID, TurnID: lease.TurnID, CallIndex: callIndex,
			Provider: p.ID(), Model: p.Model(), ParamsDigest: paramsDigest,
			UserID: lease.UserID, Quota: g.cfg.Quota,
		}
		receipt, ref, err := g.cfg.Approvals.Authorize(areq)
		if err != nil {
			return turn.Reply{}, err
		}
		// 签发方按核验方口径自验一次：签发与核验口径漂移时当场暴露，而不是等到客户端。
		got, verr := approvalref.Verify(g.cfg.Approvals.Public(), ref, g.cfg.Now)
		if verr != nil {
			g.cfg.Approvals.Release(receipt.RequestID)
			return turn.Reply{}, verr
		}
		if berr := approvalref.Bind(got, areq); berr != nil {
			g.cfg.Approvals.Release(receipt.RequestID)
			return turn.Reply{}, berr
		}

		key := reservation.Key{IntentID: lease.IntentID, TurnID: lease.TurnID, Provider: p.ID(), CallIndex: callIndex}
		if _, _, rerr := g.cfg.Ledger.Reserve(reservation.Record{
			Key: key, RequestID: receipt.RequestID, ApprovalRef: ref, Quota: g.cfg.Quota,
			UpdatedAtMS: now.UnixMilli(),
		}); rerr != nil {
			g.cfg.Approvals.Release(receipt.RequestID)
			return turn.Reply{}, rerr
		}

		comp, cerr := p.Complete(ctx, Request{
			IntentID: lease.IntentID, TurnID: lease.TurnID, SessionID: lease.SessionID,
			UserID: lease.UserID, SceneRef: meta.SceneRef, Prompt: text, CallIndex: callIndex,
		})
		g.countCall()
		if cerr == nil {
			return g.settleCall(lease, p, key, receipt, comp, fallbackReason)
		}

		ce := classify(cerr, "provider_failed")
		switch ce.Class {
		case NotDelivered, Rejected:
			if _, rerr := g.cfg.Ledger.Refund(key, ce.Reason); rerr != nil {
				return turn.Reply{}, rerr
			}
			g.cfg.Approvals.Release(receipt.RequestID)
			g.bump(func(s *Stats) { s.Refunded++ })
			fallbackReason = ce.Reason
			lastErr = ce
			continue // 回退：下一轮重新审批、重新预占、新 call_index
		default:
			// 用户取消：调用已经发出去，按 owner 2026-12-02 的裁决「已派发照计」结算，
			// 但取消仍然原样抛给调用方——计费口径与取消语义是两件事。
			if ce.Reason == "provider_canceled" {
				return g.settleCanceled(lease, p, key, receipt, fallbackReason, ce)
			}
			// 已调用、结果不明：进 unknown，禁止自动重试与自动退款。
			if _, rerr := g.cfg.Ledger.MarkUnknown(key, ce.Reason); rerr != nil {
				return turn.Reply{}, rerr
			}
			g.cfg.Approvals.Release(receipt.RequestID)
			g.bump(func(s *Stats) { s.Unknown++ })
			return turn.Reply{}, ce
		}
	}
	if lastErr == nil {
		lastErr = fmt.Errorf("modelgw: 提供方链为空")
	}
	return turn.Reply{}, lastErr
}

// settleCall 先写 `cost/meter`，再转 settled；两者顺序不可交换。
func (g *Governed) settleCall(lease Lease, p Provider, key reservation.Key, receipt approvalref.Receipt, comp Completion, fallbackReason string) (turn.Reply, error) {
	tokens := comp.PromptTokens + comp.CompletionTokens
	digest := digestText(lease.TurnID, p.ID(), key.CallIndex)
	dur := comp.DurationMS
	ev := meterwriter.Event{
		TurnID: lease.TurnID, UserID: lease.UserID, Source: budgetpre.SourceLLM,
		Unit: budgetpre.UnitToken, Amount: float64(tokens),
		SceneRef: lease.SceneRef, SessionID: lease.SessionID, TS: g.cfg.Now().UnixMilli(),
		Digest: digest, Executor: budgetpre.ExecutorHub,
	}
	if dur > 0 {
		ev.DurationMS = &dur
	}
	if err := g.cfg.Meter.Record(ev); err != nil {
		// 计量失败不得声称结算成功：进 unknown，保留已写事实。
		if _, rerr := g.cfg.Ledger.MarkUnknown(key, "meter_failed"); rerr != nil {
			return turn.Reply{}, rerr
		}
		g.cfg.Approvals.Release(receipt.RequestID)
		g.bump(func(s *Stats) { s.Unknown++ })
		return turn.Reply{}, fmt.Errorf("modelgw: 计量失败: %w", err)
	}
	if _, err := g.cfg.Ledger.Settle(key, float64(tokens), lease.TurnID, digest); err != nil {
		// 计量已写、结算没落盘：内存与磁盘分叉。这里既不能退款（调用真花了钱），
		// 也不能让本进程继续发调用（下一笔的账同样写不进去）——置毒并拒绝后续。
		if errors.Is(err, reservation.ErrStorage) {
			g.poison(fmt.Errorf("modelgw: 结算写盘失败: %w", err))
			g.bump(func(s *Stats) { s.Unknown++ })
			return turn.Reply{}, err
		}
		return turn.Reply{}, err
	}
	g.cfg.Approvals.Settle(receipt.RequestID, float64(tokens))
	g.bump(func(s *Stats) { s.Settled++ })
	return turn.Reply{
		Text: comp.Text, Provider: p.ID(), Model: p.Model(),
		PromptTokens: comp.PromptTokens, CompletionTokens: comp.CompletionTokens,
		DurationMS: comp.DurationMS,
		Fallback:   fallbackReason != "", FallbackReason: fallbackReason,
	}, nil
}

// settleCanceled 结算一次「已派发但被取消」的调用：按预占额度计费，理由进账本。
func (g *Governed) settleCanceled(lease Lease, p Provider, key reservation.Key, receipt approvalref.Receipt, fallbackReason string, ce *Error) (turn.Reply, error) {
	digest := digestText(lease.TurnID, p.ID(), key.CallIndex)
	ev := meterwriter.Event{
		TurnID: lease.TurnID, UserID: lease.UserID, Source: budgetpre.SourceLLM,
		Unit: budgetpre.UnitToken, Amount: g.cfg.Quota,
		SceneRef: lease.SceneRef, SessionID: lease.SessionID, TS: g.cfg.Now().UnixMilli(),
		Digest: digest, Executor: budgetpre.ExecutorHub,
	}
	if err := g.cfg.Meter.Record(ev); err != nil {
		if _, rerr := g.cfg.Ledger.MarkUnknown(key, "canceled_meter_failed"); rerr != nil {
			return turn.Reply{}, rerr
		}
		g.cfg.Approvals.Release(receipt.RequestID)
		g.bump(func(s *Stats) { s.Unknown++ })
		return turn.Reply{}, fmt.Errorf("modelgw: 取消后计量失败: %w", err)
	}
	if _, err := g.cfg.Ledger.Settle(key, g.cfg.Quota, lease.TurnID, digest); err != nil {
		if errors.Is(err, reservation.ErrStorage) {
			g.poison(fmt.Errorf("modelgw: 取消结算写盘失败: %w", err))
		}
		return turn.Reply{}, err
	}
	g.cfg.Approvals.Settle(receipt.RequestID, g.cfg.Quota)
	g.bump(func(s *Stats) { s.Settled++; s.Canceled++ })
	return turn.Reply{}, ce
}

// broken 返回置毒原因；未置毒返回 nil。
func (g *Governed) broken() error {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.poisoned
}

func (g *Governed) poison(err error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.poisoned == nil {
		g.poisoned = err
	}
}

func (g *Governed) nextCall(turnID string) int {
	g.mu.Lock()
	defer g.mu.Unlock()
	n := g.calls[turnID]
	g.calls[turnID] = n + 1
	return n
}

func (g *Governed) countCall() { g.bump(func(s *Stats) { s.Calls++ }) }

func (g *Governed) bump(f func(*Stats)) {
	g.mu.Lock()
	defer g.mu.Unlock()
	f(&g.stats)
}
