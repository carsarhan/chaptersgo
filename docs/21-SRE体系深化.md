# P2：SRE 体系深化路径

> 定位：你已有 10 年运维经验，这里的重点是**补原理深度 + 建立体系**，而不是从零学。
> 周期：约 16 周（与 Go 主线并行，边学边用在工作里）
> 方法：每个知识点必须对应一个**你工作中的真实问题**，没有就先造一个

---

## 一、二八切分总表

| 知识域 | 20% 核心（覆盖 80% 场景） | 80% 拓展（按需选学） |
|---|---|---|
| 可观测性 | 三个黄金指标、PromQL 基础、指标设计、结构化日志、告警治理 | 分布式追踪、OpenTelemetry、eBPF 深度追踪、Profile 持续采集 |
| 网络 | TCP 状态机与三次握手/四次挥手、DNS、iptables/IPVS、CNI 转发路径、排障工具箱 | XDP、eBPF 网络、Service Mesh 数据面、BGP/ECMP |
| 系统性能 | CPU/内存/IO/网络四大子系统、火焰图、perf、USE 方法 | 内核调度器、NUMA、io_uring、eBPF 性能工具 |
| 中间件 | 主从复制、分片、持久化、慢查询、连接池、脑裂处理 | 源码级调优、内核参数调优、自研 Operator 运维中间件 |

---

## 二、可观测性（4 周）

### 第 1 周：指标设计（最容易做错的一环）

**三个黄金指标 + 一个饱和度**：

| 指标 | 含义 | K8s 示例 |
|---|---|---|
| **流量（Traffic）** | 系统承载的请求量 | `apiserver_request_total` |
| **延迟（Latency）** | 处理耗时（**看分位数，不看平均值**） | `apiserver_request_duration_seconds{quantile="0.99"}` |
| **错误（Errors）** | 失败率 | `apiserver_request_total{code=~"5.."}` |
| **饱和度（Saturation）** | 资源有多"满" | `node_memory_MemAvailable_bytes / node_memory_MemTotal_bytes` |

> **平均值是谎言**：P50 正常但 P99 超时的情况极其常见。
> 告警一律用分位数。

**指标设计的四条纪律**（这是绝大多数人的痛点）：

1. **控制基数（cardinality）**
   每个唯一的 label 组合都是一条时间序列。
   ❌ `http_requests_total{pod_name, user_id, request_id}` → 基数爆炸
   ✅ 只用有限枚举值的 label（namespace、method、status_code）
   > 判断标准：label 的取值集合**必须是可枚举且有限的**
2. **单位统一**：时间用秒（Prometheus 惯例）、字节用 byte、比率用 0~1
   混用会让 Grafana 面板的单位换算全错
3. **counter vs gauge**：会下降的值绝不能用 counter（`rate()` 会出负数）
4. **命名规范**：`<namespace>_<subject>_<action>_<unit>`，
   如 `kubeeye_node_ready`、`kubeeye_pod_restarts_total`

**必会 PromQL**：

```promql
# 错误率（5 分钟窗口）
sum(rate(http_requests_total{status=~"5.."}[5m]))
  / sum(rate(http_requests_total[5m]))

# P99 延迟
histogram_quantile(0.99,
  sum by (le) (rate(http_request_duration_seconds_bucket[5m])))

# 预测磁盘 4 小时后耗尽
predict_linear(node_filesystem_free_bytes[6h], 4*3600) < 0

# 内存可用率
node_memory_MemAvailable_bytes / node_memory_MemTotal_bytes < 0.1

# 节点 NotReady 数量
kubeeye_cluster_node_total - kubeeye_cluster_node_ready
```

### 第 2 周：日志

**核心原则：结构化 + 有 correlation id**。

```go
// ❌ 无法聚合
log.Printf("pod %s/%s restart %d times", ns, name, n)

// ✅ 可按任意字段聚合
slog.Warn("pod restarting frequently", "namespace", ns, "pod", name, "restarts", n)
```

| 纪律 | 说明 |
|---|---|
| 级别要克制 | ERROR = 需要人介入；WARN = 异常但自动恢复；INFO = 关键状态变更；DEBUG = 排查细节 |
| 必带 trace/request id | 否则无法串联一次请求的全部日志 |
| **不在日志里拼敏感信息** | 密码、token、身份证号 |
| 控制 INFO 量 | 生产环境 INFO 日志超过 100 行/秒就要重新审视 |
| 采样 | 高频重复日志做采样（如每 100 条记 1 条） |

