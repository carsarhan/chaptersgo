package cli

import (
	"fmt"

	"github.com/ops/kubeeye/pkg/version"
	"github.com/spf13/cobra"
)

func newVersionCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "version",
		Short: "输出版本信息",
		Run: func(cmd *cobra.Command, args []string) {
			// 用 cmd.OutOrStdout() 而不是 os.Stdout。
			// 好处：测试时可以 cmd.SetOut(buf) 捕获输出做断言，
			// 不需要重定向进程的真实 stdout。
			// 这是 cobra 提供的可测试性设计，写单测时会感谢它。
			fmt.Fprintln(cmd.OutOrStdout(), version.Get().String())
		},
	}
}
