// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package identitypool

// 池级预算（P5b v2 阻塞 A）：基准 + **按上限断言**。
//
// 为什么不能拿 `BenchmarkSelect5000Accounts` 当搬包判据：它的夹具是
// `credential.TypeAPIKey` 账号 ⇒ `ChannelOf != ChannelCodex` ⇒ 不建池、`claim`
// 一次不跑——对池的分配覆盖率是 **0**。那个基准只保留为 Select 侧 tripwire。
//
// 为什么断言上界而不是等值：分配数会随 runtime 版本漂；上界取 r9 的实测值
// （k=8 = 66 allocs·3744 B；k=1024 = 8194 allocs·457 KB）。两列与
// `-benchmem` 输出同源（testing.Benchmark 的 AllocsPerOp/BytesPerOp），不用
// MemStats 手工差分——后者会把基准框架自身的分配算进分子（实测 k=8 多 6 次）。
//
// **绝对耗时不在这一遍判**：它放在默认并行遍里必然踩机器/负载噪声（四次 CI 实测
// 见 `TestPoolBuildAllocCeilings` 的注释）。耗时判据搬到 `//go:build perf` 的
// `bench_perf_test.go`（`TestPoolBuildPerSessionCost`），由 `scripts/test.sh` 末尾
// 那条 `-p 1` 单跑驱动；本文件的断言只剩与负载无关的两列。
//
// 分工：`Benchmark*` 只报数（`-bench .` 的读数就是评审要贴的那两列），
// `TestPoolBuildAllocCeilings` 才拦人（在基准函数体内嵌套 testing.Benchmark 会
// 与 b.run1 的互斥量死锁，这也是这条分工的技术原因——perf 那边同理只能是 Test）。

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/sdkbridge"
	"github.com/is7qin/c3api/internal/testsupport/racetest"
)

// buildSpec 建池夹具（生产形态：账号 7 / installation "inst"）。
func buildSpec(k int) Spec {
	return Spec{AccountID: 7, K: k, InstallationID: "inst", Policy: testPolicy(), Retire: func(int64, string) {}}
}

// benchPoolBuild 是 `-bench` 侧的纯读数（不改写 b.N，只做 b.N 次建池）。
func benchPoolBuild(b *testing.B, k int) {
	b.Helper()
	spec := buildSpec(k)
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		_ = Resize(nil, spec, nil, context.Background(), nil, nil)
	}
}

// BenchmarkResizeBuildK8 账号默认并发数（K=8）的建池成本。
func BenchmarkResizeBuildK8(b *testing.B) { benchPoolBuild(b, 8) }

// BenchmarkResizeBuildK1024 上界容量（MaxSlots）的建池成本：一次 reload 在
// publisher.mu 内开 1024 条线程，也是"误用每请求建池"那条路的成本量级。
func BenchmarkResizeBuildK1024(b *testing.B) { benchPoolBuild(b, 1024) }

