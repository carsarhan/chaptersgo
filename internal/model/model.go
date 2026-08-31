// Package model 定义贯穿全项目的核心数据结构。
//
// 为什么单独抽一层 model，而不是让 collector/checker/report 各自定义？
//   - collector 产出数据、checker 消费数据、report 渲染数据，三者必须**共享同一份类型定义**；
//   - 如果各自定义，就会到处写 node2 := convert(reportNode) 这种胶水代码，
//     字段一改就要同步 N 处 —— 这正是很多 Go 项目后期难以维护的根因。
//
// 对照 K8s：k8s.io/api/core/v1 就是全生态共享的 model 层，
// 所有 controller 都直接操作 v1.Pod，而不是自己造一个 Pod 类型。
package model

import (
	"sort"
	"time"
)

// Severity 是问题的严重程度。
//
// 用自定义字符串类型（而不是 int 或裸 string）的好处：
// 编译器能挡住 `if s == "critial"`（拼写错误）—— 它会被当成未定义标识符吗？
// 不会，但它无法匹配任何常量，逻辑永远为假。所以额外提供 Valid() 做运行期校验。
// 更重要的是：自定义类型让 switch 的分支可以被 vet 检查。
type Severity string

const (
	SeverityInfo     Severity = "info"
	SeverityWarn     Severity = "warn"
	SeverityCritical Severity = "critical"
)

// Level 给出排序权重，用于报告按严重程度排序。
// 这是"给类型加方法"的最小示例：数据 + 行为放在一起，
// 而不是写一个全局函数 SeverityLevel(s)。
func (s Severity) Level() int {
	switch s {
	case SeverityCritical:
		return 3
	case SeverityWarn:
		return 2
	case SeverityInfo:
		return 1
	default:
		return 0
	}
}

func (s Severity) Valid() bool { return s.Level() > 0 }

// ---------------------------------------------------------------------------
// 原始事实（Fact）：从数据源采集到的"是什么"，不含任何价值判断
// ---------------------------------------------------------------------------

// Condition 对应 K8s 的 NodeCondition（Ready / MemoryPressure / DiskPressure 等）。
// 保持与 K8s 一致的名字，是为了读 client-go 源码时零心智负担。
type Condition struct {
	Type    string `json:"type"`
	Status  string `json:"status"` // True / False / Unknown
	Reason  string `json:"reason,omitempty"`
	Message string `json:"message,omitempty"`
}

// NodeFact 是我们关心的 Node 字段。
//
// 注意：这里**没有**嵌入 v1.Node。
// 初学者的直觉是 `type NodeFact struct { corev1.Node }`，但那会把整个 K8s 对象
// （几百个字段、含 TypeMeta/ObjectMeta）拖进我们的领域模型，
// 导致 JSON 序列化出一大堆无用字段、也让 mock 数据难写。
//
// 正确做法：**反腐层（Anti-Corruption Layer）**
// 外部模型只在数据源边界（internal/k8s）转换成内部模型，内部只认 NodeFact。
// 这就是 DDD 里"领域模型与外层解耦"在 Go 里的落地方式。
type NodeFact struct {
	Name string `json:"name" report:"NAME"`

	// Roles 由 label node-role.kubernetes.io/control-plane 等推导而来。
	// 为什么在这里算好，而不是渲染时算？
	// 因为"角色"是领域概念，属于数据层；渲染层只负责排版。
	Roles string `json:"roles" report:"ROLES"`

	Ready          string `json:"ready" report:"READY"`
	KubeletVersion string `json:"kubeletVersion" report:"KUBELET"`

	// 容量单位统一用"最小可整除单位"：CPU 用 milli-core，内存用 byte。
	// 为什么不用 float64 存 "4.5 核"？
	//   浮点数在求和、比较时会有精度误差，指标做聚合时会出现 0.30000000000000004 这种值，
	//   Prometheus 生态（包括 K8s 的 resource.Quantity）全部用整数 + 定点表示，原因正是如此。
	CPUCapacityMilli int64 `json:"cpuCapacityMilli" report:"CPU_CAP(core)"`
	MemCapacityBytes int64 `json:"memCapacityBytes" report:"MEM_CAP(GiB)"`
	AllocatablePods  int64 `json:"allocatablePods" report:"POD_CAP"`

	Unschedulable bool        `json:"unschedulable" report:"CORDONED"`
	Conditions    []Condition `json:"conditions,omitempty"`
	Labels        map[string]string `json:"labels,omitempty"`
}

