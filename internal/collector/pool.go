package collector

import (
	"context"
	"fmt"
	"sync"
	"time"
)

// Job 是一个待执行的任务。
//
// 为什么要设计成"带 ID + 闭包函数"，而不是直接传数据让 worker 处理？
//   因为**调度逻辑（怎么并发）与业务逻辑（做什么）必须解耦**。
//   调用方只关心"这 20 条规则要并发跑"，池子只关心"有 N 个 worker 在取任务"。
//   这样池子可以被 checker、server、未来的任何模块复用。
type Job[T any] struct {
	ID string
	Fn func(ctx context.Context) (T, error)
}

// Outcome 是任务的执行结果。
//
// 注意 Panic 字段：我们**不让它 panic 掉整个进程**，
// 而是把 panic 值捕获下来，转成一条结果返回。
// 理由：一条巡检规则写崩了，不应该导致整个巡检任务失败 ——
// 这是"故障隔离"，与 K8s 里一个 Pod 崩溃不影响其他 Pod 是同一个思想。
type Outcome[T any] struct {
	ID       string
	Value    T
	Err      error
	Panic    any
	Duration int64 // 毫秒
}

// Run 用固定数量的 worker 并发执行所有任务，返回与输入同序的结果。
//
// 【泛型 T any】
// 没有泛型（Go 1.18 之前）时，这里只能写成 Run(ctx, n, jobs []Job) ([]Outcome, error)，
// 返回值必须是 any/interface{}，调用方每次都要做类型断言：
//   v, ok := out.Value.([]model.Finding)
// 既啰嗦又丢掉了编译期类型检查（断言写错类型要等到运行时才 panic）。
// 泛型让"算法"与"数据类型"分离，编译器为每个 T 生成专用代码，
// **零运行时开销**（不像接口那样有装箱和动态派发）。
//
// 什么时候用泛型、什么时候用接口？经验法则：
//   - 逻辑与类型无关（Map/Filter/容器/池子）→ 泛型
//   - 需要运行时多态（不同实现可替换）   → 接口
func Run[T any](ctx context.Context, workers int, jobs []Job[T]) []Outcome[T] {
	if workers <= 0 {
		workers = 1
	}
	if len(jobs) == 0 {
		return nil
	}
	// worker 数不该超过任务数：多出来的 worker 只会空转一次调度，
	// 白白多建 goroutine（每个 goroutine 初始栈 2KB+，且增加调度器负担）。
	if workers > len(jobs) {
		workers = len(jobs)
	}

	// 任务 channel 用带缓冲：容量 = 任务数。
	// 这样 main goroutine 可以一次性把所有任务塞进去而不阻塞，
	// 之后 close(jobCh) 通知所有 worker "没有更多任务了"。
	// 无缓冲 channel 也能工作，但会导致发送方逐个等待接收方，
	// 在这种情况下毫无必要（任务已经全部就绪）。
	jobCh := make(chan Job[T], len(jobs))
	for _, j := range jobs {
		jobCh <- j
	}
	close(jobCh)

	// 结果 channel 也带缓冲，让 worker 写完就走，不必等收集方。
	outCh := make(chan Outcome[T], len(jobs))

	var wg sync.WaitGroup
	wg.Add(workers)
	for w := 0; w < workers; w++ {
		go func() {
			defer wg.Done() // 用 defer 保证任何路径（包括 panic）都能减计数

			// range 一个已 close 的 channel：取完所有元素后自动退出。
			// 这是 Go 并发里最优雅的模式之一 —— "扇出（fan-out）"。
			for job := range jobCh {
				// 先检查 ctx：如果主流程已经超时/取消，剩下的任务不必再跑。
				// 放在取任务后、执行前，是最合适的检查点。
				if ctx.Err() != nil {
					outCh <- Outcome[T]{ID: job.ID, Err: ctx.Err()}
					continue
				}
				outCh <- execJob(ctx, job)
			}
		}()
	}

	// 必须在**单独的 goroutine** 里等待并关闭结果 channel。
	// 如果写成 `wg.Wait(); close(outCh)`，就会死锁：
	//   worker 往 outCh 写 → 缓冲满 → 阻塞；
	//   主 goroutine 卡在 wg.Wait() → 永远不会去读 outCh。
	// 这是 Go 并发初学者最常犯的错误之一，记住这个固定套路。
	go func() {
		wg.Wait()
		close(outCh)
	}()

	out := make([]Outcome[T], 0, len(jobs))
	for o := range outCh {
		out = append(out, o)
	}
	return out
}

// execJob 执行单个任务，负责计时、recover 与耗时统计。
func execJob[T any](ctx context.Context, job Job[T]) (out Outcome[T]) {
	// ID 必须在**最开始**就赋值。
	//
	// 原因：defer 里的 recover 会把结果写进 out，
	// 但如果 panic 发生在给 out.ID 赋值之前，
	// 恢复出来的结果就会带着空 ID —— 上层无法知道是哪条规则崩了。
	// （这个 bug 是被 TestRun_PanicIsolated 抓出来的：
	//   panic 被正确捕获了，但因为 ID 为空，测试断言 byID["boom"] 取不到值。）
	//
	// 经验：**所有"标识性字段"都要在可能 panic 的代码之前设置好**，
	// 这样即使后续崩溃，也能拿到足够的排障信息。
	out.ID = job.ID
	start := now()

	// recover 必须写在**这个 goroutine 自己的 defer 里**。
	// 常见误解："主 goroutine 里有 recover 就安全了" —— 错！
	// panic 只会沿着**当前 goroutine 的调用栈**向上冒泡，
	// 子 goroutine 的 panic 会直接导致**整个进程崩溃**，主 goroutine 的 recover 完全无效。
	//
	// 而且 defer 必须注册在可能 panic 的调用**之前**，
	// 否则 panic 发生时 defer 还没注册，照样崩。
	defer func() {
		if r := recover(); r != nil {
			out.Panic = r
			// 把 panic 转成 error，让上层能统一处理。
			// 为什么不直接让它崩？见 Outcome.Panic 的注释（故障隔离）。
			out.Err = fmt.Errorf("panic in job %s: %v", job.ID, r)
		}
		out.Duration = sinceMillis(start)
	}()

	// 闭包参数校验：Fn 为 nil 时调用会 panic，这里主动兜底。
	// 这比让 recover 兜住更清晰 —— 主动检查表达的是"预期内的错误"，
	// recover 只用于兜住"预期外的崩溃"。不要滥用 recover 当流程控制。
	if job.Fn == nil {
		out.Err = fmt.Errorf("job %s has nil Fn", job.ID)
		return
	}

	v, err := job.Fn(ctx)
	out.Value, out.Err = v, err
	return
}

// 下面两个小函数把 time.Now / Since 包一层。
// 目的：把"时间源"集中管理，未来要注入假时钟做单测时只改这两行，
// 而不用改散落各处的 time.Now()。这是可测试性设计的常用技巧。
func now() int64 { return time.Now().UnixNano() }

func sinceMillis(start int64) int64 { return (time.Now().UnixNano() - start) / int64(time.Millisecond) }
