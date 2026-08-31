package report

import (
	"fmt"
	"io"
	"reflect"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/ops/kubeeye/internal/errorsx"
	"github.com/ops/kubeeye/internal/model"
)

// TableFormatter 输出终端友好的对齐表格。
//
// 用 text/tabwriter 而不是手搓 fmt.Printf("%-20s")：
//   tabwriter 会按列自动计算最大宽度并对齐，
//   手写定宽在字段变长时会错位（比如 Pod 名字从 10 字符变成 40 字符）。
//   kubectl get 命令的输出就是 tabwriter 渲染的（k8s.io/cli-runtime 的 printers）。
type TableFormatter struct {
	// MaxFindings 限制问题条数，避免刷屏。0 = 不限制。
	MaxFindings int
}

func (f *TableFormatter) Format(w io.Writer, r *model.Report) error {
	if r == nil {
		return errorsx.New(errorsx.CodeInternal, "report.table", "nil report")
	}

	// tabwriter 参数含义（从左到右）：
	//   minwidth=0  —— 最小列宽
	//   tabwidth=2  —— tab 字符宽度
	//   padding=2   —— 列间距
	//   padchar=' ' —— 填充字符
	//   flags=0     —— 无特殊标志
	tw := tabwriter.NewWriter(w, 0, 2, 2, ' ', 0)
	// 必须 Flush！tabwriter 内部有缓冲，
	// 不 Flush 会导致最后几列丢失 —— 这是用过 tabwriter 的人都踩过的坑。
	defer tw.Flush()

	fmt.Fprintf(tw, "CLUSTER\t%s\tGENERATED\t%s\n", r.Cluster,
		r.GeneratedAt.Format("2006-01-02 15:04:05"))
	fmt.Fprintf(tw, "SUMMARY\ttotal=%d\tcritical=%d\twarn=%d\tinfo=%d\tduration=%s\n\n",
		r.Summary.Total, r.Summary.Critical, r.Summary.Warn, r.Summary.Info,
		r.Duration.Round(time.Millisecond))

	if r.Fact != nil && len(r.Fact.Nodes) > 0 {
		fmt.Fprintln(tw, "== NODES ==")
		// 反射渲染：传入任意 struct slice 都能出表，
		// 靠的是结构体 tag 里声明的列名与单位。
		if err := writeStructTable(tw, r.Fact.Nodes); err != nil {
			return err
		}
		fmt.Fprintln(tw)
	}

	if r.Fact != nil && len(r.Fact.Pods) > 0 {
		fmt.Fprintln(tw, "== PODS (前 20 行) ==")
		pods := r.Fact.Pods
		if len(pods) > 20 {
			pods = pods[:20]
		}
		if err := writeStructTable(tw, pods); err != nil {
			return err
		}
		fmt.Fprintln(tw)
	}

	fmt.Fprintln(tw, "== FINDINGS ==")
	if len(r.Findings) == 0 {
		fmt.Fprintln(tw, "(empty)")
		return nil
	}
	fmt.Fprintln(tw, "SEVERITY\tRULE\tRESOURCE\tNAMESPACE\tNAME\tMESSAGE")
	limit := len(r.Findings)
	if f.MaxFindings > 0 && f.MaxFindings < limit {
		limit = f.MaxFindings
	}
	for _, fd := range r.Findings[:limit] {
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\n",
			fd.Severity, fd.Rule, fd.Resource, fd.Namespace, fd.Name, fd.Message)
	}
	if limit < len(r.Findings) {
		fmt.Fprintf(tw, "...\t还有 %d 条，使用 --format json 查看全部\n", len(r.Findings)-limit)
	}
	return nil
}

