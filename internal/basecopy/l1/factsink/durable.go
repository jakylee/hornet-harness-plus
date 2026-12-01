package factsink

// 落盘端的**持久性声明**。
//
// 为什么要这个声明：`groupcommit.Sink` 是接口，内存夹具与磁盘实现都满足它；
// 若装配代码无法区分两者，"取消终态已持久落盘"就只能靠调用方自觉。
// 生产装配入口用 `RequireDurable` 在**装配期**拒绝内存夹具，而不是在事故
// 复盘时才发现"当时写的是内存"。
//
// 边界：本声明是装配期的门槛，不是密码学证明。真正的证据是"读回复算"——
// 见 `factsink_test.go` 的 `TestRestartReadsBackEventAndAuditChains`。

import (
	"fmt"

	"github.com/jakylee/hornet-harness-plus/internal/basecopy/l1/groupcommit"
)

// Durable 表示本端实现每次返回前已完成 fsync。
func (e *EventLog) Durable() bool { return true }

// WriteBatch 让 EventLog 直接满足 groupcommit.Sink（一次调用一次 fsync）。
func (e *EventLog) WriteBatch(w groupcommit.Write) error { return e.Sink().(groupcommit.SinkFunc)(w) }

// DurableSink 返回带持久性声明的落盘端（供生产装配使用）。
func (e *EventLog) DurableSink() groupcommit.Sink { return e }

// Durability 是落盘端可选的持久性声明接口。
type Durability interface {
	Durable() bool
}

// RequireDurable 在装配期拒绝未声明持久性的落盘端。
//
// 拒绝而不是警告：`AUDIT_DEGRADED` 的语义是"落盘失败即拒高风险动作"，
// 若装配期就把内存夹具当落盘端，这条语义从第一天起就是空的。
func RequireDurable(s groupcommit.Sink, what string) error {
	if s == nil {
		return fmt.Errorf("CONFIG_INVALID: %s 缺落盘端", what)
	}
	d, ok := s.(Durability)
	if !ok || !d.Durable() {
		return fmt.Errorf("CONFIG_INVALID: %s 的落盘端未声明持久性（内存夹具不得进生产装配）", what)
	}
	return nil
}
