# ch01 项目骨架与 CLI 入口

> 对应代码：`cmd/kubeeye/main.go`、`pkg/version/version.go`、`internal/logging/`、`internal/cli/`
> 知识点：模块与包、`main` 的职责边界、`signal → context`、cobra 命令树、ldflags 注入版本、结构化日志

---

## 一、需求

我们要做一个命令行工具 `kubeeye`。第一版需求极简：

```
$ kubeeye collect          # 跑一次巡检
$ kubeeye serve            # 起常驻服务
$ kubeeye rules            # 列出内置规则
$ kubeeye version          # 输出版本
$ kubeeye --help           # 看帮助
```

**运维视角的额外要求**（这些才是关键，也决定代码怎么写）：

1. `Ctrl+C` 要能干净退出，不能留下半截文件或僵住的 goroutine
2. 在 K8s 里跑时，`kubectl delete pod` 发的 `SIGTERM` 要能优雅退出
3. 出问题时第一句话是"你跑的是哪个版本" —— 版本必须能自证来源
4. 日志要能被 Loki/ELK 按字段聚合，不能是一坨拼好的字符串

---

## 二、设计思路

### 2.1 main 应该有多薄？

**结论：`main` 只做三件事 —— 收信号、转 context、调 Execute。**

```go
func main() {
    ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
    defer stop()
    if err := cli.Execute(ctx); err != nil {
        os.Exit(1)
    }
}
```

为什么？

- `main` 包**无法被 import**，写在里面的逻辑不能被测试覆盖
- 业务逻辑下沉到 `internal/` 后可以随意重构，入口不动
- `kubectl`、`kubelet`、KubeKey 的 `cmd/` 都是这个结构 —— 你先把套路记住，后面读源码会不断印证

### 2.2 为什么是 signal → context，而不是 signal → channel？

自己监听 channel 的写法：

```go
ch := make(chan os.Signal, 1)
signal.Notify(ch, syscall.SIGTERM)
go func() { <-ch; doCleanup() }()   // 只在这一处生效
```

问题：**退出通知不能自动传给下游**。
HTTP 请求、client-go 的 List、goroutine 里的 `for-select` 都收不到通知，
你得在每一层手动传递——漏一处就是一次 goroutine 泄漏。

`signal.NotifyContext` 把信号变成 `ctx.Done()`，
而 `ctx` 是全链路传递的：一处取消，所有下游同时感知。

> `defer stop()` 不能漏。不调用它，第二次 `SIGTERM` 会被继续忽略，
> 进程无法被强杀，在 K8s 里表现为 Pod 一直卡在 `Terminating`。

### 2.3 版本号为什么要"注入"而不是"写死"？

写死版本号 = 每次发版都要改源码 = 迟早忘记改 = 线上跑的是什么版本说不清。

正解：包级 `var` + 链接期 `-ldflags -X` 覆盖。

```go
// pkg/version/version.go
var (
    Version = "dev"
    Commit  = "none"
)
```

```makefile
go build -ldflags "-X github.com/ops/kubeeye/pkg/version.Version=$(VERSION)" ./cmd/kubeeye
```

**为什么必须是 `var` 不能是 `const`？** 常量会被编译器内联，链接期改不了。

**为什么路径是"包路径.变量名"？** `-X` 改的是**符号**，Go 的符号名就是这个全限定名。
KubeKey / Sealos 的 Makefile 里那串 `-ldflags` 就是在干这件事——现在你不仅能照抄，还知道它在改什么。

`debug.ReadBuildInfo()` 是兜底：即使忘了传 `-ldflags`，也能从二进制里读出 `vcs.revision`。
其中 `vcs.modified=true` 特别有用——它解释了"版本号对得上但行为对不上"这类诡异问题。

### 2.4 日志：结构化是刚需

```go
// ❌ 无法聚合，只能靠正则硬拆
log.Printf("node %s is not ready, cpu=%f", name, cpu)

// ✅ 可直接按 node / cpu_usage 过滤与聚合
slog.Warn("node not ready", "node", name, "cpu_usage", cpu)
```

`slog`（Go 1.21 进标准库）两个 Handler：
- `JSONHandler` —— **生产环境唯一正确选择**（进 ELK/Loki）
- `TextHandler` —— 本地调试

两者都实现 `slog.Handler` 接口，这就是面向接口带来的可替换性。

---

## 三、代码实现

### 3.1 目录与模块

```bash
mkdir kubeeye && cd kubeeye
go mod init github.com/ops/kubeeye
```

`go.mod` 里 `go 1.25` 是**语言版本声明**，不是"要求装 1.25"。
它决定编译器启用哪些语言特性（比如 1.22 才有的"循环变量每次迭代新建"语义）。

### 3.2 命令树

```go
// internal/cli/root.go
root := &cobra.Command{
    Use:   "kubeeye",
    Short: "KubeEye —— 面向 SRE 的 Kubernetes 集群巡检工具",
    SilenceUsage:  true,   // 运行时错误不要打几十行 usage，把真正的错误淹没
    SilenceErrors: true,   // 错误交给上层统一打印（才能带上错误分类）
    PersistentPreRunE: func(cmd *cobra.Command, args []string) error {
        return a.init(cmd)  // 加载配置 + 初始化日志
    },
}
root.AddCommand(newCollectCmd(a), newServeCmd(a), newRulesCmd(), newVersionCmd())
root.ExecuteContext(ctx)   // 把 ctx 传进去，所有子命令自动支持取消
```

