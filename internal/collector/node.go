package collector

import (
	"context"
	"strconv"
	"time"

	"github.com/ops/kubeeye/internal/errorsx"
	"github.com/ops/kubeeye/internal/model"
)

// nodeCollector 把 Node 事实转换成指标。
//
// 命名约定：具体实现类型**小写开头**（不导出），构造函数 NewXxx **大写开头**（导出）。
// 好处：
//  1. 调用方拿不到 nodeCollector 这个类型，也就无法绕过构造函数制造非法状态；
//  2. 未来想改实现（比如加缓存字段）不会破坏 API 兼容性；
//  3. 调用方拿到的是接口 Collector，依赖的是抽象而非具体 —— 正是 DIP 的要求。
// 这是 Go 里实现"封装"的标准手法，K8s 源码里到处都是。
type nodeCollector struct{}

func NewNodeCollector() Collector { return &nodeCollector{} }

func (c *nodeCollector) Name() string        { return "node" }
func (c *nodeCollector) Description() string { return "采集节点容量、就绪状态与版本信息" }

func (c *nodeCollector) Collect(ctx context.Context, src DataSource, _ []string) (*Result, error) {
	const op = "collector.node"

	start := time.Now()

	nodes, err := src.ListNodes(ctx)
	if err != nil {
		// 包装错误时带上 Op，最终日志会显示：
		//   source: collector.node: get nodes: connection refused
		// 一眼看出是哪一步挂的。这比 "connection refused" 有用十倍。
		return nil, errorsx.Wrap(errorsx.CodeSource, op, err)
	}
	if len(nodes) == 0 {
		return nil, ErrNoData
	}

	// 预分配：每个节点固定产出 6 条指标。
	// 为什么是 6 而不是 len(nodes)*6？因为后面还有集群级聚合指标。
	// 预分配的收益 = 减少扩容拷贝；代价 = 可能多占一点内存。
	// 在"数量可预测"的场景下永远值得做。
	metrics := make([]model.Metric, 0, len(nodes)*6+2)

	readyCount := 0
	totalCPU := int64(0)
	totalMem := int64(0)

	for _, n := range nodes {
		// 复用同一个 labels map 不行！
		// 因为 map 是引用类型，如果循环外定义、循环内改值再塞进 Metric，
		// 最终所有 Metric 会共享同一个 map —— 全部指向最后一次循环的值。
		// 这是 Go 新手高频 bug（for + append + map/指针），务必在循环内新建。
		labels := map[string]string{"node": n.Name}

		if n.Ready == "True" {
			readyCount++
		}

		// info 类指标：值恒为 1，所有维度信息都放在 label 上。
		// 这是 Prometheus 的通用约定（xxx_info = 1），
		// 好处是可以用 group_left 做 join，把维度信息带到其他指标上。
		metrics = append(metrics, model.Metric{
			Name: "kubeeye_node_info",
			Help: "节点静态信息（值恒为 1，维度在 label 上）",
			Type: "gauge",
			Value: 1,
			Labels: map[string]string{
				"node":    n.Name,
				"roles":   n.Roles,
				"kubelet": n.KubeletVersion,
				"zone":    n.Labels["topology.kubernetes.io/zone"],
			},
		})

		metrics = append(metrics, model.Metric{
			Name:   "kubeeye_node_ready",
			Help:   "节点 Ready 状态（1=Ready）",
			Type:   "gauge",
			Value:  boolToFloat(n.Ready == "True"),
			Labels: labels,
		})

		metrics = append(metrics, model.Metric{
			Name:   "kubeeye_node_cpu_capacity_cores",
			Help:   "节点 CPU 容量（核）",
			Type:   "gauge",
			Value:  float64(n.CPUCapacityMilli) / 1000.0,
			Labels: labels,
		})

		metrics = append(metrics, model.Metric{
			Name:   "kubeeye_node_memory_capacity_bytes",
			Help:   "节点内存容量（字节）",
			Type:   "gauge",
			// 单位固定用 byte：Prometheus 生态的硬约定（node_exporter 也是 byte）。
			// 用 MB 或 GiB 会导致 Grafana 面板的单位换算全错。
			Value:  float64(n.MemCapacityBytes),
			Labels: labels,
		})

		metrics = append(metrics, model.Metric{
			Name:   "kubeeye_node_pod_capacity",
			Help:   "节点可调度 Pod 上限",
			Type:   "gauge",
			Value:  float64(n.AllocatablePods),
			Labels: labels,
		})

		metrics = append(metrics, model.Metric{
			Name:   "kubeeye_node_unschedulable",
			Help:   "节点是否被 cordon（1=不可调度）",
			Type:   "gauge",
			Value:  boolToFloat(n.Unschedulable),
			Labels: labels,
		})

		// 逐条输出 Condition 状态。
		// 为什么把 Condition 拍平成 label（condition="DiskPressure"）而不是每种一个指标？
		//   拍平 = 指标数量固定、查询语句统一（{condition="X"} == 1）；
		//   每种一个指标 = 新增 Condition 类型就要改代码。
		// 这就是 Prometheus 官方推荐的"用 label 区分维度，而不是用指标名"。
		for _, cond := range n.Conditions {
			metrics = append(metrics, model.Metric{
				Name:  "kubeeye_node_condition",
				Help:  "节点 Condition 状态（1=True）",
				Type:  "gauge",
				Value: boolToFloat(cond.Status == "True"),
				Labels: map[string]string{
					"node":      n.Name,
					"condition": cond.Type,
					"reason":    cond.Reason,
				},
			})
		}

		totalCPU += n.CPUCapacityMilli
		totalMem += n.MemCapacityBytes
	}

	// 集群级聚合指标：没有 node label。
	// 聚合在采集层做，能让上层（Prometheus）少写 sum() 查询，
	// 也保证 JSON 报告里能直接看到集群规模。
	metrics = append(metrics,
		model.Metric{
			Name:  "kubeeye_cluster_node_total",
			Help:  "集群节点总数",
			Type:  "gauge",
			Value: float64(len(nodes)),
		},
		model.Metric{
			Name:  "kubeeye_cluster_node_ready",
			Help:  "集群 Ready 节点数",
			Type:  "gauge",
			Value: float64(readyCount),
		},
		model.Metric{
			Name:  "kubeeye_cluster_cpu_capacity_cores",
			Help:  "集群 CPU 总容量（核）",
			Type:  "gauge",
			Value: float64(totalCPU) / 1000.0,
		},
		model.Metric{
			Name:  "kubeeye_cluster_memory_capacity_bytes",
			Help:  "集群内存总容量（字节）",
			Type:  "gauge",
			Value: float64(totalMem),
		},
	)

	return &Result{
		Collector: c.Name(),
		Metrics:   metrics,
		Duration:  time.Since(start).Milliseconds(),
	}, nil
}

// boolToFloat 把布尔转成 1/0。
//
// Go 没有 bool → float64 的隐式转换（这是好事，杜绝了 JS 里 true+1==2 那类混乱）。
// 抽成小函数是为了让上面几十处转换读起来干净。
func boolToFloat(b bool) float64 {
	if b {
		return 1
	}
	return 0
}

// formatInt 是给 label 用的整数转字符串。
// 用 strconv.Itoa 而不是 fmt.Sprintf("%d", x)：
// Itoa 快约 3 倍且不产生额外的接口装箱，
// 在"每节点每指标都调用"的热路径上，这个差异是实打实的。
func formatInt(i int64) string { return strconv.FormatInt(i, 10) }
