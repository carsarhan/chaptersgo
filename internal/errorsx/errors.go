// Package errorsx 是项目自己的错误体系。
//
// 为什么不用标准库的 errors.New / fmt.Errorf？
// 因为运维工具的错误必须回答三个问题：
//   1. **哪一步出错**（Op，操作链，如 config.load → yaml.decode）
//   2. **属于哪类错**（Code，用于上层决定"重试 / 告警 / 直接退出"）
//   3. **原始错误是什么**（Err，保留 client-go 等第三方库的原始 error 用于排障）
//
// 只靠 fmt.Errorf("fail: %w", err) 只能回答问题 3。
// 这也是为什么 client-go 里到处是 apierrors.IsNotFound(err) 这样的判定
// —— 它们本质上就是在做"错误分类"。
package errorsx

import (
	"context"
	"errors"
	"fmt"
	"strings"
)

// Code 是稳定的错误分类标识。
// 用 string 而不是 int，是为了日志里一眼能看懂（"timeout" 比 4 友好）。
type Code string

const (
	CodeUnknown  Code = "unknown"
	CodeConfig   Code = "config"   // 配置错误：改配置才能恢复
	CodeUsage    Code = "usage"    // 用法错误：改命令才能恢复
	CodeSource   Code = "source"   // 数据源错误：连不上集群
	CodeCollect  Code = "collect"  // 采集失败：单个采集器挂了
	CodeTimeout  Code = "timeout"  // 超时：可重试
	CodeInternal Code = "internal" // 代码 bug：需要修代码
)

// Error 是项目统一的错误载体。
//
// 三个字段的设计取舍：
//   - Code 用于程序判断（switch / errors.Is），绝不能用于展示；
//   - Op 用 "outer.inner" 的形式手工串联，比自动抓栈便宜得多，
//     且跨 goroutine 时依然有效（errgroup 只会把 error 传回来，不会带回栈）；
//   - Err 保留原始错误，必须实现 Unwrap() 才能被 errors.Is/As 穿透。
type Error struct {
	Code Code
	Op   string
	Err  error
	kv   map[string]any
}

func (e *Error) Error() string {
	var b strings.Builder
	if e.Code != "" {
		b.WriteString(string(e.Code))
	}
	if e.Op != "" {
		b.WriteString(": " + e.Op)
	}
	if e.Err != nil {
		b.WriteString(": " + e.Err.Error())
	}
	return b.String()
}

// Unwrap 让 errors.Is / errors.As 能穿透到根因。
//
// 不实现它的后果：errors.Is(err, context.DeadlineExceeded) 永远返回 false，
// 你写的"超时就重试"逻辑会静默失效 —— 这是 Go 错误处理的头号隐性 bug。
func (e *Error) Unwrap() error { return e.Err }

// Fields 返回结构化字段，供日志使用。
// 返回内部 map 的副本，避免调用方修改导致数据竞争
// （错误对象经常跨 goroutine 传递，比如 errgroup 收集后统一打日志）。
func (e *Error) Fields() map[string]any {
	if e.kv == nil {
		return nil
	}
	out := make(map[string]any, len(e.kv))
	for k, v := range e.kv {
		out[k] = v
	}
	return out
}

// With 追加结构化字段，返回新对象（不改原对象，避免共享错误被并发改写）。
//
// ⚠️ 这里藏着 Go 最经典的陷阱之一：**typed nil**
//   var e *Error = nil
//   var err error = e          // err != nil ！因为接口里有类型信息
//   所以 `if err != nil` 会误判。
// 本项目通过"With 返回 *Error、调用方立即使用"规避；
// 但你在读 K8s 源码时一定会遇到 (*StatusError)(nil) 这类写法，务必警觉。
func (e *Error) With(k string, v any) *Error {
	if e == nil {
		return nil
	}
	c := *e
	if c.kv == nil {
		c.kv = make(map[string]any, 1)
	} else {
		c.kv = e.Fields() // 拷贝，保证不可变
	}
	c.kv[k] = v
	return &c
}

// New 创建一个带分类的错误。msg 用 fmt.Sprintf 语义。
func New(code Code, op, format string, args ...any) *Error {
	return &Error{Code: code, Op: op, Err: fmt.Errorf(format, args...)}
}

// Wrap 包装第三方错误。err 为 nil 时返回 nil（非常重要，
// 否则 `return Wrap(...)` 会凭空造出一个非 nil 错误）。
func Wrap(code Code, op string, err error) *Error {
	if err == nil {
		return nil
	}
	// 已经是带分类的错误就不再重复包装，只追加 Op，
	// 避免变成 "collect: collect: collect: ..." 的俄罗斯套娃。
	var e *Error
	if errors.As(err, &e) {
		c := *e
		if c.Op != "" {
			c.Op = op + "." + c.Op
		} else {
			c.Op = op
		}
		return &c
	}
	return &Error{Code: code, Op: op, Err: err}
}

// CodeOf 取出错误分类，取不到返回 CodeUnknown。
//
// 关键：用 errors.As 而不是类型断言 err.(*Error)。
// 因为错误可能已被多层 fmt.Errorf("%w") 包装，
// errors.As 会沿 Unwrap 链一路向下找，类型断言只认最外层。
func CodeOf(err error) Code {
	var e *Error
	if errors.As(err, &e) {
		return e.Code
	}
	// 对没有包装过的标准错误做兜底分类，
	// 这样上层 switch CodeOf(err) 对任何错误都能给出合理分支。
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		return CodeTimeout
	case errors.Is(err, context.Canceled):
		return CodeInternal
	}
	return CodeUnknown
}

// IsCode 是 CodeOf 的语法糖，让上层判断读起来像自然语言。
func IsCode(err error, c Code) bool { return CodeOf(err) == c }
