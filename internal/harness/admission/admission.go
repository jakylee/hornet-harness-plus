// Package admission 是 F-02 唯一准入检查点的实现：令牌桶 → 预算前置校验 → 租户配额 →
// 会话上限 → 回合级槽位租约。
//
// 为什么槽位在这里而不是在模型调用前（规划 §6.5、A-02 §2.2）：调用前的位置在 `BeginTurn`
// 之后，一旦无槽位就形成「回合已开始却被拒」的未定义终态。准入点拿到 lease 之后，
// 回合内只消费 lease，不再出现第二个拒绝点。
//
// 本包不写审计、不碰协议：拒绝只返回带码的 `*Reject`，由调用点（F-02 的接线处）
// 负责落 `session/degraded` 与回 `TypeError`，并保证提供方调用计数为 0。
package admission

import (
	"fmt"
	"sync"
	"time"
)

// 拒绝原因：只进审计与报告，不外发。外发码由 Code 决定。
const (
	ReasonRateLimited = "rate_limited"
	ReasonBudget      = "budget_hard_stop"
	ReasonQuota       = "quota_exceeded"
	ReasonSessionCap  = "session_cap"
	ReasonNoSlot      = "no_slot"
)

// 外发码：沿用 §14.3 既有协议码，不新增（A-01 §2.5）。
const (
	CodeCapabilityUnavailable = "CAPABILITY_UNAVAILABLE"
	CodeBudgetHardStop        = "BUDGET_HARD_STOP"
)

// Reject 是一次准入拒绝：`Code` 可外发，`Reason` 只进审计，`Detail` 只进审计与日志。
type Reject struct {
	Code   string
	Reason string
	Detail string
}

func (r *Reject) Error() string {
	if r.Detail == "" {
		return r.Code + "/" + r.Reason
	}
	return r.Code + "/" + r.Reason + ": " + r.Detail
}

// Request 是一次回合准入请求。`TenantID` 为空时按 `UserID` 归户（单用户部署两者同源）。
type Request struct {
	SessionID string
	UserID    string
	TenantID  string
	IntentID  string
	TurnID    string
	// SceneRef 随租约带到模型治理层，用于 `cost/meter` 的归因（缺它计量不合法）。
	SceneRef string
}

// Lease 是回合级槽位租约：随 ctx 传进 `RunTurn` 与模型治理层。
type Lease struct {
	ID        string
	TurnID    string
	IntentID  string
	SessionID string
	UserID    string
	TenantID  string
	SlotID    string
	SceneRef  string
	Expires   time.Time
}

// Expired 判定租约是否过期。
func (l *Lease) Expired(now time.Time) bool {
	return l == nil || !now.Before(l.Expires)
}

// Config 是准入配置。数值为 0 表示「该项不施加」，不代替部署声明任何阈值。
type Config struct {
	// RatePerSecond / Burst 是租户级令牌桶；RatePerSecond<=0 即不限速。
	RatePerSecond float64
	Burst         int
	// TenantQuota / QuotaWindow 是租户配额（窗口内准入次数）；TenantQuota<=0 即不限额。
	TenantQuota int
	QuotaWindow time.Duration
	// MaxSessions 是同时在途回合的会话数上限；<=0 不限。
	MaxSessions int
	// MaxSlots 是模型槽位总数；<=0 不限。
	MaxSlots int
	// LeaseTTL 是租约有效期；<=0 取 DefaultLeaseTTL。
	LeaseTTL time.Duration
	// Budget 是预算前置校验（§6.2 的「预算前置」）：返回非 nil 即按 BUDGET_HARD_STOP 拒。
	Budget func(userID string) error
	// Now 是时钟注入点；nil 取 time.Now。
	Now func() time.Time
	// OnExpire 在租约过期回收时回调（调用点在锁外），用于落 `session/degraded`。
	OnExpire func(Lease)
}

// DefaultLeaseTTL 是租约缺省有效期。
//
// 取 2 分钟：它要覆盖一次真实模型调用的最坏耗时（HTTP 超时 60s）再加一次回退调用，
// 但不能长到「进程假死时槽位整天不回收」。过期只是兜底，正常路径由 Release 释放。
const DefaultLeaseTTL = 2 * time.Minute

