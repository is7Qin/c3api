// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package service

// 价格列表 `sort=relevance` 的 service 面：前置校验（有搜索词才谈得上匹配度）、
// 透传（阶梯的唯一实现在 repository，service 不算排序），以及「白名单分散在两侧但
// 不能分叉」的一致性门禁。

import (
	"context"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/internal/repository"
)

// recordingPriceStore 在既有 fake 之上记录 ListPriceEntries 收到的入参（其余方法
// 全由 *fakeStore 提供）。用于证明 service 把 sort/model 原样交给仓储。
type recordingPriceStore struct {
	*fakeStore
	calls int
	sort  string
	order string
	model string
}

func (s *recordingPriceStore) ListPriceEntries(ctx context.Context, q repository.ListQuery, source *domain.PricingSource, mode *domain.PriceMode, provider *string, model string) ([]*domain.PriceEntry, int64, error) {
	s.calls++
	s.sort, s.order, s.model = q.Sort, q.Order, model
	return s.fakeStore.ListPriceEntries(ctx, q, source, mode, provider, model)
}

func newPriceListFakeSvc(store Store) *Service {
	return New(Deps{Store: store, Invalidate: NopInvalidator{}, EmailCodeStore: testEmailCodes})
}

// TestListPriceEntriesRelevanceRequiresModelTerm 钉住 400 面：`sort=relevance` 没有
// 搜索词就没有阶梯的分母（相关性是对某个词的匹配度）。空白串按空处理——否则
// `model=" "` 会退化成一次没有意义的全表 `ILIKE '% %'`。
func TestListPriceEntriesRelevanceRequiresModelTerm(t *testing.T) {
	fs := newFakeStore()
	store := &recordingPriceStore{fakeStore: fs}
	svc := newPriceListFakeSvc(store)

	for _, model := range []string{"", " ", " \t\n"} {
		_, _, err := svc.ListPriceEntries(context.Background(),
			repository.ListQuery{Sort: "relevance"}, nil, nil, nil, model)
		require.ErrorIs(t, err, ErrInvalidInput, "model=%q", model)
		require.ErrorContains(t, err, "sort=relevance requires a model filter")
	}
	require.Zero(t, store.calls, "校验必须发生在 Store 之前（否则会白跑一次 count/查询）")

	// 正例控制：同一个 sort 带词就放行（否则上面的断言可能只是「全都 400」）。
	svc2 := newPriceListFakeSvc(newFakeStore())
	_, _, err := svc2.ListPriceEntries(context.Background(),
		repository.ListQuery{Sort: "relevance"}, nil, nil, nil, "relrank")
	require.NoError(t, err)
}

// TestListPriceEntriesRelevancePassesThrough 证明 service 不复制阶梯：入参原样
// 到达仓储，返回值也原样上传（顺序由仓储决定）。
//
// 夹具特意选「仓储顺序 ≠ 相关性顺序」的两行：
//
//	relrank-mini  相关性第 2 档（前缀）、长度 12
//	myrelrank     相关性第 3 档（其它子串）、长度  9
//
// 相关性会先给 relrank-mini；fake 的列排序按 model 升序则是 myrelrank 在前。
// 若有人把打分搬进 service，这里立刻变红。
func TestListPriceEntriesRelevancePassesThrough(t *testing.T) {
	fs := newFakeStore()
	fs.priceEntries["relrank-mini"] = &domain.PriceEntry{Model: "relrank-mini", Mode: domain.PriceModeToken}
	fs.priceEntries["myrelrank"] = &domain.PriceEntry{Model: "myrelrank", Mode: domain.PriceModeToken}
	store := &recordingPriceStore{fakeStore: fs}
	svc := newPriceListFakeSvc(store)

	rows, total, err := svc.ListPriceEntries(context.Background(),
		repository.ListQuery{Sort: "relevance", Order: "asc", Limit: 10}, nil, nil, nil, "relrank")
	require.NoError(t, err)
	require.Equal(t, 1, store.calls)
	require.Equal(t, "relevance", store.sort, "service 必须把 sort 原样交给仓储（白名单已放行）")
	require.Equal(t, "relrank", store.model, "搜索词原样透传（trim 是仓储/校验的事，不改写筛选值）")
	require.Equal(t, "asc", store.order, "order 透传：对 relevance 无效但不该被 service 吞掉")
	require.Equal(t, int64(2), total)
	require.Equal(t, []string{"myrelrank", "relrank-mini"}, priceListModels(rows),
		"顺序必须是仓储给的（service 不重排——阶梯的唯一实现在 repository）")
}

func priceListModels(rows []*domain.PriceEntry) []string {
	out := make([]string, 0, len(rows))
	for _, r := range rows {
		out = append(out, r.Model)
	}
	return out
}

