# ch09 io 抽象、JSON 与反射渲染

> 对应代码：`internal/report/{report,table}.go`、`internal/inspect/inspect.go`、`internal/cli/collect.go`、`chapters/ch08-iojson/`
> 知识点：`io.Reader/Writer` 抽象、`json.Encoder/Decoder` 流式、`text/template`、`text/tabwriter`、反射按 tag 渲染、编排层

---

## 一、需求

同一份报告要能输出到：
- 终端（人看）
- 文件（存档 / 发周报）
- HTTP 响应（`/api/v1/report`）
- 测试里的 buffer（断言内容）

三种格式：终端表格 / JSON / Markdown。

**关键约束**：加一种输出目标或格式时，不能改渲染逻辑本身。

---

## 二、设计思路

### 2.1 核心抽象：Formatter + io.Writer

```go
type Formatter interface {
    Format(w io.Writer, r *model.Report) error
}
```

`io.Writer` 是 Go 最通用的抽象之一，所有这些都实现了它：

| 实现 | 用途 |
|---|---|
| `os.Stdout` | 打终端 |
| `os.File` | 写文件 |
| `bytes.Buffer` | 单测断言 |
| `http.ResponseWriter` | HTTP 响应体 |
| `bufio.Writer` | 缓冲（装饰器） |
| `gzip.Writer` | 压缩（装饰器） |
| `io.MultiWriter` | 一次写多处 |
| `io.Discard` | /dev/null |

**一个接口吃下所有场景**——这就是"小接口 + 组合"的威力。

### 2.2 流式 vs 一次性

```go
// ❌ 一次性：先把整个对象序列化成 []byte，再写出
b, _ := json.Marshal(rep)
w.Write(b)

// ✅ 流式：边序列化边写
enc := json.NewEncoder(w)
enc.Encode(rep)
```

- `json.Marshal` 会生成一份**完整的内存副本**。报告里有 5000 条 Finding 时，
  就是 5000 条数据的额外内存峰值
- `json.Encoder` 是流式的，内存占用**常数级**

> 经验：**小对象/配置 → `Unmarshal`；大对象/HTTP 响应 → `Encoder`/`Decoder`**。
> 反过来 `Decoder` 也是同理——`chapters/ch08` 里有逐个解析 JSON 对象流的例子。

两个实用选项：

```go
enc.SetIndent("", "  ")
enc.SetEscapeHTML(false)   // 默认会把 < > & 转成 \u003c，日志消息里有 <nil> 时极难读
```

### 2.3 反射渲染：什么时候值得用？

需求：`NodeFact` / `PodFact` 各有十几个字段，手工写表头 + 每行取值要 30 行，
而且**新增字段时必须记得同步改两处**，否则就漏列。

解法：靠结构体 tag 声明列，反射自动读取：

```go
Name             string `json:"name" report:"NAME"`
CPUCapacityMilli int64  `json:"cpuCapacityMilli" report:"CPU_CAP(core)"`
MemCapacityBytes int64  `json:"memCapacityBytes" report:"MEM_CAP(GiB)"`
CreatedAt        time.Time `json:"createdAt" report:"AGE"`
```

**为什么这里值得用反射？**
1. **低频** —— 一次巡检调用十几次，不是热路径
2. **通用** —— `NodeFact`/`PodFact`/未来的 `PVCFact` 全都能用
3. **元驱动** —— 列定义就在字段旁边，不会"忘记同步"

> 反射的正确用法：**用编译期的灵活性换取元数据的集中管理**。

### 2.4 单位写在 tag 里的取舍

`report:"MEM_CAP(GiB)"` —— 解析器把括号内的部分当单位：

```go
name, unit := splitUnit(raw)   // "MEM_CAP(GiB)" → ("MEM_CAP", "GiB")
```

- **好处**：字段语义 + 展示单位在同一处声明，永远不会不同步
- **代价**：tag 承担了展示职责（略微越界）
- **结论**：对内部工具来说这个权衡是划算的；对外 SDK 则应该用独立的元数据配置

---

## 三、代码实现要点

### 3.1 反射渲染的三个坑

