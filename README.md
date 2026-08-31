# 运维工程师的 Go / 云原生 / SRE 进阶体系

> 面向：10 年运维经验、熟悉 Linux + K8s + 中间件、会 Python、Go 零基础
> 目标：能读懂 KubeKey / Sealos 源码，能为 Project-Hami 等云原生项目贡献代码

本仓库不是"教程集合"，而是**一套可执行的学习系统**：

- **一份路线图**（`docs/00-学习路线图.md`）—— 按二八定律切分，每块都标明"20% 核心 / 80% 拓展"
- **一门实战课**（`course/`）—— 11 章，围绕一个真实的 K8s 巡检工具 `kubeeye` 从零演进
- **一个可运行的项目**（本仓库）—— 每一章的代码都在仓库里，注释即讲义

学习的唯一 efficient 路径是"**边做边读**"：先跑通，再改坏，再读懂为什么。

---

## 一、最终能力目标与优先级

| 优先级 | 目标 | 判定标准（可验证） |
|---|---|---|
| P0 | **Go 语言精通** | 独立读懂 KubeKey/Sealos 源码；能向 Project-Hami 提交被合并的 PR |
| P1 | **大模型技术认知** | 能把大模型落地到运维自动化场景，并知道怎么评估与优化 |
| P2 | **SRE 体系深化** | 可观测性 / 网络 / 性能 / 中间件四条线都有"能讲清原理 + 能动手"的深度 |

> 所有内容都锚定云原生 / K8s 场景。**不学脱离目标的通用知识**——
> 比如"用 Go 写 Web 后台"不在范围内，但"用 Go 写 exporter / operator / CLI"在。

---

## 二、学习路线图（总览）

按**西蒙学习法**切分：每个模块 3~7 天，有明确输入、输出、检验标准；一次只攻一个。

```
阶段 0（1 周）  地基          Go 语法 + 工具链 + 项目骨架        → 能跑通 kubeeye
阶段 1（3 周）  核心主线 Go   类型/接口/并发/错误/工程化          → 独立完成 kubeeye 全部 11 章
阶段 2（4 周）  源码阅读      client-go → controller-runtime → KubeKey/Sealos
阶段 3（3 周）  开源贡献      Project-Hami / KubeKey：从 issue 到 PR 合并
阶段 4（并行）  SRE 深化      可观测性 + 网络 + 性能 + 中间件（边学边用在工作里）
阶段 5（并行）  大模型        RAG / Agent / 运维自动化落地（与阶段 2 之后并行）
```

### 二八定律总表（先看这张表，再决定学什么）

| 知识域 | 20% 核心内容（覆盖 80% 场景） | 80% 拓展内容（按需选学） |
|---|---|---|
| Go 语法 | 切片/map/struct/指针、方法、接口、error | 泛型进阶、unsafe、cgo |
| Go 并发 | goroutine + channel + context + sync.WaitGroup/Mutex | 内存模型细节、无锁算法、scheduler 源码 |
| Go 工程化 | go.mod、包组织、错误处理、测试、pprof | plugin、代码生成、go:linkname |
| 云原生 Go 库 | client-go（List/Watch/Informer）、controller-runtime | apiserver 聚合层、CRD 校验 webhook |
| 可观测性 | Prometheus 指标设计 + 日志结构化 + 三个黄金指标 | OpenTelemetry 全家桶、eBPF 深度追踪 |
| 网络 | TCP 状态机、kube-proxy/iptables/IPVS、CNI 转发路径 | XDP、eBPF 网络、Service Mesh 数据面 |
| 性能 | CPU/内存/IO 三板斧、火焰图、perf | 内核调度器调优、NUMA、io_uring |
| 中间件 | 主从/分片/持久化/慢查询（MySQL+Redis+Kafka） | 源码级调优、自研 Operator 运维中间件 |
| 大模型 | Prompt/RAG/Agent、向量库、成本与延迟优化 | 预训练、微调、推理引擎（vLLM） |

**使用原则**：先横向把每一行的"核心"全部过一遍（约 20% 时间），
再去纵向深挖某一行（按你当前工作痛点选）。不要在第 1 行就钻到 80% 那一列。

---

## 三、仓库导览（代码即教材）

```
kubeeye/
├── cmd/kubeeye/main.go             # ch01  入口：signal → ctx → Execute
├── internal/
│   ├── cli/                        # ch01  cobra 命令树、配置优先级、build tag 数据源工厂
│   ├── config/                     # ch02  配置解析：yaml + env(反射) + 校验(errors.Join)
│   ├── errorsx/                    # ch02  错误体系：Code/Op/Unwrap/Is/As
│   ├── model/                      # ch03  领域模型：反腐层、稳定 Key、单位约定
│   ├── collector/                  # ch03/04/08
│   │   ├── source.go               #       DataSource 接口 + mock 实现（依赖倒置）
│   │   ├── collector.go            #       Collector 接口 + Registry（RWMutex）
│   │   ├── node.go / pod.go        #       指标设计（label 维度、counter vs gauge、高基数）
│   │   ├── runner.go               # ch04  并发编排：信号量、channel 收集、部分成功
│   │   └── pool.go                 # ch08  泛型 worker pool + panic 隔离
│   ├── k8s/source.go               # ch06  client-go 实现（//go:build k8s）
│   ├── checker/                    # ch08  规则引擎：函数适配器、init 注册、确定性排序
│   ├── report/                     # ch09  io.Writer 抽象、流式 JSON、反射表格
│   ├── inspect/                    # ch09  编排层：采集→判定→汇总
│   └── server/                     # ch10  HTTP、中间件链、优雅退出、Prometheus 适配器
├── chapters/                       # 各章可运行的对照实验
├── course/                         # 课程正文（11 章）
├── docs/                           # 路线图与拓展路径
└── configs/config.yaml             # 带注释的配置样例
```

