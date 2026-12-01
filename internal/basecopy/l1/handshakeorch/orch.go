// Package handshakeorch 把 `secprofile` 的三处判定接到握手流程上（《权威方案》§6.4、§9.4）。
//
// 装配点只有三处，本包**只做接线**，不重做判定：
//   - 启动期：`Start` 先过 `CheckListener`，不通过即拒绝启动（`CONFIG_FORBIDDEN` / `CONFIG_INVALID`）；
//   - 握手期：`OnHello` 过 `Negotiate`，不通过即对外 `AUTH_FAILED`，`reason` 只进审计；
//   - 应答期：`Session.Welcome` 把 `negotiated` 写进 `welcome.security.profile` 并签名。
//
// 另有 Node 侧对照装配 `CheckWelcome`：验 `welcome.sig` 后过 `VerifyGranted`。
//
// 为什么需要这一层：`secprofile` 是纯判定（零依赖、不碰消息），它不知道
// "什么时候判""判失败对外说什么""结果写回哪个字段"。这三件事都是装配事实：
// 写进判定层会把规则与消息结构耦合，不写就又回到"判定存在但从没被调用"——
// 后者正是 D-038 留下缺口时的状态。
//
// 对外错误分两层，与本包无关的调用方只看第一层：
//   - 握手期拒连一律 `AUTH_FAILED`（`Refusal`），不带 detail；`SEC_POLICY_VIOLATION`
//     与具体 `reason` 只进审计回调。回 `reason` 出去等于把 floor 值告诉对端，可被探测。
//   - 启动期失败保留 `CONFIG_FORBIDDEN` / `CONFIG_INVALID`：这是给本端运维看的，
//     不是发给对端的。
package handshakeorch

import (
	"crypto/ed25519"
	"errors"

	"github.com/jakylee/hornet-harness-plus/internal/basecopy/l1/handshake"
	"github.com/jakylee/hornet-harness-plus/internal/basecopy/l1/secprofile"
)

// CodeAuthFailed 是握手期拒连对外的唯一结论（§6.4「失败语义」）。
const CodeAuthFailed = "AUTH_FAILED"

// 审计阶段名。`startup` 的失败不进握手记录（还没开始），`handshake` 的失败要能按
// 对端归因，故分phase 两个值。
const (
	PhaseStartup   = "startup"
	PhaseHandshake = "handshake"
)

// Event 是一条审计事件。`Code` 是分类（可外发的那一层），`Reason` 是细节（只进审计）。
type Event struct {
	Phase  string
	Code   string
	Reason string
	Actor  string // `hub` 表示本端配置问题；`node` 表示对端声明/行为
}

// Auditor 接收审计事件。传 nil 表示不审计——只在测试与工具里合理，
// 生产装配必须传（§6.4 要求拒连可归因）。
type Auditor func(Event)

// Config 是 Hub 侧的启动配置。
//
// 档位与 floor 一律用原始字符串：`secprofile` 要对"定义处不存在的写法"给出
// 确定结论（本端配置错 → `CONFIG_INVALID`），先解析成枚举会把未知值折叠成零值。
type Config struct {
	HubPriv   ed25519.PrivateKey
	HubPub    ed25519.PublicKey // 可省；省则由 HubPriv 派生，两者不一致 → CONFIG_INVALID
	Profile   string            // 本端 security.profile
	Floor     string            // 本端 security_floor
	Transport string            // 监听面：inproc/unix/npipe/wss
	// AllowLowProfileOnExternal 是本端显式授权开关（§9.2：minimal 对外监听默认禁止）。
	AllowLowProfileOnExternal bool
}

// Hub 是已通过启动准入的 Hub 侧装配体。
type Hub struct {
	priv  ed25519.PrivateKey
	pub   ed25519.PublicKey
	cfg   Config
	audit Auditor
}

