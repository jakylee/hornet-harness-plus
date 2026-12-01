// Package heartbeat 实现《权威方案》§8 的心跳与漂移检测。
//
// 边界（I4/C12）：心跳只做存活与漂移检测，不做契约对齐、不在关键路径、不写
// `effective_caps`。四摘要不一致只触发一次独立 `contract/reconcile`；
// `capability_digest` 变化只重算 `render plan`，不冻结 cap。
package heartbeat

import (
	"errors"
	"fmt"
)

// 帧类型。
const (
	KindPing = "ping"
	KindPong = "pong"
)

// 会话状态在心跳载荷中的镜像，逐字对应契约状态机取值。
const (
	StatusPending  = "contract_pending"
	StatusReady    = "contract_ready"
	StatusDegraded = "contract_degraded"
)

// 参数默认值（§8.2 表）。场景包可收紧，不可放宽至无上限。
const (
	Interval             = 15  // 秒
	Timeout              = 45  // 秒
	FailThreshold        = 3   // 连续 3 次 ping 无 pong
	ClockSkewLimit       = 300 // 秒
	ReconcileRateLimitMs = 5 * 60 * 1000
	// IdleBudgetPerMin 为空闲心跳开销上限（字节/分钟），§8.4 硬指标。
	// owner 按 Q-P23-1 裁决为单向计 2KB/min：三个 71B 摘要 + 15s 间隔下单向 1568 B/min
	// 装不进原 1KB；只改指标数字，不动任何字节口径（decisions.md#D-044）。
	IdleBudgetPerMin = 2048
)

// 漂移字段名，与 §7.6 的 `drifted` 取值一致。
const (
	FieldContractRoot    = "contract_root"
	FieldCompositionRoot = "composition_root"
	FieldSceneDigest     = "scene_digest"
	FieldEpoch           = "epoch"
)

var (
	ErrBadKind       = errors.New("SCHEMA_INCOMPATIBLE: kind 只取 ping|pong")
	ErrMissingField  = errors.New("SCHEMA_INCOMPATIBLE: 心跳缺必填摘要字段")
	ErrBadStatus     = errors.New("SCHEMA_INCOMPATIBLE: status 取值非法")
	ErrServerTimeReq = errors.New("SCHEMA_INCOMPATIBLE: pong 必须带 server_time")
	ErrPongKind      = errors.New("SCHEMA_INCOMPATIBLE: pong 不匹配任何在手 ping")
)

// Payload 是 ping/pong 的共用载荷。
//
// 字段名与 §8.3 载荷逐字一致：可选字段用 `omitempty`，缺省即不在帧内。
type Payload struct {
	Kind             string `json:"kind"`
	SeqHint          uint64 `json:"seq_hint"`
	TsMono           int64  `json:"ts_mono"`
	ServerTime       int64  `json:"server_time,omitempty"`
	CompositionRoot  string `json:"composition_root"`
	ContractRoot     string `json:"contract_root"`
	SceneDigest      string `json:"scene_digest"`
	Epoch            uint64 `json:"epoch"`
	BudgetDigest     string `json:"budget_digest,omitempty"`
	CapabilityDigest string `json:"capability_digest,omitempty"`
	Status           string `json:"status"`
}

// Validate 校验载荷形状：只放摘要、必填字段齐备、status 合法。
func Validate(p Payload) error {
	if p.Kind != KindPing && p.Kind != KindPong {
		return fmt.Errorf("%w: %q", ErrBadKind, p.Kind)
	}
	if p.CompositionRoot == "" || p.ContractRoot == "" || p.SceneDigest == "" {
		return ErrMissingField
	}
	switch p.Status {
	case StatusPending, StatusReady, StatusDegraded:
	default:
		return fmt.Errorf("%w: %q", ErrBadStatus, p.Status)
	}
	if p.Kind == KindPong && p.ServerTime == 0 {
		return ErrServerTimeReq
	}
	if p.Epoch == 0 {
		return fmt.Errorf("%w: epoch", ErrMissingField)
	}
	return nil
}

// Drift 描述一次漂移：涉及哪些摘要字段，以及是否只有端侧能力版本变化。
type Drift struct {
	Fields         []string
	CapabilityOnly bool
}

// Empty 报告是否无漂移。
func (d Drift) Empty() bool { return len(d.Fields) == 0 }

