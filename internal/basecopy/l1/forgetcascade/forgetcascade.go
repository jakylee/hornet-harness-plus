// Package forgetcascade 实现 P10.1 的 `forget_cascade`（《权威方案》§13.3 `memory/forget`、`memory/expire`）。
//
// 结论先摆明：**级联不是"尽力而为"**。`forget` 的语义是"这条记忆在所有副本上都不存在了"，
// 只要有一个副本没删掉、或删完还能读到，就不是 forget，而是"删了一部分"。因此本包把
// 级联做成三步可判定动作：
//
//  1. **逐个删**：对每个已注册副本调用 forget；任一失败即整体判失败（不吞错、不"部分成功"）。
//  2. **回读确认**：删完对每个副本 `Count(scope)` 回读，非零即 `MEMORY_FORGET_RESIDUAL`。
//  3. **留痕**：级联清单（`cascade:[backend_ids]`）随 `memory/forget` 事件进链，谁被删、删在哪、为什么删都可查。
//
// `expire` 走同一套清单：租约到期的条目按副本逐个清理，返回 `backend#key` 形式的清单，
// 由治理层落 `memory/expire` 事件。
//
// 不支持 forget 的后端不进入本包：注册时即拒（`memoryscopedim` 的 `MEMORY_FORGET_NO_CASCADE`）。
package forgetcascade

import (
	"fmt"
	"sort"
	"time"

	"github.com/jakylee/hornet-harness-plus/internal/basecopy/l1/memoryscopedim"
)

// Copy 是一个记忆副本（后端的最小投影）。`memorygovernance.Backend` 天然满足本接口。
type Copy interface {
	ID() string
	SupportsForget() bool
	Forget(key string) error
	Count(scope memoryscopedim.Scope) int
	Expire(now time.Time) []string
}

// 结论码沿用 §14.3 既有码；Detail 只进审计。
const (
	DetailIncomplete  = "MEMORY_FORGET_INCOMPLETE"
	DetailResidual    = "MEMORY_FORGET_RESIDUAL"
	DetailUnsupported = "MEMORY_FORGET_NO_CASCADE"
)

// Report 是一次级联的结果。
type Report struct {
	// Cascade 是参与级联的副本 id 清单（顺序稳定）。
	Cascade []string
	// Failed 是不接受 forget 或删失败的副本 id。
	Failed []string
	// Residual 是回读确认后仍能数到的条数（必须为 0）。
	Residual int
}

// Forget 级联删除 `keys` 并在所有副本回读确认零残留。
func Forget(copies []Copy, keys []string, scope memoryscopedim.Scope) (Report, error) {
	rep := Report{Cascade: copyIDs(copies)}
	if len(keys) == 0 {
		return rep, fmt.Errorf("PROTO_BAD_REQUEST: %s 缺 keys", DetailIncomplete)
	}
	for _, c := range copies {
		if c == nil || !c.SupportsForget() {
			id := "<nil>"
			if c != nil {
				id = c.ID()
			}
			rep.Failed = append(rep.Failed, id)
		}
	}
	if len(rep.Failed) > 0 {
		return rep, fmt.Errorf("BLOCK_DEP_UNRESOLVED: %s %v", DetailUnsupported, rep.Failed)
	}
	for _, c := range copies {
		for _, k := range keys {
			if err := c.Forget(k); err != nil {
				rep.Failed = append(rep.Failed, c.ID())
				break
			}
		}
	}
	for _, c := range copies {
		rep.Residual += c.Count(scope)
	}
	if len(rep.Failed) > 0 {
		return rep, fmt.Errorf("PROTO_BAD_REQUEST: %s %v", DetailIncomplete, rep.Failed)
	}
	if rep.Residual != 0 {
		return rep, fmt.Errorf("PROTO_BAD_REQUEST: %s 残留 %d", DetailResidual, rep.Residual)
	}
	return rep, nil
}

// Expire 逐副本清理到期条目，返回 `backend#key` 清单（顺序稳定）。
func Expire(copies []Copy, now time.Time) []string {
	var out []string
	for _, c := range copies {
		if c == nil {
			continue
		}
		for _, k := range c.Expire(now) {
			out = append(out, c.ID()+"#"+k)
		}
	}
	sort.Strings(out)
	return out
}

func copyIDs(copies []Copy) []string {
	out := make([]string, 0, len(copies))
	for _, c := range copies {
		if c == nil {
			out = append(out, "<nil>")
			continue
		}
		out = append(out, c.ID())
	}
	sort.Strings(out)
	return out
}
