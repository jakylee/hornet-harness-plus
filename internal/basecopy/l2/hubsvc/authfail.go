package hubsvc

// authfail.go 是认证失败的计数与退避：失败要"有代价"，但不能把代价做成
// 永久拒绝（否则一次误配就锁死整台机器）。
//
// 阈值取 5 次 / 10 分钟，与 `pintable.MaxConsecutiveFail` / `pintable.BlockFor`
// 同值。为什么用同一个数：这两处都是"连续失败到封禁"的策略，一套系统里出现两个
// 不同阈值会让运维无法解释"为什么客户端 5 次被锁、服务端 8 次才锁"。
// 差别只在键：pin 表按 hub 指纹计（防中间人试探），这里按对端地址计（防连接洪泛）。
//
// 计数键取 `remote IP`，不取设备号：未认证连接里设备号是**对端自己声明的**，
// 拿它当键等于让攻击者选择"锁谁"。

import (
	"sync"
	"time"
)

const (
	// MaxConsecutiveFail 是连续失败上限（超过即进入退避）。
	MaxConsecutiveFail = 5
	// BackoffWindow 是退避时长。
	BackoffWindow = 10 * time.Minute
)

type failEntry struct {
	fails int
	until time.Time
}

// Failures 是对端地址 → 失败计数/退避的记账表。
type Failures struct {
	mu  sync.Mutex
	m   map[string]*failEntry
	now func() time.Time
}

// NewFailures 建一张空表。`now` 为 nil 时用 `time.Now`（测试注入虚拟时钟）。
func NewFailures(now func() time.Time) *Failures {
	if now == nil {
		now = time.Now
	}
	return &Failures{m: map[string]*failEntry{}, now: now}
}

// Blocked 判断某地址是否仍在退避中，并返回解除时刻。
func (f *Failures) Blocked(key string) (time.Time, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	e, ok := f.m[key]
	if !ok || e.until.IsZero() {
		return time.Time{}, false
	}
	if f.now().Before(e.until) {
		return e.until, true
	}
	// 退避到期即清零：否则下一次失败会立刻续上 10 分钟，等于永久封禁。
	e.fails, e.until = 0, time.Time{}
	return time.Time{}, false
}

// Fail 记一次失败，返回本轮退避的解除时刻（未达阈值返回零值）。
func (f *Failures) Fail(key string) time.Time {
	f.mu.Lock()
	defer f.mu.Unlock()
	e, ok := f.m[key]
	if !ok {
		e = &failEntry{}
		f.m[key] = e
	}
	e.fails++
	if e.fails >= MaxConsecutiveFail {
		e.until = f.now().Add(BackoffWindow)
		return e.until
	}
	return time.Time{}
}

// Succeed 清零某地址的计数。
func (f *Failures) Succeed(key string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.m, key)
}

// Len 返回当前被记账的地址数（测试与运维观测用）。
func (f *Failures) Len() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.m)
}
