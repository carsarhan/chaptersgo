//go:build k8s

package cli

import (
	"github.com/ops/kubeeye/internal/collector"
	"github.com/ops/kubeeye/internal/config"
	"github.com/ops/kubeeye/internal/errorsx"
	kubeeyek8s "github.com/ops/kubeeye/internal/k8s"
)

// openSource 按配置创建数据源（启用 k8s 支持的版本）。
//
// 与 source_default.go 签名完全相同 —— 这是构建标签能够工作的前提：
// **所有分支必须提供同名同签名的符号**，否则链接期会报 "undefined"。
//
// 实践建议：把这类文件成对维护，并在 Code Review 时重点检查签名一致性。
// 更稳妥的做法是写一个 `make build-all` 把每种 tag 组合都编译一遍，
// 这样 CI 能第一时间发现签名漂移（见仓库根目录 Makefile）。
func openSource(cfg *config.Config, mockNodes, mockPods int) (collector.DataSource, error) {
	switch cfg.Mode {
	case "", "mock":
		return collector.NewMockSource(42, mockNodes, mockPods), nil

	case "k8s":
		src, err := kubeeyek8s.New(cfg.Cluster.Kubeconfig, cfg.Cluster.Context)
		if err != nil {
			// 包装错误时带上 Code=source，
			// 这样根命令的 switch 会打印"检查 kubeconfig 与网络连通性"的提示。
			// 这是"错误分类 → 用户提示"链路的完整闭环。
			return nil, errorsx.Wrap(errorsx.CodeSource, "cli.source", err)
		}
		return src, nil

	default:
		return nil, errorsx.New(errorsx.CodeConfig, "cli.source",
			"unknown mode %q, want one of [mock k8s]", cfg.Mode)
	}
}
