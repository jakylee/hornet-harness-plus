package app

import (
	"os"
	"path/filepath"
	"testing"
)

func writeClosure(t *testing.T, repo, id, body string) {
	t.Helper()
	dir := filepath.Join(repo, "dist", id)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "closure.json"), []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestMemoryDeclared(t *testing.T) {
	cases := []struct {
		name string
		body string
		want bool
	}{
		{"声明为真", `{"effective":{"settings_flat":{"settings.memory.default_recall":true}}}`, true},
		{"字符串真", `{"effective":{"settings_flat":{"settings.memory.default_recall":"true"}}}`, true},
		{"声明为假", `{"effective":{"settings_flat":{"settings.memory.default_recall":false}}}`, false},
		{"未声明", `{"effective":{"settings_flat":{}}}`, false},
		{"类型不对", `{"effective":{"settings_flat":{"settings.memory.default_recall":1}}}`, false},
		{"坏 JSON", `{`, false},
	}
	for _, c := range cases {
		repo := t.TempDir()
		writeClosure(t, repo, "cl-x", c.body)
		if got := memoryDeclared(repo, "cl-x"); got != c.want {
			t.Fatalf("%s：memoryDeclared=%v，应为 %v", c.name, got, c.want)
		}
	}
	// 闭包不存在：默认不召回（fail-closed，不是"没配置就开"）。
	if memoryDeclared(t.TempDir(), "cl-missing") {
		t.Fatalf("缺闭包时必须按未声明处理")
	}
}