**成本意识**：日志存储往往比监控贵一个数量级。
日志级别要在**生产可动态调整**（本项目用 `KUBEEYE_LOG_LEVEL` 实现）。

### 第 3 周：告警治理（最容易被忽视，但价值最高）

**告警的四条铁律**：

1. **每条告警必须可行动** —— 收到后不知道干什么 = 噪音 = 迟早被静音
2. **基于症状而非原因** —— "用户请求失败率 > 5%" 优于 "CPU > 80%"
3. **`for` 持续时间要够** —— 避免抖动导致的瞬时告警（一般 5~10 分钟）
4. **有 runbook** —— 告警描述里带上处置文档链接

**告警的三层分类**：

| 级别 | 通知方式 | 示例 |
|---|---|---|
| **Page**（立即处理） | 电话/短信，24h | 服务完全不可用、数据丢失风险 |
| **Ticket**（当班处理） | IM，工作时间 | 磁盘 4 小时后将满、证书 30 天后过期 |
| **Log**（仅记录） |  dashboards | 单次重试成功、单个 Pod 重启 |

**每周必做**：统计告警数量与"无效告警"比例。
**无效告警比例 > 30% 就该治理了**——否则值班同学会开始习惯性忽略。

### 第 4 周：SLO 与追踪

**SLO 四步法**：

1. 定义 **SLI**（好的请求数 / 总请求数）
2. 定 **SLO**（如 99.9%）
3. 算 **错误预算**（0.1% ≈ 每月 43 分钟不可用）
4. 用**多窗口多燃烧率告警**（Google SRE 工作手册里的标准做法）

```promql
# 快燃烧（1 小时内消耗 2% 预算 → 立即报警）
(
  sum(rate(http_requests_total{status=~"5.."}[5m])) / sum(rate(http_requests_total[5m]))
) > (14.4 * 0.001)
and
(
  sum(rate(http_requests_total{status=~"5.."}[1h])) / sum(rate(http_requests_total[1h]))
) > (14.4 * 0.001)
```

**追踪**：先接入，不需要一开始就很深。
重点是**在日志里带上 trace_id**，实现"日志 → 链路"的跳转。

---

## 三、网络原理（4 周）

### 第 1 周：TCP 与 DNS（一切排障的基础）

**必须能默写的 TCP 状态机要点**：

| 状态 | 含义 | 排障线索 |
|---|---|---|
| `TIME_WAIT` 过多 | 主动关闭方持 2MSL | 短连接高频场景正常；客户端上过多说明没用连接池 |
| `CLOSE_WAIT` 过多 | **被动关闭方没调 close** → 应用 bug | 几乎一定是程序漏关连接（fd 泄漏） |
| `SYN_RECV` 过多 | 半连接队列满 | SYN Flood 攻击或 backlog 太小 |
| `ESTABLISHED` 不降 | 连接没释放 | 检查连接池与超时设置 |

```bash
ss -antp | awk '{print $1}' | sort | uniq -c | sort -rn   # 状态分布
ss -s                                                      # 汇总
```

**DNS 排障**（K8s 里最高频的网络问题）：

```bash
# K8s 里的解析链路：Pod → CoreDNS → 上游
nslookup kubernetes.default.svc.cluster.local
cat /etc/resolv.conf          # 看 ndots 设置（默认 5，会导致多余的解析请求）
# ndots=5 意味着任何含少于 5 个点的域名都会先拼接 search 域再解析
# 优化：业务 Pod 里显式设置 ndots=2，或使用全限定域名（结尾加点）
```

### 第 2 周：K8s 网络模型与 CNI

**三条必须讲清的转发路径**（面试与排障都考）：

```
1. Pod → Pod（同节点）  ：veth pair → 网桥（或直接用路由）
2. Pod → Pod（跨节点）  ：取决于 CNI
     - VXLAN/BGP 模式：封装或路由到目标节点
     - 排查：tcpdump 看封装包、看节点路由表
3. Pod → Service        ：ClusterIP（虚拟 IP）→ kube-proxy 规则 → DNAT 到 Pod IP
     - iptables 模式：规则多时性能下降（O(n) 匹配）
     - IPVS 模式：哈希查找 O(1)，大规模集群必选
     - 排查：iptables-save | grep <service> / ipvsadm -Ln
```

