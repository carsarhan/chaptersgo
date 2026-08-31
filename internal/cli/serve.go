package cli

import (
	"time"

	"github.com/ops/kubeeye/internal/collector"
	"github.com/ops/kubeeye/internal/inspect"
	"github.com/ops/kubeeye/internal/server"
	"github.com/spf13/cobra"
)

// newServeCmd 构造 serve 子命令（常驻服务模式）。
func newServeCmd(a *app) *cobra.Command {
	var (
		mockNodes int
		mockPods  int
		listen    string
		refresh   time.Duration
		pprof     bool
	)

	cmd := &cobra.Command{
		Use:   "serve",
		Short: "以常驻服务方式运行，暴露 /metrics 与 /api/v1/report",
		Long: `serve 会启动一个 HTTP 服务：

  GET /healthz        存活探针
  GET /readyz         就绪探针（完成首次采集后才 200）
  GET /api/v1/report  完整巡检报告（JSON）
  GET /metrics        Prometheus 指标

采集与抓取是解耦的：服务按 --refresh 周期在后台采集并缓存，
Prometheus 抓取时直接读缓存，避免把请求放大到 APIServer。`,
		Example: `  kubeeye serve --listen :8080
  curl localhost:8080/metrics | head
  curl localhost:8080/api/v1/report | jq .summary`,

		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := cmd.Context()

			src, err := openSource(a.cfg, mockNodes, mockPods)
			if err != nil {
				return err
			}

			// 复用与 collect 完全相同的编排逻辑。
			// 这就是 internal/inspect 这一层存在的意义：
			// 两种运行模式共享同一份"业务大脑"，只是出口不同。
			ins := inspect.New(inspect.Dependencies{
				Source:      src,
				Collectors:  collector.DefaultRegistry().All(),
				CheckOpts:   a.checkOptions(),
				Concurrency: a.cfg.Collect.Concurrency,
				Timeout:     a.cfg.Collect.Timeout,
				ClusterName: a.cfg.Cluster.ClusterName,
				Namespaces:  a.cfg.Cluster.Namespaces,
			})

			// Provider 是一个 func(ctx) (*Report, error)。
			// 我们把 Inspector.Run 直接适配成它 ——
			// 因为方法签名恰好一致，可以**直接传方法值**（method value）。
			//
			// ins.Run 的类型是 func(context.Context) (*model.Report, error)，
			// 与 server.Provider 完全一致，所以能直接赋值。
			// 如果签名不完全一致，就要用闭包包一层：
			//   provider := func(ctx context.Context) (*model.Report, error) {
			//       return ins.Run(ctx)
			//   }
			// 这体现了 Go 的一个设计取向：**函数是一等公民，
			// 方法值可以直接当函数传递**（编译器会自动绑定 receiver）。
			var provider server.Provider = ins.Run

			if listen == "" {
				listen = a.cfg.Server.Listen
			}
			if refresh == 0 {
				refresh = a.cfg.Server.Refresh
			}

			srv := server.New(server.Options{
				Listen:         listen,
				MetricsPath:    a.cfg.Server.MetricsPath,
				Refresh:        refresh,
				ReadTimeout:    a.cfg.Server.ReadTimeout,
				WriteTimeout:   a.cfg.Server.WriteTimeout,
				IdleTimeout:    a.cfg.Server.IdleTimeout,
				ShutdownTimout: a.cfg.Server.ShutdownTimout,
				Pprof:          pprof || a.cfg.Server.Pprof,
			}, provider, nil)

			// Run 会一直阻塞，直到 ctx 取消（Ctrl+C / SIGTERM）或监听失败。
			return srv.Run(ctx)
		},
	}

	f := cmd.Flags()
	f.StringVar(&listen, "listen", "", "监听地址（覆盖配置文件）")
	f.DurationVar(&refresh, "refresh", 0, "后台采集周期，0 表示用配置文件的值")
	f.BoolVar(&pprof, "pprof", false, "开启 /debug/pprof（有信息泄露风险，仅排障时临时开启）")
	f.IntVar(&mockNodes, "mock-nodes", 12, "mock 模式下的节点数量")
	f.IntVar(&mockPods, "mock-pods", 300, "mock 模式下的 Pod 数量")

	return cmd
}
