// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package repository_test

// 价格表搜索的匹配度排序（真 PG）：`sort=relevance` 的阶梯 精确 0 → 前缀 1 →
// 段边界 2 → 其它子串 3，同档 length(model) 升序、再 model 升序。
//
// 为什么必须有真 PG 用例：阶梯完全在 SQL 里（CASE + strpos + substr），Go 侧没有
// 第二份可单测的打分实现。用 pgxmock 只钉得住「发了什么语句」，钉不住 PG 实际怎么
// 排；而排序错位只表现为「页内顺序不对」，编译、vet、其它价格用例全绿。
//
// term 的实参绑定也由这里兜住：term 在四个谓词里各出现一次（$2..$5），若走
// Selector.OrderExprFunc 那条丢 args 的路，PG 会直接报「bind message supplies 1
// parameters, but prepared statement requires 4」——拿不到结果集。

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/internal/repository"
)

// relevanceSeedModels 是全阶梯夹具（9 行，全部 manual/token）：词 `relrank`
// 命中 8 行，`unrelated-model` 只用来钉住筛选口径（total）。前缀 `relrank` 也
// 顺带绕开模板库自带的 4 个工具价种子（codex-search / web_search / file_search /
// web_fetch）。
//
// 各行的档位与长度：
//
//	relrank              精确     len  7
//	relrank-mini         前缀     len 12  ┐ 同档且**同长度**：顺序只由第三级 model
//	relrank-minn         前缀     len 12  ┘ 升序决定（公共前缀 relrank-min 之后 i < n）
//	relrank-2026-01-01   前缀     len 18
//	azure/relrank        段边界   len 13  （'/' 在命中位置之前）
//	OpenAI/RELRANK       段边界   len 14  （库里全大写：能进这一档就说明档位判定在 lower() 上）
//	ft:relrank:acme      段边界   len 15  （':' 在命中位置之前）
//	myrelrank            其它子串 len  9
//
// 同档内先按 length(model) 升序，长度相同再按 model 升序。
//
// 种子按**期望顺序的逆序**插入：`ILIKE '%relrank%'` 走 seq scan，堆序 ≈ 插入序——
// 按期望顺序插入等于把答案直接喂给堆序，整条 ORDER BY 被删掉也全绿。逆序之后，任何
// 一级排序（阶梯、长度、名字）缺失都会让顺序对不上。
//
// 第 0 档（精确）对 lower() 的依赖**不可观测**，所以这里不设想用夹具去钉它：写成
// `model = term` 还是 `lower(model) = lower(term)` 都一样——一条与词全等（且恰好全
// 大写）的行即便丢了第 0 档，也必然落进前缀档，而它又是长度最短的那个前缀匹配
// （len == len(term)），位置不变。可观测的只有「命中位置」这一类判据（见下面
// OpenAI/RELRANK 那一行：丢了 lower() 它会从前缀档掉到其它子串档）。
const (
	relevanceTerm = "relrank"

	relevanceExact = "relrank"
	// relevancePrefixShort 与 relevancePrefixTie 同档同长度，只差末字母：它们是唯一
	// 钉住第三级 `model` 升序的夹具（删掉那一级，两者的先后就退回 PG 的堆序）。
	relevancePrefixShort = "relrank-mini"
	relevancePrefixTie   = "relrank-minn"
	relevancePrefixLong  = "relrank-2026-01-01"
	relevanceSlashBound  = "azure/relrank"
	relevanceUpperBound  = "OpenAI/RELRANK"
	relevanceColonBound  = "ft:relrank:acme"
	relevanceSubstring   = "myrelrank"
	relevanceUnrelated   = "unrelated-model"
)

// relevanceRanking 是期望的完整顺序（阶梯 → 长度 → 名字）。
var relevanceRanking = []string{
	relevanceExact,
	relevancePrefixShort,
	relevancePrefixTie,
	relevancePrefixLong,
	relevanceSlashBound,
	relevanceUpperBound,
	relevanceColonBound,
	relevanceSubstring,
}

func seedRelevanceModels(t *testing.T, repos *repository.Repository) {
	t.Helper()
	ctx := context.Background()
	// 逆序插入（见文件头）：堆序 = 期望顺序的逆序，顺序断言才有分辨力。
	seed := make([]string, 0, len(relevanceRanking)+1)
	for i := len(relevanceRanking) - 1; i >= 0; i-- {
		seed = append(seed, relevanceRanking[i])
	}
	seed = append(seed, relevanceUnrelated)
	for _, model := range seed {
		_, err := repos.PriceEntries.UpsertManual(ctx, &repository.PriceEntryManual{
			Model: model, Mode: domain.PriceModeToken,
		})
		require.NoError(t, err, "种子 %s", model)
	}
}

func relevanceModels(t *testing.T, repos *repository.Repository, q repository.ListQuery) ([]string, int64) {
	t.Helper()
	rows, total, err := repos.PriceEntries.ListPriceEntries(context.Background(), q, nil, nil, nil, relevanceTerm)
	require.NoError(t, err)
	out := make([]string, 0, len(rows))
	for _, row := range rows {
		out = append(out, row.Model)
	}
	return out, total
}

