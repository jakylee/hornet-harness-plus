package wiring

import (
	"os"
	"path/filepath"
	"testing"
)

func TestLoadRealClosure(t *testing.T) {
	repo, err := filepath.Abs("../..") // internal/harness/wiring → 仓库根
	if err != nil {
		t.Fatal(err)
	}
	repo = filepath.Dir(repo)
	s, err := Load(repo, "cl-82d6baa780985283")
	if err != nil {
		t.Fatalf("读闭包: %v", err)
	}
	if len(s.Allow) == 0 || s.Allow[0] != "echo.route" {
		t.Fatalf("allow 应来自闭包，实得 %v", s.Allow)
	}
	if len(s.Deny) != 0 {
		t.Fatalf("deny 应为空，实得 %v", s.Deny)
	}
	if err := s.Check(); err != nil {
		t.Fatalf("真实闭包应通过校验: %v", err)
	}
	if got := s.VisibleCaps([]string{"echo.route", "echo"}); len(got) != 1 || got[0] != "echo.route" {
		t.Fatalf("可见面应是运行时 ∩ 允许面，实得 %v", got)
	}
}

func TestFailClosed(t *testing.T) {
	if _, err := Load("E:/nowhere", "cl-x"); err == nil {
		t.Fatal("读不到闭包必须报错")
	}
	var zero Settings
	if got := zero.VisibleCaps([]string{"echo"}); got != nil {
		t.Fatalf("空 Allow 不应宣称任何能力，实得 %v", got)
	}
	bad := Settings{Allow: []string{"echo.route"}, Deny: []string{"echo.route"}}
	if err := bad.Check(); err == nil {
		t.Fatal("deny 非空必须拒")
	}
	bad2 := Settings{Allow: []string{"echo.route"}, ApprovalMount: "actuate/nonexistent"}
	if err := bad2.Check(); err == nil {
		t.Fatal("未注册的审批挂载点必须拒")
	}
	bad3 := Settings{Allow: []string{"echo.route"}, SpillMaxBytes: 1024}
	if err := bad3.Check(); err == nil {
		t.Fatal("外置阈值小于内联上限必须拒")
	}
	good := Settings{Allow: []string{"echo.route"}, ApprovalMount: "actuate/pre-execute", SpillMaxBytes: 8192}
	if err := good.Check(); err != nil {
		t.Fatalf("合法挂载点应通过: %v", err)
	}
}

type echoProv struct{}

func (echoProv) ID() string                          { return "echo" }
func (echoProv) Provide(text string) (string, error) { return "echo:" + text, nil }

func TestSpillProvider(t *testing.T) {
	if got := WrapProvider(echoProv{}, 0, nil).ID(); got != "echo" {
		t.Fatalf("阈值 0 应原样返回，实得 %s", got)
	}
	var stored []byte
	spill := func(kind string, body []byte) (string, string, int, error) {
		stored = append([]byte(nil), body...)
		return "spill-1", "digest-1", len(body), nil
	}
	p := WrapProvider(echoProv{}, 8, spill)
	if p.ID() != "echo+spill" {
		t.Fatalf("接通后 id 应带后缀，实得 %s", p.ID())
	}
	out, err := p.Provide("short")
	if err != nil || out != "echo:short" {
		t.Fatalf("短上下文应直通，实得 %q %v", out, err)
	}
	out, err = p.Provide("这段明显超过八个字节")
	if err != nil {
		t.Fatalf("外置应成功: %v", err)
	}
	if len(stored) == 0 {
		t.Fatal("超阈值必须真外置")
	}
	for _, want := range []string{"ref=spill-1", "digest=digest-1"} {
		if !contains(out, want) {
			t.Fatalf("回填缺少 %q：%s", want, out)
		}
	}
	failing := WrapProvider(echoProv{}, 2, func(string, []byte) (string, string, int, error) {
		return "", "", 0, os.ErrPermission
	})
	if _, err := failing.Provide("超过两个字节"); err == nil {
		t.Fatal("外置失败必须上抛，不能退回整段直送")
	}
}

func contains(s, sub string) bool {
	for i := 0; i+len(sub) <= len(s); i++ {
		if s[i:i+len(sub)] == sub {
			return true
		}
	}
	return false
}
