package checker

import (
	"context"
	"fmt"
	"sort"
	"time"

	"github.com/ops/kubeeye/internal/model"
)

// funcRule 把"一组函数字段"适配成 Rule 接口。
//
// 【这个模式必须掌握：函数适配器 / AdapterFunc】
// 如果每条规则都写一个 struct + 4 个方法，9 条规则就是 9 × 15 = 135 行样板代码，
// 而真正有用的判定逻辑只有几行。
//
// 标准库里到处都是这个模式：
//   http.HandlerFunc   —— 把 func(w,r) 适配成 http.Handler 接口
//   csv.Reader 的各类钩子、flag.ValueFunc 等
// 它的本质是：**Go 没有"函数实现接口"的语法，所以用一个结构体持有函数，
// 再让这个结构体去实现接口。**
//
// 什么时候用 funcRule，什么时候写独立 struct？
//   - 无状态、逻辑短 → funcRule（省样板）
//   - 有配置状态、需要多个辅助方法、要单测内部步骤 → 独立 struct
type funcRule struct {
	id     string
	sev    model.Severity
	advice string
	fn     func(ctx context.Context, f *model.Fact, o Options) ([]model.Finding, error)
}

func (r *funcRule) ID() string       { return r.id }
func (r *funcRule) Severity() model.Severity { return r.sev }
func (r *funcRule) Advice() string   { return r.advice }
func (r *funcRule) Check(ctx context.Context, f *model.Fact, o Options) ([]model.Finding, error) {
	if r.fn == nil {
		return nil, nil // 没有判定逻辑 = 不产出任何问题，而不是报错
	}
	return r.fn(ctx, f, o)
}