// PodFact 是我们关心的 Pod 字段。
type PodFact struct {
	Namespace string `json:"namespace" report:"NAMESPACE"`
	Name      string `json:"name" report:"NAME"`
	Node      string `json:"node" report:"NODE"`
	Phase     string `json:"phase" report:"PHASE"`

	// Owner 形如 "Deployment/nginx" 或 ""（裸 Pod）。
	// 单独算出来是为了告警时能直接告诉值班同学"去改哪个 Deployment"，
	// 而不是让他自己去反查 ReplicaSet 链 —— 这是把运维经验固化进代码的地方。
	Owner string `json:"owner,omitempty" report:"OWNER"`

	ReadyContainers int   `json:"readyContainers" report:"READY_CTR"`
	TotalContainers int   `json:"totalContainers" report:"TOTAL_CTR"`
	Restarts        int32 `json:"restarts" report:"RESTARTS"`

	// CreatedAt 存时间点而不是 age 时长。
	// 存时长的坑：采集时刻与渲染时刻不同，age 会"越放越旧"；
	// 存时间点则任何时候都能算出准确 age。这是时间序列数据的基本纪律。
	CreatedAt time.Time `json:"createdAt" report:"AGE"`

	CPURequestMilli int64 `json:"cpuRequestMilli" report:"CPU_REQ(m)"`
	MemRequestBytes int64 `json:"memRequestBytes" report:"MEM_REQ(Mi)"`

	Labels map[string]string `json:"labels,omitempty"`
}

// Fact 是一次采集拿到的全部原始事实。
//
// 用指针传递（*Fact）而不是值传递：它内部有多个 slice，
// 值拷贝虽然不会复制底层数组（slice header 只有 24 字节），
// 但对读代码的人来说语义模糊（"改了会不会影响外面？"）。
// 约定：**只读数据用指针传递，明确表示"共享、别改"**。
type Fact struct {
	Cluster     string    `json:"cluster"`
	CollectedAt time.Time `json:"collectedAt"`
	Nodes       []NodeFact `json:"nodes"`
	Pods        []PodFact  `json:"pods"`
}

// NodeCount / PodCount 是给模板（text/template）用的便捷方法。
// text/template 只能调用"无参数且有返回值"的方法，所以这些方法不能带参数。
func (f *Fact) NodeCount() int { return len(f.Nodes) }
func (f *Fact) PodCount() int  { return len(f.Pods) }

// ---------------------------------------------------------------------------
// 指标（Metric）与问题（Finding）
// ---------------------------------------------------------------------------

// Metric 是与 Prometheus 无关的指标中间表示。
//
// 为什么要自己定义一层，而不是直接 new prometheus.Gauge？
//   因为 report（JSON/Markdown）也要用这些指标。
//   如果直接依赖 prometheus 类型，报告模块就被监控库绑架了，
//   换 VictoriaMetrics / OpenTelemetry 时要改全项目。
// 做法：内部用 Metric，在 server 包里写一个适配器转成 prometheus.Metric
// （见 internal/server/prom.go）—— 这就是"适配器模式"。
type Metric struct {
	Name   string            `json:"name"`
	Help   string            `json:"help"`
	Type   string            `json:"type"` // gauge | counter
	Value  float64           `json:"value"`
	Labels map[string]string `json:"labels,omitempty"`
}

