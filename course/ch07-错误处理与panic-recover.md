# ch07 错误处理与 panic / recover

> 对应代码：`internal/errorsx/errors.go`、`internal/collector/pool.go`、`internal/server/server.go`、`chapters/ch07-errors/`
> 知识点：`%w` 包装链、`errors.Is/As/Join/Unwrap`、哨兵错误、recover 边界、defer 顺序、命名返回值、typed nil

---

## 一、需求

1. 错误要能回答：哪一步出错、属于哪类错、根因是什么
2. 一条巡检规则写崩了，不能让整个巡检失败
3. 一个 HTTP 请求 panic 了，不能让整个进程崩溃
4. 上层要能区分"配置错了"和"集群连不上"，给出不同的用户提示

---

## 二、设计思路

### 2.1 错误是值，不是异常

Go **没有 try/catch**。错误就是一个实现了 `error` 接口的返回值：

```go
type error interface { Error() string }
```

这意味着：错误可以像普通值一样传递、包装、聚合、比较。
最大的好处是**错误处理是显式的**——你看到 `if err != nil` 就知道这里可能出错，
不会像异常那样在调用栈深处突然冒出来。

### 2.2 三个必须掌握的函数

```go
errors.Is(err, target)     // 错误链上有没有这个哨兵错误？
errors.As(err, &target)    // 取出链上第一个匹配类型的错误
errors.Join(errs...)       // 聚合多个错误（Go 1.20+）
```

**为什么不能用 `==`？** 因为错误可能已经被多层 `fmt.Errorf("%w")` 包装，
`==` 只比较最外层。

**为什么不能用类型断言 `err.(*QueryError)`？** 同理，只认最外层。

它们能穿透包装链，靠的是 `Unwrap()`：

```go
func (e *QueryError) Unwrap() error { return e.Err }
```

> **不实现 `Unwrap()` 的后果**：`errors.Is(err, context.DeadlineExceeded)` 永远返回 false，
> 你写的"超时就重试"逻辑会**静默失效**——这是 Go 错误处理的头号隐性 bug。

### 2.3 `%w` vs `%v`：包装还是替换

```go
fmt.Errorf("query user: %w", err)   // ✅ 包装：保留原始错误
fmt.Errorf("query user: %v", err)   // ❌ 替换：原始错误丢失
```

**永远用 `%w`**，除非你有明确理由要隐藏内部细节（比如对外 API 不暴露内部路径）。

### 2.4 panic/recover 的三条铁律

**铁律 1：recover 只在当前 goroutine 的 defer 里有效**

```go
func main() {
    defer func() { recover() }()        // ❌ 抓不到下面这个
    go func() { panic("boom") }()       // 子 goroutine 的 panic → 整个进程崩溃
}
```

panic 只沿着**当前 goroutine 的调用栈**向上冒泡。
子 goroutine 的 panic 会直接导致进程退出，主 goroutine 的 recover **完全无效**。

**铁律 2：defer 必须在可能 panic 的代码之前注册**

```go
func f() {
    doSomethingThatPanics()     // ❌ 这里 panic 时，下面的 defer 还没注册
    defer func() { recover() }()
}
```

**铁律 3：recover() 必须在被 defer 的函数里"直接"调用**

```go
defer recover()                                  // ❌ 注册时就求值，返回 nil，无效
defer func() { if r := recover(); r != nil {} }() // ✅
```

### 2.5 不要用 recover 做流程控制

recover 只应该用于"**兜底，避免进程崩溃**"。

理由：
- panic 的开销很大（要展开整个栈）
- 它破坏了正常的错误链（没有类型、没有分类、无法用 `errors.Is`）
- 代码可读性极差

**判断标准**：预期内的失败 → 返回 error；预期外的崩溃 → 才用 recover 兜住。

---

## 三、代码实现要点

### 3.1 errorsx：带 Op 链的错误

```go
// 最终日志：source: collector.node: get nodes: connection refused
//          ↑分类     ↑最外层操作  ↑内层操作   ↑根因

func Wrap(code Code, op string, err error) *Error {
    if err == nil { return nil }                  // 关键：nil 直接返回 nil
    var e *Error
    if errors.As(err, &e) {                       // 已分类 → 只追加 Op，不重复包装
        c := *e
        c.Op = op + "." + c.Op
        return &c
    }
    return &Error{Code: code, Op: op, Err: err}
}
```

三个关键设计：

