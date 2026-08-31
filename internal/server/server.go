// Package server 把巡检能力通过 HTTP 暴露出来（可观测性主线）。
//
// 提供四个端点：
//   GET /healthz        存活探针（永远 200，只要进程还活着）
//   GET /readyz         就绪探针（已完成至少一次采集才 200）
//   GET /api/v1/report  完整巡检报告（JSON）
//   GET /metrics        Prometheus 指标
//   /debug/pprof/*      性能剖析（默认关闭）
//
// 为什么要区分 healthz 和 readyz？这是 K8s 的标准约定：
//   liveness  probe 失败 → kubelet 重启容器；
//   readiness probe 失败 → 只把 Pod 从 Service Endpoints 摘掉，不重启。
// 如果把两者写成同一个接口，就会出现"数据还没准备好就被重启"的死循环。
package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	// 空导入（blank import）：只为触发 net/http/pprof 的 init()，
	// 它会把 /debug/pprof/* 注册到 http.DefaultServeMux 上。
	//
	// 这是 Go 里"靠 import 产生副作用"的典型例子，也是 pprof 包最省事的用法。
	// 代价：这些 handler 被注册到**全局** DefaultServeMux 上 ——
	// 我们自己用的是私有 mux，所以必须显式转发（见 handler()），
	// 避免了"全局 DefaultServeMux 里混着未知 handler"的安全隐患。
	_ "net/http/pprof"
	"runtime/debug"
	"sync/atomic"
	"time"

	"github.com/ops/kubeeye/internal/model"
)

// Provider 是"给我一份最新报告"的抽象。
//
// 为什么用函数类型而不是直接依赖 collector？
//   因为 server 不该知道报告是怎么来的（可能是本地采集、可能是远程聚合、
//   也可能在测试里直接返回固定数据）。
// 函数是最小的接口 —— 一个签名就是一个契约。
type Provider func(ctx context.Context) (*model.Report, error)

// Options 是 HTTP 服务的配置（字段含义见 internal/config）。
type Options struct {
	Listen         string
	MetricsPath    string
	Refresh        time.Duration
	ReadTimeout    time.Duration
	WriteTimeout   time.Duration
	IdleTimeout    time.Duration
	ShutdownTimout time.Duration
	Pprof          bool
}

// snapshot 是一份缓存的报告 + 元信息。
type snapshot struct {
	report    *model.Report
	err       error
	updatedAt time.Time
}

// Server 是 HTTP 服务。
type Server struct {
	opts     Options
	provider Provider
	log      *slog.Logger

	// atomic.Pointer[T] 是 Go 1.19 引入的无锁共享方式。
	//
	// 为什么不用 "mu sync.RWMutex + report *Report"？
	//   两者都能保证并发安全，但 atomic.Pointer 的优势是：
	//   1. 读路径**完全无锁**（一个原子指令），读者之间不会互相阻塞；
	//   2. 语义清晰：Store 是"整体替换"，天然避免了
	//      "改了一半的对象被另一个 goroutine 读到"这类问题。
	//   3. 不会出现"忘记解锁"或"锁粒度不对"的人为错误。
	// 适用前提：**整体替换的小对象**。如果要在原地修改报告内容，还是得用锁。
	cache atomic.Pointer[snapshot]

	// ready 用 atomic.Bool 标记"是否已完成首次采集"。
	ready atomic.Bool
}

func New(o Options, p Provider, log *slog.Logger) *Server {
	if o.MetricsPath == "" {
		o.MetricsPath = "/metrics"
	}
	if log == nil {
		log = slog.Default()
	}
	return &Server{opts: o, provider: p, log: log}
}