**排障工具箱**（按顺序用）：

```bash
kubectl get endpoints <svc>                  # 先看 Endpoints 有没有（最常见问题）
kubectl get pod -o wide                      # 看 PodIP / NodeIP
ip route / ip addr                           # 节点路由与网卡
iptables-save | grep -i <svc-name>           # iptables 模式
ipvsadm -Ln -t <cluster-ip>:<port>           # IPVS 模式
tcpdump -i any -nn host <pod-ip>             # 抓包定位
conntrack -L | grep <port>                   # 连接跟踪表（满了会丢包）
```

**NetworkPolicy 排查**：策略不生效 → 先确认 CNI 是否支持（flannel 不支持！）

### 第 3 周：网络性能指标与常见故障

| 指标 | 正常值 | 异常含义 |
|---|---|---|
| 重传率 | < 0.1% | 网络拥塞或链路问题 |
| RTT | 同机房 < 1ms | 跨可用区会显著上升 |
| 连接建立时间 | < 100ms | DNS 慢 / 半连接队列满 |
| conntrack 使用率 | < 70% | 满了会**直接丢包** |

```bash
# 重传率
netstat -s | grep -i retrans
nstat -az | grep -i retrans

# conntrack
cat /proc/sys/net/netfilter/nf_conntrack_count
cat /proc/sys/net/netfilter/nf_conntrack_max
# 满了的表现：dmesg 里出现 "nf_conntrack: table full, dropping packet"
```

### 第 4 周：Ingress / 四七层

要点：
- TLS 终止位置、证书自动续期（cert-manager）
- 长连接与 keepalive 配置不匹配会导致 502
- 上游超时必须**逐层递增**：客户端 < Ingress < Service < 应用
- 优雅退出时 Ingress 摘流有延迟（Endpoints 传播需要时间），
  Pod 要配置 `preStop` sleep 几秒

---

## 四、系统性能（4 周）

### 第 1 周：方法论（比工具重要）

**USE 方法**（Brendan Gregg）—— 对每个资源问三个问题：

| | Utilization 使用率 | Saturation 饱和度 | Errors 错误 |
|---|---|---|---|
| CPU | 使用率 | 运行队列长度 | - |
| 内存 | 已用/总量 | 换页、OOM | OOM kill |
| 磁盘 | busy% | 等待队列 | 设备错误 |
| 网络 | 带宽占用 | 重传、丢包 | 错误包 |

**RED 方法**（服务视角）：Rate（QPS）、Errors（错误率）、Duration（耗时）。

**排障顺序**（养成习惯）：
1. 先看**指标**（哪里不对）
2. 再看**日志**（有什么异常）
3. 最后**上工具细查**（perf / strace / tcpdump）

> 反着来（一上来就 strace）会浪费大量时间。

### 第 2 周：CPU

```bash
top                                   # 看整体与单核
mpstat -P ALL 1                       # 每核使用率（不均 = 单线程瓶颈或亲和性问题）
pidstat -u 1                          # 进程级
perf top -p <pid>                     # 热点函数
perf record -F 99 -g -p <pid> -- sleep 30 && perf report
```

**关键区分**：

| 类型 | 特征 | 优化方向 |
|---|---|---|
| **us**（用户态）高 | 应用逻辑耗时 | 算法、缓存、并发 |
| **sy**（内核态）高 | 系统调用频繁 | 减少 syscall、批量 IO、连接池 |
| **wa**（IO 等待）高 | CPU 在等 IO | 磁盘/网络优化，不是 CPU 问题 |
| **si**（软中断）高 | 网络包处理 | 网卡多队列、RSS、irqbalance |

> **`sy` 高在 Go 程序里常见原因**：GC 频繁（mmap/madvise 系统调用）、
> 大量小文件读写、网络连接创建销毁过于频繁。

### 第 3 周：内存

```bash
free -m                 # 注意：available 才是真正可用的（buff/cache 可回收）
vmstat 1                # si/so 不为 0 = 在换页
sar -r 1
cat /proc/<pid>/status  # VmRSS 是实际物理内存
pmap -x <pid> | tail -1
```

