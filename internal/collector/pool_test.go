package collector

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// TestRun_AllJobsExecuted 验证所有任务都被执行，且并发上限生效。
func TestRun_AllJobsExecuted(t *testing.T) {
	const jobs = 50
	const workers = 4

	var (
		mu       sync.Mutex
		seen     = make(map[string]bool, jobs)
		cur      int32
		peak     int32
	)

	in := make([]Job[string], 0, jobs)
	for i := 0; i < jobs; i++ {
		// Go 1.22 起循环变量每次迭代都是新变量，闭包捕获是安全的。
		// 若你要维护 go.mod 里 go < 1.22 的老项目，这里必须补一行 `id := id`。
		id := fmt.Sprintf("job-%02d", i)
		in = append(in, Job[string]{
			ID: id,
			Fn: func(ctx context.Context) (string, error) {
				// 统计并发峰值：进入 +1、退出 -1，记录最大值。
				// 用 atomic 是因为多个 worker 同时读写 cur。
				n := atomic.AddInt32(&cur, 1)
				defer atomic.AddInt32(&cur, -1)
				for {
					old := atomic.LoadInt32(&peak)
					if n <= old || atomic.CompareAndSwapInt32(&peak, old, n) {
						break
					}
				}

				time.Sleep(time.Millisecond) // 制造一点执行时间，让并发可观测

				mu.Lock()
				seen[id] = true
				mu.Unlock()
				return "ok:" + id, nil
			},
		})
	}

	out := Run(context.Background(), workers, in)

	if len(out) != jobs {
		t.Fatalf("got %d outcomes, want %d", len(out), jobs)
	}
	if len(seen) != jobs {
		t.Errorf("only %d distinct jobs ran, want %d", len(seen), jobs)
	}
	if int(peak) > workers {
		t.Errorf("concurrency peak = %d, must not exceed workers=%d", peak, workers)
	}
}

// TestRun_PanicIsolated 验证单个任务 panic 不会拖垮整个池子。
//
// 这是"故障隔离"的回归测试。
// 没有 recover 的话，这个测试会直接让**整个测试进程崩溃**，
// 你会看到 "panic: boom [recovered]" 之外的 exit code 2 —— 非常直观。
func TestRun_PanicIsolated(t *testing.T) {
	in := []Job[int]{
		{ID: "ok-1", Fn: func(ctx context.Context) (int, error) { return 1, nil }},
		{ID: "boom", Fn: func(ctx context.Context) (int, error) { panic("boom") }},
		{ID: "ok-2", Fn: func(ctx context.Context) (int, error) { return 2, nil }},
	}

	out := Run(context.Background(), 3, in)
	if len(out) != 3 {
		t.Fatalf("got %d outcomes, want 3", len(out))
	}

	byID := map[string]Outcome[int]{}
	for _, o := range out {
		byID[o.ID] = o
	}

	if byID["ok-1"].Err != nil || byID["ok-2"].Err != nil {
		t.Errorf("healthy jobs should not fail: %v / %v", byID["ok-1"].Err, byID["ok-2"].Err)
	}
	if byID["boom"].Panic == nil {
		t.Error("panicking job should record Panic")
	}
	if byID["boom"].Err == nil || !strings.Contains(byID["boom"].Err.Error(), "boom") {
		t.Errorf("panic should be converted to error, got %v", byID["boom"].Err)
	}
}

// TestRun_ContextCancel 验证 ctx 取消后剩余任务不会被执行。
func TestRun_ContextCancel(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel() // 立即取消

	executed := int32(0)
	in := make([]Job[int], 0, 10)
	for i := 0; i < 10; i++ {
		in = append(in, Job[int]{
			ID: fmt.Sprint(i),
			Fn: func(ctx context.Context) (int, error) {
				atomic.AddInt32(&executed, 1)
				return 0, nil
			},
		})
	}

	out := Run(ctx, 2, in)
	if len(out) != 10 {
		t.Fatalf("got %d outcomes, want 10 (cancelled jobs still report)", len(out))
	}
	if got := atomic.LoadInt32(&executed); got != 0 {
		t.Errorf("executed = %d, want 0 after ctx cancel", got)
	}
	for _, o := range out {
		if !errors.Is(o.Err, context.Canceled) {
			t.Errorf("outcome %s err = %v, want context.Canceled", o.ID, o.Err)
		}
	}
}

// BenchmarkRun_Overhead 量化 worker pool 本身的调度开销。
//
// 运行：go test -bench=. -benchmem ./internal/collector/
// 关注两个指标：
//   ns/op   —— 每次操作的纳秒数（调度开销）
//   B/op    —— 每次操作分配的字节数（逃逸到堆上的对象）
// B/op 高说明有大量堆分配，通常意味着可以优化（比如预分配 slice）。
func BenchmarkRun_Overhead(b *testing.B) {
	in := make([]Job[int], 0, 100)
	for i := 0; i < 100; i++ {
		in = append(in, Job[int]{
			ID: fmt.Sprint(i),
			Fn: func(ctx context.Context) (int, error) { return 1, nil },
		})
	}

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_ = Run(context.Background(), 8, in)
	}
}
