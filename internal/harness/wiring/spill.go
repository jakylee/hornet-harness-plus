package wiring

import (
	"context"
	"fmt"
	"strings"

	"github.com/jakylee/hornet-harness-plus/internal/basecopy/l1/turn"
)

// Provider 与 basecopy 的 turn.Provider 方法集逐字相同——这里故意只声明结构接口，
// 免得装配层为了包一个装饰器去 import 回合实现所在的层。
type Provider interface {
	ID() string
	Provide(text string) (string, error)
}

// SpillFunc 把一份上下文外置，返回 (id, digest, bytes)。由装配层接到 `context.spill` 插件上。
type SpillFunc func(kind string, body []byte) (id, digest string, bytes int, err error)

// SpillProvider 是 `context.spill` 的消费者：超过阈值的上下文外置成文件，
// 提供方只看到 ref / 摘要 / 预览。
//
// 为什么装饰器放在这里而不是插件里：插件不该知道回合怎么组装，回合也不该知道文件怎么落盘。
// 阈值来自闭包（`settings.context.spill_max_bytes`），默认 0 即整条路径与未接时逐字相同。
type SpillProvider struct {
	Inner    Provider
	MaxBytes int
	Spill    SpillFunc
	// Preview 是回填给提供方的预览字数上限。
	Preview int
}

func (p *SpillProvider) ID() string {
	if p == nil || p.Inner == nil {
		return "spill<nil>"
	}
	if p.MaxBytes <= 0 || p.Spill == nil {
		return p.Inner.ID()
	}
	return p.Inner.ID() + "+spill"
}

func (p *SpillProvider) Provide(text string) (string, error) {
	if p == nil || p.Inner == nil {
		return "", fmt.Errorf("提供方未装配")
	}
	if p.MaxBytes <= 0 || p.Spill == nil || len(text) <= p.MaxBytes {
		return p.Inner.Provide(text)
	}
	id, digest, n, err := p.Spill("turn-input", []byte(text))
	if err != nil {
		// 外置失败即失败：不能悄悄把超长上下文整段塞给提供方，那等于把配额与内存一起放开。
		return "", fmt.Errorf("上下文外置失败: %w", err)
	}
	preview := p.Preview
	if preview <= 0 {
		preview = 512
	}
	head := text
	if len(head) > preview {
		head = head[:preview]
	}
	return fmt.Sprintf("上下文已外置 ref=%s digest=%s bytes=%d 预览=%s",
		id, digest, n, strings.ToValidUTF8(head, "")), nil
}

// WrapProvider 在阈值 >0 时才装饰，否则原样返回——未配置的场景与本轮改动前逐字相同。
func WrapProvider(inner Provider, maxBytes int, spill SpillFunc) Provider {
	if maxBytes <= 0 || spill == nil {
		return inner
	}
	return &SpillProvider{Inner: inner, MaxBytes: maxBytes, Spill: spill}
}

// ProvideTurnCtx 转发带取消信号的调用。
//
// 为什么必须显式转发：`turn.Runner` 是按 `CtxContextual` 类型断言挑路径的，装饰器
// 不实现它，治理提供方就会**退化到只认 `Provide`**——而 `Governed.Provide` 一律拒绝，
// 于是一次规划外的回退把整条治理链绕过。回填的 `Provider` 也用内层标识，
// 否则计量归因会记到一个不存在于 `cost/meter` 口径里的提供方上。
func (p *SpillProvider) ProvideTurnCtx(ctx context.Context, meta turn.Meta, text string) (turn.Reply, error) {
	if p == nil || p.Inner == nil {
		return turn.Reply{}, fmt.Errorf("提供方未装配")
	}
	inner, ok := p.Inner.(interface {
		ProvideTurnCtx(context.Context, turn.Meta, string) (turn.Reply, error)
	})
	if !ok {
		txt, err := p.Provide(text)
		if err != nil {
			return turn.Reply{}, err
		}
		return turn.Reply{Text: txt, Provider: p.Inner.ID()}, nil
	}
	if p.MaxBytes <= 0 || p.Spill == nil || len(text) <= p.MaxBytes {
		return inner.ProvideTurnCtx(ctx, meta, text)
	}
	out, err := p.Provide(text)
	if err != nil {
		return turn.Reply{}, err
	}
	return turn.Reply{Text: out, Provider: p.Inner.ID()}, nil
}
