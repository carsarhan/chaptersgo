// Package logging 统一日志出口。
//
// 为什么要单独封一层，而不是到处直接 slog.Info()？
//   1. **可替换**：哪天要把 slog 换成 zerolog，只改这一个文件；
//   2. **可测试**：单测里可以把 Handler 换成写入 bytes.Buffer 的，断言日志内容；
//   3. **统一约定**：强制所有日志都是结构化的（key=value），而不是拼字符串。
//
// 反面教材（运维脚本里最常见）：
//   log.Printf("node %s is not ready, cpu=%f", name, cpu)
//   这种日志在 Loki/ELK 里无法按字段聚合，只能靠正则硬拆，维护成本极高。
// 正确写法：
//   slog.Warn("node not ready", "node", name, "cpu_usage", cpu)
package logging

import (
	"context"
	"log/slog"
	"os"
	"strings"
)

// Options 是日志配置的输入。与 config.LogConfig 解耦，
// 这样 logging 包不依赖 config 包，避免循环引用。
type Options struct {
	Level     string // debug | info | warn | error
	Format    string // json | text
	AddSource bool   // 是否记录调用文件:行号
}

// Setup 构造 Logger 并设置为全局默认。
//
// 关于 slog（Go 1.21 进入标准库）：
//   - JSONHandler：写文件/进 ELK/Loki 用，**生产环境唯一正确选择**；
//   - TextHandler：本地调试用，人眼友好。
// 两者都实现 slog.Handler 接口 —— 这就是"面向接口编程"带来的可替换性。
func Setup(o Options) *slog.Logger {
	opts := &slog.HandlerOptions{
		Level:     parseLevel(o.Level),
		AddSource: o.AddSource,
	}

	var h slog.Handler
	if strings.EqualFold(o.Format, "json") {
		h = slog.NewJSONHandler(os.Stderr, opts)
	} else {
		h = slog.NewTextHandler(os.Stderr, opts)
	}

	l := slog.New(h)
	// SetDefault 之后，任何包里直接调 slog.Info 都会走这个 Handler。
	// 代价：相当于一个全局变量。但日志是横切关注点，
	// 为它做依赖注入会让每个函数签名都多一个 *slog.Logger 参数，
	// 收益不抵成本 —— 这是 Go 社区公认的少数可接受全局状态之一。
	slog.SetDefault(l)
	return l
}

func parseLevel(s string) slog.Level {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "debug":
		return slog.LevelDebug
	case "warn", "warning":
		return slog.LevelWarn
	case "error":
		return slog.LevelError
	default:
		// 未知值不报错。理由：日志级别配错不该让巡检工具起不来，
		// 降级为 info 是最符合运维直觉的兜底（"至少能看到东西"）。
		return slog.LevelInfo
	}
}

// WithAttrs 返回一个带上固定字段的子 Logger。
//
// 典型用法：一次采集任务开始时拿到 logger，
// 之后所有日志自动带上 run_id / cluster，排查问题时可以一次性过滤出整条链路。
// 这就是"可观测性"里 correlation id 的落地方式。
func WithAttrs(base *slog.Logger, attrs ...any) *slog.Logger {
	if base == nil {
		base = slog.Default()
	}
	return base.With(attrs...)
}

// FromContext 从 ctx 中取出 Logger（如果有）。
//
// 为什么需要它：HTTP handler 里想打日志时，拿不到业务代码创建的 logger，
// 而 context 是贯穿请求生命周期的唯一载体。
// K8s 的 klog.FromContext / logr 就是同一个思路。
type ctxKey struct{}

func WithContext(ctx context.Context, l *slog.Logger) context.Context {
	return context.WithValue(ctx, ctxKey{}, l)
}

func FromContext(ctx context.Context) *slog.Logger {
	if l, ok := ctx.Value(ctxKey{}).(*slog.Logger); ok && l != nil {
		return l
	}
	return slog.Default()
}
