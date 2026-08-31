# Go 实战项目课程：从零构建 KubeEye

> 面向：有 Linux / K8s / 中间件背景、会 Python、Go 零基础的运维工程师
> 方法：以**一个完整项目**为主线，把所有知识点嵌进项目实现，而不是孤立讲语法
> 讲法：需求 → 设计思路 → 代码实现 → 优化演进 → 验收标准

---

## 一、项目是什么

**KubeEye**：一个面向 SRE 的 Kubernetes 集群巡检工具。

它做三件事：

```
采集（collector）  →  判定（checker）  →  输出（report / server）
   是什么               好不好              给人看 / 给机器看
```

- `kubeeye collect` —— 跑一次巡检，输出终端表格 / JSON / Markdown 报告
- `kubeeye serve` —— 常驻服务，暴露 `/metrics`（Prometheus）与 `/api/v1/report`
- `kubeeye rules` —— 列出内置采集器与规则
- `kubeeye version` —— 版本信息

**为什么选这个项目**（而不是 Todo List / 博客系统）：

1. **完全贴合你的工作**：巡检、告警、容量、故障处置，全是你天天在做的事
2. **天然覆盖所有核心知识点**：并发采集要 goroutine/channel、接集群要 client-go/接口、
   出报告要 io/JSON/反射、常驻要 HTTP/优雅退出/指标
3. **就是开源项目的缩小版**：KubeKey、Sealos、Project-Hami 的核心骨架和它同构
4. **可以无限生长**：做完 11 章后，你可以继续加 PVC 巡检、事件分析、Operator 模式……

---

## 二、目录结构（标准 Go 项目布局）

```
kubeeye/
├── cmd/                    # 每个可执行程序一个目录（Go 社区约定，不是随便定的）
│   └── kubeeye/main.go     #   只做：信号 → ctx → Execute
├── internal/               # 私有代码：外部模块无法 import（编译器强制的封装）
│   ├── cli/                #   命令行层
│   ├── config/             #   配置层
│   ├── errorsx/            #   错误体系
│   ├── logging/            #   日志
│   ├── model/              #   领域模型（跨层共享的数据结构）
│   ├── collector/          #   采集
│   ├── checker/            #   判定
│   ├── report/             #   渲染
│   ├── inspect/            #   编排
│   ├── server/             #   HTTP
│   └── k8s/                #   client-go 数据源（build tag 隔离）
├── pkg/                    # 可被外部 import 的公共代码
│   └── version/
├── chapters/               # 各章可运行的对照实验
├── configs/                # 配置文件样例
├── docs/                   # 文档
└── go.mod
```

**为什么要这么分**（每条都有实际代价，不是形式主义）：

| 目录 | 存在理由 |
|---|---|
| `cmd/` 与 `internal/` 分开 | 一个仓库可能有多个二进制（kubeeye / kubeeye-agent），且 `internal/` 由编译器保证不被外部依赖 |
| `internal/model` 单独一层 | collector / checker / report 三方共享类型，各自定义就要到处写转换代码 |
| `collector` 与 `checker` 分开 | 变化频率不同：采集随 K8s 版本变（年），规则随经验积累变（周） |
| `internal/k8s` 独立 | 把最重的依赖（client-go）关在一个笼子里，其余代码零 K8s 依赖 |

> 对照：`kubectl` 的 `cmd/` + `pkg/`、`controller-runtime` 的 `pkg/` 分层，都是同一套思路。
> 吃透这个布局，你打开任何云原生 Go 项目都不会迷路。

---

## 三、11 章地图

| 章 | 主题 | 核心知识点 | 对应代码 |
|---|---|---|---|
| [ch01](ch01-项目骨架与CLI入口.md) | 项目骨架与 CLI 入口 | 模块/包、main 的职责、signal→context、cobra、ldflags 注入版本 | `cmd/`、`pkg/version`、`internal/cli/` |
| [ch02](ch02-配置解析与错误体系.md) | 配置解析与错误体系 | struct tag、指针语义、time.Duration、errors.Join、反射读 env | `internal/config`、`internal/errorsx` |
| [ch03](ch03-结构体接口与采集器抽象.md) | 结构体、方法、接口与采集器抽象 | 值/指针接收者、接口隐式实现、依赖倒置、注册表、RWMutex | `internal/model`、`collector/{source,collector,node,pod}.go` |
| [ch04](ch04-并发编程.md) | 并发采集编排 | goroutine、channel、select、信号量限流、context 超时、部分成功 | `collector/runner.go`、`chapters/ch04` |
| [ch05](ch05-sync与并发安全.md) | sync 与并发安全 | WaitGroup、Once、Mutex、RWMutex、atomic、竞态检测 | `collector/registry.go`、`chapters/ch05` |
| [ch06](ch06-接入client-go.md) | 接入 client-go | build tag、kubeconfig 查找链、限流、Quantity、反腐层 | `internal/k8s/source.go` |
| [ch07](ch07-错误处理与panic-recover.md) | 错误处理与 panic/recover | %w 链、Is/As/Join、哨兵错误、recover 边界、命名返回值 | `internal/errorsx`、`collector/pool.go`、`chapters/ch07` |
| [ch08](ch08-泛型与规则引擎.md) | 泛型 worker pool 与规则引擎 | 泛型约束、函数适配器、init 注册、确定性排序 | `collector/pool.go`、`internal/checker/` |
| [ch09](ch09-io-json与反射渲染.md) | io 抽象、JSON 与反射渲染 | io.Reader/Writer、流式 Encoder/Decoder、tabwriter、反射 tag、`internal/report`、`internal/inspect` |
| [ch10](ch10-HTTP服务与Prometheus指标.md) | HTTP 服务与 Prometheus 指标 | net/http 路由增强、中间件链、优雅退出、适配器模式、指标设计 | `internal/server/` |
| [ch11](ch11-测试性能与开源贡献.md) | 测试、性能剖析与开源贡献 | 表驱动测试、Benchmark、pprof、逃逸分析、PR 流程 | `*_test.go`、`chapters/*` |

