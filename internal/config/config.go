// Package config 负责配置的加载、覆盖与校验。
//
// 配置优先级（低 → 高），这是云原生工具的行规：
//
//	内置默认值 < 配置文件 < 环境变量 < 命令行 flag
//
// 为什么是"命令行最高"？因为运维在排障时最常做的事就是
// `kubeeye collect --log-level debug` 临时改一个值，
// 如果命令行被配置文件覆盖，他就得去改文件 —— 那在多集群环境下是灾难。
package config

import (
	"errors"
	"fmt"
	"os"
	"reflect"
	"strconv"
	"strings"
	"time"

	"github.com/ops/kubeeye/internal/errorsx"
	"gopkg.in/yaml.v3"
)

// Config 是配置根结构。
//
// 每个字段都带 yaml / json / env 三类 tag：
//   yaml —— 配置文件字段名
//   json —— 对外输出（/api/v1/config 方便排障"到底用的哪套配置"）
//   env  —— 环境变量名（下面 applyEnv 用反射读取）
//
// 为什么不用 viper 一把梭？
//   viper 方便，但它把"配置从哪来"这件事隐藏得太深，
//   排障时你很难回答"这个 log-level 到底是 flag 还是 env 还是文件给的"。
//   自己写 80 行实现，换来完全可控的优先级链 —— 对运维工具来说值得。
//   而且 KubeKey / Sealos 用的是 viper，等你读懂这块，再看 viper 只是换个 API。
type Config struct {
	Mode    string        `yaml:"mode" json:"mode" env:"KUBEEYE_MODE"`
	Cluster ClusterConfig `yaml:"cluster" json:"cluster"`
	Collect CollectConfig `yaml:"collect" json:"collect"`
	Check   CheckConfig   `yaml:"check" json:"check"`
	Server  ServerConfig  `yaml:"server" json:"server"`
	Log     LogConfig     `yaml:"log" json:"log"`
}

type ClusterConfig struct {
	// Kubeconfig 为空时走 client-go 的默认查找链：
	// --kubeconfig > $KUBECONFIG > ~/.kube/config > in-cluster SA
	// 这套"约定优于配置"的兜底机制是 kubectl 体验好的关键，我们要照抄。
	Kubeconfig string `yaml:"kubeconfig" json:"kubeconfig" env:"KUBEEYE_KUBECONFIG"`
	Context    string `yaml:"context" json:"context" env:"KUBEEYE_CONTEXT"`

	// Namespaces 为空表示所有命名空间（对应 K8s 里 namespace == ""）。
	// 这里刻意不使用 `[]string{}` 表示"全选"，因为 JSON 里 null 和 [] 难区分。
	Namespaces []string `yaml:"namespaces" json:"namespaces" env:"KUBEEYE_NAMESPACES"`

	// ClusterName 只用于报告展示。
	ClusterName string `yaml:"clusterName" json:"clusterName" env:"KUBEEYE_CLUSTER_NAME"`
}

type CollectConfig struct {
	// Timeout 是单次采集的总超时。
	// 用 time.Duration 而不是 int64 秒数：yaml 里能写 "30s"，
	// 语义自解释，杜绝"这个字段到底是秒还是毫秒"的经典事故。
	Timeout time.Duration `yaml:"timeout" json:"timeout" env:"KUBEEYE_COLLECT_TIMEOUT"`

	// Concurrency 控制并发采集器数量。
	// 为什么需要它？client-go 默认 QPS=5 Burst=10，
	// 无脑起 50 个 goroutine 打 APIServer 会被限流，
	// 严重时把 APIServer 打挂（真实事故：巡检工具打崩控制面）。
	// 限流是对被观测系统的尊重，也是 SRE 的基本素养。
	Concurrency int `yaml:"concurrency" json:"concurrency" env:"KUBEEYE_COLLECT_CONCURRENCY"`

	// Collectors 为空表示启用全部内置采集器。
	Collectors []string `yaml:"collectors" json:"collectors" env:"KUBEEYE_COLLECTORS"`
}

