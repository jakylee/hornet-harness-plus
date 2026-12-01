package clientrt

import (
	"testing"
	"time"
)

func TestBackoffIsBoundedAndJittered(t *testing.T) {
	b := &Backoff{Base: 100 * time.Millisecond, Max: 400 * time.Millisecond}
	var max time.Duration
	for i := 0; i < 20; i++ {
		d := b.Next()
		if d > 400*time.Millisecond {
			t.Fatalf("第 %d 次退避超上限：%v", i, d)
		}
		if d < 50*time.Millisecond {
			t.Fatalf("第 %d 次退避低于半下限：%v", i, d)
		}
		if d > max {
			max = d
		}
	}
	if max < 200*time.Millisecond {
		t.Fatalf("退避没有随失败次数增长到上限附近：最大 %v", max)
	}
	if b.Attempt != 20 {
		t.Fatalf("Attempt 应推进到 20，实得 %d", b.Attempt)
	}
}

func TestBackoffResetRestartsFromBase(t *testing.T) {
	b := &Backoff{Base: 100 * time.Millisecond, Max: 400 * time.Millisecond}
	for i := 0; i < 5; i++ {
		b.Next()
	}
	b.Reset()
	if d := b.Next(); d > 100*time.Millisecond {
		t.Fatalf("Reset 后首个等待应回到 base 量级，实得 %v", d)
	}
}

func TestBackoffDefaultsWhenUnset(t *testing.T) {
	b := &Backoff{}
	d := b.Next()
	if d <= 0 || d > 30*time.Second {
		t.Fatalf("零值退避应落到 500ms/30s 缺省，实得 %v", d)
	}
}
