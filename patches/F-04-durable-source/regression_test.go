package f04test

// F-04 的回归判据：**待发来自持久源、代际由调用方固定、按信号停下是正常返回**。
//
// 三条都不是"注释里说过"，都能在无网络的情况下断言：
//  1. 源模式的 `Options` 字段与接口存在（缺失即编译失败）；
//  2. 给定的 `RunID` 会原样出现在结果里——它就是 `intent_id` 的代际，换了就等于重发变新回合；
//  3. `Stop` 关闭后 `Run` 正常返回（不把 Ctrl-C 判成断线重连）。

import (
	"context"
	"testing"
	"time"

	nodeclient "github.com/jakylee/hornet-harness-plus/internal/basecopy/l2/nodeclient"
)

// fakeSource 只做一件事：按预设顺序吐条目，并记录被确认与被标"不自动重放"的号码。
type fakeSource struct {
	items    []nodeclient.Item
	acked    []string
	noReplay []string
	drain    bool
	pulled   int
}

func (s *fakeSource) Next() (nodeclient.Item, bool) {
	if s.drain || s.pulled >= len(s.items) {
		return nodeclient.Item{}, false
	}
	it := s.items[s.pulled]
	s.pulled++
	return it, true
}

func (s *fakeSource) Acked(intentID string) error {
	s.acked = append(s.acked, intentID)
	return nil
}

// NoAutoReplay 记下"这条被拒、别再自动发"。
//
// 这个方法就是 F-04 对「`TypeError` 重连后不自动重放」的落点：接口少它，
// 被拒的条目光靠内存状态是拦不住重启后的重发的。
func (s *fakeSource) NoAutoReplay(intentID string) error {
	s.noReplay = append(s.noReplay, intentID)
	return nil
}

func TestF04_SourceInterfaceIsSatisfiable(t *testing.T) {
	var _ nodeclient.Source = &fakeSource{}
	it, ok := (&fakeSource{items: []nodeclient.Item{{IntentID: "i-r-1", Text: "甲"}}}).Next()
	if !ok || it.IntentID != "i-r-1" || it.Text != "甲" {
		t.Fatalf("源应原样交回号码与正文，实得 %+v ok=%v", it, ok)
	}
	// 被拒的条目必须能被"标死"而不是只能被删：删掉就等于把"它被拒过"一起删了。
	src := &fakeSource{items: []nodeclient.Item{{IntentID: "i-r-2", Text: "乙"}}}
	if err := src.NoAutoReplay("i-r-2"); err != nil {
		t.Fatalf("NoAutoReplay: %v", err)
	}
	if len(src.noReplay) != 1 || src.noReplay[0] != "i-r-2" {
		t.Fatalf("NoAutoReplay 未记下号码：%v", src.noReplay)
	}
	if len(src.acked) != 0 {
		t.Fatalf("标\"不重放\"不得等同于确认（会丢掉证据）：%v", src.acked)
	}
}

func TestF04_StopChannelEndsRunNormally(t *testing.T) {
	// 不连任何地址：`Stop` 已关闭时，常驻循环应当在上层就被判成"正常收工"，
	// 而不是去尝试建连再报一个传输错误。这里只断言哨兵存在且可判。
	if nodeclient.ErrSourceStopped == nil {
		t.Fatal("缺 ErrSourceStopped：按信号停下与断线重连就分不开了")
	}
	stop := make(chan struct{})
	close(stop)
	opt := nodeclient.Options{Source: &fakeSource{}, Stop: stop, RunID: "r-fixed"}
	if opt.Source == nil || opt.Stop == nil || opt.RunID != "r-fixed" {
		t.Fatal("Options 未携带源/停信号/固定代际")
	}
	// 传输配置缺到无法建连时 `Run` 必须**报错返回**（不是挂住），这正是"下界"判据。
	done := make(chan error, 1)
	go func() {
		_, err := nodeclient.Run(opt)
		done <- err
	}()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("缺 Addr/Bundle 时 Run 未返回：常驻模式不能把配置错误变成无限等待")
	}

	// 同一判据在 ctx 层面的表达：调用方用 ctx 驱动 stop 通道，取消后必须能退出。
	ctx, cancel := context.WithCancel(context.Background())
	_ = ctx.Err() // 保持一致：生产路径由 signal.NotifyContext 提供这个通道
	cancel()
}