// Compare 比对两份载荷的四个漂移摘要字段。
//
// `capability_digest` 不参与 `Fields`：它只提示端侧能力版本，触发的是
// `reason:"capability_drift"` 的重算路径，不冻结 cap、不改授权面（§7.6）。
//
// 两边任一为**空值**时不判 `CapabilityOnly`（T17）：空值表示"这一侧没有可比对的版本"
// （Hub 记不到摘要，或对端没报），把它当成差异会让每一次 pong 都变成假漂移，
// 而假漂移会把真漂移淹掉。缺值本身不隐藏——`contract/ready` 的 `node_caps_digest`
// 与运行日志 `node_caps_digest_failed` 是它的曝光面。
func Compare(a, b Payload) Drift {
	var d Drift
	if a.ContractRoot != b.ContractRoot {
		d.Fields = append(d.Fields, FieldContractRoot)
	}
	if a.CompositionRoot != b.CompositionRoot {
		d.Fields = append(d.Fields, FieldCompositionRoot)
	}
	if a.SceneDigest != b.SceneDigest {
		d.Fields = append(d.Fields, FieldSceneDigest)
	}
	if a.Epoch != b.Epoch {
		d.Fields = append(d.Fields, FieldEpoch)
	}
	if a.CapabilityDigest != "" && b.CapabilityDigest != "" &&
		a.CapabilityDigest != b.CapabilityDigest && len(d.Fields) == 0 {
		d.CapabilityOnly = true
	}
	return d
}

// 动作：调用方据此落审计与状态迁移。
const (
	ActionNone         = "none"
	ActionReconcile    = "reconcile"
	ActionRenderPlan   = "render_plan"
	ActionDegraded     = "degraded"
	ActionDisconnect   = "disconnect"
	ActionEpochChanged = "epoch_changed"
	ActionRateLimited  = "rate_limited"
)

// Tracker 维护一侧的心跳判定状态。零值可直接使用。
type Tracker struct {
	miss            int
	degraded        bool
	lastReconcileMs int64
	skewMs          int64
}

// Miss 返回连续无 pong 次数。
func (t *Tracker) Miss() int { return t.miss }

// Degraded 报告当前是否处于只读降级。
func (t *Tracker) Degraded() bool { return t.degraded }

// OnPong 收到对端 pong：复位计数，并从 degraded 恢复。
func (t *Tracker) OnPong() string {
	t.miss = 0
	if t.degraded {
		t.degraded = false
		return ActionReconcile
	}
	return ActionNone
}

// OnMiss 记录一次 ping 无 pong。
//
// 连续 3 次 → `degraded`（只读、工具面禁用）；degraded 后再超时 → 断开。
func (t *Tracker) OnMiss() string {
	t.miss++
	if t.degraded {
		return ActionDisconnect
	}
	if t.miss >= FailThreshold {
		t.degraded = true
		return ActionDegraded
	}
	return ActionNone
}

// ResetMiss 把"连续无 pong"计数清零，但**不改降级标志**。
//
// 为什么要单独一条：`OnPong` 会把 degraded 一并复位，而"本端读循环有进展"（例如正在
// 消费 `act/result`、正在读 blob）只证明**这条连接还在动**，不等于对端恢复了心跳应答。
// 用 OnPong 复位会掩盖真实的失联；用 ResetMiss 只撤销"计数误判"，降级状态仍由 pong 决定。
func (t *Tracker) ResetMiss() { t.miss = 0 }

// OnDrift 处理一次漂移。
//
// 规则（§8.3）：`CONTRACT_PENDING/RECONCILING` 期间不重复触发；
// `CONTRACT_DEGRADED` 后对端恢复触发重新对账时限频；epoch 变化优先于 root 漂移。
func (t *Tracker) OnDrift(d Drift, status string, nowMs int64) string {
	if d.Empty() {
		if d.CapabilityOnly {
			return ActionRenderPlan
		}
		return ActionNone
	}
	for _, f := range d.Fields {
		if f == FieldEpoch {
			return ActionEpochChanged
		}
	}
	if t.degraded || status == StatusDegraded {
		if nowMs-t.lastReconcileMs < ReconcileRateLimitMs {
			return ActionRateLimited
		}
	}
	if status == StatusPending {
		// 对账中：漂移不重复触发，等当前对账完成。
		return ActionNone
	}
	t.lastReconcileMs = nowMs
	return ActionReconcile
}

// OnClockSkew 记录心跳测得的时间漂移（毫秒），返回是否允许发带 `deadline` 的请求。
func (t *Tracker) OnClockSkew(skewMs int64) bool {
	t.skewMs = skewMs
	if skewMs < 0 {
		skewMs = -skewMs
	}
	return skewMs <= ClockSkewLimit*1000
}

// DeadlineAllowed 报告当前是否允许带 `deadline` 的请求。
func (t *Tracker) DeadlineAllowed() bool {
	s := t.skewMs
	if s < 0 {
		s = -s
	}
	return s <= ClockSkewLimit*1000
}

// IdleBytesPerMin 估算空闲心跳开销：单向 4 帧/分钟（interval 15s）按单帧上限计。
//
// 口径：`frameBytes` 为实测单帧序列化长度（含 16B 头与 16B MAC）。
// **单向**：每 15 秒发一次 ping 或一次 pong，故 60/interval = 4 帧；双向会话
// （两侧各发）需再乘 2。§8.4 的 1KB/min 按哪个方向计未明写，实测值见
// `docs/archive/P0-P3/P2-硬指标实测记录.md` 与 `Q-P23-1`（单向 1568 B/min 已超 1KB）。
func IdleBytesPerMin(frameBytes int) int {
	frames := 60 / Interval
	if frames < 1 {
		frames = 1
	}
	return frames * frameBytes
}
