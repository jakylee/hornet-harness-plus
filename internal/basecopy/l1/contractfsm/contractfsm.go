// Package contractfsm 实现握手后契约自洽状态机（《权威方案》§7.1、§7.7，P2.1 动作①④）。
//
// 主路径 `WELCOME_SENT → CONTRACT_PENDING → CONTRACT_RECONCILING → CONTRACT_READY`，
// 任一前序态可转 `CONTRACT_DEGRADED`。非 `CONTRACT_READY` 下 `tool.*` 一律 `TOOL_NOT_AVAILABLE`；
// `session.*` 纯文本与 `admin.*` 在 `CONTRACT_DEGRADED` 下仍可用（工具面为空）。
//
// `<偏差>`：图 7-1 未画 `CONTRACT_PENDING → CONTRACT_READY` 的直通箭头，而 §7.2 消息序列允许
// `open→offer→plan→ack→ready` 在无需 reconcile 时直接就绪。本包按消息序列实现（ack 后 ready 可直通），
// 偏差登记于 `open-questions.md`。
package contractfsm

import (
	"errors"
	"fmt"
	"time"
)

// 超时与重试（§7.7）。
const (
	// DefaultTimeout 是契约消息默认超时。
	DefaultTimeout = 10 * time.Second
	// MaxRetries 是超时重试上限，超过即降级。
	MaxRetries = 2
)

// State 是契约状态机的状态。
type State int

const (
	WelcomeSent State = iota
	ContractPending
	ContractReconciling
	ContractReady
	ContractDegraded
)

func (s State) String() string {
	switch s {
	case WelcomeSent:
		return "WELCOME_SENT"
	case ContractPending:
		return "CONTRACT_PENDING"
	case ContractReconciling:
		return "CONTRACT_RECONCILING"
	case ContractReady:
		return "CONTRACT_READY"
	case ContractDegraded:
		return "CONTRACT_DEGRADED"
	}
	return "UNKNOWN"
}

// Event 是推动状态机的事件。
type Event int

const (
	EvOpen Event = iota
	EvAck
	EvReady
	EvNeedReconcile
	EvDrift
	EvTimeout
	EvValidationFail
)

func (e Event) String() string {
	switch e {
	case EvOpen:
		return "contract/open"
	case EvAck:
		return "contract/ack"
	case EvReady:
		return "contract/ready"
	case EvNeedReconcile:
		return "contract/plan(need_reconcile)"
	case EvDrift:
		return "drift"
	case EvTimeout:
		return "timeout"
	case EvValidationFail:
		return "validation_fail"
	}
	return "UNKNOWN"
}

var (
	// ErrIllegalTransition 表示该事件在当前离线下不允许。
	ErrIllegalTransition = errors.New("contractfsm: 非法状态转移")
	// ErrToolNotAvailable 对应 `TOOL_NOT_AVAILABLE`：非 READY 下 `tool.*` 一律拒绝。
	ErrToolNotAvailable = errors.New("contractfsm: 非 CONTRACT_READY，tool.* 返回 TOOL_NOT_AVAILABLE")
	// ErrToolSurfaceEmpty 表示 `CONTRACT_DEGRADED` 下工具面为空。
	ErrToolSurfaceEmpty = errors.New("contractfsm: CONTRACT_DEGRADED，工具面为空")
	// ErrMissingAck 对应"Node 回签缺失 → 能力面不生效，fail-closed"。
	ErrMissingAck = errors.New("contractfsm: 回签缺失，能力面不生效（fail-closed）")
)

// Machine 是契约状态机实例。
type Machine struct {
	state   State
	acked   bool
	retries int
	reason  string
}

// New 创建初始状态（`WELCOME_SENT`）。
func New() *Machine { return &Machine{state: WelcomeSent} }

// State 返回当前状态。
func (m *Machine) State() State { return m.state }

// Acked 返回是否已收到回签。
func (m *Machine) Acked() bool { return m.acked }

