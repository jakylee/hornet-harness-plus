// Package audit 实现会话审计链的最小原语（《权威方案》§10.5、I6、C20）。
//
// 链的形状是一条 append-only 哈希链：每条记录带 `prev_hash`（上一条记录的摘要），
// 记录本身按 JCS 规范化后取 SHA256 得到自己的摘要。任何一条被改、被删、被换序，
// 从该点往后的 `prev_hash` 全部对不上——这是"归因链不可伪造"（C20）的唯一实现方式。
//
// 三条边界：
//   - **不记正文**（§10.5）：调用方传 `Payload`，本包只落 `SHA256(JCS(payload))`。
//   - **不 fail-open**（I6）：`Sink` 写失败即进入 `AUDIT_DEGRADED`，此后拒绝
//     `side_effect=state_change` 的高风险动作；链本身不因写失败而"跳过一条继续走"。
//   - **单写者**（C10）：`Chain` 内部串行化，Node 侧不持有本包（I-DOWN：审计链由 Hub 单写）。
//
// 记录字段逐字取 §10.5：`{prev_hash, type, actor(user_id), session, ts, payload_digest, scene_ref, user_id}`。
// 其中 `actor` 在多用户事件里取 `user_id`，在系统事件里取 `hub`/`node`/`device`；
// `user_id` 只在 actor 是用户时同值填写，否则为空——两个字段都在，是为了让
// "谁做的"与"代表谁做的"在链上可区分。
package audit

import (
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"sync"

	"github.com/jakylee/hornet-harness-plus/internal/basecopy/protocol/jcs"
)

