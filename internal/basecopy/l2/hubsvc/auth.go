package hubsvc

// auth.go 是 P13.2 的服务端装配：一条连接的完整认证 + 契约到 ready。
//
// 顺序（不可换，与《实施方案》P13.2 接线顺序一致）：
//  1. 只读一帧，且必须是 `hello`——不是就直接断开，不回话、不解释说；
//  2. 取 `node_pub` → `node_id` → 查注册表（未登记/已撤销/公钥不符分别拒）；
//  3. `handshakeorch.OnHello` 做档位协商（低于 floor 即 `AUTH_FAILED`，reason 只进审计）；
//  4. 组 `challenge`（含本端临时 X25519 公钥）并签名发回；
//  5. 读 `auth`，用**注册表里的公钥**验签（不是 hello 自称的公钥）；
//  6. `Session.Welcome` 组 `welcome`（协商档位 + hub 签名）发回；
//  7. 契约五步：open → offer → plan → ack → ready，`contract/ready` **先落盘再迁状态**；
//  8. 会话 `ready` → 落会话索引 → 派生会话密钥 → 进回合循环（P13.3：`intent` 进、`result` 出）。
//
// 失败一律对外同一个码（`AUTH_FAILED`），细节只进审计与运行日志。这不是"含糊其辞"，
// 是 §6.4 要求：区分"档位不够"与"签名不对"等于把 floor 与注册表内容告诉探测者。

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"net"
	"strings"
	"sync"
	"time"

	"github.com/jakylee/hornet-harness-plus/internal/basecopy/l1/audit"
	"github.com/jakylee/hornet-harness-plus/internal/basecopy/l1/deviceid"
	"github.com/jakylee/hornet-harness-plus/internal/basecopy/l1/ecdh"
	"github.com/jakylee/hornet-harness-plus/internal/basecopy/l1/handshake"
	"github.com/jakylee/hornet-harness-plus/internal/basecopy/l1/handshakeorch"
	"github.com/jakylee/hornet-harness-plus/internal/basecopy/l1/identity"
	"github.com/jakylee/hornet-harness-plus/internal/basecopy/l1/kdf"
	"github.com/jakylee/hornet-harness-plus/internal/basecopy/l1/meterwriter"
	"github.com/jakylee/hornet-harness-plus/internal/basecopy/l1/ports"
	"github.com/jakylee/hornet-harness-plus/internal/basecopy/l1/streamfanout"
	"github.com/jakylee/hornet-harness-plus/internal/basecopy/l1/ttsoffload"
	"github.com/jakylee/hornet-harness-plus/internal/basecopy/l1/turn"
	"github.com/jakylee/hornet-harness-plus/internal/basecopy/l2/admin"
	"github.com/jakylee/hornet-harness-plus/internal/basecopy/l2/wire"
)

// AuthFailCode 是对外唯一的认证失败码（§6.4）。
const AuthFailCode = "AUTH_FAILED"

// handshakeBudget 是一次握手的墙钟上限：超过即按失败断开，不让半开连接占住受理位。
const handshakeBudget = 15 * time.Second