// ---------------------------------------------------------------------------
// 反射渲染：这一节是本项目唯一"值得用反射"的地方
// ---------------------------------------------------------------------------
//
// 需求：NodeFact / PodFact 有十几个字段，手工写表头 + 每行取值要 30 行，
//       而且**新增字段时必须记得同步改两处**，否则就漏列。
// 解法：靠结构体 tag（`report:"NAME"`）声明列，反射自动读取。
//       新增字段只要加个 tag，表格自动多一列。
//
// 为什么这里值得用反射？
//   1. 低频：一次巡检调用十几次，不是热路径；
//   2. 通用：NodeFact / PodFact / 未来的 PVCFact 全都能用；
//   3. 元驱动：列定义就在字段旁边，不会"忘记同步"。
// 这就是反射的正确用法 —— **用编译期的灵活性换取元数据的集中管理**。

// writeStructTable 用反射把任意 struct slice 渲染成表格。
func writeStructTable(w io.Writer, rows any) error {
	rv := reflect.ValueOf(rows)
	if rv.Kind() != reflect.Slice {
		return errorsx.New(errorsx.CodeInternal, "report.table",
			"expect slice, got %s", rv.Kind())
	}
	if rv.Len() == 0 {
		return nil
	}

	elem := rv.Index(0)
	// 处理 []*T 的情况：Elem() 拿到指针指向的类型。
	if elem.Kind() == reflect.Ptr {
		elem = elem.Elem()
	}
	if elem.Kind() != reflect.Struct {
		return errorsx.New(errorsx.CodeInternal, "report.table",
			"expect struct element, got %s", elem.Kind())
	}

	cols := columnsOf(elem.Type())
	if len(cols) == 0 {
		return errorsx.New(errorsx.CodeInternal, "report.table",
			"no column tagged with `report` on %s", elem.Type().Name())
	}

	// 表头
	headers := make([]string, 0, len(cols))
	for _, c := range cols {
		headers = append(headers, c.name)
	}
	fmt.Fprintln(w, strings.Join(headers, "\t"))

	// 数据行
	for i := 0; i < rv.Len(); i++ {
		row := rv.Index(i)
		if row.Kind() == reflect.Ptr {
			row = row.Elem()
		}
		cells := make([]string, 0, len(cols))
		for _, c := range cols {
			cells = append(cells, formatCell(row.Field(c.index), c))
		}
		fmt.Fprintln(w, strings.Join(cells, "\t"))
	}
	return nil
}

// column 是一列的元数据，从 struct tag 解析而来。
type column struct {
	index int
	name  string // tag 里括号前的部分，如 "MEM_CAP(GiB)" → "MEM_CAP"
	unit  string // 括号内的部分，如 "GiB"
}

// columnsOf 解析 struct 上所有带 `report` tag 的字段。
//
// 只解析一次（每张表一次），而不是每行一次 ——
// reflect.Type.Field(i).Tag 的解析是字符串操作，放循环里是纯粹的浪费。
func columnsOf(t reflect.Type) []column {
	cols := make([]column, 0, t.NumField())
	for i := 0; i < t.NumField(); i++ {
		f := t.Field(i)
		raw, ok := f.Tag.Lookup("report")
		if !ok || raw == "-" {
			continue
		}
		name, unit := splitUnit(raw)
		cols = append(cols, column{index: i, name: name, unit: unit})
	}
	return cols
}

// splitUnit 把 "MEM_CAP(GiB)" 拆成 ("MEM_CAP", "GiB")。
func splitUnit(raw string) (string, string) {
	i := strings.IndexByte(raw, '(')
	if i < 0 || !strings.HasSuffix(raw, ")") {
		return raw, ""
	}
	return raw[:i], raw[i+1 : len(raw)-1]
}

