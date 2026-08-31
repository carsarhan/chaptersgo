// 第 9 章配套实验：泛型 + 反射
//
// 运行：go run ./chapters/ch09-generics
//
// 这俩是 Go 里最容易"用错地方"的高级特性。本章的核心结论：
//   泛型 = 编译期多态（零运行时开销，用于与类型无关的通用算法）
//   接口 = 运行期多态（有动态派发开销，用于可替换的实现）
//   反射 = 元编程（性能差，只在低频通用场景用）
package main

import (
	"fmt"
	"reflect"
	"strings"
)

// ---------------------------------------------------------------------------
// 泛型部分
// ---------------------------------------------------------------------------

// Number 是一个自定义的**类型约束**（constraint）。
//
// 语法 `interface{ ~int | ~int64 | ~float64 }` 的含义：
//   interface{} —— 约束本质上就是一个接口类型（Go 1.18 扩展了接口的用途）
//   |           —— 类型联合，表示"满足其中任意一个即可"
//   ~int        —— 波浪号表示"底层类型是 int 的所有类型"
//                  没有 ~ 的话，type MyInt int 这种自定义类型就不满足约束，
//                  而实际业务里自定义数值类型很常见，所以**通常要加 ~**。
type Number interface {
	~int | ~int64 | ~float64
}

// Sum 对任意数值切片求和。
//
// 没有泛型时，你要么写 SumInt / SumInt64 / SumFloat64 三份，
// 要么用 []any（丢掉类型安全，还要运行时断言，且有装箱开销）。
// 泛型两者都解决了：一份代码 + 编译期类型检查 + 零运行时开销。
func Sum[T Number](xs []T) T {
	var total T // T 的零值：数值类型是 0
	for _, x := range xs {
		total += x
	}
	return total
}

// Map 把 []T 转成 []U。演示**多个类型参数**。
func Map[T any, U any](xs []T, fn func(T) U) []U {
	// 预分配精确容量：len(xs) 已知，避免 append 扩容拷贝。
	// 这是泛型函数里尤其重要的习惯 —— 因为它会被用在各种规模的数据上。
	out := make([]U, 0, len(xs))
	for _, x := range xs {
		out = append(out, fn(x))
	}
	return out
}

