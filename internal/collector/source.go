// Package collector 负责"把集群状态搬进内存"。
//
// 职责边界（非常重要，决定了整个项目的可维护性）：
//   collector 只回答"是什么"—— 产出原始事实（Fact）和指标（Metric）；
//   checker   才回答"好不好"—— 基于事实产出问题（Finding）。
//
// 为什么不合并？因为"采集"和"判定"的变化频率完全不同：
//   - 采集逻辑随 K8s API 版本变化（一年一次）
//   - 判定规则随团队经验积累变化（一周一次）
// 混在一起会导致每次加规则都要动采集代码，回归风险极大。
// 这就是软件工程里的**单一职责原则**，在 K8s 里对应 Informer（采集）与 Controller（判定）的分离。
package collector

import (
	"context"
	"fmt"
	"math/rand"
	"sync"
	"time"

	"github.com/ops/kubeeye/internal/model"
)

// DataSource 抽象"集群数据从哪来"。
//
// 这是整个项目**最重要的一个接口**，它带来三个好处：
//  1. 可以在没有集群的笔记本上开发 / 跑单元测试（mock 实现）
//  2. 换数据源（真实集群 / 多集群聚合 / 离线快照回放）不用改任何业务代码
//  3. 让 client-go 这个重量级依赖被隔离在 internal/k8s 一个包里
//
// 这就是**依赖倒置原则（DIP）**：高层策略（采集器）不依赖低层细节（client-go），
// 二者都依赖抽象。你在 kubelet、controller-runtime 里会看到大量同构设计。
type DataSource interface {
	// Name 用于日志与报告溯源（"这份数据来自哪"）。
	Name() string

	// ListNodes 返回全部节点的快照。
	// 签名里必须有 ctx：没有 ctx 的 IO 函数无法被取消、无法被超时，
	// 是 Go 里最典型的设计缺陷。client-go 所有 List 方法第一个参数都是 ctx，原因在此。
	ListNodes(ctx context.Context) ([]model.NodeFact, error)

	// ListPods 返回 Pod 列表。
	// namespaces 为空表示所有命名空间 —— 与 K8s API 语义保持一致，
	// 不要把 "" 翻译成 metav1.NamespaceAll 之外的新约定，减少心智负担。
	ListPods(ctx context.Context, namespaces []string) ([]model.PodFact, error)
}

// 编译期断言：确保 mockSource 实现了 DataSource。
//
// var _ Interface = (*Impl)(nil) 是 Go 项目的通用写法：
// 如果哪天 mockSource 少了一个方法，**编译期立即报错**，
// 而不是等到运行时某个接口赋值处才 panic。
// K8s 源码里满地都是这种断言，现在你知道它在防什么了。
var _ DataSource = (*mockSource)(nil)

// mockSource 生成一个确定性的假集群，用于本地开发与测试。
//
// "确定性"指：同一个 seed 永远产出同一份数据。
// 这对测试至关重要 —— 如果每次数据都随机，
// 单测就会变成"看运气通过"的 flaky test，比没有测试还糟。
type mockSource struct {
	mu    sync.Mutex
	rnd   *rand.Rand
	nodes []model.NodeFact
	pods  []model.PodFact
}

// NewMockSource 构造一个假集群数据源。
//
// 参数说明：
//   seed    —— 随机种子，传固定值保证可复现
//   nodes   —— 节点数量
//   pods    —— Pod 数量（会自动分配到各节点与命名空间）
func NewMockSource(seed int64, nodeCount, podCount int) DataSource {
	// 为什么不直接用 math/rand 的全局函数（rand.Intn）？
	//   1. 全局源带锁，高并发下有竞争；
	//   2. 全局源 Go 1.20 后默认随机种子，无法复现；
	//   3. *rand.Rand 的方法**不是并发安全的**，多个 goroutine 共用会数据竞争。
	// 所以：自己 New 一个，且在并发场景下用 mutex 保护（下面 ListNodes 里演示）。
	rnd := rand.New(rand.NewSource(seed))

	m := &mockSource{rnd: rnd}
	m.nodes = m.buildNodes(nodeCount)
	m.pods = m.buildPods(podCount)
	return m
}

func (m *mockSource) Name() string { return "mock" }

func (m *mockSource) ListNodes(ctx context.Context) ([]model.NodeFact, error) {
	// 真实数据源里这一步是网络 IO，必须检查 ctx；
	// mock 里也照做，是为了让"接口契约"在两种实现下一致 ——
	// 否则 mock 能过的测试，真实环境会因为 ctx 处理不当而挂。
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	// 为什么要加锁？因为 *rand.Rand 非并发安全，
	// 而且下面的 append 到共享 slice 也存在竞争。
	// 更重要的原因见返回值：我们返回的是**副本**。
	m.mu.Lock()
	defer m.mu.Unlock()

	// 返回副本而不是内部 slice！
	// 直接 return m.nodes 会让调用方拿到底层数组的引用，
	// 调用方 append 或改元素会污染数据源内部状态，
	// 而且多个并发采集器共享同一个 slice 会数据竞争。
	// 这类 bug 极难排查（现象是"数据偶尔不对"），务必养成习惯。
	out := make([]model.NodeFact, len(m.nodes))
	copy(out, m.nodes)
	return out, nil
}

