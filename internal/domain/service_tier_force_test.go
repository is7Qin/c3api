// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package domain

import (
	"testing"

	"github.com/stretchr/testify/require"
)

// serviceTierForceResolveSink 承接零分配用例的返回结果（防止编译器把调用优化掉）。
var serviceTierForceResolveSink string

// TestServiceTierForceCompile 钉住配置 → matcher 的编译：nil/空 → nil；
// 三档对象逐模型映射；DB 手改出跨档重复时按固定顺序确定性首中。
func TestServiceTierForceCompile(t *testing.T) {
	t.Run("nil is zero", func(t *testing.T) {
		var f ServiceTierForce
		require.True(t, f.IsZero())
		require.Nil(t, f.Compile())
	})

	t.Run("empty map is zero", func(t *testing.T) {
		f := ServiceTierForce{}
		require.True(t, f.IsZero())
		require.Nil(t, f.Compile())
	})

	t.Run("all-empty list tiers are zero", func(t *testing.T) {
		// 空列表档位 = 缺省（service 层归一为 nil；DB 直改/契约外调用面防御）：
		// 全空仍视为无配置，Compile 不得产出 matcher。
		for name, f := range map[string]ServiceTierForce{
			"single empty list":     {"priority": {}},
			"empty and nil list":    {"priority": {}, "ultrafast": nil},
			"all three empty lists": {"priority": {}, "ultrafast": {}, "flex": {}},
		} {
			require.True(t, f.IsZero(), name)
			require.Nil(t, f.Compile(), name)
		}
		// 任一档非空 ⇒ 非零（仍编译出 matcher）。
		mixed := ServiceTierForce{"priority": {}, "flex": {"gpt-6-luna"}}
		require.False(t, mixed.IsZero())
		require.NotNil(t, mixed.Compile())
	})

	t.Run("three tiers", func(t *testing.T) {
		f := ServiceTierForce{
			"priority":  {"gpt-6-astra", "gpt-6.1-sol"},
			"ultrafast": {"gpt-6.2-sol"},
			"flex":      {"gpt-6-luna"},
		}
		m := f.Compile()
		require.NotNil(t, m)
		for model, want := range map[string]string{
			"gpt-6-astra": "priority", "gpt-6.1-sol": "priority",
			"gpt-6.2-sol": "ultrafast", "gpt-6-luna": "flex",
		} {
			tier, ok := m.Resolve(model)
			require.True(t, ok, model)
			require.Equal(t, want, tier, model)
		}
		_, ok := m.Resolve("gpt-6.1-luna")
		require.False(t, ok, "未配置模型不得命中")
	})

	t.Run("cross-tier duplicate is deterministic", func(t *testing.T) {
		// 只可能来自 DB 直改（service 层跨档重复 400）：固定顺序
		// priority → ultrafast → flex 首中。
		f := ServiceTierForce{
			"priority":  {"shared-model"},
			"ultrafast": {"shared-model"},
			"flex":      {"shared-model"},
		}
		m := f.Compile()
		tier, ok := m.Resolve("shared-model")
		require.True(t, ok)
		require.Equal(t, "priority", tier)
	})
}

// TestServiceTierForceMatcherResolve 钉住 Resolve 的精确匹配语义：区分大小写、
// 未命中 false、nil receiver false。
func TestServiceTierForceMatcherResolve(t *testing.T) {
	m := ServiceTierForce{
		"ultrafast": {"gpt-6.2-sol", "With.Casing/Slash"},
	}.Compile()
	require.NotNil(t, m)

	tier, ok := m.Resolve("gpt-6.2-sol")
	require.True(t, ok)
	require.Equal(t, "ultrafast", tier)

	tier, ok = m.Resolve("With.Casing/Slash")
	require.True(t, ok, "点号/斜杠模型名按字节精确匹配")
	require.Equal(t, "ultrafast", tier)

	_, ok = m.Resolve("with.casing/slash")
	require.False(t, ok, "模型名区分大小写")

	_, ok = m.Resolve("gpt-6.2")
	require.False(t, ok, "不做前缀/通配匹配")

	var nilMatcher *ServiceTierForceMatcher
	tier, ok = nilMatcher.Resolve("gpt-6.2-sol")
	require.False(t, ok, "nil matcher 恒不命中")
	require.Equal(t, "", tier)
}

// TestServiceTierForceMatcherResolveZeroAlloc 钉住热路径零分配：命中与未命中都
// 不得新增分配（结果写包级 sink，避免被优化掉）。
func TestServiceTierForceMatcherResolveZeroAlloc(t *testing.T) {
	m := ServiceTierForce{
		"priority":  {"gpt-6-astra"},
		"ultrafast": {"gpt-6.2-sol"},
	}.Compile()
	require.NotNil(t, m)

	var result string
	allocs := testing.AllocsPerRun(100, func() {
		tier, ok := m.Resolve("gpt-6.2-sol")
		if !ok {
			tier = ""
		}
		result = tier
	})
	require.Zero(t, allocs, "Resolve 命中路径必须零分配")
	serviceTierForceResolveSink = result

	allocs = testing.AllocsPerRun(100, func() {
		tier, ok := m.Resolve("missing-model")
		if !ok {
			tier = ""
		}
		result = tier
	})
	require.Zero(t, allocs, "Resolve 未命中路径必须零分配")
	serviceTierForceResolveSink = result
}

// TestServiceTierForceCompileOrder 钉住固定遍历顺序 = {priority, ultrafast, flex}
// （跨档重复的首中顺序，与允许档位枚举一致）。
func TestServiceTierForceCompileOrder(t *testing.T) {
	require.Equal(t, [3]string{"priority", "ultrafast", "flex"}, serviceTierForceOrder)
}
