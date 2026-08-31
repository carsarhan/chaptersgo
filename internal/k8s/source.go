//go:build k8s

// Package k8s 用 client-go 实现真实的集群数据源。
//
// 【构建标签（build tag）的作用】
// 这个文件只在 `go build -tags k8s` 时参与编译。
// 为什么要这样做？
//   client-go 及其传递依赖有上百个包、几十 MB 源码，
//   引入它会让 go mod download 与首次编译变得很慢，
//   而且在没有集群的机器上做练习时完全用不到它。
//
// 用 build tag 把它隔离出来，效果是：
//   - 默认构建：零 K8s 依赖，`go run ./cmd/kubeeye collect` 立刻能跑（mock 模式）
//   - 需要接真集群：go get client-go 后 `go build -tags k8s ./...`
//
// 这也是 K8s 生态项目的常见做法，例如：
//   provider 相关代码用 `//go:build !providerless` 隔离
//   平台相关代码用 `//go:build linux` / `//go:build windows` 隔离
// 你现在知道了：文件名后缀（xxx_linux.go）只是 build tag 的语法糖。
package k8s

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/ops/kubeeye/internal/collector"
	"github.com/ops/kubeeye/internal/model"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/tools/clientcmd"
)

// 编译期断言：确保 *Source 实现了 DataSource。
// 有了它，即使这个文件默认不参与编译，
// 一旦你用 -tags k8s 构建，任何接口不匹配都会立刻暴露。
var _ collector.DataSource = (*Source)(nil)

// Source 是基于 client-go 的数据源实现。
//
// 注意它持有的是 **kubernetes.Interface（接口）** 而不是 *kubernetes.Clientset（具体类型）。
// 这是为了可测试性：单测里可以传 *fake.Clientset（client-go 自带的 fake 包），
// 不用真的连集群。你会在所有成熟的 K8s 项目里看到这个约定。
type Source struct {
	client kubernetes.Interface
}

// New 从 kubeconfig 构建客户端。
//
// 参数为空时的查找顺序（clientcmd 的默认行为，与 kubectl 完全一致）：
//   1. --kubeconfig 指定
//   2. $KUBECONFIG 环境变量（支持多个文件，用 : 分隔）
//   3. ~/.kube/config
//   4. in-cluster 配置（Pod 里的 ServiceAccount）
//
// 第 4 点很关键：它意味着同一个二进制
//   在笔记本上直接读 ~/.kube/config，
//   部署进集群后自动用 Pod 的 SA 认证，
// 无需改一行代码 —— 这就是"云原生应用"的配置哲学。
func New(kubeconfig, kubeContext string) (*Source, error) {
	// loadingRules 描述"去哪里找 kubeconfig"，
	// ConfigOverrides 描述"覆盖哪些字段"。
	// 这种"规则 + 覆盖"的组合方式在 client-go 里到处都是（包括 Helm）。
	rules := clientcmd.NewDefaultClientConfigLoadingRules()
	if kubeconfig != "" {
		rules.ExplicitPath = kubeconfig
	}
	overrides := &clientcmd.ConfigOverrides{}
	if kubeContext != "" {
		overrides.CurrentContext = kubeContext
	}

	cfg, err := clientcmd.NewNonInteractiveDeferredLoadingClientConfig(
		rules, overrides).ClientConfig()
	if err != nil {
		return nil, fmt.Errorf("build kubeconfig: %w", err)
	}

	// 【生产必备】调高客户端限流。
	// 默认值是 QPS=5、Burst=10，意味着每秒最多 5 个请求。
	// 对巡检工具来说，List 几百个 Pod 会触发大量限流等待，
	// 表现为"工具莫名其妙很慢"。
	// 但也不要调太高：APIServer 是被整个集群共享的关键组件，
	// 打挂它等于制造一次 P0 故障。20/40 是常见的稳妥值。
	cfg.QPS = 20
	cfg.Burst = 40

	client, err := kubernetes.NewForConfig(cfg)
	if err != nil {
		return nil, fmt.Errorf("create clientset: %w", err)
	}
	return &Source{client: client}, nil
}

