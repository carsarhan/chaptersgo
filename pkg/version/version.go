// Package version 统一输出二进制的版本信息。
//
// 为什么要有这个包？运维排障第一句话永远是"你跑的是哪个版本"。
// 生产事故复盘里，最常见的坑就是"以为跑的是 v1.2，实际是 v1.1"。
// 因此所有云原生项目（kubectl、containerd、etcd）都提供 version 子命令。
package version

import (
	"fmt"
	"runtime"
	"runtime/debug"
)

// 这三个变量是包级变量而非常量，因为要在编译期被 -ldflags -X 覆盖。
// 常量（const）会被编译器内联，链接期无法修改，必须用 var。
//
// 构建命令（写进 Makefile，见仓库根目录）：
//
//	go build -ldflags "-X github.com/ops/kubeeye/pkg/version.Version=$(VERSION) \
//	                   -X github.com/ops/kubeeye/pkg/version.Commit=$(COMMIT)" ./cmd/kubeeye
//
// 这就是 KubeKey / Sealos 的 Makefile 里那串 -ldflags 的作用，
// 现在你不仅能照抄，还知道它为什么必须指向"包路径.变量名"。
var (
	Version = "dev"
	Commit  = "none"
	Date    = "unknown"
)

// Info 是一次性快照。用结构体而不是全局变量，是为了让调用方可以
// 直接 json.Marshal 成结构化日志字段。
type Info struct {
	Version   string `json:"version"`
	Commit    string `json:"commit"`
	Date      string `json:"date"`
	GoVersion string `json:"goVersion"`
	Platform  string `json:"platform"`
}

// Get 返回构建期信息，并尝试用 debug.ReadBuildInfo 补齐缺失字段。
//
// debug.ReadBuildInfo 读取的是**编译进二进制里的构建元数据**（Go 1.18+）。
// 它的价值：即使忘了传 -ldflags，只要源码是用 git 管理的，
// 依然能拿到 vcs.revision 和 vcs.time —— 相当于免费的"兜底版本号"。
//
// 注意：只有当二进制是从模块根目录构建时，Main.Version 才有值；
// `go run` 出来的程序 Main.Version == "(devel)"，所以要显式排除。
func Get() Info {
	info := Info{
		Version:   Version,
		Commit:    Commit,
		Date:      Date,
		GoVersion: runtime.Version(),
		Platform:  runtime.GOOS + "/" + runtime.GOARCH,
	}

	bi, ok := debug.ReadBuildInfo()
	if !ok {
		// 极少数情况（如被某些打包工具裁剪）读不到，直接返回已有信息，不视为错误。
		return info
	}

	if info.Version == "dev" && bi.Main.Version != "" && bi.Main.Version != "(devel)" {
		info.Version = bi.Main.Version
	}
	for _, s := range bi.Settings {
		switch s.Key {
		case "vcs.revision":
			if info.Commit == "none" {
				info.Commit = s.Value
			}
		case "vcs.time":
			if info.Date == "unknown" {
				info.Date = s.Value
			}
		case "vcs.modified":
			// 脏工作区：代码被改过但没提交。
			// 排障时这个标记极其重要 —— 它解释了"版本号对得上但行为对不上"。
			if s.Value == "true" {
				info.Commit += "-dirty"
			}
		}
	}
	return info
}

// String 实现 fmt.Stringer 接口。
//
// 这是一个贯穿整个 Go 生态的约定：任何类型只要实现 String() string，
// 就会被 fmt.Println、日志库、%v/%s 自动调用。
// 后面 report 包里还会用它来统一渲染。
func (i Info) String() string {
	return fmt.Sprintf("kubeeye %s (commit=%s, built=%s, %s, %s)",
		i.Version, i.Commit, i.Date, i.GoVersion, i.Platform)
}