// 审计记录类型（事件名）。命名规则：`域/事件`，域取"谁的事实"，事件用过去式。
//
// 已点名的事件（§7.6、§8.4、§7.2）沿用文档写法；其余见《权威方案》§10.5 事件表。
const (
	TypeConfigForbidden = "config/forbidden"
	TypeConfigInvalid   = "config/invalid"

	TypeHandshakeRefused = "handshake/refused"

	TypeAuthzCrossUser      = "authz/cross_user"
	TypeAuthNotSelfAsserted = "auth/not_self_asserted"
	TypeAuthFailed          = "auth/failed"

	TypeContractReady         = "contract/ready"
	TypeContractChange        = "contract/change"
	TypeContractFreeze        = "contract/freeze"
	TypeContractDegraded      = "contract/degraded"
	TypeContractDriftDetected = "contract/drift_detected"

	TypeSessionDegraded     = "session/degraded"
	TypeSessionDisconnected = "session/disconnected"
	TypeSessionEpochChanged = "session/epoch_changed"
	TypeSessionClockSkew    = "session/clock_skew"
	// TypeSessionResumed 是 P5.3 新增的重连事实（§8.4 要求"重连必须落审计"，
	// 但表里只点名了断开/降级/代际/漂移）：过去式、`域/事件` 命名，记录本次
	// 追赶与重放的读数。不进 §14.3 协议错误码表，不动 `hbs/8` 冻结字节。
	TypeSessionResumed = "session/resumed"

	// TypeSessionAuthenticated 是 P13.2 新增的"连接级认证成立"事实：双向认证
	// （设备签名 + hub 签名 + 指纹一致）通过后落一条，断开即失效。
	// 与 `session/resumed` 同一处理方式：`域/事件`、过去式，不进 §14.3 码表，
	// 不动 `hbs/8` 冻结字节。
	TypeSessionAuthenticated = "session/authenticated"

	// TypeTurnIntent / TypeTurnResult 是 P13.3 新增的回合事实：一条 `intent` 与
	// 它对应的 `result` 各落一条，正文只留 `text_digest`，原文不进链。
	//
	// 为什么另立而不复用 `tool/result`：`tool/result` 记的是"某工具跑了什么"，
	// 属执行面；回合记录的是"用户要了什么、回了什么"，属会话事实源。两者归因对象不同，
	// 合并会让"哪条是用户意图"无法回答。命名沿用 §10.5 的 `域/事件` 规则。
	TypeTurnIntent = "turn/intent"
	TypeTurnResult = "turn/result"

	TypeRenderFallback = "render/fallback"

	// TypePluginLoaded / TypePluginUnloaded 是 P6.4 新增的插件生命周期事实。
	//
	// 为什么要落：§17 把"扩展不落审计"列为反模式——插件装载与卸载改的是运行期
	// 可达能力面，若链上不留痕，"谁在什么时候让某个能力变得可用"就不可归因。
	// 命名沿用 §10.5 的 `域/事件`（过去式）规则；两条都不进 §14.3 协议错误码表，
	// 不动 `hbs/8` 冻结字节（与 P5.3 的 `session/resumed` 同一处理方式）。
	TypePluginLoaded   = "plugin/loaded"
	TypePluginUnloaded = "plugin/unloaded"

	// P14.1 场景包管理面事实：安装、激活、回滚各落一条。回滚后"caps 复原"
	// 之所以可核，靠的就是 activation 与 rolled_back 两条相邻记录。
	// 与插件生命周期同一处理方式：`域/事件`、过去式，不进 §14.3 码表。
	TypeSceneInstalled  = "scene/installed"
	TypeSceneActivated  = "scene/activated"
	TypeSceneRolledBack = "scene/rolled_back"

	// TypeSceneDenied 是场景管理面的拒绝事实：验签、锚点、caps 上界任一不过都落一条。
	// 不并入上面三条的原因：payload 正文不落盘，若拒绝共用 `scene/installed`，
	// 链上只剩摘要，事后无法区分"装成了"与"被拒了"。
	TypeSceneDenied = "scene/denied"

	// TypeProviderFallback 是 P14.2 的提供方回退事实：主提供方超时/上游失败，
	// 本回合由备份提供方产出。与 `render/fallback` 分开：那条说"渲染落点降级"，
	// 这条说"模型调用没拿到回复"，混用会让两种故障分不清。
	TypeProviderFallback = "provider/fallback"

	// P14.3 的语音两路事实：`render/plan` 记逐 slot 决策；`tts/offloaded` 与
	// `tts/hub_rendered` 记"这一回合的语音按哪条路真的播完"。
	//
	// 为什么播放结果要另立两条而不是并入 `turn/result`：回合成功只说明"文本回了"，
	// 语音是否播完是另一件事（缺片/超时都发生在文本之后）。合并会让"回了话但没出声"
	// 无法从链上区分出来。命名沿用 `域/事件`（过去式），不进 §14.3 码表。
	TypeRenderPlan   = "render/plan"
	TypeTTSOffloaded = "tts/offloaded"
	TypeTTSHubRender = "tts/hub_rendered"

	// P15.1：动作派发与回执。`tool/result` 是 §5.6/§14.4 既有的事件名（Hub 单写）；
	// `tool/denied` 是"核验没过、因此没有 tool/result"的拒绝事实——两者必须能分开，
	// 否则事后无法回答"这条回合到底有没有执行成功"。
	TypeToolDispatch = "tool/dispatch"
	TypeToolResult   = "tool/result"
	TypeToolDenied   = "tool/denied"

	// TypeBroadcastDelivered 是 T20（S34/D-164）新增的同场景广播投递事实：本回合结果帧
	// 扇出**结束之后**落一条，记"这条回合到过几个连接、谁没写进去、谁被过滤掉"。
	//
	// 为什么必须另立事件而不是塞进 `turn/result`：`turn/result` 落链时广播还没发生
	// （结果先落链、再发帧是本项目既有顺序，见 D-150），把它挪到广播之后等于让回合结果
	// 等别人的连接。投递是回合的**附带效果**，排在 `turn/result` 之后才是它真实的位置。
	//
	// 载荷只记数量与失败/被过滤的会话 id，**不记正文**（§10.5 不记正文是硬约束）。
	TypeBroadcastDelivered = "broadcast/delivered"

	TypeAuditCheckpoint = "audit/checkpoint"
	TypeAuditDegraded   = "audit/degraded"
)

// side_effect 两档，与 `capfreeze` 同口径。
const (
	SideEffectReadOnly    = "read_only"
	SideEffectStateChange = "state_change"
)

