package server

import (
	"net/http"
	"regexp"
	"sort"
	"strings"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promhttp"
	"github.com/ops/kubeeye/internal/model"
)

// metricsHandler 暴露 Prometheus 指标。
func (s *Server) metricsHandler() http.Handler {
	// 用**私有** Registry 而不是 prometheus.DefaultRegisterer。
	//
	// 为什么？DefaultRegisterer 是全局的，任何被引进来的库
	// （client-go、go-sql-driver 等）都会往里注册指标，
	// 导致 /metrics 输出一堆你不关心的东西，还可能发生名字冲突。
	// 私有 Registry = 只暴露我明确注册的指标，输出完全可控。
	reg := prometheus.NewRegistry()

	// 注册 Go 运行时指标（GC、goroutine 数、内存分配）。
	// 这些是排查"我的程序为什么 OOM / 为什么 goroutine 暴涨"的第一手资料，
	// 任何长驻进程都应该暴露。
	reg.MustRegister(prometheus.NewGoCollector())
	reg.MustRegister(prometheus.NewProcessCollector(prometheus.ProcessCollectorOpts{}))

	// 注册我们的业务指标适配器。
	reg.MustRegister(&reportCollector{snapshot: s.cache.Load})

	return promhttp.HandlerFor(reg, promhttp.HandlerOpts{
		// ErrorHandling: ContinueOnError 表示单个指标出错时跳过它、继续输出其余指标。
		// 默认值 HTTPErrorOnError 会让**整个 /metrics 返回 500**，
		// 于是一条坏指标就毁掉全部监控 —— 在生产环境这等于"监控全瞎"。
		ErrorHandling: promhttp.ContinueOnError,

		// EnableOpenMetrics 支持更精确的 OpenMetrics 格式（含 _created 时间戳）。
		// Prometheus 2.x 完全兼容，可以安全开启。
		EnableOpenMetrics: true,
	})
}

// reportCollector 把我们的 model.Metric 适配成 prometheus.Collector。
//
// 【这是"适配器模式"的典型应用，务必吃透】
// 问题：我们内部用 model.Metric（为了不与监控库耦合），
//       但 Prometheus 要求实现它的 Collector 接口才能被抓取。
// 解法：写一层薄薄的适配器，两边都不用改。
//
// 更关键的是：这是**拉取（pull）模型**。
// Prometheus 每次抓取时调用 Collect()，我们现算现给。
// 好处是"没有后台采集循环，抓的时候才消耗 CPU"；
// 代价是必须保证 Collect() 足够快（通常 < 1s），
// 否则会拖慢整个抓取周期。这也是前面 Server.Run 里做缓存刷新的原因。
type reportCollector struct {
	// snapshot 返回当前缓存。用函数字段而不是直接持有 *Server，
	// 是为了减少依赖面：适配器只需要"能拿到快照"，不需要整个 Server。
	snapshot func() *snapshot
}

// Describe 声明本 Collector 会产出哪些指标。
//
// 这里我们**故意什么都不发送**。
// Prometheus 的约定：Describe 不发送任何 Desc 的 Collector 被标记为
// "unchecked"，此时 Collect 可以发送任意指标而不报错。
//
// 为什么不预先声明 Desc？
//   因为我们的指标集是**动态的**：不同集群、不同采集器配置下
//   产出的指标完全不同（比如禁用了 pod 采集器就没有 pod 指标）。
//   预声明 Desc 就要求我们提前知道全部可能的指标名与 label 组合，
//   这在动态场景下既不现实也没必要。
//   代价：失去了注册期的重复检测，需要自己保证指标名不重复。
func (c *reportCollector) Describe(ch chan<- *prometheus.Desc) {}