type CheckConfig struct {
	Workers int      `yaml:"workers" json:"workers" env:"KUBEEYE_CHECK_WORKERS"`
	Disable []string `yaml:"disable" json:"disable" env:"KUBEEYE_CHECK_DISABLE"`

	// 阈值类配置：把"多少算多"从代码里抽出来。
	// 硬编码阈值的后果：不同集群规模不同，改一次阈值就要重新发版。
	PodPendingFor   time.Duration `yaml:"podPendingFor" json:"podPendingFor" env:"KUBEEYE_POD_PENDING_FOR"`
	PodRestartHigh  int32         `yaml:"podRestartHigh" json:"podRestartHigh" env:"KUBEEYE_POD_RESTART_HIGH"`
	NodeVersionSkew string        `yaml:"nodeVersionSkew" json:"nodeVersionSkew" env:"KUBEEYE_NODE_VERSION_SKEW"`
}

type ServerConfig struct {
	Listen      string        `yaml:"listen" json:"listen" env:"KUBEEYE_LISTEN"`
	MetricsPath string        `yaml:"metricsPath" json:"metricsPath" env:"KUBEEYE_METRICS_PATH"`
	// Refresh 是后台自动重新采集的周期；0 表示只在请求时采集。
	Refresh time.Duration `yaml:"refresh" json:"refresh" env:"KUBEEYE_REFRESH"`

	// 三个超时是 HTTP 服务的"三道防线"，缺一个都可能被慢客户端拖死：
	//   ReadTimeout   —— 防止慢请求攻击（Slowloris）
	//   WriteTimeout  —— 防止下游处理耗时过长占住连接
	//   IdleTimeout   —— 及时回收 keep-alive 空闲连接
	// 不设置它们的 http.Server 在生产环境等于裸奔。
	ReadTimeout    time.Duration `yaml:"readTimeout" json:"readTimeout"`
	WriteTimeout   time.Duration `yaml:"writeTimeout" json:"writeTimeout"`
	IdleTimeout    time.Duration `yaml:"idleTimeout" json:"idleTimeout"`
	ShutdownTimout time.Duration `yaml:"shutdownTimeout" json:"shutdownTimeout"`

	// Pprof 默认关闭。pprof 会暴露堆内存快照与 goroutine 栈，
	// 属于信息泄露面，且 /debug/pprof/heap?gc=1 会强制 GC 影响性能。
	Pprof bool `yaml:"pprof" json:"pprof" env:"KUBEEYE_PPROF"`
}

type LogConfig struct {
	Level     string `yaml:"level" json:"level" env:"KUBEEYE_LOG_LEVEL"`
	Format    string `yaml:"format" json:"format" env:"KUBEEYE_LOG_FORMAT"`
	AddSource bool   `yaml:"addSource" json:"addSource" env:"KUBEEYE_LOG_ADD_SOURCE"`
}

// Defaults 返回内置默认值。
//
// 返回值而不是指针：配置是小对象，值语义更安全（调用方改副本不影响全局默认值）。
// 只有需要区分"未设置"与"零值"的字段才用指针 —— 见 ClusterConfig 说明。
func Defaults() Config {
	return Config{
		Mode: "mock",
		Cluster: ClusterConfig{
			ClusterName: "default",
		},
		Collect: CollectConfig{
			Timeout:     30 * time.Second,
			Concurrency: 4,
		},
		Check: CheckConfig{
			Workers:         8,
			PodPendingFor:   5 * time.Minute,
			PodRestartHigh:  10,
			NodeVersionSkew: "", // 空 = 以集群内多数派版本为准
		},
		Server: ServerConfig{
			Listen:         ":8080",
			MetricsPath:    "/metrics",
			Refresh:        60 * time.Second,
			ReadTimeout:    10 * time.Second,
			WriteTimeout:   30 * time.Second,
			IdleTimeout:    60 * time.Second,
			ShutdownTimout: 15 * time.Second,
		},
		Log: LogConfig{
			Level:  "info",
			Format: "text",
		},
	}
}

