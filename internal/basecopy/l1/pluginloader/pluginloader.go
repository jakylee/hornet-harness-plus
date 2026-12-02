// Package pluginloader 实现 P6.1 的"按构建期固化顺序装载"。
//
// 口径来源：《权威方案》§15.3（运行期装载按构建期固化的 start_order[] 与 binding
// table 执行，不重新求解、不重解 manifest）、§2.8（构建期前移）、P6.1 出口条件③
// （compatible 不触发运行期插件升级；升级必须重建闭包与 lock），以及 §15.3 风险回退
// （动态加入一律 CONFIG_FORBIDDEN）。
//
// 职责边界：只判装载顺序与绑定一致性；签名归 pluginsignature、生命周期归
// pluginlifecycle、缺失失败域归 failuredomain。
package pluginloader

// source: hornet-base internal/l1/pluginloader（逐字复制，仅 import 前缀按规范改写）

import (
	"fmt"
	"sort"
	"strings"
)

const (
	CodeOK              = "OK"
	CodeForbidden       = "CONFIG_FORBIDDEN"       // 运行期动态加入 / ordering 违规
	CodeBindingMismatch = "BLOCK_BINDING_MISMATCH" // binding 指向未固化的实现
)

// Binding 是构建期固化的一个插件绑定（id → sha256 + signer + 版本）。
type Binding struct {
	ID     string `json:"id"`
	SHA256 string `json:"sha256"`
	Signer string `json:"signer"`
	Ver    string `json:"version"`
}

// LoaderInput 是一次装载的声明式输入。
type LoaderInput struct {
	StartOrder []string          `json:"start_order"` // 构建期固化顺序（不可运行期重排）
	Bindings   []Binding         `json:"bindings"`    // 构建期 binding table
	Available  []string          `json:"available"`   // 运行期实际可用插件 id（含动态加入探测）
	Upgrades   map[string]string `json:"upgrades"`    // available 里出现的 compatible 新版本（id→ver）；须被忽略
}

// Report 是装载结论。
type Report struct {
	Code     string   `json:"code"`
	Loaded   []string `json:"loaded"`   // 实际装载顺序（== start_order）
	Versions []string `json:"versions"` // 实际装载版本（取自 binding，绝不取 Upgrades）
	Detail   string   `json:"detail,omitempty"`
}

// bindingIndex 建 binding 索引；同一 id 多个绑定即歧义（构建期缺陷，运行期拒）。
func bindingIndex(bs []Binding) (map[string]Binding, string) {
	m := make(map[string]Binding, len(bs))
	for _, b := range bs {
		if prev, ok := m[b.ID]; ok {
			if prev.SHA256 != b.SHA256 || prev.Ver != b.Ver {
				return nil, b.ID
			}
		}
		m[b.ID] = b
	}
	return m, ""
}

// Load 按 start_order[] 顺序装载，全程不重解 manifest、不重新求解依赖。
//
// 判定顺序：
//  1. 任一 start_order 项不在 binding table → CONFIG_FORBIDDEN（未固化的实现不得装载）；
//  2. start_order 中出现不在 available 的项 → CONFIG_FORBIDDEN（动态加入 / 缺失实现）；
//  3. available 中存在 start_order 之外的项 → CONFIG_FORBIDDEN（动态加入探测，即使
//     它同时也在 binding 表里——运行期不得凭 available 追加装载）；
//  4. 全部通过 → loaded 严格等于 start_order。
//
// compatible 语义：本函数**没有**版本区间参数，也没有"择优"逻辑；available 里出现
// 同 id 的新版本不会改变装载结果（装载的就是 binding.SHA256 指向的固化实现）。
// 升级必须重建闭包与 lock（在构建期完成），运行期无升级路径——这是出口条件③。
func Load(in LoaderInput) Report {
	idx, dup := bindingIndex(in.Bindings)
	if dup != "" {
		return Report{Code: CodeBindingMismatch, Detail: fmt.Sprintf("binding 中 %s 有多个不同实现", dup)}
	}

	avail := make(map[string]bool, len(in.Available))
	for _, id := range in.Available {
		avail[id] = true
	}

	// 顺序 3 先判动态加入（这是最硬的 fail-closed，先于逐项装载）。
	var extra []string
	for _, id := range in.Available {
		inOrder := false
		for _, s := range in.StartOrder {
			if s == id {
				inOrder = true
				break
			}
		}
		if !inOrder {
			extra = append(extra, id)
		}
	}
	if len(extra) > 0 {
		sort.Strings(extra)
		return Report{Code: CodeForbidden, Detail: "运行期动态加入: " + strings.Join(extra, ",")}
	}

	// 顺序 1/2：逐项核 binding 与 available。
	for _, id := range in.StartOrder {
		if _, ok := idx[id]; !ok {
			return Report{Code: CodeForbidden, Detail: "start_order 项无 binding: " + id}
		}
		if !avail[id] {
			return Report{Code: CodeForbidden, Detail: "start_order 项不在 available: " + id}
		}
	}

	// 实际版本只取 binding.Ver；Upgrades 里的 compatible 新版本一律忽略。
	// 这是出口条件③"compatible 不触发运行期升级"的可判定落点。
	vers := make([]string, 0, len(in.StartOrder))
	for _, id := range in.StartOrder {
		vers = append(vers, idx[id].Ver)
	}
	return Report{Code: CodeOK, Loaded: append([]string{}, in.StartOrder...), Versions: vers}
}