**Go 程序特有的内存排查**：

```bash
curl localhost:8080/debug/pprof/heap?debug=1     # 直接看
go tool pprof -http=:0 http://host/debug/pprof/heap
# 关注：inuse_space（当前占用）、alloc_space（累计分配）
```

| 现象 | 常见原因 |
|---|---|
| RSS 持续增长不回落 | 内存泄漏 / goroutine 泄漏 / 缓存无上限 |
| RSS 远高于 Go 的 heap | 大量 mmap（如 mmap 文件）或 CGO 分配 |
| GC 频率高 | 堆分配过多（用 `-benchmem` 看 `allocs/op`） |
| 容器 OOMKill 但 Go heap 不高 | 非堆内存（栈、mmap、CGO）或 limit 设置过低 |

> **容器内存 limit 的坑**：Go 程序默认不知道自己在容器里，
> 会按宿主机内存设置 GC 目标，导致 OOMKill。
> 解法：设置 `GOMEMLIMIT`（Go 1.19+），一般设为 limit 的 80%。

### 第 4 周：磁盘与网络 IO

```bash
iostat -x 1             # %util、await、svctm
iotop                   # 进程级 IO
blktrace / bcc 的 biosnoop
sar -n DEV 1            # 网络吞吐
sar -n ETCP 1           # TCP 重传
```

| 指标 | 含义 | 危险值 |
|---|---|---|
| `%util` | 设备繁忙度 | > 80%（SSD 可参考更高） |
| `await` | IO 平均等待（含排队） | 显著高于 `svctm` 说明排队严重 |
| `r_await` / `w_await` | 读/写分别的等待 | 定位是读还是写慢 |

**etcd 特别提醒**（K8s 的心脏）：
- etcd 对磁盘 fsync 延迟极敏感，要求 P99 < 10ms
- 用 `etcd_disk_wal_fsync_duration_seconds` 监控
- 磁盘慢会导致 apiserver 超时 → 全集群操作变慢 → **看起来像"集群挂了"**

---

## 五、中间件深度运维（4 周）

每条线抓**四个问题**：高可用怎么做、数据怎么保、慢了怎么查、挂了怎么救。

### MySQL（1 周）

| 问题 | 要点 |
|---|---|
| 高可用 | 主从（异步/半同步）、MHA/Orchestrator 自动切换、**脑裂处理** |
| 数据安全 | binlog + 定期全备 + 恢复演练（**没演练过的备份等于没有**） |
| 慢查询 | `slow_query_log` → `pt-query-digest` → 看执行计划（`EXPLAIN`） |
| 性能 | 索引设计、连接池大小、Buffer Pool 命中率、锁等待 |
| 容器化注意 | 有状态服务，StatefulSet + PVC；**不要**用 Deployment |

**必会**：

```sql
SHOW PROCESSLIST;                    -- 看当前连接与慢查询
SHOW ENGINE INNODB STATUS\G          -- 看锁与事务
SELECT * FROM sys.innodb_lock_waits; -- 锁等待
EXPLAIN ANALYZE SELECT ...;          -- 真实执行计划
```

### Redis（1 周）

| 问题 | 要点 |
|---|---|
| 高可用 | 主从 + Sentinel，或 Redis Cluster（分片） |
| 持久化 | RDB（快照，恢复快但可能丢数据）vs AOF（更安全但文件大）
| **经典坑** | 大 key（> 10KB）导致阻塞；`KEYS *` 会卡死；热 key 打爆单分片 |
| 内存 | `maxmemory` 必须设置 + 淘汰策略（一般 `allkeys-lru`） |
| 慢查询 | `SLOWLOG GET`；慢的通常是大 key 操作或 `O(N)` 命令 |

```bash
redis-cli --bigkeys              # 找大 key
redis-cli --hotkeys              # 找热 key（需 maxmemory-policy 为 LFU）
redis-cli SLOWLOG GET 20
redis-cli INFO stats | grep -E 'keyspace_(hits|misses)'   # 命中率
```

### Kafka（1 周）