// Keys 返回 map 的所有 key。
//
// 约束用 comparable：它是标准库预声明的约束，
// 表示"可以用 == 比较的类型"（也就是能作为 map key 的类型）。
// 注意：slice / map / func 不满足 comparable，传进去会**编译报错** ——
// 这正是泛型的价值：把这类错误从运行时提前到编译期。
func Keys[K comparable, V any](m map[K]V) []K {
	out := make([]K, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	return out
}

// ---------------------------------------------------------------------------
// 反射部分
// ---------------------------------------------------------------------------

// 演示结构体：带 tag，模拟 model.NodeFact
type Node struct {
	Name     string            `json:"name" report:"NAME"`
	Ready    bool              `json:"ready" report:"READY"`
	CPUCores int64             `json:"cpuCores" report:"CPU(core)"`
	Labels   map[string]string `json:"labels"`
	internal string            // 未导出字段：反射能读到，但**不能 Set**
}

// Describe 用反射遍历结构体字段，打印名字、类型、tag 与值。
func Describe(v any) {
	t := reflect.TypeOf(v)
	val := reflect.ValueOf(v)

	// 任何通过接口传入的值，都要先解指针才能拿到结构体本身。
	// reflect.TypeOf(&Node{}) 拿到的是 *Node，Kind() 是 Ptr，
	// 对它调用 NumField() 会直接 panic。
	if t.Kind() == reflect.Ptr {
		t = t.Elem()
		val = val.Elem()
	}
	if t.Kind() != reflect.Struct {
		fmt.Printf("  不是结构体：%s\n", t.Kind())
		return
	}

	fmt.Printf("  类型 %s 有 %d 个字段：\n", t.Name(), t.NumField())
	for i := 0; i < t.NumField(); i++ {
		f := t.Field(i)
		fv := val.Field(i)

		// f.PkgPath != "" 表示未导出字段（unexported）。
		// 反射能读到它的存在，但 Interface() 会 panic，
		// CanSet() 恒为 false —— 这是 Go 封装性在反射层的体现。
		exported := "导出"
		if f.PkgPath != "" {
			exported = "未导出(CanSet=false)"
		}

		fmt.Printf("    %-10s %-18s tag[report]=%-12q %s 值=%v\n",
			f.Name, f.Type, f.Tag.Get("report"), exported, readable(fv))
	}
}

// readable 安全地取出值，避免对未导出字段调用 Interface() 导致 panic。
func readable(v reflect.Value) any {
	if !v.CanInterface() {
		return "<不可读>"
	}
	return v.Interface()
}

// SetField 演示用反射修改字段 —— 这是反射最需要小心的操作。
func SetField(target any, field string, value string) error {
	rv := reflect.ValueOf(target)
	if rv.Kind() != reflect.Ptr {
		// 这是反射第一大坑：**必须传指针**。
		// 传值进来的话，reflect.ValueOf(x) 得到的是副本，
		// 即使 CanSet()==true 也改不到原对象上（而且 CanSet 会是 false）。
		return fmt.Errorf("target must be a pointer, got %s", rv.Kind())
	}
	elem := rv.Elem()

	fv := elem.FieldByName(field)
	if !fv.IsValid() {
		return fmt.Errorf("no such field: %s", field)
	}
	// CanSet 检查：未导出字段、或来自不可寻址的值时都是 false。
	// 不检查直接 Set 会 panic。
	if !fv.CanSet() {
		return fmt.Errorf("field %s is not settable", field)
	}
	if fv.Kind() != reflect.String {
		return fmt.Errorf("field %s is %s, not string", field, fv.Kind())
	}
	fv.SetString(value)
	return nil
}

func main() {
	fmt.Println("== 泛型 ==")
	fmt.Printf("  Sum([]int{1,2,3})      = %v\n", Sum([]int{1, 2, 3}))
	fmt.Printf("  Sum([]float64{1.5,.5}) = %v\n", Sum([]float64{1.5, 0.5}))

	names := Map([]int{1, 2, 3}, func(i int) string {
		return fmt.Sprintf("pod-%03d", i)
	})
	fmt.Printf("  Map → %v\n", names)

	// Keys 的顺序不确定（map 遍历随机）。
	// 生产代码里如果需要稳定顺序，必须自己排序 ——
	// 项目里 server/prom.go 的 emit() 就是这么做的（label 顺序必须稳定）。
	ks := Keys(map[string]int{"b": 2, "a": 1})
	fmt.Printf("  Keys → %v（顺序不确定）\n", ks)

	fmt.Println("\n== 反射 ==")
	n := &Node{
		Name:     "node-00",
		Ready:    true,
		CPUCores: 4300,
		Labels:   map[string]string{"zone": "a"},
		internal: "secret",
	}
	Describe(n)

	fmt.Println("\n== 反射修改字段 ==")
	fmt.Println("  传值（应报错）：", SetField(*n, "Name", "x"))
	fmt.Println("  改未导出字段（应报错）：", SetField(n, "internal", "x"))
	fmt.Println("  类型不匹配（应报错）：", SetField(n, "CPUCores", "x"))
	if err := SetField(n, "Name", "node-99"); err == nil {
		fmt.Printf("  修改成功：Name = %s\n", n.Name)
	}

	fmt.Println("\n== 什么时候不该用反射 ==")
	fmt.Println("  " + strings.Join([]string{
		"1. 热路径（每个请求都跑）—— 反射比直接调用慢 1~2 个数量级",
		"2. 有泛型或接口能解决的场景 —— 优先用编译期方案",
		"3. 需要频繁 Set 的场合 —— 代码可读性会迅速恶化",
	}, "\n  "))
	fmt.Println("\n  本项目用反射的两处，都属于『低频 + 通用』：")
	fmt.Println("    internal/config   启动时读 env tag（几十个字段，只跑一次）")
	fmt.Println("    internal/report   渲染表格时读 report tag（每张表一次）")
}
