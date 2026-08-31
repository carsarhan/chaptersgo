// Package inspect 把"采集 → 判定 → 汇总"串成一次完整的巡检。
//
// 这一层叫**编排层（orchestration）**，它自己不产生任何数据，
// 只负责把各模块按正确顺序组装起来。
//
// 为什么要有这一层？因为 collect（一次性）和 serve（周期性）都要跑同样的流程。
// 如果把组装逻辑写在 cli 里，serve 就得复制一遍 ——
// 两份代码会慢慢分叉，最后变成"命令行跑出来的和 API 返回的不一样"。
// 这是真实项目里最常见的腐化路径之一。
package inspect

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/ops/kubeeye/internal/checker"
	"github.com/ops/kubeeye/internal/collector"
	"github.com/ops/kubeeye/internal/model"
)

// Dependencies 是巡检需要的全部外部依赖。
//
// 用结构体传依赖而不是函数传 N 个参数：
//   - 参数多了以后 `New(src, reg, opts, 4, 30*time.Second, "", nil)` 根本没法读，
//     也极易把两个相邻的 time.Duration 传反（编译器查不出来）；
//   - 新增依赖时不用改所有调用点。
// 这个模式叫"参数对象"，在配置复杂时是标准做法。
type Dependencies struct {
	Source collector.DataSource
	// Collectors 是**已筛选过**的采集器列表。
	// 类型为切片而不是 *Registry：因为"选哪些采集器"是调用方（CLI）的决定，
	// 编排层不该再关心注册表这种容器细节 —— 职责划分要干净。
	Collectors  []collector.Collector
	CheckOpts   checker.Options
	Concurrency int
	Timeout     time.Duration
	ClusterName string
	Namespaces  []string
	Logger      *slog.Logger
}

// Inspector 执行一次完整巡检。
type Inspector struct {
	d   Dependencies
	log *slog.Logger
}

func New(d Dependencies) *Inspector {
	log := d.Logger
	if log == nil {
		log = slog.Default()
	}
	return &Inspector{d: d, log: log}
}

// Run 执行一次巡检，返回报告。
//
// 错误处理策略（重要设计决策）：
//   - 全部采集器失败 → 返回 error（本次结果不可信）
//   - 部分采集器失败 → 返回报告 + 日志告警（宁可给不完整的信息，也不要什么都不给）
//
// 为什么这样选？巡检工具的调用场景是"半夜收到告警，想快速知道哪儿坏了"。
// 此时"报告不完整但能看到 node 全挂了"远比"命令退出码 1"有用。
func (i *Inspector) Run(ctx context.Context) (*model.Report, error) {
	start := time.Now()

	// 【步骤 1】取出要跑的采集器
	cs := i.d.Collectors
	if len(cs) == 0 {
		return nil, fmt.Errorf("no collector registered")
	}

	// 【步骤 2】并发采集指标
	runner := collector.NewRunner(i.d.Source, i.d.Concurrency, i.d.Timeout)
	runOut := runner.Run(ctx, cs, i.d.Namespaces)
	i.log.Info("collect finished", "result", runOut)

	// 【步骤 3】拉取判定所需的原始事实。
	// 注意：这一趟 IO 与上面的采集是**重复**的（采集器内部也会 List）。
	// 这里故意保留重复，是为了保持职责清晰：
	//   采集器 = 生产指标（可能被裁剪，只输出聚合值）
	//   事实   = 规则判定所需的完整明细
	// 生产环境要消掉这趟重复 IO，做法是让采集器把 Fact 也放进 Result，
	// 由 Inspector 合并 —— 这一步留给读者在第 8 章做优化练习。
	fact, factErr := i.fetchFact(ctx)
	if factErr != nil {
		i.log.Warn("fetch fact failed", "err", factErr)
	}

	// 【步骤 4】规则判定
	rep := &model.Report{
		Cluster:     i.d.ClusterName,
		GeneratedAt: time.Now(),
		Fact:        fact,
		Metrics:     runOut.Metrics,
	}

	if fact != nil {
		checkOut := checker.New(i.d.CheckOpts).Run(ctx, fact)
		rep.Findings = checkOut.Findings
		rep.Summary = model.Summarize(checkOut.Findings)
		i.log.Info("check finished", "result", checkOut)

		// 规则执行出错也要暴露出来：静默失败会让人以为"没问题"。
		for _, e := range checkOut.Errors {
			i.log.Error("rule error", "err", e)
		}
		rep.SortFindings()
	}

	rep.Duration = time.Since(start)

	// 【步骤 5】决定是否算"整体失败"
	if runOut.OK == 0 {
		// errors.Join 把所有采集错误聚合成一个，
		// 上层用 errors.Is 依然能穿透找到具体的根因。
		return rep, errors.Join(append(runOut.Errors, factErr)...)
	}
	for _, e := range runOut.Errors {
		i.log.Error("collector error", "err", e)
	}
	return rep, nil
}

// fetchFact 拉取规则判定需要的原始事实。
func (i *Inspector) fetchFact(ctx context.Context) (*model.Fact, error) {
	// 单独设一个比总超时更短的超时：
	// 采集阶段可能已经耗时，如果这里再用同一个 deadline，
	// 就会拿到一个"即将过期"的 ctx，白白浪费一次已经付出的工作。
	// 经验：**每个独立 IO 阶段都应有自己的超时预算**。
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()

	nodes, err := i.d.Source.ListNodes(ctx)
	if err != nil {
		return nil, fmt.Errorf("list nodes: %w", err)
	}
	pods, err := i.d.Source.ListPods(ctx, i.d.Namespaces)
	if err != nil {
		return nil, fmt.Errorf("list pods: %w", err)
	}

	return &model.Fact{
		Cluster:     i.d.ClusterName,
		CollectedAt: time.Now(),
		Nodes:       nodes,
		Pods:        pods,
	}, nil
}