// TestPoolBuildAllocCeilings 是建池分配的**上限判据**：分配形态一旦被改坏（每会话多
// 一次分配、缓冲换档、锁内 UUID 放大），这里立刻红。
//
// 分配/字节两列与基线**逐一相等**（66/3744、8194/468320），但两者的松量不同：
// 分配次数是**零松量**（多 1 次即红），字节留了 `468*1024 = 479232` 相对基线
// 468320 的 ~2.3%（≈10.7 B/会话）松量——那一列只拦量级变化。两列都与机器负载无关，
// 所以留在默认遍。
//
// **r9 把每会话从 7 抬到 8 allocs（+48 B）**：`threadState.windowID` 在开线程时预计算
// （spec platform-session-sticky-slots r9 §2.2）——`st.WindowID()` 是拼接 + `FormatUint`，
// 放在每次请求上就是每请求 ≥1 alloc；一次性建池付 1 alloc/会话，换 `identity()` 的
// 0 alloc（`sdkbridge` 的 `TestThreadIdentityZeroAlloc`）。**这条是刻意的账**，
// 不是回归：K=1024 的池多 1024 次分配（48 KB），摊到每个请求上是零。
//
// **耗时为什么不在这里判**（2026-12-06 修正）：这里原先还有一列绝对耗时预算
// （k8 9000 ns、k1024 956000 ns）。默认遍是**并行**跑其余包的，绝对预算必然被机器/
// 负载噪声吃掉——同一份代码、四次 CI 实测（全部是假红，不是池的回归）：
//   - 011a07c0 test job：k8 58 allocs/3360 B/9514 ns 红，k1024 7170 allocs/419175 B/1405928 ns 红；
//   - c08c950f test job：k1024 1410915 ns 红（k8 子测试绿）；
//   - 818a6d4c attempt 1：k8 58 allocs/3360 B/17891 ns 红；attempt 2：k8 9125 ns 仍红。
//
// 同一提交在本地无并发下是 k8 4175/4006/6941 ns、k1024 522035/560227/719140 ns
// （k8 ≈0.50–0.87 µs/session、k1024 ≈0.51–0.70 µs/session，基线 0.42–0.46 µs/session）
// ⇒ 每会话成本本身没变，变的是机器。仓内纪律早就写明这一点
// （`internal/protoconv/toolschema_perf_gate_test.go:15-16` 原文：绝对耗时读数只在空闲
// 机器上有意义，与其余包并行跑会读到 2.7× 的噪声，同一二进制单跑是 0.9–1.0×，因此它
// 不应该进入默认测试那一遍）——identitypool 原先没照这条做，现在照做：耗时判据搬到
// `bench_perf_test.go` 的 `TestPoolBuildPerSessionCost`，由脚本以 `-p 1` 单跑。
//
// **`-race` 下不当判据**：race 插桩会给部分分配加影子元数据，B/op 与 **allocs/op 都会
// 漂**（2026-12-16 实测同一份代码：k8 66→90、k1024 8194→11266）⇒ 两列都只在非 race
// 模式断言；race 模式下只留功能断言（池建出来了、可认领）。
func TestPoolBuildAllocCeilings(t *testing.T) {
	cases := []struct {
		name     string
		k        int
		maxAlloc int64
		maxBytes int64
	}{
		{"k8", 8, 66, 3744},
		{"k1024", 1024, 8194, 468 * 1024},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			spec := buildSpec(tc.k)
			res := testing.Benchmark(func(rb *testing.B) {
				rb.ReportAllocs()
				for i := 0; i < rb.N; i++ {
					_ = Resize(nil, spec, nil, context.Background(), nil, nil)
				}
			})
			allocs, bytes := res.AllocsPerOp(), res.AllocedBytesPerOp()
			t.Logf("k=%d：%d allocs/op，%d B/op（race=%v）", tc.k, allocs, bytes, racetest.Enabled)

			// 功能断言：两种模式都必须成立（池真的建出来了、且能按 K 认领）。
			built := Resize(nil, spec, nil, context.Background(), nil, nil)
			require.Equal(t, tc.k, built.Len(), "建池必须给出 K 个槽位")
			require.NotNil(t, built.Claim(), "建出来的池必须可认领")

			if racetest.Enabled {
				// 精确分配判据只在非 race 模式成立。**分配次数也会漂**（2026-12-16 实测
				// 同一份代码：k8 从 66 抬到 90、k1024 从 8194 抬到 11266），所以 race 模式
				// 连"次数上界"都不判——旧注释里"次数与插桩无关"的假设在这条路径上不成立，
				// 数字照上面那行 Logf 读。
				return
			}
			require.LessOrEqual(t, allocs, tc.maxAlloc,
				"每会话 8 allocs（含 windowID 预计算）+ 池/槽位切片 2 是基线形态")
			require.LessOrEqual(t, bytes, tc.maxBytes, "每会话约 468 B")
		})
	}
}

// BenchmarkClaimRelease 请求热路径：认领 + 归还必须 0 alloc。
func BenchmarkClaimRelease(b *testing.B) {
	pool := newTestPool(8, testPolicy())
	b.ReportAllocs()
	var miss int
	for i := 0; i < b.N; i++ {
		s := pool.Claim()
		if s == nil {
			miss++
			continue
		}
		s.Release()
	}
	b.StopTimer()
	if miss != 0 {
		b.Fatalf("单 goroutine 独占 claim 失败 %d 次（池被别处占着？）", miss)
	}
	if allocs := testing.AllocsPerRun(1000, func() { pool.Claim().Release() }); allocs != 0 {
		b.Fatalf("claim+release 必须 0 alloc，实测 %v", allocs)
	}
}

// BenchmarkSyncUnchanged 无关重载的池路径：容量/安装/策略未变 ⇒ 原样复用，
// **0 alloc**。退化成 Resize 会变成每 reload 一次 2 alloc（池 + 槽位切片）并丢弃
// 在途 busy 与会话身份——这条断言就是那个回退的捕手。
func BenchmarkSyncUnchanged(b *testing.B) {
	spec := buildSpec(8)
	pool := Resize(nil, spec, nil, context.Background(), nil, nil)
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		if got := Sync(pool, spec, nil, context.Background(), nil, nil); got != pool {
			b.Fatalf("未变的池必须原样复用（拿到 %p，原 %p）", got, pool)
		}
	}
	b.StopTimer()
	if allocs := testing.AllocsPerRun(1000, func() { _ = Sync(pool, spec, nil, context.Background(), nil, nil) }); allocs != 0 {
		b.Fatalf("sync 未变必须 0 alloc（退化成 resize 会变 2），实测 %v", allocs)
	}
}

