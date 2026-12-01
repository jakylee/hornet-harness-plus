// Package costmeter 实现 `cost/meter` 计量事件的契约层（《权威方案》§11.2、§5.8、§11.4）。
//
// 职责边界：
//   - 事件形状**单点定义**在 `internal/l1/budgetpre`（P7.2 预置时已钉字段与枚举），
//     本包以类型别名引用、不复制字段表——同一契约不得出现第二份字段定义；
//   - 本包只加**归因完整率**这一层运行时计量（§11.4 指标：`turn_id/user_id/source/unit`
//     四字段齐备率 100%），把"归因完整"从事后统计变成写入前的结构约束；
//   - 不落盘、不累加金额、不做三级裁决：落盘归 `internal/l1/meterwriter`，累计账本与
//     `budget/pre-call` 裁决接线归 P8.2（`decisions.md#D-073`）。
//
// 本包不绑定货币、不预置数值、不做定价（C17 边界）；`digest` 由调用方给出（事件摘要进
// 审计链），本包不定义新的摘要算法——那属字节契约（L2），不在此处发明。
package costmeter

import (
	"strings"

	"github.com/jakylee/hornet-harness-plus/internal/basecopy/l1/budgetpre"
)

// Event 是 §11.2 的计量事件；形状取 `budgetpre.Meter`，不在本包重写字段。
type Event = budgetpre.Meter

// Validate 校验一条计量事件（形状、枚举、`shadow_cost` 归属都在预算侧单点判定）。
func Validate(e Event) error { return budgetpre.ValidateMeter(e) }

// Attribution 是计量的归因四元组：§11.4 指标"计量归因完整率"即这四个字段的齐备率。
//
// 只取四字段而非整条事件：`executor`/`duration_ms`/`shadow_cost` 是可选或执行侧标注，
// 缺它们不影响"这笔账归谁、记什么单位"，按四项算完整率才与指标口径一致。
type Attribution struct {
	TurnID string
	UserID string
	Source string
	Unit   string
}

// Of 从事件里取归因四元组。
func Of(e Event) Attribution {
	return Attribution{TurnID: e.TurnID, UserID: e.UserID, Source: e.Source, Unit: e.Unit}
}

// Complete 判定归因四字段是否齐备。
//
// `Source`/`Unit` 的取值域由 `budgetpre` 的枚举判定（未知值不是"不完整"，是"非法"），
// 此处只判存在性，避免把两件事混成一个布尔。
func (a Attribution) Complete() bool {
	return strings.TrimSpace(a.TurnID) != "" && strings.TrimSpace(a.UserID) != "" &&
		strings.TrimSpace(a.Source) != "" && strings.TrimSpace(a.Unit) != ""
}

// Tally 是归因完整率的计数器。
//
// 它**不是**累计账本：只记条数与齐备条数，不记金额、不做累加、不参与裁决——
// 账本属 P8.2（§11.3 三级裁决需要 `used`）。分开的理由是完整率可以在 P8.1 单独验收，
// 不必等账本落地。
type Tally struct {
	total    int
	complete int
}

// Observe 记一条事件的归因完整性。
func (t *Tally) Observe(e Event) {
	t.total++
	if Of(e).Complete() {
		t.complete++
	}
}

// Report 返回（总条数、齐备条数、齐备率）。总数为 0 时齐备率按 0 计，
// 调用方不得把"没有事件"解释成"100% 齐备"。
func (t *Tally) Report() (total, complete int, rate float64) {
	if t.total == 0 {
		return 0, 0, 0
	}
	return t.total, t.complete, float64(t.complete) / float64(t.total)
}