三个容易忽略的点：

1. **`PersistentPreRunE` 是配置加载的标准位置**。它在任何子命令的 `RunE` 之前执行，
   返回 error 会中断命令。配置、日志、连接池这类"全局初始化"都放这里。
2. **用 `RunE` 而不是 `Run`**。`Run` 里遇到错误只能 `os.Exit` 或打日志，破坏了可测试性。
3. **`SilenceUsage` 一定要开**。默认行为是"任何错误都打印 usage"，
   真正的错误信息会被淹没在几十行帮助里——这是 cobra 新手最常见的体验灾难。

### 3.3 配置优先级：命令行最高

```
内置默认值 < 配置文件 < 环境变量 < 命令行 flag
```

判断"用户有没有显式传这个 flag"必须用 `flags.Changed()`，不能判断值非空：

```go
if flags.Changed("log-level") {      // ✅
    v, _ := flags.GetString("log-level")
    cfg.Log.Level = v
}
// if logLevel != "" { cfg.Log.Level = logLevel }   // ❌ flag 零值会覆盖掉配置文件的正确值
```

不这样做，就会出现"我在 yaml 里配的 log-level 怎么没生效"。

### 3.4 错误分类驱动的用户提示

```go
switch errorsx.CodeOf(err) {
case errorsx.CodeUsage:
    fmt.Fprintln(os.Stderr, "hint: 这是用法错误，执行 --help 查看正确用法")
case errorsx.CodeSource:
    fmt.Fprintln(os.Stderr, "hint: 无法获取集群数据，检查 kubeconfig 与网络连通性")
}
```

报错的同时告诉用户"下一步干什么"——这是从 `kubectl` 学来的体验设计。
背后要求：错误必须**带分类**（ch02 会实现）。

---

## 四、优化演进

**v1（本仓库的实现）**：手工 `net.Listen` + `srv.Serve`，`errgroup` 管理生命周期。

**v2 可以改进的点**（留作练习）：

1. **命令注册改成 `init()` 自动注册** —— 现在 `AddCommand` 是显式列举，
   加插件式命令时要改 `Execute`。改成注册表后，`internal/k8s` 那类扩展包可以自己注册进来。
   （ch08 的 `checker.Register` 就是这个模式，可以照搬。）
2. **加 `--profile` 开关** —— 直接在 CLI 层开启 CPU/内存 profile 并落盘，排障时不用改代码。
3. **加 shell 补全** —— `kubeeye completion bash`，生产 CLI 的标配。

---

## 五、验收标准

```bash
# 1. 从零建项目并引入 cobra
mkdir /tmp/demo && cd /tmp/demo && go mod init demo
go get github.com/spf13/cobra@v1.8.1

# 2. 跑通命令树
go run ./cmd/kubeeye --help
go run ./cmd/kubeeye rules
go run ./cmd/kubeeye version

# 3. 验证 ldflags 注入
go build -ldflags "-X github.com/ops/kubeeye/pkg/version.Version=v1.2.3" -o /tmp/kubeeye ./cmd/kubeeye
/tmp/kubeeye version          # 应显示 v1.2.3

# 4. 验证 Ctrl+C 优雅退出（应打印 shutting down 后退出，无报错）
go run ./cmd/kubeeye serve --listen :18080
#   另开终端：curl localhost:18080/healthz ，然后 Ctrl+C

# 5. 验证结构化日志
go run ./cmd/kubeeye collect --log-level debug 2>&1 | head -5
#   应看到 level=INFO msg="collect finished" result="..." 这样的 key=value 格式
```

**自测问题**（不查代码回答）：

1. `defer stop()` 漏掉会有什么现象？在 K8s 里表现成什么？
2. 为什么 `-ldflags -X` 只能改 `var` 不能改 `const`？
3. 为什么要 `SilenceUsage: true`？
4. 判断用户是否传了 flag，为什么必须用 `Changed()` 而不是判断值？
5. `ExecuteContext(ctx)` 传进去的 ctx 最终被谁用到了？（提示：看 `newServeCmd`）

---

## 六、本章速查

| 概念 | 要点 |
|---|---|
| `signal.NotifyContext` | 信号 → ctx 取消，全链路传递；必须 `defer stop()` |
| `SIGTERM` vs `SIGKILL` | TERM 可捕获（优雅退出），KILL 不可捕获（直接死） |
| `-ldflags -X` | 链接期改包级 `var`，路径是全限定包名.变量名 |
| `debug.ReadBuildInfo` | 读二进制里的 vcs 元数据，版本号的免费兜底 |
| `slog` | JSONHandler 生产 / TextHandler 调试，日志必须结构化 |
| `PersistentPreRunE` | cobra 的全局初始化钩子，返回 error 会中断命令 |
| `flags.Changed()` | 判断"用户是否显式传值"，配置优先级的关键 |

下一章 → [ch02 配置解析与错误体系](ch02-配置解析与错误体系.md)
