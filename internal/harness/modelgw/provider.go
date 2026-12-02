// Package modelgw 是模型治理层：所有真实模型调用（含回退）都经 `Governed.Call`。
//
// 分层（A-02 §2.1）：
//
//	Governed.ProvideTurnCtx
//	  → 核验回合 lease（准入点签发，回退复用同一 lease）
//	  → 核验 approval_ref（budget/pre-call、动作、provider、模型、参数摘要、额度）
//	  → 预占：写 reservation(reserved) 并 fsync
//	  → provider.Complete
//	  → 成功：写一条 cost/meter，再转 reservation(settled)
//	  → 失败 / 回退：refunded 或 unknown，记录原因
//
// 禁止任何路径绕过本包直连 `providers`；回退不是"再试一次"，而是重新审批、重新预占、
// 产生新的 `call_index`。
package modelgw

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
)

// Request 是一次模型调用请求。`CallIndex` 由治理层分配，调用方不得自填。
type Request struct {
	IntentID  string
	TurnID    string
	SessionID string
	UserID    string
	SceneRef  string
	Prompt    string
	CallIndex int
}

// Completion 是一次成功的提供方回执。token 数必须来自提供方回执，不得估算。
type Completion struct {
	Text             string
	PromptTokens     int
	CompletionTokens int
	DurationMS       int64
}

// FailureClass 决定预占的走向：退款、unknown，还是（有幂等键时）有界重试。
type FailureClass int

const (
	// NotDelivered 请求未送达（拨号失败等）：可退款，也可在支持幂等键时重试。
	NotDelivered FailureClass = iota
	// Rejected 提供方明确失败且未计费：退款。
	Rejected
	// Uncertain 已调用、结果不明（超时、流中断、用量缺失）：进 unknown，禁止自动重试。
	Uncertain
)

// Error 是带分类的调用失败。`Reason` 只进审计，不外发。
type Error struct {
	Class  FailureClass
	Reason string
	Err    error
}

func (e *Error) Error() string {
	if e.Err == nil {
		return fmt.Sprintf("modelgw: %s", e.Reason)
	}
	return fmt.Sprintf("modelgw: %s: %v", e.Reason, e.Err)
}

func (e *Error) Unwrap() error { return e.Err }

// Provider 是模型提供方。实现方只负责一次 HTTP（或进程内）调用，不做治理。
type Provider interface {
	// ID 是可审计的提供方标识，形如 `llm.<model>`（`cost/meter` 的归因依赖这个前缀）。
	ID() string
	// Model 是模型名，进审批回执与参数摘要。
	Model() string
	// Complete 执行一次调用；失败必须返回 *Error 以标明可退款性。
	Complete(ctx context.Context, req Request) (Completion, error)
}

// classify 把任意错误折成带分类的 *Error；未分类错误按「已调用、结果不明」处理。
//
// 为什么默认 unknown：把未知当"未送达"会自动退款，把未知当"成功"会凭空计费。
// 只有能证明的两种才降级为 NotDelivered / Rejected。
func classify(err error, reason string) *Error {
	if err == nil {
		return nil
	}
	if e, ok := err.(*Error); ok {
		return e
	}
	return &Error{Class: Uncertain, Reason: reason, Err: err}
}

// digestText 是 `cost/meter` 事件摘要的派生口径：把「哪一次调用」压进摘要，
// 使 IC-04 能在不扩契约字段的前提下按 turn + digest 把 settled 与计量行连起来。
// MeterDigest 是 digestText 的导出形式：启动对账要在 modelgw 之外按同一口径
// 把预占记录与 `cost/meter` 行连起来，口径写两遍就一定会漂。
func MeterDigest(turnID, providerID string, callIndex int) string {
	return digestText(turnID, providerID, callIndex)
}

func digestText(turnID, provider string, callIndex int) string {
	sum := sha256.Sum256([]byte(fmt.Sprintf("hh|meter|%s|%s|%d", turnID, provider, callIndex)))
	return "sha256:" + hex.EncodeToString(sum[:])
}