// Stats 是准入读数（诊断与门禁用，不参与判定）。
type Stats struct {
	Admitted       int64
	Rejected       int64
	ByReason       map[string]int64
	Expired        int64
	ActiveSlots    int
	ActiveSessions int
}

type bucket struct {
	tokens float64
	last   time.Time
}

type window struct {
	start time.Time
	count int
}

// Gate 是准入检查点。并发安全：一个 Server 进程内全局一个。
type Gate struct {
	mu      sync.Mutex
	cfg     Config
	buckets map[string]*bucket
	windows map[string]*window
	slots   map[string]*Lease
	byTurn  map[string]*Lease
	sess    map[string]int
	seq     int64
	stats   Stats
}

// New 构造准入检查点；配置里的 0 值按「不限」处理，不补内部默认阈值。
func New(cfg Config) *Gate {
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	if cfg.LeaseTTL <= 0 {
		cfg.LeaseTTL = DefaultLeaseTTL
	}
	if cfg.QuotaWindow <= 0 {
		cfg.QuotaWindow = time.Minute
	}
	return &Gate{
		cfg:     cfg,
		buckets: map[string]*bucket{},
		windows: map[string]*window{},
		slots:   map[string]*Lease{},
		byTurn:  map[string]*Lease{},
		sess:    map[string]int{},
		stats:   Stats{ByReason: map[string]int64{}},
	}
}

// Check 按固定顺序判定并取得租约。顺序即语义（A-01 §2.3）：先便宜的后昂贵的，
// 但槽位必须最后取——前面任何一步拒绝都不该先占住一个槽位。
func (g *Gate) Check(req Request) (*Lease, error) {
	if req.TurnID == "" || req.SessionID == "" {
		return nil, fmt.Errorf("admission: 缺 turn_id 或 session_id")
	}
	tenant := req.TenantID
	if tenant == "" {
		tenant = req.UserID
	}

	g.mu.Lock()
	now := g.cfg.Now()
	expired := g.sweepLocked(now)
	lease, rej := g.checkLocked(req, tenant, now)
	g.mu.Unlock()

	g.notifyExpired(expired)
	g.reject(rej)
	if rej != nil {
		return nil, rej
	}
	return lease, nil
}

func (g *Gate) checkLocked(req Request, tenant string, now time.Time) (*Lease, *Reject) {
	// 1. 预算前置：硬限在进提供方之前就挡住，避免「花了钱再拒」。
	if g.cfg.Budget != nil {
		if err := g.cfg.Budget(req.UserID); err != nil {
			return nil, &Reject{Code: CodeBudgetHardStop, Reason: ReasonBudget, Detail: err.Error()}
		}
	}
	// 2. 令牌桶（租户 / 设备速率）。
	if g.cfg.RatePerSecond > 0 {
		if !g.takeLocked(tenant, now) {
			return nil, &Reject{Code: CodeCapabilityUnavailable, Reason: ReasonRateLimited}
		}
	}
	// 3. 租户配额（窗口内准入次数）。
	if g.cfg.TenantQuota > 0 {
		w := g.windows[tenant]
		if w == nil || now.Sub(w.start) >= g.cfg.QuotaWindow {
			w = &window{start: now}
			g.windows[tenant] = w
		}
		if w.count >= g.cfg.TenantQuota {
			return nil, &Reject{Code: CodeCapabilityUnavailable, Reason: ReasonQuota}
		}
		w.count++
	}
	// 4. 会话上限：只对「本会话尚未持有租约」的情形判，否则同会话续跑会被误判成过载。
	if g.cfg.MaxSessions > 0 {
		if g.sess[req.SessionID] == 0 && len(g.sess) >= g.cfg.MaxSessions {
			return nil, &Reject{Code: CodeCapabilityUnavailable, Reason: ReasonSessionCap}
		}
	}
	// 5. 回合级槽位。
	if g.cfg.MaxSlots > 0 && len(g.slots) >= g.cfg.MaxSlots {
		return nil, &Reject{Code: CodeCapabilityUnavailable, Reason: ReasonNoSlot}
	}
	g.seq++
	lease := &Lease{
		ID:        fmt.Sprintf("lease-%d", g.seq),
		TurnID:    req.TurnID,
		IntentID:  req.IntentID,
		SessionID: req.SessionID,
		UserID:    req.UserID,
		TenantID:  tenant,
		SlotID:    g.freeSlotLocked(),
		SceneRef:  req.SceneRef,
		Expires:   now.Add(g.cfg.LeaseTTL),
	}
	if old := g.byTurn[req.TurnID]; old != nil {
		// 同回合重复取租约（续跑）复用原槽位，不重复占槽。
		lease.SlotID = old.SlotID
		g.slots[old.SlotID] = lease
	} else {
		g.slots[lease.SlotID] = lease
		g.sess[req.SessionID]++
	}
	g.byTurn[req.TurnID] = lease
	return lease, nil
}