| 问题 | 要点 |
|---|---|
| 核心概念 | Topic / Partition / Consumer Group / Offset |
| 消息不丢 | 生产端 `acks=all` + 副本 `min.insync.replicas>=2` + 消费端手动提交 offset |
| 消息不重 | 消费端幂等（**这个只能业务侧做**） |
| 堆积 | 看 `consumer lag`；扩容分区 or 提升消费能力 |
| 顺序性 | 只保证**分区内**有序；需要全局有序就单分区（牺牲吞吐） |

```bash
kafka-consumer-groups.sh --bootstrap-server x:9092 --describe --group g
# 看 LAG 列：持续增长 = 消费能力不足
```

### etcd（1 周，对 K8s 最重要）

| 问题 | 要点 |
|---|---|
| 健康 | `etcdctl endpoint health`、raft term、leader 是否存在 |
| 性能 | **磁盘 fsync 延迟是命门**；db size 超过 2GB 要告警 |
| 容量 | 默认 quota 2GB，满了会**拒绝写入**（集群变成只读） |
| 维护 | 定期 `defrag`（整理碎片）、`compact`（压缩历史版本） |
| 备份 | `etcdctl snapshot save` + 恢复演练 |

```bash
etcdctl endpoint health --write-out=table
etcdctl endpoint status --write-out=table   # 看 DB SIZE
# 监控告警：etcd_db_total_size_in_bytes / etcd_server_quota_backend_bytes > 0.8
```

> **真实事故模式**：etcd 磁盘慢 → apiserver 超时 → controller 工作异常
> → 用户感知"集群卡顿"。根因在磁盘，但现象在四面八方。
> **养成先看 etcd 的习惯。**

---

## 六、把 SRE 能力与 Go 主线结合（这是你的独特路径）

每学一个 SRE 知识点，就把它变成一个 Go 工具。**这是最高效的学习方式**：

| SRE 知识 | 对应的 Go 实践（在 kubeeye 上做） |
|---|---|
| 指标设计 | 给 kubeeye 加新指标，注意基数控制 |
| 日志规范 | 把 fmt 日志全改成 slog 结构化 |
| 告警治理 | 写一套 alert rules，统计无效告警率 |
| 网络排障 | 加一个 `kubeeye netcheck` 子命令：检查 DNS/Endpoint/连通性 |
| 性能剖析 | 用 pprof 优化采集路径，对比优化前后 |
| etcd 运维 | 加一个 etcd 健康采集器（需要 client 证书） |
| 中间件 | 加 MySQL/Redis 连接池监控 exporter |

**这样做的好处**：你在学 Go 的同时深化了 SRE，两者互相验证——
而不是"学了两套互相孤立的知识"。

---

## 七、验收标准

| 周次 | 验收（必须能独立做到） |
|---|---|
| 可观测 1 | 为一设计一个完整的指标体系（含命名、label、单位），并说明基数控制理由 |
| 可观测 2 | 写出 5 条常用 PromQL（错误率、P99、容量预测、可用率、饱和度） |
| 可观测 3 | 治理一套现有告警：把无效告警率降到 30% 以下，每条都有 runbook |
| 可观测 4 | 为一个服务定义 SLI/SLO，实现多燃烧率告警 |
| 网络 1 | 不查资料画出 TCP 状态机，说明 CLOSE_WAIT/TIME_WAIT 过多的原因与处理 |
| 网络 2 | 画出 Pod→Service 的完整转发路径，并给出 iptables 与 IPVS 两种模式的排查命令 |
| 网络 3 | 给定一个"服务访问不通"的场景，5 分钟内定位到是 DNS/Endpoint/策略/连通性哪一层 |
| 性能 1 | 面对"系统变慢"，能按 USE 方法给出完整的排查顺序与命令 |
| 性能 2 | 用 perf + 火焰图定位出一个真实 CPU 热点 |
| 性能 3 | 定位一次真实的内存问题（区分是泄漏、碎片还是配置问题） |
| 中间件 | 对 MySQL/Redis/Kafka/etcd 各说出：高可用方案、数据安全方案、慢查询定位、故障恢复步骤 |

**最终验收**：
能独立主导一次**故障复盘**，输出包含「时间线 / 根因 / 影响面 / 改进项（含代码改进）」，
并且改进项里有至少一条是你用 Go 实现的工具或指标。

> 到这一步，"10 年运维经验"会真正升级为"**能用代码把经验固化下来的工程能力**"——
> 这也是从高级运维走向 SRE 专家 / 平台工程的核心分水岭。
