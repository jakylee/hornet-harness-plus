package pluginhost

import "github.com/jakylee/hornet-harness-plus/internal/basecopy/l1/pluginlifecycle"

// 本文件把「卸载必须严格 LIFO」这条从口头约定变成可计算的事实（A-07）：
// 判定逻辑不再由本包自己写，而是交给底座 pluginlifecycle.VerifyOrder——
// 它按 effect/apply 的身份键做栈配对，比"看着像逆序"严格。
//
// 为什么值得多这一层：P1-2 改 rollback 时靠的是"遍历 h.order 倒着走"这种结构性保证，
// 一旦以后有人加了并行卸、或者按依赖图卸，代码照样看着对，顺序却已经不对了。

// unloadOrderOK 用底座状态机核对 loadedOrder（真实装载序）与 unloadOrder（实际卸载序）
// 是否严格 LIFO。两个序列里每个插件都以自身 id 作为注册键参与配对。
func unloadOrderOK(loadedOrder, unloadOrder []string) bool {
	ops := make([]string, 0, len(loadedOrder)+len(unloadOrder))
	for _, id := range loadedOrder {
		ops = append(ops, "apply:"+id+":self")
	}
	for _, id := range unloadOrder {
		ops = append(ops, "unapply:"+id+":self")
	}
	return pluginlifecycle.VerifyOrder(ops)
}
