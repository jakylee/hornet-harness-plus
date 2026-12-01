package hubsvc

// session.go 是"一条连接 = 一个会话"的落地：三态 + 一次性迁移 + 回合串行位。
//
// 三态（`unauthenticated → authenticated → ready`，`* → closed`）的取值直接对应
// `decisions.md#D-124` 的 S21：一连接一会话、回合串行。这里不引入第二条连接复用
// 通道，也不在 `ready` 之后回退到前两态——回退会让"已认证"成为可撤销的宣称，
// 而认证失效的唯一途径是断开（重连必须重新认证，见 P13.2 出口条件）。

import (
	"crypto/ed25519"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/jakylee/hornet-harness-plus/internal/basecopy/l1/capability"
)

// State 是会话状态。
type State int

const (
	// StateUnauthenticated 是接入时的初始态：只接受 `hello`。
	StateUnauthenticated State = iota
	// StateAuthenticated 表示双向认证已成立（welcome 已发出），契约五步尚未完成。
	StateAuthenticated
	// StateReady 表示契约已到 `ready`，可以进入业务帧（P13.3）。
	StateReady
	// StateClosed 是终态：连接已断或已拒，任何迁移都不再允许。
	StateClosed
)

func (s State) String() string {
	switch s {
	case StateUnauthenticated:
		return "unauthenticated"
	case StateAuthenticated:
		return "authenticated"
	case StateReady:
		return "ready"
	case StateClosed:
		return "closed"
	default:
		return fmt.Sprintf("state(%d)", int(s))
	}
}

var ErrIllegalState = errors.New("hubsvc: 会话状态迁移非法")
var ErrTurnInFlight = errors.New("hubsvc: 同一会话已有在途回合（S21 回合串行）")

// Session 是一条连接上的会话事实。
//
// 字段全部只读访问 + 一把互斥锁：会话被 accept 协程与回合协程同时触碰，P13.3 起
// 还有心跳协程。锁保护的是"状态与在途标记"，不保护消息内容（消息只在单协程内处理）。
type Session struct {
	mu sync.Mutex

	id        string
	startedAt time.Time

	state State
	// turnInFlight 是 S21 的"回合串行"闸：P13.2 只建立闸本身，P13.3 才真正用。
	turnInFlight bool

	deviceID   string
	deviceName string
	userID     string

	// transcript 是握手四条的摘要，P13.3 的帧密钥由它派生；P13.2 只落值不派生。
	transcript [32]byte
	hasTrans   bool

	remote string

	// nodeCaps 是 P14.3 的 render plan 输入：本连接在 `contract/offer` 声明的能力。
	nodeCaps []capability.Capability
	// granted / observeGranted 是 T13 的**设备级**授予面（场景 allow ∩ 设备声明）。
	granted        []string
	observeGranted bool
	// userGranted / userGrantDeclared 是 `hbs/8` 的**用户级**授予面：
	// 只有用户自证验签成立后才填（`SetUser`），是"设备级 ∩ 用户级"里的后者。
	// declared=false 表示场景未按用户声明或该用户清单为空，按 P3 放行用户级。
	userGranted  []string
	userGrantDec bool
	// nodePub 是 P15.1 的 `act/result` 验签公钥（注册表里的那把）。
	nodePub ed25519.PublicKey
	// nodeCapsDigest 是 T17 的心跳比对基准：`contract/offer` 那一刻算定的能力摘要。
	nodeCapsDigest string
}

// NewSession 建一条未认证会话。`id` 由调用方给（P13.2 用随机 16 字节 hex 前缀）。
func NewSession(id, remote string) *Session {
	return &Session{id: id, remote: remote, startedAt: time.Now().UTC(), state: StateUnauthenticated}
}

// ID / Remote / StartedAt 是只读快照字段。
func (s *Session) ID() string           { return s.id }
func (s *Session) Remote() string       { return s.remote }
func (s *Session) StartedAt() time.Time { return s.startedAt }

// State 返回当前状态。
func (s *Session) State() State {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.state
}

// Device 返回已认证设备标识（未认证为空）。
func (s *Session) Device() (id, name string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.deviceID, s.deviceName
}

// DeviceID 只取设备标识，供回合事件的 `actor` 用（审计里 actor=device_id）。
func (s *Session) DeviceID() string {
	id, _ := s.Device()
	return id
}

// UserID 返回会话的用户主体；单用户本地部署为空时由调用方回落设备标识。
func (s *Session) UserID() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.userID
}

// SetUser 记录**验签成立**的用户主体与其用户级授予面（`hbs/8`）。
//
// 三件事一次落：主体换成断言出来的那个人（后续归属、记忆召回、审计都用它）、
// 用户级清单、以及"这份清单是否真的来自场景声明"（`declared=false` 即 P3 的放行）。
// 传空 `userID` 表示本回合无自证：主体清空、用户级清空（不判）。
func (s *Session) SetUser(userID string, userCaps []string, declared bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.userID = userID
	s.userGranted = append([]string(nil), userCaps...)
	s.userGrantDec = declared && userID != ""
}

