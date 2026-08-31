package collector

import (
	"context"
	"time"

	"github.com/ops/kubeeye/internal/errorsx"
	"github.com/ops/kubeeye/internal/model"
)

// podCollector 把 Pod 事实转换成指标。
type podCollector struct{}

func NewPodCollector() Collector { return &podCollector{} }

func (c *podCollector) Name() string        { return "pod" }
func (c *podCollector) Description() string { return "采集 Pod 相位、重启次数、资源请求与命名空间分布" }

func (c *podCollector) Collect(ctx context.Context, src DataSource, namespaces []string) (*Result, error) {
	const op = "collector.pod"
	start := time.Now()

	// 注意这里把 namespaces 透传给数据源，而不是拉全量再在本地过滤。
	// 为什么？
	//   真实集群里 Pod 可能有几万个，全量 List 会产生几十 MB 的内存分配
	//   和大量 APIServer 负载；把过滤条件下推到 API 层（ListOptions.FieldSelector）
	//   是必须做的优化。这就是"尽早过滤"原则。
	pods, err := src.ListPods(ctx, namespaces)
	if err != nil {
		return nil, errorsx.Wrap(errorsx.CodeSource, op, err)
	}
	if len(pods) == 0 {
		return nil, ErrNoData
	}

	metrics := make([]model.Metric, 0, len(pods)*3+8)

	// 聚合用的临时 map。
	// map 的 value 是值类型（int / struct），不是指针 ——
	// 因为计数场景不需要共享，值类型更快（少一次指针跳转）也更好推理。
	byNamespace := make(map[string]int, 8)
	byPhase := make(map[string]int, 5)
	byNode := make(map[string]int, 16)

	restartTotal := int32(0)
	cpuReqTotal := int64(0)
	memReqTotal := int64(0)
	noRequestCount := 0

	for _, p := range pods {
		// 每次循环都要新建 labels map（理由见 node.go 注释）。
		labels := map[string]string{
			"namespace": p.Namespace,
			"pod":       p.Name,
		}

		metrics = append(metrics, model.Metric{
			Name: "kubeeye_pod_info",
			Help: "Pod 静态信息（值恒为 1）",
			Type: "gauge",
			Value: 1,
			Labels: map[string]string{
				"namespace": p.Namespace,
				"pod":       p.Name,
				"node":      p.Node,
				"phase":     p.Phase,
				"owner":     p.Owner,
			},
		})

		// 就绪容器比例：0~1 的比值比"就绪数/总数"两个指标更好用，
		// 因为告警规则只需要 `ratio < 1`，不需要做除法。
		// 这是"把计算前移，让查询变简单"的思路。
		ratio := 0.0
		if p.TotalContainers > 0 {
			ratio = float64(p.ReadyContainers) / float64(p.TotalContainers)
		}
		metrics = append(metrics, model.Metric{
			Name:   "kubeeye_pod_ready_ratio",
			Help:   "Pod 就绪容器比例（0~1）",
			Type:   "gauge",
			Value:  ratio,
			Labels: labels,
		})

		metrics = append(metrics, model.Metric{
			Name:   "kubeeye_pod_restarts_total",
			Help:   "Pod 容器累计重启次数",
			Type:   "gauge", // 注意：这里用 gauge 而不是 counter
			// 为什么是 gauge？
			// counter 要求是"单调递增的累计值"，而 Pod 重建后计数会归零，
			// 我们采集的是"当前 Pod 对象的 restartCount 字段"—— 它会下降。
			// 把它声明成 counter 会导致 rate() 计算出负数尖刺。
			// 判断依据：**看数值会不会下降，会下降就是 gauge**。
			Value:  float64(p.Restarts),
			Labels: labels,
		})

		metrics = append(metrics, model.Metric{
			Name:   "kubeeye_pod_age_seconds",
			Help:   "Pod 存活时长（秒）",
			Type:   "gauge",
			Value:  time.Since(p.CreatedAt).Seconds(),
			Labels: labels,
		})

		metrics = append(metrics, model.Metric{
			Name:   "kubeeye_pod_resource_request_cpu_millicores",
			Help:   "Pod CPU requests 合计（毫核）",
			Type:   "gauge",
			Value:  float64(p.CPURequestMilli),
			Labels: labels,
		})

		metrics = append(metrics, model.Metric{
			Name:   "kubeeye_pod_resource_request_memory_bytes",
			Help:   "Pod 内存 requests 合计（字节）",
			Type:   "gauge",
			Value:  float64(p.MemRequestBytes),
			Labels: labels,
		})

		// 聚合统计
		byNamespace[p.Namespace]++
		byPhase[p.Phase]++
		byNode[p.Node]++
		restartTotal += p.Restarts
		cpuReqTotal += p.CPURequestMilli
		memReqTotal += p.MemRequestBytes
		if p.CPURequestMilli == 0 || p.MemRequestBytes == 0 {
			noRequestCount++
		}
	}

	// 按命名空间输出聚合指标。
	// 为什么要聚合？因为"单个 Pod 的指标"在几千 Pod 时会产生高基数（high cardinality）
	// 问题：Prometheus 里每个唯一的 label 组合都是一条时间序列，
	// 10 万 Pod × 6 指标 = 60 万序列，足以拖垮监控系统。
	// 聚合后只有 命名空间数 × 指标数 条序列。
	// **基数控制是 Prometheus 运维的第一要务。**
	for ns, cnt := range byNamespace {
		metrics = append(metrics, model.Metric{
			Name:   "kubeeye_namespace_pod_total",
			Help:   "命名空间内 Pod 数量",
			Type:   "gauge",
			Value:  float64(cnt),
			Labels: map[string]string{"namespace": ns},
		})
	}
	for phase, cnt := range byPhase {
		metrics = append(metrics, model.Metric{
			Name:   "kubeeye_cluster_pod_phase_total",
			Help:   "集群中各相位 Pod 数量",
			Type:   "gauge",
			Value:  float64(cnt),
			Labels: map[string]string{"phase": phase},
		})
	}

	metrics = append(metrics,
		model.Metric{
			Name:  "kubeeye_cluster_pod_total",
			Help:  "集群 Pod 总数",
			Type:  "gauge",
			Value: float64(len(pods)),
		},
		model.Metric{
			Name:  "kubeeye_cluster_pod_restarts_total",
			Help:  "集群 Pod 重启次数总和",
			Type:  "gauge",
			Value: float64(restartTotal),
		},
		model.Metric{
			Name:  "kubeeye_cluster_pod_request_cpu_millicores",
			Help:  "集群 CPU requests 总和（毫核）",
			Type:  "gauge",
			Value: float64(cpuReqTotal),
		},
		model.Metric{
			Name:  "kubeeye_cluster_pod_request_memory_bytes",
			Help:  "集群内存 requests 总和（字节）",
			Type:  "gauge",
			Value: float64(memReqTotal),
		},
		model.Metric{
			Name:  "kubeeye_cluster_pod_without_requests_total",
			Help:  "未设置 requests 的 Pod 数量（调度稳定性风险）",
			Type:  "gauge",
			Value: float64(noRequestCount),
		},
	)

	return &Result{
		Collector: c.Name(),
		Metrics:   metrics,
		Duration:  time.Since(start).Milliseconds(),
	}, nil
}

// 保持 model 包被引用（编译期依赖说明：Pod 指标全部来自 model.PodFact）
var _ = model.PodFact{}
