package checker

import (
	"context"
	"testing"
	"time"

	"github.com/ops/kubeeye/internal/model"
)

// fixture 构造一份"什么毛病都有"的事实，供多条用例复用。
//
// 为什么用函数而不是包级变量？
//   包级变量会被任何测试修改，导致用例之间互相影响；
//   函数每次返回新对象，用例之间完全隔离。
func fixture() *model.Fact {
	return &model.Fact{
		Cluster:     "test",
		CollectedAt: time.Now(),
		Nodes: []model.NodeFact{
			{
				Name: "ok-node", Ready: "True", KubeletVersion: "v1.29.4",
				Conditions: []model.Condition{{Type: "Ready", Status: "True"}},
			},
			{
				Name: "bad-node", Ready: "False", KubeletVersion: "v1.28.0",
				Conditions: []model.Condition{
					{Type: "Ready", Status: "False", Reason: "KubeletNotReady"},
					{Type: "DiskPressure", Status: "True"},
				},
			},
		},
		Pods: []model.PodFact{
			{Namespace: "default", Name: "healthy", Phase: "Running",
				ReadyContainers: 1, TotalContainers: 1,
				CPURequestMilli: 100, MemRequestBytes: 128 << 20, CreatedAt: time.Now()},
			{Namespace: "default", Name: "crashing", Phase: "Running",
				ReadyContainers: 0, TotalContainers: 1, Restarts: 50,
				CPURequestMilli: 100, MemRequestBytes: 128 << 20, CreatedAt: time.Now()},
			{Namespace: "default", Name: "stuck", Phase: "Pending",
				ReadyContainers: 0, TotalContainers: 1,
				CreatedAt: time.Now().Add(-2 * time.Hour)},
			{Namespace: "default", Name: "no-requests", Phase: "Running",
				ReadyContainers: 1, TotalContainers: 1, CreatedAt: time.Now()},
		},
	}
}

// TestRun_DetectsExpectedRules 验证"该报的都报了"。
//
// 这是规则引擎最核心的测试：**用已知输入验证输出集合**。
// 注意断言方式：检查规则 ID 集合，而不是逐条比对消息文本 ——
// 消息文案会频繁调整，用文本做断言会让测试变成维护负担。
func TestRun_DetectsExpectedRules(t *testing.T) {
	out := New(Options{
		Workers:        4,
		PodPendingFor:  5 * time.Minute,
		PodRestartHigh: 10,
	}).Run(context.Background(), fixture())

	if len(out.Errors) != 0 {
		t.Fatalf("unexpected errors: %v", out.Errors)
	}

	got := make(map[string]int, 8)
	for _, f := range out.Findings {
		got[f.Rule]++
	}

	want := []string{
		"node-not-ready",
		"node-disk-pressure",
		"node-version-skew",
		"pod-crashloop",
		"pod-pending-too-long",
		"pod-without-requests",
	}
	for _, r := range want {
		if got[r] == 0 {
			t.Errorf("rule %s should produce findings, got none", r)
		}
	}

	// 不该误报的：健康 Pod 不应出现在任何结论里
	for _, f := range out.Findings {
		if f.Name == "healthy" {
			t.Errorf("healthy pod should not be reported: %+v", f)
		}
	}
}

// TestRun_Disable 验证禁用规则生效。
func TestRun_Disable(t *testing.T) {
	out := New(Options{
		Workers: 2,
		Disable: map[string]bool{"pod-crashloop": true, "pod-without-requests": true},
	}).Run(context.Background(), fixture())

	for _, f := range out.Findings {
		if f.Rule == "pod-crashloop" || f.Rule == "pod-without-requests" {
			t.Errorf("disabled rule %s still produced findings", f.Rule)
		}
	}
	if len(out.Skipped) != 2 {
		t.Errorf("skipped = %v, want 2 entries", out.Skipped)
	}
}

// TestRun_OrderingIsDeterministic 验证输出顺序稳定。
//
// 为什么值得测？因为报告要拿去做 diff（今天 vs 昨天）。
// 顺序不稳定会让 diff 全是噪音，报告就失去了"看变化"的价值。
func TestRun_OrderingIsDeterministic(t *testing.T) {
	opts := Options{Workers: 8, PodRestartHigh: 10, PodPendingFor: time.Minute}

	first := New(opts).Run(context.Background(), fixture())
	second := New(opts).Run(context.Background(), fixture())

	if len(first.Findings) != len(second.Findings) {
		t.Fatalf("count differs: %d vs %d", len(first.Findings), len(second.Findings))
	}
	for i := range first.Findings {
		if first.Findings[i].Key != second.Findings[i].Key {
			t.Fatalf("order differs at %d: %s vs %s",
				i, first.Findings[i].Key, second.Findings[i].Key)
		}
	}
}

// TestRun_NilFact 验证边界输入不会 panic。
//
// 边界测试的价值：nil 是最容易被忽略、也最容易在生产触发的输入。
// 用 `go test -run TestRun_NilFact` 可以单独验证这一条。
func TestRun_NilFact(t *testing.T) {
	out := New(Options{Workers: 1}).Run(context.Background(), nil)
	if out == nil {
		t.Fatal("expect non-nil output")
	}
	if len(out.Errors) == 0 {
		t.Fatal("expect error for nil fact")
	}
}

// BenchmarkRun 是性能基准。
//
// 用途：量化"规则引擎在多少次事实下会变慢"，
// 优化前后有可对比的数字，而不是凭感觉。
// 运行：go test -bench=. -benchmem ./internal/checker/
func BenchmarkRun(b *testing.B) {
	f := fixture()
	c := New(Options{Workers: 8, PodRestartHigh: 10, PodPendingFor: time.Minute})

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_ = c.Run(context.Background(), f)
	}
}