**坑 1：`time.Time` 必须用 `Type()` 精确比对**

```go
if v.Type() == reflect.TypeOf(time.Time{}) {
    t := v.Interface().(time.Time)
    return humanDuration(time.Since(t))
}
switch v.Kind() { ... }
```

`time.Time` 的 `Kind()` 是 `Struct`，
如果只用 `switch v.Kind()`，它会被当成普通 struct 走"复杂类型"分支。

**坑 2：`CanInterface()` 检查**

未导出字段调用 `Interface()` 会 **panic**。
必须先检查 `v.CanInterface()`（等价于 `CanSet` 的读版本）。

**坑 3：`columnsOf` 只解析一次**

```go
cols := columnsOf(elem.Type())     // 每张表一次
for i := 0; i < rv.Len(); i++ {
    for _, c := range cols { ... } // 每行复用
}
```

`reflect.Type.Field(i).Tag` 的解析是字符串操作，放在行循环里是纯粹的浪费。

### 3.2 tabwriter 必须 Flush

```go
tw := tabwriter.NewWriter(w, 0, 2, 2, ' ', 0)
defer tw.Flush()      // 不 Flush 会丢失最后几列
```

`tabwriter` 内部有缓冲。**这是用过 tabwriter 的人都踩过的坑**。

> `kubectl get` 的输出就是 tabwriter 渲染的（`k8s.io/cli-runtime` 的 printers）。

### 3.3 模板预解析 + `template.Must`

```go
var mdTemplate = template.Must(template.New("report").Funcs(template.FuncMap{
    "dur": func(d time.Duration) string { return d.Round(time.Millisecond).String() },
    "pct": func(a, b int) string { ... },
}).Parse(mdRaw))
```

两个要点：

1. **预解析**：`Parse` 涉及词法/语法分析，每次请求都解析是纯浪费。
   在 `serve` 模式下每秒都在跑，这个开销很可观
2. **`template.Must` 失败时 panic 是合理的**：模板是编译期就写死的字符串，
   如果它有问题说明代码有 bug，进程根本不该启动（**fail fast**）

> ⚠️ **模板函数签名必须精确匹配**：
> `"dur": func(d int64)` 配 `time.Duration` 字段会在运行时报 `wrong type for value`，
> 而**编译期不报错**——这个坑很隐蔽。

### 3.4 rune 截断，不是 byte 截断

```go
func truncate(s string, max int) string {
    runes := []rune(s)          // ← 转 rune 再截
    if len(runes) <= max { return s }
    return string(runes[:max]) + "..."
}
```

`s[:60]` 对中文会**切断 UTF-8 字节序列**，产生乱码（如 `优\xe7\xa1`）。
`len(string)` 返回的是**字节数**，不是字符数——处理多字节字符时的必修课。

### 3.5 编排层：为什么要有 inspect 包？

```
collect（一次性）  ─┐
                   ├─→ inspect.Inspector.Run(ctx) ─→ *model.Report
serve（周期性）    ─┘
```

如果把组装逻辑写在 cli 里，`serve` 就得复制一遍。
两份代码会慢慢分叉，最后变成"命令行跑出来的和 API 返回的不一样"——
**这是真实项目里最常见的腐化路径之一**。

### 3.6 参数对象模式

```go
type Dependencies struct {
    Source      collector.DataSource
    Collectors  []collector.Collector
    CheckOpts   checker.Options
    Concurrency int
    Timeout     time.Duration
    ClusterName string
    Namespaces  []string
    Logger      *slog.Logger
}
```

为什么不用函数传 8 个参数？
`New(src, cs, opts, 4, 30*time.Second, "", nil)` 根本没法读，
而且**极易把两个相邻的 `time.Duration` 传反**（编译器查不出来）。

### 3.7 每个 IO 阶段的独立超时预算

```go
func (i *Inspector) fetchFact(ctx context.Context) (*model.Fact, error) {
    ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
    defer cancel()
    ...
}
```

采集阶段已经耗时，如果这里复用同一个 deadline，
就会拿到一个"即将过期"的 ctx，白白浪费一次已经付出的工作。