// Authenticator 是服务端的一条连接处理器。
type Authenticator struct {
	hub      *handshakeorch.Hub
	priv     ed25519.PrivateKey
	reg      *admin.Registry
	fails    *Failures
	audit    *AuditLog
	sessions *SessionIndex
	log      *RunLog

	sceneRef    string
	closureID   string
	compRoot    string
	hubFP       string
	visibleCaps []string
	// features 是本端支持的可选特性清单（D-227）；空清单即不协商，welcome 不写 features 键。
	// 只有端侧 hello 也声明且本端在此清单内的特性才回声进 welcome。
	features []string

	// minClientVersion 是允许接入的最低客户端程序版本（F-10）；空表示不限制。
	// 已在装配期校验过格式（非法即拒启），这里只做比较。
	minClientVersion string

	// sceneDigest 是闭包锁里的场景摘要；空值时心跳用 SceneDigestUnset 占位。
	sceneDigest string
	// hbEvery/hbLimit 为 0 时取 heartbeat 包常量（测试注入更短节奏，生产不改默认）。
	hbEvery time.Duration
	hbLimit time.Duration

	// writeBudget 是单帧写预算（T1）；为 0 时取 WriteBudgetDefault（10s）。
	// 测试注入更短值以复现"对端不读"。
	writeBudget time.Duration

	// idleTimeout 是回合循环的空闲窗口（H12）；为 0 时取 TurnIdleTimeout（30s）。
	// 只给门禁把 30s 压到秒级用——窗口是契约量（《权威方案》§8.2），生产不改。
	idleTimeout time.Duration

	// creditWait 是"等对端授信"的上界（A10）；为 0 时与空闲窗口同源默认（TurnIdleTimeout）。
	// 与 idleTimeout 分开注入：一个管"多久没帧算死"、一个管"等授信多久"，共用一个字段
	// 会让调一个连带改另一个（H29）。
	creditWait time.Duration

	// turns 是 P13.3 的 `intent_id` 去重索引（§14.3 的 24h 窗），见 ledger.go。
	turns *TurnLedger

	// approvals 是 P15.2 的审批服务；nil 时受控动作不派发（fail-closed）。
	approvals *approvalSvc

	// cognition 是 P15.3 的反思与记忆入口；nil 表示本进程不结算反思
	// （测试与最小装配可省，生产由 `cmd/hornetd` 装配）。
	cognition ports.Cognition

	// table 是 P16 的在线会话表与来源限速器（构造期必建，不做 nil 分支）。
	table *sessionTable

	// meter 是 P14.2 的 `cost/meter` 写者（Hub 单写）；nil 表示未配置计量落盘。
	meter    *meterwriter.Writer
	meterIdx *meterIndex

	// runner 是 P13.5 的回合编排（默认提供方 echo），见 internal/l1/turn。
	runner *turn.Runner

	// toolsAllow 是场景 `settings.tools.allow` 的取值（P15.1 的 pin 表来源）。
	// 空表示场景不许任何工具，因而不派发任何 `result/dispatch`。
	toolsAllow []string

	// grantAllow / observeAllowed / observeCap 是 T13（S33）的授权面输入：
	// 场景声明的可授予能力 id 集、是否允许旁观、以及"我是旁观者"那条能力声明的 id。
	// 三者都来自场景（不在这里硬编码），见 grant.go 的三条边界。
	grantAllow     []string
	observeAllowed bool
	observeCap     string

	// users / userCaps / userNotes 是 `hbs/8` 的用户自证与用户级授予面输入：
	// pin 表（`user_id → 公钥`）、场景按用户声明的能力清单、以及"未声明"记账的去重表。
	users     identity.Pin
	userCaps  map[string][]string
	userMu    sync.Mutex
	userNotes map[string]bool

	// retainFrames 见 `AuthOptions.RetainFrames`：只被回合循环用来建保留段。
	retainFrames int

	// obsMu/obsGrant 是 T21-A 广播影子判定的输入：session id → 该连接是否被授予旁观角色。
	// 订阅表只存 id 与回调，"谁被允许看"要回到会话对象；这张表就是那个缺口的最小补齐，
	// 随订阅登记、随摘除删除。nil 表示没有会话来源（单测直连 registry 时即如此）。
	obsMu    sync.Mutex
	obsGrant map[string]bool

	// streamChunks 是 D-146 阶段 B 的流式分片大小（每帧字符数）；<=0 表示不分片
	// （默认、既有工具零影响）。>0 时 result 按该大小切成多帧增量下发，客户端按序拼接。
	streamChunks int

	// offloadActions / offloadMedia 是 T15（S28）下沉帧的参数载体：引用，不是参数本体。
	// 空值与 nil 同义（默认路径一个字节都不多发）。
	offloadActions []ttsoffload.ActionRef
	offloadMedia   []string

	// res 是 §6.5 续连的冷藏表（`D-170`）：连接退出时写入，重连时一次性取走。
	// nil 表示不启用续连（单测直连 `turnLoop` 时即如此），此时 `serveTurns` 收尾不记。
	res *resumeStore

	// groups 是 D-150 的同场景订阅组；nil 表示不广播（默认）。
	// 非 nil 时每条 ready 连接注册一个订阅者，一次处理的分片扇出到同场景其它在线连接。
	// 场景隔离靠注册表的 sceneRef 分组，跨场景（另一个 Authenticator）不共享本表。
	groups *streamfanout.GroupRegistry

	// bcastDrop 是 B5②（D-199）"连续丢帧回合数"，按订阅者 id 计。
	// 放在 Authenticator 而不是 turnLoop：订阅者跨回合、跨连接存在，计数必须比回合活得久；
	// 一个订阅者在一回合里丢多少帧都只算一个回合（`FanoutAsync` 遇首个写失败即停）。
	bcastDropMu sync.Mutex
	bcastDrop   map[string]int

	// maxFanout 是 `perf.max_fanout` 的装配值（Q-P19-5 ①）；<=0 表示不判。
	// 与 `groups` 同寿命：它是本场景群的扇出上界，跨回合、跨连接一直有效。
	maxFanout int
}