// formatCell 把字段值按声明的单位格式化成字符串。
func formatCell(v reflect.Value, c column) string {
	// time.Time 特殊处理：输出人类可读的年龄。
	// 为什么不用 switch v.Kind()？因为 time.Time 是 struct，
	// 必须先用 Type() 精确比对，否则会被当成普通 struct 走 "复杂类型" 分支。
	if v.Type() == reflect.TypeOf(time.Time{}) {
		t := v.Interface().(time.Time)
		if t.IsZero() {
			return "-"
		}
		return humanDuration(time.Since(t))
	}

	switch v.Kind() {
	case reflect.String:
		s := v.String()
		if s == "" {
			return "-"
		}
		return s

	case reflect.Bool:
		// 布尔在表格里用 "yes"/"-" 更醒目：
		// true/false 混在一堆数据里不显眼，而人的视觉对"有内容"更敏感。
		if v.Bool() {
			return "yes"
		}
		return "-"

	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		return formatIntWithUnit(v.Int(), c.unit)

	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		return formatIntWithUnit(int64(v.Uint()), c.unit)

	case reflect.Float32, reflect.Float64:
		return fmt.Sprintf("%.2f", v.Float())

	case reflect.Slice, reflect.Map, reflect.Interface, reflect.Ptr:
		// 复杂类型不适合放进表格（会让表格爆炸）。
		// 这里选择显示"有几个"而不是内容 —— 信息密度与可读性的平衡。
		switch v.Kind() {
		case reflect.Slice:
			return fmt.Sprintf("[%d]", v.Len())
		case reflect.Map:
			return fmt.Sprintf("{%d}", v.Len())
		default:
			if v.IsNil() {
				return "-"
			}
			return fmt.Sprintf("%v", v.Interface())
		}

	default:
		return fmt.Sprintf("%v", v.Interface())
	}
}

// formatIntWithUnit 按 tag 里声明的单位做换算。
//
// 设计取舍：把单位写在 tag 里（而不是另建一套元数据配置），
// 好处是"字段语义 + 展示单位"在同一处声明，永远不会不同步。
// 代价是 tag 承担了展示职责（略微越界），
// 但对内部工具来说，这个权衡是划算的。
func formatIntWithUnit(n int64, unit string) string {
	// 单位同时接受"全称"和"缩写"（GiB/gib/gi），
	// 因为不同人写 tag 的习惯不同，宽松匹配能省掉一次"为什么没换算"的排查。
	switch strings.ToLower(unit) {
	case "core", "cores", "c":
		// milli-core → 核
		return fmt.Sprintf("%.1f", float64(n)/1000.0)
	case "gib", "gi":
		return fmt.Sprintf("%.1f", float64(n)/(1024*1024*1024))
	case "mib", "mi":
		return fmt.Sprintf("%.0f", float64(n)/(1024*1024))
	case "kib", "ki":
		return fmt.Sprintf("%.0f", float64(n)/1024)
	case "m", "milli", "millicore", "millicores":
		// 毫核、毫秒：原样输出
		return fmt.Sprintf("%d", n)
	case "bytes", "b":
		return humanBytes(n)
	case "seconds", "s":
		return humanDuration(time.Duration(n) * time.Second)
	default:
		return fmt.Sprintf("%d", n)
	}
}

func humanBytes(n int64) string {
	const unit = 1024
	if n < unit {
		return fmt.Sprintf("%d B", n)
	}
	div, exp := int64(unit), 0
	for v := n / unit; v >= unit; v /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f %ciB", float64(n)/float64(div), "KMGTPE"[exp])
}

// humanDuration 输出 "3d4h" 这样的紧凑时长。
// K8s 的 kubectl get 里 age 列就是这种风格（如 "5d12h"），保持一致的观感。
func humanDuration(d time.Duration) string {
	if d < 0 {
		d = -d
	}
	days := int(d.Hours()) / 24
	hours := int(d.Hours()) % 24
	mins := int(d.Minutes()) % 60

	switch {
	case days > 0:
		return fmt.Sprintf("%dd%dh", days, hours)
	case hours > 0:
		return fmt.Sprintf("%dh%dm", hours, mins)
	default:
		return fmt.Sprintf("%dm", mins)
	}
}