// Start 是启动期装配：先校验密钥自洽，再过 `CheckListener`，通过才返回可用 Hub。
//
// 失败即"拒绝启动"：调用方不得在 err != nil 时继续监听。错误码保留
// `CONFIG_FORBIDDEN` / `CONFIG_INVALID`（本端运维可读），同时写一条 `startup` 审计。
func Start(cfg Config, audit Auditor) (*Hub, error) {
	if len(cfg.HubPriv) != ed25519.PrivateKeySize {
		return nil, startupFail(audit, &secprofile.Error{
			Code: secprofile.CodeConfigInvalid, Reason: ReasonHubKeyMissing,
		})
	}
	pub, _ := cfg.HubPriv.Public().(ed25519.PublicKey)
	if len(cfg.HubPub) != 0 {
		// 公钥可省，但一旦给了就必须与私钥一致：不一致时"签发的 welcome 验不过"
		// 会以对端拒连的形式出现，比启动即失败难查得多。
		if len(cfg.HubPub) != ed25519.PublicKeySize || !handshake.BytesEqual(pub, cfg.HubPub) {
			return nil, startupFail(audit, &secprofile.Error{
				Code: secprofile.CodeConfigInvalid, Reason: ReasonHubKeyMismatch,
			})
		}
	}
	if _, err := secprofile.CheckListener(listenerRequest(cfg)); err != nil {
		return nil, startupFail(audit, err)
	}
	return &Hub{priv: cfg.HubPriv, pub: pub, cfg: cfg, audit: audit}, nil
}

// ReasonHubKeyMissing / ReasonHubKeyMismatch 是启动期密钥问题，只进审计。
const (
	ReasonHubKeyMissing  = "hub_key_missing"
	ReasonHubKeyMismatch = "hub_key_mismatch"
)

// HubPub 返回本端公钥（由私钥派生或校验过的那个），供 challenge 组包与对端 pin。
func (h *Hub) HubPub() ed25519.PublicKey { return h.pub }

// Profile 返回启动时准入的本端档位；仅在 Start 成功后有意义。
func (h *Hub) Profile() secprofile.Profile { return secprofile.Profile(h.cfg.Profile) }

// OnHello 是握手期装配：对 `hello.security_profile` 做协商，通过则返回绑定该 hello 的会话。
//
// 拒绝只回 `AUTH_FAILED`；`SEC_POLICY_VIOLATION` 与 `reason` 走审计。这样对端无法
// 通过错误码区分"档位不够"与"签名不对"，也就无法逐次试探 floor。
func (h *Hub) OnHello(hello map[string]any) (*Session, error) {
	dec, err := secprofile.Negotiate(secprofile.Request{
		NodeProfile:               handshake.SecurityProfileOf(hello),
		HubProfile:                h.cfg.Profile,
		Floor:                     h.cfg.Floor,
		Transport:                 h.cfg.Transport,
		AllowLowProfileOnExternal: h.cfg.AllowLowProfileOnExternal,
	})
	if err != nil {
		h.emit(Event{Phase: PhaseHandshake, Code: auditCode(err), Reason: auditReason(err), Actor: "node"})
		return nil, &Refusal{Code: CodeAuthFailed}
	}
	return &Session{hub: h, hello: hello, decision: dec}, nil
}

// Session 是一次握手的协商结果，绑定产生它的 hello。
//
// 绑定而非重算是为了防"协商用 A 档、签名覆盖 B 档"：`welcome.sig` 覆盖 hello，
// 若调用方拿另一份 hello 组 welcome，对端验签即失败，但那时已经是"发出去才失败"。
// 会话持有 hello 的引用，`Welcome` 只用它。
type Session struct {
	hub      *Hub
	hello    map[string]any
	decision secprofile.Decision
}

// Negotiated 返回 `min(node, hub)` 后的档位，即将写进 `welcome.security.profile` 的值。
func (s *Session) Negotiated() secprofile.Profile { return s.decision.Negotiated }

// FloorApplied 表示 floor 是否参与了本次判定（仅对外监听为 true），供审计区分
// "本地连接未受 floor 约束"与"对外连接已过 floor 闸"。
func (s *Session) FloorApplied() bool { return s.decision.FloorApplied }

// Hello 返回会话绑定的 hello。
func (s *Session) Hello() map[string]any { return s.hello }

// Grant 是 welcome 里由授权面决定的字段（§6.2）。
type Grant struct {
	// GrantedCapsByUser 是按用户分片的授予能力面；`security` 与 `sig` 不在此列，
	// 前者由协商结果写死，后者由本方法签名生成。
	GrantedCapsByUser map[string][]string
	// ContractHint / RenderPlanBasis 为 nil 时不写该字段（避免用空值占位，
	// 空 map 与"未下发"在字节上不同）。
	ContractHint    any
	RenderPlanBasis any
	// Features 是已与端侧求交的可选特性（D-227）；为空时 welcome 不写 features 键。
	Features []string
}