// TestPriceEntryRelevanceSortContract 是白名单/文档的一致性门禁。
//
// `relevance` 是排序**模式**，不是列：service 的 listSortFields 是「sort 取值」的
// 权威（HTTP 面显式 sort=relevance 必须过它），repo 的 priceEntrySortFields 是
// 「字段名→列名」映射（sortOrder 用它生成 ent.Asc/Desc(column)），后者加进去就等于
// 给一个不存在的列排序。两处一旦分叉，要么 400 误拒、要么生成无效排序。
func TestPriceEntryRelevanceSortContract(t *testing.T) {
	sortFields := listSortFields["price_entries"]
	require.Contains(t, sortFields, "relevance",
		"service 白名单必须含 relevance（否则 HTTP 面 sort=relevance 直接 400）")
	require.Contains(t, sortFields, "model")
	require.Contains(t, sortFields, "updated_at")

	// ---- repo 侧：读源码断言 priceEntrySortFields 的 key 集合 ----
	// relevance 没有列，映射里出现它就是错的；同时正例控制「确实找到了那个字面量、
	// 也确实读到了别的 key」，否则下面在扫空集。
	_, self, _, ok := runtime.Caller(0)
	require.True(t, ok)
	repoPath := filepath.Join(filepath.Dir(self), "..", "..", "internal", "repository", "list_query.go")
	src, err := os.ReadFile(repoPath)
	require.NoError(t, err, "仓库源码必须存在（读不到就静默变绿等于没门禁）")
	af, err := parser.ParseFile(token.NewFileSet(), repoPath, src, 0)
	require.NoError(t, err, "解析 %s", repoPath)

	var keys []string
	found := false
	ast.Inspect(af, func(n ast.Node) bool {
		spec, ok := n.(*ast.ValueSpec)
		if !ok {
			return true
		}
		for i, name := range spec.Names {
			if name.Name != "priceEntrySortFields" || i >= len(spec.Values) {
				continue
			}
			lit, ok := spec.Values[i].(*ast.CompositeLit)
			if !ok {
				continue
			}
			found = true
			for _, elt := range lit.Elts {
				kv, ok := elt.(*ast.KeyValueExpr)
				if !ok {
					continue
				}
				bl, ok := kv.Key.(*ast.BasicLit)
				if !ok || bl.Kind != token.STRING {
					continue
				}
				key, err := strconv.Unquote(bl.Value)
				require.NoError(t, err, "映射 key 必须是字符串字面量")
				keys = append(keys, key)
			}
		}
		return true
	})
	require.True(t, found, "正例控制：必须找到 priceEntrySortFields 的映射字面量")
	require.Contains(t, keys, "model", "正例控制：映射 key 读全了才有资格断言缺失")
	require.Contains(t, keys, "id", "id 是 sortOrder 的缺省值（q.Sort==\"\" 时用它）——不能删")
	require.NotContains(t, keys, "relevance",
		"relevance 是排序模式而非列名：repo 的「字段名→列名」映射里不能有它")

	// ---- 文档：价格列表参数表必须写明这个取值 ----
	doc, err := os.ReadFile("../../docs/admin-api.md")
	require.NoError(t, err, "文档必须存在（读不到就静默变绿等于没门禁）")
	requirePriceListSortDocRow(t, string(doc))
}

// requirePriceListSortDocRow 只认「价格列表」（`GET /api/admin/prices`）那张参数表
// 里的 sort 行——同一份文档还有兑换码、临时额度、用户兑换记录三张表各有一行
// `| sort |`，裸串匹配会把它们的行当成价格表。
func requirePriceListSortDocRow(t *testing.T, doc string) {
	t.Helper()
	lines := strings.Split(doc, "\n")
	anchor := -1
	for i, line := range lines {
		if strings.Contains(line, "`GET /api/admin/prices`") {
			anchor = i
			break
		}
	}
	require.GreaterOrEqual(t, anchor, 0, "反空转：文档里必须找到价格列表端点行")

	var sortRow string
	tableRows := 0
	for _, line := range lines[anchor+1:] {
		if strings.HasPrefix(line, "|") {
			tableRows++
			if strings.HasPrefix(line, "| `sort`") {
				sortRow = line
			}
			continue
		}
		if tableRows > 0 {
			break // 参数表结束
		}
	}
	require.Positive(t, tableRows, "反空转：价格列表参数表必须存在")
	require.NotEmpty(t, sortRow, "价格列表参数表必须有 sort 行")
	require.Contains(t, sortRow, "`relevance`",
		"sort 白名单新增了 relevance，文档表格必须同步（否则控制台/调用方按文档发不出去）")
}