// Load 按"默认值 → 文件 → 环境变量"的顺序构建配置。
// 命令行 flag 的合并在 internal/cli 里做（flag 只有 cobra 那边才知道）。
func Load(path string) (*Config, error) {
	// 1) 从默认值开始。这样配置文件里只写"要改的几行"，
	//    不会因为升级新增字段而导致老配置文件失效。
	cfg := Defaults()

	if path != "" {
		f, err := os.Open(path)
		if err != nil {
			// 文件不存在不算致命错误（用户可能只想用默认值），
			// 但"文件存在却打不开"（权限问题）必须报错。
			if os.IsNotExist(err) {
				return &cfg, nil
			}
			return nil, errorsx.Wrap(errorsx.CodeConfig, "config.open", err).
				With("path", path)
		}
		defer f.Close()

		dec := yaml.NewDecoder(f)
		// KnownFields(true) 是**最重要的一个开关**：
		// 配置文件里出现未知字段（比如把 kubeconfig 写成 kubeConfig）时直接报错，
		// 而不是静默忽略。
		// 不做这个检查的后果：你以为改了配置，其实工具一直在用默认值，
		// 排查半天发现是拼写错误 —— 这是 YAML 配置最经典的坑。
		dec.KnownFields(true)
		if err := dec.Decode(&cfg); err != nil {
			return nil, errorsx.Wrap(errorsx.CodeConfig, "config.decode", err).
				With("path", path)
		}
	}

	// 2) 环境变量覆盖（支持 KUBEEYE_ 前缀，方便在 K8s 里用 envFrom 注入）
	if err := applyEnv(&cfg); err != nil {
		return nil, err
	}

	// 3) 最后一次统一校验：把"能用但不对"的配置挡在门口
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	return &cfg, nil
}

// Validate 校验配置合法性。
//
// 关键设计：用 errors.Join 聚合**所有**错误，而不是遇到第一个就返回。
// 运维体验差别巨大：
//   逐个返回 → 改一次跑一次，改 5 个错要重启 5 次；
//   一次返回 → 一次看到全部 5 个，改完一次通过。
func (c *Config) Validate() error {
	var errs []error

	switch c.Mode {
	case "mock", "k8s":
	default:
		errs = append(errs, errorsx.New(errorsx.CodeConfig, "config.mode",
			"unknown mode %q, want one of [mock k8s]", c.Mode))
	}

	if c.Collect.Timeout <= 0 {
		errs = append(errs, errorsx.New(errorsx.CodeConfig, "config.collect.timeout",
			"must be > 0, got %v", c.Collect.Timeout))
	}
	if c.Collect.Concurrency <= 0 {
		errs = append(errs, errorsx.New(errorsx.CodeConfig, "config.collect.concurrency",
			"must be > 0, got %d", c.Collect.Concurrency))
	}
	if c.Check.Workers <= 0 {
		errs = append(errs, errorsx.New(errorsx.CodeConfig, "config.check.workers",
			"must be > 0, got %d", c.Check.Workers))
	}
	if c.Server.Listen == "" {
		errs = append(errs, errorsx.New(errorsx.CodeConfig, "config.server.listen",
			"must not be empty"))
	}

	// errors.Join 返回的 error 支持 errors.Is/As 穿透所有子错误（Go 1.20+）。
	return errors.Join(errs...)
}

// ---------------------------------------------------------------------------
// 环境变量覆盖：反射实战
// ---------------------------------------------------------------------------
//
// 为什么这里用反射而不是写一堆 if？
//   if v := os.Getenv("KUBEEYE_MODE"); v != "" { cfg.Mode = v }
//   ... × 20 个字段 = 60 行重复代码，且新增字段时极易忘记补。
//
// 反射的代价：编译期失去类型检查、性能差（约慢 100 倍）。
// 但它只在进程启动时跑一次、只处理 20 个字段 —— 完全可接受。
// **这是反射的正确使用场景：低频 + 通用 + 元驱动。**
// 反例：在热路径（每个 HTTP 请求）里用反射做字段拷贝，那是性能自杀。