// Collect 把缓存中的指标推送给 Prometheus。
func (c *reportCollector) Collect(ch chan<- prometheus.Metric) {
	snap := c.snapshot()
	if snap == nil || snap.report == nil {
		return
	}

	// 抓取失败时暴露一个"采集健康度"指标。
	// 这是 SRE 的金科玉律：**监控系统的健康状态本身也要被监控**。
	// 没有它，采集挂了表现为"指标全部消失"，你无法区分
	// "集群空了"和"采集器坏了" —— 这两种情况的处理方式完全不同。
	var up float64 = 1
	if snap.err != nil {
		up = 0
	}
	ch <- prometheus.MustNewConstMetric(
		prometheus.NewDesc("kubeeye_up", "1=采集正常，0=最后一次采集失败", nil, nil),
		prometheus.GaugeValue, up,
	)

	ch <- prometheus.MustNewConstMetric(
		prometheus.NewDesc("kubeeye_last_success_timestamp_seconds",
			"最后一次成功采集的时间戳", nil, nil),
		prometheus.GaugeValue, float64(snap.updatedAt.Unix()),
	)

	// 采集耗时：用来观测"采集是不是越来越慢"（集群规模增长的信号）。
	ch <- prometheus.MustNewConstMetric(
		prometheus.NewDesc("kubeeye_collect_duration_seconds",
			"单次采集耗时（秒）", nil, nil),
		prometheus.GaugeValue, snap.report.Duration.Seconds(),
	)

	for _, m := range snap.report.Metrics {
		emit(ch, m)
	}
}

// emit 把单条 model.Metric 转成 prometheus.Metric。
func emit(ch chan<- prometheus.Metric, m model.Metric) {
	name := sanitizeName(m.Name)
	if name == "" {
		return
	}

	// label 的 key 必须排序！
	// prometheus 要求 label 顺序稳定，否则同一个指标会被判定为
	// "不一致的 label 维度"，抓取时报 duplicate/inconsistent 错误。
	// 而 map 遍历顺序是随机的 —— 必须先取出 key 排序，再按下标取值。
	// 这是一个 100% 会踩、且报错信息很不直观的坑。
	keys := make([]string, 0, len(m.Labels))
	for k := range m.Labels {
		sk := sanitizeName(k)
		if sk == "" {
			continue
		}
		keys = append(keys, sk)
	}
	sort.Strings(keys)

	values := make([]string, 0, len(keys))
	for _, k := range keys {
		values = append(values, m.Labels[k])
	}

	var vt prometheus.ValueType
	switch strings.ToLower(m.Type) {
	case "counter":
		vt = prometheus.CounterValue
	default:
		// 默认 gauge：对"可升可降"的值用 gauge 永远不会错，
		// 反过来（把会下降的值声明成 counter）会导致 rate() 出负数。
		vt = prometheus.GaugeValue
	}

	// 关键：NewDesc 的第三个参数是 **variableLabels**（label 名列表）。
	// 必须把排序后的 keys 传进去，否则 MustNewConstMetric 会认为
	// 该指标"没有 label"，而我们却传了 label 值，
	// 触发 "inconsistent label cardinality" panic ——
	// 而 Must 语义的 panic 会让整个 /metrics 抓取失败。
	//
	// 第四个参数 constLabels 是"所有序列都带有的固定 label"（如 cluster="prod"），
	// 我们不需要，传 nil。
	desc := prometheus.NewDesc(name, m.Help, keys, nil)
	ch <- prometheus.MustNewConstMetric(desc, vt, m.Value, values...)
}

// invalidNameChars 匹配 Prometheus 指标名/label 名里不合法的字符。
//
// 规则：指标名与 label 名只能包含 [a-zA-Z0-9_:]
// （冒号保留给用户自定义的 recording rule）。
// 我们的 model.Metric 名字来自代码常量，理论上是合法的，
// 但未来如果支持"从配置文件自定义指标名"，就必须做净化 ——
// 不净化会导致 MustNewConstMetric **直接 panic**（它用的是 Must 语义），
// 而 Collect 里的 panic 会让整个 /metrics 抓取失败。
//
// 用包级变量预编译正则：regexp.MustCompile 是有开销的，
// 放在函数里会在每次抓取时重复编译。
var invalidNameChars = regexp.MustCompile(`[^a-zA-Z0-9_:]`)

func sanitizeName(s string) string {
	if s == "" {
		return ""
	}
	s = invalidNameChars.ReplaceAllString(s, "_")
	// 数字开头也不合法，加前缀修正。
	if s[0] >= '0' && s[0] <= '9' {
		s = "x_" + s
	}
	return s
}
