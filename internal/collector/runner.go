package collector

import (
	"context"
	"fmt"
	"sync"
	"time"

	"github.com/ops/kubeeye/internal/errorsx"
	"github.com/ops/kubeeye/internal/model"
)

// RunOutput 是一次完整采集的产出。
//
// 注意：Run 不返回 error，而是把错误收集在 Errors 里。
// 为什么？
//   巡检工具的核心价值是"尽可能多地给出信息"。
//   如果 node 采集器因为某个节点 API 超时就整体失败，
//   用户就看不到 pod 采集器的结果了 —— 这在半夜排障时是致命的。
// 这叫**部分成功（partial success）**，是巡检类工具必须支持的能力。
// K8s 的 List API 也是这个思路（返回能拿到的 + 聚合错误）。
type RunOutput struct {
	Metrics  []model.Metric
	Errors   []error
	Duration time.Duration
	OK       int // 成功的采集器数量
}

// Runner 编排多个采集器并发执行。
type Runner struct {
	src         DataSource
	concurrency int
	timeout     time.Duration
}

func NewRunner(src DataSource, concurrency int, timeout time.Duration) *Runner {
	if concurrency <= 0 {
		concurrency = 1
	}
	if timeout <= 0 {
		timeout = 30 * time.Second
	}
	return &Runner{src: src, concurrency: concurrency, timeout: timeout}
}

// Run 并发执行所有采集器并汇总结果。
//
// 这是全项目并发密度最高的一段代码，逐条说明每个设计点：
func (r *Runner) Run(ctx context.Context, cs []Collector, namespaces []string) *RunOutput {
	start := time.Now()

	// 【1】给整次采集加总超时。
	// 为什么还要单独设 timeout？ctx 不是已经有 cancel 了吗？
	//   外层 ctx 的取消来自"用户 Ctrl+C"，属于**外部事件**；
	//   这里的 timeout 是"我们自己承诺的 SLO"—— 一次采集不该超过 30 秒。
	// 两者必须都存在：只有外层的活，APIServer 卡住时工具会永远挂在那。
	ctx, cancel := context.WithTimeout(ctx, r.timeout)
	defer cancel() // defer 取消，否则定时器会一直存活到 timeout 到期（资源泄漏）

	out := &RunOutput{}

	// 【2】用带缓冲 channel 当信号量（semaphore）限制并发数。
	// 这是 Go 里最经典的并发限流写法：
	//   make(chan struct{}, N) → 获取 = 发送, 释放 = 接收
	// 为什么不用 errgroup.SetLimit？
	//   下面第 5 章的演进会告诉你：golang.org/x/sync/errgroup 本质上就是这个实现。
	//   先手写一遍，你才看得懂它的源码，也才知道它帮你兜住了哪些坑。
	sem := make(chan struct{}, r.concurrency)

	// 【3】结果 channel：容量 = 采集器数量，保证发送永不阻塞。
	// 这样 worker 写完就能退出，不需要等待收集方 —— 消除了一类死锁的可能。
	// 注意 outcome 定义在包级别而不是函数内：因为 runOne 也要返回它，
	// 函数内定义的类型无法被其他函数引用（Go 没有局部类型逃逸到签名的机制）。
	outCh := make(chan outcome, len(cs))

	var wg sync.WaitGroup

	for _, c := range cs {
		// 循环变量捕获问题（Go 1.22 之前必踩的坑）：
		// Go 1.22 起，每次循环迭代会创建新变量，闭包捕获是安全的。
		// 但如果你维护的是 go.mod 里 go < 1.22 的老项目，
		// 必须写 `c := c` 再传给闭包，否则所有 goroutine 拿到的是同一个变量。
		// 这里显式写出来，是为了让你在老代码里一眼认出这个模式。
		c := c

		wg.Add(1)
		go func() {
			defer wg.Done()

			// 【4】获取信号量：用 select 同时监听 ctx，
			// 这样在"等待限流"期间如果 ctx 被取消，goroutine 能立即退出。
			// 只写 `sem <- struct{}{}` 的后果：ctx 已取消但队列前面还有任务，
			// 这个 goroutine 会一直阻塞，直到有空位 —— goroutine 泄漏。
			select {
			case sem <- struct{}{}:
				// 注意：释放要放在 defer 里，且必须在本 goroutine 退出前执行。
				defer func() { <-sem }()
			case <-ctx.Done():
				outCh <- outcome{collector: c.Name(), err: ctx.Err()}
				return
			}

			outCh <- r.runOne(ctx, c, namespaces)
		}()
	}

	// 【5】必须在独立 goroutine 里等待并关闭结果 channel。
	// 原因见 pool.go 的同款注释：wg.Wait() 与读 channel 不能在同一 goroutine 里串行做，
	// 否则缓冲满时会死锁。这是固定套路，背下来。
	go func() {
		wg.Wait()
		close(outCh)
	}()

	// 【6】收集结果。
	// 用 channel 收集而不是"共享 slice + mutex"，好处：
	//   - 无锁：channel 内部已保证同步，不需要额外的 sync.Mutex；
	//   - 单一写者：range 这段代码的 goroutine 是唯一写 out 的，推理成本低；
	//   - 天然背压：worker 不会被结果堆积压垮。
	// 代价：结果顺序不确定（并发完成顺序）。
	//   这里我们不关心顺序（指标是集合语义），所以无所谓；
	//   如果关心顺序，就用下标写回预分配的 slice（每个 goroutine 写自己的下标，无竞争）。
	for o := range outCh {
		switch {
		case o.panicVal != nil:
			// panic 转成 error，纳入统一的错误收集流程。
			// 关键点：panic 必须在这里（或子 goroutine 的 defer）被拦下，
			// 否则整个进程会崩 —— 而进程崩溃会导致本次所有采集结果全部丢失。
			out.Errors = append(out.Errors, errorsx.New(errorsx.CodeInternal,
				"runner."+o.collector, "panic: %v", o.panicVal))
		case o.err != nil:
			out.Errors = append(out.Errors, o.err)
		default:
			out.Metrics = append(out.Metrics, o.metrics...)
			out.OK++
		}
	}

	out.Duration = time.Since(start)
	return out
}

