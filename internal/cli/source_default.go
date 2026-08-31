//go:build !k8s

package cli

import (
	"github.com/ops/kubeeye/internal/collector"
	"github.com/ops/kubeeye/internal/config"
	"github.com/ops/kubeeye/internal/errorsx"
)

// openSource 按配置创建数据源（未启用 k8s 支持的版本）。
//
// 这个文件带 `//go:build !k8s` 标签，
// 与 source_k8s.go 形成**互斥的一对**：
//   默认构建          → 编译本文件（只有 mock）
//   go build -tags k8s → 编译 source_k8s.go（mock + 真实集群）
//
// 这种"用构建标签提供同一函数的不同实现"是 Go 里做**条件编译**的标准手法，
// 用途包括：
//   - 平台差异（linux / windows / darwin）
//   - 功能开关（开源版 / 企业版）
//   - 依赖隔离（本项目：避免默认引入庞大的 client-go）
//
// K8s 源码里大量使用这个技巧，例如：
//   pkg/kubelet/... 下的一堆 _linux.go / _windows.go
//   vendor/k8s.io/utils/... 里的 _cgo.go / _nocgo.go
func openSource(cfg *config.Config, mockNodes, mockPods int) (collector.DataSource, error) {
	switch cfg.Mode {
	case "", "mock":
		// seed 固定为 42：保证每次 mock 结果一致，便于对照与复现。
		// （42 是《银河系漫游指南》里"生命、宇宙以及一切的终极答案"，
		//   程序员传统上用它当默认随机种子。）
		return collector.NewMockSource(42, mockNodes, mockPods), nil

	case "k8s":
		// 不返回"假装成功"的 mock！
		// 用户明确要求连真实集群，静默降级成假数据会导致
		// "我看了一眼报告觉得集群很健康"这种严重后果。
		// 原则：**无法完成用户明确要求的操作时，必须失败，不能降级**。
		return nil, errorsx.New(errorsx.CodeUsage, "cli.source",
			"当前二进制未编译 k8s 数据源；请执行：go get k8s.io/client-go@v0.31.2 && go build -tags k8s ./cmd/kubeeye（详见课程第 6 章）")

	default:
		return nil, errorsx.New(errorsx.CodeConfig, "cli.source",
			"unknown mode %q, want one of [mock k8s]", cfg.Mode)
	}
}