## 四、快速开始

```bash
# 0. 环境：Go 1.22+（本项目用 1.25 验证通过）
go version

# 1. 跑一次巡检（无需任何集群，用内置假数据）
go run ./cmd/kubeeye collect

# 2. 换输出格式 / 落盘 / 接入 CI 门禁
go run ./cmd/kubeeye collect --format json   --out report.json
go run ./cmd/kubeeye collect --format markdown --out report.md
go run ./cmd/kubeeye collect --fail-on critical      # 有 critical 就返回非 0 退出码

# 3. 看看有哪些采集器和规则
go run ./cmd/kubeeye rules

# 4. 起常驻服务，用 Prometheus 抓指标
go run ./cmd/kubeeye serve --listen :8080
curl localhost:8080/healthz
curl localhost:8080/metrics | grep kubeeye_
curl localhost:8080/api/v1/report | head -40

# 5. 跑测试（第 11 章会讲怎么写）
go test ./...
go test -bench=. -benchmem ./internal/checker/

# 6. 各章对照实验
go run ./chapters/ch04-concurrency   # goroutine 泄漏、nil channel、context 传播
go run ./chapters/ch05-sync          # 竞态、WaitGroup 陷阱、Once、RWMutex
go run ./chapters/ch07-errors        # 错误链、Join、recover 边界、命名返回值
go run ./chapters/ch08-iojson        # Reader/Writer 组合、流式 JSON、Scanner 长行陷阱
go run ./chapters/ch09-generics      # 泛型约束、反射 CanSet

# 7. 连接真实集群（第 6 章）
go build -tags k8s -o bin/kubeeye ./cmd/kubeeye
./bin/kubeeye collect --mode k8s
```

## 五、怎么学这套课程（西蒙学习法落地）

每个章节按同一节奏推进，**不要跳步**：

1. **预习 15 分钟**：读该章的"设计思路"，不看代码，先自己想"如果是我会怎么设计"
2. **实现 60~90 分钟**：照着代码敲一遍（**手敲，不要复制**），每写一段就 `go build`
3. **验证 15 分钟**：跑通该章验收标准里的每一条命令
4. **破坏 15 分钟**：故意改坏一处（把 `defer` 去掉、把容量预分配删掉、把 recover 删掉），观察现象
5. **复盘 15 分钟**：用自己的话回答"为什么这么写 / 不这么写会怎样"，写进你的笔记

第 4 步是整套方法的关键——**你没亲手制造过 bug，就不会真正理解那段代码在防什么**。

## 六、文档索引

| 文档 | 内容 |
|---|---|
| [`docs/00-学习路线图.md`](docs/00-学习路线图.md) | 分阶段详细路线图：周期、核心内容、验收标准、常见坑 |
| [`course/README.md`](course/README.md) | Go 实战课程总纲：项目介绍、目录结构、11 章地图、验收标准总表 |
| [`course/ch01-项目骨架与CLI入口.md`](course/ch01-项目骨架与CLI入口.md) 起 | 逐章正文（设计思路 → 代码实现 → 优化演进 → 验收标准） |
| [`docs/20-大模型技术路径.md`](docs/20-大模型技术路径.md) | P1：大模型技术认知与运维落地 |
| [`docs/21-SRE体系深化.md`](docs/21-SRE体系深化.md) | P2：可观测性 / 网络 / 性能 / 中间件四条线 |

## 七、一条重要的学习建议

你的优势是**十年运维经验**：你知道 NotReady 节点意味着什么、知道 CrashLoop 该怎么查、
知道 APIServer 被打挂有多严重。这些是纯程序员学不会的东西。

学 Go 时请**始终把运维经验翻译成代码约束**：

| 你的运维经验 | 代码里的体现 |
|---|---|
| APIServer 会被打挂 | `collect.concurrency` 限流 + client-go QPS/Burst |
| 节点磁盘满了会驱逐 Pod | `node-disk-pressure` 规则 + Advice |
| 报告要能和昨天对比 | Finding 的稳定 Key + `sort.SliceStable` |
| 半夜排障要快 | 部分成功策略（一个采集器挂了照样出报告） |
| 改了配置没生效 | `dec.KnownFields(true)` 让拼写错误立刻报错 |

**这样的代码才是有灵魂的代码，也是开源项目愿意接受的 PR。**