---

## 四、验收标准总表

每章结束都要能**独立做到**下面的事情（不是"看懂了"，是"做出来"）。

| 章 | 验收标准（全部要能独立完成） |
|---|---|
| ch01 | ① 从零 `go mod init` 建项目并引入 cobra；② 写出三级子命令；③ 用 `-ldflags` 注入版本号并验证；④ 说清 `main` 里 signal→ctx 的作用 |
| ch02 | ① 手写 yaml+env+flag 三级配置加载；② 让配置拼写错误在启动时报错；③ 一次性返回全部校验错误；④ 用反射给 20 个字段批量绑环境变量 |
| ch03 | ① 定义接口 + 两个实现并做编译期断言；② 用 mock 实现在没有集群的情况下开发；③ 说明为什么接口方法要少 |
| ch04 | ① 手写带并发上限的任务编排；② 用 context 实现"总超时 + 单任务超时"；③ 实现一个采集器挂了不影响其他的机制；④ 说清 goroutine 泄漏的两个来源 |
| ch05 | ① 用 Mutex/RWMutex/atomic 各解决一个实际问题并说明选型理由；② 找出并修复 WaitGroup 的误用；③ 用 `-race` 复现并修复一次数据竞争 |
| ch06 | ① 用 client-go 拉取 Node/Pod 并转换；② 用 build tag 隔离依赖并验证两种构建；③ 说清 client-go 限流默认值及调整理由 |
| ch07 | ① 实现带 Code/Op 的错误体系；② 用 `errors.Is/As` 穿透三层包装；③ 在正确位置写 recover 并验证进程不崩 |
| ch08 | ① 用泛型写一个可复用的任务池；② 用函数适配器模式把函数转成接口实现；③ 保证并发输出顺序稳定 |
| ch09 | ① 用 `io.Writer` 让同一份渲染逻辑支持终端/文件/HTTP；② 用 `json.Encoder` 流式输出；③ 用反射按 tag 渲染表格；④ 说明三处 `defer` 的执行顺序陷阱 |
| ch10 | ① 手写中间件链并说清顺序；② 实现优雅退出且验证在途请求不被杀；③ 把内部指标适配成 Prometheus 格式；④ 说明 healthz/readyz 的区别 |
| ch11 | ① 写出 5 个表驱动测试 + 1 个 benchmark；② 用 pprof 定位一个 CPU 或内存热点；③ 完成一次完整的开源 PR 流程 |

---

## 五、学习节奏

每章建议 **2~3 个晚上**（每晚 1.5h），按这个顺序推进：

```
① 读"设计思路"（不看代码，先自己设计）  → 15 min
② 手敲代码（不要复制！每写完一段就 go build）  → 60~90 min
③ 跑通"验收标准"里的每条命令             → 15 min
④ 故意改坏一处，观察现象                 → 15 min
⑤ 用自己的话回答"为什么这么写"           → 15 min
```

第 ④ 步不可省略。**没亲手制造过 bug，就不会真正理解那段代码在防什么。**

---

## 六、贯穿全项目的五条设计原则

这五条是你在读任何 Go 源码时的"通用钥匙"：

1. **面向接口编程，依赖倒置** —— 高层不依赖低层，二者都依赖抽象（`DataSource`）
2. **单一职责** —— 采集只管"是什么"，判定只管"好不好"（`collector` vs `checker`）
3. **显式优于隐式** —— 错误要返回、超时要传 ctx、配置错了要立即报错
4. **故障隔离** —— 一个组件崩了不能拖垮整体（recover + 部分成功）
5. **可观测优先** —— 每个关键路径都要能回答"发生了什么、耗时多少、为什么"

现在开始 → [ch01 项目骨架与 CLI 入口](ch01-项目骨架与CLI入口.md)
