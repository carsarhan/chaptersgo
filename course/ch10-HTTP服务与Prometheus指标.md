# ch10 HTTP 服务、中间件与 Prometheus 指标

> 对应代码：`internal/server/{server,prom}.go`
> 知识点：net/http 路由增强（Go 1.22+）、中间件链、优雅退出、探针分离、`atomic.Pointer` 缓存、适配器模式、Prometheus 指标设计

---

## 一、需求

```
GET /healthz        存活探针
GET /readyz         就绪探针
GET /api/v1/report  完整巡检报告（JSON）
GET /metrics        Prometheus 指标
/debug/pprof/*      性能剖析（默认关闭）
```

运维视角的硬要求：

1. **Ctrl+C 时不能杀掉在途请求**（优雅退出）
2. **集群抖动时服务不能跟着重启**（探针语义正确）
3. **采集挂了要能被监控发现**（监控系统的健康状态本身也要被监控）
4. **Prometheus 抓取不能把请求放大到 APIServer**（抓取与采集解耦）

---

## 二、设计思路

### 2.1 healthz vs readyz：为什么必须分开

| 探针 | 失败后果 | 判定标准 |
|---|---|---|
| **liveness** (`/healthz`) | kubelet **重启容器** | 进程还活着就 200 |
| **readiness** (`/readyz`) | 从 Service Endpoints **摘除**，不重启 | 完成首次采集才 200 |

合并成一个接口的后果：**数据还没准备好就被重启** → 死循环。

### 2.2 就绪但最后一次采集失败，返回什么？

**返回 200**，只打日志告警。

理由：本进程是健康的，问题在被监控的集群上。
如果这里返回 503，K8s 会把我们的 Pod 重启，
结果是"集群一抖动，巡检服务也跟着重启"——**双双失联**。

> 这是自监控系统的经典陷阱：**被监控对象挂了，监控自己也起不来**。
> 所以 `refresh` 失败时我们也**不清除缓存**（见 2.3）。

### 2.3 抓取与采集解耦

```
后台 goroutine ──每 60s──→ refresh() ──→ cache（atomic.Pointer）
                                            ↑
Prometheus 抓取 ────────────────────────────┘（只读缓存）
```

**为什么不在每次 `/metrics` 请求时实时采集？**
Prometheus 通常 15s 抓一次，如果 Grafana 也来抓，实时采集会把请求放大 N 倍打到 APIServer。

**采集失败时不清缓存**：保留上一次的成功结果，让 Prometheus 继续拿到（略旧的）数据。
如果清空，指标会突然消失，触发 "target down" 误告警。

> exporter 的重要经验：**宁可数据旧，不可数据断**。

### 2.4 三个超时是 HTTP 服务的"三道防线"

```go
srv := &http.Server{
    ReadTimeout:  10 * time.Second,   // 防慢请求攻击（Slowloris）
    WriteTimeout: 30 * time.Second,   // 防下游处理耗时过长占住连接
    IdleTimeout:  60 * time.Second,   // 及时回收 keep-alive 空闲连接
}
```

不设置它们的 `http.Server` 在生产环境等于**裸奔**。

### 2.5 手工 `net.Listen` 而不是 `ListenAndServe`

```go
ln, err := net.Listen("tcp", s.opts.Listen)
if err != nil { return fmt.Errorf("listen %s: %w", s.opts.Listen, err) }
// ...
go func() { errCh <- srv.Serve(ln) }()
```

三个理由：
1. 端口被占用时能**立即**拿到明确的 error（而不是等到 Serve 内部）
2. 可以在 Serve 之前完成注册、预热
3. 单测里用 `ln.Addr().String()` 能拿到真实端口（监听 `:0` 让内核分配）

---

## 三、代码实现要点

### 3.1 优雅退出：必须用独立的 context

```go
func (s *Server) shutdown(srv *http.Server) error {
    ctx, cancel := context.WithTimeout(context.Background(), timeout)  // ← 不是传入的 ctx
    defer cancel()
    return srv.Shutdown(ctx)
}
```

