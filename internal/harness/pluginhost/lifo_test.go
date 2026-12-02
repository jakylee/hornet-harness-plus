package pluginhost

import (
	"context"
	"strings"
	"testing"
)

type recorder struct {
	id  string
	log *[]string
}

func (r *recorder) ID() string                   { return r.id }
func (r *recorder) Load(context.Context) error   { return nil }
func (r *recorder) Unload(context.Context) error { *r.log = append(*r.log, r.id); return nil }

// TestRollbackIsReverseLoadOrder 覆盖 P1-2：回滚按装载顺序逆序，不是按 id 字典序。
// 这里故意让两者相反：id "a" 的 order=20（后装）、id "z" 的 order=10（先装）。
func TestRollbackIsReverseLoadOrder(t *testing.T) {
	h, _ := build(t, []Entry{
		{ID: "z", Version: "1", Order: 10},
		{ID: "a", Version: "1", Order: 20},
	}, "")
	var log []string
	for _, id := range []string{"z", "a"} {
		name := id
		if err := h.Register(name, func() Plugin { return &recorder{id: name, log: &log} }); err != nil {
			t.Fatal(err)
		}
	}
	if err := h.LoadAll(context.Background()); err != nil {
		t.Fatalf("装载失败: %v", err)
	}
	if got := strings.Join(h.Order(), ","); got != "z,a" {
		t.Fatalf("装载顺序应按 order，实得 %s", got)
	}
	if err := h.rollback(context.Background()); err != nil {
		t.Fatalf("回滚失败: %v", err)
	}
	if got := strings.Join(log, ","); got != "a,z" {
		t.Fatalf("回滚应逆装载序（a 先卸），实得 %s", got)
	}
}
