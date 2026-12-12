// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package domain

import (
	"testing"

	"github.com/stretchr/testify/require"
)

// 内置按次价与兜底按次价的**数值钉**（spec money-unit-scale 的收尾）。
//
// 为什么需要它：单位切片把「断言」和「种子」都改成引用 domain 常量（proxy 的 PG
// 计费用例引常量、repository 的 toolCallSeedsDDL 由这些常量 fmt.Sprintf 出来），
// 这消除了字面量漂移，却把常量本身变成**没有下界守卫的自由变量**：
//
//   - 把 DefaultWebSearchToolCallPriceMillis 从 10,000,000 改成 1000，种子行与
//     proxy 断言会**一起**变成 1000 ⇒ 全仓零红灯，而每次 web_search 只收
//     1/10000 的钱（$0.000001/次）。
//   - 数值与单位标度是一对：只改 MoneyUnitsPerUSD 不同批改数值 = 静默变价。
//
// 所以本文件同时钉两件事：① 常量字面值；② 用 MoneyUnitsPerUSD 算出的 USD 语义
// （整数运算，不引浮点）。任何一边被改都必须面对「这条断言说的是多少钱一次」。
//
// 命名注意：`*_Millis` 是历史命名（旧「毫分」1e-5 USD），语义一律按新单位
// 1e-9 USD（MoneyUnitsPerUSD）解读——改单位不动标识符，见 money.go。

// usdCentsPer1KCalls 把「单位/次」换算成「美分/1000 次」（整数运算，避免测试引
// 浮点）。1K 次是本仓价表的标价口径（$10/1K、$2.50/1K），且三个内置值都能整除
// （units*1e5 在 1e12 量级，不溢出 int64）。
func usdCentsPer1KCalls(units int64) int64 { return units * 100_000 / MoneyUnitsPerUSD }

func TestToolPriceDefaultsPinUSD(t *testing.T) {
	require.Equal(t, int64(1_000_000_000), MoneyUnitsPerUSD,
		"单位标度：1 USD = 1e9 单位（1 单位 = 1e-9 USD）——改它必须同批迁移 0016 与全部数值")

	// web_search：$10/1K 次 = $0.01/次（OpenAI/Anthropic 内置价）。
	require.Equal(t, int64(10_000_000), DefaultWebSearchToolCallPriceMillis,
		"web_search 内置按次价 = 10,000,000 单位 = $0.01/次 = $10/1K 次（单位 = 1e-9 USD）")
	require.Equal(t, int64(1_000), usdCentsPer1KCalls(DefaultWebSearchToolCallPriceMillis),
		"web_search 必须是 1000 分/1K 次 = $10/1K（数值与单位标度一起看，别只改数字）")

	// file_search：$2.50/1K 次 = $0.0025/次。
	require.Equal(t, int64(2_500_000), DefaultFileSearchToolCallPriceMillis,
		"file_search 内置按次价 = 2,500,000 单位 = $0.0025/次 = $2.50/1K 次（单位 = 1e-9 USD）")
	require.Equal(t, int64(250), usdCentsPer1KCalls(DefaultFileSearchToolCallPriceMillis),
		"file_search 必须是 250 分/1K 次 = $2.50/1K")

	// web_fetch：计次但零费用。0 是「显式免费」，不是「未发布」——未发布是
	// price_per_call 为 NULL（那行在种子读回校验里报 manual_row_not_call_mode_or_null_price，
	// 运行期按无价 = 分量 0 且快照 NULL）；0 则是一条真价，进价表快照。
	require.Equal(t, int64(0), DefaultWebFetchToolCallPriceMillis,
		"web_fetch 内置按次价 = 0 单位 = $0/次（仍计数、零费用；单位 = 1e-9 USD）")
	require.Equal(t, int64(0), usdCentsPer1KCalls(DefaultWebFetchToolCallPriceMillis),
		"web_fetch 必须是 $0/1K 次")

	// codex-search：与种子行同值（种子 DDL 现在仍写字面量 10000000）。
	require.Equal(t, int64(10_000_000), DefaultCodexSearchPricePerCall,
		"codex-search 内联兜底按次价 = 10,000,000 单位 = $0.01/次 = $10/1K 次（单位 = 1e-9 USD）")
	require.Equal(t, int64(1_000), usdCentsPer1KCalls(DefaultCodexSearchPricePerCall),
		"codex-search 必须是 1000 分/1K 次 = $10/1K")
}
