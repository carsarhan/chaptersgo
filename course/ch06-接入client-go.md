# ch06 接入 client-go：真实集群数据源

> 对应代码：`internal/k8s/source.go`（`//go:build k8s`）、`internal/cli/source_k8s.go`、`internal/cli/source_default.go`
> 知识点：build tag 条件编译、kubeconfig 查找链、client-go 限流、`resource.Quantity`、反腐层落地、OwnerReference 解析

---

## 一、需求

让 `kubeeye` 能连真实集群。但有个约束：

> **默认构建不应该引入 client-go。**

原因：client-go 及其传递依赖有上百个包、几十 MB 源码，
`go mod download` 和首次编译都很慢，而在没有集群的机器上做练习时完全用不到。

---

## 二、设计思路

### 2.1 用 build tag 隔离依赖

```go
//go:build k8s

package k8s
```

配合两个同名同签名的工厂函数：

```
internal/cli/source_default.go   //go:build !k8s   → 只有 mock
internal/cli/source_k8s.go       //go:build k8s    → mock + 真实集群
```

效果：

| 构建方式 | 编译哪些文件 | 是否需要 client-go |
|---|---|---|
| `go build ./...` | source_default.go | ❌ 不链接 |
| `go build -tags k8s ./...` | source_k8s.go + internal/k8s | ✅ 需要 |

> 文件名后缀（`xxx_linux.go`）只是 build tag 的语法糖。
> K8s 源码里大量使用：`pkg/kubelet/...` 下的 `_linux.go`/`_windows.go`、
> `vendor/k8s.io/utils/...` 里的 `_cgo.go`/`_nocgo.go`。

**铁律：所有分支必须提供同名同签名的符号**，否则链接期报 `undefined`。
防漂移的办法：在 CI 里 `make build-all` 把每种 tag 组合都编一遍（本仓库 Makefile 已提供）。

### 2.2 为什么持有 `kubernetes.Interface` 而不是 `*kubernetes.Clientset`？

```go
type Source struct {
    client kubernetes.Interface     // 接口，不是具体类型
}
```

为了**可测试性**：单测里可以传 `k8s.io/client-go/kubernetes/fake` 的 `*fake.Clientset`，
不用真的连集群。所有成熟的 K8s 项目都遵守这个约定。

### 2.3 kubeconfig 查找链

```go
rules := clientcmd.NewDefaultClientConfigLoadingRules()
if kubeconfig != "" { rules.ExplicitPath = kubeconfig }
overrides := &clientcmd.ConfigOverrides{}
if kubeContext != "" { overrides.CurrentContext = kubeContext }
cfg, err := clientcmd.NewNonInteractiveDeferredLoadingClientConfig(rules, overrides).ClientConfig()
```

默认查找顺序（与 `kubectl` **完全一致**）：

```
1. --kubeconfig 指定
2. $KUBECONFIG（多个文件用 : 分隔）
3. ~/.kube/config
4. in-cluster 配置（Pod 里的 ServiceAccount）
```

**第 4 点是云原生的精髓**：同一个二进制，在笔记本上读 `~/.kube/config`，
部署进集群后自动用 Pod 的 SA 认证，**无需改一行代码**。

### 2.4 限流必须调，但不能乱调

```go
cfg.QPS = 20      // 默认 5
cfg.Burst = 40    // 默认 10
```

**不调的后果**：List 几百个 Pod 会触发大量限流等待，表现为"工具莫名其妙很慢"。

**调太高的后果**：APIServer 是整个集群共享的关键组件，打挂它等于制造一次 P0 故障。

> 20/40 是常见的稳妥值。真实生产环境请按集群规模与并发采集器数量换算。

---

## 三、代码实现要点

### 3.1 Quantity 必须用官方转换方法

```go
CPUCapacityMilli: n.Status.Capacity.Cpu().MilliValue(),
MemCapacityBytes: n.Status.Capacity.Memory().Value(),
AllocatablePods:  n.Status.Allocatable.Pods().Value(),
```

`Quantity` 的字符串可能是 `"4"`、`"1500m"`、`"0.5"`、`"1Gi"` 等多种写法。
自己解析等于重新实现 K8s 的量纲逻辑，**而且极易漏掉 Ki/Mi/Gi 后缀**。

`MilliValue()` / `Value()` 是官方提供的无损转换，必须用它们。

### 3.2 用下标遍历，避免拷贝大对象

```go
// ✅ 用下标 + 取地址
for i := range list.Items {
    n := &list.Items[i]
    ...
}

// ❌ range 的拷贝版本会复制整个 Node 对象（几百个字段，数 KB）
for _, n := range list.Items { ... }
```