// AuthOptions 是装配参数。
type AuthOptions struct {
	Identity  *admin.Identity
	Profile   string
	Floor     string
	Transport string
	AllowLow  bool
	Registry  *admin.Registry
	Failures  *Failures
	Audit     *AuditLog
	Sessions  *SessionIndex
	Turns     *TurnLedger
	// Provider 是回合提供方；nil 时用 turn.EchoProvider（P13.5 占位）。
	Provider    turn.Provider
	Log         *RunLog
	SceneRef    string
	ClosureID   string
	CompRoot    string
	VisibleCaps []string
	// Features 是本端支持的可选特性（D-227）；与端侧 hello 求交后回声进 welcome。
	// 缺省为空 → `features` 键不出现，字节与旧版逐字相同。
	Features []string

	// MinClientVersion 是允许接入的最低客户端程序版本（F-10、ADR-01 §2.6）。
	//
	// 空表示不限制（字节面与上游一致）。非空时必须是严格 `MAJOR.MINOR.PATCH`——
	// 装配层负责校验"配置本身合法"（非法即拒启），这里只负责"比较"。
	MinClientVersion string

	// SceneDigest 是闭包锁里的场景摘要（`closure.lock` 的 `scene_digest`）。
	SceneDigest string

	// Approvals 是 P15.2 的审批服务；nil 表示未配置，受控动作一律按 APPROVAL_UNAVAILABLE 拒。
	Approvals *approvalSvc

	// Cognition 是 P15.3 的反思与记忆入口；nil 表示不结算反思（测试装配可省）。
	Cognition ports.Cognition

	// DataDir 非空时，构造期自动装配审批服务（队列落在 `<DataDir>/approvals`）。
	// 生产入口只需给数据目录，不必把审批服务的类型暴露到 `cmd`。
	DataDir string
	// ToolsAllow 是场景 `settings.tools.allow`（P15.1：只允许列表内的 slot 被 pin）。
	ToolsAllow []string
	// GrantAllow 是场景声明的可授予能力 id 集（T13/S33）。
	// 空表示**不授予任何能力**（fail-closed，与 `ToolsAllow` 为空即不派发同一口径）。
	GrantAllow []string
	// ObserveAllowed 是场景是否允许"旁观者角色"（T13/S33 的旁观门槛）。
	ObserveAllowed bool
	// ObserveCapID 是"我是旁观者"那条能力声明的 id（空表示本场景没有这种角色）。
	ObserveCapID string
	// Users 是**用户自证**的 pin 表：`user_id → ed25519 公钥`（`hbs/8`，§6.3）。
	// 空表即"一个用户都没 pin"：此时任何带 `user_sig` 的 intent 都会被判 `UNKNOWN_USER`，
	// 不带自证的旧 intent 不受影响（那走 P3 的"用户级不判"）。
	Users identity.Pin
	// GrantByUser 是场景按用户声明的能力清单（`capabilities.grant.by_user`）。
	// 空表或某用户不在表里 → 该用户的用户级不判（P3 放行 + 记账）。
	GrantByUser map[string][]string
	// RetainFrames 是 `hbs/8` 结果帧保留段的容量（**实现参数，不是契约值**）：
	// 只决定"端侧缺口多长还能补尾"，改它不影响链的定义。`<=0` 取 `sessionchain.RetainCapacity`。
	RetainFrames int
	// MeterPath 为 P14.2 的计量索引路径（`<data>/meters.ndjson`）；空值表示不落计量。
	// 只落"成功调用"：回退与失败不写，避免把没拿到的回复记成一次成功消费。
	MeterPath string
	// StreamChunks 为 D-146 阶段 B 的流式分片大小（每帧字符数）；0 表示不分片（默认）。
	StreamChunks int
	// Broadcast 为 D-150 的同场景多客户端广播开关；默认 false（每会话独占自己的 result）。
	// 打开后一次处理的分片会扇出到同场景所有在线连接（来源连接除外，它按权威序直发）。
	// 默认关闭是刻意的：广播意味着一个会话的回合正文会送达同场景的其它设备，
	// 这是权限/隐私口径的扩张，必须显式打开（见 decisions.md#D-150）。
	Broadcast bool
	// HeartbeatInterval/HeartbeatTimeout 为 0 时取 heartbeat 包常量。
	HeartbeatInterval time.Duration
	HeartbeatTimeout  time.Duration
	// MaxFanout 是 `perf.max_fanout` 的运行期取值（Q-P19-5 ①）；0 表示不判（既有行为）。
	//
	// 装配面唯一来源是闭包的 `effective.settings_flat["perf.max_fanout"]`，由 `cmd/hornetd`
	// 读好再下发——Hub 内**不得**自带常量或默认值（否则立刻成为第二定义处，§3）。
	// 判在广播扇出处：进入投递目标的连接数超过它即**拒绝整次扇出**（不截断），
	// 并落 `session/degraded{reason:broadcast_fanout_exceeded}`；本回合不落 `broadcast/delivered`
	// （没有任何投递发生，记一条"投了 0 个"只会误导）。
	MaxFanout int
	// WriteBudget 是单帧写预算（T1）；0 时取 WriteBudgetDefault（10s）。
	// 它只约束"把帧交给内核"这一步，不是业务等待上限（派发回执/审批各有自己的超时）。
	WriteBudget time.Duration
	// IdleTimeout 是回合循环空闲窗口（H12）；0 时取 TurnIdleTimeout（30s）。
	//
	// 只给门禁注入短窗口：窗口取值是《权威方案》§8.2 的口径，生产装配不得改写。
	IdleTimeout time.Duration
	// CreditWaitTimeout 是"等对端授信"的上界（A10）；0 时与 IdleTimeout 同源默认。
	//
	// 与 IdleTimeout 分开：它约束的是流控等待，不是存活判定。门禁可把两者压到不同值，
	// 用来钉住"调空闲窗口不会连带改授信等待"这条性质。
	CreditWaitTimeout time.Duration
	// OffloadActions 是下沉帧要携带的动作引用（T15/S28）。nil（默认）即"本轮无参数载体"。
	//
	// 它是**引用**不是参数本体：每项只带 id/method/`params_digest`/`side_effect`/`approval_ref`，
	// 参数正文留在 Hub 侧。给这个入口是为了让"参数下发 → 端侧收到 → 回执带同样摘要"这条链
	// 能被真 Hub 演练（判据与体量上限仍在 `ttsoffload` 里把关）。
	OffloadActions []ttsoffload.ActionRef
	// OffloadMediaRef 是下沉帧要携带的 blob 摘要引用（同 T15）。
	OffloadMediaRef []string
	// ResumeWindow 是 §6.5 续连窗口；0 时取 `resume.DefaultWindow`（120s）。
	//
	// 给它只是为测试能把窗口压到毫秒级：生产不该调这个值——窗口是契约里的量，
	// 不是实现参数（`D-170` 的 `D①`：两侧取同一常量，不协商）。
	ResumeWindow time.Duration
}

