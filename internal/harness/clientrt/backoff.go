package clientrt

import (
	"context"
	"errors"
	"math/rand"
	"time"
)

// 退避与错误分类（规划 §6.7 第 6 条）：区分「可重试的传输错误」与「不该重试的配置 / 认证错误」。
//
// 为什么要分类而不是一律重试：认证失败、证书不匹配、bundle 缺失这类错误重试一万次也不会好，
// 只会把日志刷满并拖住队列；反过来，断网是常态，不重试就等于一断就丢回合。

// Kind 是一条错误的处置类别。
type Kind int

const (
	// KindTransport 可重试：连接断开、超时、对端关闭。
	KindTransport Kind = iota
	// KindFatal 不可重试且要停止循环：配置 / 认证 / 身份问题。
	KindFatal
	// KindRejected 回合被拒：不自动重放，但循环继续（下一条还能走）。
	KindRejected
)

// ClassifiedError 把处置类别和原始错误绑在一起，便于调用方决定「重试、停、还是跳过」。
type ClassifiedError struct {
	Kind Kind
	Err  error
}

func (e *ClassifiedError) Error() string { return e.Err.Error() }
func (e *ClassifiedError) Unwrap() error { return e.Err }

// Transport 标一条可重试错误。
func Transport(err error) error { return &ClassifiedError{Kind: KindTransport, Err: err} }

// Fatal 标一条要停止循环的错误。
func Fatal(err error) error { return &ClassifiedError{Kind: KindFatal, Err: err} }

// Rejected 标一条「不自动重放」的回合拒绝。
func Rejected(err error) error { return &ClassifiedError{Kind: KindRejected, Err: err} }

// KindOf 取出类别；未标注的错误按 Fatal 处理。
//
// 默认 Fatal 是有意的：未分类的错误如果按可重试处理，会把「代码写错」变成「无限重连」，
// 现场看起来像网络问题，实际永远好不了。宁可停机让人看日志。
func KindOf(err error) Kind {
	var ce *ClassifiedError
	if errors.As(err, &ce) {
		return ce.Kind
	}
	return KindFatal
}

// Backoff 是有界指数退避 + 抖动。
//
// 上限存在是因为无上限的指数退避在长时间断网后会变成「几小时才试一次」，
// 断网恢复后用户要等很久；抖动存在是因为多客户端同时断线时，固定间隔会一起回来打 Hub。
type Backoff struct {
	Base    time.Duration // 首次等待
	Max     time.Duration // 单次等待上限
	Attempt int           // 已连续失败次数
	rnd     *rand.Rand
}

// NewBackoff 建一个缺省退避：500ms 起，上限 30s。
func NewBackoff() *Backoff {
	return &Backoff{Base: 500 * time.Millisecond, Max: 30 * time.Second, rnd: rand.New(rand.NewSource(time.Now().UnixNano()))}
}

// Reset 在成功一次后清零。
func (b *Backoff) Reset() { b.Attempt = 0 }

// Next 计算下一次等待时长并推进计数。
func (b *Backoff) Next() time.Duration {
	base, max := b.Base, b.Max
	if base <= 0 {
		base = 500 * time.Millisecond
	}
	if max <= 0 {
		max = 30 * time.Second
	}
	d := base
	for i := 0; i < b.Attempt && d < max; i++ {
		d *= 2
	}
	if d > max {
		d = max
	}
	b.Attempt++
	// 抖动取 [50%, 100%]：只往下抖，避免比 max 更久。
	half := int64(d / 2)
	if half <= 0 {
		return d
	}
	r := b.rnd
	if r == nil {
		return d
	}
	return time.Duration(half + r.Int63n(half+1))
}

// Sleep 等待 d，或在 ctx 结束时立刻返回 ctx 的错误。
func Sleep(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return ctx.Err()
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}