// 档位与 checkpoint 密度（§9.2）：minimal 不 checkpoint，standard 每 1000 条，strict 每 100 条。
const (
	ProfileMinimal  = "minimal"
	ProfileStandard = "standard"
	ProfileStrict   = "strict"
)

// ErrAuditDegraded 是 I6 的结论：审计链已不可信，高风险动作一律拒绝。
var ErrAuditDegraded = errors.New("AUDIT_DEGRADED: 审计链落盘失败，拒绝高风险动作")

// ErrBadProfile 表示档位不在三档谱系内（本端配置错，不是对端问题）。
var ErrBadProfile = errors.New("CONFIG_INVALID: 未知 security.profile")

// ErrBrokenChain 表示历史记录之间的 `prev_hash` 对不上。
var ErrBrokenChain = errors.New("AUDIT_CHAIN_BROKEN: 审计链 prev_hash 与上一条摘要不符")

// Record 是一条审计记录（§10.5）。`PrevHash` 由 `Chain.Append` 填，调用方不设。
type Record struct {
	PrevHash      string `json:"prev_hash"`
	Type          string `json:"type"`
	Actor         string `json:"actor"`
	Session       string `json:"session"`
	Ts            int64  `json:"ts"`
	PayloadDigest string `json:"payload_digest"`
	SceneRef      string `json:"scene_ref"`
	UserID        string `json:"user_id"`
}

// ZeroHash 是首条记录的 `prev_hash`：64 个 `0`（无前驱）。
//
// 用 `strings.Repeat` 而非字面量，是为了让"手写长十六进制"扫描（C26、`tools/scanhex`）
// 保持零命中——`0` 串本身没有信息量，不值得为它破例。
var ZeroHash = "sha256:" + strings.Repeat("0", 64)

// Digest 返回记录的链摘要：`sha256:` + hex(SHA256(JCS(record)))，包含 `prev_hash`。
func Digest(r Record) (string, error) {
	sum, err := jcs.Hash(r)
	if err != nil {
		return "", fmt.Errorf("audit: 记录无法规范化：%w", err)
	}
	return "sha256:" + hex.EncodeToString(sum[:]), nil
}

// PayloadDigest 返回载荷摘要：`sha256:` + hex(SHA256(JCS(payload)))。
//
// 传 nil 返回空串（"无载荷"），不返回 `SHA256("null")`：两者在审计上必须可区分，
// 否则"这条事件没带载荷"与"这条事件带了个 null"会混淆。
func PayloadDigest(payload any) (string, error) {
	if payload == nil {
		return "", nil
	}
	sum, err := jcs.Hash(payload)
	if err != nil {
		return "", fmt.Errorf("audit: 载荷无法规范化：%w", err)
	}
	return "sha256:" + hex.EncodeToString(sum[:]), nil
}

// Sink 是落盘端：返回 error 表示这条没写下去。
//
// 刻意不提供"批量刷"或"缓冲":缓冲会让"已 append 但未落盘"成为可观测状态，
// 而 I6 要求审计链的错误以"拒绝动作"的方式暴露，不以"晚点补"的方式消化。
type Sink func(Record) error

// Chain 是一条审计链。零值不可用，须经 `New` 构造。
type Chain struct {
	mu       sync.Mutex
	sink     Sink
	profile  string
	density  int
	prev     string
	seq      uint64
	sinceCP  uint64
	degraded bool
	cause    string
}

// New 构造审计链。`profile` 决定 checkpoint 密度；未知档位返回 `ErrBadProfile`。
func New(sink Sink, profile string) (*Chain, error) {
	d, err := checkpointDensity(profile)
	if err != nil {
		return nil, err
	}
	if sink == nil {
		return nil, errors.New("audit: sink 不得为空（I6 不允许无落盘端的审计链）")
	}
	return &Chain{sink: sink, profile: profile, density: d, prev: ZeroHash}, nil
}