// Welcome 产出**已签名**的 welcome：`security.profile` 取会话的协商结果，
// `composition_root` 回带 hello 声明值，其余字段来自 `Grant`。
//
// 只做组包与签名，不做 `composition_root` 相等性判定（那属契约自洽层，P2.2/P3.3）。
func (s *Session) Welcome(challenge, auth map[string]any, g Grant) (map[string]any, error) {
	unsigned := map[string]any{
		"security": map[string]any{"profile": string(s.decision.Negotiated)},
		// 该字段在 §6.2 的 welcome 字段集内，恒出现：nil 与空 map 都是"未授予任何能力"，
		// 但字段缺席会让对端无法区分"字段没写"与"授予为空"，故一律写 map。
		"granted_caps_by_user": capsOf(g.GrantedCapsByUser),
	}
	if root, ok := s.hello["composition_root"].(string); ok && root != "" {
		unsigned["composition_root"] = root
	}
	if g.ContractHint != nil {
		unsigned["contract_hint"] = g.ContractHint
	}
	if g.RenderPlanBasis != nil {
		unsigned["render_plan_basis"] = g.RenderPlanBasis
	}
	// D-227：可选特性在签名前写入，故它被 transcript 覆盖；空列表直接删键。
	handshake.WithFeatures(unsigned, g.Features)
	sig, err := handshake.SignWelcome(s.hub.priv, s.hello, challenge, auth, unsigned)
	if err != nil {
		return nil, err
	}
	unsigned["sig"] = sig
	return unsigned, nil
}

// Refusal 是握手期拒连的对外形态：只有 `AUTH_FAILED`，没有 detail。
//
// 刻意不携带 `Reason`：带了就迟早被某处序列化出去。判定细节在 `OnHello` 的
// 审计事件里，本类型只承诺"对外说什么"。
type Refusal struct{ Code string }

func (r *Refusal) Error() string { return r.Code }

// Is 让调用方可用 `errors.Is(err, handshakeorch.ErrRefused)` 判断拒连。
func (r *Refusal) Is(target error) bool { return target == ErrRefused }

// ErrRefused 是拒连的哨兵错误。
var ErrRefused = errors.New("handshakeorch: 握手期拒连")

// CheckWelcome 是 Node 侧的对照装配：验 `welcome.sig` 后校验授予档位不低于声明档位。
//
// 两步顺序不可换：先验签（否则档位字段可能被中间人改写），再比对档位
// （否则"Hub 回了个更低的档"只有单侧约束，见 D-038 第 6 条）。
func CheckWelcome(hubPub ed25519.PublicKey, hello, challenge, auth, welcome map[string]any, declared string) (secprofile.Profile, error) {
	if err := handshake.VerifyWelcome(hubPub, hello, challenge, auth, welcome); err != nil {
		return "", err
	}
	granted := ""
	if sec, ok := welcome["security"].(map[string]any); ok {
		granted, _ = sec["profile"].(string)
	}
	return secprofile.VerifyGranted(declared, granted)
}

// capsOf 把 `map[string][]string` 转成 JCS 可编码的 `map[string]any`。
// 直接传 `map[string][]string` 也能编码，但转一次可避免调用方复用同一 map 时被后续修改影响签名结果。
func capsOf(src map[string][]string) map[string]any {
	out := make(map[string]any, len(src))
	for u, caps := range src {
		cp := make([]any, len(caps))
		for i, c := range caps {
			cp[i] = c
		}
		out[u] = cp
	}
	return out
}

func listenerRequest(cfg Config) secprofile.Request {
	return secprofile.Request{
		HubProfile:                cfg.Profile,
		Floor:                     cfg.Floor,
		Transport:                 cfg.Transport,
		AllowLowProfileOnExternal: cfg.AllowLowProfileOnExternal,
	}
}

// startupFail 记一条启动审计并把错误原样返回：错误码给本端运维，reason 同时进审计。
func startupFail(audit Auditor, err error) error {
	if audit != nil {
		audit(Event{Phase: PhaseStartup, Code: auditCode(err), Reason: auditReason(err), Actor: "hub"})
	}
	return err
}

func (h *Hub) emit(e Event) {
	if h.audit != nil {
		h.audit(e)
	}
}

// auditCode / auditReason 从 secprofile 的判定错误里取两层信息。
// 非本包认识的错误归 `INTERNAL`：宁可审计里出现一条粗分类，也不臆造一个码。
func auditCode(err error) string {
	var se *secprofile.Error
	if errors.As(err, &se) {
		return se.Code
	}
	return "INTERNAL"
}

func auditReason(err error) string {
	var se *secprofile.Error
	if errors.As(err, &se) {
		return se.Reason
	}
	return "unmapped"
}
