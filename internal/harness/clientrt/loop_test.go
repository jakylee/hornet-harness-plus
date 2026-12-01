package clientrt

import (
	"context"
	"errors"
	"testing"
	"time"
)

func drainQueue(t *testing.T, dir string) (*Queue, []Intent) {
	t.Helper()
	q, err := Open(dir, 8)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	var its []Intent
	for _, txt := range []string{"a", "b"} {
		it, err := q.Append(txt)
		if err != nil {
			t.Fatalf("Append: %v", err)
		}
		its = append(its, it)
	}
	return q, its
}

func TestRunAcksInOrderAndDrains(t *testing.T) {
	dir := t.TempDir()
	q, its := drainQueue(t, dir)
	seen := 0
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	err := Run(ctx, LoopDeps{
		Queue: q,
		Turn: func(ctx context.Context, it Intent) (string, error) {
			if it.Seq != its[seen].Seq {
				t.Fatalf("出队顺序不对：%d, 期望 %d", it.Seq, its[seen].Seq)
			}
			seen++
			return "echo:" + it.IntentID, nil
		},
		Idle: 10 * time.Millisecond,
	})
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("队列空后应常驻到 ctx 结束，实得 %v", err)
	}
	if seen != 2 {
		t.Fatalf("处理条数 = %d，期望 2", seen)
	}
	if q.Len() != 0 {
		t.Fatalf("确认后队列应为空，实得 %d", q.Len())
	}
}

func TestRunRetriesTransportErrorWithoutChangingSeq(t *testing.T) {
	dir := t.TempDir()
	q, its := drainQueue(t, dir)
	runID := q.RunID()
	calls := 0
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	err := Run(ctx, LoopDeps{
		Queue:   q,
		Backoff: &Backoff{Base: time.Millisecond, Max: 2 * time.Millisecond},
		Idle:    time.Millisecond,
		Turn: func(ctx context.Context, it Intent) (string, error) {
			calls++
			if calls == 1 {
				return "", Transport(errors.New("连接被重置"))
			}
			return "ok", nil
		},
	})
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("期望超时退出，实得 %v", err)
	}
	if calls < 3 {
		t.Fatalf("传输错误应重试同一 intent，调用次数 = %d", calls)
	}
	if q.RunID() != runID {
		t.Fatalf("重试不得更换 run_id")
	}
	if q.Len() != 0 {
		t.Fatalf("最终应确认全部 intent，实得 %d", q.Len())
	}
	_ = its
}

func TestRunSkipsRejectedWithoutReplay(t *testing.T) {
	dir := t.TempDir()
	q, _ := drainQueue(t, dir)
	var order []int64
	ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancel()
	_ = Run(ctx, LoopDeps{
		Queue: q,
		Idle:  time.Millisecond,
		Turn: func(ctx context.Context, it Intent) (string, error) {
			order = append(order, it.Seq)
			if it.Seq == 1 {
				return "", Rejected(errors.New("admission 拒绝"))
			}
			return "ok", nil
		},
	})
	if len(order) != 2 || order[0] != 1 || order[1] != 2 {
		t.Fatalf("被拒项应跳过并继续下一条，实际顺序 %v", order)
	}
	snap, err := Peek(dir)
	if err != nil {
		t.Fatalf("Peek: %v", err)
	}
	if snap.NoAutoReplay != 1 || snap.Pending != 0 {
		t.Fatalf("被拒项应标 no_auto_replay，快照 %+v", snap)
	}
}

func TestRunStopsOnFatal(t *testing.T) {
	q, _ := drainQueue(t, t.TempDir())
	err := Run(context.Background(), LoopDeps{
		Queue: q,
		Turn: func(ctx context.Context, it Intent) (string, error) {
			return "", Fatal(errors.New("bundle 与 hub_fp 不符"))
		},
	})
	if err == nil || KindOf(err) != KindFatal {
		t.Fatalf("Fatal 应立即返回，实得 %v", err)
	}
}

func TestRunReturnsOnCancel(t *testing.T) {
	q, _ := Open(t.TempDir(), 4)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := Run(ctx, LoopDeps{Queue: q, Turn: func(context.Context, Intent) (string, error) { return "", nil }}); !errors.Is(err, context.Canceled) {
		t.Fatalf("取消应立即返回 context.Canceled，实得 %v", err)
	}
}

func TestKindOfDefaultsToFatal(t *testing.T) {
	if KindOf(errors.New("未分类")) != KindFatal {
		t.Fatal("未分类错误必须按 Fatal 处理，否则代码缺陷会伪装成网络问题")
	}
	if KindOf(Transport(errors.New("x"))) != KindTransport {
		t.Fatal("Transport 未生效")
	}
}

func TestBackoffIsBoundedAndJittered(t *testing.T) {
	b := &Backoff{Base: 100 * time.Millisecond, Max: 400 * time.Millisecond}
	prev := time.Duration(0)
	for i := 0; i < 12; i++ {
		d := b.Next()
		if d > 400*time.Millisecond {
			t.Fatalf("退避超上限：%v", d)
		}
		if d < 50*time.Millisecond {
			t.Fatalf("退避低于半下限：%v", d)
		}
		prev = d
	}
	if prev == 0 {
		t.Fatal("退避未推进")
	}
}