// NewAuthenticator 构造处理器：先过 `handshakeorch.Start`（本端档位/密钥自洽），
// 失败即拒绝启动——不会先开端口、再发现档位不能对外。
func NewAuthenticator(o AuthOptions) (*Authenticator, error) {
	if o.Identity == nil {
		return nil, errors.New("hubsvc: 缺 Hub 身份")
	}
	if o.Registry == nil {
		return nil, errors.New("hubsvc: 缺设备注册表")
	}
	if o.Failures == nil {
		o.Failures = NewFailures(nil)
	}
	if o.Turns == nil {
		o.Turns = NewMemoryTurnLedger()
	}
	a := &Authenticator{
		priv: o.Identity.Priv, reg: o.Registry, fails: o.Failures, audit: o.Audit,
		sessions: o.Sessions, log: o.Log, sceneRef: o.SceneRef, closureID: o.ClosureID,
		compRoot: o.CompRoot, hubFP: o.Identity.Fingerprint, visibleCaps: o.VisibleCaps,
		features: append([]string(nil), o.Features...),
		// F-10：最低客户端版本（已由装配层校验过格式，非法即拒启）。
		minClientVersion: o.MinClientVersion,
		sceneDigest:      o.SceneDigest, hbEvery: o.HeartbeatInterval, hbLimit: o.HeartbeatTimeout,
		writeBudget:    o.WriteBudget,
		idleTimeout:    o.IdleTimeout,
		creditWait:     o.CreditWaitTimeout,
		turns:          o.Turns,
		runner:         turn.NewRunner(o.Provider),
		toolsAllow:     append([]string(nil), o.ToolsAllow...),
		grantAllow:     append([]string(nil), o.GrantAllow...),
		observeAllowed: o.ObserveAllowed,
		observeCap:     o.ObserveCapID,
		users:          copyPin(o.Users),
		userCaps:       copyUserCaps(o.GrantByUser),
		userNotes:      make(map[string]bool),
		retainFrames:   o.RetainFrames,
		approvals:      o.Approvals,
		cognition:      o.Cognition,
		table:          newSessionTable(),
		res:            newResumeStore(o.ResumeWindow),
		streamChunks:   o.StreamChunks,
		offloadActions: append([]ttsoffload.ActionRef(nil), o.OffloadActions...),
		offloadMedia:   append([]string(nil), o.OffloadMediaRef...),
	}
	// D-150：广播默认关。开着才建订阅组——否则零成本、零行为变化。
	if o.Broadcast {
		a.groups = streamfanout.NewGroupRegistry()
		// T21-A：只在广播开时建"旁观授予"表；不开广播就没有收件人，也就没有这个问题。
		a.obsGrant = map[string]bool{}
	}
	// P15.2：给了数据目录就自动装配审批服务（文件队列 + 唯一裁决端口 + 执行前核验器）。
	// 装配失败即配置非法（fail-closed）：受控动作宁可起不来，也不要"没有审批面却放行"。
	if o.DataDir != "" && a.approvals == nil {
		svc, err := newApprovalSvc(a, o.DataDir)
		if err != nil {
			return nil, err
		}
		if err := svc.ensureQueueDirs(); err != nil {
			return nil, err
		}
		a.approvals = svc
	}
	if o.MeterPath != "" {
		idx, err := openMeterIndex(o.MeterPath)
		if err != nil {
			return nil, err
		}
		w, err := meterwriter.New(meterwriter.Config{Role: meterwriter.RoleHub, Sink: idx})
		if err != nil {
			_ = idx.Close()
			return nil, err
		}
		a.meter, a.meterIdx = w, idx
	}
	aud := func(e handshakeorch.Event) {
		a.event(audit.TypeHandshakeRefused, e.Actor, "", "", map[string]any{
			"phase": e.Phase, "code": e.Code, "reason": e.Reason,
		})
		if a.log != nil {
			_ = a.log.Event("warn", "handshake/refused", map[string]any{
				"phase": e.Phase, "code": e.Code, "reason": e.Reason, "actor": e.Actor,
				"hub_fp": a.hubFP,
			})
		}
	}
	h, err := handshakeorch.Start(handshakeorch.Config{
		HubPriv:                   o.Identity.Priv,
		HubPub:                    o.Identity.Pub,
		Profile:                   o.Profile,
		Floor:                     o.Floor,
		Transport:                 o.Transport,
		AllowLowProfileOnExternal: o.AllowLow,
	}, aud)
	if err != nil {
		return nil, err
	}
	a.hub = h
	// Q-P19-5 ①：扇出上界只由装配面给（闭包 `perf.max_fanout`），Hub 不设默认值。
	a.maxFanout = o.MaxFanout
	return a, nil
}