> 经验：**每个独立 IO 阶段都应有自己的超时预算**。

---

## 四、优化演进

**当前已知问题（也是你的练习）**：

1. **重复 IO**：`fetchFact` 与采集器各拉了一次数据。
   优化：让采集器把 Fact 也放进 `Result`，由 `Inspector` 合并
2. **表格只显示前 20 行 Pod**：大集群不够用 → 加 `--pod-limit` 参数
3. **Markdown 模板硬编码**：改成可配置模板路径，让团队能自定义报告格式
4. **`handleReport` 的响应写入问题**：

```go
// 现状（有问题）
enc := json.NewEncoder(w)      // w 是 ResponseWriter
enc.Encode(snap.report)        // 失败时状态码已经发出去了

// 正确做法：先序列化到 buffer，成功后再写响应
var buf bytes.Buffer
if err := json.NewEncoder(&buf).Encode(rep); err != nil {
    http.Error(w, err.Error(), 500)   // 此时状态码还没发
    return
}
w.Write(buf.Bytes())
```

**原因**：HTTP 协议的硬约束是 **header 先于 body 发送**。
一旦开始写 body，`http.Error` 就改不了状态码了，只会追加文本到 body 里。

---

## 五、验收标准

```bash
# 1. 三种格式都要能出
go run ./cmd/kubeeye collect --format table
go run ./cmd/kubeeye collect --format json     | head -30
go run ./cmd/kubeeye collect --format markdown | head -40

# 2. io.Writer 抽象：同一逻辑写文件
go run ./cmd/kubeeye collect --format markdown --out /tmp/report.md && head -20 /tmp/report.md
#    验证 bufio 的 Flush：文件不能是 0 字节

# 3. 验证单位换算（内存列应该是 GiB / Mi，不是原始字节）
go run ./cmd/kubeeye collect --format table | head -20

# 4. 反射生效：给 NodeFact 加一个带 report tag 的字段，表格应自动多一列
#    （改 internal/model/model.go 试一下，再改回来）

# 5. io 与 JSON 对照实验
go run ./chapters/ch08-iojson

# 6. 验证 JSON 流式（大报告内存占用）
go run ./cmd/kubeeye collect --format json --mock-pods 20000 --out /tmp/big.json
ls -lh /tmp/big.json
```

**自测问题**：

1. `json.Encoder` 和 `json.Marshal` 的内存差别是什么？什么时候该用哪个？
2. `tabwriter` 忘了 `Flush()` 会发生什么？
3. 反射渲染时，`time.Time` 为什么必须用 `Type()` 比对而不是 `Kind()`？
4. 为什么 `columnsOf` 要放在行循环外面？
5. `s[:60]` 截断中文会出什么问题？怎么修？
6. HTTP 响应里"先写 body 后报错"为什么改不了状态码？怎么修？
7. 为什么 `fetchFact` 要单独设 15s 超时，而不是复用外层 ctx？
8. `internal/inspect` 这一层存在的意义是什么？

---

## 六、本章速查

| 概念 | 要点 |
|---|---|
| `io.Writer` | 一个接口吃下终端/文件/HTTP/测试/压缩/多路输出 |
| `json.Encoder` | 流式，常数内存；`SetEscapeHTML(false)` 提升可读性 |
| `json.Decoder` | 流式解析大数组/对象流；`DisallowUnknownFields()` 严格模式 |
| `template.Must` | 预解析 + fail fast |
| 模板函数签名 | 必须精确匹配，`time.Duration` ≠ `int64` |
| `tabwriter` | 自动列宽；**必须 Flush** |
| 反射 `Type()` vs `Kind()` | 具名类型（time.Time）必须用 Type 比对 |
| `CanInterface()` | 读未导出字段会 panic，先检查 |
| rune 截断 | `len(string)` 是字节数 |
| 参数对象 | 参数多时用 struct，避免同类型参数传反 |
| 独立超时预算 | 每个 IO 阶段单独设超时 |

下一章 → [ch10 HTTP 服务与 Prometheus 指标](ch10-HTTP服务与Prometheus指标.md)
