package collector

import (
	"context"
	"fmt"
	"sync"

	"github.com/ops/kubeeye/internal/errorsx"
	"github.com/ops/kubeeye/internal/model"
)

// Result 是单个采集器的产出。
//
// 只有 Metrics、没有 Findings —— 这是刻意的（职责边界见 source.go 的包注释）。
type Result struct {
	Collector string          `json:"collector"`
	Metrics   []model.Metric  `json:"metrics"`
	Duration  int64           `json:"durationMs"`
}

// Collector 是采集器需要实现的接口。
//
// 接口设计的一条经验：**方法越少越好**。
// 这里 3 个方法已经是"最小可用"：
//   Name/Description —— 供 CLI `--collectors=node,pod` 过滤与 `rules` 命令展示
//   Collect          —— 唯一的业务方法
//
// 反面例子：一个接口有 12 个方法，实现它的成本极高，
// mock 时要写 12 个空方法 —— 这就是所谓的"接口污染"。
// Go 标准库的 io.Reader 只有一个方法，是最佳实践的典范。
type Collector interface {
	Name() string
	Description() string
	Collect(ctx context.Context, src DataSource, namespaces []string) (*Result, error)
}

// 编译期断言：把所有内置采集器集中断言一次。
// 好处：新增采集器时如果忘了实现某个方法，go build 就报错，
// 不用等到运行时才暴露。这一行抵得上好几个测试用例。
var (
	_ Collector = (*nodeCollector)(nil)
	_ Collector = (*podCollector)(nil)
)

// Registry 是采集器的注册表（容器）。
//
// 为什么需要注册表，而不是在 Run 里写死 []Collector{node, pod}？
//   1. **可扩展**：新增采集器只需 Register 一行，核心流程零改动（开闭原则）；
//   2. **可配置**：CLI 的 --collectors=node 需要按名字查表；
//   3. **可插拔**：internal/k8s 里的采集器通过 init() 注册进来，
//      主流程完全不知道它的存在。
//
// 同样的模式在 K8s 里叫 Scheme / SchemeBuilder，
// 在 Prometheus 里叫 Registerer，在 database/sql 里叫 driver.Register。
// 吃透这一个模式，你能读懂大半云原生项目的启动流程。
type Registry struct {
	mu    sync.RWMutex
	items map[string]Collector
	order []string // 保留注册顺序，保证输出稳定（map 遍历是随机的！）
}

func NewRegistry() *Registry {
	return &Registry{items: make(map[string]Collector, 8)}
}

// Register 注册一个采集器。重复注册同名采集器会报错而不是静默覆盖 ——
// 静默覆盖会导致"我明明注册了，怎么没生效"的灵异事件。
func (r *Registry) Register(c Collector) error {
	if c == nil {
		return errorsx.New(errorsx.CodeInternal, "registry.register", "nil collector")
	}
	name := c.Name()
	if name == "" {
		return errorsx.New(errorsx.CodeInternal, "registry.register", "empty collector name")
	}

	r.mu.Lock()
	defer r.mu.Unlock()

	if _, dup := r.items[name]; dup {
		return errorsx.New(errorsx.CodeInternal, "registry.register",
			"duplicate collector %q", name).With("collector", name)
	}
	r.items[name] = c
	r.order = append(r.order, name)
	return nil
}

// Get 按名字取采集器。
func (r *Registry) Get(name string) (Collector, bool) {
	// 用 RWMutex 而不是 Mutex：
	// 读操作远多于写操作（注册只在启动时发生几次，查询在每次运行时发生），
	// RLock 允许多个读并发，吞吐显著更高。
	// 注意：RWMutex 的写锁会饿死读锁（Go 的实现会优先唤醒等待的写者），
	// 所以写频繁的场景反而更慢 —— 用之前先想清楚读写比例。
	r.mu.RLock()
	defer r.mu.RUnlock()
	c, ok := r.items[name]
	return c, ok
}

// Names 返回按注册顺序排列的全部采集器名字。
func (r *Registry) Names() []string {
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := make([]string, len(r.order))
	copy(out, r.order)
	return out
}

// All 返回按注册顺序排列的全部采集器。
func (r *Registry) All() []Collector {
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := make([]Collector, 0, len(r.order))
	for _, n := range r.order {
		out = append(out, r.items[n])
	}
	return out
}

// Select 按名字筛选采集器。
//
// names 为空 → 返回全部（"不指定 = 全都要"，与 --namespaces 语义一致）。
// 名字不存在 → 直接报错。为什么要报错而不是跳过？
// 因为 `kubeeye collect --collectors=nodes`（多了个 s）如果静默跳过，
// 用户会以为"集群很健康"，实际上什么都没查 —— 静默失败是运维工具最危险的缺陷。
func (r *Registry) Select(names []string) ([]Collector, error) {
	if len(names) == 0 {
		return r.All(), nil
	}
	out := make([]Collector, 0, len(names))
	for _, n := range names {
		c, ok := r.Get(n)
		if !ok {
			return nil, errorsx.New(errorsx.CodeUsage, "registry.select",
				"unknown collector %q, available: %v", n, r.Names())
		}
		out = append(out, c)
	}
	return out, nil
}

// DefaultRegistry 返回已注册全部内置采集器的注册表。
//
// 用函数而不是包级变量：包级变量的初始化顺序在跨文件时由编译器决定，
// 容易踩坑（比如依赖另一个包的 init 结果）。函数式构造把时机交给调用方，更可控。
func DefaultRegistry() *Registry {
	r := NewRegistry()
	// 这里故意忽略返回的 error：内置采集器的名字是常量，
	// 不可能重复。忽略 error 必须是"经过论证的"，不能是偷懒 ——
	// 这也是 golangci-lint 的 errcheck 会告警的地方，生产代码建议显式处理。
	_ = r.Register(NewNodeCollector())
	_ = r.Register(NewPodCollector())
	return r
}

// ErrNoData 是一个哨兵错误（sentinel error）。
//
// 哨兵错误的用法：调用方用 errors.Is(err, ErrNoData) 判断"是不是没数据"，
// 而不是去比较字符串。
// 标准库里 io.EOF、sql.ErrNoRows、context.Canceled 都是哨兵错误。
var ErrNoData = errorsx.New(errorsx.CodeSource, "collector", "no data returned")

// SumMetrics 合并多个 Result 的指标，供上层统一输出。
//
// 预分配容量：先算总数再 make，避免 append 过程中多次扩容拷贝。
// 对 5000 个指标的规模，这能省掉约 12 次内存分配与拷贝 ——
// 在每秒执行一次的采集循环里，这个优化是有意义的。
func SumMetrics(results []*Result) []model.Metric {
	total := 0
	for _, r := range results {
		if r == nil {
			continue
		}
		total += len(r.Metrics)
	}
	out := make([]model.Metric, 0, total)
	for _, r := range results {
		if r == nil {
			continue
		}
		out = append(out, r.Metrics...)
	}
	return out
}

// Describe 统一格式化采集器信息，供 `kubeeye rules` 命令复用。
func Describe(c Collector) string {
	return fmt.Sprintf("%-14s %s", c.Name(), c.Description())
}
