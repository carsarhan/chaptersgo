// 第 4 章配套实验：goroutine / channel / select / context
//
// 运行：go run ./chapters/ch04-concurrency
// 这些例子都是"能亲眼看到差别"的，务必自己改参数再跑一遍。
package main

import (
	"context"
	"fmt"
	"runtime"
	"time"
)

func main() {
	leakedByBlockedSend()
	leakedByTimeAfter()
	nilChannelDisablesCase()
	contextPropagation()
}

// ---------------------------------------------------------------------------
// 实验一：阻塞在发送上导致的 goroutine 泄漏
// ---------------------------------------------------------------------------
func leakedByBlockedSend() {
	fmt.Println("== 实验一：阻塞发送导致泄漏 ==")
	before := runtime.NumGoroutine()

	ch := make(chan int) // 无缓冲：发送必须等到有人接收
	for i := 0; i < 100; i++ {
		go func(i int) {
			ch <- i // 没人接收 → 这 100 个 goroutine 永远卡在这里
		}(i)
	}

	time.Sleep(200 * time.Millisecond)
	after := runtime.NumGoroutine()
	fmt.Printf("goroutine: %d -> %d（泄漏了 %d 个）\n", before, after, after-before)

	// 为什么这是"泄漏"而不是"暂时阻塞"？
	//   因为 goroutine 持有自己的栈（初始 2KB，按需增长）与被它引用的对象，
	//   而 Go 的 GC 无法回收"还活着"的 goroutine —— 它只是卡住了，不是死了。
	//   在长驻进程（比如我们的 kubeeye serve）里，
	//   每秒泄漏几个，几周后就是几万个，表现为内存缓慢增长 + 调度变慢。
	//
	// 排查手法（生产环境）：
	//   1. 暴露 /debug/pprof，访问 /debug/pprof/goroutine?debug=1 看栈分布
	//   2. go tool pprof http://host/debug/pprof/goroutine
	//   3. 如果大量栈停在 chansend / chan receive，就是 channel 泄漏
	//
	// 修复三件套：
	//   1. 发送用 select + ctx.Done()（见实验四）
	//   2. 用带缓冲 channel，容量 >= 可能堆积的数量
	//   3. 明确"谁负责关闭"—— **发送方关闭，接收方永远不关闭**
}

// ---------------------------------------------------------------------------
// 实验二：for-select 里用 time.After 的隐性泄漏
// ---------------------------------------------------------------------------
func leakedByTimeAfter() {
	fmt.Println("\n== 实验二：time.After 的隐性开销 ==")

	// ❌ 错误写法（注释掉，别在真实代码里这样写）：
	//   for {
	//       select {
	//       case v := <-ch:
	//           handle(v)
	//       case <-time.After(time.Second): // 每次循环都新建一个 Timer！
	//           timeout()
	//       }
	//   }
	//   time.After 返回的 Timer 在**到期前不会被 GC**，
	//   而是在定时器堆里存活。如果 ch 每秒来 10 万条消息，
	//   就会同时存在 10 万个 1 秒后到期的 Timer —— 内存与 CPU 双爆。

	// ✅ 正确写法：复用一个 Ticker
	done := make(chan struct{})
	go func() {
		ticker := time.NewTicker(50 * time.Millisecond)
		defer ticker.Stop() // 必须 Stop，否则 ticker 的定时器永远不释放
		count := 0
		for {
			select {
			case <-ticker.C:
				count++
				if count >= 3 {
					close(done)
					return
				}
			case <-done:
				return
			}
		}
	}()
	<-done
	fmt.Println("ticker 复用：定时器数量始终为 1")
}

// ---------------------------------------------------------------------------
// 实验三：用 nil channel 关闭 select 分支
// ---------------------------------------------------------------------------
func nilChannelDisablesCase() {
	fmt.Println("\n== 实验三：nil channel 关闭 select 分支 ==")

	var ch chan int // nil channel

	// 从一个 nil channel 接收会**永久阻塞**。
	// 在 select 里，一个永久阻塞的 case 等价于"这个分支不存在"。
	// 于是我们可以用它做动态开关 —— 这是 Go 并发的一个经典技巧。
	//
	// 对比：如果用 if 条件跳过某个 case，代码会变得很啰嗦；
	// 而 nil channel 让 select 天然支持"动态禁用分支"。
	in := make(chan int, 3)
	for i := 1; i <= 3; i++ {
		in <- i
	}
	close(in)

	total := 0
	for {
		select {
		case v, ok := <-in:
			if !ok {
				in = nil // 关键点：读完就把 channel 置 nil，这个 case 随即失效
				continue
			}
			total += v
		case <-ch: // ch 是 nil，这个分支永远不会就绪
		}
		if in == nil && ch == nil {
			break
		}
	}
	fmt.Printf("total = %d（nil channel 分支从未触发）\n", total)
}

// ---------------------------------------------------------------------------
// 实验四：context 取消的跨层传播
// ---------------------------------------------------------------------------
func contextPropagation() {
	fmt.Println("\n== 实验四：context 取消传播 ==")

	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel() // 不调用 cancel，定时器会存活到超时为止（资源泄漏）

	// 模拟"一次采集"：可选的慢操作
	slow := func(ctx context.Context, name string) error {
		select {
		case <-time.After(300 * time.Millisecond): // 比 ctx 的超时更久
			fmt.Printf("  %s 完成\n", name)
			return nil
		case <-ctx.Done():
			// 关键：一定要把 ctx.Err() 返回出去，
			// 上层才能用 errors.Is(err, context.DeadlineExceeded) 判断原因。
			// 如果这里返回 fmt.Errorf("failed") 而不带 %w，
			// 整条错误链就断了 —— 上层无法区分"超时"和"真失败"。
			fmt.Printf("  %s 被取消：%v\n", name, ctx.Err())
			return ctx.Err()
		}
	}

	start := time.Now()
	if err := slow(ctx, "采集节点"); err != nil {
		fmt.Printf("  错误：%v（耗时 %s）\n", err, time.Since(start).Round(time.Millisecond))
	}

	// 额外知识点：context 是**不可变**的（每次 WithXxx 都返回新对象），
	// 所以它能安全地被多个 goroutine 共享，无需加锁。
	// 这正是它被选作"取消信号载体"的原因。
}
