# ch05 sync 与并发安全

> 对应代码：`internal/collector/registry.go`、`internal/server/server.go`、`chapters/ch05-sync/`
> 知识点：WaitGroup、Once、Mutex、RWMutex、atomic、数据竞争检测、逃逸分析入门

---

## 一、需求

系统里有三处共享状态需要保护：

1. `Registry` —— 启动时注册采集器，运行时被并发查询
2. `Server.cache` —— 后台 goroutine 定时刷新，HTTP 请求并发读取
3. 计数器类场景 —— 统计成功/失败数量

不同场景的最优解完全不同，选错要么出 bug，要么白白损失性能。

---

## 二、选型决策表（先背这张表）

| 场景 | 用什么 | 理由 |
|---|---|---|
| 等待一组 goroutine 结束 | `sync.WaitGroup` | 计数信号量，专为"等待"设计 |
| 只执行一次的初始化 | `sync.Once` | 内部 atomic+mutex 双重检查，并发安全 |
| 保护一段临界区（多步操作） | `sync.Mutex` | 能保证多步的原子性 |
| **读多写少**（如 100:1） | `sync.RWMutex` | 读锁之间不互斥，吞吐显著提升 |
| 单个变量的计数/标志位 | `atomic.*` | 单条 CPU 指令，无锁，最快 |
| 整体替换的小对象 | `atomic.Pointer[T]` | 读路径完全无锁（Go 1.19+） |
| "检查再写入"这类两步操作 | `sync.Mutex` | ⚠️ atomic 无能为力 |

**关键限制**：`atomic` 只保证**单个变量**的原子性。
"检查 map 里有没有，没有就写入"是两步操作，atomic 保证不了，必须用 Mutex。

---

## 三、代码实现要点

### 3.1 Registry：为什么用 RWMutex？

```go
type Registry struct {
    mu    sync.RWMutex
    items map[string]Collector
    order []string
}

func (r *Registry) Get(name string) (Collector, bool) {
    r.mu.RLock()          // 读锁：多个读者可并行
    defer r.mu.RUnlock()
    return r.items[name], true
}

func (r *Registry) Register(c Collector) error {
    r.mu.Lock()           // 写锁：与任何锁互斥
    defer r.mu.Unlock()
    ...
}
```

读写比例分析：**注册只在启动时发生几次，查询每次运行都发生** → 典型读多写少 → RWMutex。

> ⚠️ **RWMutex 不是"更快的 Mutex"**，三个必须知道的坑：
> 1. **写锁会饿死读锁**：Go 的实现优先唤醒等待的写者（防止写饥饿），
>    所以**写频繁**的场景 RWMutex 反而比 Mutex 慢
> 2. **RLock 不能升级为 Lock**，会死锁
> 3. 不要在持有读锁时调用可能再取读锁的函数（递归读锁可能死锁）

### 3.2 Server：为什么用 atomic.Pointer 而不是 RWMutex？

```go
type snapshot struct {
    report    *model.Report
    err       error
    updatedAt time.Time
}

type Server struct {
    cache atomic.Pointer[snapshot]   // Go 1.19+
    ready atomic.Bool
}

// 写：整体替换
s.cache.Store(&snapshot{report: rep, err: err, updatedAt: time.Now()})

// 读：一条原子指令
snap := s.cache.Load()
```

相比 `mu.RWMutex + report *Report`：

| | atomic.Pointer | RWMutex |
|---|---|---|
| 读路径 | **完全无锁**（一个原子指令） | 需要加锁/解锁 |
| 读者之间 | 不互相阻塞 | 读锁可并行（但有 cacheline 竞争） |
| 语义 | 整体替换，天然避免"改了一半被读到" | 需自己保证 |
| 人为错误 | 无（不会忘记解锁） | 可能忘记解锁或锁粒度不对 |

**适用前提：整体替换的小对象。**
如果要在原地修改报告内容，还是得用锁。

### 3.3 竞态计数器：三种写法对比

```bash
go run -race ./chapters/ch05-sync
```

```go
var plain int64                 // 结果几乎必然小于 N
var withMutex int64; var mu sync.Mutex
var withAtomic atomic.Int64

go func() {
    plain++                     // ❌ 读-改-写三步，非原子
    mu.Lock(); withMutex++; mu.Unlock()
    withAtomic.Add(1)
}()
```

`count++` 看起来是一行，实际是"读 → 改 → 写"三步。
两个 goroutine 可能同时读到同一个值再各自 +1，于是**丢了一次**。

> `-race` 会在第一次冲突时打印完整的读写栈——这是它比"看日志猜"强一百倍的原因。
> （需要 cgo；Windows 上若无 gcc，可装 mingw-w64 或用 WSL。）

### 3.4 WaitGroup：Add 的位置是铁律

```go
// ❌ 错误：Add 在 goroutine 内部
for i := 0; i < 3; i++ {
    go func() {
        wg.Add(1)        // 主 goroutine 可能先跑到 Wait() 了
        defer wg.Done()
        work()
    }()
}
wg.Wait()                // "等待"完全失效

// ✅ 正确：Add 在启动 goroutine 之前
for i := 0; i < 3; i++ {
    wg.Add(1)
    go func(i int) {
        defer wg.Done()  // 用 defer，panic 时也会减计数
        work()
    }(i)
}
wg.Wait()
```

最阴险的是它**有时候是对的**（取决于调度），属于最难查的偶发 bug。

### 3.5 sync.Once：懒加载单例