**关键点**：触发退出的那个 ctx 已经 `Done` 了。
如果直接用它，`Shutdown` 会立刻返回，在途请求被硬杀——**优雅退出变成"假优雅"**。

### 3.2 `http.ErrServerClosed` 是正常退出，不是故障

```go
if err := srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
    errCh <- err
    return
}
errCh <- nil
```

不过滤的话，每次优雅退出都会打印一条错误日志。

### 3.3 中间件链：顺序决定正确性

```go
return Chain(mux,
    Recoverer(s.log),      // 最外层：才能兜住所有内层 panic
    RequestLogger(s.log),  // 次外层：才能记录到最终状态码（含 recover 产生的 500）
)
```

顺序写反的后果：
- Recoverer 在内层 → panic 时没有日志
- Logger 在最外层 → 日志里状态码永远是 200（因为没感知到内层写入的 500）

`Chain` 的实现必须**倒序包裹**：

```go
func Chain(h http.Handler, mws ...Middleware) http.Handler {
    for i := len(mws) - 1; i >= 0; i-- {  // ← 从最后一个开始包
        h = mws[i](h)
    }
    return h
}
// Chain(h, A, B) == A(B(h))：请求先过 A，再过 B，最后到 h
```

### 3.4 结构体嵌入：只增强一个方法

```go
type statusWriter struct {
    http.ResponseWriter   // 嵌入：自动获得 Write/Header 等方法
    code int
    wroteHeader bool
}

func (w *statusWriter) WriteHeader(code int) {
    if w.wroteHeader { return }
    w.code = code
    w.wroteHeader = true
    w.ResponseWriter.WriteHeader(code)
}
```

为什么要包装？因为 `http.ResponseWriter` **没有暴露"我写了什么状态码"的读取方法**，
只有 `WriteHeader(int)` 写入口。

> 这就是 Go 的"组合优于继承"：不需要继承整个类，只增强一个方法。
>
> ⚠️ 注意 `Write` 也要重写：如果 handler 直接 `Write()` 而没显式调 `WriteHeader`，
> net/http 会**隐式发送 200**，此时我们的 `WriteHeader` 不会被调用，
> 所以要把 `code` 初始化为 `http.StatusOK`。

### 3.5 适配器模式：把内部指标转成 Prometheus 指标

问题：
- 我们内部用 `model.Metric`（为了不与监控库耦合，report 模块也要用）
- Prometheus 要求实现它的 `Collector` 接口才能被抓取

解法：写一层薄适配器，两边都不用改。

```go
type reportCollector struct {
    snapshot func() *snapshot        // 用函数字段，减少依赖面
}

func (c *reportCollector) Describe(ch chan<- *prometheus.Desc) {}   // 故意什么都不发
func (c *reportCollector) Collect(ch chan<- prometheus.Metric) { ... }
```

**为什么 `Describe` 什么都不发？**

Prometheus 约定：`Describe` 不发送 Desc 的 Collector 被标记为 **unchecked**，
此时 `Collect` 可以发送任意指标而不报错。

因为我们的指标集是**动态的**——不同集群、不同采集器配置下产出完全不同
（禁用 pod 采集器就没有 pod 指标）。预声明 Desc 既不现实也没必要。
代价：失去注册期的重复检测，需自己保证指标名不重复。

### 3.6 label 顺序必须排序（100% 会踩的坑）

```go
keys := make([]string, 0, len(m.Labels))
for k := range m.Labels { keys = append(keys, sanitizeName(k)) }
sort.Strings(keys)                       // ← 必须先排序

values := make([]string, 0, len(keys))
for _, k := range keys { values = append(values, m.Labels[k]) }

desc := prometheus.NewDesc(name, m.Help, keys, nil)   // keys 作为 variableLabels
ch <- prometheus.MustNewConstMetric(desc, vt, m.Value, values...)
```

**map 遍历顺序是随机的**。不排序会导致同一个指标被判定为"label 维度不一致"，
抓取时报 duplicate/inconsistent 错误——**报错信息很不直观，极难排查**。