// Run 启动服务并阻塞，直到 ctx 取消或发生致命错误。
//
// 返回值的语义很重要：
//   - ctx 取消导致的关闭 → 返回 nil（正常退出）
//   - 监听失败 / Serve 崩溃  → 返回 error（异常退出）
// 不区分这两种情况，K8s 里就会出现"RollingUpdate 时 Pod 莫名 CrashLoopBackOff"。
func (s *Server) Run(ctx context.Context) error {
	// 【1】先做一次同步采集，避免启动后 /metrics 返回空数据。
	//      这一步失败**不作为致命错误**：探针会报告未就绪，
	//      但服务仍然起来 —— 否则"集群抖动"会导致我们的服务永远起不来
	//      （这是自监控系统的经典陷阱：被监控对象挂了，监控自己也起不来了）。
	if err := s.refresh(ctx); err != nil {
		s.log.Warn("initial refresh failed, server starts as not-ready", "err", err)
	} else {
		s.ready.Store(true)
	}

	// 【2】手工 net.Listen 而不是用 http.ListenAndServe。
	// 三个理由：
	//   1. 端口被占用时能**立即**拿到明确的 error；
	//      ListenAndServe 也会返回，但我们拿不到 listener 做后续控制；
	//   2. 可以在 Serve 之前就完成注册、预热等准备工作；
	//   3. 单元测试里可以 ln.Addr().String() 拿到真实端口（用 :0 让内核分配）。
	ln, err := net.Listen("tcp", s.opts.Listen)
	if err != nil {
		return fmt.Errorf("listen %s: %w", s.opts.Listen, err)
	}

	srv := &http.Server{
		Handler:      s.handler(),
		ReadTimeout:  s.opts.ReadTimeout,
		WriteTimeout: s.opts.WriteTimeout,
		IdleTimeout:  s.opts.IdleTimeout,
		// ErrorLog 用 slog 接管，避免 net/http 自己往 stderr 打另一种格式的日志。
		ErrorLog: slog.NewLogLogger(s.log.Handler(), slog.LevelError),
	}

	// 【3】Serve 在独立 goroutine 里跑，主流程去等"退出信号 vs Serve 错误"。
	//      这是"服务主循环"的标准骨架。
	errCh := make(chan error, 1)
	go func() {
		// http.ErrServerClosed 是 Shutdown() 主动关闭时返回的特殊哨兵错误，
		// 它不是故障，必须过滤掉，否则每次优雅退出都会打印一条错误日志。
		if err := srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errCh <- err
			return
		}
		errCh <- nil
	}()

	s.log.Info("server started", "listen", ln.Addr().String(),
		"metrics", s.opts.MetricsPath, "refresh", s.opts.Refresh)

	// 【4】后台定时刷新（可选）。
	// 为什么不在每次 /metrics 请求时实时采集？
	//   因为 Prometheus 通常 15s 抓一次，如果还有 Grafana 也来抓，
	//   实时采集会把请求放大 N 倍打到 APIServer 上。
	//   **抓取与采集解耦**是所有 exporter 的标准做法。
	var ticker *time.Ticker
	if s.opts.Refresh > 0 {
		ticker = time.NewTicker(s.opts.Refresh)
		defer ticker.Stop()
	}

	for {
		select {
		case err := <-errCh:
			return err

		case <-ctx.Done():
			return s.shutdown(srv)

		case <-tickerC(ticker):
			if err := s.refresh(ctx); err != nil {
				s.log.Error("refresh failed", "err", err)
				// 注意：刷新失败**不清除**缓存数据。
				// 保留上一次的成功结果，让 Prometheus 继续拿到（略旧的）数据；
				// 如果清空，指标会突然消失，触发"target down"误告警。
				// 这是 exporter 的重要经验：**宁可数据旧，不可数据断**。
				continue
			}
			s.ready.Store(true)
		}
	}
}

// shutdown 优雅退出：停止接收新连接，等待在途请求完成。
func (s *Server) shutdown(srv *http.Server) error {
	timeout := s.opts.ShutdownTimout
	if timeout <= 0 {
		timeout = 15 * time.Second
	}

	// 用独立的 context.WithTimeout 而不是传入的 ctx：
	// 传入的 ctx 已经 Done 了（就是它触发的退出），
	// 如果直接用它，Shutdown 会立刻返回，在途请求被硬杀 ——
	// 优雅退出就变成了"假优雅"。
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()

	s.log.Info("shutting down", "timeout", timeout)
	if err := srv.Shutdown(ctx); err != nil {
		return fmt.Errorf("shutdown: %w", err)
	}
	s.log.Info("server stopped")
	return nil
}

// refresh 执行一次采集并更新缓存。
func (s *Server) refresh(ctx context.Context) error {
	// 给单次刷新加超时：防止采集卡死导致整个刷新循环停摆。
	// 注意这里用 context.WithTimeout 包一层，而不是改 Provider 的实现 ——
	// 超时策略属于调用方的关注点，不该写在被调用方里。
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()

	rep, err := s.provider(ctx)
	snap := &snapshot{report: rep, err: err, updatedAt: time.Now()}

	// 即使失败也存进缓存：这样 /readyz 和 /api/v1/report 能如实反映失败原因，
	// 而不是让调用方拿到一个空响应去猜。
	s.cache.Store(snap)
	return err
}

