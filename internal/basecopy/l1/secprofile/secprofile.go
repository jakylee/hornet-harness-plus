// Package secprofile 实现安全档位谱系与 security_floor 判定（《权威方案》§6.4、§9.2、§9.4）。
//
// 三层判定的分工，本包只做后两层，且只做**判定**不做装配：
//   - 构建期（P1.4/P2.1）：`security.profile` 必填、不低于 floor、只收紧 —— 复用 `internal/l1/configgate`；
//   - 启动期（§9.4）：本端档位在对外监听上是否准入 —— `CheckListener`；
//   - 握手期（§6.4）：对端档位取 `min(rank)` 后低于 floor 且对外监听 —— `Negotiate`。
//
// 本包零依赖：不读配置、不碰消息、不算摘要，输入输出一律字符串与枚举。
// 这样 A/B 两侧可对同一份向量各自判定（`contract/vectors/security/profiles.json`），
// 生成器只做转写、不调用任一实现（同 D-036 的独立性口径）。
//
// 错误分两级（§6.4「失败语义：统一回 AUTH_FAILED，细节只进审计」）：
//   - `Code` 是对外可说的分类（`SEC_POLICY_VIOLATION` / `CONFIG_FORBIDDEN` / `CONFIG_INVALID`）；
//   - `Reason` 是只进审计的细节（`below_floor_external` 等），**不得**回给对端——
//     回出去等于把 floor 值告诉对端，攻击者可据此试探基线。
package secprofile

import "errors"

// Profile 是三档能力谱系之一（§9.2）。定义处只有这三个值，
// `"std"` / `"high"` 一类写法一律按未知档位处理（见 D-038）。
type Profile string

// 三档谱系，强度严格递增。
const (
	Minimal  Profile = "minimal"
	Standard Profile = "standard"
	Strict   Profile = "strict"
)

// rank 返回强度序号；未知档位返回 -1。
func (p Profile) rank() int {
	switch p {
	case Minimal:
		return 0
	case Standard:
		return 1
	case Strict:
		return 2
	default:
		return -1
	}
}

// Known 表示该档位是否在定义处的谱系内。
func (p Profile) Known() bool { return p.rank() >= 0 }

// Transport 是监听/连接方式（§5.1）。前三个为本地，`wss` 为对外。
type Transport string

// 传输谱系。
const (
	Inproc Transport = "inproc"
	Unix   Transport = "unix"
	Npipe  Transport = "npipe"
	Wss    Transport = "wss"
)

// external 判断是否对外监听；未知传输返回 false,false。
//
// 未知传输**不得**默认成"本地"——默认本地就等于默认放行 floor 检查。
func (t Transport) external() (external bool, known bool) {
	switch t {
	case Inproc, Unix, Npipe:
		return false, true
	case Wss:
		return true, true
	default:
		return false, false
	}
}

// 判定结论码（§6.4/§9.2/§9.4）。`OK` 与 `signature` 批次的 `expected.code` 同形。
const (
	CodeOK              = "OK"
	CodePolicyViolation = "SEC_POLICY_VIOLATION" // 握手期拒连（§6.4、§12）
	CodeConfigForbidden = "CONFIG_FORBIDDEN"     // 配置放宽/拒绝启动（§9.2、§9.4）
	CodeConfigInvalid   = "CONFIG_INVALID"       // 本端配置本身不合法（§9.4）
)

// 审计细节（不外发）。
const (
	ReasonUnknownProfile       = "unknown_profile"
	ReasonUnknownTransport     = "unknown_transport"
	ReasonBelowFloorExternal   = "below_floor_external"
	ReasonMinimalOnExternal    = "minimal_on_external"
	ReasonTightenDowngrade     = "tighten_downgrade"
	ReasonGrantedBelowDeclared = "granted_below_declared"
)

// Error 是判定失败；`Code` 可外发，`Reason` 只进审计。
type Error struct {
	Code   string
	Reason string
}

func (e *Error) Error() string { return e.Code + ": " + e.Reason }

func violation(reason string) error {
	return &Error{Code: CodePolicyViolation, Reason: reason}
}

func forbidden(reason string) error {
	return &Error{Code: CodeConfigForbidden, Reason: reason}
}

func invalid(reason string) error {
	return &Error{Code: CodeConfigInvalid, Reason: reason}
}

// ErrUnknownProfile 用于需要 errors.Is 判断的调用方；判定统一返回 *Error。
var ErrUnknownProfile = errors.New("secprofile: 未知安全档位")

// Request 是一次判定的全部输入。
//
// 字段一律用原始字符串：判定必须能对"定义处不存在的写法"给出确定结论，
// 先在调用方解析成枚举再传入，会把未知值悄悄折叠成零值。
type Request struct {
	NodeProfile string // hello.security_profile（对端声明）
	HubProfile  string // 本端 security.profile
	Floor       string // 本端 security_floor
	Transport   string
	// AllowLowProfileOnExternal 是本端显式授权开关（§9.2「minimal 档对外监听默认禁止，需显式授权」）。
	AllowLowProfileOnExternal bool
}

// Decision 是通过后的协商结论。
type Decision struct {
	// Negotiated 是两端取 min 后的档位，Hub 写进 welcome.security.profile。
	Negotiated Profile
	// FloorApplied 表示 floor 参与了判定（仅对外监听为 true），供审计区分
	// "本地连接未受 floor 约束"与"对外连接已过 floor 闸"。
	FloorApplied bool
}

