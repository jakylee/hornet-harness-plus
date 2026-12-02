// Package pluginlifecycle 实现 P6.1 的 L3 插件生命周期与后进先出回滚。
//
// 口径来源：《权威方案》§15.2（apply 纯注册无 IO → start 可选 → stop 可选；
// 副作用一律经 ctx.effect(fn)；卸载后进先出回滚）、P6.1 出口条件①"卸载严格回到装载前状态"。
//
// 职责边界：本包只管生命周期状态机（注册项 / 副作用栈 / 回滚顺序），
// 不判签名（pluginsignature）、不判装载顺序与 binding（pluginloader）、
// 不判缺失失败域（failuredomain）。
//
// 与 hbs/8 的关系：纯构建期/装载期状态机，不产生字节契约字段，不动冻结字节。
package pluginlifecycle

// source: hornet-base internal/l1/pluginlifecycle（逐字复制，仅 import 前缀按规范改写）

import (
	"crypto/sha256"
	"encoding/hex"
	"sort"
	"strings"
)

const (
	CodeOK           = "OK"
	CodeStateLeak    = "LIFECYCLE_STATE_LEAK"    // 卸载后未回到装载前状态
	CodeOrderInvalid = "LIFECYCLE_ORDER_INVALID" // 回滚顺序不是严格 LIFO
	CodeEffectRawIO  = "LIFECYCLE_EFFECT_RAW_IO" // 副作用绕过 ctx.effect（声明层拒）
)

const stateTag = "hbs/8|plugin|lifecycle|state|"

// Effect 是一次经 ctx.effect 登记的副作用（On 为执行，Undo 为回滚）。
type Effect struct {
	ID   string `json:"id"`
	On   string `json:"on"`
	Undo string `json:"undo"`
}

// Plugin 是单个插件的生命周期声明。
type Plugin struct {
	ID      string   `json:"id"`
	Apply   []string `json:"apply"`    // apply(ctx) 纯注册键（无 IO）
	Start   []Effect `json:"start"`    // start(ctx) 登记的副作用（可选）
	HasStop bool     `json:"has_stop"` // stop(ctx) 是否实现（可选钩子）
	RawIO   bool     `json:"raw_io"`   // 声明层探测：是否有绕过 ctx.effect 的裸 IO
}

// Result 是一次装载→卸载演练的结论。
type Result struct {
	Code       string   `json:"code"`
	Restored   bool     `json:"restored"`   // 卸载后是否严格回到装载前
	Operations []string `json:"operations"` // 操作日志（确定性，供向量逐字比对）
	StateHash  string   `json:"state_hash"` // 最终状态摘要
}

// state 是运行状态：注册项集合 + 副作用栈（按登记顺序）。
type state struct {
	registered []string
	effects    []Effect
}

// snapshot 返回状态摘要：注册项排序后与副作用栈顺序一起进确定性摘要。
func snapshot(s *state) string {
	regs := append([]string{}, s.registered...)
	sort.Strings(regs)
	var b strings.Builder
	b.WriteString(strings.Join(regs, ","))
	b.WriteString("|")
	for _, e := range s.effects {
		b.WriteString(e.ID)
		b.WriteString(",")
	}
	sum := sha256.Sum256([]byte(stateTag + b.String()))
	return "sha256:" + hex.EncodeToString(sum[:])
}

// emptyHash 是装载前（空状态）的摘要。
func emptyHash() string { return snapshot(&state{}) }

// Run 演练一次装载→卸载：按序 apply/start，再严格逆序 stop/undo/unapply。
//
// 副作用必须全部经 ctx.effect 登记（RawIO=true 即拒，声明层 fail-closed）。
// 回滚顺序固定为装载的严格逆序；任何未按逆序的探测都在向量层用 reversed 标志表达，
// 本函数只按规范顺序执行，并报告是否严格回到装载前。
func Run(plugins []Plugin) Result {
	st := &state{}
	ops := []string{}

	// 先看声明层：裸 IO 一票否决（副作用必须经 ctx.effect）。
	for _, p := range plugins {
		if p.RawIO {
			return Result{Code: CodeEffectRawIO, Restored: false, Operations: ops, StateHash: snapshot(st)}
		}
	}

	// 装载：apply（纯注册）→ start（副作用入栈）。
	for _, p := range plugins {
		for _, key := range p.Apply {
			st.registered = append(st.registered, key)
			ops = append(ops, "apply:"+p.ID+":"+key)
		}
		for _, e := range p.Start {
			st.effects = append(st.effects, e)
			ops = append(ops, "effect:"+p.ID+":"+e.ID+":"+e.On)
		}
	}

	// 卸载：严格 LIFO —— 逆序对每个插件 stop → undo 其副作用（逆序）→ unapply。
	for i := len(plugins) - 1; i >= 0; i-- {
		p := plugins[i]
		if p.HasStop {
			ops = append(ops, "stop:"+p.ID)
		}
		for j := len(p.Start) - 1; j >= 0; j-- {
			ops = append(ops, "undo:"+p.ID+":"+p.Start[j].ID+":"+p.Start[j].Undo)
		}
		st.effects = st.effects[:len(st.effects)-len(p.Start)]
		for j := len(p.Apply) - 1; j >= 0; j-- {
			st.registered = st.registered[:len(st.registered)-1]
			ops = append(ops, "unapply:"+p.ID+":"+p.Apply[j])
		}
	}

	restored := len(st.registered) == 0 && len(st.effects) == 0 && snapshot(st) == emptyHash()
	code := CodeOK
	if !restored {
		code = CodeStateLeak
	}
	return Result{Code: code, Restored: restored, Operations: ops, StateHash: snapshot(st)}
}

// VerifyOrder 核对一段回滚操作日志是否严格 LIFO：undo/unapply 的顺序
// 必须与装载期 effect/apply 的登记顺序严格相反（按 plugin:key 身份键比对，
// 不带 On/Undo 字段——两者本就不同）。供门禁交叉核对。
func VerifyOrder(ops []string) bool {
	var push, pop []string
	for _, op := range ops {
		parts := strings.SplitN(op, ":", 4)
		if len(parts) >= 1 && parts[0] == "stop" {
			// 可选钩子标记（2 段），不参与注册/副作用栈的 LIFO 配对。
			continue
		}
		if len(parts) < 3 {
			return false
		}
		var key string
		switch parts[0] {
		case "effect", "undo":
			// effect/undo 是 4 段（末段是 on/undo 动作，不进身份键）。
			key = "effect:" + parts[1] + ":" + parts[2]
		case "apply", "unapply":
			key = "apply:" + parts[1] + ":" + parts[2]
		default:
			return false
		}
		switch parts[0] {
		case "effect", "apply":
			push = append(push, key)
		case "undo", "unapply":
			pop = append(pop, key)
		}
	}
	if len(push) != len(pop) {
		return false
	}
	for i := range push {
		if push[len(push)-1-i] != pop[i] {
			return false
		}
	}
	return true
}
