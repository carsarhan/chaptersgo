package cli

import (
	"bufio"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/ops/kubeeye/internal/collector"
	"github.com/ops/kubeeye/internal/errorsx"
	"github.com/ops/kubeeye/internal/inspect"
	"github.com/ops/kubeeye/internal/model"
	"github.com/ops/kubeeye/internal/report"
	"github.com/spf13/cobra"
)

// newCollectCmd 构造 collect 子命令（一次性巡检）。
func newCollectCmd(a *app) *cobra.Command {
	// 用局部变量接收 flag 值，而不是在 RunE 里临时读。
	// 好处：flag 定义与用途一目了然，且类型是明确的（不是 any）。
	var (
		format     string
		outFile    string
		namespaces []string
		collectors []string
		mockNodes  int
		mockPods   int
		failOn     string
	)

	cmd := &cobra.Command{
		Use:   "collect",
		Short: "执行一次集群巡检并输出报告",
		Example: `  # 用假数据跑一遍（无需集群）
  kubeeye collect

  # 输出 Markdown 到文件
  kubeeye collect --format markdown --out report.md

  # 只查 kube-system，且在存在 critical 问题时返回非 0 退出码（CI 门禁）
  kubeeye collect --namespace kube-system --fail-on critical`,

		// RunE 返回 error（区别于 Run），cobra 会把它交给上层统一处理。
		// 选型原则：**永远用 RunE 而不是 Run**，
		// 因为 Run 里遇到错误只能 os.Exit 或打日志，破坏了可测试性。
		RunE: func(cmd *cobra.Command, args []string) error {
			// cmd.Context() 拿到的是 ExecuteContext 传入的 ctx，
			// 已经被 signal.NotifyContext 包装过，Ctrl+C 会自动取消。
			ctx := cmd.Context()

			// 【1】准备数据源
			src, err := openSource(a.cfg, mockNodes, mockPods)
			if err != nil {
				return err
			}

			// 【2】选择采集器
			reg := collector.DefaultRegistry()
			cs, err := reg.Select(collectors)
			if err != nil {
				return err
			}

			// 【3】执行巡检
			ins := inspect.New(inspect.Dependencies{
				Source:      src,
				Collectors:  cs,
				CheckOpts:   a.checkOptions(),
				Concurrency: a.cfg.Collect.Concurrency,
				Timeout:     a.cfg.Collect.Timeout,
				ClusterName: a.cfg.Cluster.ClusterName,
				Namespaces:  namespaces,
			})
			rep, err := ins.Run(ctx)
			if err != nil {
				// 注意：即使出错，rep 也可能非 nil（部分成功）。
				// 此时应该**先把已有的结果渲染出来，再返回错误** ——
				// 排障时"半份报告"也比"没有报告"强。
				if rep != nil {
					_ = render(rep, format, outFile)
				}
				return err
			}

			// 【4】渲染输出
			if err := render(rep, format, outFile); err != nil {
				return err
			}

			// 【5】CI 门禁：按严重程度决定退出码。
			// 这是把工具接入流水线（GitLab CI / Tekton / GitHub Actions）的关键：
			// 有了它，"集群有问题就阻断发布"才成为可能。
			return gate(rep, failOn)
		},
	}

	f := cmd.Flags()
	f.StringVarP(&format, "format", "f", "table", "输出格式：table|json|markdown")
	f.StringVarP(&outFile, "out", "o", "", "输出文件路径；为空或 - 表示标准输出")
	f.StringSliceVarP(&namespaces, "namespace", "n", nil, "只巡检指定命名空间（可多次指定或逗号分隔）")
	f.StringSliceVar(&collectors, "collectors", nil, "只运行指定采集器，如 node,pod")
	f.IntVar(&mockNodes, "mock-nodes", 12, "mock 模式下的节点数量")
	f.IntVar(&mockPods, "mock-pods", 300, "mock 模式下的 Pod 数量")
	f.StringVar(&failOn, "fail-on", "none", "达到该级别即返回非 0 退出码：none|warn|critical")

	return cmd
}

// render 渲染报告到指定目标。
//
// 这个函数体现了 io.Writer 抽象的威力：
// 同一个渲染逻辑，换个 Writer 就从"打终端"变成"写文件"。
func render(rep *model.Report, format, outFile string) error {
	f, err := report.New(format)
	if err != nil {
		return err
	}

	var w io.Writer = os.Stdout

	if outFile != "" && outFile != "-" {
		file, err := os.Create(outFile)
		if err != nil {
			return errorsx.Wrap(errorsx.CodeConfig, "collect.out", err).With("path", outFile)
		}
		// defer 的执行顺序是 LIFO（后进先出）。
		// 下面两行的注册顺序是：先 Close，后 Flush；
		// 于是实际执行顺序是：先 Flush，后 Close。
		// **必须这样写**：如果先 Close 再 Flush，缓冲区里的数据就写不进文件了，
		// 你会得到一个 0 字节的文件 —— 这是 bufio 最经典的坑。
		defer file.Close()

		// 用 bufio 包裹：把多次小写入合并成一次系统调用。
		// 一次 write 系统调用约 1~2 微秒，报告有几千行时能省下几十毫秒。
		// 更重要的是减少文件碎片与磁盘 IO 次数。
		bw := bufio.NewWriter(file)
		defer bw.Flush()

		w = bw
	}

	if err := f.Format(w, rep); err != nil {
		return err
	}
	return nil
}

// gate 实现 CI 门禁：按阈值决定是否"失败"。
func gate(rep *model.Report, level string) error {
	switch strings.ToLower(strings.TrimSpace(level)) {
	case "", "none":
		return nil
	case "warn":
		if rep.Summary.Critical > 0 || rep.Summary.Warn > 0 {
			return errorsx.New(errorsx.CodeUnknown, "collect.gate",
				"%d critical + %d warn findings exceed threshold",
				rep.Summary.Critical, rep.Summary.Warn)
		}
	case "critical":
		if rep.Summary.Critical > 0 {
			return errorsx.New(errorsx.CodeUnknown, "collect.gate",
				"%d critical findings exceed threshold", rep.Summary.Critical)
		}
	default:
		return errorsx.New(errorsx.CodeUsage, "collect.gate",
			"unknown --fail-on %q, want one of [none warn critical]", level)
	}
	return nil
}

// ExitCodeHint 返回一段人类可读的退出码说明。
//
// 为什么要这个函数？因为 CI 里看到 exit 1 时，
// 你无法区分"工具崩了"和"集群有问题"（后者是预期行为）。
// 约定：gate 触发的失败用 CodeUnknown + Op=collect.gate 标记，
// 上层据此区分。
func ExitCodeHint() string {
	return fmt.Sprintf("exit 0=正常 1=运行失败 2=用法/配置错误（门禁触发时 Op=collect.gate）")
}