// UserGrant 返回用户级授予面与"是否已按用户声明"：前者是副本，后者为 false 时用户级不判。
func (s *Session) UserGrant() ([]string, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.userGranted...), s.userGrantDec
}

// SetNodeCaps 记录本连接在 `contract/offer` 声明的能力（P14.3 的 render plan 输入）。
//
// 只存声明，不存授权：能力清单由 node 侧声明、`node_pub` 锚定（S12），授权面另有一处。
func (s *Session) SetNodeCaps(caps []capability.Capability) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.nodeCaps = append([]capability.Capability(nil), caps...)
}

// NodeCaps 返回本连接声明的能力清单副本。
func (s *Session) NodeCaps() []capability.Capability {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]capability.Capability(nil), s.nodeCaps...)
}

// SetNodeCapsDigest 记录本连接声明的能力清单摘要（T17）。
//
// 为什么要单独存：心跳载荷要填 `capability_digest` 作"端侧能力版本"的比对基准
// （《权威方案》§8.3），而每个 ping 都去重算摘要既浪费又可能与时序错位——摘要在
// `contract/offer` 那一刻就定了（清单只在那一步进来），存下来即可。
func (s *Session) SetNodeCapsDigest(dg string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.nodeCapsDigest = dg
}

// NodeCapsDigest 返回本连接声明的能力摘要；未声明或算不出时为空串（**不伪造**）。
func (s *Session) NodeCapsDigest() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.nodeCapsDigest
}

// SetGrant 记录本连接的**设备级**授予面（T13/S33）。
//
// 边界：这是"场景 allow ∩ 设备声明"的结论，不含用户（用户身份逐 intent 自证，I-USER），
// 也不构成强制点——广播扇出与派发都不按它过滤（H11 未闭，见 decisions.md#D-160）。
func (s *Session) SetGrant(granted []string, observe bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.granted = append([]string(nil), granted...)
	s.observeGranted = observe
}

// Granted 返回授予的能力 id 副本；ObserveGranted 返回旁观角色是否被授予。
func (s *Session) Granted() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.granted...)
}

// ObserveGranted 返回旁观角色是否被授予（未授予时调用方不得据此扩大扇出范围）。
func (s *Session) ObserveGranted() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.observeGranted
}

// SetNodePub 记录注册表里验过的 Node 公钥（P15.1：`act/result` 签名核验用）。
//
// 存的是**注册表**里的那把，不是 hello 里自称的那把：用自称公钥验自称签名等于没验。
func (s *Session) SetNodePub(pub ed25519.PublicKey) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.nodePub = append(ed25519.PublicKey(nil), pub...)
}

// NodePub 返回本连接所用 Node 公钥副本；未认证时为空。
func (s *Session) NodePub() ed25519.PublicKey {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append(ed25519.PublicKey(nil), s.nodePub...)
}

// Transition 迁移状态；只允许 `unauthenticated→authenticated→ready` 与任意态→`closed`。
//
// 幂等关闭：已经是 closed 再 close 不报错（连接关闭路径可能被多次触发）。
func (s *Session) Transition(to State) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.state == to {
		return nil
	}
	if s.state == StateClosed {
		return fmt.Errorf("%w：closed 之后不得再迁移到 %s", ErrIllegalState, to)
	}
	if to == StateClosed {
		s.state = StateClosed
		s.turnInFlight = false
		return nil
	}
	ok := (s.state == StateUnauthenticated && to == StateAuthenticated) ||
		(s.state == StateAuthenticated && to == StateReady)
	if !ok {
		return fmt.Errorf("%w：%s → %s", ErrIllegalState, s.state, to)
	}
	s.state = to
	return nil
}

// MarkAuthenticated 是 `Transition(StateAuthenticated)` 的一步写法，同时落设备事实。
func (s *Session) MarkAuthenticated(deviceID, deviceName, userID string, transcript [32]byte) error {
	if err := s.Transition(StateAuthenticated); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.deviceID, s.deviceName, s.userID = deviceID, deviceName, userID
	s.transcript, s.hasTrans = transcript, true
	return nil
}

// Transcript 返回握手摘要（未握手时 ok=false）。
func (s *Session) Transcript() ([32]byte, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.transcript, s.hasTrans
}

// BeginTurn 取得回合独占位；已有在途回合即拒（S21）。
//
// P13.2 没有业务回合，这个方法的存在是为了让"回合串行"不是 P13.3 才补的策略，
// 而是会话本身就没有并发回合的入口。
func (s *Session) BeginTurn() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.state != StateReady {
		return fmt.Errorf("%w：当前 %s", ErrIllegalState, s.state)
	}
	if s.turnInFlight {
		return ErrTurnInFlight
	}
	s.turnInFlight = true
	return nil
}

// EndTurn 释放回合独占位。
func (s *Session) EndTurn() {
	s.mu.Lock()
	s.turnInFlight = false
	s.mu.Unlock()
}
