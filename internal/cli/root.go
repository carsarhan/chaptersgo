// Package cli 提供命令行界面（基于 cobra）。
//
// 为什么用 cobra？
//   1. **读源码需要**：kubectl、KubeKey、Sealos、Helm、Docker CLI 全用它。
//      你现在写的这个结构，和它们几乎一模一样。
//   2. **免费获得**：层级子命令、--help 自动生成、flag 解析、错误提示、shell 补全。
//   3. **约定清晰**：PersistentPreRunE / RunE 的生命周期钩子让"配置加载"有固定位置。
//
// 不用 cobra 也能写 CLI（标准库 flag 足够），
// 但那样你写的每个项目结构都不一样，读别人代码时要重新适应。
package cli

import (
	"context"
	"fmt"
	"os"

	"github.com/ops/kubeeye/internal/checker"
	"github.com/ops/kubeeye/internal/config"
	"github.com/ops/kubeeye/internal/errorsx"
	"github.com/ops/kubeeye/internal/logging"
	"github.com/ops/kubeeye/pkg/version"
	"github.com/spf13/cobra"
)

// app 是命令之间共享的运行时状态。
//
// 为什么不用包级变量？
//   因为包级变量让单元测试无法并行（一个测试改了 cfg，另一个测试读到脏数据）。
//   显式传递让依赖关系一目了然，也便于未来加多集群支持（一人一份 app）。
type app struct {
	cfg *config.Config
}

// Execute 是 CLI 的唯一入口，被 main 调用。
func Execute(ctx context.Context) error {
	a := &app{}

	root := newRootCmd(a)
	root.AddCommand(
		newCollectCmd(a),
		newServeCmd(a),
		newRulesCmd(),
		newVersionCmd(),
	)

	// ExecuteContext 把 ctx 传进去，之后 cmd.Context() 就能拿到它，
	// 于是**所有子命令自动支持 Ctrl+C 取消** —— 不需要每个命令自己处理信号。
	if err := root.ExecuteContext(ctx); err != nil {
		// SilenceErrors 已开启（见 newRootCmd），错误由我们统一打印，
		// 这样才能带上自定义的错误分类（Code）和操作链（Op）。
		fmt.Fprintf(os.Stderr, "error: %v\n", err)

		// 按错误分类给出"下一步该干什么"的提示。
		// 这是从 kubectl 学来的体验设计：报错的同时告诉用户怎么修。
		switch errorsx.CodeOf(err) {
		case errorsx.CodeUsage:
			fmt.Fprintln(os.Stderr, "hint: 这是用法错误，执行 --help 查看正确用法")
		case errorsx.CodeConfig:
			fmt.Fprintln(os.Stderr, "hint: 这是配置错误，检查配置文件或环境变量")
		case errorsx.CodeSource:
			fmt.Fprintln(os.Stderr, "hint: 无法获取集群数据，检查 kubeconfig 与网络连通性")
		case errorsx.CodeTimeout:
			fmt.Fprintln(os.Stderr, "hint: 操作超时，可增大 --timeout 或缩小采集范围")
		}
		return err
	}
	return nil
}