// outcome 是单个采集器的执行结果（内部类型，不导出）。
//
// 为什么不直接传 *Result？因为还要承载 err / panicVal / 耗时这些"执行过程信息"，
// 它们不属于业务结果。把"业务数据"和"执行元数据"分开，是设计上的常识：
// 否则调用方要在 Result 里塞一堆与业务无关的字段。
type outcome struct {
	collector string
	metrics   []model.Metric
	err       error
	panicVal  any
	dur       time.Duration
}

// runOne 执行单个采集器：计时 + panic 兜底。
func (r *Runner) runOne(ctx context.Context, c Collector, namespaces []string) (o outcome) {
	o.collector = c.Name()
	start := time.Now()

	// defer 的执行顺序是 LIFO（后进先出），
	// 所以 recover 的 defer 要**先注册**（才会最后执行），
	// 才能覆盖到后面所有代码。
	defer func() {
		o.dur = time.Since(start)
		if v := recover(); v != nil {
			// 把 panic 值保存到返回值里，而不是在这里打日志后吞掉。
			// 原因：错误处理策略应该由上层统一决定（打日志？告警？降级？），
			// 底层"就地处理"会让策略散落各处，无法统一。
			o.panicVal = v
		}
	}()

	res, err := c.Collect(ctx, r.src, namespaces)
	if err != nil {
		o.err = errorsx.Wrap(errorsx.CodeCollect, "runner."+c.Name(), err)
		return
	}
	if res == nil {
		// 防御性检查：接口实现者可能返回 (nil, nil)。
		// 契约上不允许，但第三方插件（未来的 k8s 采集器）未必守规矩。
		// 宁可多判一次，也不要 nil pointer dereference 崩掉进程。
		o.err = errorsx.New(errorsx.CodeInternal, "runner."+c.Name(),
			"collector returned nil result without error")
		return
	}
	o.metrics = res.Metrics
	return
}

// String 汇总一次采集的结果，用于日志一行输出。
//
// 实现 fmt.Stringer，让上层可以直接 slog.Info("collect done", "result", out)。
// 这就是"小接口 + 隐式实现"的威力：不需要 implements 关键字，
// 也不需要提前声明关系 —— 任何包都能让我的类型满足它的接口。
func (o *RunOutput) String() string {
	return fmt.Sprintf("collectors_ok=%d metrics=%d errors=%d duration=%s",
		o.OK, len(o.Metrics), len(o.Errors), o.Duration)
}
