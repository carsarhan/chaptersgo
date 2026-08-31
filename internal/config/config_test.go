package config

import (
	"os"
	"testing"
	"time"
)

// TestDefaults_Valid 验证内置默认值本身是合法的。
//
// 这个测试看起来很"废"，但它防的是一类真实事故：
// 有人往 Defaults() 里加了一个字段却忘了给默认值（零值非法），
// 于是所有没在配置文件里显式写该项的用户全部受影响。
func TestDefaults_Valid(t *testing.T) {
	// 注意：Validate 的接收者是 *Config（指针），
	// 所以必须先赋值给一个**可寻址**的变量再调用。
	// `Defaults().Validate()` 会编译失败：
	//   函数返回值是不可寻址的临时值，无法取地址。
	// 这是"值接收者 vs 指针接收者"最常遇到的编译错误之一。
	c := Defaults()
	if err := c.Validate(); err != nil {
		t.Fatalf("defaults should be valid, got %v", err)
	}
}

// TestValidate 用**表驱动测试**（table-driven test）覆盖校验规则。
//
// 表驱动是 Go 社区的标准写法（标准库里到处都是）：
//   - 每个用例是一个结构体，含"输入"和"期望"；
//   - 用 t.Run(name, ...) 生成子测试，失败时能精确定位到具体用例，
//     而且 `go test -run 'TestValidate/未知模式'` 可以只跑其中一个。
// 好处：加一个用例只要加一行，不必复制整个测试函数。
func TestValidate(t *testing.T) {
	tests := []struct {
		name    string
		mutate  func(c *Config)
		wantErr bool
	}{
		{
			name:    "未知模式",
			mutate:  func(c *Config) { c.Mode = "notexist" },
			wantErr: true,
		},
		{
			name:    "超时为零",
			mutate:  func(c *Config) { c.Collect.Timeout = 0 },
			wantErr: true,
		},
		{
			name:    "并发数为负",
			mutate:  func(c *Config) { c.Collect.Concurrency = -1 },
			wantErr: true,
		},
		{
			name:    "监听地址为空",
			mutate:  func(c *Config) { c.Server.Listen = "" },
			wantErr: true,
		},
		{
			name:    "k8s 模式合法",
			mutate:  func(c *Config) { c.Mode = "k8s" },
			wantErr: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := Defaults()
			tt.mutate(&c)
			err := c.Validate()
			if (err != nil) != tt.wantErr {
				t.Fatalf("wantErr=%v, got err=%v", tt.wantErr, err)
			}
		})
	}
}

// TestApplyEnv 验证环境变量覆盖（反射实现）。
func TestApplyEnv(t *testing.T) {
	c := Defaults()

	// 用 t.Setenv 而不是 os.Setenv：
	//   t.Setenv 会在测试结束时**自动恢复**原值，并禁止与 t.Parallel() 同时使用
	//   （环境变量是进程级全局状态，并行修改会互相污染）。
	//   手工 os.Setenv 的后果：测试之间互相污染，
	//   "单独跑通过、一起跑失败" —— 典型的 flaky test 来源。
	t.Setenv("KUBEEYE_MODE", "k8s")
	t.Setenv("KUBEEYE_COLLECT_TIMEOUT", "45s")
	t.Setenv("KUBEEYE_NAMESPACES", "default, kube-system")

	if err := applyEnv(&c); err != nil {
		t.Fatalf("applyEnv: %v", err)
	}

	if c.Mode != "k8s" {
		t.Errorf("mode = %q, want k8s", c.Mode)
	}
	if c.Collect.Timeout != 45*time.Second {
		t.Errorf("timeout = %v, want 45s", c.Collect.Timeout)
	}
	if len(c.Cluster.Namespaces) != 2 || c.Cluster.Namespaces[1] != "kube-system" {
		t.Errorf("namespaces = %v, want [default kube-system]", c.Cluster.Namespaces)
	}
}

// TestApplyEnv_BadDuration 验证非法值会被拒绝，而不是静默回退成 0。
func TestApplyEnv_BadDuration(t *testing.T) {
	c := Defaults()
	t.Setenv("KUBEEYE_COLLECT_TIMEOUT", "30") // 缺少单位

	if err := applyEnv(&c); err == nil {
		t.Fatal("expect error for duration without unit")
	}
}

// TestLoad_YAML 验证 YAML 解析与默认值合并。
func TestLoad_YAML(t *testing.T) {
	// t.TempDir() 创建的目录在测试结束后自动删除，
	// 不需要自己 defer os.RemoveAll —— 标准库替你兜底。
	dir := t.TempDir()
	path := dir + "/config.yaml"

	content := "mode: mock\ncollect:\n  concurrency: 9\n  timeout: 12s\n"
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}

	c, err := Load(path)
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if c.Collect.Concurrency != 9 {
		t.Errorf("concurrency = %d, want 9", c.Collect.Concurrency)
	}
	if c.Collect.Timeout != 12*time.Second {
		t.Errorf("timeout = %v, want 12s", c.Collect.Timeout)
	}
	// 未在文件中出现的字段应保持默认值 —— 验证"默认值 + 文件"的合并语义
	if c.Server.Listen != ":8080" {
		t.Errorf("listen = %q, want :8080 (default)", c.Server.Listen)
	}
}

// TestLoad_UnknownField 验证：配置文件里的未知字段会**报错**而不是被忽略。
//
// 这是本项目最值得写测试的一条行为。
// 把 kubeconfig 写成 kubeConfig 这类拼写错误，在传统工具里会被静默吞掉，
// 导致"我明明改了配置却没生效"的玄学问题。
func TestLoad_UnknownField(t *testing.T) {
	dir := t.TempDir()
	path := dir + "/config.yaml"

	if err := os.WriteFile(path, []byte("mode: mock\nkubeConfig: /tmp/x\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	if _, err := Load(path); err == nil {
		t.Fatal("expect error for unknown field, got nil")
	}
}