// Finding 是一条巡检结论（问题）。
//
// Key 字段的设计目的：去重与聚合。
// 形如 "node-not-ready/worker-01"，保证同一问题在多次采集中 ID 稳定，
// 这样告警系统才能做"这条告警是不是新的"判定。
// 没有稳定 ID 的告警 = 每次都在刷新的告警 = 迟早被值班同学静音。
type Finding struct {
	Key       string            `json:"key"`
	Rule      string            `json:"rule"`
	Severity  Severity          `json:"severity"`
	Resource  string            `json:"resource"` // node | pod | cluster
	Namespace string            `json:"namespace,omitempty"`
	Name      string            `json:"name,omitempty"`
	Message   string            `json:"message"`
	Advice    string            `json:"advice"`
	Labels    map[string]string `json:"labels,omitempty"`
}

// NewFinding 构造 Finding，并在 Key 为空时自动生成。
//
// 为什么不用构造函数 NewNodeFact 那种形式，只给 Finding 加？
// 因为 Finding 的 Key 有**业务约束**（必须稳定唯一），需要强制生成；
// 而 NodeFact 只是数据容器，直接用字面量更清晰。
// 经验法则：**有不变式（invariant）要保护的类型，才需要构造函数**。
func NewFinding(rule string, sev Severity, resource, namespace, name, message, advice string) Finding {
	return Finding{
		Key:       rule + "/" + resource + "/" + namespace + "/" + name,
		Rule:      rule,
		Severity:  sev,
		Resource:  resource,
		Namespace: namespace,
		Name:      name,
		Message:   message,
		Advice:    advice,
	}
}

// Summary 是报告的汇总统计。
type Summary struct {
	Total    int            `json:"total"`
	Critical int            `json:"critical"`
	Warn     int            `json:"warn"`
	Info     int            `json:"info"`
	ByRule   map[string]int `json:"byRule,omitempty"`
}

// Summarize 从问题列表计算汇总。
// 写成纯函数（输入 → 输出，无副作用），因此极易做单元测试。
func Summarize(fs []Finding) Summary {
	s := Summary{ByRule: make(map[string]int, 8)}
	for _, f := range fs {
		s.Total++
		switch f.Severity {
		case SeverityCritical:
			s.Critical++
		case SeverityWarn:
			s.Warn++
		case SeverityInfo:
			s.Info++
		}
		s.ByRule[f.Rule]++
	}
	return s
}

// Report 是最终交付物：原始事实 + 结论 + 汇总。
// 三层齐全，报告才有说服力：别人能自己验证你的结论（有 Fact），
// 也能一眼看到问题（有 Findings）。
type Report struct {
	Cluster     string        `json:"cluster"`
	GeneratedAt time.Time     `json:"generatedAt"`
	// Duration 类型直接用 time.Duration（底层 int64，单位纳秒）。
	// JSON 里必须标明单位（durationNs），否则调用方会当成毫秒 ——
	// 这种"单位误解"在跨系统对接时是经典事故来源。
	Duration time.Duration `json:"durationNs"`
	Fact        *Fact         `json:"fact,omitempty"`
	Metrics     []Metric      `json:"metrics,omitempty"`
	Findings    []Finding     `json:"findings"`
	Summary     Summary       `json:"summary"`
}

// SortFindings 按严重程度降序、再按 Key 升序排序。
//
// 为什么排序要稳定且确定？
// 因为报告要做 diff（今天 vs 昨天）。如果顺序随机，diff 会全是噪音。
// sort.Slice 不稳定，sort.SliceStable 稳定 —— 这里要的就是确定性，用 Stable。
func (r *Report) SortFindings() {
	sort.SliceStable(r.Findings, func(i, j int) bool {
		a, b := r.Findings[i], r.Findings[j]
		if a.Severity.Level() != b.Severity.Level() {
			return a.Severity.Level() > b.Severity.Level()
		}
		return a.Key < b.Key
	})
}
