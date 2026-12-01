// Package wiring 是「场景声明 → 运行时行为」的唯一翻译层（规划 §5.4、§14.2 阶段 3）。
//
// 存在的理由：允许面、拒绝面、审批挂载点、上下文外置阈值都在闭包的 `effective` 里，
// 而装配处过去各写一份常量（`VisibleCaps: []string{"echo"}` 就是第二定义的味道）。
// 这里把它们读成一份 Settings，全部 fail-closed：
//   - 读不到闭包 → Allow 为空 → 不派发任何 slot（与 basecopy 的 containsStr 口径一致）；
//   - `tools.deny` 非空而拒绝面尚未实现 → 直接报错，不静默忽略"用户写了但没生效"的配置；
//   - 声明的 `actuate.approval_mount` 必须对得上 approvalmounts 里真注册过的挂载点。
package wiring

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/jakylee/hornet-harness-plus/internal/basecopy/l1/approvalmounts"
)

// MinSpillBytes 是 `context.spill` 的内联上限：低于它的阈值配了也永远不会真外置。
const MinSpillBytes = 4096

// Settings 是闭包里与工具/上下文接线相关的生效值。
type Settings struct {
	// Allow 是 `settings.tools.allow`：允许被派发的 slot。
	Allow []string
	// Deny 是 `settings.tools.deny`：明确拒绝的 slot。当前只做校验（非空即拒启）。
	Deny []string
	// ApprovalMount 是 `capabilities.actuate.approval_mount`：受控动作的审批挂载点。
	ApprovalMount string
	// NodeDeclare 是 `capabilities.node_declare`（端侧声明的档位）。
	NodeDeclare string
	// FallbackChain 是 `capabilities.fallback_chain`：能力不可用时的降级顺序。
	FallbackChain []string
	// SpillMaxBytes 是 `settings.context.spill_max_bytes`：回合上下文外置阈值，0 表示不外置。
	SpillMaxBytes int
}

// Load 从闭包读接线设置。闭包读不到或结构不对时返回零值（等于「什么都不派发」）与错误，
// 由调用方决定是否拒启——装配层一律拒启，测试装配可以只记一条。
func Load(repo, closureID string) (Settings, error) {
	var s Settings
	if closureID == "" {
		return s, fmt.Errorf("闭包 id 为空")
	}
	raw, err := os.ReadFile(filepath.Join(repo, "dist", closureID, "closure.json"))
	if err != nil {
		return s, fmt.Errorf("读闭包失败: %w", err)
	}
	var cl struct {
		Effective struct {
			SettingsFlat map[string]any `json:"settings_flat"`
		} `json:"effective"`
	}
	if err := json.Unmarshal(raw, &cl); err != nil {
		return s, fmt.Errorf("解析闭包失败: %w", err)
	}
	flat := cl.Effective.SettingsFlat
	s.Allow = strList(flat["settings.tools.allow"])
	s.Deny = strList(flat["settings.tools.deny"])
	s.ApprovalMount = str(flat["capabilities.actuate.approval_mount"])
	s.NodeDeclare = str(flat["capabilities.node_declare"])
	s.FallbackChain = strList(flat["capabilities.fallback_chain"])
	s.SpillMaxBytes = num(flat["settings.context.spill_max_bytes"])
	return s, nil
}

// Check 校验声明本身是否自相矛盾或对不上实现。
func (s Settings) Check() error {
	if len(s.Deny) > 0 {
		return fmt.Errorf("场景声明了 tools.deny=%v，但拒绝面尚未实现；不予静默忽略", s.Deny)
	}
	if s.SpillMaxBytes > 0 && s.SpillMaxBytes < MinSpillBytes {
		return fmt.Errorf("上下文外置阈值 %d 小于插件内联上限 %d：这样配等于永远不外置", s.SpillMaxBytes, MinSpillBytes)
	}
	if s.ApprovalMount != "" {
		if _, ok := MountKind(s.ApprovalMount); !ok {
			return fmt.Errorf("审批挂载点 %q 不是已注册的挂载点，受控动作将无处受控", s.ApprovalMount)
		}
	}
	return nil
}

// VisibleCaps 是「本端真有的能力」∩「场景允许的能力」，再减去拒绝面。
//
// 两个方向都要卡：runtime 里有但场景没允许 → 不宣称（否则等于绕过场景）；
// 场景允许但本端没有 → 也不宣称（否则客户端会 pin 一个不存在的 slot）。
func (s Settings) VisibleCaps(runtime []string) []string {
	if len(s.Allow) == 0 {
		return nil
	}
	have := make(map[string]bool, len(runtime))
	for _, r := range runtime {
		have[r] = true
	}
	denied := make(map[string]bool, len(s.Deny))
	for _, d := range s.Deny {
		denied[d] = true
	}
	seen := map[string]bool{}
	out := make([]string, 0, len(s.Allow))
	for _, id := range s.Allow {
		if !have[id] || denied[id] || seen[id] {
			continue
		}
		seen[id] = true
		out = append(out, id)
	}
	sort.Strings(out)
	return out
}

// SpillRequired 判断一份上下文是否该外置。
func (s Settings) SpillRequired(n int) bool {
	return s.SpillMaxBytes > 0 && n > s.SpillMaxBytes
}

// MountKind 把挂载点字符串反解成 approvalmounts 的 Kind。
func MountKind(mount string) (approvalmounts.Kind, bool) {
	for _, k := range approvalmounts.Kinds() {
		if m, ok := approvalmounts.Mount(k); ok && m == mount {
			return k, true
		}
	}
	return "", false
}

func str(v any) string {
	s, _ := v.(string)
	return strings.TrimSpace(s)
}

func num(v any) int {
	switch n := v.(type) {
	case float64:
		return int(n)
	case int:
		return n
	}
	return 0
}

func strList(v any) []string {
	vals, ok := v.([]any)
	if !ok {
		return nil
	}
	out := make([]string, 0, len(vals))
	for _, x := range vals {
		if s, ok := x.(string); ok && strings.TrimSpace(s) != "" {
			out = append(out, s)
		}
	}
	return out
}