> ⚠️ 另一个坑：`NewDesc` 的第三个参数是 `variableLabels`。
> 传 `nil` 却传了 label 值，会触发 `inconsistent label cardinality` panic，
> 而 `Must` 语义的 panic 会让**整个 /metrics 抓取失败**。

### 3.7 `kubeeye_up`：监控系统的健康度也要被监控

```go
var up float64 = 1
if snap.err != nil { up = 0 }
ch <- prometheus.MustNewConstMetric(
    prometheus.NewDesc("kubeeye_up", "1=采集正常，0=最后一次采集失败", nil, nil),
    prometheus.GaugeValue, up)
```

没有它的后果：采集挂了表现为"指标全部消失"，
你**无法区分"集群空了"和"采集器坏了"**——而这两种情况的处理方式完全不同。

> 这是 SRE 的金科玉律：**监控系统的健康状态本身也要被监控**。
> 同理还有 `kubeeye_last_success_timestamp_seconds` 和 `kubeeye_collect_duration_seconds`。

### 3.8 私有 Registry 而不是全局

```go
reg := prometheus.NewRegistry()
reg.MustRegister(prometheus.NewGoCollector())
reg.MustRegister(prometheus.NewProcessCollector(prometheus.ProcessCollectorOpts{}))
```

`DefaultRegisterer` 是全局的，任何被引进来的库（client-go、数据库驱动）都会往里注册，
导致 `/metrics` 输出一堆你不关心的东西，还可能**名字冲突**。

`NewGoCollector()` / `NewProcessCollector()` 提供 Go 运行时指标
（GC、goroutine 数、内存分配）——排查"为什么 OOM / goroutine 暴涨"的第一手资料。

**`ErrorHandling: ContinueOnError` 必须设置**：
默认的 `HTTPErrorOnError` 会让**整个 /metrics 返回 500**，
一条坏指标就毁掉全部监控——在生产环境等于"监控全瞎"。

### 3.9 用 nil channel 关闭 select 分支

```go
var ticker *time.Ticker
if s.opts.Refresh > 0 { ticker = time.NewTicker(s.opts.Refresh) }

select {
case <-ctx.Done():     return s.shutdown(srv)
case <-tickerC(ticker): ...
}

func tickerC(t *time.Ticker) <-chan time.Time {
    if t == nil { return nil }     // nil channel → 永久阻塞 → 该分支永不就绪
    return t.C
}
```

`Refresh == 0`（不自动刷新）时的正确实现。**这是 Go 并发的经典技巧。**

---

## 四、动手验证

```bash
# 1. 起服务
go run ./cmd/kubeeye serve --listen :8080 --refresh 10s

# 2. 探针（另开终端）
curl -i localhost:8080/healthz      # 200 ok
curl -i localhost:8080/readyz       # 200 ready（首次采集成功后）

# 3. 报告
curl -s localhost:8080/api/v1/report | head -40

# 4. 指标
curl -s localhost:8080/metrics | grep kubeeye_ | head -30
curl -s localhost:8080/metrics | grep -c '^kubeeye_'

# 5. Go 运行时指标（排查 goroutine 泄漏用）
curl -s localhost:8080/metrics | grep -E '^go_(goroutines|memstats)'

# 6. 优雅退出：请求进行中按 Ctrl+C，观察 shutting down 日志
#    验证方法：起服务 → curl 一个慢请求 → 立即 Ctrl+C → 应等待完成后退出

# 7. pprof（排障时临时开启）
go run ./cmd/kubeeye serve --pprof
go tool pprof -http=:0 http://localhost:8080/debug/pprof/heap
curl localhost:8080/debug/pprof/goroutine?debug=1 | head -40
```

### 模拟 Prometheus 抓取配置

```yaml
# prometheus.yml
scrape_configs:
  - job_name: kubeeye
    scrape_interval: 30s
    static_configs:
      - targets: ['kubeeye.monitoring.svc:8080']
```

常用的几条告警规则（可直接用）：

