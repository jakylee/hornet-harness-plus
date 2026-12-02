package clientrt

import (
	"errors"
	"testing"
)

// TestRunIDFailsClosedWithoutEntropy 覆盖 P1-10：熵源不可用时必须失败，不能退化成时间戳。
func TestRunIDFailsClosedWithoutEntropy(t *testing.T) {
	orig := runRand
	runRand = func([]byte) (int, error) { return 0, errors.New("no entropy") }
	t.Cleanup(func() { runRand = orig })

	if id, err := newRunID(); err == nil {
		t.Fatalf("熵源失败应返回错误，实得 %q", id)
	}
	runRand = orig
	id, err := newRunID()
	if err != nil || len(id) != 2+12 {
		t.Fatalf("正常路径应给出 r-<12 hex>：%q %v", id, err)
	}
}