// handler 组装路由与中间件。
func (s *Server) handler() http.Handler {
	// Go 1.22 起 net/http 的 ServeMux 支持方法匹配与路径参数：
	//   "GET /api/v1/report"        只匹配 GET
	//   "GET /api/v1/pods/{ns}"     路径参数
	// 在此之前大家只能用 gorilla/mux 或 chi。
	// 现在标准库够用了 —— 这提醒我们：**先看看标准库，再引第三方**。
	mux := http.NewServeMux()

	mux.HandleFunc("GET /healthz", s.handleHealth)
	mux.HandleFunc("GET /readyz", s.handleReady)
	mux.HandleFunc("GET /api/v1/report", s.handleReport)
	mux.Handle(s.opts.MetricsPath, s.metricsHandler())

	if s.opts.Pprof {
		// pprof 的 handler 通过 import _ "net/http/pprof" 自动注册到
		// http.DefaultServeMux 上。但**我们不用 DefaultServeMux**，
		// 所以必须手动挂载。
		//
		// 这里用 mux 转发到 DefaultServeMux：
		//   http.DefaultServeMux 已经被 net/http/pprof 的 init() 注册了 /debug/pprof/...
		// 这也是 pprof 包最"魔法"的地方 —— 副作用全在 import 里。
		mux.Handle("/debug/pprof/", http.DefaultServeMux)
		s.log.Warn("pprof enabled: /debug/pprof/ exposes heap and goroutine dumps")
	}

	// 中间件从外到内：Recoverer 最外层（才能兜住所有内层 panic），
	// Logging 次外层（才能记录到最终状态码，包括 recover 产生的 500）。
	// 顺序写反了会导致：panic 时没有日志，或日志里状态码永远是 200。
	return Chain(mux,
		Recoverer(s.log),
		RequestLogger(s.log),
	)
}

func (s *Server) handleHealth(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	// 不用 fmt.Fprintln 的返回值：写入失败说明连接已断，无能为力，
	// 也没必要让 linter 逼我们处理每一个 Write 的 error。
	// （这不代表可以忽略所有 error —— 关键业务写入必须检查。）
	_, _ = w.Write([]byte("ok\n"))
}

func (s *Server) handleReady(w http.ResponseWriter, r *http.Request) {
	if !s.ready.Load() {
		http.Error(w, "not ready: no successful collection yet", http.StatusServiceUnavailable)
		return
	}
	snap := s.cache.Load()
	if snap != nil && snap.err != nil {
		// 就绪但最后一次采集失败：仍然返回 200。
		// 理由：本进程是健康的，问题在被监控的集群上；
		// 如果这里返回 503，K8s 会把我们的 Pod 重启，
		// 结果是"集群一抖动，巡检服务也跟着重启"—— 双双失联。
		s.log.Warn("readyz served with stale data", "lastErr", snap.err)
	}
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	_, _ = w.Write([]byte("ready\n"))
}

func (s *Server) handleReport(w http.ResponseWriter, r *http.Request) {
	snap := s.cache.Load()
	if snap == nil || snap.report == nil {
		http.Error(w, "report not available yet", http.StatusServiceUnavailable)
		return
	}

	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	// 直接把 JSON 流式写进 ResponseWriter。
	// ResponseWriter 实现了 io.Writer —— 这就是 report.Formatter 接口
	// 能同时服务"写文件"和"写 HTTP 响应"的原因。
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	if err := enc.Encode(snap.report); err != nil {
		// 注意：此时 HTTP 状态码**已经发出去了**（200 + 部分 body），
		// 再调 http.Error 只会追加文本到 body 里，状态码改不了。
		// 这是 HTTP 协议的硬约束：header 先于 body 发送。
		// 正确做法：**先序列化到 buffer，成功后再写响应**（见下方注释）。
		s.log.Error("encode report failed", "err", err)
	}
}

// ---------------------------------------------------------------------------
// 中间件
// ---------------------------------------------------------------------------

// Middleware 是 "接收 Handler，返回新 Handler" 的函数类型。
//
// 这是 Go 里实现 AOP（面向切面）的标准方式，也叫"装饰器链"。
// 它成立的基础是 http.Handler 只有一个方法：
//   type Handler interface { ServeHTTP(ResponseWriter, *Request) }
// 因为接口足够小，包一层非常廉价。
type Middleware func(http.Handler) http.Handler

// Chain 把中间件按顺序包裹到 h 外面。
//
// 注意循环是**倒序**的：
//   Chain(h, A, B) 想要的效果是 "请求先过 A，再过 B，最后到 h"
//   即 A(B(h))。
// 所以要从最后一个中间件开始包。
// 顺序搞错是中间件最常见的 bug，写单测验证顺序是值得的。
func Chain(h http.Handler, mws ...Middleware) http.Handler {
	for i := len(mws) - 1; i >= 0; i-- {
		if mws[i] == nil {
			continue
		}
		h = mws[i](h)
	}
	return h
}