func (s *Source) Name() string { return "k8s" }

// ListNodes 拉取节点并转换成内部模型。
func (s *Source) ListNodes(ctx context.Context) ([]model.NodeFact, error) {
	// List 的第二个参数是 metav1.ListOptions。
	// 生产代码里一定要关心 ResourceVersion 与 Limit：
	//   - 不设 Limit：一次拉回全部对象，大集群会产生几十 MB 的响应；
	//   - 设 Limit 可以分页（配合 Continue token）。
	// 这里简化处理，但第 8 章的性能优化练习会要求你补上分页。
	list, err := s.client.CoreV1().Nodes().List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, fmt.Errorf("list nodes: %w", err)
	}

	// 预分配精确容量：list.Items 的长度已知，
	// 避免 append 过程中反复扩容（每次扩容都要拷贝整个底层数组）。
	out := make([]model.NodeFact, 0, len(list.Items))
	for i := range list.Items {
		// 用下标取 &list.Items[i] 而不是 `for _, n := range list.Items`：
		// range 的拷贝版本会复制整个 Node 对象（几百个字段，数 KB），
		// 500 个节点就是几 MB 的无谓拷贝。
		// 这是 Go 性能优化里最常见的"免费午餐"。
		n := &list.Items[i]

		out = append(out, model.NodeFact{
			Name:  n.Name,
			Roles: nodeRoles(n),
			Ready: conditionStatus(n.Status.Conditions, corev1.NodeReady),
			KubeletVersion: n.Status.NodeInfo.KubeletVersion,

			// Quantity → 整数。
			// 为什么用 MilliValue() 而不是直接读 String()？
			//   Quantity 的字符串可能是 "4"、"1500m"、"0.5" 等多种写法，
			//   自己解析等于重新实现 K8s 的量纲逻辑（而且容易漏掉 Ki/Mi/Gi 后缀）。
			//   MilliValue() / Value() 是官方提供的无损转换，必须用它们。
			CPUCapacityMilli: n.Status.Capacity.Cpu().MilliValue(),
			MemCapacityBytes: n.Status.Capacity.Memory().Value(),
			AllocatablePods:  n.Status.Allocatable.Pods().Value(),

			Unschedulable: n.Spec.Unschedulable,
			Conditions:    convertConditions(n.Status.Conditions),
			Labels:        n.Labels,
		})
	}
	return out, nil
}

// ListPods 拉取 Pod。
//
// namespaces 为空 → 全命名空间（用 metav1.NamespaceAll 显式表达，
// 比传空字符串更可读）。
func (s *Source) ListPods(ctx context.Context, namespaces []string) ([]model.PodFact, error) {
	out := make([]model.PodFact, 0, 128)

	targets := namespaces
	if len(targets) == 0 {
		targets = []string{metav1.NamespaceAll}
	}

	for _, ns := range targets {
		list, err := s.client.CoreV1().Pods(ns).List(ctx, metav1.ListOptions{})
		if err != nil {
			return nil, fmt.Errorf("list pods in %q: %w", ns, err)
		}
		for i := range list.Items {
			p := &list.Items[i]
			out = append(out, convertPod(p))
		}
	}
	return out, nil
}