```go
var once sync.Once
var conf map[string]string

load := func() map[string]string {
    once.Do(func() {
        conf = map[string]string{"cluster": "prod"}
    })
    return conf
}
```

为什么不用 `if conf == nil { conf = load() }`？
两个 goroutine 可能同时判定为 nil，然后都去初始化。
如果初始化里有副作用（比如启动后台 goroutine），就会启动两份。

> ⚠️ `Once.Do` 里的函数如果 panic，Once 会认为"已经执行过了"，后续调用不再执行。
> 所以 Do 的函数里要么不 panic，要么自己 recover。

---

## 四、并发安全的三条工程纪律

### 纪律 1：并发安全要从第一天设计，不要等出事了再补

`checker.Register` 用了 mutex，尽管"注册只在 init 阶段发生几次"。
理由：
- Go 的 `init()` 与包级变量初始化**可能并发**（多个包被并行 import）
- 未来支持插件热加载时也需要
- 补锁的成本远高于一开始就写

### 纪律 2：不可变（immutable）优先于加锁

`model.Finding` 一旦创建就不修改；`errorsx.Error.With()` 返回**副本**而不是原地改：

```go
func (e *Error) With(k string, v any) *Error {
    c := *e                    // 拷贝
    c.kv = e.Fields()          // 深拷贝 map
    c.kv[k] = v
    return &c
}
```

原因：错误对象经常**跨 goroutine 传递**（errgroup 收集后统一打日志），
共享可变对象意味着每个消费者都可能被别人改到。

### 纪律 3：返回值要 copy

```go
func (m *mockSource) ListNodes(ctx) ([]model.NodeFact, error) {
    m.mu.Lock(); defer m.mu.Unlock()
    out := make([]model.NodeFact, len(m.nodes))
    copy(out, m.nodes)      // 返回副本
    return out, nil
}
```

即使加了锁，直接返回内部 slice 依然危险——调用方拿到引用后，
锁已经释放了，之后的读写完全在锁的保护之外。

---

## 五、优化演进

**当前实现 + 可优化点**：

| 位置 | 现状 | 优化方向 |
|---|---|---|
| `Registry` | RWMutex | 若改为"启动后只读"，可用 `sync.Once` + 无锁 map，读路径零开销 |
| `Server.cache` | `atomic.Pointer` | 已是读路径最优；若报告很大，可只存指标子集 |
| `checker` 计数 | 无 | 加 `atomic.Int64` 统计每条规则的耗时，做成 `kubeeye_rule_duration_seconds` 指标 |
| `pool.go` | `time.Now()` | 抽成函数是为了未来注入假时钟做确定性测试（已在代码里预留） |

**练习（推荐动手）**：

1. 给 `Registry` 加一个 `sync.Once` 保护的"延迟初始化默认采集器"版本，对比两者
2. 用 `atomic.Int64` 给 `Runner` 加"累计采集次数/失败次数"，并暴露成 Prometheus 指标
3. 把 `chapters/ch05` 的竞态例子改成"检查再写入 map"，验证 atomic 解决不了它

---

## 六、验收标准

```bash
# 1. 跑 sync 对照实验（观察无保护计数器丢失数据）
go run ./chapters/ch05-sync

# 2. 用竞态检测器（需要 cgo / gcc）
go run -race ./chapters/ch05-sync
#    应看到 WARNING: DATA RACE 及完整读写栈

# 3. 验证 pool 的并发上限确实生效
go test ./internal/collector/ -run TestRun_AllJobsExecuted -v
#    该测试断言并发峰值 <= workers

# 4. 验证 ctx 取消后剩余任务不执行
go test ./internal/collector/ -run TestRun_ContextCancel -v

# 5. 验证 panic 被隔离（该测试若没有 recover 会导致整个测试进程崩溃）
go test ./internal/collector/ -run TestRun_PanicIsolated -v

# 6. 观察 goroutine 数量（serve 模式下应稳定不增长）
go run ./cmd/kubeeye serve --listen :18080 --refresh 2s &
sleep 12; curl -s localhost:18080/healthz > /dev/null
#   （若有 /debug/pprof，可对比 goroutine 数量是否随时间增长）
```

**自测问题**：

1. `atomic` 能解决"检查 map 里有没有，没有就写入"吗？为什么？
2. RWMutex 在什么情况下比 Mutex 慢？
3. `WaitGroup.Add` 放在 goroutine 内部会出什么事？为什么它"有时候是对的"？
4. `atomic.Pointer` 相比 `RWMutex` 的优势和适用前提各是什么？
5. 为什么 `errorsx.Error.With()` 要返回副本？
6. 加了锁之后，为什么 `mockSource.ListNodes` 还要 copy？

---

## 七、本章速查

| 概念 | 要点 |
|---|---|
| `WaitGroup` | `Add` 必须在启动 goroutine **之前**；`Done` 用 defer |
| `Once` | 懒加载单例；Do 里 panic 会被认为"已执行" |
| `Mutex` | 保护多步临界区；atomic 做不到的事用它 |
| `RWMutex` | 读多写少；写锁优先会饿死读锁；不能升级 |
| `atomic` | 单变量最快；**只保证单步原子** |
| `atomic.Pointer[T]` | 整体替换小对象，读路径无锁（Go 1.19+） |
| `-race` | 竞态检测，打印完整读写栈；需 cgo |
| 不可变优先 | 返回副本 / With 返回新对象，比加锁更省心 |
| copy 返回值 | 锁释放后引用就失控了，必须 copy |

下一章 → [ch06 接入 client-go](ch06-接入client-go.md)