// takeLocked 是经典令牌桶：按经过时间补 token，上限 Burst（Burst<=0 视为 1）。
func (g *Gate) takeLocked(tenant string, now time.Time) bool {
	burst := float64(g.cfg.Burst)
	if burst <= 0 {
		burst = 1
	}
	b := g.buckets[tenant]
	if b == nil {
		b = &bucket{tokens: burst, last: now}
		g.buckets[tenant] = b
	}
	b.tokens += now.Sub(b.last).Seconds() * g.cfg.RatePerSecond
	if b.tokens > burst {
		b.tokens = burst
	}
	b.last = now
	if b.tokens < 1 {
		return false
	}
	b.tokens--
	return true
}

// freeSlotLocked 找最小空闲槽位号；不限槽位时给一个递增号（只为可读，不是上限）。
func (g *Gate) freeSlotLocked() string {
	if g.cfg.MaxSlots <= 0 {
		return fmt.Sprintf("slot-%d", len(g.slots)+1)
	}
	for i := 1; i <= g.cfg.MaxSlots; i++ {
		id := fmt.Sprintf("slot-%d", i)
		if g.slots[id] == nil {
			return id
		}
	}
	return fmt.Sprintf("slot-%d", len(g.slots)+1)
}

// Release 释放租约（结算完成后调用）。重复释放幂等。
func (g *Gate) Release(lease *Lease) {
	if lease == nil {
		return
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	cur := g.slots[lease.SlotID]
	if cur == nil || cur.ID != lease.ID {
		return
	}
	delete(g.slots, lease.SlotID)
	if g.byTurn[lease.TurnID] != nil && g.byTurn[lease.TurnID].ID == lease.ID {
		delete(g.byTurn, lease.TurnID)
	}
	if g.sess[lease.SessionID] > 0 {
		g.sess[lease.SessionID]--
		if g.sess[lease.SessionID] == 0 {
			delete(g.sess, lease.SessionID)
		}
	}
}

// Sweep 回收过期租约并回调 OnExpire。返回被回收的租约。
func (g *Gate) Sweep() []Lease {
	g.mu.Lock()
	expired := g.sweepLocked(g.cfg.Now())
	g.mu.Unlock()
	g.notifyExpired(expired)
	return expired
}

func (g *Gate) sweepLocked(now time.Time) []Lease {
	var out []Lease
	for id, l := range g.slots {
		if !l.Expired(now) {
			continue
		}
		out = append(out, *l)
		delete(g.slots, id)
		if g.byTurn[l.TurnID] != nil && g.byTurn[l.TurnID].ID == l.ID {
			delete(g.byTurn, l.TurnID)
		}
		if g.sess[l.SessionID] > 0 {
			g.sess[l.SessionID]--
			if g.sess[l.SessionID] == 0 {
				delete(g.sess, l.SessionID)
			}
		}
	}
	return out
}

func (g *Gate) notifyExpired(expired []Lease) {
	if len(expired) == 0 {
		return
	}
	g.mu.Lock()
	g.stats.Expired += int64(len(expired))
	cb := g.cfg.OnExpire
	g.mu.Unlock()
	if cb == nil {
		return
	}
	for _, l := range expired {
		cb(l)
	}
}

// reject 记一次拒绝；nil 即成功准入。
func (g *Gate) reject(rej *Reject) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if rej == nil {
		g.stats.Admitted++
		return
	}
	g.stats.Rejected++
	g.stats.ByReason[rej.Reason]++
}

func (g *Gate) statsLocked() Stats {
	s := g.stats
	s.ByReason = map[string]int64{}
	for k, v := range g.stats.ByReason {
		s.ByReason[k] = v
	}
	s.ActiveSlots = len(g.slots)
	s.ActiveSessions = len(g.sess)
	return s
}

// Stats 返回当前读数。
func (g *Gate) Stats() Stats {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.statsLocked()
}