500 个节点就是几 MB 的无谓拷贝。**这是 Go 性能优化里最常见的"免费午餐"。**

### 3.3 反腐层：所有 K8s 概念在边界翻译

```go
func convertPod(p *corev1.Pod) model.PodFact {
    f := model.PodFact{
        Namespace: p.Namespace,
        Phase:     string(p.Status.Phase),
        ...
    }
    f.Owner = resolveOwner(p)
    // 重启次数要**累加所有容器**
    for _, cs := range p.Status.ContainerStatuses {
        f.Restarts += cs.RestartCount
        if cs.Ready { f.ReadyContainers++ }
    }
    // requests 也要累加所有容器
    for _, c := range p.Spec.Containers {
        f.CPURequestMilli += c.Resources.Requests.Cpu().MilliValue()
        f.MemRequestBytes += c.Resources.Requests.Memory().Value()
    }
    return f
}
```

三个容易错的点：

1. **重启次数在 `ContainerStatuses` 里，不在 Pod 级别** —— 多容器必须累加。
   很多新手只取 `[0]` 就漏了数据
2. **requests 也要累加所有容器**，不是只算主容器
3. **OwnerReference 要上溯到 Deployment**：

```go
func resolveOwner(p *corev1.Pod) string {
    if len(p.OwnerReferences) == 0 { return "" }   // 裸 Pod
    ref := p.OwnerReferences[0]
    if ref.Kind == "ReplicaSet" {
        // ReplicaSet 名 = <Deployment名>-<随机hash>
        if i := strings.LastIndex(ref.Name, "-"); i > 0 {
            return "Deployment/" + ref.Name[:i]
        }
    }
    return ref.Kind + "/" + ref.Name
}
```

为什么跳过 ReplicaSet 直接报 Deployment？
因为 `nginx-7d8b49557c` 这种名字对人毫无意义，
值班同学需要知道的是"**去改哪个 Deployment**"。

但注意：严格做法应该再 Get 一次 ReplicaSet 读它的 OwnerReference，
那会在 5000 个 Pod 时多 5000 次 API 调用（会被限流）。
**这里用命名约定换取性能**——关键是把它写清楚，并且知道什么情况下会失效。

### 3.4 节点角色的兼容性处理

```go
case strings.HasPrefix(k, "node-role.kubernetes.io/control-plane"),   // 1.24+
     strings.HasPrefix(k, "node-role.kubernetes.io/master"):          // 旧版，已废弃
    roles = append(roles, "control-plane")
```

K8s 没有"节点角色"这个字段，它是**社区约定**。
处理兼容性的正确姿势：**新旧都认，但优先新**。

### 3.5 无法完成用户明确要求时，必须失败不能降级

```go
// source_default.go
case "k8s":
    return nil, errorsx.New(errorsx.CodeUsage, "cli.source",
        "当前二进制未编译 k8s 数据源；请执行：go get k8s.io/client-go@v0.31.2 && go build -tags k8s ./cmd/kubeeye")
```

用户明确要求 `--mode k8s`，如果静默降级成 mock，
会导致"我看了一眼报告觉得集群很健康"这种**严重后果**。

---

## 四、动手：接入真实集群

```bash
# 1. 引入依赖（版本要与集群版本大致匹配）
go get k8s.io/client-go@v0.31.2 k8s.io/api@v0.31.2 k8s.io/apimachinery@v0.31.2

# 2. 带 tag 构建
go build -tags k8s -o bin/kubeeye ./cmd/kubeeye

# 3. 验证两种 tag 都能编过（防止签名漂移）
make build-all

# 4. 连集群跑
./bin/kubeeye collect --mode k8s
./bin/kubeeye collect --mode k8s -n kube-system --format markdown --out report.md
./bin/kubeeye serve --mode k8s --listen :8080
```

> 版本选择建议：client-go 的 minor 版本与集群相差不超过 1 个大版本通常没问题
> （官方支持矩阵：kube-apiserver 与 client 相差不超过 1 个 minor）。
> 本项目用 v0.31.x，兼容 1.29~1.31 集群。

---

## 五、优化演进（这是进阶到"能贡献开源"的关键一步）

当前实现是**一次性 List**，这就是所有进阶的起点：

