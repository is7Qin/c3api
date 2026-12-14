// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package repository

// 授信谓词单一来源的结构性门（spec wallet-spendable-followups §4.1 / W1）。
//
// 为什么要 AST 而不是只跑运行期文本：`activeGrantPredicate` 是拼进四条 SQL 的，
// 「拼完的值里含它」证明不了源码里没有第二份字面量（改前有四份：balance 车道、
// FEFO 车道两处、`LoadWallets` 内层聚合）。所以门分两层：
//   - 运行期：四条消费 SQL 的 const 里它出现的**次数**（1 / 2 / 1）——约束消费点；
//   - 源码 AST：本包非测试源码的解转义字符串字面量集合里，含谓词片段的**恰好
//     一条**且等于 const——约束定义点（多一份 ⇒ 有人又抄了一份谓词）。
//
// 不钉计划（C-1 是 `-tags walletplan` 的实测脚本，不进 CI 默认门）。

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestActiveGrantPredicateSingleSource(t *testing.T) {
	// ① 运行期：三条语句拼了同一个 const（balance 1 处、FEFO 2 处、loadWallets 1 处）。
	require.Equal(t, 1, strings.Count(settleBalanceSQL, activeGrantPredicate),
		"balance 车道的取批谓词必须拼 activeGrantPredicate（且只拼一次）")
	require.Equal(t, 2, strings.Count(settleFefoSQL, activeGrantPredicate),
		"FEFO 车道两处（batch 的 IN 子查询 + temp_pool）都必须拼 activeGrantPredicate")
	require.Equal(t, 1, strings.Count(loadWalletsSQL, activeGrantPredicate),
		"钱包装载（loadWalletsSQL）的授信聚合谓词必须拼 activeGrantPredicate")

	// ② 源码 AST：含谓词片段的字面量只有 const 那一份。
	// 复用 probe_rule_state_sql_test.go 的 repoStringLiterals（读本包非测试 .go →
	// parser → 解转义后的字面量值；不新写同功能 helper）。
	const fragment = "expires_at IS NULL OR expires_at > now"
	var hits []string
	for _, lit := range repoStringLiterals(t) {
		if strings.Contains(lit, fragment) {
			hits = append(hits, lit)
		}
	}
	require.Len(t, hits, 1,
		"包内非测试源码里含 %q 的字符串字面量必须恰好 1 条（= activeGrantPredicate 的定义，temp_balance_sql.go）；多一条 = 又抄了一份谓词", fragment)
	require.Equal(t, activeGrantPredicate, hits[0],
		"唯一那份字面量必须就是 activeGrantPredicate（消费方只能引用 const，不得自带谓词文本）")
}