func applyEnv(cfg *Config) error {
	v := reflect.ValueOf(cfg).Elem() // Elem() 解指针，拿到可寻址的 struct
	return walkEnv(v, "")
}

func walkEnv(v reflect.Value, path string) error {
	t := v.Type()

	for i := 0; i < t.NumField(); i++ {
		field := t.Field(i)
		fv := v.Field(i)

		// 只处理导出字段：未导出字段 CanSet()==false，强行 Set 会 panic。
		// 这是反射的第一条铁律：**先问 CanSet，再 Set**。
		if !fv.CanSet() {
			continue
		}

		name := field.Name
		if path != "" {
			name = path + "." + name
		}

		// 嵌套结构体：递归下去（如 Config.Server.Listen）
		if fv.Kind() == reflect.Struct {
			if err := walkEnv(fv, name); err != nil {
				return err
			}
			continue
		}

		envKey := field.Tag.Get("env")
		if envKey == "" {
			continue
		}
		raw, ok := os.LookupEnv(envKey)
		// 用 LookupEnv 而不是 Getenv：
		// 空字符串是合法值（如 KUBEEYE_NAMESPACES="" 表示全部命名空间），
		// Getenv 无法区分"未设置"和"设置为空"。
		if !ok {
			continue
		}
		if err := setField(fv, raw); err != nil {
			return errorsx.Wrap(errorsx.CodeConfig, "config.env", err).
				With("env", envKey).With("field", name)
		}
	}
	return nil
}

func setField(fv reflect.Value, raw string) error {
	switch fv.Kind() {
	case reflect.String:
		fv.SetString(raw)

	case reflect.Bool:
		b, err := strconv.ParseBool(raw)
		if err != nil {
			return fmt.Errorf("invalid bool %q: %w", raw, err)
		}
		fv.SetBool(b)

	case reflect.Int, reflect.Int32, reflect.Int64:
		// 【必须最先判断 time.Duration】
		// Duration 的底层类型是 int64，Kind() 也是 reflect.Int64，
		// 如果先走 ParseInt("45s") 会直接报错（"45s" 不是整数）。
		// 判断依据是**精确类型**而不是 Kind：
		//   fv.Type() == reflect.TypeOf(time.Duration(0))
		// 因为 int64 与 time.Duration 是两种不同的具名类型。
		//
		// （这个 bug 是被 TestApplyEnv 抓出来的 —— 这就是写测试的价值：
		//   它能在你以为"逻辑很简单"的地方，找出顺序错误。）
		if fv.Type() == reflect.TypeOf(time.Duration(0)) {
			d, err := time.ParseDuration(raw)
			if err != nil {
				return fmt.Errorf("invalid duration %q: %w", raw, err)
			}
			fv.SetInt(int64(d))
			return nil
		}

		n, err := strconv.ParseInt(raw, 10, 64)
		if err != nil {
			return fmt.Errorf("invalid int %q: %w", raw, err)
		}
		// Overflow 检查：int32 字段被塞进 99999999999 会静默截断。
		if fv.OverflowInt(n) {
			return fmt.Errorf("value %d overflows %s", n, fv.Type())
		}
		fv.SetInt(n)

	case reflect.Slice:
		// 只支持 []string，逗号分隔（与 kubectl --namespace=a,b 一致）
		if fv.Type().Elem().Kind() != reflect.String {
			return fmt.Errorf("unsupported slice type %s", fv.Type())
		}
		// 空字符串 → nil，语义是"未指定"，与"指定为空列表"区分开
		if strings.TrimSpace(raw) == "" {
			fv.Set(reflect.Zero(fv.Type()))
			return nil
		}
		parts := strings.Split(raw, ",")
		for i := range parts {
			parts[i] = strings.TrimSpace(parts[i])
		}
		fv.Set(reflect.ValueOf(parts))

	default:
		return fmt.Errorf("unsupported field kind %s", fv.Kind())
	}
	return nil
}
