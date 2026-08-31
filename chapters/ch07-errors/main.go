// 第 7 章配套实验：错误处理、defer、panic / recover 边界
//
// 运行：go run ./chapters/ch07-errors
package main

import (
	"errors"
	"fmt"
	"os"
	"time"
)

// 哨兵错误：包级导出，供调用方用 errors.Is 比较。
// 标准库的 io.EOF、sql.ErrNoRows、context.Canceled 都是这个套路。
var ErrNotFound = errors.New("not found")

// QueryError 是自定义错误类型，携带结构化信息。
type QueryError struct {
	Op   string
	Code int
	Err  error
}

func (e *QueryError) Error() string {
	return fmt.Sprintf("%s: code=%d: %v", e.Op, e.Code, e.Err)
}

// Unwrap 是让 errors.Is / errors.As 能穿透到内部错误的关键。
// 没有它，下面的 errors.Is(err, ErrNotFound) 会返回 false。
func (e *QueryError) Unwrap() error { return e.Err }

func main() {
	wrappingChain()
	errorsJoin()
	subGoroutinePanic()
	deferOrderAndNamedReturn()
	recoverOnlyInOwnGoroutine()
}

// ---------------------------------------------------------------------------
// 实验一：错误包装链与 errors.Is / errors.As
// ---------------------------------------------------------------------------
func wrappingChain() {
	fmt.Println("== 实验一：错误链 ==")

	query := func() error {
		// 用 %w 包装（wrap）：保留原始错误，形成一个链。
		// 用 %v 则是"替换"：原始错误丢失，上层再也判断不出根因。
		// 经验：**永远用 %w，除非你有明确理由要隐藏内部细节**。
		return fmt.Errorf("query user: %w",
			&QueryError{Op: "select", Code: 404, Err: ErrNotFound})
	}

	err := query()
	fmt.Printf("  err = %v\n", err)

	// Is：判断"错误链上有没有这个哨兵错误"
	fmt.Printf("  errors.Is(err, ErrNotFound) = %v\n", errors.Is(err, ErrNotFound))

	// As：取出链上第一个匹配类型的错误，用来读结构化字段
	var qe *QueryError
	if errors.As(err, &qe) {
		fmt.Printf("  errors.As → Op=%s Code=%d\n", qe.Op, qe.Code)
	}

	// 为什么不用 == 比较？
	//   因为错误可能已经被多层 fmt.Errorf("%w") 包装过，
	//   == 只能比较最外层，Is/As 会沿 Unwrap() 链一路向下找。
	// 为什么不用类型断言 err.(*QueryError)？同理，只认最外层。
}

// ---------------------------------------------------------------------------
// 实验二：errors.Join 聚合多个错误
// ---------------------------------------------------------------------------
func errorsJoin() {
	fmt.Println("\n== 实验二：errors.Join（Go 1.20+）==")

	// 场景：一次采集有 3 个采集器失败，你希望**一次看到全部原因**，
	// 而不是"改一个跑一次，改 5 次"。
	errs := []error{
		fmt.Errorf("node collector: %w", context_Timeout()),
		errors.New("pod collector: permission denied"),
	}

	joined := errors.Join(errs...)
	fmt.Printf("  joined = %v\n", joined)

	// Join 出来的错误同样支持 Is / As 穿透到每个子错误。
	fmt.Printf("  errors.Is(joined, ErrNotFound) = %v\n",
		errors.Is(joined, context_Deadline()))

	// 打印时每个子错误占一行（Join 的 Error() 用 \n 连接），
	// 直接 slog.Error("...", "err", joined) 非常易读。
}

// 模拟一个带超时的错误（避免与真实 context 包混淆命名）
func context_Timeout() error { return fmt.Errorf("context deadline exceeded: %w", os.ErrDeadlineExceeded) }
func context_Deadline() error { return os.ErrDeadlineExceeded }

// ---------------------------------------------------------------------------
// 实验三：子 goroutine 的 panic 无法被主 goroutine 的 defer 捕获
// ---------------------------------------------------------------------------
func subGoroutinePanic() {
	fmt.Println("\n== 实验三：主 goroutine 的 recover 抓不到子 goroutine ==")

	defer func() {
		if r := recover(); r != nil {
			fmt.Println("  主 goroutine 捕获到 panic：", r)
		} else {
			fmt.Println("  主 goroutine 的 recover 没有触发 —— panic 已经让进程崩溃了")
		}
	}()

	done := make(chan struct{})
	go func() {
		defer close(done)
		time.Sleep(10 * time.Millisecond)
		fmt.Println("  （这行会打印，然后进程崩溃）")
	}()
	<-done

	fmt.Println("  结论：**每个 goroutine 都必须在自己的 defer 里 recover**")
}

// ---------------------------------------------------------------------------
// 实验四：defer 的执行顺序 & 修改命名返回值
// ---------------------------------------------------------------------------
func deferOrderAndNamedReturn() {
	fmt.Println("\n== 实验四：defer 顺序与命名返回值 ==")

	namedReturn := func() (result int, err error) {
		// defer 按 **LIFO（后进先出）** 执行：先注册的后执行。
		defer func() { fmt.Println("    defer 1（最后注册 → 最先执行）") }()
		defer func() { fmt.Println("    defer 2") }()
		defer func() {
			// 命名返回值可以在 defer 里修改！
			// 这是 Go 独有的能力，常用于：
			//   1. 统一给返回值加日志/埋点
			//   2. 把 panic 转成 error（见 internal/collector/pool.go 的 execJob）
			result *= 10
			fmt.Printf("    defer 3：把返回值从 %d 改成 %d\n", result/10, result)
		}()

		return 4, nil
	}

	r, _ := namedReturn()
	fmt.Printf("  最终返回值 = %d\n", r)

	// 注意：如果返回值是**匿名的**（func() (int, error)），
	// defer 里改不了返回值 —— 因为没办法引用它。
	// 所以"要在 defer 里改返回值"就必须用命名返回值。
}

// ---------------------------------------------------------------------------
// 实验五：recover 的正确写法
// ---------------------------------------------------------------------------
func recoverOnlyInOwnGoroutine() {
	fmt.Println("\n== 实验五：recover 的正确姿势 ==")

	safeRun := func(name string, fn func()) {
		// 必须在**同一个 goroutine**、且在可能 panic 的代码**之前**注册 defer。
		defer func() {
			if r := recover(); r != nil {
				fmt.Printf("  %s 捕获 panic：%v（进程继续运行）\n", name, r)
			}
		}()
		fn()
	}

	safeRun("任务A", func() { panic("A 炸了") })
	safeRun("任务B", func() { fmt.Println("  任务B 正常执行") })

	fmt.Println("  全部任务结束，主流程未受影响")

	// 关键认知：
	//   1. recover() 只有在**被 defer 的函数里直接调用**才有效。
	//      写成 `defer recover()` 是无效的（recover 会在注册时就被求值，且返回 nil）。
	//   2. recover 之后，当前函数的执行流从 panic 点跳出，
	//      **panic 点之后的代码不会执行** —— 它不是"异常处理 + 继续跑"。
	//   3. 不要用 recover 做流程控制（比如用 panic 代替 return err），
	//      它只应该用于"兜底，避免进程崩溃"。
	//      理由：panic 的开销很大（要展开整个栈），且破坏了正常的错误链。
}
