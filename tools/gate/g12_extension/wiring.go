package main

import (
	"context"
	"os"
	"path/filepath"
	"strings"

	"github.com/jakylee/hornet-harness-plus/internal/harness/pluginbuiltin"
	"github.com/jakylee/hornet-harness-plus/internal/harness/wiring"
)

// checkWiring 断言「场景声明 → 运行时行为」这条接线真的接通了。
//
// 判据分两层：声明层（读闭包、拒自相矛盾）与行为层（可见面两个方向都卡、超长上下文
// 真落盘且只回填摘要）。只测声明层就会退化成"配置解析器测试"，只测行为层则漏掉拒启。
func checkWiring(repo string) {
	t := &testingT{name: "G-12 接线"}

	s, err := wiring.Load(repo, "cl-82d6baa780985283")
	if err != nil {
		t.fail("读闭包失败：" + err.Error())
		return
	}
	if len(s.Allow) == 0 || s.Allow[0] != "echo.route" {
		t.fail("允许面没有从闭包读出来：" + strings.Join(s.Allow, ","))
	}
	if err := s.Check(); err != nil {
		t.fail("真实闭包被接线校验拒了：" + err.Error())
	}

	// 可见面：运行时多的不宣称、场景允许但本端没有的也不宣称。
	got := s.VisibleCaps([]string{"echo.route", "act", "spill"})
	if len(got) != 1 || got[0] != "echo.route" {
		t.fail("可见面应为运行时长允许面，实得 " + strings.Join(got, ","))
	}
	if v := (wiring.Settings{}).VisibleCaps([]string{"echo.route"}); v != nil {
		t.fail("空允许面仍宣称了能力")
	}

	// 拒启：deny 面未实现、挂载点不存在、外置阈值低于内联上限。
	for name, bad := range map[string]wiring.Settings{
		"deny 非空": {Allow: []string{"echo.route"}, Deny: []string{"echo.route"}},
		"挂载点不存在":  {Allow: []string{"echo.route"}, ApprovalMount: "actuate/nope"},
		"阈值过小":    {Allow: []string{"echo.route"}, SpillMaxBytes: 1024},
	} {
		if err := bad.Check(); err == nil {
			t.fail(name + " 未被拒")
		}
	}
	if err := (wiring.Settings{ApprovalMount: "actuate/pre-execute"}).Check(); err != nil {
		t.fail("闭包声明的挂载点被判成未注册：" + err.Error())
	}

	// 行为层：真插件 + 真目录，超阈值必须落盘、回填只有 ref/摘要。
	dir := filepath.Join(os.TempDir(), "harness-g12-wiring")
	_ = os.RemoveAll(dir)
	spill := pluginbuiltin.NewContextSpill(dir)
	if err := spill.Load(context.Background()); err != nil {
		t.fail("溢写插件装载失败：" + err.Error())
		return
	}
	defer func() { _ = os.RemoveAll(dir) }()

	p := wiring.WrapProvider(echoProvider{}, 4096, func(kind string, body []byte) (string, string, int, error) {
		ref, err := spill.Put(kind, body)
		if err != nil {
			return "", "", 0, err
		}
		return ref.ID, ref.Digest, ref.Bytes, nil
	})
	body := strings.Repeat("上下文", 3000) + "TAILMARK" // 9000+ 字节，超阈值
	out, err := p.Provide(body)
	if err != nil {
		t.fail("外置后提供方调用失败：" + err.Error())
		return
	}
	// 预览允许包含开头 512 字节，但绝不允许包含正文尾部，也不能把整段带过去。
	if strings.Contains(out, "TAILMARK") || len(out) > 2000 {
		t.fail("超长上下文仍整段进了提供方")
	}
	if !strings.Contains(out, "digest=") || !strings.Contains(out, "ref=") {
		t.fail("回填缺少 ref/digest：" + out)
	}
	files, _ := filepath.Glob(filepath.Join(dir, "spill", "*.bin"))
	if len(files) != 1 {
		t.fail("溢写目录里没有那份上下文")
	}
	if short, err := p.Provide("短上下文"); err != nil || !strings.Contains(short, "echo:") {
		t.fail("短上下文应直通提供方")
	}
}

// echoProvider 是接线判据用的最小提供方：只证明"到没到提供方"。
type echoProvider struct{}

func (echoProvider) ID() string { return "echo" }

func (echoProvider) Provide(text string) (string, error) { return "echo:" + text, nil }