1. **`Wrap(nil)` 返回 nil** —— 否则 `return Wrap(...)` 会凭空造出非 nil 错误
2. **已分类的错误只追加 Op** —— 避免 `collect: collect: collect:` 套娃
3. **Op 用 `"outer.inner"` 手工串联** —— 比自动抓栈便宜得多，
   且**跨 goroutine 时依然有效**（errgroup 只把 error 传回来，不带回栈）

### 3.2 兜底分类：让任何错误都有合理分支

```go
func CodeOf(err error) Code {
    var e *Error
    if errors.As(err, &e) { return e.Code }
    switch {
    case errors.Is(err, context.DeadlineExceeded): return CodeTimeout
    case errors.Is(err, context.Canceled):         return CodeInternal
    }
    return CodeUnknown
}
```

这样上层 `switch CodeOf(err)` 对**任何**错误都能给出合理分支，
不会因为某个第三方库的错误没包装就走到 default。

### 3.3 pool.go：把 panic 转成 error（故障隔离）

```go
func execJob[T any](ctx context.Context, job Job[T]) (out Outcome[T]) {
    out.ID = job.ID          // ⚠️ 必须最先赋值！
    start := now()

    defer func() {
        if r := recover(); r != nil {
            out.Panic = r
            out.Err = fmt.Errorf("panic in job %s: %v", job.ID, r)
        }
        out.Duration = sinceMillis(start)
    }()

    if job.Fn == nil { out.Err = fmt.Errorf("job %s has nil Fn", job.ID); return }
    v, err := job.Fn(ctx)
    out.Value, out.Err = v, err
    return
}
```

两个极其重要的细节：

**① `out.ID = job.ID` 必须在最开始赋值。**

这个 bug 是被 `TestRun_PanicIsolated` 抓出来的：
panic 被正确捕获了，但因为 ID 为空，上层**无法知道是哪条规则崩了**。

> 经验：**所有"标识性字段"都要在可能 panic 的代码之前设置好**，
> 这样即使后续崩溃，也能拿到足够的排障信息。

**② 为什么不在 recover 里直接打日志然后吞掉？**

因为错误处理策略应该由**上层统一决定**（打日志？告警？降级？），
底层"就地处理"会让策略散落各处，无法统一。

### 3.4 server.go：HTTP 层的 recover

```go
func Recoverer(log *slog.Logger) Middleware {
    return func(next http.Handler) http.Handler {
        return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
            defer func() {
                if rec := recover(); rec != nil {
                    log.Error("panic in http handler",
                        "panic", rec, "path", r.URL.Path, "stack", string(debug.Stack()))
                    http.Error(w, "internal server error", 500)
                }
            }()
            next.ServeHTTP(w, r)
        })
    }
}
```

> `net/http` 的 `conn.serve` **确实有** recover，但它只会记录日志并**关闭连接**，
> 客户端收到的是被重置的连接（EOF），而不是 500 响应。

自己加一层 recover 的价值：
1. 返回结构化的 500 + 请求上下文，客户端可以重试
2. 拿到完整调用栈，排障信息更全
3. 不会因为一个请求的 bug 影响 keep-alive 连接上的后续请求

### 3.5 typed nil：Go 最经典的陷阱

```go
var e *Error = nil
var err error = e        // err != nil ！接口里还有类型信息
if err != nil { ... }    // 会误判
```

所以 `errorsx.Error.With()` 的 nil 处理要格外小心：

```go
func (e *Error) With(k string, v any) *Error {
    if e == nil { return nil }
    ...
}
```

返回的是 `*Error` 类型的 nil，调用方如果赋给 `error` 接口就会踩坑。
本项目通过"With 返回 `*Error`、调用方立即使用"来规避。

> 你在读 K8s 源码时一定会遇到 `(*StatusError)(nil)` 这类写法，务必警觉。

---

## 四、defer 的两个进阶特性（`chapters/ch07` 有对照实验）

```bash
go run ./chapters/ch07-errors
```

### 4.1 执行顺序是 LIFO（后进先出）

```go
defer func() { fmt.Println("defer 1（最后注册 → 最先执行）") }()
defer func() { fmt.Println("defer 2") }()
defer func() { result *= 10 }()
return 4, nil
// 输出顺序：defer 3 → defer 2 → defer 1
```

这直接决定了**资源释放的顺序**：

```go
file, _ := os.Create(path)
defer file.Close()        // 注册在前 → 执行在后
bw := bufio.NewWriter(file)
defer bw.Flush()          // 注册在后 → 执行在先
// 实际顺序：先 Flush，后 Close ✅
```

> 如果顺序写反（先 Close 后 Flush），你会得到一个 **0 字节的文件**——
> 这是 bufio 最经典的坑，本仓库 `internal/cli/collect.go` 的 `render()` 里有完整注释。