// init 在包被 import 时自动执行，完成内置规则注册。
//
// init() 的优缺点（面试常问，也是真实项目里容易踩的坑）：
//   优点：调用方只要 import 这个包，规则就自动可用，零配置；
//   + 缺点：注册时机不可控、无法传参、出错只能 panic、测试时难以隔离。
//
// 所以 init() 只适合"注册无状态常量"，本项目正是如此。
// 一旦需要 IO 或配置，就应该改成显式的 RegisterAll(cfg) 函数。
//
// K8s 里同样的模式：k8s.io/api 的每个 Group 都有 addKnownTypes() + SchemeBuilder.Register(...)，
// 由 init() 触发 —— 看懂这里，你就能看懂 client-go 的 scheme 注册流程。
func init() {
	Register(&funcRule{
		id:  "node-not-ready",
		sev: model.SeverityCritical,
		advice: "1) kubectl describe node 看 Events；2) 上机检查 kubelet/containerd 状态；" +
			"3) 检查磁盘、内存、PID 是否触发 kubelet 驱逐阈值；4) 短期可先 cordon 止血。",
		fn: func(ctx context.Context, f *model.Fact, o Options) ([]model.Finding, error) {
			findings := make([]model.Finding, 0)
			for _, n := range f.Nodes {
				if n.Ready == "True" {
					continue
				}
				reason := ""
				for _, c := range n.Conditions {
					if c.Type == "Ready" {
						reason = c.Message
						if reason == "" {
							reason = c.Reason
						}
					}
				}
				findings = append(findings, model.NewFinding(
					"node-not-ready", model.SeverityCritical, "node", "", n.Name,
					fmt.Sprintf("节点 %s 处于 NotReady 状态（%s）", n.Name, reason),
					"1) kubectl describe node；2) 检查 kubelet/containerd；3) 必要时 cordon 止血。",
				))
			}
			return findings, nil
		},
	})

	Register(&funcRule{
		id:     "node-disk-pressure",
		sev:    model.SeverityWarn,
		advice: "清理镜像（crictl rmi --prune）、清理 /var/log/pods 与 evicted Pod；检查 kubelet 的 imageGCHighThresholdPercent。",
		fn: func(ctx context.Context, f *model.Fact, o Options) ([]model.Finding, error) {
			findings := make([]model.Finding, 0)
			for _, n := range f.Nodes {
				for _, c := range n.Conditions {
					if c.Type != "DiskPressure" || c.Status != "True" {
						continue
					}
					findings = append(findings, model.NewFinding(
						"node-disk-pressure", model.SeverityWarn, "node", "", n.Name,
						fmt.Sprintf("节点 %s 触发 DiskPressure，新 Pod 将不会被调度到该节点", n.Name),
						"清理无用镜像与日志；检查 imageGCHighThresholdPercent 配置。",
					))
				}
			}
			return findings, nil
		},
	})

	Register(&funcRule{
		id:     "node-unschedulable",
		sev:    model.SeverityInfo,
		advice: "确认是否为主动维护；若忘记 uncordon，节点容量会长期浪费。",
		fn: func(ctx context.Context, f *model.Fact, o Options) ([]model.Finding, error) {
			findings := make([]model.Finding, 0)
			for _, n := range f.Nodes {
				if !n.Unschedulable {
					continue
				}
				findings = append(findings, model.NewFinding(
					"node-unschedulable", model.SeverityInfo, "node", "", n.Name,
					fmt.Sprintf("节点 %s 已被 cordon（不可调度）", n.Name),
					"确认维护是否结束，结束后执行 kubectl uncordon "+n.Name,
				))
			}
			return findings, nil
		},
	})

	Register(&funcRule{
		id:     "node-version-skew",
		sev:    model.SeverityWarn,
		advice: "统一 kubelet 版本。K8s 只保证 kube-apiserver 与 kubelet 相差不超过 3 个 minor 版本。",
		fn: func(ctx context.Context, f *model.Fact, o Options) ([]model.Finding, error) {
			if len(f.Nodes) == 0 {
				return nil, nil
			}
			// 以"多数派版本"为基准，而不是取第一个节点的版本。
			// 为什么？如果第一个节点恰好是刚升级的，其余 20 个都会被误报为漂移。
			// 这个思路叫"基线自学习"，在没有明确期望值时非常好用。
			baseline := o.NodeVersionSkew
			if baseline == "" {
				baseline = majorityVersion(f.Nodes)
			}

			findings := make([]model.Finding, 0)
			for _, n := range f.Nodes {
				if n.KubeletVersion == baseline {
					continue
				}
				findings = append(findings, model.NewFinding(
					"node-version-skew", model.SeverityWarn, "node", "", n.Name,
					fmt.Sprintf("节点 %s 的 kubelet 版本为 %s，与集群多数派 %s 不一致",
						n.Name, n.KubeletVersion, baseline),
					"排期统一 kubelet 版本，避免 API 兼容性问题与调度行为差异。",
				))
			}
			return findings, nil
		},
	})

	Register(&funcRule{
		id:     "pod-crashloop",
		sev:    model.SeverityCritical,
		advice: "kubectl logs --previous 看上一次崩溃原因；常见：配置错误、依赖未就绪、OOMKilled、liveness 探针过严。",
		fn: func(ctx context.Context, f *model.Fact, o Options) ([]model.Finding, error) {
			threshold := o.PodRestartHigh
			if threshold <= 0 {
				threshold = 10 // 兜底默认值：Options 是外部传入的，不能假设它合法
			}
			findings := make([]model.Finding, 0)
			for _, p := range f.Pods {
				// 判定条件要"与"不要"或"：
				// 重启多但容器已就绪，说明**曾经**崩过、现在好了 —— 那是 info 级历史信息；
				// 重启多**且**当前未就绪，才是正在进行的故障，必须 critical。
				// 这种"条件组合的语义"直接决定告警准确率，是规则引擎的核心价值。
				if p.Restarts < threshold || p.ReadyContainers >= p.TotalContainers {
					continue
				}
				findings = append(findings, model.NewFinding(
					"pod-crashloop", model.SeverityCritical, "pod", p.Namespace, p.Name,
					fmt.Sprintf("Pod %s/%s 重启 %d 次且当前未就绪（%d/%d），疑似 CrashLoopBackOff",
						p.Namespace, p.Name, p.Restarts, p.ReadyContainers, p.TotalContainers),
					"kubectl logs --previous 查看上次崩溃日志；检查探针与资源限制。",
				))
			}
			return findings, nil
		},
	})

	Register(&funcRule{
		id:  "pod-pending-too-long",
		sev: model.SeverityWarn,
		advice: "kubectl describe pod 看 Events：常见为资源不足、节点亲和性不匹配、" +
			"PVC 未绑定、污点未容忍。",
		fn: func(ctx context.Context, f *model.Fact, o Options) ([]model.Finding, error) {
			limit := o.PodPendingFor
			if limit <= 0 {
				limit = 5 * time.Minute
			}
			now := time.Now()
			findings := make([]model.Finding, 0)
			for _, p := range f.Pods {
				if p.Phase != "Pending" {
					continue
				}
				// 年龄阈值判断：注意用 CreatedAt（时间点）而不是预先算好的 age，
				// 见 model.PodFact.CreatedAt 的注释。
				age := now.Sub(p.CreatedAt)
				if age < limit {
					continue
				}
				findings = append(findings, model.NewFinding(
					"pod-pending-too-long", model.SeverityWarn, "pod", p.Namespace, p.Name,
					fmt.Sprintf("Pod %s/%s 已 Pending %s，超过阈值 %s",
						p.Namespace, p.Name, age.Round(time.Second), limit),
					"kubectl describe pod 查看调度失败原因（资源/亲和性/PVC/污点）。",
				))
			}
			return findings, nil
		},
	})

	Register(&funcRule{
		id:     "pod-not-ready",
		sev:    model.SeverityWarn,
		advice: "检查 readiness 探针与依赖服务；若长期未就绪，Service Endpoints 会缺失该 Pod 导致流量受损。",
		fn: func(ctx context.Context, f *model.Fact, o Options) ([]model.Finding, error) {
			findings := make([]model.Finding, 0)
			for _, p := range f.Pods {
				if p.Phase != "Running" || p.ReadyContainers >= p.TotalContainers {
					continue
				}
				findings = append(findings, model.NewFinding(
					"pod-not-ready", model.SeverityWarn, "pod", p.Namespace, p.Name,
					fmt.Sprintf("Pod %s/%s 处于 Running 但容器未全部就绪（%d/%d）",
						p.Namespace, p.Name, p.ReadyContainers, p.TotalContainers),
					"检查 readiness 探针与依赖；确认是否需要从 Service 摘除。",
				))
			}
			return findings, nil
		},
	})

	Register(&funcRule{
		id:     "pod-failed",
		sev:    model.SeverityCritical,
		advice: "确认是否被上层控制器重建；Job 类失败需看退出码，Deployment 类失败通常是启动命令错误。",
		fn: func(ctx context.Context, f *model.Fact, o Options) ([]model.Finding, error) {
			findings := make([]model.Finding, 0)
			for _, p := range f.Pods {
				if p.Phase != "Failed" {
					continue
				}
				findings = append(findings, model.NewFinding(
					"pod-failed", model.SeverityCritical, "pod", p.Namespace, p.Name,
					fmt.Sprintf("Pod %s/%s 处于 Failed 状态（节点 %s）", p.Namespace, p.Name, p.Node),
					"查看退出码与日志；确认控制器是否会重建。",
				))
			}
			return findings, nil
		},
	})

	Register(&funcRule{
		id:     "pod-without-requests",
		sev:    model.SeverityInfo,
		advice: "为业务 Pod 设置 requests/limits，并考虑用 LimitRange 设置命名空间默认值。",
		fn: func(ctx context.Context, f *model.Fact, o Options) ([]model.Finding, error) {
			findings := make([]model.Finding, 0)
			for _, p := range f.Pods {
				// 只统计 Running 的：已结束的 Pod 没有设置 requests 的意义。
				if p.Phase != "Running" {
					continue
				}
				if p.CPURequestMilli > 0 && p.MemRequestBytes > 0 {
					continue
				}
				findings = append(findings, model.NewFinding(
					"pod-without-requests", model.SeverityInfo, "pod", p.Namespace, p.Name,
					fmt.Sprintf("Pod %s/%s 未设置完整的 requests（cpu=%dm, mem=%dMi）",
						p.Namespace, p.Name, p.CPURequestMilli, p.MemRequestBytes/1024/1024),
					"补齐 requests；或用 LimitRange 给命名空间设默认值。",
				))
			}
			return findings, nil
		},
	})
}

// majorityVersion 返回出现次数最多的 kubelet 版本。
//
// 平局时返回字典序较大的版本（由 map 遍历 + 严格大于比较决定）。
// 这里**必须**保持确定性：如果平局时结果随机，
// 同一份数据两次巡检会给出不同的"漂移节点"，报告失去可比性。
func majorityVersion(nodes []model.NodeFact) string {
	counts := make(map[string]int, 4)
	for _, n := range nodes {
		if n.KubeletVersion == "" {
			continue
		}
		counts[n.KubeletVersion]++
	}

	best := ""
	bestCount := 0
	// map 遍历顺序是随机的（Go 刻意如此，防止开发者依赖顺序）。
	// 所以"平局时的胜负"必须用额外的确定性规则打破，否则结果不可复现。
	keys := make([]string, 0, len(counts))
	for k := range counts {
		keys = append(keys, k)
	}
	// 先按 key 排序，再线性扫描取最大 —— 保证同样的输入永远得到同样的输出。
	sort.Strings(keys)

	for _, k := range keys {
		if counts[k] > bestCount {
			best, bestCount = k, counts[k]
		}
	}
	return best
}
