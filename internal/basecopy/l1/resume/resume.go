// Package resume 实现 P1.3 的续连三步判定（《权威方案》§6.5）。
//
// 顺序固定，不得重排：
//  1. `sig` 不符或超窗（默认 120s）→ 全握手；
//  2. `epoch` 不一致 → 全握手（Hub 已重启，密钥与内存态失效）；
//  3. `epoch` 一致但 `contract_root` / `composition_root` / `scene_digest` 不一致 → resume + 强制 `contract/reconcile`。
//
// `<待确认>`：`resume.sig` 的覆盖范围未在 §6.3 冻结表定义，本包把签名校验抽象为调用方注入的
// `VerifySig`，不自造标签与规范化方式。
package resume

import (
	"errors"
	"time"
)

// DefaultWindow 是 §6.5 的默认续连窗口。
const DefaultWindow = 120 * time.Second

// Drift 字段名与 §7.6 `contract/reconcile.drifted` 枚举一致。
const (
	DriftContractRoot    = "contract_root"
	DriftCompositionRoot = "composition_root"
	DriftSceneDigest     = "scene_digest"
	DriftEpoch           = "epoch"
)

// ErrSigInvalid 表示 resume 签名校验失败。
var ErrSigInvalid = errors.New("resume: sig 校验失败")

// Req 是 `resume` 帧载荷（§6.5）。
type Req struct {
	SessionID       string
	Epoch           uint64
	LastSeq         uint32
	ContractRoot    string
	CompositionRoot string
	SceneDigest     string
}

// HubState 是 Hub 侧的会话记录。
type HubState struct {
	Epoch           uint64
	ContractRoot    string
	CompositionRoot string
	SceneDigest     string
	// LastSeen 是最近一次有效帧的时间，用于窗口判定。
	LastSeen time.Time
	// Window 为零时取 DefaultWindow。
	Window time.Duration
}

// Decision 是判定结果。
type Decision int

const (
	// FullHandshake 要求重新走完整四步握手。
	FullHandshake Decision = iota
	// SessionResume 允许续连，无需 reconcile。
	SessionResume
	// ResumeWithReconcile 允许续连，但必须补一次 `contract/reconcile`。
	ResumeWithReconcile
)

func (d Decision) String() string {
	switch d {
	case FullHandshake:
		return "full_handshake"
	case SessionResume:
		return "resume"
	case ResumeWithReconcile:
		return "resume+reconcile"
	}
	return "unknown"
}

// Input 是一次判定所需的全部输入。
type Input struct {
	Req Req
	Hub HubState
	Now time.Time
	// VerifySig 校验 resume 签名；为 nil 时视为"未提供签名"，判全握手（fail-closed）。
	VerifySig func(Req) error
}

// Decide 按 §6.5 顺序给出判定；第二返回值为 `contract/reconcile.drifted` 列表。
func Decide(in Input) (Decision, []string, error) {
	now := in.Now
	if now.IsZero() {
		now = time.Now()
	}
	if in.VerifySig == nil {
		return FullHandshake, nil, ErrSigInvalid
	}
	if err := in.VerifySig(in.Req); err != nil {
		return FullHandshake, nil, errors.Join(ErrSigInvalid, err)
	}
	w := in.Hub.Window
	if w <= 0 {
		w = DefaultWindow
	}
	if in.Hub.LastSeen.IsZero() || now.Sub(in.Hub.LastSeen) > w {
		return FullHandshake, nil, nil
	}
	if in.Req.Epoch != in.Hub.Epoch {
		return FullHandshake, []string{DriftEpoch}, nil
	}
	var drifted []string
	if in.Req.ContractRoot != in.Hub.ContractRoot {
		drifted = append(drifted, DriftContractRoot)
	}
	if in.Req.CompositionRoot != in.Hub.CompositionRoot {
		drifted = append(drifted, DriftCompositionRoot)
	}
	if in.Req.SceneDigest != in.Hub.SceneDigest {
		drifted = append(drifted, DriftSceneDigest)
	}
	if len(drifted) > 0 {
		return ResumeWithReconcile, drifted, nil
	}
	return SessionResume, nil, nil
}