// Hub 返回底层握手装配（测试与工具用）。
func (a *Authenticator) Hub() *handshakeorch.Hub { return a.hub }

// BroadcastMembers 返回本场景当前在线订阅者的会话 id 快照（按 id 排序）。
//
// 供运维视图与门禁断言"断连即摘除"用；未开广播时返回 nil（不是空切片：
// nil 表示"本进程没有这张表"，空切片会让人误以为"表在、只是没人订阅"）。
func (a *Authenticator) BroadcastMembers() []string {
	if a.groups == nil {
		return nil
	}
	subs := a.groups.Members(a.sceneRef)
	out := make([]string, 0, len(subs))
	for _, s := range subs {
		out = append(out, s.ID)
	}
	return out
}

// Close 关闭会话索引与审计落盘（Shutdown 之后调用）。
func (a *Authenticator) Close() {
	if a.sessions != nil {
		_ = a.sessions.Close()
	}
	if a.audit != nil {
		_ = a.audit.Close()
	}
}

// Handle 处理一条连接，直到会话就绪后断开（P13.2 的边界）。
func (a *Authenticator) Handle(conn net.Conn) {
	remote := conn.RemoteAddr().String()
	key := remoteIP(remote)
	sess := NewSession(newSessionID(), remote)
	defer func() { _ = sess.Transition(StateClosed) }()

	// P16：来源限速只压"连 hello 都发不出"的连接（窗口/次数复用配对口径）。
	// 合法客户端第一帧必是 `hello`，所以这条不会碰到任何重连节奏；失败退避仍由
	// `Failures` 负责（§8），两者管的是两类完全不同的连接。
	if !a.table.gate(key) {
		a.refuse(conn, sess, "rate_limited", DetailAttachRate, nil)
		return
	}
	helloSeen := false
	defer func() {
		if !helloSeen {
			a.table.markBad(key)
		}
	}()

	if until, blocked := a.fails.Blocked(key); blocked {
		a.refuse(conn, sess, "backoff", "对端在退避窗口内", map[string]any{"until": until.Format(time.RFC3339)})
		return
	}
	// P16 的尝试限速在 hello 之后（键需要设备维度），见下文。

	_ = conn.SetDeadline(time.Now().Add(handshakeBudget))
	seq := uint32(0)

	typ, hello, err := wire.ReadMessage(conn)
	if err != nil {
		a.refuse(conn, sess, "first_frame", "首帧不可读: "+err.Error(), nil)
		return
	}
	if typ == wire.TypeResume {
		// §6.5 续连：首帧是 `resume` 而不是 `hello`。这条路自己收尾（成功时把控制权
		// 交给 `serveTurnsWith`），所以这里 `return` 之后外层还会把这条新会话关一次。
		helloSeen = true // 续连帧同样是"合法首帧"，不该记限速
		a.handleResume(conn, &seq, hello)
		return
	}
	if typ != wire.TypeHello {
		// 不是 hello 就连回话都不回：回一条"你该先发 hello"等于把协议顺序喂给扫描器。
		a.note(sess, "first_frame_not_hello", map[string]any{"type": typ})
		return
	}

	nodePub, err := wire.NodePub(hello)
	if err != nil {
		a.refuse(conn, sess, "hello_malformed", err.Error(), nil)
		return
	}
	nodeID := deviceid.NodeID(nodePub)

	// Q-P19-8（`hbs/8`）：`hello` 自报的协议版本必须与本端一致。
	//
	// 排在这里（`node_pub` 之后、注册表之前）的理由与 `resume` 的版本判据同档：
	//   - 不排在 `node_pub` 之前：版本判据要按设备号落退避与审计，读不出设备就无主记录；
	//   - 不排在注册表/画像之后：混跑是**升级顺序**问题，不该先被别的判据（画像不符、
	//     未登记）盖掉——那会让"版本不对"这句最有用的话永远不出现。
	//
	// 拒绝代价是可见的：Node 拿到 `AUTH_FAILED`，本次运行失败。这与 `resume` 的"拒绝≠失败"
	// 不同——全握手已经是最后一条路，没有可退的地方，只能如实失败（§14.1 同款口径）。
	//
	// 老端侧（不带 `proto` 键）同样被拒：`hbs/8` 改了 `resume` 的签名材料，混跑迟早断在
	// 别处，不如在握手第一天就断在明处。
	if hp := wire.HelloProto(hello); hp != wire.ProtoVersion {
		a.refuse(conn, sess, "hello_proto_mismatch", "hello 自报协议版本与本端不符",
			map[string]any{"node_id": nodeID, "peer_proto": hp})
		return
	}

	// F-10（ADR-01 §2.6）：程序版本校验紧跟在协议版本之后、**设备注册表之前**。
	//
	// 顺序的两条理由：版本不是凭据，不需要先查注册表；而排在协议版本之后，是因为
	// "协议对不上"比"程序太旧"更根本——协议不符时连 app_version 这个键存不存在都说不准。
	//
	// `min_client_version` 缺省（空）表示不限制，此时整段不执行，字节面与上游一致。
	if min := a.minClientVersion; min != "" {
		got := wire.HelloAppVersion(hello)
		ok, valid := wire.VersionAtLeast(got, min)
		if !valid {
			// 缺失或格式非法：与"版本太低"共用 reason=version（闭集只有这一个值），
			// 靠 detail 与审计字段区分两种成因。
			a.refuseWith(conn, sess, wire.ReasonVersion, "version",
				"hello.app_version 缺失或不是严格 MAJOR.MINOR.PATCH",
				map[string]any{"node_id": nodeID, "app_version": got, "min_client_version": min})
			return
		}
		if !ok {
			a.refuseWith(conn, sess, wire.ReasonVersion, "version",
				"客户端程序版本低于 min_client_version",
				map[string]any{"node_id": nodeID, "app_version": got, "min_client_version": min})
			return
		}
	}

	// 走到这里说明首帧是合法 `hello`：本次连接不算"垃圾连接"，不记限速。
	helloSeen = true
	// T9：设备号一旦认出来，退避就按设备判——同 IP 的另一个设备失败不该牵连本设备。
	if until, blocked := a.fails.Blocked(deviceBackoffKey(nodeID)); blocked {
		a.refuse(conn, sess, "backoff", "设备在退避窗口内", map[string]any{
			"until": until.Format(time.RFC3339), "node_id": nodeID,
		})
		return
	}
	dev, err := a.reg.Authenticate(nodeID, hex.EncodeToString(nodePub))
	if err != nil {
		a.refuse(conn, sess, "device", err.Error(), map[string]any{"node_id": nodeID})
		return
	}

	hs, err := a.hub.OnHello(hello)
	if err != nil {
		// OnHello 已把 reason 交给审计回调；这里只补对外码与计数。
		a.refuse(conn, sess, "profile", err.Error(), map[string]any{"node_id": nodeID})
		return
	}

	eph, err := ecdh.Generate()
	if err != nil {
		a.refuse(conn, sess, "internal", "生成临时密钥失败: "+err.Error(), nil)
		return
	}
	nonceS, err := randomHex(16)
	if err != nil {
		a.refuse(conn, sess, "internal", err.Error(), nil)
		return
	}
	cr := a.compRoot
	if cr == "" {
		cr, _ = hello["composition_root"].(string)
	}
	challenge, err := wire.BuildChallenge(a.priv, hello, wire.ChallengeFields{
		SessionID: sess.ID(),
		NonceS:    nonceS,
		Epoch:     1,
		HubPubHex: hex.EncodeToString(a.hub.HubPub()),
		EphPubS:   eph.Public(),
		CompRoot:  cr,
		Need:      "auth",
	})
	if err != nil {
		a.refuse(conn, sess, "internal", "组 challenge 失败: "+err.Error(), nil)
		return
	}
	if err := sendStep(conn, &seq, wire.TypeChallenge, challenge); err != nil {
		a.note(sess, "write_challenge_failed", map[string]any{"err": err.Error()})
		return
	}

	typ, authMsg, err := wire.ReadMessage(conn)
	if err != nil {
		a.refuse(conn, sess, "auth_frame", "读 auth 失败: "+err.Error(), map[string]any{"node_id": nodeID})
		return
	}
	if typ != wire.TypeAuth {
		a.refuse(conn, sess, "auth_frame", "期待 auth，实得 "+typ, map[string]any{"node_id": nodeID})
		return
	}
	regPub, derr := hex.DecodeString(dev.NodePub)
	if derr != nil || len(regPub) != ed25519.PublicKeySize {
		a.refuse(conn, sess, "device", "注册表公钥非法", map[string]any{"node_id": nodeID})
		return
	}
	if err := wire.NormalizeSignatures(authMsg, "sig"); err != nil {
		a.refuse(conn, sess, "auth_sig", err.Error(), map[string]any{"node_id": nodeID})
		return
	}
	if err := wire.VerifyAuth(ed25519.PublicKey(regPub), hello, challenge, authMsg); err != nil {
		a.refuse(conn, sess, "auth_sig", err.Error(), map[string]any{"node_id": nodeID})
		return
	}

	welcome, err := hs.Welcome(challenge, authMsg, handshakeorch.Grant{
		GrantedCapsByUser: map[string][]string{},
		// D-227：只回声"本端支持 ∩ 端侧声明"的特性；未声明的不替对端开能力。
		Features: handshake.NegotiateFeatures(a.features, handshake.FeaturesOf(hello)),
	})
	if err != nil {
		a.refuse(conn, sess, "welcome", err.Error(), map[string]any{"node_id": nodeID})
		return
	}
	if err := sendStep(conn, &seq, wire.TypeWelcome, welcome); err != nil {
		a.note(sess, "write_welcome_failed", map[string]any{"err": err.Error()})
		return
	}

	tr, terr := handshake.TranscriptHash(hello, challenge, authMsg, welcome)
	if terr != nil {
		a.refuse(conn, sess, "transcript", terr.Error(), nil)
		return
	}
	if err := sess.MarkAuthenticated(nodeID, dev.Name, "", tr); err != nil {
		a.refuse(conn, sess, "state", err.Error(), nil)
		return
	}
	sess.SetNodePub(ed25519.PublicKey(regPub))
	// T9：成功只清本设备的计数；IP 计数只服务"未认出设备"的连接，不该被合法设备清掉。
	a.fails.Succeed(deviceBackoffKey(nodeID))
	a.event(audit.TypeSessionAuthenticated, nodeID, sess.ID(), "", map[string]any{
		"node_id": nodeID, "device_name": dev.Name, "hub_fp": a.hubFP, "remote": remote,
	})
	if a.log != nil {
		_ = a.log.Event("info", "session/authenticated", map[string]any{
			"session": sess.ID(), "node_id": nodeID, "device": dev.Name,
			"profile": string(hs.Negotiated()), "remote": remote,
		})
	}

	// P16：认证通过才登记进表；容量超限即拒，同设备在线则踢旧纳新（T9/H6）。
	// 对外仍 `AUTH_FAILED`，明细进审计与日志——"能连上"和"能进表"是两件事。
	ok, detail, replaced := a.table.enter(sess.ID(), nodeID, dev.Name, sess.UserID(), a.sceneRef, func() {
		_ = conn.Close()
	})
	if !ok {
		a.refuse(conn, sess, "session_limit", detail, map[string]any{"node_id": nodeID})
		return
	}
	for _, old := range replaced {
		// 旧会话是被"更新的同一设备连接"顶掉的，不是故障断开：记一条可解释的事实。
		a.event(audit.TypeSessionDisconnected, nodeID, old, "", map[string]any{
			"reason": "replaced_by_new_session", "new_session": sess.ID(),
		})
		// 审计只存摘要，运维要从运行日志里看到"谁被谁顶掉"。
		a.note(sess, "session_replaced", map[string]any{
			"old_session": old, "new_session": sess.ID(),
		})
	}
	defer a.table.leave(sess.ID())

	if err := a.runContract(conn, &seq, sess, ed25519.PublicKey(regPub)); err != nil {
		a.refuse(conn, sess, "contract", err.Error(), map[string]any{"node_id": nodeID})
		return
	}
	if a.log != nil {
		_ = a.log.Event("info", "session/ready", map[string]any{"session": sess.ID(), "node_id": nodeID})
	}

	// P13.3：ready 之后不主动断，转回合循环。会话密钥在这里才派生——
	// P13.2 只握手不加密，派生出来也无处可用，故延到第一条业务帧之前。
	peerC, err := wire.EphPub(hello, "eph_pub_c")
	if err != nil {
		a.refuse(conn, sess, "keys", err.Error(), map[string]any{"node_id": nodeID})
		return
	}
	shared, err := eph.Shared(peerC)
	if err != nil {
		a.refuse(conn, sess, "keys", err.Error(), map[string]any{"node_id": nodeID})
		return
	}
	keys, err := kdf.Derive(tr, shared, 0)
	if err != nil {
		a.refuse(conn, sess, "keys", err.Error(), map[string]any{"node_id": nodeID})
		return
	}
	_ = conn.SetDeadline(time.Time{})
	a.serveTurns(conn, &seq, sess, keys)
}

