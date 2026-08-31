// Package report 把 Report 渲染成不同格式。
//
// 核心抽象只有一个接口 Formatter：**输入一个 Report，写进一个 io.Writer**。
// 它的威力在于 io.Writer 是 Go 最通用的抽象之一：
//   - os.Stdout       → 打到终端
//   - os.File         → 写文件
//   - bytes.Buffer    → 单测里断言内容
//   - http.ResponseWriter → 直接作为 HTTP 响应体
//   - gzip.Writer     → 压缩输出（装饰器，包一层即可）
// 一个接口吃下所有场景，这就是"小接口 + 组合"的威力。
package report

import (
	"encoding/json"
	"fmt"
	"io"
	"strings"
	"text/template"
	"time"

	"github.com/ops/kubeeye/internal/errorsx"
	"github.com/ops/kubeeye/internal/model"
)

// Formatter 是渲染器接口。
//
// 方法名用 Format 而不是 Render/Write，是为了明确表达
// "输入是领域对象 Report，输出是某种文本格式"。
type Formatter interface {
	Format(w io.Writer, r *model.Report) error
}

// 编译期断言：三个实现都必须满足 Formatter。
var (
	_ Formatter = (*JSONFormatter)(nil)
	_ Formatter = (*MarkdownFormatter)(nil)
	_ Formatter = (*TableFormatter)(nil)
)

// New 按名字创建渲染器。
//
// 这是"工厂函数"模式。为什么不用 map[string]Formatter 全局表？
//   因为 Formatter 可能有参数（比如 JSON 的缩进），
//   预构造的全局实例会强制所有调用方共享同一份配置。
func New(kind string) (Formatter, error) {
	switch strings.ToLower(strings.TrimSpace(kind)) {
	case "", "json":
		return &JSONFormatter{Indent: "  "}, nil
	case "md", "markdown":
		return &MarkdownFormatter{}, nil
	case "table", "text":
		return &TableFormatter{}, nil
	default:
		return nil, errorsx.New(errorsx.CodeUsage, "report.new",
			"unknown format %q, want one of [json markdown table]", kind)
	}
}

// ---------------------------------------------------------------------------
// JSON
// ---------------------------------------------------------------------------

// JSONFormatter 输出结构化 JSON，供其他系统消费（告警、审计、CI 门禁）。
type JSONFormatter struct {
	Indent string // 空 = 紧凑单行（省带宽），非空 = 缩进（人读）
}

func (f *JSONFormatter) Format(w io.Writer, r *model.Report) error {
	if r == nil {
		return errorsx.New(errorsx.CodeInternal, "report.json", "nil report")
	}

	// 用 json.NewEncoder(w).Encode() 而不是 json.Marshal() + w.Write()。
	// 区别不只是写法：
	//   Marshal  —— 先把整个对象序列化成 []byte（一份完整的内存副本），再写出。
	//               报告里有 5000 个 Finding 时，就是 5000 条数据的额外内存峰值。
	//   Encoder  —— **流式**：边序列化边写，内存占用是常数级。
	// 所以：小对象无所谓，大对象 / HTTP 响应必须用 Encoder。
	// 反过来，Decoder 也是同理（json.NewDecoder(r).Decode 流式读取）。
	enc := json.NewEncoder(w)
	if f.Indent != "" {
		enc.SetIndent("", f.Indent)
	}
	// SetEscapeHTML(false)：默认会把 < > & 转成 \u003c 等。
	// 我们的日志消息里常有 <nil>、a&b 这类文本，
	// 默认转义会让 JSON 变得极难阅读，且不影响解析正确性。
	enc.SetEscapeHTML(false)

	if err := enc.Encode(r); err != nil {
		return errorsx.Wrap(errorsx.CodeInternal, "report.json.encode", err)
	}
	return nil
}

// ---------------------------------------------------------------------------
// Markdown
// ---------------------------------------------------------------------------

// MarkdownFormatter 输出 Markdown，适合贴到 issue / 巡检周报 / 飞书文档。
type MarkdownFormatter struct{}

// 模板用包级常量 + template.Must 在启动时解析一次。
//
// 为什么不每次 Format 都 template.New().Parse()？
//   解析模板涉及词法/语法分析，是纯 CPU 开销；
//   每次请求都解析 = 白白浪费 CPU（在 serve 模式下每秒都在跑）。
// template.Must 会在解析失败时**直接 panic**。
//   这里用 panic 是合理的：模板是编译期就写死的字符串，
//   如果它有问题，说明代码有 bug，进程根本不该启动（fail fast）。
var mdTemplate = template.Must(template.New("report").Funcs(template.FuncMap{
	// 注册自定义函数，让模板里能直接格式化时间。
	// 模板里没有"方法必须无参"之外的限制，但标准库没有现成的 dur 格式化，
	// 所以自己注册一个 —— 这是扩展模板能力的标准做法。
	// 注意参数类型是 time.Duration 而不是 int64！
	// text/template 调用函数时用反射匹配参数类型，
	// time.Duration 与 int64 虽然底层相同，但都是具名类型、不可互相赋值，
	// 写成 int64 会在运行时报 "wrong type for value" —— 这个坑很隐蔽，
	// 因为它**编译期不报错**，只有跑到模板时才炸。
	"dur": func(d time.Duration) string { return d.Round(time.Millisecond).String() },
	"pct": func(a, b int) string {
		if b == 0 {
			return "0%"
		}
		return fmt.Sprintf("%.1f%%", float64(a)/float64(b)*100)
	},
}).Parse(mdRaw))

const mdRaw = `# KubeEye 巡检报告

- 集群：{{.Cluster}}
- 生成时间：{{.GeneratedAt.Format "2006-01-02 15:04:05 MST"}}
- 耗时：{{dur .Duration}}
{{- if .Fact}}
- 规模：{{.Fact.NodeCount}} 节点 / {{.Fact.PodCount}} Pod
{{- end}}

## 汇总

| 严重程度 | 数量 | 占比 |
|---|---|---|
| Critical | {{.Summary.Critical}} | {{pct .Summary.Critical .Summary.Total}} |
| Warn | {{.Summary.Warn}} | {{pct .Summary.Warn .Summary.Total}} |
| Info | {{.Summary.Info}} | {{pct .Summary.Info .Summary.Total}} |
| **合计** | **{{.Summary.Total}}** | |

## 问题清单

{{- if .Findings}}

| 严重程度 | 规则 | 资源 | 命名空间 | 名称 | 说明 |
|---|---|---|---|---|---|
{{- range .Findings}}
| {{.Severity}} | {{.Rule}} | {{.Resource}} | {{.Namespace}} | {{.Name}} | {{.Message}} |
{{- end}}
{{- else}}

本次巡检未发现问题。
{{- end}}
`

func (f *MarkdownFormatter) Format(w io.Writer, r *model.Report) error {
	if r == nil {
		return errorsx.New(errorsx.CodeInternal, "report.md", "nil report")
	}
	// Execute 直接写 io.Writer，同样是流式的。
	if err := mdTemplate.Execute(w, r); err != nil {
		return errorsx.Wrap(errorsx.CodeInternal, "report.md.execute", err)
	}
	return nil
}
