package clientrt

import (
	"math/rand"
	"time"
)

// backoff.go 是 F-04 的重连退避（规划 §6.7 第 6 条前半：有界指数 + 抖动）。
//
// 为什么不在 `nodeclient` 里写：退避是**策略**，连接库只该知道"这次失败了"。
// 上游 `Run` 已有 `ReconnectDelay` 这个固定间隔；`Options.RetryDelay` 是本次分叉加的
// 钩子，让策略从外面注入——两处各写一份就迟早不一致。
//
// 上限（`Max`）不可省：无上限的指数退避在长时间断网后会变成"几小时才试一次"，
// 网络恢复后用户要等很久。抖动同样不可省：多客户端同时断线时，固定间隔会一起回来打 Server。

// Backoff 是有界指数退避 + 抖动。
type Backoff struct {
	Base    time.Duration // 首次等待
	Max     time.Duration // 单次等待上限
	Attempt int           // 已连续失败次数
	rnd     *rand.Rand
}

// NewBackoff 建一个缺省退避：500ms 起，上限 30s。
func NewBackoff() *Backoff {
	return &Backoff{
		Base: 500 * time.Millisecond,
		Max:  30 * time.Second,
		rnd:  rand.New(rand.NewSource(time.Now().UnixNano())),
	}
}

// Reset 在成功一次后清零（连续失败计数只对"连续"有意义）。
func (b *Backoff) Reset() { b.Attempt = 0 }

// Next 计算下一次等待时长并推进计数。
//
// 抖动取 [50%, 100%]：只往下抖，因此等待永远不会超过 `Max`——这是"有界"的字面含义。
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