// BenchmarkResizeSameSpec 对照：同样的 K 但走 resize（重建池对象 + 槽位切片、
// 迁移会话指针）——与上面的 0 alloc 形成"复用的价值"读数。
func BenchmarkResizeSameSpec(b *testing.B) {
	spec := buildSpec(8)
	pool := Resize(nil, spec, nil, context.Background(), nil, nil)
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		_ = Resize(pool, spec, nil, context.Background(), nil, nil)
	}
	b.StopTimer()
	allocs := testing.AllocsPerRun(1000, func() { _ = Resize(pool, spec, nil, context.Background(), nil, nil) })
	b.ReportMetric(allocs, "pool-allocs/op")
	if allocs > 4 {
		b.Fatalf("同参 resize 只应分配池对象 + 槽位切片（≤4），实测 %v", allocs)
	}
}

// TestPoolBuildWithStoreAllocCeilings 带 store 的建池分配上界（spec
// platform-session-sticky-slots V7 的"报告数字"）。
//
// 读数（本机实测，memory store，非 race）：k8 = 78 allocs/4768 B，k1024 = 9224
// allocs/602723 B。相对无 store 基线（66 / 8194）的差是**每会话一条 store 结果**加上
// 两个批次切片（`fresh` + `sessionID` 切片），因此判据写成**上界**而不是等值：
//   - 绝对值上界拦住"每会话多一次分配"的形态（每槽位一次往返、逐槽位读回）；
//   - `allocs/9 ≤ k` 是更强的**每会话**判据（无 store 时是 8，带 store 是 9）：
//     K=1024 上多出来的任何 O(K) 额外分配都会把它顶破。
//
// 与上面那条一样，**耗时不在这一遍判**（并行测试的噪声会吃掉绝对预算）。
//
// **`-race` 下不算判据**（与 `TestPoolBuildAllocCeilings` 同一条纪律，2026-12-16 实测：
// k8 从 78 抬到 94、k1024 从 9224 抬到 11272）⇒ 精确分配/字节上界只在非 race 模式跑，
// race 模式保留功能断言（池建出来了、持久 session 非空、可认领）。
func TestPoolBuildWithStoreAllocCeilings(t *testing.T) {
	cases := []struct {
		name       string
		k          int
		maxAlloc   int64
		maxPerSlot int64
	}{
		{"k8", 8, 78, 9},
		{"k1024", 1024, 9224, 9},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			store := sdkbridge.NewMemorySlotSessionStore()
			spec := buildSpec(tc.k)
			ctx := context.Background()
			res := testing.Benchmark(func(rb *testing.B) {
				rb.ReportAllocs()
				for i := 0; i < rb.N; i++ {
					_ = Resize(nil, spec, nil, ctx, store, nil)
				}
			})
			allocs, bytes := res.AllocsPerOp(), res.AllocedBytesPerOp()
			t.Logf("k=%d 带 store：%d allocs/op，%d B/op（race=%v）", tc.k, allocs, bytes, racetest.Enabled)

			// 功能面（两种模式都断言）：带 store 的池真的按持久 session 建出来了，
			// 且能认领——race 模式据此仍覆盖"批量取用的接线没断"。
			built := Resize(nil, spec, nil, ctx, store, nil)
			require.Equal(t, tc.k, built.Len())
			require.NotNil(t, built.Claim())
			require.NotEmpty(t, sessionIDOf(built.Slot(0)), "带 store 的池必须有持久 session（降级会退化成随机）")

			if racetest.Enabled {
				// 分配次数在 -race 下同样会漂（见函数注释的实测数字）⇒ 数值判据整体跳过。
				return
			}
			require.LessOrEqual(t, allocs, tc.maxAlloc,
				"带 store 的建池分配上界（每会话 1 条 store 结果 + 两个批次切片）")
			require.LessOrEqual(t, allocs/tc.maxPerSlot, int64(tc.k),
				"每会话分配 ≤ %d（每槽位一次 store 往返会顶破）", tc.maxPerSlot)
			require.LessOrEqual(t, bytes, tc.maxAlloc*1024, "字节列只拦量级变化")
		})
	}
}
