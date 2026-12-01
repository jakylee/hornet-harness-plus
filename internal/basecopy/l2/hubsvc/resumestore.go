// resumestore.go 是 §6.5 续连的 Hub 侧"冷藏表"。
//
// 为什么需要一张表：`D-170` 拍板 `B①`——续连**沿用旧会话密钥**（§6.5 的请求体里
// 没有 `eph_pub`、只有 `last_seq`，本来就指向"接着用"）。这意味着"断链即焚"要变成
// "断链后冷藏 `resume_window`"：连接断了，但该会话的密钥、收发序号与闭包事实
// 还要留一段时间，等对端拿它们回来。
//
// 三条边界（不写下来的话，每条都会被顺手改掉）：
//  1. **一次性认领**：`Peek` 只读、`Claim` 才删（H14）。删的动作必须发生在验签与
//     决策**之后**——旧接口 `Take` 在验签前就取走，一次坏签名即可烧掉真设备的续连机会。
//     同一条 `session_id` 仍只能续一次：`Claim` 是原子认领，两条连接同时续只有一条成功。
//  2. **过期即焚**：超过窗口就删，且不清扫也读不到（`Take` 与 `Sweep` 同一口径）。
//     窗口用 `resume.DefaultWindow`，与 §6.5 的"默认 120s"同源，不在两处各写一个字面量。
//  3. **不落盘**：密钥只活在内存里。落盘等于把"会话密钥的存活期"交给磁盘清理策略，
//     而这层冷藏的意义只是"撑过一次断线"。
package hubsvc

import (
	"sync"
	"time"

	"crypto/ed25519"
	"github.com/jakylee/hornet-harness-plus/internal/basecopy/l1/capability"
	"github.com/jakylee/hornet-harness-plus/internal/basecopy/l1/rekey"
	"github.com/jakylee/hornet-harness-plus/internal/basecopy/l1/sessionchain"
	"github.com/jakylee/hornet-harness-plus/internal/basecopy/l1/resume"
)

// resumeState 是一条可续连的会话事实。
type resumeState struct {
	sessID     string
	deviceID   string
	deviceName string
	nodePub    ed25519.PublicKey
	// transcript 是原握手的摘要：续连不重新握手，但审计与 `rekey` 的 salt 要用它。
	transcript [32]byte

	// rk 直接留存**同一个**代次管理器，而不是只存 `kdf.Keys`：轮换过的会话
	// 当前代与上一代都得能解，只存一代会让"续连后收到上一代 kid 的帧"变成断链。
	rk *rekey.Manager

	// sentSeq 是 Hub 已发出的最后一帧序号；续连后从这里往下排，保证 nonce 不复用。
	sentSeq uint32
	// recvSeq 是 Hub 已收到的最后一帧序号；续连后接收侧从这个水位往下判。
	recvSeq uint32
	// chain 是本会话的结果帧链头（Q-P19-6）：续连时用它接上折叠，并作为
	// `snapcatchup.Resolve` 的 Hub 侧事实（`HeadSeq`/`HeadHash`/`StateHash`）。
	chain sessionchain.Head

	epoch           uint64
	contractRoot    string
	compositionRoot string
	sceneDigest     string

	// nodeCaps / granted / observeGranted 是 `contract/offer` 与 `plan` 期的会话事实。
	//
	// 续连不重跑契约（§6.5 只在第 3 步根不一致时要求对账），但 `turnLoop` 的派发与
	// 广播过滤都要读它们。不在这里留一份，续连后的会话看起来就"没有任何能力、没有
	// 任何授予"——那不是更严格，是**把一次续连接成了功能倒退**（工具面全 `CAP_DENIED`）。
	nodeCaps       []capability.Capability
	granted        []string
	observeGranted bool

	// retain 是本会话的保留段（`hbs/8` 补尾）：续连时用它判"缺口能不能补"，
	// 也给新连接接力登记。为 nil 表示本会话没留下可补的尾（旧记录或空链）。
	retain *sessionchain.Retainer

	// at 是冷藏起点（连接断开时刻），窗口判定与审计都用它。
	at time.Time
}

// resumeStore 是按会话号索引的冷藏表。
type resumeStore struct {
	mu  sync.Mutex
	m   map[string]resumeState
	ttl time.Duration
	now func() time.Time
}

// newResumeStore 建表；`ttl<=0` 取 §6.5 的默认窗口。
func newResumeStore(ttl time.Duration) *resumeStore {
	if ttl <= 0 {
		ttl = resume.DefaultWindow
	}
	return &resumeStore{m: map[string]resumeState{}, ttl: ttl, now: time.Now}
}

// Put 记一条可续连的会话（同 id 覆盖：只会是同一条连接退出时写一次）。
func (s *resumeStore) Put(r resumeState) {
	if s == nil || r.sessID == "" {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.sweepLocked()
	r.at = s.now()
	s.m[r.sessID] = r
}

// Peek 读一条而不删除；过期视同不存在（并就地清扫）。
//
// H14：读与删必须分开。旧接口 `Take` 在**验签之前**就把记录取走，于是任何一次
// "拿着正确 `session_id`、但签名/根/水位不对"的请求都能把真设备的续连机会烧掉——
// 未认证者不需要知道设备私钥，就能让合法设备续不上。现在的顺序是
// `Peek`（只读）→ 验签与决策 → `Claim`（认领即删），失败路径记录原样留着。
func (s *resumeStore) Peek(sessID string) (resumeState, bool) {
	if s == nil || sessID == "" {
		return resumeState{}, false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	r, ok := s.m[sessID]
	if !ok {
		return resumeState{}, false
	}
	if s.now().Sub(r.at) > s.ttl {
		delete(s.m, sessID)
		return resumeState{}, false
	}
	return r, true
}

// Claim 认领一条：存在（且未过期）才删除并返回 true。
//
// 认领是"这条会话交给新连接"的原子动作（§6.5）：两个并发续连只有一条能 Claim 成功，
// 另一条看到 false 就按 `resume_unknown` 拒绝——回合串行的前提（一连接一会话）靠它。
func (s *resumeStore) Claim(sessID string) bool {
	if s == nil || sessID == "" {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	r, ok := s.m[sessID]
	if !ok || s.now().Sub(r.at) > s.ttl {
		return false
	}
	delete(s.m, sessID)
	return true
}

// Len 是当前冷藏条数（运维视图与单测用）。
func (s *resumeStore) Len() int {
	if s == nil {
		return 0
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.sweepLocked()
	return len(s.m)
}

// sweepLocked 清掉过期条目（调用方须持锁）。
func (s *resumeStore) sweepLocked() {
	if len(s.m) == 0 {
		return
	}
	now := s.now()
	for k, v := range s.m {
		if now.Sub(v.at) > s.ttl {
			delete(s.m, k)
		}
	}
}
