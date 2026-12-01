package wire

// version.go —— `hbs/9` 的程序版本口径（F-10、ADR-01 §2.6）。
//
// 形状是契约的一部分：`app_version` 与 `min_client_version` 只接受严格
// `MAJOR.MINOR.PATCH`（三段十进制、无前导零、无预发布、无构建元数据），比较按数值三元组
// 字典序。把这套规则放在 wire 而不是上层，是因为它约束的是**线上字段的形状**，
// 不是某一端的实现偏好——两端各写一份解析，迟早会出现"Server 认为 1.2.3 合法、
// Client 认为非法"的分歧，而那种分歧只会表现为握手失败且原因不明。

import (
	"strconv"
	"strings"
)

// ReasonVersion 是 `reason` 闭集（ADR-01 §2.5）里与程序版本相关的唯一取值（`hbs/9` 首冻）。
//
// 闭集只有 `admission`、`backup_drain`、`version`、`provider_failed` 四个值；冻结后只追加、
// 不重排、不复用旧值。缺字段与版本过低共用它，靠审计 detail 区分成因。
const ReasonVersion = "version"

// Version 是解析后的版本三元组。
type Version struct {
	Major int
	Minor int
	Patch int
}

// ParseVersion 按严格 `X.Y.Z` 解析；不合格返回 ok=false。
//
// 严格性的三条都来自 ADR-01：三段必须有；每段只允许十进制数字；不允许前导零
// （`01` 与 `1` 是同一个数值的两种写法，允许它等于给线上字段开了形状漏洞）。
// 预发布与构建元数据（`-rc1`、`+build`）一律拒绝：它们会引入"同版本不同内容"的可能。
func ParseVersion(s string) (Version, bool) {
	var v Version
	parts := strings.Split(s, ".")
	if len(parts) != 3 {
		return v, false
	}
	out := [3]int{}
	for i, p := range parts {
		if p == "" || len(p) > 9 {
			return v, false
		}
		for _, c := range p {
			if c < '0' || c > '9' {
				return v, false
			}
		}
		if len(p) > 1 && p[0] == '0' {
			return v, false
		}
		n, err := strconv.Atoi(p)
		if err != nil {
			return v, false
		}
		out[i] = n
	}
	v.Major, v.Minor, v.Patch = out[0], out[1], out[2]
	return v, true
}

// CompareVersion 比较两个版本：小于返回 -1，相等返回 0，大于返回 1。
//
// 任一参数不合法时返回 (0,false)——调用方必须显式处理"没法比"，
// 不能把它当作"相等"悄悄放行。
func CompareVersion(a, b string) (int, bool) {
	av, ok := ParseVersion(a)
	if !ok {
		return 0, false
	}
	bv, ok := ParseVersion(b)
	if !ok {
		return 0, false
	}
	switch {
	case av.Major != bv.Major:
		if av.Major < bv.Major {
			return -1, true
		}
		return 1, true
	case av.Minor != bv.Minor:
		if av.Minor < bv.Minor {
			return -1, true
		}
		return 1, true
	case av.Patch != bv.Patch:
		if av.Patch < bv.Patch {
			return -1, true
		}
		return 1, true
	}
	return 0, true
}

// VersionAtLeast 判 got 是否不低于 min；两个版本都必须合法。
//
// 返回 (满足, 双方均合法)：把"合法性"单独交回，是为了让调用方能拒绝"hello 里根本没有
// `app_version` 或格式不对"这种情况——那是 `reason=version` 的另一个成因，
// 与"版本太低"共用一个 reason，但审计 detail 必须能分开。
func VersionAtLeast(got, min string) (bool, bool) {
	cmp, ok := CompareVersion(got, min)
	if !ok {
		return false, false
	}
	return cmp >= 0, true
}

// HelloAppVersion 读 hello 里的 `app_version`（`hbs/9` 必填）。
//
// 不做 trim、不做容错：形状不对就是不对，宽松解析会把"发错格式的客户端"变成
// "看起来能连上的客户端"，问题会拖到后面更难查的地方才炸。
func HelloAppVersion(hello map[string]any) string {
	s, _ := hello["app_version"].(string)
	return s
}
