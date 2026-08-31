# kubeeye Makefile
#
# 为什么要有 Makefile？
#   1. 把"构建参数"固化下来（-ldflags、build tag），避免每个人敲得不一样；
#   2. CI 与本地用同一套命令，杜绝"我本地能跑，CI 挂了"；
#   3. 新人 clone 下来 `make help` 就知道怎么玩。
#
# 注意：Makefile 的缩进必须是 **Tab**，不能用空格，否则报
# "missing separator" —— 这是每个写 Makefile 的人都踩过的坑。

BINARY  := kubeeye
PKG     := github.com/ops/kubeeye
CMDDIR  := ./cmd/kubeeye
VERSION ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo dev)
COMMIT  ?= $(shell git rev-parse --short HEAD 2>/dev/null || echo none)
DATE    ?= $(shell date -u +%Y-%m-%dT%H:%M:%SZ)

# -ldflags -X 在链接期改写包级变量的值（见 pkg/version/version.go 的说明）
# -s -w 去掉符号表与 DWARF 调试信息，二进制体积能小 30% 左右
LDFLAGS := -s -w \
	-X $(PKG)/pkg/version.Version=$(VERSION) \
	-X $(PKG)/pkg/version.Commit=$(COMMIT) \
	-X $(PKG)/pkg/version.Date=$(DATE)

.PHONY: help build build-k8s run test bench vet fmt lint tidy clean

help: ## 显示帮助
	@grep -E '^[a-zA-Z_-]+:.*?## .*$$' $(MAKEFILE_LIST) | \
		awk 'BEGIN {FS = ":.*?## "}; {printf "  \033[36m%-14s\033[0m %s\n", $$1, $$2}'

build: ## 构建（mock 模式，无 client-go 链接依赖）
	go build -ldflags '$(LDFLAGS)' -o bin/$(BINARY) $(CMDDIR)

build-k8s: ## 构建（含 client-go，可连真实集群）
	go build -tags k8s -ldflags '$(LDFLAGS)' -o bin/$(BINARY) $(CMDDIR)

# 同时验证两种 tag 组合：build tag 最容易出的问题就是"某个分支签名漂移导致编译失败但没人发现"
build-all: build build-k8s ## 构建全部 tag 组合

run: ## 用假数据跑一次巡检
	go run $(CMDDIR) collect --format table

test: ## 单元测试（显示覆盖率）
	go test -race -cover ./...

bench: ## 性能基准测试
	go test -bench=. -benchmem ./...

vet: ## 静态检查
	go vet ./...

fmt: ## 格式化
	gofmt -l -w .

lint: ## 代码检查（需先安装 golangci-lint）
	golangci-lint run ./...

tidy: ## 整理依赖
	go mod tidy

clean: ## 清理产物
	rm -rf bin/

# —— 下面两条是给课程第 9 章用的性能分析命令 ——

# 采集 2000 个 Pod 时的内存/CPU profile
prof-cpu: ## 采集 CPU profile
	go run $(CMDDIR) collect --format json --out /dev/null --mock-pods 20000

# 常驻服务 + pprof：另开终端执行
#   go tool pprof -http=:0 http://localhost:8080/debug/pprof/heap
prof-serve: ## 启动带 pprof 的服务
	go run $(CMDDIR) serve --pprof --refresh 10s