// CanReady 报告当前是否可迁入 `CONTRACT_READY`：处于 PENDING/RECONCILING 且已回签。
//
// 这是给"先落审计、再迁状态"的编排层用的预检：`ContractReady` 一旦成立就意味着
// `contract/ready` 已落盘，因此落盘之前必须先确认这一步迁移确实会成功——
// 否则会写出一条"ready 已审计、其实没 ready"的记录，比丢一条更难查。
func (m *Machine) CanReady() bool {
	return m.acked && (m.state == ContractPending || m.state == ContractReconciling)
}

// Reason 返回降级原因（供 doctor 与审计）。
func (m *Machine) Reason() string { return m.reason }

func (m *Machine) degrade(reason string) (State, error) {
	m.state = ContractDegraded
	m.reason = reason
	m.acked = false
	return m.state, nil
}

// Fire 推进一步；非法转移返回 ErrIllegalTransition 且状态不变。
func (m *Machine) Fire(ev Event) (State, error) {
	switch m.state {
	case ContractDegraded:
		// 图 7-1 中 DEGRADED 无出边；仅允许 doctor 修复后以 `contract/open` 重建协商。
		if ev == EvOpen {
			m.state, m.acked, m.retries, m.reason = ContractPending, false, 0, "reopened_after_degraded"
			return m.state, nil
		}
		return m.state, fmt.Errorf("%w：DEGRADED 下只接受 contract/open", ErrIllegalTransition)

	case WelcomeSent:
		if ev != EvOpen {
			return m.state, fmt.Errorf("%w：%s 下只接受 contract/open", ErrIllegalTransition, m.state)
		}
		m.state = ContractPending
		return m.state, nil

	case ContractPending:
		switch ev {
		case EvAck:
			m.acked = true
			return m.state, nil
		case EvReady:
			if !m.acked {
				return m.degrade("missing_ack")
			}
			m.state, m.retries = ContractReady, 0
			return m.state, nil
		case EvNeedReconcile:
			m.state, m.acked = ContractReconciling, false
			return m.state, nil
		case EvTimeout:
			m.retries++
			if m.retries > MaxRetries {
				return m.degrade("timeout_after_retries")
			}
			return m.state, nil
		case EvValidationFail:
			return m.degrade("plan_validation_failed")
		}

	case ContractReconciling:
		switch ev {
		case EvAck:
			m.acked = true
			return m.state, nil
		case EvReady:
			if !m.acked {
				return m.degrade("missing_ack")
			}
			m.state, m.retries = ContractReady, 0
			return m.state, nil
		case EvNeedReconcile:
			m.acked = false
			return m.state, nil
		case EvTimeout:
			m.retries++
			if m.retries > MaxRetries {
				return m.degrade("timeout_after_retries")
			}
			return m.state, nil
		case EvValidationFail:
			return m.degrade("plan_validation_failed")
		}

	case ContractReady:
		switch ev {
		case EvDrift:
			m.state, m.acked = ContractReconciling, false
			return m.state, nil
		case EvTimeout:
			return m.degrade("timeout_in_ready")
		case EvValidationFail:
			return m.degrade("validation_failed_in_ready")
		}
	}
	return m.state, fmt.Errorf("%w：%s 下不接受 %s", ErrIllegalTransition, m.state, ev)
}

// ToolAllowed 判定 `tool.*` 是否可用：仅 `CONTRACT_READY` 允许。
func (m *Machine) ToolAllowed() error {
	switch m.state {
	case ContractReady:
		return nil
	case ContractDegraded:
		return ErrToolSurfaceEmpty
	}
	return ErrToolNotAvailable
}

// TextAllowed 判定纯文本（`session.*`）是否可用：`CONTRACT_DEGRADED` 下仍可用。
func (m *Machine) TextAllowed() bool { return true }

// AdminAllowed 判定 `admin.*` 是否可用：非 READY 亦可（修复入口）。
func (m *Machine) AdminAllowed() bool { return true }

// EffectiveCaps 按"未回签则能力面不生效"给出该端可用能力：非 READY 或未回签 → 空。
func (m *Machine) EffectiveCaps(caps []string) []string {
	if m.state != ContractReady || !m.acked {
		return nil
	}
	out := make([]string, len(caps))
	copy(out, caps)
	return out
}
