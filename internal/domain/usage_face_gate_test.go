// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package domain_test

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/internal/sdkbridge"
)

// 本文件是 spec-siwc-quota-error-semantics D5 的**双向一致性门禁**：两处码表
// （SDK 的配额族 vs 本仓探测判定的容量族）必须互相覆盖，只差一张显式例外清单。
//
// 为什么需要它：SDK 的 `UpstreamStatusForCode`（码 → HTTP 等价状态）是数据面的事实源，
// `domain.UpstreamDecl` 是**零依赖**的纯判定层（不能 import SDK）⇒ 两份表必然存在。
// 单靠「两边都写了 rate_limit」的代码评审挡不住任何一侧单独加码：数据面会把新码报成
// 「上游坏了」（5xx，客户端 502），探测面却给出「请求被拒」（availability=false，账号
// 被否证）——两个面各说一套，线上只表现为「同一个号一会儿红一会儿黄」。
//
// **为什么经 `internal/sdkbridge` 而不是直接 import codex-sdk**：SDK 只允许出现在
// sdkbridge（`internal/sdkbridge/boundary_gate_test.go` 的双向白名单）。门禁要遍历
// 全量码表 ⇒ 走 `sdkbridge.QuotaCodes()`（转发 SDK 的只读枚举）与
// `sdkbridge.UpstreamCodeStatus`，于是本文件的 import 边是
// `domain_test → {domain, sdkbridge}`，而 sdkbridge 反向 import domain（`codex.go`
// 等 49 个文件）。这**不是环**：`domain_test` 是外部测试包，是**独立于 `domain` 的
// 另一个包**，也没有任何包 import 它，因此 `domain_test → sdkbridge → domain` 这条链
// 不会绕回来闭合（真正的环只出现在「A 的测试包 import B，B 又 import A」）。白名单
// 因此一行都不用动——放行测试文件持有 SDK 才是要避免的事。
//
// 用**外部测试包**（`package domain_test`）而不是 `package domain`：门禁要同时 import
// 两个包，同包测试做不到（`internal/domain` 已有 3 个 domain_test 文件作先例）。
func TestUsageFaceCodeParity(t *testing.T) {
	// Gate A（SDK → domain）：SDK 认得的每个配额码，探测判定都必须归**容量族**
	// （DeclRateLimited）。**必须带 `Type:"invalid_request_error"`**：线上原文就是这个
	// 形状（spec F2），不带 Type 只能证明「码在容量族里」，钉不住 D6 的族序前移——
	// 把容量族挪回请求族之后，只有带 Type 的这一版会红。
	t.Run("GateA SDK 配额族 ⊆ domain 容量族", func(t *testing.T) {
		codes := sdkbridge.QuotaCodes()
		require.NotEmpty(t, codes, "枚举为空 ⇒ 本门禁空跑（SDK 掉的表不能静默通过）")
		for _, code := range codes {
			decl := domain.UpstreamDecl{
				Status: 200, Declared: true, Code: code, Type: "invalid_request_error",
			}
			require.Equalf(t, domain.DeclRateLimited, decl.Class(),
				"SDK 配额码 %q 在探测面必须归容量族（DeclRateLimited）；"+
					"否则数据面报 429、探测面报「请求被拒」，同一个账号两个结论", code)
			// 投影一致：容量族的 availability 是 unknown（「这次没测出来」），
			// 不得因为一个具体的配额码就否证账号。
			require.Equal(t, domain.ProbeErrorUpstreamRateLimit, decl.ProbeError(), "码 %q", code)
			require.Equal(t, domain.ProbeConditionStatusUnknown,
				domain.ProbeErrorAvailability(decl.ProbeError()), "码 %q 不得否证账号", code)
		}
	})

	// Gate B（domain → SDK）：本仓容量族里**除例外清单**之外的每个键，SDK 都必须给出
	// 429。漏一个 ⇒ 数据面对该码仍走「未知码 ⇒ 5xx + 状态 0 ⇒ 客户端 502」，与探测面
	// 的「限流」结论相反。
	t.Run("GateB domain 容量族 − 例外 ⊆ SDK 配额族", func(t *testing.T) {
		keys := domain.DeclCapacityCodes()
		require.NotEmpty(t, keys, "容量族为空 ⇒ 门禁空跑")
		for _, key := range keys {
			if why, ok := quotaFamilyExceptions[key]; ok {
				require.NotEmpty(t, why, "例外 %q 必须写理由", key)
				continue
			}
			status, hit := sdkbridge.UpstreamCodeStatus(key)
			require.Truef(t, hit,
				"容量族键 %q 不在 SDK 配额族里：数据面会把它当未知码（5xx + 客户端 502），"+
					"探测面却判限流；要么加进 SDK 的 upstreamQuotaStatusCodes，要么写进例外清单并给理由", key)
			require.Equal(t, 429, status, "容量族键 %q 的等价状态必须是 429", key)
		}
	})

	// 双向差集：两张表的差异必须**恰好**是例外清单。多一个/少一个都红——单向断言
	// 挡不住「例外清单写宽了」（例如有人把 usage_limit_reached 也塞进例外，两个方向
	// 的 Gate 都不会响）。
	t.Run("双向差集恰为例外清单", func(t *testing.T) {
		capacity := toSet(domain.DeclCapacityCodes())
		quota := toSet(sdkbridge.QuotaCodes())

		var domainOnly []string
		for key := range capacity {
			if _, ok := quota[key]; !ok {
				domainOnly = append(domainOnly, key)
			}
		}
		for key := range quotaFamilyExceptions {
			require.Containsf(t, domainOnly, key,
				"例外 %q 已经不在「domain 容量族 − SDK 配额族」里了：删掉这条例外（陈旧豁免）", key)
		}
		require.ElementsMatch(t, keysOf(quotaFamilyExceptions), domainOnly,
			"domain 容量族 − SDK 配额族 必须恰为例外清单（数量也要相等：多一个少一个都红）")

		var sdkOnly []string
		for key := range quota {
			if _, ok := capacity[key]; !ok {
				sdkOnly = append(sdkOnly, key)
			}
		}
		require.Emptyf(t, sdkOnly,
			"SDK 配额族有、domain 容量族没有的码 %v：GateA 会红，先把码写进 domain 容量族", sdkOnly)
	})
}