// refuse 是对外统一失败的唯一出口：一个码、一条审计、一次计数，然后断开。
//
// T9（H5）：**计数键按"已经认到的身份"取，不按来源 IP 一锅端**。
//
// 原口径是"任何失败都给对端 IP 记一笔"，于是同 NAT / 同机多设备时，一个坏设备
// 能把同 IP 的全部合法设备锁死 10 分钟。现在分两段：
//   - 认到设备之前（首帧不可读、首帧不是 hello、hello 不可解）：只能按 IP 记——
//     这段本来就没有身份，且这些连接是扫描/垃圾流量；
//   - 认到设备之后（签名不符、设备已撤销、档位不合）：按设备号记，与 IP 无关。
//
// 另有两类**不计数**：`rate_limited`（那是来源洪泛的症状，不是凭据失败）与
// `backoff`（这是本表自己的判决，给它计数会让一次洪泛把窗口自我延长成永久封禁）。
//
// 第三类是 `resume_proto_mismatch`：它排在验签之后，能走到这一步的对端已经自证了
// 设备私钥，不存在"猜"的成分；而版本不一致是**升级顺序问题**，不是攻击。给它计数
// 的后果是"老客户端试 5 次续连 → 该设备进 10 分钟退避 → 连全握手也进不去"，
// 把一个可解释的版本差变成一次说不清的连不上。拒绝仍然落审计（`peer_proto` 在案）。
func (a *Authenticator) refuse(conn net.Conn, sess *Session, reason, detail string, fields map[string]any) {
	a.refuseWith(conn, sess, "", reason, detail, fields)
}

