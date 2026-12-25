// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package scheduler

import (
	"strconv"
	"testing"
	"unsafe"

	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/api"
	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/internal/testsupport/racetest"
)

// TestSelectionWrapperSize 分别钉住公开契约和内含租约的私有包装尺寸。
func TestSelectionWrapperSize(t *testing.T) {
	if unsafe.Sizeof(uintptr(0)) != 8 {
		t.Skip("64 位布局门禁")
	}
	require.Equal(t, uintptr(264), unsafe.Sizeof(Selection{}), "契约结构尺寸（见 internal/api 的尺寸门禁）")
	require.Equal(t, uintptr(352), unsafe.Sizeof(selection{}),
		"包装尺寸漂移：264(契约) + 32(租约) + 32(冻结的载荷摘要) + 8(静态代际) + 16(session/pool) = 352")
}

// TestSelectAllocationBudget 钉住稳态 Select + 两个纯投影 + Release 的分配预算。
//
// 读数走 testing.Benchmark（与 -benchmem 同源同算法），因此这里钉的数就是
// `go test -bench Select5000Accounts -benchmem` 打印的那两列。
func TestSelectAllocationBudget(t *testing.T) {
	s := schedulerWithAccounts(t, 5000, nil)
	var usageModel, responseModel string
	cost := measureBenchCost(func(b *testing.B) {
		b.ReportAllocs()
		for range b.N {
			sel, err := s.Select(10, domain.FormatOpenAIChat, mappingRequestModel)
			if err != nil {
				b.Fatal(err)
			}
			usageModel = sel.LogMappedModel(mappingRequestModel)
			responseModel = sel.ClientResponseModel(mappingRequestModel)
			sel.Handle.Release()
		}
	})
	require.Equal(t, int64(2), cost.allocsPerOp,
		"租约必须内联在私有包装中，不能单独分配")
	// 精确字节数在 -race 下不是判据：race 插桩会给部分分配加影子元数据（本用例本机
	// 恰好没漂，但同类断言没有契约保证，见 internal/testsupport/racetest 的纪律）。
	// 分配**次数**与插桩无关，两种模式都断言。
	if racetest.Enabled {
		t.Logf("race 模式：跳过精确 B/op 判据（实测 %d B/op），尺寸档仍由 TestSelectionWrapperSize 的 Sizeof 门禁兜住", cost.bytesPerOp)
	} else {
		require.Equal(t, int64(368), cost.bytesPerOp,
			"内联租约减少一次分配，保持每次选号的总字节数")
	}
	require.Empty(t, usageModel)
	require.Empty(t, responseModel)
}

func TestMultiEgressChoiceAlloc(t *testing.T) {
	multi := proxySched(t, newFakeEgressPool(), threeEgresses(acc(1, egressTestTpl(), 1)))
	single := proxySched(t, newFakeEgressPool(), proxyAcc(t, 1, egressTestTpl(), egressTestProxy()))
	account := multi.View().static.byID[1]
	set := account.static.Load().egressSet
	pick := func() {
		if set.pick(account.runtime, EgressHint{}, nil) == nil || set.pick(account.runtime, EgressHint{Hash: 2, Set: true}, nil).id != 9 {
			t.Fatal("missing egress")
		}
	}
	require.Zero(t, testing.AllocsPerRun(1000, pick))
	allocs := func(s *Scheduler) float64 {
		return testing.AllocsPerRun(1000, func() {
			sel, err := s.Select(10, domain.FormatOpenAIChat, "gpt-4o")
			if err != nil || sel.Egress == nil || sel.ProxyID == nil {
				t.Fatal("selection not finalized", err)
			}
			sel.Handle.Release()
		})
	}
	one, many := allocs(single), allocs(multi)
	require.Equal(t, 2.0, one)
	require.Equal(t, one, many)
}

func BenchmarkMultiEgress(b *testing.B) {
	for _, n := range []int{0, 1, 3, 16} {
		name := strconv.Itoa(n)
		if n == 0 {
			name = "direct"
		}
		b.Run(name, func(b *testing.B) {
			a := acc(1, egressTestTpl(), 1)
			for i := range n {
				px := egressTestProxy()
				px.ID += int64(i)
				px.Port += i
				if i == 0 {
					a.Proxy, a.ProxyID = px, &px.ID
				} else {
					a.AdditionalProxyIDs = append(a.AdditionalProxyIDs, px.ID)
					a.AdditionalProxies = append(a.AdditionalProxies, px)
				}
			}
			cfg := testCfg()
			cfg.Egress = newFakeEgressPool()
			s := New(cfg, newMemLoader(map[int64][]*domain.Account{10: {a}}), newTestRuleEngine(b), nil, nil, nil, nil)
			require.NoError(b, s.InvalidateAllSync())
			wireSources(s, nil, nil)
			s.compileOnce()
			b.ReportAllocs()
			b.ResetTimer()
			for range b.N {
				sel, err := s.Select(10, domain.FormatOpenAIChat, "gpt-4o")
				if err != nil {
					b.Fatal(err)
				}
				sel.Handle.Release()
			}
		})
	}
}

// TestTypedNilAttemptPlan 是 T1 的计划面：数据面把 typed-nil 的具体计划装进
// api.AttemptPlan 时，接口本身**非 nil**（所以 nil 判空救不了），两个方法必须
// 各自保守返回/no-op——否则一次「没有计划」的收尾就是 panic。
func TestTypedNilAttemptPlan(t *testing.T) {
	var plan api.AttemptPlan = (*AttemptPlan)(nil)
	// 用原生 `== nil` 而不是 require.NotNil：testify 会把 typed-nil 判成 nil，
	// 而这里要钉的恰是「接口本身非 nil，所以 nil 判空救不了」。
	if plan == nil {
		t.Fatal("typed-nil 装进接口后接口必须非 nil：这正是 typed-nil 陷阱的入口")
	}
	require.True(t, plan.ContinuationIncompatible(), "无计划 ⇒ fail-closed（必须解析续接）")
	require.NotPanics(t, func() { plan.AbandonLastAttempt() }, "无计划 ⇒ 退款是 no-op，不得 panic")

	// 同一合同的另一种装配：单态断言（编译期证明实现存在，运行期行为由上面钉住）。
	var _ api.AttemptPlan = (*AttemptPlan)(nil)
}
