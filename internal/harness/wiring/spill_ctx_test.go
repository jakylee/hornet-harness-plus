package wiring

import (
	"context"
	"strings"
	"testing"

	"github.com/jakylee/hornet-harness-plus/internal/basecopy/l1/turn"
)

// ctxProv 实现 turn.CtxContextual：装饰器必须把带取消信号的调用**转发**给它，
// 而不是退回 `Provide`（治理提供方的 `Provide` 一律拒绝，退回去等于绕过治理）。
type ctxProv struct{ lastCtx bool }

func (p *ctxProv) ID() string { return "llm.ctx" }

func (p *ctxProv) Provide(text string) (string, error) { return "plain:" + text, nil }

func (p *ctxProv) ProvideTurnCtx(ctx context.Context, meta turn.Meta, text string) (turn.Reply, error) {
	p.lastCtx = ctx != nil
	return turn.Reply{Text: "ctx:" + text, Provider: "llm.ctx", Model: "m-1"}, nil
}

func TestSpillProviderForwardsCtx(t *testing.T) {
	inner := &ctxProv{}
	// 阈值 0：原样透传，连 ID 都不该变。
	p := WrapProvider(inner, 0, nil)
	if p.ID() != "llm.ctx" {
		t.Fatalf("未接通时 ID 应等于内层，实得 %s", p.ID())
	}
	cc, ok := p.(interface {
		ProvideTurnCtx(context.Context, turn.Meta, string) (turn.Reply, error)
	})
	if !ok {
		t.Fatal("装饰器必须实现 ProvideTurnCtx，否则 turn.Runner 会退化到 Provide")
	}
	reply, err := cc.ProvideTurnCtx(context.Background(), turn.Meta{SceneRef: "scene"}, "hello")
	if err != nil {
		t.Fatalf("转发失败: %v", err)
	}
	if reply.Text != "ctx:hello" || !inner.lastCtx {
		t.Fatalf("应真转发到内层的带 ctx 版本：%+v", reply)
	}
}

func TestSpillProviderKeepsProviderIDOnSpill(t *testing.T) {
	inner := &ctxProv{}
	spill := func(kind string, body []byte) (string, string, int, error) {
		return "spill-9", "digest-9", len(body), nil
	}
	p := WrapProvider(inner, 8, spill)
	cc := p.(interface {
		ProvideTurnCtx(context.Context, turn.Meta, string) (turn.Reply, error)
	})
	reply, err := cc.ProvideTurnCtx(context.Background(), turn.Meta{}, "这段明显超过八个字节的上下文")
	if err != nil {
		t.Fatalf("外置失败: %v", err)
	}
	if !strings.Contains(reply.Text, "ref=spill-9") {
		t.Fatalf("应回填 ref：%s", reply.Text)
	}
	// 归因必须是内层提供方：计量按 provider 前缀对账，带 `+spill` 的 id 不在 `cost/meter` 口径里。
	if reply.Provider != "llm.ctx" {
		t.Fatalf("Provider 应保持内层标识，实得 %q", reply.Provider)
	}
}