// refuseWith 是拒绝的唯一实现：`wireReason` 非空时对外错误帧带 `reason`（`hbs/9`）。
//
// 为什么把 `reason` 与内部 `reason` 分成两个参数：内部那个是审计口径（`backoff`、`device`、
// `hello_proto_mismatch` …），远多于 ADR-01 §2.5 的闭集四个值。把内部值直接写进帧，
// 等于每天在扩一次闭集；分开之后，"哪些拒绝该对外带 reason"变成一个显式决定。
func (a *Authenticator) refuseWith(conn net.Conn, sess *Session, wireReason, reason, detail string, fields map[string]any) {
	key, count := failKey(conn, fields, reason)
	var until time.Time
	if count {
		until = a.fails.Fail(key)
	}
	_ = wire.WriteMessage(conn, 0, wire.TypeError, wire.ErrorBodyWithReason(AuthFailCode, wireReason))
	if fields == nil {
		fields = map[string]any{}
	}
	fields["reason"] = reason
	fields["detail"] = detail
	fields["session"] = sess.ID()
	if key != "" {
		fields["fail_key"] = key
	}
	if !until.IsZero() {
		fields["backoff_until"] = until.Format(time.RFC3339)
	}
	a.event(audit.TypeHandshakeRefused, "node", sess.ID(), "", fields)
	if a.log != nil {
		_ = a.log.Event("warn", "session/refused", fields)
	}
}

