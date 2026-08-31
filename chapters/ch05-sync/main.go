// 第 5 章配套实验：sync 包与数据竞争
//
// 强烈建议用竞态检测器运行：
//   go run -race ./chapters/ch05-sync
// （-race 需要 cgo；Windows 上若无 gcc，可先装 mingw 或用 WSL）
//
// 竞态检测器会在第一次发生冲突时打印完整的读写栈 ——
// 这是它比"看日志猜"强一百倍的原因。
package main

import (
	"fmt"
	"sync"
	"sync/atomic"
	"time"
)

func main() {
	raceDemo()
	waitGroupPitfall()
	onceDemo()
	rwMutexDemo()
}

// ---------------------------------------------------------------------------
// 实验一：有锁 vs 无锁 vs 原子操作
// ---------------------------------------------------------------------------
func raceDemo() {
	fmt.Println("== 实验一：计数器 ==")

	const N = 1000

	// 1) 无保护：结果几乎必然小于 N
	//    `count++` 看起来是一行，实际是"读-改-写"三步，
	//    两个 goroutine 可以同时读到同一个值再各自 +1，于是丢了一次。
	var plain int64
	// 2) 互斥锁：正确，但每次操作都要加锁/解锁
	var withMutex int64
	var mu sync.Mutex
	// 3) 原子操作：正确，且是单条 CPU 指令级别
	var withAtomic atomic.Int64

	var wg sync.WaitGroup
	for i := 0; i < N; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			plain++
			mu.Lock()
			withMutex++
			mu.Unlock()
			withAtomic.Add(1)
		}()
	}

	// WaitGroup 的作用：等待一组 goroutine 全部结束。
	// 它是"计数信号量"：Add(n) 加计数，Done() 减计数，Wait() 阻塞直到归零。
	wg.Wait()

	fmt.Printf("  无保护  = %4d（有 -race 时会直接报 DATA RACE）\n", plain)
	fmt.Printf("  Mutex   = %4d\n", withMutex)
	fmt.Printf("  atomic  = %4d\n", withAtomic.Load())

	// 选型建议：
	//   简单计数 / 标志位  → atomic（最快，无锁，一个 CPU 指令）
	//   保护一段临界区     → Mutex（能保证多步操作的原子性）
	//   读多写少（100:1+） → RWMutex（见实验四）
	//   "只做一次"         → sync.Once（见实验三）
	//
	// 注意：atomic 只能保证**单个变量**的原子性。
	// "检查 map 里有没有，没有就写入"这种两步操作，atomic 无能为力，必须用 Mutex。
}

// ---------------------------------------------------------------------------
// 实验二：WaitGroup 的经典误用
// ---------------------------------------------------------------------------
func waitGroupPitfall() {
	fmt.Println("\n== 实验二：WaitGroup 陷阱 ==")

	// ❌ 错误写法（不要这样写）：
	//   for i := 0; i < 3; i++ {
	//       go func() {
	//           wg.Add(1)   // Add 在 goroutine 内部！
	//           defer wg.Done()
	//           work()
	//       }()
	//   }
	//   wg.Wait()
	//
	// 后果：主 goroutine 可能在任何一个子 goroutine 执行到 Add(1) 之前
	//       就已经 Wait() 返回了 —— 于是"等待"完全失效，程序提前结束。
	//       更糟的是它**有时候是对的**（取决于调度），属于最难查的偶发 bug。
	//
	// ✅ 铁律：**Add 必须在启动 goroutine 之前调用**（在同一个 goroutine 里）。

	var wg sync.WaitGroup
	for i := 0; i < 3; i++ {
		wg.Add(1) // 正确位置
		go func(i int) {
			defer wg.Done() // 用 defer，保证 panic 时也会减计数
			time.Sleep(10 * time.Millisecond)
			fmt.Printf("  worker %d done\n", i)
		}(i)
	}
	wg.Wait()
	fmt.Println("  全部完成（顺序不确定，这是并发的正常特征）")
}

// ---------------------------------------------------------------------------
// 实验三：sync.Once —— 只执行一次
// ---------------------------------------------------------------------------
func onceDemo() {
	fmt.Println("\n== 实验三：sync.Once ==")

	var (
		once sync.Once
		conf map[string]string
	)

	// 典型用途：懒加载单例（配置、连接池、注册表默认值）。
	load := func() map[string]string {
		// 注意：Once.Do 里的函数如果 panic，
		// Once 会认为"已经执行过了"，后续调用不再执行 ——
		// 所以 Do 的函数里要么不 panic，要么自己 recover。
		once.Do(func() {
			fmt.Println("  （这里只会被打印一次）执行初始化")
			conf = map[string]string{"cluster": "prod"}
		})
		return conf
	}

	var wg sync.WaitGroup
	for i := 0; i < 5; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_ = load() // 5 个 goroutine 同时调用，初始化只跑一次
		}()
	}
	wg.Wait()
	fmt.Printf("  conf = %v\n", load())

	// 为什么不用 "if conf == nil { conf = load() }"？
	//   因为两个 goroutine 可能同时判定为 nil，然后都去初始化，
	//   后写的覆盖先写的 —— 如果初始化里有副作用（比如启动后台 goroutine），
	//   就会启动两份。Once 内部用了 atomic + Mutex 双重检查，是标准答案。
}

// ---------------------------------------------------------------------------
// 实验四：RWMutex —— 读多写少场景
// ---------------------------------------------------------------------------
func rwMutexDemo() {
	fmt.Println("\n== 实验四：RWMutex ==")

	var (
		mu    sync.RWMutex
		cache = map[string]int{"a": 1}
	)

	// 读锁之间**不互斥**：多个读者可以并行。
	// 写锁与任何锁都互斥（写时不能有读者，读时不能有写者）。
	var wg sync.WaitGroup

	for i := 0; i < 5; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			mu.RLock() // 读锁
			defer mu.RUnlock()
			_ = cache["a"]
		}(i)
	}

	wg.Add(1)
	go func() {
		defer wg.Done()
		mu.Lock() // 写锁：会等所有读锁释放
		cache["a"] = 2
		mu.Unlock()
	}()

	wg.Wait()
	fmt.Printf("  cache = %v\n", cache)

	// 注意事项（RWMutex 不是"更快的 Mutex"）：
	//   1. 写锁会阻塞后续的新读锁（Go 的实现优先唤醒等待的写者，防止写饥饿）；
	//      所以**写频繁**的场景下 RWMutex 反而比 Mutex 慢。
	//   2. RLock 不能递归升级为 Lock，会死锁。
	//   3. 不要在持有读锁时调用可能再取读锁的函数（递归读锁在某些实现下会死锁）。
	//
	// 本项目中的应用：collector.Registry 用 RWMutex ——
	// 注册（写）只在启动时发生几次，查询（读）每次运行都发生，是典型的读多写少。
}