| 演进 | 做法 | 收益 | 对应你将来要读的源码 |
|---|---|---|---|
| v1（当前） | 每次 `List()` 全量拉取 | 简单 | - |
| v2 | `ListOptions{Limit: 500}` + `Continue` 分页 | 避免大响应打爆内存 | client-go 分页 |
| v3 | 换成 **Informer**（`tools/cache`） | 本地缓存 + 事件驱动，APIServer 负载降 90%+ | `Reflector`/`DeltaFIFO`/`Indexer` |
| v4 | 换成 **controller-runtime** 的 Manager + Controller | 声明式调谐、自动重连、Leader 选举 | KubeKey/Sealos/Operator 的核心 |

**v3 的 Informer 是分水岭**。理解这三段职责，你就读懂了 client-go 的心脏：

```
Reflector   List&Watch APIServer，把对象放进 DeltaFIFO
DeltaFIFO   按 Key 去重、排队，保证顺序
Indexer     本地存储（带索引），供 Controller 无锁查询
```

**练习**：把 `internal/k8s` 的 `ListNodes/ListPods` 改成基于 Informer 的实现，
观察 `/metrics` 里 client-go 自带的 `rest_client_requests_total` 指标变化。
做完这一步，你就有资格去读 `KubeKey` 的流水线代码了。

---

## 六、验收标准

```bash
# 1. 两种 tag 都要能编过
go build ./...              # 默认（不含 client-go 链接）
go build -tags k8s ./...    # 含 k8s
make build-all

# 2. 默认构建下请求 k8s 模式必须给出明确指引
go run ./cmd/kubeeye collect --mode k8s
#   → error: usage: cli.source: 当前二进制未编译 k8s 数据源；请执行：...

# 3. 连真实集群（需要有可用的 kubeconfig）
go build -tags k8s -o bin/kubeeye ./cmd/kubeeye
./bin/kubeeye collect --mode k8s
./bin/kubeeye collect --mode k8s -n kube-system --format json | head -40

# 4. 用 fake client 写单测（不连集群）
#    见下方"练习"：k8s.io/client-go/kubernetes/fake
```

**练习（推荐完成）**：用 `k8s.io/client-go/kubernetes/fake` 给 `convertPod` 写单测：

```go
import "k8s.io/client-go/kubernetes/fake"

client := fake.NewSimpleClientset(&corev1.Pod{
    ObjectMeta: metav1.ObjectMeta{
        Name: "web-abc", Namespace: "default",
        OwnerReferences: []metav1.OwnerReference{{Kind: "ReplicaSet", Name: "web-7d8b49557c"}},
    },
    Spec: corev1.PodSpec{
        NodeName: "node-01",
        Containers: []corev1.Container{{
            Name: "app",
            Resources: corev1.ResourceRequirements{
                Requests: corev1.ResourceList{
                    corev1.ResourceCPU:    resource.MustParse("500m"),
                    corev1.ResourceMemory: resource.MustParse("1Gi"),
                },
            },
        }},
    },
    Status: corev1.PodStatus{
        Phase: corev1.PodRunning,
        ContainerStatuses: []corev1.ContainerStatus{{Ready: true, RestartCount: 3}},
    },
})

got := convertPod(...)   // 断言 Owner == "Deployment/web"、Restarts == 3、CPURequestMilli == 500
```

**自测问题**：

1. build tag 的两个分支为什么必须"同名同签名"？怎么防止签名漂移？
2. 为什么持有 `kubernetes.Interface` 而不是 `*kubernetes.Clientset`？
3. kubeconfig 的查找顺序是什么？第 4 条（in-cluster）为什么重要？
4. client-go 默认限流是多少？为什么不能盲目调高？
5. 为什么必须 `Quantity.MilliValue()` 而不能自己解析字符串？
6. 为什么 Pod 的重启次数要累加所有容器？
7. 从 List 演进到 Informer，核心收益是什么？Informer 的三段职责分别是什么？

---

## 七、本章速查

| 概念 | 要点 |
|---|---|
| `//go:build k8s` | 条件编译；所有分支必须同名同签名 |
| 文件名后缀 | `xxx_linux.go` 是 build tag 的语法糖 |
| `kubernetes.Interface` | 持有接口以便用 `fake.Clientset` 测试 |
| kubeconfig 链 | flag → `$KUBECONFIG` → `~/.kube/config` → in-cluster SA |
| QPS/Burst | 默认 5/10 太低，20/40 稳妥；别打挂 APIServer |
| `Quantity` | 用 `MilliValue()`/`Value()`，绝不自己解析字符串 |
| 下标遍历 | `for i := range items` + `&items[i]`，避免拷贝大对象 |
| 反腐层 | K8s 概念只在边界翻译，内部只认领域模型 |
| 不可降级 | 无法完成用户明确要求时，必须报错 |

下一章 → [ch07 错误处理与 panic/recover](ch07-错误处理与panic-recover.md)
