package cli

import (
	"fmt"
	"os"
	"strings"
	"text/tabwriter"

	"github.com/ops/kubeeye/internal/checker"
	"github.com/ops/kubeeye/internal/collector"
	"github.com/spf13/cobra"
)

// newRulesCmd 列出所有内置采集器与规则。
//
// 这个命令看起来"没什么技术含量"，但它体现了工具设计的重要原则：
// **让用户能自己发现系统里有什么**。
// 没有它，用户就得去翻源码才知道有哪些规则可以 --disable。
//
// kubectl api-resources、promtool check rules 都是同类设计。
func newRulesCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "rules",
		Short: "列出内置采集器与巡检规则",
		RunE: func(cmd *cobra.Command, args []string) error {
			w := tabwriter.NewWriter(os.Stdout, 0, 2, 2, ' ', 0)
			// 与 report.TableFormatter 同样的注意事项：必须 Flush。
			defer w.Flush()

			fmt.Fprintln(w, "== COLLECTORS ==")
			fmt.Fprintln(w, "NAME\tDESCRIPTION")
			for _, c := range collector.DefaultRegistry().All() {
				fmt.Fprintf(w, "%s\t%s\n", c.Name(), c.Description())
			}

			fmt.Fprintln(w)
			fmt.Fprintln(w, "== RULES ==")
			fmt.Fprintln(w, "ID\tSEVERITY\tADVICE")
			for _, r := range checker.Rules() {
				// 建议文本可能很长，截断到 60 字符保持表格可读。
				// 不做截断的话，一条长建议会把整个表格撑变形，
				// 反而看不清 —— 终端输出的本质是"扫一眼能懂"。
				fmt.Fprintf(w, "%s\t%s\t%s\n", r.ID(), r.Severity(), truncate(r.Advice(), 60))
			}

			fmt.Fprintln(w)
			fmt.Fprintln(w, "提示：用 check.disable 配置项或 KUBEEYE_CHECK_DISABLE 环境变量（逗号分隔）禁用规则。")
			return nil
		},
	}
}

// truncate 截断字符串并加省略号。
//
// 注意用 rune 而不是 byte 计数：
//   s[:60] 对中文会**切断 UTF-8 字节序列**，产生乱码（如 "优\xe7\xa1"）。
//   []rune(s) 转换后按字符计数才是正确的。
// 这是处理多字节字符时的必修课 —— Go 的 len(string) 返回的是字节数，不是字符数。
func truncate(s string, max int) string {
	if max <= 0 {
		return s
	}
	runes := []rune(s)
	if len(runes) <= max {
		return s
	}
	// 处理换行：多行建议只保留第一行
	if i := strings.IndexByte(s, '\n'); i >= 0 && i < max {
		max = i
	}
	return string(runes[:max]) + "..."
}
