// 第 8 章配套实验：io.Reader/Writer 组合 + 流式 JSON
//
// 运行：go run ./chapters/ch08-iojson
//
// 这一章的思想是整个 Go 生态的基石：
//   "只要你的函数接受 io.Reader，它就能读文件、网络、字符串、压缩流、加密流……"
package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"strings"
)

func main() {
	readerComposition()
	writerComposition()
	streamingJSON()
	scannerLongLineTrap()
}

// ---------------------------------------------------------------------------
// 实验一：io.Reader 的组合（装饰器）
// ---------------------------------------------------------------------------
func readerComposition() {
	fmt.Println("== 实验一：Reader 组合 ==")

	src := strings.NewReader("hello world, this is a long enough string for demo")

	// LimitReader：只读前 11 个字节。
	// 典型用途：防止读取不受信任来源时被 OOM（比如读 HTTP body 时限制大小）。
	lr := io.LimitReader(src, 11)

	// TeeReader：读的同时把内容抄一份到另一个 Writer。
	// 典型用途：解析请求体时顺便把原始内容写进审计日志，
	//           而不需要先把 body 全部读进内存（那样会破坏流式处理）。
	var tee bytes.Buffer
	tr := io.TeeReader(lr, &tee)

	data, err := io.ReadAll(tr)
	if err != nil {
		panic(err)
	}
	fmt.Printf("  读到：%q\n", data)
	fmt.Printf("  Tee 抄送：%q\n", tee.String())

	// 为什么这些函数能任意嵌套？
	//   因为它们的签名是 `func(io.Reader) io.Reader` —— 输入输出同类型。
	//   满足这个性质的东西叫"自函子上的组合子"（不用记名词），
	//   实用价值是：**可以无限套娃**。
	//   LimitReader(TeeReader(NewReader(...))) 完全合法。
}

// ---------------------------------------------------------------------------
// 实验二：io.Writer 的组合
// ---------------------------------------------------------------------------
func writerComposition() {
	fmt.Println("\n== 实验二：Writer 组合 ==")

	var buf bytes.Buffer

	// MultiWriter：一次写，多处落盘。
	// 典型用途：日志同时输出到 stdout 和文件（KubeKey 就这么干）。
	mw := io.MultiWriter(&buf, os.Stdout)

	fmt.Fprintf(mw, "  这行同时进了 buffer 和终端\n")
	fmt.Printf("  buffer 里的内容：%q\n", strings.TrimSpace(buf.String()))

	// io.Copy 的正确用法与陷阱：
	//   io.Copy(dst, src) 内部用 32KB 缓冲区循环读写，是流式的。
	//   陷阱1：io.Copy 不检查写入字节数是否等于源大小（它只看 error）；
	//   陷阱2：如果 src 永不结束（比如网络连接不断），Copy 会一直阻塞
	//          —— 生产代码要配合 context 或 SetReadDeadline。
	n, _ := io.Copy(io.Discard, strings.NewReader(strings.Repeat("x", 100)))
	fmt.Printf("  io.Copy 复制了 %d 字节（io.Discard 相当于 /dev/null）\n", n)
}

// ---------------------------------------------------------------------------
// 实验三：流式解析大 JSON 数组（Decoder vs Unmarshal）
// ---------------------------------------------------------------------------
func streamingJSON() {
	fmt.Println("\n== 实验三：流式 JSON ==")

	// 模拟一个有 3 个元素的 JSON 数组流
	raw := `{"name":"node-00","ready":"True"}{"name":"node-01","ready":"False"}{"name":"node-02","ready":"True"}`
	r := strings.NewReader(raw)

	type Node struct {
		Name  string `json:"name"`
		Ready string `json:"ready"`
	}

	// Decoder 从一个 Reader **逐个**读取 JSON 值，内存占用是常数级。
	// 这正是解析"大文件 / 长连接 / HTTP 响应流"的正确方式。
	dec := json.NewDecoder(r)
	count := 0
	for {
		var n Node
		if err := dec.Decode(&n); err == io.EOF {
			break // EOF 是**正常结束**，不是错误
		} else if err != nil {
			fmt.Println("  解析失败：", err)
			break
		}
		count++
		fmt.Printf("  第 %d 个：%s ready=%s\n", count, n.Name, n.Ready)
	}

	// 对比 json.Unmarshal：
	//   它要求把**全部内容**先读进 []byte，再一次性解析。
	//   1 万个 Node 就是 1 万个结构体的内存峰值；
	//   而 Decoder 一次只处理一个 —— 差一个数量级。
	//
	// 反过来，Unmarshal 也有优势：能给出更好的错误定位（带偏移量）。
	// 经验：**小对象/配置 → Unmarshal；大对象/流 → Decoder**。

	// DisallowUnknownFields：严格模式，未知字段报错。
	// 我们项目里 YAML 用的 KnownFields(true) 是同一个思想（见 internal/config）。
	strict := json.NewDecoder(strings.NewReader(`{"name":"x","typo":1}`))
	strict.DisallowUnknownFields()
	var n2 Node
	if err := strict.Decode(&n2); err != nil {
		fmt.Printf("  严格模式拦住了字段拼写错误：%v\n", err)
	}
}

// ---------------------------------------------------------------------------
// 实验四：bufio.Scanner 的长行陷阱
// ---------------------------------------------------------------------------
func scannerLongLineTrap() {
	fmt.Println("\n== 实验四：bufio.Scanner 长行陷阱 ==")

	// bufio.Scanner 默认的单行上限是 64KB（bufio.MaxScanTokenSize）。
	// 超过就返回 bufio.ErrTooLong，**静默停止扫描**，不会 panic。
	//
	// 现实场景：K8s Pod 日志里一行超长 JSON（比如一次 dump 了整个结构体），
	// 你的日志采集器就会从这里开始静默丢数据 —— 极难排查。
	//
	// 正确做法：要么显式调大 Buffer，要么用 bufio.Reader.ReadString 自己处理。
	long := strings.Repeat("a", 100) // 100 字节，没超限
	sc := bufio.NewScanner(strings.NewReader(long))
	for sc.Scan() {
		fmt.Printf("  读到 %d 字节\n", len(sc.Bytes()))
	}
	if err := sc.Err(); err != nil {
		fmt.Println("  扫描错误：", err)
	}

	// 放大 Buffer 的写法（生产代码）：
	//   sc := bufio.NewScanner(r)
	//   sc.Buffer(make([]byte, 0, 64*1024), 10*1024*1024) // 最大 10MB
	// 注意：这样做意味着"允许 10MB 的单行"，内存上限要自己兜住。
}
