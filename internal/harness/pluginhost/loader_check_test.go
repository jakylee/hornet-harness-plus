package pluginhost

import (
	"context"
	"strings"
	"testing"
)

// 清单外的工厂必须在装载前被整体对账拦下（底座 pluginloader 的 available 探测），
// 而不是"轮到它才报"或者干脆被静默忽略。
func TestLoaderRejectsUndeclaredFactory(t *testing.T) {
	h, reg := build(t, []Entry{{ID: "a", Version: "1.0.0", Order: 10}}, t.TempDir()+"/l.ndjson")
	if err := reg("a", &p{id: "a"}); err != nil {
		t.Fatal(err)
	}
	if err := reg("ghost", &p{id: "ghost"}); err != nil {
		t.Fatal(err)
	}
	err := h.LoadAll(context.Background())
	if err == nil {
		t.Fatal("清单外工厂应让装载整体失败")
	}
	if !strings.Contains(err.Error(), CodeRuntimeAdd) {
		t.Fatalf("错误码应为 %s，实得 %v", CodeRuntimeAdd, err)
	}
	if got := h.Loaded(); len(got) != 0 {
		t.Fatalf("整体对账失败时不应装载任何插件，实得 %v", got)
	}
}