func (m *mockSource) ListPods(ctx context.Context, namespaces []string) ([]model.PodFact, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	m.mu.Lock()
	defer m.mu.Unlock()

	// 无 namespace 过滤时走快路径：一次性拷贝。
	if len(namespaces) == 0 {
		out := make([]model.PodFact, len(m.pods))
		copy(out, m.pods)
		return out, nil
	}

	// 有过滤条件时：预分配 0 容量，避免小结果集占用大内存。
	// 这里不用 make([]PodFact, 0, len(m.pods))，
	// 因为过滤后通常远小于总量，预分配是浪费。
	// （反之，若确定结果接近总量，预分配能减少扩容拷贝 —— 权衡点在这里。）
	set := make(map[string]struct{}, len(namespaces))
	for _, ns := range namespaces {
		set[ns] = struct{}{}
	}

	out := make([]model.PodFact, 0)
	for _, p := range m.pods {
		if _, ok := set[p.Namespace]; ok {
			out = append(out, p)
		}
	}
	return out, nil
}

// buildNodes 构造节点拓扑。
// 刻意注入了典型故障场景（NotReady、DiskPressure、被 cordon、版本不一致），
// 这样你不用真的搞坏集群，也能看到完整的巡检报告长什么样。
func (m *mockSource) buildNodes(n int) []model.NodeFact {
	if n < 3 {
		n = 3
	}
	nodes := make([]model.NodeFact, 0, n)
	for i := 0; i < n; i++ {
		roles := "worker"
		if i < 3 {
			roles = "control-plane"
		}

		ready := "True"
		conds := []model.Condition{{Type: "Ready", Status: "True", Reason: "KubeletReady"}}

		// 注入故障：每 7 个节点造一个 NotReady，模拟真实集群的偶发故障。
		if i > 0 && i%7 == 0 {
			ready = "False"
			conds = []model.Condition{{
				Type:    "Ready",
				Status:  "False",
				Reason:  "KubeletNotReady",
				Message: "container runtime network not ready",
			}}
		}
		// 注入压力：每 5 个节点造一个磁盘压力。
		if i > 0 && i%5 == 0 {
			conds = append(conds, model.Condition{
				Type:   "DiskPressure",
				Status: "True",
				Reason: "KubeletHasDiskPressure",
			})
		}

		// 版本：绝大多数是 v1.29.4，少数是旧版本 —— 用于验证版本漂移规则。
		ver := "v1.29.4"
		if i == n-1 {
			ver = "v1.28.2"
		}

		nodes = append(nodes, model.NodeFact{
			Name:             fmt.Sprintf("node-%02d", i),
			Roles:            roles,
			Ready:            ready,
			KubeletVersion:   ver,
			CPUCapacityMilli: int64(4000 + m.rnd.Intn(12000)),     // 4 ~ 16 核
			MemCapacityBytes: int64(8+m.rnd.Intn(56)) * 1024 * 1024 * 1024, // 8 ~ 64 GiB
			AllocatablePods:  110,
			Unschedulable:    i > 0 && i%11 == 0, // 偶尔有节点被 cordon
			Conditions:       conds,
			Labels: map[string]string{
				"kubernetes.io/os":   "linux",
				"topology.kubernetes.io/zone": fmt.Sprintf("zone-%c", 'a'+i%3),
			},
		})
	}
	return nodes
}

// buildPods 构造 Pod 列表，同样注入典型故障：CrashLoop、长期 Pending、高重启。
func (m *mockSource) buildPods(n int) []model.PodFact {
	namespaces := []string{"default", "kube-system", "monitoring", "ingress-nginx"}
	owners := []string{"Deployment", "StatefulSet", "DaemonSet", ""}

	pods := make([]model.PodFact, 0, n)
	for i := 0; i < n; i++ {
		ns := namespaces[m.rnd.Intn(len(namespaces))]
		total := 1 + m.rnd.Intn(2)
		ready := total

		phase := "Running"
		restarts := int32(m.rnd.Intn(3))

		switch {
		case i%13 == 0: // CrashLoopBackOff
			phase = "Running"
			ready = 0
			restarts = int32(20 + m.rnd.Intn(200))
		case i%17 == 0: // 长期 Pending（调度不下去）
			phase = "Pending"
			ready = 0
		case i%19 == 0: // 失败
			phase = "Failed"
			ready = 0
		}

		owner := owners[m.rnd.Intn(len(owners))]
		ownerName := ""
		if owner != "" {
			ownerName = owner + "/app-" + fmt.Sprint(m.rnd.Intn(20))
		}

		// Pending 的 Pod 刻意给一个很老的创建时间，用来触发"Pending 过久"规则。
		age := time.Duration(m.rnd.Intn(72)) * time.Hour
		if phase == "Pending" {
			age = 2*time.Hour + time.Duration(m.rnd.Intn(180))*time.Minute
		}

		pods = append(pods, model.PodFact{
			Namespace:       ns,
			Name:            fmt.Sprintf("pod-%04d", i),
			Node:            fmt.Sprintf("node-%02d", m.rnd.Intn(8)),
			Phase:           phase,
			Owner:           ownerName,
			ReadyContainers: ready,
			TotalContainers: total,
			Restarts:        restarts,
			CreatedAt:       time.Now().Add(-age),
			// 约 1/4 的 Pod 没设置 requests —— 真实集群里这是常态，
			// 也是"节点资源看似够用但调度失败"的元凶之一。
			CPURequestMilli: pickOrZero(m.rnd, int64(50+m.rnd.Intn(950))),
			MemRequestBytes: pickOrZero(m.rnd, int64(64+m.rnd.Intn(960))*1024*1024),
		})
	}
	return pods
}

// pickOrZero 有 25% 概率返回 0，模拟"未设置资源请求"的 Pod。
func pickOrZero(rnd *rand.Rand, v int64) int64 {
	if rnd.Intn(4) == 0 {
		return 0
	}
	return v
}