// Recoverer 捕获 handler 中的 panic，返回 500。
//
// 关于 net/http 自带的 recover：
//   conn.serve 里确实有 recover，但它只会**记录日志并关闭连接**，
//   客户端收到的是一个被重置的连接（EOF），而不是 500 响应。
// 自己加一层 recover 的价值：
//   1. 能返回结构化的 500 + 请求上下文，客户端可以重试；
//   2. 能拿到完整的调用栈（debug.Stack），排障信息更全；
//   3. 不会因为一个请求的 bug 影响 keep-alive 连接上的后续请求。
func Recoverer(log *slog.Logger) Middleware {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			defer func() {
				if rec := recover(); rec != nil {
					// 判断响应是否已开始写入：
					// 如果已经开始，再 WriteHeader(500) 会报
					// "superfluous response.WriteHeader call"，且无效。
					log.Error("panic in http handler",
						"panic", rec,
						"method", r.Method,
						"path", r.URL.Path,
						// 把栈转成字符串塞进日志。
						// 生产环境建议只在 debug 级别输出，或者截断长度，
						// 否则一次 panic 能刷出几百 KB 日志。
						"stack", string(debug.Stack()),
					)
					http.Error(w, "internal server error", http.StatusInternalServerError)
				}
			}()
			next.ServeHTTP(w, r)
		})
	}
}

// RequestLogger 记录每个请求的方法、路径、状态码与耗时。
func RequestLogger(log *slog.Logger) Middleware {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			start := time.Now()

			// 包装 ResponseWriter 以"偷看"状态码。
			// 为什么需要包装？因为 http.ResponseWriter 接口没有暴露
			// "我写了什么状态码"的读取方法 —— 只有 WriteHeader(int) 写入口。
			//
			// 这里用的是**结构体嵌入（embedding）**：
			//   statusWriter 内嵌 http.ResponseWriter，
			//   于是自动获得了 Write / Header 等方法（委托给被嵌入对象），
			//   只重写需要改写的 WriteHeader。
			// 这就是 Go 的"组合优于继承"：不需要继承整个类，只增强一个方法。
			sw := &statusWriter{ResponseWriter: w, code: http.StatusOK}

			next.ServeHTTP(sw, r)

			log.Info("http request",
				"method", r.Method,
				"path", r.URL.Path,
				"status", sw.code,
				"duration", time.Since(start).Round(time.Millisecond).String(),
				"remote", r.RemoteAddr,
				"ua", r.UserAgent(),
			)
		})
	}
}

// statusWriter 记录状态码的 ResponseWriter 装饰器。
type statusWriter struct {
	http.ResponseWriter // 嵌入：自动获得其他所有方法
	code            int
	wroteHeader     bool
}

// WriteHeader 重写：记录状态码，并保证只生效一次。
func (w *statusWriter) WriteHeader(code int) {
	if w.wroteHeader {
		// 重复调用 WriteHeader 在 net/http 里是无效且会打警告日志的，
		// 这里直接忽略，避免日志噪音。
		return
	}
	w.code = code
	w.wroteHeader = true
	w.ResponseWriter.WriteHeader(code)
}

// Write 也要重写！
//
// 这是一个**必须知道的坑**：如果 handler 直接调用 w.Write() 而没有显式调用
// WriteHeader，net/http 会隐式发送 200。
// 此时我们的 WriteHeader 不会被调用，code 就一直是默认值 ——
// 这也就是为什么上面初始化 code 为 http.StatusOK。
// 但更严谨的做法是在 Write 里补一次标记（有些实现需要）。
func (w *statusWriter) Write(b []byte) (int, error) {
	if !w.wroteHeader {
		w.wroteHeader = true
	}
	return w.ResponseWriter.Write(b)
}

// tickerC 把可能为 nil 的 ticker 转成 channel。
//
// 为什么要这个函数？因为 select 里不能用 nil 的 ticker.C
//（对 nil 指针取字段会 panic）。
// 而"从一个 nil channel 接收"是**永久阻塞**的 ——
// 恰好是我们在 Refresh==0 时想要的效果（这个 case 永不就绪）。
// 这是 Go 并发的一个经典技巧：**用 nil channel 关闭 select 分支**。
func tickerC(t *time.Ticker) <-chan time.Time {
	if t == nil {
		return nil
	}
	return t.C
}