// failKey 给一次拒绝定退避键；第二个返回值为 false 表示"这次不计数"。
//
// 不计数的两类（H13）：
//   - `rate_limited` / `backoff`：本身就是"已经计过数"的结果，再计一次会让拒绝自我加权；
//   - `resume_unknown`：续连请求体里只有 `session_id`，拒绝时还不知道是哪个设备，
//     于是旧口径退到**来源地址**——任何未认证者拿乱猜的 `session_id` 灌 5 条，就能把
//     同一 NAT/IP 后面的合法设备整段挡在退避窗口外（实测：5 条垃圾续连后合法设备被
//     `reason=backoff` 拦 10 分钟）。未认证的猜测不该产生状态变更，所以这档不计数；
//     真正的"已知设备续连失败"（`resume_malformed`/`resume_sig`/`resume_stale`/`backoff`）
//     仍按设备号计数，那是有身份依据的计数。
func failKey(conn net.Conn, fields map[string]any, reason string) (string, bool) {
	switch reason {
	// F-10：`version` 不计数。版本不是凭据也不是坏行为——升级期一整机队都会被拒，
	// 计进设备退避等于让"升级完再来"变成"等退避窗口过去再来"（ADR-01 §2.6）。
	case "rate_limited", "backoff", "resume_unknown", "resume_proto_mismatch", "version":
		return "", false
	}
	if nodeID, _ := fields["node_id"].(string); nodeID != "" {
		return deviceBackoffKey(nodeID), true
	}
	if conn == nil || conn.RemoteAddr() == nil {
		return "", false
	}
	return remoteIP(conn.RemoteAddr().String()), true
}

// deviceBackoffKey 是"已认到设备"后的退避键：按设备号，与来源地址无关。
func deviceBackoffKey(nodeID string) string {
	return "node:" + nodeID
}

// note 记"没有对外码、也不该计数"的异常（例如首帧不是 hello）。
func (a *Authenticator) note(sess *Session, event string, fields map[string]any) {
	if a.log == nil {
		return
	}
	if fields == nil {
		fields = map[string]any{}
	}
	fields["session"] = sess.ID()
	_ = a.log.Event("info", "session/"+event, fields)
}

func (a *Authenticator) event(typ, actor, session, userID string, payload map[string]any) {
	if a.audit == nil {
		return
	}
	_, _ = a.audit.Append(audit.Record{
		Type: typ, Actor: actor, Session: session, UserID: userID, SceneRef: a.sceneRef,
	}, payload)
}

func remoteIP(addr string) string {
	if h, _, err := net.SplitHostPort(addr); err == nil {
		return h
	}
	return addr
}

func newSessionID() string {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		return "s-" + strings.ReplaceAll(time.Now().UTC().Format("20060102T150405.000000000"), ".", "")
	}
	return hex.EncodeToString(b)
}

func randomHex(n int) (string, error) {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}