// TestPriceEntryListRelevanceRanking 钉住完整阶梯顺序与 total 口径。
func TestPriceEntryListRelevanceRanking(t *testing.T) {
	repos := newPGReposShared(t)
	seedRelevanceModels(t, repos)

	got, total := relevanceModels(t, repos, repository.ListQuery{Sort: "relevance", Limit: 50})
	require.Equal(t, relevanceRanking, got,
		"阶梯应为 精确 → 前缀(按长度，同长度按名字) → 段边界(按长度) → 其它子串；"+
			"`%s` 与 `%s` 同档同长度，谁在前只由第三级 model 升序决定；"+
			"`%s` 落在段边界档即证明档位判定走的是 lower(model)（库里它是全大写）",
		relevancePrefixShort, relevancePrefixTie, relevanceUpperBound)
	require.Equal(t, int64(len(relevanceRanking)), total,
		"total 是筛选后计数（9 行种子中 unrelated-model 不匹配），不受排序影响")

	// 同一筛选条件 + 列排序：集合与 total 都不变（本次不改既有两列的语义与筛选
	// 口径；顺序在这里不作断言——列排序的方向由库 collation 决定，relevance 用例
	// 不该替它背书）。
	rows, plainTotal, err := repos.PriceEntries.ListPriceEntries(context.Background(),
		repository.ListQuery{Sort: "model", Order: "asc", Limit: 50}, nil, nil, nil, relevanceTerm)
	require.NoError(t, err)
	require.Equal(t, int64(len(relevanceRanking)), plainTotal)
	require.ElementsMatch(t, relevanceRanking, relevanceModelNames(rows))
}

func relevanceModelNames(rows []*domain.PriceEntry) []string {
	out := make([]string, 0, len(rows))
	for _, row := range rows {
		out = append(out, row.Model)
	}
	return out
}

// TestPriceEntryListRelevancePagingIsStable 证明这是确定全序：逐页取回的拼接结果
// 与一次取全表逐字相同（offset 翻页不串行、不重不漏）。
func TestPriceEntryListRelevancePagingIsStable(t *testing.T) {
	repos := newPGReposShared(t)
	seedRelevanceModels(t, repos)

	whole, _ := relevanceModels(t, repos, repository.ListQuery{Sort: "relevance", Limit: 50})

	var paged []string
	// 步长 3：8 行 = 3+3+2，最后一页短一截，正好也覆盖「页边界落在末尾」；
	// 第二步跨过同档同长度的 relrank-mini/relrank-minn，顺带压一下并列对的页边界。
	for offset := 0; offset < len(whole); offset += 3 {
		page, total := relevanceModels(t, repos, repository.ListQuery{Sort: "relevance", Limit: 3, Offset: offset})
		require.Equal(t, int64(len(whole)), total, "每页的 total 都是筛选后总数")
		paged = append(paged, page...)
	}
	require.Equal(t, whole, paged, "分页拼接必须等于整表顺序（确定全序）")
}

// TestPriceEntryListRelevanceRequiresTerm 是仓储侧的双保险：`sort=relevance` 没有
// 搜索词就没有阶梯的分母。校验发生在任何查询之前——这里用 ent 直连的 mock driver
// 构造（migrate=false、pool 为 nil，**零查询**）：若校验跑到查询之后，nil pool 会
// 先炸成别的错，断言立刻变红。
func TestPriceEntryListRelevanceRequiresTerm(t *testing.T) {
	repos, err := repository.New(&mockDriver{}, false)
	require.NoError(t, err)

	for _, term := range []string{"", "   ", "\t\n"} {
		_, _, err := repos.PriceEntries.ListPriceEntries(context.Background(),
			repository.ListQuery{Sort: "relevance"}, nil, nil, nil, term)
		require.ErrorIs(t, err, repository.ErrInvalidSort, "term=%q 必须被拒", term)
		require.ErrorContains(t, err, "relevance requires a model term",
			"必须是 relevance 的前置校验拒绝，不是别的 ErrInvalidSort")
	}
}

// TestPriceEntryListRelevanceTermIsBound 钉住 term 走**参数绑定**：词里带单引号
// 时，若实现把 term 拼进 SQL 文本，PG 会先在 `lower('rel'rank')` 处报语法错（或
// 更糟——拼出一条被注入的语句）。参数绑定下它只是一个普通字符串，阶梯照常。
func TestPriceEntryListRelevanceTermIsBound(t *testing.T) {
	repos := newPGReposShared(t)
	ctx := context.Background()
	for _, model := range []string{"rel'rank", "rel'rank-mini", "azure/rel'rank"} {
		_, err := repos.PriceEntries.UpsertManual(ctx, &repository.PriceEntryManual{
			Model: model, Mode: domain.PriceModeToken,
		})
		require.NoError(t, err, "种子 %s", model)
	}

	rows, total, err := repos.PriceEntries.ListPriceEntries(ctx,
		repository.ListQuery{Sort: "relevance", Limit: 20}, nil, nil, nil, "rel'rank")
	require.NoError(t, err, "带单引号的词必须是普通实参（拼串会在 lower('rel'rank') 处语法错）")
	require.Equal(t, int64(3), total)
	require.Equal(t, []string{"rel'rank", "rel'rank-mini", "azure/rel'rank"}, relevanceModelNames(rows),
		"精确 → 前缀(13) → 段边界(14)")
}