// convertPod 把 corev1.Pod 转成内部的 PodFact。
//
// 【反腐层（ACL）的典型实现】
// 所有 K8s 特有概念（OwnerReferences、ContainerStatuses、Quantity）
// 都在这一层被"翻译"成我们自己的领域语言。
// 好处：
//   1. 上层代码完全不 import k8s.io/api，K8s 版本升级只影响这一个文件；
//   2. 单测可以直接构造 PodFact，不用构造完整的 corev1.Pod（那需要几十个字段）。
func convertPod(p *corev1.Pod) model.PodFact {
	f := model.PodFact{
		Namespace:       p.Namespace,
		Name:            p.Name,
		Node:            p.Spec.NodeName,
		Phase:           string(p.Status.Phase),
		TotalContainers: len(p.Spec.Containers),
		CreatedAt:       p.CreationTimestamp.Time,
		Labels:          p.Labels,
	}

	// Owner：跳过 ReplicaSet，直接上溯到 Deployment。
	// 为什么？因为 ReplicaSet 的名字带随机后缀（nginx-7d8b49557c），
	// 对人毫无意义；值班同学需要知道的是"去改哪个 Deployment"。
	// 这体现了"数据要为人服务"的设计取向。
	f.Owner = resolveOwner(p)

	// 汇总所有容器的重启次数与就绪数。
	// 注意：重启次数在 ContainerStatuses 里，不在 Pod 级别 ——
	// 一个 Pod 里多个容器要累加。很多新手只取 [0] 就漏了数据。
	var restarts int32
	ready := 0
	for _, cs := range p.Status.ContainerStatuses {
		restarts += cs.RestartCount
		if cs.Ready {
			ready++
		}
	}
	f.Restarts = restarts
	f.ReadyContainers = ready

	// 累加所有容器的 requests。
	// 用指针接收者累加会更快？不 —— 这里用局部变量最后赋值，
	// 可读性优先，且编译器会做逃逸分析与优化。
	for _, c := range p.Spec.Containers {
		f.CPURequestMilli += c.Resources.Requests.Cpu().MilliValue()
		f.MemRequestBytes += c.Resources.Requests.Memory().Value()
	}

	return f
}

// resolveOwner 找到 Pod 的顶层控制器。
func resolveOwner(p *corev1.Pod) string {
	if len(p.OwnerReferences) == 0 {
		return "" // 裸 Pod：无人管理，本身也是值得关注的情况
	}
	ref := p.OwnerReferences[0]
	if ref.Kind == "ReplicaSet" {
		// ReplicaSet 名字规则：<Deployment名>-<随机hash>
		// 去掉最后一段 hash 就得到 Deployment 名。
		// 更严谨的做法是再 Get 一次 ReplicaSet 读它的 OwnerReference，
		// 但那会在 5000 个 Pod 时多 5000 次 API 调用（会被限流）。
		// **这里选择用命名约定换取性能** —— 真实项目里常见的取舍，
		// 关键是把它写清楚（并且知道在什么情况下会失效）。
		if i := strings.LastIndex(ref.Name, "-"); i > 0 {
			return "Deployment/" + ref.Name[:i]
		}
	}
	return ref.Kind + "/" + ref.Name
}

// nodeRoles 从 label 推导节点角色。
//
// K8s 没有"节点角色"这个字段，它是社区约定：
//   node-role.kubernetes.io/control-plane  （1.24+）
//   node-role.kubernetes.io/master         （旧版本，已废弃）
// 处理兼容性的正确姿势：新旧都认，但优先新。
func nodeRoles(n *corev1.Node) string {
	var roles []string
	for k := range n.Labels {
		switch {
		case strings.HasPrefix(k, "node-role.kubernetes.io/control-plane"),
			strings.HasPrefix(k, "node-role.kubernetes.io/master"):
			roles = append(roles, "control-plane")
		case strings.HasPrefix(k, "node-role.kubernetes.io/"):
			roles = append(roles, strings.TrimPrefix(k, "node-role.kubernetes.io/"))
		}
	}
	if len(roles) == 0 {
		return "worker"
	}
	return strings.Join(roles, ",")
}

// conditionStatus 取指定类型的 Condition 状态。
func conditionStatus(conds []corev1.NodeCondition, t corev1.NodeConditionType) string {
	for _, c := range conds {
		if c.Type == t {
			return string(c.Status)
		}
	}
	return "Unknown"
}

func convertConditions(conds []corev1.NodeCondition) []model.Condition {
	out := make([]model.Condition, 0, len(conds))
	for _, c := range conds {
		out = append(out, model.Condition{
			Type:    string(c.Type),
			Status:  string(c.Status),
			Reason:  c.Reason,
			Message: c.Message,
		})
	}
	return out
}

// 保持 time 包被引用（下一章加入"采集耗时"指标时会用到）
var _ = time.Second