// NewWithDensity 用**显式密度**构造审计链。
//
// 生产路径一律用 `New` 按档位取密度（§9.2 三档）；本构造函数只服务两类调用方：
// group commit 的落盘完整性（checkpoint 位置必须与批提交器同一密度才可判定），
// 以及用较小密度验证"checkpoint 不跳过"的向量与门禁——用 strict 的 100 条
// 在向量里铺不开。
func NewWithDensity(sink Sink, density int) (*Chain, error) {
	if density < 0 {
		return nil, fmt.Errorf("%w: checkpoint 密度不得为负（%d）", ErrBadProfile, density)
	}
	if sink == nil {
		return nil, errors.New("audit: sink 不得为空（I6 不允许无落盘端的审计链）")
	}
	return &Chain{sink: sink, density: density, prev: ZeroHash}, nil
}

func checkpointDensity(profile string) (int, error) {
	switch profile {
	case ProfileMinimal:
		return 0, nil
	case ProfileStandard:
		return 1000, nil
	case ProfileStrict:
		return 100, nil
	default:
		return 0, fmt.Errorf("%w: %q", ErrBadProfile, profile)
	}
}

// Append 追加一条记录：填 `PrevHash`、算摘要、写 sink、推进链头。
//
// 写失败返回错误并进入 degraded，**链头不推进**——若推进了，下一条会指向一条
// 从未落盘的记录，链上出现一个无法验证的空洞。
func (c *Chain) Append(rec Record) (string, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	digest, err := c.appendLocked(rec)
	if err != nil {
		return "", err
	}
	if c.density > 0 && c.sinceCP >= uint64(c.density) {
		if _, err := c.appendLocked(Record{
			Type:          TypeAuditCheckpoint,
			Actor:         rec.Actor,
			Session:       rec.Session,
			Ts:            rec.Ts,
			PayloadDigest: digest, // checkpoint 钉住当前链头
			SceneRef:      rec.SceneRef,
			UserID:        rec.UserID,
		}); err != nil {
			return digest, err
		}
		c.sinceCP = 0
	}
	return digest, nil
}

func (c *Chain) appendLocked(rec Record) (string, error) {
	if c.degraded {
		return "", fmt.Errorf("%w: %s", ErrAuditDegraded, c.cause)
	}
	rec.PrevHash = c.prev
	digest, err := Digest(rec)
	if err != nil {
		return "", err
	}
	if err := c.sink(rec); err != nil {
		c.degraded = true
		c.cause = err.Error()
		return "", fmt.Errorf("audit: 落盘失败：%w", err)
	}
	c.prev = digest
	c.seq++
	c.sinceCP++
	return digest, nil
}

// Head 返回当前链头摘要（最后一条落盘记录的摘要）。
func (c *Chain) Head() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.prev
}

// Seq 返回已落盘条数。
func (c *Chain) Seq() uint64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.seq
}

// Degraded 报告链是否已不可信。
func (c *Chain) Degraded() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.degraded
}

// AllowSideEffect 按 I6 判定某档动作是否可执行：degraded 下拒绝 `state_change`。
//
// 只读动作仍放行——把只读也拒掉等于让"审计盘写满"升级成"整个会话不可用"，
// 与 I6"至少进入 AUDIT_DEGRADED 并拒绝高风险动作"的措辞不符。
func (c *Chain) AllowSideEffect(kind string) error {
	if kind != SideEffectStateChange {
		return nil
	}
	if c.Degraded() {
		return ErrAuditDegraded
	}
	return nil
}

// Verify 全链重算：逐条校验 `PrevHash` 等于上一条的摘要，并返回链尾摘要。
//
// 首条的 `PrevHash` 必须是 `ZeroHash`——否则意味着"链的前半段不在手上"，
// 这种输入不能被当作完整链通过校验。
func Verify(records []Record) (string, error) {
	prev := ZeroHash
	for i, r := range records {
		if r.PrevHash != prev {
			return "", fmt.Errorf("%w：第 %d 条 prev_hash 不符", ErrBrokenChain, i+1)
		}
		d, err := Digest(r)
		if err != nil {
			return "", err
		}
		prev = d
	}
	return prev, nil
}