### 4.2 defer 可以修改命名返回值

```go
func f() (result int, err error) {
    defer func() {
        if r := recover(); r != nil {
            err = fmt.Errorf("panic: %v", r)   // 把 panic 转成 error
        }
    }()
    panic("boom")
}
```

这是 Go 独有的能力，常用于：
1. 统一给返回值加日志/埋点
2. **把 panic 转成 error**（`pool.go` 的 `execJob` 正是如此）

> 如果返回值是**匿名的**（`func() (int, error)`），defer 里改不了返回值——
> 因为没办法引用它。所以"要在 defer 里改返回值"就必须用命名返回值。

---

## 五、优化演进

**当前实现的取舍**：

| 决策 | 理由 | 何时改 |
|---|---|---|
| Op 手工串联 | 便宜、跨 goroutine 有效 | 需要自动栈信息时可加 `CaptureStack()`（仅 debug 级别） |
| Code 用 string | 日志里一眼看懂 | 高频比较场景改 int（但可读性变差） |
| 哨兵错误 + 自定义类型 | 覆盖"判断"与"取字段"两种需求 | - |

**v2 改进方向**：

1. **错误聚合器**：`inspect.go` 里把采集错误与判定错误合成一个 `errors.Join`，
   让上层一次性拿到全部失败原因
2. **错误指标**：把 `CodeOf(err)` 暴露成 Prometheus 计数器
   `kubeeye_errors_total{code="timeout"}`，实现"错误可观测"
3. **panic 采样上报**：recover 时除了打日志，也计入指标，
   让"每天 panic 3 次"这种问题能被监控发现，而不是靠人翻日志

---

## 六、验收标准

```bash
# 1. 跑错误处理对照实验
go run ./chapters/ch07-errors
#    重点观察：子 goroutine panic 时"主 goroutine 的 recover 没有触发"

# 2. 验证 panic 被隔离（进程不崩溃）
go test ./internal/collector/ -run TestRun_PanicIsolated -v
#    若把 pool.go 的 recover 删掉，这个测试会让整个测试进程崩溃（exit 2）

# 3. 验证错误分类驱动的用户提示
KUBEEYE_COLLECT_TIMEOUT=1ns go run ./cmd/kubeeye collect
#    → error: ... + hint: 操作超时，可增大 --timeout 或缩小采集范围

go run ./cmd/kubeeye collect --collectors nodes
#    → error: usage: registry.select: ... + hint: 这是用法错误，执行 --help 查看正确用法

# 4. 验证 errors.Join 聚合多个错误
KUBEEYE_CHECK_WORKERS=0 KUBEEYE_COLLECT_CONCURRENCY=0 go run ./cmd/kubeeye collect
#    → 应一次性显示多个校验错误

# 5. 验证 HTTP recover（在 handleReport 里临时加 panic("test")，然后请求）
curl -i localhost:8080/api/v1/report
#    应返回 500 而不是连接被重置
```

**自测问题**：

1. `%w` 和 `%v` 的区别？为什么必须实现 `Unwrap()`？
2. 子 goroutine panic 会导致什么？为什么主 goroutine 的 recover 抓不到？
3. `defer` 的执行顺序是什么？这在 `bufio` + `file` 的场景下为什么关键？
4. 什么叫"命名返回值"？它和 defer 修改返回值有什么关系？
5. `pool.go` 里为什么 `out.ID = job.ID` 必须写在最前面？
6. 为什么不建议用 recover 做流程控制？
7. 什么叫 typed nil？举一个它会造成 bug 的场景。

---

## 七、本章速查

| 概念 | 要点 |
|---|---|
| `fmt.Errorf("%w")` | 包装而非替换；`%v` 会丢失根因 |
| `errors.Is` | 沿 Unwrap 链找哨兵错误 |
| `errors.As` | 沿 Unwrap 链取指定类型的错误 |
| `errors.Join` | 聚合多错误，且支持 Is/As 穿透 |
| `Unwrap()` | 让 Is/As 能穿透，不实现则静默失效 |
| Op 链 | 手工串联 `"outer.inner"`，跨 goroutine 有效 |
| recover 边界 | 只在**自己的 goroutine**、**panic 之前注册的 defer** 里有效 |
| defer LIFO | 决定了 Flush 必须在 Close 之前执行 |
| 命名返回值 | 才能在 defer 里修改返回值 |
| 故障隔离 | panic → error，不吞掉、不崩溃 |

下一章 → [ch08 泛型 worker pool 与规则引擎](ch08-泛型与规则引擎.md)
