// Package checker 基于采集到的事实做"判定"，产出问题（Finding）。
//
// 与 collector 的分工：collector 说"是什么"，checker 说"好不好"。
// 分开之后，加一条新规则只需要写一个文件 + Register 一行，
// 完全不碰采集逻辑 —— 这就是为什么值得多建一个包。
package checker

import (
	"context"
	"fmt"
	"sort"
	"sync"
	"time"

	"github.com/ops/kubeeye/internal/collector"
	"github.com/ops/kubeeye/internal/model"
)

// Options 是规则引擎的入参（阈值与开关）。
//
// 为什么不直接依赖 config 包？
//   解耦。checker 只关心"阈值是多少"，不关心"阈值从 yaml 还是 env 来"。
//   这样单测时可以直接构造 Options，不需要先造一份配置文件。
//   这是**依赖最小化原则**：每个包只依赖它真正需要的东西。
type Options struct {
	Workers        int
	PodPendingFor  time.Duration
	PodRestartHigh int32
	NodeVersionSkew string
	Disable        map[string]bool
}

// Rule 是单条巡检规则。
//
// 四个方法刚好够用：
//   ID       —— 稳定唯一标识，同时作为 Finding.Key 的前缀（告警去重靠它）
//   Severity —— 严重程度
//   Advice   —— 处置建议（**运维经验的载体**：告诉值班同学下一步干什么）
//   Check    —— 判定逻辑
//
// Advice 为什么是接口的一部分而不是写在 Finding 里？
//   因为同一条规则的处置建议是固定的，写成方法就不需要每个 Finding 重复携带，
//   也让"规则元数据"和"规则产出"清晰分离。
type Rule interface {
	ID() string
	Severity() model.Severity
	Advice() string
	Check(ctx context.Context, f *model.Fact, o Options) ([]model.Finding, error)
}

// defaultRules 是内置规则注册表。
//
// 用 slice 而不是 map：规则数量固定且需要稳定顺序（报告输出要确定性）。
// 只有需要按 key 查找时才用 map —— 选择数据结构的依据是**访问模式**，不是习惯。
var (
	mu          sync.Mutex
	defaultRules []Rule
)

// Register 注册一条规则。
//
// 用 mutex 而不是 RWMutex：Register 只在 init 阶段被调用几次，
// 读（Run）的频率也不高，不值得为 RWMutex 的复杂度买单。
// 但为什么还要加锁？因为 Go 的 init() 与包级变量初始化**可能并发**
// （多个包被并行 import 时），而且未来支持插件热加载时也需要。
// **并发安全要从第一天就设计，而不是等出事了再补。**
func Register(r Rule) {
	if r == nil || r.ID() == "" {
		panic("checker: rule must be non-nil with non-empty ID")
	}
	mu.Lock()
	defer mu.Unlock()
	defaultRules = append(defaultRules, r)
}

// Rules 返回已注册规则的快照（副本，避免调用方改动内部状态）。
func Rules() []Rule {
	mu.Lock()
	defer mu.Unlock()
	out := make([]Rule, len(defaultRules))
	copy(out, defaultRules)
	return out
}

// 编译期断言：确保函数式规则适配器实现了 Rule 接口。
var _ Rule = (*funcRule)(nil)

// Checker 并发执行规则。
type Checker struct {
	opts Options
}

func New(o Options) *Checker {
	if o.Workers <= 0 {
		o.Workers = 4
	}
	return &Checker{opts: o}
}

// CheckOutput 是规则引擎的产出。
type CheckOutput struct {
	Findings []model.Finding
	Errors   []error
	Skipped  []string
	Duration time.Duration
}

// Run 并发执行所有启用中的规则。
//
// 这里直接复用 collector.Run 这个泛型 worker pool —— 这就是泛型的价值：
// 同样的并发调度逻辑，输入 []Rule、输出 []Finding，一行都不用重写。
func (c *Checker) Run(ctx context.Context, f *model.Fact) *CheckOutput {
	start := time.Now()
	if f == nil {
		return &CheckOutput{Errors: []error{fmt.Errorf("nil fact")}}
	}

	all := Rules()

	// 先过滤掉被禁用的规则，再建任务。
	// 顺序很重要：如果先建任务再过滤，就白建了 goroutine。
	jobs := make([]collector.Job[[]model.Finding], 0, len(all))
	skipped := make([]string, 0)

	for _, r := range all {
		if c.opts.Disable[r.ID()] {
			skipped = append(skipped, r.ID())
			continue
		}
		// 循环变量捕获：Go 1.22+ 安全，但显式复制是跨版本兼容的好习惯，
		// 且能让读者立刻明白"这个闭包只依赖当前迭代的 r"。
		r := r
		jobs = append(jobs, collector.Job[[]model.Finding]{
			ID: r.ID(),
			Fn: func(ctx context.Context) ([]model.Finding, error) {
				return r.Check(ctx, f, c.opts)
			},
		})
	}

	out := &CheckOutput{Skipped: skipped}

	results := collector.Run(ctx, c.opts.Workers, jobs)
	for _, res := range results {
		if res.Err != nil {
			// 单条规则失败不影响其他规则 —— 与 Runner 的部分成功策略一致。
			// 这里保留原始 error（含 rule ID），方便定位是哪条规则写崩了。
			out.Errors = append(out.Errors, fmt.Errorf("rule %s: %w", res.ID, res.Err))
			continue
		}
		out.Findings = append(out.Findings, res.Value...)
	}

	// 排序必须在全部收集完之后做：并发结果顺序不确定，
	// 在各自 goroutine 里排序没有意义。
	// 排序目标：严重的排前面 + 顺序稳定（报告可 diff）。
	sort.SliceStable(out.Findings, func(i, j int) bool {
		a, b := out.Findings[i], out.Findings[j]
		if a.Severity.Level() != b.Severity.Level() {
			return a.Severity.Level() > b.Severity.Level()
		}
		return a.Key < b.Key
	})

	out.Duration = time.Since(start)
	return out
}

func (o *CheckOutput) String() string {
	return fmt.Sprintf("findings=%d errors=%d skipped=%d duration=%s",
		len(o.Findings), len(o.Errors), len(o.Skipped), o.Duration)
}
