// Package main 是 kubeeye 的进程入口。
//
// 设计原则：**main 只做"组装"和"信号转发"，不放任何业务逻辑。**
// 原因有三：
//  1. main 包无法被 import，写在 main 里的逻辑无法被单元测试覆盖；
//  2. 业务逻辑下沉到 internal/ 后，可以随意重构而不影响入口；
//  3. 所有真实项目（kubectl、kubelet、Sealos）都是这个结构：
//     main.go 只负责 signal → ctx → Execute(ctx)。
//
// 如果你去看 client-go 或 KubeKey 的 cmd/ 目录，会发现结构几乎一模一样。
package main

import (
	"context"
	"os"
	"os/signal"
	"syscall"

	"github.com/ops/kubeeye/internal/cli"
)

func main() {
	// signal.NotifyContext 是 Go 1.16 引入的"信号 → context 取消"桥接器。
	// 为什么不用 signal.Notify(ch) 自己监听？
	//   因为 context 会自动向下传递给所有下游调用（HTTP 请求、client-go List、
	//   goroutine 里的 for-select），一处取消，全链路退出；
	//   而自己监听 channel 需要在每一层手动传递"退出通知"，极易漏掉某个 goroutine
	//   造成 goroutine 泄漏 —— 这是运维类长驻进程最常见的内存缓慢增长原因。
	//
	// 捕获 SIGINT（Ctrl+C）与 SIGTERM（kubectl delete pod / systemd stop 发送的信号）。
	// 不捕获 SIGKILL —— 它无法被捕获，进程会被内核直接杀掉，这也是为什么
	// K8s 的 terminationGracePeriodSeconds 对 SIGKILL 无效。
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)

	// defer stop() 会恢复默认的信号处理行为。
	// 如果不调用 stop()，第二次收到 SIGTERM 时信号仍然被忽略，进程无法被强杀，
	// 在 K8s 里表现为 Pod 卡在 Terminating 直到宽限期结束。
	defer stop()

	// Execute 内部已完成错误打印（带错误码与操作上下文），这里只决定进程退出码。
	// 约定：0 成功，1 运行失败，2 配置/用法错误 —— 与 kubectl 保持一致，
	// 方便在 shell 脚本里用 $? 区分"我写错了"和"集群出问题了"。
	if err := cli.Execute(ctx); err != nil {
		os.Exit(1)
	}
}