// Negotiate 是握手期判定（§6.4「安全 floor」）：
// `min(rank)` 只在不低于 Hub `security_floor` 时生效；低于 floor 且对外监听 → 拒连。
//
// 判定顺序是契约的一部分（向量按此排列）：
//  1. 对端档位未知 → 拒连（不能当 strict：把"不认识"当"最强"是 fail-open）；
//  2. 传输未知 → 拒连（不能默认本地）；
//  3. 本端 profile/floor 非法 → CONFIG_INVALID（本地配置错，不是对端的错）；
//  4. negotiated = min(node, hub)；
//  5. 仅对外监听才与 floor 比较，再拦 minimal；
//  6. 本地连接不看 floor（§6.4「且对外监听」；§5.1 单机 local_trust），只记 FloorApplied=false。
func Negotiate(req Request) (Decision, error) {
	node, err := peerProfile(req.NodeProfile)
	if err != nil {
		return Decision{}, err
	}
	external, err := peerTransport(req.Transport)
	if err != nil {
		return Decision{}, err
	}
	hub, err := localProfile(req.HubProfile)
	if err != nil {
		return Decision{}, err
	}
	floor, err := localProfile(req.Floor)
	if err != nil {
		return Decision{}, err
	}

	neg := node
	if hub.rank() < node.rank() {
		neg = hub
	}
	if !external {
		return Decision{Negotiated: neg, FloorApplied: false}, nil
	}
	if neg.rank() < floor.rank() {
		return Decision{}, violation(ReasonBelowFloorExternal)
	}
	if neg == Minimal && !req.AllowLowProfileOnExternal {
		return Decision{}, violation(ReasonMinimalOnExternal)
	}
	return Decision{Negotiated: neg, FloorApplied: true}, nil
}

// CheckListener 是启动期准入（§9.4「低档位出现在对外监听且无显式授权」→ 拒绝启动）。
//
// 与 Negotiate 的区别：这里的档位是本端自己的，不是对端声明的，故错误码是
// `CONFIG_FORBIDDEN`（拒绝启动）而不是 `SEC_POLICY_VIOLATION`（拒连）。
func CheckListener(req Request) (Profile, error) {
	own, err := localProfile(req.HubProfile)
	if err != nil {
		return "", err
	}
	external, err := localTransport(req.Transport)
	if err != nil {
		return "", err
	}
	floor, err := localProfile(req.Floor)
	if err != nil {
		return "", err
	}
	if !external {
		return own, nil
	}
	if own.rank() < floor.rank() {
		return "", forbidden(ReasonBelowFloorExternal)
	}
	if own == Minimal && !req.AllowLowProfileOnExternal {
		return "", forbidden(ReasonMinimalOnExternal)
	}
	return own, nil
}

// Tighten 实现「只收紧」（§9.2：`minimal → standard → strict` 允许，反向 `CONFIG_FORBIDDEN`）。
//
// 注意与 `TIGHTEN_ONLY_VIOLATION` 的区别：后者是§2.2 组合求交的结果比 floor 宽松时用的码；
// 安全档位字段本身的放宽，§9.2 明确用 `CONFIG_FORBIDDEN`，两者不是同一层（见 D-038）。
func Tighten(base, ext string) (Profile, error) {
	b, err := localProfile(base)
	if err != nil {
		return "", err
	}
	e, err := localProfile(ext)
	if err != nil {
		return "", err
	}
	if e.rank() < b.rank() {
		return "", forbidden(ReasonTightenDowngrade)
	}
	return e, nil
}

// VerifyGranted 是 Node 侧校验（派生规则，见 D-038）：Hub 在 welcome 里授予的档位
// 不得低于 Node 在 hello 声明的档位，否则 `min(rank)` 只有 Hub 单侧约束，
// Hub 可以回一个更低的 profile 而不被察觉（§6.4 抗降级的同一条原则）。
func VerifyGranted(declared, granted string) (Profile, error) {
	d, err := peerProfile(declared)
	if err != nil {
		return "", err
	}
	g, err := peerProfile(granted)
	if err != nil {
		return "", err
	}
	if g.rank() < d.rank() {
		return "", violation(ReasonGrantedBelowDeclared)
	}
	return g, nil
}

// peerProfile 解析对端声明：未知 → 拒连，不做 fail-closed 到 strict。
func peerProfile(raw string) (Profile, error) {
	p := Profile(raw)
	if !p.Known() {
		return "", violation(ReasonUnknownProfile)
	}
	return p, nil
}

func peerTransport(raw string) (bool, error) {
	external, known := Transport(raw).external()
	if !known {
		return false, violation(ReasonUnknownTransport)
	}
	return external, nil
}

// localProfile 解析本端配置：未知 → CONFIG_INVALID（§9.4 未知键/未知档位属配置错）。
func localProfile(raw string) (Profile, error) {
	p := Profile(raw)
	if !p.Known() {
		return "", invalid(ReasonUnknownProfile)
	}
	return p, nil
}

func localTransport(raw string) (bool, error) {
	external, known := Transport(raw).external()
	if !known {
		return false, invalid(ReasonUnknownTransport)
	}
	return external, nil
}