```yaml
groups:
  - name: kubeeye
    rules:
      - alert: KubeEyeDown
        expr: kubeeye_up == 0
        for: 5m
        annotations:
          summary: "巡检采集失败超过 5 分钟，指标可能已过期"

      - alert: ClusterNodeNotReady
        expr: kubeeye_cluster_node_total - kubeeye_cluster_node_ready > 0
        for: 10m

      - alert: PodCrashLooping
        expr: kubeeye_pod_restarts_total > 20 and kubeeye_pod_ready_ratio < 1
        for: 15m
```

---

## 五、优化演进

**v2 方向**：

1. **响应写入前先序列化到 buffer** —— 见 ch09 的问题 4，
   避免"状态码已发出才发现序列化失败"
2. **加 `/api/v1/config`** —— 暴露最终生效的配置（含来源），排障价值极高
3. **加请求级超时中间件** —— 每个请求单独 `context.WithTimeout`，防止慢请求堆积
4. **加限流中间件** —— 用 `golang.org/x/time/rate` 保护 `/api/v1/report`
5. **暴露 OpenMetrics 的 `_created` 时间戳** —— 已开启 `EnableOpenMetrics`
6. **K8s ServiceMonitor** —— 用 Prometheus Operator 的 CRD 自动发现，不用手工改配置

---

## 六、验收标准

```bash
# 1. 四个端点全部可用
go run ./cmd/kubeeye serve --listen :18080 &
sleep 2
curl -s localhost:18080/healthz
curl -s localhost:18080/readyz
curl -s localhost:18080/api/v1/report | head -20
curl -s localhost:18080/metrics | grep kubeeye_up

# 2. 验证指标数量与 label 排序稳定（连抓两次应完全一致）
curl -s localhost:18080/metrics | grep '^kubeeye_' | sort > /tmp/m1
sleep 1
curl -s localhost:18080/metrics | grep '^kubeeye_' | sort > /tmp/m2
diff /tmp/m1 /tmp/m2 && echo "指标稳定 OK"

# 3. 优雅退出（Ctrl+C 应打印 shutting down 且无 error）
kill %1

# 4. pprof
go run ./cmd/kubeeye serve --pprof --listen :18081 &
curl -s localhost:18081/debug/pprof/goroutine?debug=1 | head -20
```

**自测问题**：

1. `healthz` 和 `readyz` 的区别？合并成一个会出什么事？
2. 优雅退出时为什么必须用 `context.Background()` 而不是传入的 ctx？
3. `Chain(mux, Recoverer, Logger)` 的顺序为什么不能反过来？
4. 为什么要包装 `ResponseWriter`？`Write` 方法为什么也要重写？
5. `Describe` 什么都不发，Prometheus 会怎么处理？我们为什么要这样做？
6. label 为什么要排序？不排序会报什么错？
7. `kubeeye_up` 这个指标存在的意义是什么？
8. 为什么用私有 Registry 而不是 `DefaultRegisterer`？
9. `ErrorHandling: ContinueOnError` 不设置会有什么后果？
10. 采集失败时为什么要保留旧缓存而不是清空？

---

## 七、本章速查

| 概念 | 要点 |
|---|---|
| liveness vs readiness | 失败=重启 vs 失败=摘流量；前者只判进程存活 |
| 优雅退出 | `Shutdown` 必须用**新的** context，否则在途请求被硬杀 |
| `http.ErrServerClosed` | 正常退出的哨兵错误，必须过滤 |
| 三道超时 | Read/Write/Idle，缺一个都可能被慢客户端拖死 |
| 中间件顺序 | Recoverer 最外、Logger 次外；`Chain` 倒序包裹 |
| 结构体嵌入 | 组合优于继承，只增强一个方法 |
| 适配器模式 | 内部 Metric ↔ prometheus.Collector，两边都不改 |
| unchecked collector | `Describe` 发空 → Collect 可发任意指标 |
| label 排序 | map 随机序 → 必须 `sort.Strings` 后传 variableLabels |
| `kubeeye_up` | 监控系统自身的健康度也要被监控 |
| 宁可旧不可断 | 采集失败保留旧缓存，避免 target down 误告警 |
| nil channel | 用来关闭 select 的定时分支 |

下一章 → [ch11 测试、性能剖析与开源贡献](ch11-测试性能与开源贡献.md)