// quotaFamilyExceptions 是「domain 容量族有、SDK 配额族**刻意**没有」的 4 条，每条
// 写清「为什么不归 429」。字面量写在这里（不是从任一侧推导）——例外是要被评审的
// 裁决，不是可计算的结果。
var quotaFamilyExceptions = map[string]string{
	// 三条同族：真正的上游过载/不可用 = 端点故障。归 429 会把「端点坏了」写成
	// 「这个账号被限流」，于是冷却走 30s/until-reset 档（seed-429）而不是 10m 档
	// （seed-5xx），客户端看到「稍后重试」；而真正要修的是上游/模板/网络。它们继续走
	// 「未知码 ⇒ 5xx + 换号」的现状。
	"overloaded_error":          "真正的上游过载（端点故障），不是账号级限流",
	"server_is_overloaded":      "同上：上游自报过载，归 429 会把端点故障写成限流",
	"service_unavailable_error": "同上：服务不可用（端点故障），不是配额",
	// 计划不包含该模型：既非限流也非请求错误。归 429 会把「这个计划不包含这个模型」
	// 说成「稍后重试就能好的限流」——客户端看到 429 + 限流文案（可恢复的暗示），从而
	// 对**不可恢复的计划/运营商问题**持续重试；而且换号也跑不了这个模型，反复换号同样
	// 没有意义。**已知归类漂移**（spec B2 / §11 U4）：独立裁决，本切片不顺手改。
	"usage_not_included": "计划不包含该模型；归 429 会说成「稍后重试就能好」的可恢复限流，且换号也跑不了这个模型",
}

// toSet 键集合（nil 安全——空切片得到空 map，供差集断言用）。
func toSet(codes []string) map[string]struct{} {
	out := make(map[string]struct{}, len(codes))
	for _, c := range codes {
		out[c] = struct{}{}
	}
	return out
}

// keysOf 例外清单的键列表（与差集做 ElementsMatch）。
func keysOf(m map[string]string) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	return out
}