// newRootCmd 构造根命令。
func newRootCmd(a *app) *cobra.Command {
	root := &cobra.Command{
		Use:   "kubeeye",
		Short: "KubeEye —— 面向 SRE 的 Kubernetes 集群巡检工具",
		Long: `kubeeye 采集集群的 Node / Pod 状态，按内置规则判定风险，
输出可用于告警与审计的巡检报告，或通过 HTTP 暴露 Prometheus 指标。

默认使用 mock 数据源（不需要集群即可运行）：
  kubeeye collect

连接真实集群（需要 -tags k8s 构建，见课程第 6 章）：
  kubeeye collect --mode k8s`,

		// SilenceUsage: 运行时错误不打印整段 usage。
		// 默认行为是"任何错误都打印 usage"，导致真正的错误信息被淹没在几十行帮助里。
		SilenceUsage: true,
		// SilenceErrors: 错误不自己打印，交给 Execute 统一处理（见上）。
		SilenceErrors: true,

		// PersistentPreRunE 在**任何**子命令的 RunE 之前执行，
		// 是加载配置、初始化日志的标准位置。
		// 返回 error 会中断命令执行。
		PersistentPreRunE: func(cmd *cobra.Command, args []string) error {
			return a.init(cmd)
		},
	}

	// 持久化 flag：所有子命令都能用。
	// 注意这里只做"声明"，取值在 a.init 里做 ——
	// 这样 flag 定义与业务逻辑分离，便于测试。
	pf := root.PersistentFlags()
	pf.StringP("config", "c", "configs/config.yaml", "配置文件路径")
	pf.String("log-level", "", "日志级别：debug|info|warn|error（覆盖配置文件）")
	pf.String("log-format", "", "日志格式：json|text（覆盖配置文件）")

	// 自动补全命令（cobra 自带）。
	// 生产 CLI 的必备功能：kubeeye completion bash > /etc/bash_completion.d/kubeeye
	root.CompletionOptions.DisableDefaultCmd = false
	return root
}

// init 加载配置并初始化日志。
func (a *app) init(cmd *cobra.Command) error {
	flags := cmd.Flags()

	path, _ := flags.GetString("config")
	cfg, err := config.Load(path)
	if err != nil {
		return err // 已是 errorsx 错误，带 Code=config 与 Op 链
	}

	// 【命令行 > 环境变量 > 配置文件 > 默认值】的最后一步。
	// 用 flags.Changed() 判断"用户是否显式传了这个 flag"，
	// 而不是判断值是否非空 —— 因为用户可能就是想传空值。
	// 不判断 Changed 的后果：flag 的零值会覆盖掉配置文件里的正确值，
	// 表现为"我在 yaml 里配的 log-level 怎么没生效"。
	if flags.Changed("log-level") {
		v, _ := flags.GetString("log-level")
		cfg.Log.Level = v
	}
	if flags.Changed("log-format") {
		v, _ := flags.GetString("log-format")
		cfg.Log.Format = v
	}

	if err := cfg.Validate(); err != nil {
		return err
	}

	a.cfg = cfg

	// 日志在这里统一初始化，之后所有包都能直接 slog.Info。
	logging.Setup(logging.Options{
		Level:     cfg.Log.Level,
		Format:    cfg.Log.Format,
		AddSource: cfg.Log.AddSource,
	})

	// 版本号放在这里声明，保证 cobra 的 --version 也能用。
	cmd.Root().Version = version.Get().String()
	return nil
}

// checkOptions 把配置转换成规则引擎的入参。
//
// 为什么要转换，而不是让 checker 直接读 config.Config？
//   因为 checker 定位是"可复用的库"，不该知道配置的存储格式。
//   这层转换只有 10 行，却换来 checker 的完全独立性
//   —— 这就是**依赖倒置**在日常开发里最具体的体现。
func (a *app) checkOptions() checker.Options {
	return checker.Options{
		Workers:         a.cfg.Check.Workers,
		PodPendingFor:   a.cfg.Check.PodPendingFor,
		PodRestartHigh:  a.cfg.Check.PodRestartHigh,
		NodeVersionSkew: a.cfg.Check.NodeVersionSkew,
		Disable:         toSet(a.cfg.Check.Disable),
	}
}

// toSet 把 slice 转成集合，把 O(n) 的查找降为 O(1)。
//
// 什么时候值得转？经验：
//   n < 10 且只查一两次 → 直接遍历更简单（省一次内存分配）
//   n 较大或要反复查（比如每条规则都查一次是否被禁用）→ 必须转
// 这里是后者：9 条规则 × 每次巡检都要查。
func toSet(items []string) map[string]bool {
	if len(items) == 0 {
		return nil
	}
	s := make(map[string]bool, len(items))
	for _, it := range items {
		s[it] = true
	}
	return s
}
