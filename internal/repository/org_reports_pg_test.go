// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package repository_test

// 组织**只读报表**的真库门禁（spec 2026-12-12-org-shared-balance §7.3 / §9.2 /
// §12-P5，P5）：
//
//   - **R4 恒等式** `settled_cost_total == I − O − W + R + WO`：造
//     credit / settle（含 settle_arrears 应收）/ write_off / transfer_in / transfer_out /
//     admin_debit 各一笔 ⇒ delta == 0；人为改 balance ⇒ delta != 0。
//   - **对账不依赖 usage_logs**：DROP 掉 usage_logs 的过期分区后，同一份事实的
//     delta 仍为 0（这是「30d 分区会被 retention DROP」这条结构事实的直接证据——
//     对账若偷偷 SUM(usage_logs.cost) 就会在 drop 后失真）。
//   - **30d 用量只聚合 org 付款行**：成员个人行（payer_kind NULL）与别组织的行都不得
//     进报表；按 UTC 日历日聚合、窗口半开。
//
// EXPLAIN（报表索引）与 SQL 形状门在 internal package 的
// org_reports_explain_internal_test.go；服务层的保留期 400 在 internal/service。

import (
	"context"
	"math"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/internal/repository"
)

// reportFacts 读一次对账事实并算恒等式。
func reportFacts(t *testing.T, f pgOrgFunds) (*domain.OrgWalletFacts, domain.OrgReconciliation) {
	t.Helper()
	facts, err := f.repos.GetOrgWalletFacts(context.Background(), f.org.ID)
	require.NoError(t, err)
	return facts, domain.ReconcileOrgWallet(*facts)
}

// TestPGOrgReconciliationIdentity R4 恒等式的全链路证据（五类资金面各一笔 + 应收）。
func TestPGOrgReconciliationIdentity(t *testing.T) {
	ctx := context.Background()
	f := newPGOrgFunds(t)

	// ① credit 100 + 结算 150 ⇒ balance 0 / receivables 50 / settled 150（A′ 部分覆盖）。
	f.credit(t, 100, nil)
	f.seedOrgRows(t, 1, 150)
	_, err := f.repos.SettleOrgBatch(ctx, 100, 1, 0)
	require.NoError(t, err)
	facts, rec := reportFacts(t, f)
	require.Equal(t, int64(100), facts.Credits, "I = admin_credit 100")
	require.Equal(t, int64(0), facts.Balance)
	require.Equal(t, int64(50), facts.Receivables, "结算 150 只覆盖 100 ⇒ 应收 50")
	require.Equal(t, int64(150), facts.SettledCostTotal)
	require.Equal(t, int64(150), rec.Expected, "expected = 100 − 0 − 0 + 50 + 0")
	require.Zero(t, rec.Delta, "结算后恒等式必须成立")
	require.True(t, rec.OK)

	// ② 核销应收 20 ⇒ receivables 30；WO 面进恒等式（漏掉 write_offs 项 ⇒ delta=20 必红）。
	f.writeOff(t, 20)
	facts, rec = reportFacts(t, f)
	require.Equal(t, int64(20), facts.WriteOffs)
	require.Equal(t, int64(30), facts.Receivables)
	require.Equal(t, int64(150), rec.Expected, "expected = 100 − 0 − 0 + 30 + 20")
	require.True(t, rec.OK, "核销后 delta 必须仍为 0（漏 write_offs 项则这里 delta=20）")

	// ③ 转账入 50（先抵应收 30、余 20 入余额）+ admin_debit 5 + 转账出 10：
	//    I=150、O=15、W=5、R=0、WO=20 ⇒ expected = 150 − 15 − 5 + 0 + 20 = 150。
	f.tx(t, func(tx repository.TxStore) error {
		_, _, err := tx.CreditOrgWallet(ctx, f.org.ID, 50, domain.OrgBalanceKindTransferIn, nil, nil, nil)
		return err
	})
	f.debit(t, 5, nil)
	f.tx(t, func(tx repository.TxStore) error {
		_, _, err := tx.DebitOrgWallet(ctx, f.org.ID, 10, domain.OrgBalanceKindTransferOut, nil, nil, nil)
		return err
	})

	facts, rec = reportFacts(t, f)
	require.Equal(t, int64(150), facts.Credits, "I = admin_credit 100 + transfer_in 50")
	require.Equal(t, int64(15), facts.Debits, "O = admin_debit 5 + transfer_out 10")
	require.Equal(t, int64(20), facts.WriteOffs)
	require.Equal(t, int64(5), facts.Balance, "20(转入净额) − 5(admin_debit) − 10(transfer_out) = 5")
	require.Equal(t, int64(0), facts.Receivables)
	require.Equal(t, int64(150), facts.SettledCostTotal, "settled 只由结算语句累加，转账/扣款不改它")
	require.Equal(t, int64(150), rec.Expected)
	require.Zero(t, rec.Delta)
	require.True(t, rec.OK)

	// ④ 人为绕过资金流水改钱包 balance：delta 必须非零（且 ok=false）。
	_, err = f.conn.Exec(ctx, `UPDATE public.org_wallets SET balance = balance + 1 WHERE org_id = $1`, f.org.ID)
	require.NoError(t, err)
	facts, rec = reportFacts(t, f)
	require.Equal(t, int64(6), facts.Balance)
	require.Equal(t, int64(149), rec.Expected)
	require.Equal(t, int64(1), rec.Delta, "余额被直接改动 1 ⇒ delta = +1")
	require.False(t, rec.OK)
}

// TestPGOrgReconciliationSurvivesUsageLogPartitionDrop 「对账不依赖 usage_logs」的
// 直接证据：DROP 掉 usage_logs 的全部分区（retention 对过期分区的行为）之后，同一份
// 对账事实与恒等式结论**逐字节不变**。
func TestPGOrgReconciliationSurvivesUsageLogPartitionDrop(t *testing.T) {
	ctx := context.Background()
	f := newPGOrgFunds(t)

	f.credit(t, 100, nil)
	f.seedOrgRows(t, 1, 150)
	_, err := f.repos.SettleOrgBatch(ctx, 100, 1, 0)
	require.NoError(t, err)

	before, recBefore := reportFacts(t, f)
	require.True(t, recBefore.OK)

	// retention 行为：过期分区整表 DROP（不是 DELETE）。
	names := usageLogPartitions(t, f)
	require.NotEmpty(t, names, "前提：夹具已有 usage_logs 分区")
	for _, name := range names {
		_, err := f.conn.Exec(ctx, `DROP TABLE public.`+quoteIdent(name))
		require.NoError(t, err, "DROP 分区 %s", name)
	}
	var rows int
	require.NoError(t, f.conn.QueryRow(ctx, `SELECT count(*) FROM public.usage_logs`).Scan(&rows))
	require.Zero(t, rows, "分区已全部 DROP ⇒ usage_logs 无任何行")

	// 对账事实仍可算（不读 usage_logs）。
	after, recAfter := reportFacts(t, f)
	require.Equal(t, before, after, "DROP 分区不得改变对账事实")
	require.Equal(t, recBefore, recAfter)
	require.True(t, recAfter.OK)
}

// usageLogPartitions 当前 usage_logs 的分区表名（pg_inherits 事实，不硬编码日期）。
func usageLogPartitions(t *testing.T, f pgOrgFunds) []string {
	t.Helper()
	rows, err := f.conn.Query(context.Background(),
		`SELECT c.relname FROM pg_inherits i
		   JOIN pg_class c ON c.oid = i.inhrelid
		   JOIN pg_class p ON p.oid = i.inhparent
		  WHERE p.relname = 'usage_logs' ORDER BY c.relname`)
	require.NoError(t, err)
	defer rows.Close()
	var out []string
	for rows.Next() {
		var name string
		require.NoError(t, rows.Scan(&name))
		out = append(out, name)
	}
	require.NoError(t, rows.Err())
	return out
}

// quoteIdent 只用在本测试的 DROP TABLE（分区名来自 pg_class，非用户输入）。
func quoteIdent(name string) string { return `"` + name + `"` }

// seedOrgUsageWindow 在固定种子日的 usage_logs 造一批组织/个人/别组织行，跑一次
// 真实聚合（LoadAggRange + AggregateRange）把两套桶写好；返回组织日 / 次日的
// UTC 零点。
//
// 为什么走真实聚合而不是直接 INSERT 桶：报表读面的正确性依赖「写侧把 org 行聚进
// entity_type='org' 与 usage_org_group_hourly」+「读侧只读桶」两段接起来的形状——
// 直接写桶会把写侧口径（payer 谓词/日粒度/唯一键）从证据里摘掉。
func seedOrgUsageBuckets(t *testing.T, f pgOrgFunds) (dayA, dayB time.Time, group1, group2 int64) {
	t.Helper()
	ctx := context.Background()
	seedAt := cursorSeedTime
	dayA = seedAt.Truncate(24 * time.Hour)
	dayB = dayA.AddDate(0, 0, 1)
	require.NoError(t, f.repos.EnsureUsageLogPartitioned(ctx, dayA))
	require.NoError(t, f.repos.EnsureUsageStatsPartitioned(ctx, dayA))
	require.NoError(t, f.repos.EnsureUsageEntityStatsPartitioned(ctx, dayA))
	// usage_org_group_hourly（P5 fix round1 F1 起按天分区）：种子日/次日的 org×group
	// 行必须落进对应日分区，否则聚合 INSERT 会报「no partition of relation found」。
	require.NoError(t, f.repos.EnsureUsageOrgGroupPartitioned(ctx, dayA))

	// 真实分组（usage_org_group_hourly.group_id → groups(id) 外键：桶只收真实分组行）。
	g1, err := f.repos.Groups.CreateGroup(ctx, &domain.Group{
		Name: "p5-usage-g1", Visibility: domain.GroupVisibilityPrivate, PriceMultiplier: 10000,
	})
	require.NoError(t, err)
	g2, err := f.repos.Groups.CreateGroup(ctx, &domain.Group{
		Name: "p5-usage-g2", Visibility: domain.GroupVisibilityPrivate, PriceMultiplier: 10000,
	})
	require.NoError(t, err)

	kindOrg := domain.PayerKindOrg
	payerID := f.org.ID
	// 别组织必须是**真实组织**：usage_org_group_hourly 有 org_id → organizations(id)
	// 外键，聚合遇到不存在的 payer_id 会整轮回滚——这是写侧的完整性条件，不是噪音。
	org2, err := f.repos.CreateOrganization(ctx, "p5-usage-org2", f.owner.ID)
	require.NoError(t, err)
	otherOrgID := org2.ID
	mk := func(rid string, at time.Time, model string, groupID, cost int64, payer *int64) *domain.UsageLog {
		l := cursorLog(f.member.ID, cost)
		l.RequestID = rid
		l.Model = model
		l.GroupID = groupID
		l.CreatedAt = at
		l.InputTokens, l.OutputTokens, l.TotalTokens = 10, 1, 11
		if payer != nil {
			l.PayerKind, l.PayerID = &kindOrg, payer
		}
		return l
	}
	rows := []*domain.UsageLog{
		// 日 A：本组织两行（模型 gpt-5；组 g1 / g2）。
		mk("p5-usage-a1", dayA.Add(10*time.Hour), "gpt-5", g1.ID, 100, &payerID),
		mk("p5-usage-a2", dayA.Add(11*time.Hour), "gpt-5", g2.ID, 200, &payerID),
		// 日 B：本组织一行（模型 claude-x；组 g1）。
		mk("p5-usage-b1", dayB.Add(1*time.Hour), "claude-x", g1.ID, 300, &payerID),
		// 噪声 ①：成员的个人付款行（payer NULL）——绝不能进组织报表。
		mk("p5-usage-personal", dayA.Add(10*time.Hour), "gpt-5", g1.ID, 999, nil),
		// 噪声 ②：**别的组织**的付款行（payer_id 不同）——按 payer_id 过滤排除。
		mk("p5-usage-other", dayA.Add(10*time.Hour), "gpt-5", g1.ID, 777, &otherOrgID),
	}
	require.NoError(t, f.repos.Usages.InsertBatch(ctx, rows))

	from, to := dayA, dayB.AddDate(0, 0, 1)
	cube, entity, orgGroup, _, err := f.repos.Stats.LoadAggRange(ctx, from, to)
	require.NoError(t, err)
	require.NoError(t, f.repos.Stats.AggregateRange(ctx, from, to, to, cube, entity, orgGroup))
	return dayA, dayB, g1.ID, g2.ID
}

// TestPGOrgUsageBucketRead 组织用量读面（**聚合桶**，K15）：读侧只消费
// usage_entity_stats 的 entity_type='org' 桶与 usage_org_group_hourly：
//   - 只统计本组织（成员个人行、别组织行都不得进）；
//   - 按 UTC 日折算（同一天多个小时桶折一行、跨日两行）；
//   - 按模型分组与按分组分组同时回带；model 过滤只留一项；
//   - 窗口半开 [from, to)。
func TestPGOrgUsageBucketRead(t *testing.T) {
	ctx := context.Background()
	f := newPGOrgFunds(t)
	dayA, dayB, group1, group2 := seedOrgUsageBuckets(t, f)

	daily, models, err := f.repos.OrgUsageByDayAndModel(ctx, f.org.ID, dayA, dayB.AddDate(0, 0, 1), "")
	require.NoError(t, err)
	require.Len(t, daily, 2, "两天各一行（个人行与别组织行不得进报表）")
	require.True(t, daily[0].Day.Equal(dayA), "日聚合按 UTC 日历日：%v", daily[0].Day)
	require.True(t, daily[1].Day.Equal(dayB))
	require.Equal(t, int64(2), daily[0].Requests)
	require.Equal(t, int64(20), daily[0].InputTokens)
	require.Equal(t, int64(300), daily[0].Cost, "100 + 200（个人 999 / 别组织 777 不得混入）")
	require.Equal(t, int64(1), daily[1].Requests)
	require.Equal(t, int64(300), daily[1].Cost)

	require.Len(t, models, 2, "按模型分组（model 升序）")
	require.Equal(t, "claude-x", models[0].Model)
	require.Equal(t, int64(300), models[0].Cost)
	require.Equal(t, "gpt-5", models[1].Model)
	require.Equal(t, int64(2), models[1].Requests)
	require.Equal(t, int64(300), models[1].Cost)

	// model 过滤：只统计该模型（models 只剩一项）。
	_, filtered, err := f.repos.OrgUsageByDayAndModel(ctx, f.org.ID, dayA, dayB.AddDate(0, 0, 1), "gpt-5")
	require.NoError(t, err)
	require.Len(t, filtered, 1)
	require.Equal(t, "gpt-5", filtered[0].Model)
	require.Equal(t, int64(2), filtered[0].Requests)

	// 半开窗口：起点晚于日 A 的桶 ⇒ 只剩日 B。
	daily, _, err = f.repos.OrgUsageByDayAndModel(ctx, f.org.ID, dayA.Add(13*time.Hour), dayB.AddDate(0, 0, 1), "")
	require.NoError(t, err)
	require.Len(t, daily, 1)
	require.True(t, daily[0].Day.Equal(dayB))

	// 按分组（usage_org_group_hourly 小时桶 + 读侧合成日）——**有界读面（F2）**：
	// 默认模式只回按组窗口汇总（daily 恒空），group_id 模式才回该组按日序列。
	defaultDaily, groups, _, err := f.repos.OrgUsageByGroup(ctx, f.org.ID, dayA, dayB.AddDate(0, 0, 1), 0)
	require.NoError(t, err)
	require.Empty(t, defaultDaily, "默认模式不得返回「天 × 组」全交叉")
	require.Len(t, groups, 2, "按组聚合：组1 + 组2")
	byGroup := map[int64]domain.OrgUsageGroup{}
	for _, g := range groups {
		byGroup[g.GroupID] = g
	}
	require.Equal(t, int64(2), byGroup[group1].Requests, "组1：日 A 一行 + 日 B 一行")
	require.Equal(t, int64(400), byGroup[group1].Cost)
	require.Equal(t, int64(1), byGroup[group2].Requests)
	require.Equal(t, int64(200), byGroup[group2].Cost)

	// group_id 模式：只回该组的逐日序列（日 A 一行 + 日 B 一行）+ 该组一行汇总。
	groupDaily, oneGroup, _, err := f.repos.OrgUsageByGroup(ctx, f.org.ID, dayA, dayB.AddDate(0, 0, 1), group1)
	require.NoError(t, err)
	require.Len(t, groupDaily, 2, "组1：日 A / 日 B 各一行")
	require.Len(t, oneGroup, 1, "group_id 模式只回该组一行汇总")
	require.Equal(t, group1, oneGroup[0].GroupID)
	require.Equal(t, int64(400), oneGroup[0].Cost)
	for _, row := range groupDaily {
		require.Equal(t, group1, row.GroupID, "group_id 模式不得混入其它分组")
	}
}

// TestPGUserKeyUsageBucketRead 用户「自己的 key」用量读面（entity_type='key' 桶）：
// 按 (日 × key) 折叠成逐日 + 逐 key；集合外的 key（他人 key）不得进。
func TestPGUserKeyUsageBucketRead(t *testing.T) {
	ctx := context.Background()
	f := newPGOrgFunds(t)
	dayA := cursorSeedTime.Truncate(24 * time.Hour)
	require.NoError(t, f.repos.EnsureUsageLogPartitioned(ctx, dayA))
	require.NoError(t, f.repos.EnsureUsageStatsPartitioned(ctx, dayA))
	require.NoError(t, f.repos.EnsureUsageEntityStatsPartitioned(ctx, dayA))

	const keyA, keyB, otherKey = int64(11), int64(22), int64(33)
	mk := func(rid string, at time.Time, keyID, cost int64) *domain.UsageLog {
		l := cursorLog(f.member.ID, cost)
		l.RequestID = rid
		l.Model = "gpt-5"
		l.KeyID = keyID
		l.CreatedAt = at
		l.InputTokens, l.OutputTokens, l.TotalTokens = 5, 1, 6
		return l
	}
	require.NoError(t, f.repos.Usages.InsertBatch(ctx, []*domain.UsageLog{
		mk("p5-key-a1", dayA.Add(9*time.Hour), keyA, 10),
		mk("p5-key-a2", dayA.Add(10*time.Hour), keyA, 20),
		mk("p5-key-b1", dayA.Add(11*time.Hour), keyB, 30),
		mk("p5-key-other", dayA.Add(12*time.Hour), otherKey, 999),
	}))
	from, to := dayA, dayA.AddDate(0, 0, 1)
	cube, entity, orgGroup, _, err := f.repos.Stats.LoadAggRange(ctx, from, to)
	require.NoError(t, err)
	require.NoError(t, f.repos.Stats.AggregateRange(ctx, from, to, to, cube, entity, orgGroup))

	daily, keys, err := f.repos.UserKeyUsageByDayAndKey(ctx, []int64{keyA, keyB}, from, to, "")
	require.NoError(t, err)
	require.Len(t, daily, 1, "同一天折一行")
	require.Equal(t, int64(3), daily[0].Requests, "只统计集合内两个 key（他人 key 999 不得进）")
	require.Equal(t, int64(60), daily[0].Cost)
	require.Len(t, keys, 2)
	byID := map[int64]domain.UserKeyUsage{}
	for _, k := range keys {
		byID[k.KeyID] = k
	}
	require.Equal(t, int64(2), byID[keyA].Requests)
	require.Equal(t, int64(30), byID[keyA].Cost)
	require.Equal(t, int64(1), byID[keyB].Requests)
	require.Equal(t, int64(30), byID[keyB].Cost)

	// 空集合 ⇒ 零事实（不查库、不报错）。
	emptyDaily, emptyKeys, err := f.repos.UserKeyUsageByDayAndKey(ctx, nil, from, to, "")
	require.NoError(t, err)
	require.Nil(t, emptyDaily)
	require.Nil(t, emptyKeys)
}

func TestPGOrgUsageAndKeyUsageSparse(t *testing.T) {
	ctx := t.Context()
	f := newPGOrgFunds(t)
	from := time.Date(2026, 8, 1, 0, 0, 0, 0, time.UTC)
	to := from.AddDate(0, 0, 5)
	require.NoError(t, f.repos.EnsureUsageEntityStatsPartitions(ctx, from, to))
	_, err := f.conn.Exec(ctx, `INSERT INTO usage_entity_stats
		(bucket_time,entity_type,entity_id,model,request_count,error_count,input_tokens,output_tokens,total_tokens,cost,updated_at)
		SELECT $1::timestamptz + h*interval '1 hour', kind, CASE kind WHEN 'org' THEN $2::bigint ELSE id END, model,2,1,3,5,11,cost,now()
		FROM (VALUES (0,9,'zz',10),(23,9,'zz',20),(24,2,'aa',30),(45,9,'zz',40),(97,4,'mm',50),
		             (120,3,'outside',9223372036854775807),(121,3,'outside',1)) v(h,id,model,cost)
		CROSS JOIN (VALUES ('org'),('key')) x(kind)`, from, f.org.ID)
	require.NoError(t, err)
	ids := []int64{4, 2, 9, 3}
	days, models, err := f.repos.OrgUsageByDayAndModel(ctx, f.org.ID, from, to, "")
	require.NoError(t, err)
	keyDays, keys, err := f.repos.UserKeyUsageByDayAndKey(ctx, ids, from, to, "")
	require.NoError(t, err)
	require.Len(t, days, 3)
	require.Len(t, keyDays, 3)
	for i, d := range []int{0, 1, 4} {
		require.Equal(t, from.AddDate(0, 0, d), days[i].Day)
		require.Equal(t, days[i], domain.OrgUsageDay(keyDays[i]))
		require.Equal(t, []int64{30, 70, 50}[i], days[i].Cost)
		require.Equal(t, []int64{22, 22, 11}[i], days[i].TotalTokens)
	}
	// 模型按名排序；key 按首次出现顺序，不按传入顺序或全局 ID 排序。
	require.Len(t, models, 3)
	require.Len(t, keys, 3)
	for i, name := range []string{"aa", "mm", "zz"} {
		require.Equal(t, name, models[i].Model)
		require.Equal(t, []int64{30, 50, 70}[i], models[i].Cost)
		require.Equal(t, []int64{9, 2, 4}[i], keys[i].KeyID)
		require.Equal(t, []int64{70, 30, 50}[i], keys[i].Cost)
	}

	days, models, err = f.repos.OrgUsageByDayAndModel(ctx, f.org.ID, from, to, "missing")
	require.NoError(t, err)
	require.Equal(t, []domain.OrgUsageDay{}, days)
	require.Equal(t, []domain.OrgUsageModel{}, models)
	keyDays, keys, err = f.repos.UserKeyUsageByDayAndKey(ctx, ids, from, to, "missing")
	require.NoError(t, err)
	require.Equal(t, []domain.UserKeyUsageDay{}, keyDays)
	require.Equal(t, []domain.UserKeyUsage{}, keys)

	// 包含原上界的两个小时桶时，PG 日合计转 bigint 溢出，不得把半份结果当成功返回。
	days, models, err = f.repos.OrgUsageByDayAndModel(ctx, f.org.ID, from, to.Add(2*time.Hour), "")
	requireSQLUsageOverflow(t, err)
	require.Nil(t, days)
	require.Nil(t, models)
	keyDays, keys, err = f.repos.UserKeyUsageByDayAndKey(ctx, ids, from, to.Add(2*time.Hour), "")
	requireSQLUsageOverflow(t, err)
	require.Nil(t, keyDays)
	require.Nil(t, keys)
}

func requireSQLUsageOverflow(t *testing.T, err error) {
	t.Helper()
	var pgErr *pgconn.PgError
	require.ErrorAs(t, err, &pgErr)
	require.Equal(t, "22003", pgErr.Code) // numeric_value_out_of_range
}

func requireFoldUsageOverflow(t *testing.T, err error) {
	t.Helper()
	m := domain.OrgUsageMeasures{Cost: math.MaxInt64}
	overflow := m.Add(domain.OrgUsageMeasures{Cost: 1})
	require.Error(t, overflow)
	require.ErrorIs(t, err, overflow)
}

// SQL 的每个 (日,模型/key) 都能表示，只有 Go 合并同日两项或跨日同一项时才越界。
func TestPGOrgUsageAndKeyUsageFoldOverflow(t *testing.T) {
	ctx := t.Context()
	f := newPGOrgFunds(t)
	from := time.Date(2026, 8, 1, 0, 0, 0, 0, time.UTC)
	mid, to := from.AddDate(0, 0, 1), from.AddDate(0, 0, 3)
	require.NoError(t, f.repos.EnsureUsageEntityStatsPartitions(ctx, from, to))
	_, err := f.conn.Exec(ctx, `INSERT INTO usage_entity_stats
		(bucket_time,entity_type,entity_id,model,request_count,cost,updated_at)
		SELECT $1::timestamptz + h*interval '1 hour', kind, CASE kind WHEN 'org' THEN $2::bigint ELSE id END, model,1,cost,now()
		FROM (VALUES (0,1,'a',$3::bigint),(0,2,'b',1),(24,3,'c',$4::bigint),(48,3,'c',-1)) v(h,id,model,cost)
		CROSS JOIN (VALUES ('org'),('key')) x(kind)`, from, f.org.ID, int64(math.MaxInt64), int64(math.MinInt64))
	require.NoError(t, err)
	days, models, err := f.repos.OrgUsageByDayAndModel(ctx, f.org.ID, from, mid, "a")
	require.NoError(t, err)
	require.Len(t, days, 1)
	require.Len(t, models, 1)
	require.Equal(t, int64(math.MaxInt64), days[0].Cost)
	require.Equal(t, days[0].Cost, models[0].Cost)

	for _, tc := range []struct {
		name     string
		from, to time.Time
	}{
		{"same-day", from, mid},
		{"cross-day", mid, to},
	} {
		t.Run("org/"+tc.name, func(t *testing.T) {
			days, models, err := f.repos.OrgUsageByDayAndModel(ctx, f.org.ID, tc.from, tc.to, "")
			requireFoldUsageOverflow(t, err)
			require.Nil(t, days)
			require.Nil(t, models)
		})
		t.Run("key/"+tc.name, func(t *testing.T) {
			days, keys, err := f.repos.UserKeyUsageByDayAndKey(ctx, []int64{1, 2, 3}, tc.from, tc.to, "")
			requireFoldUsageOverflow(t, err)
			require.Nil(t, days)
			require.Nil(t, keys)
		})
	}
}

func TestPGOrgUsageByGroupWindowOverflow(t *testing.T) {
	ctx := t.Context()
	f := newPGOrgFunds(t)
	dayA, dayB, group, _ := seedOrgUsageBuckets(t, f)
	_, err := f.conn.Exec(ctx, `UPDATE usage_org_group_hourly SET cost = CASE WHEN bucket_time < $3 THEN $4::bigint ELSE 1 END
		WHERE org_id = $1 AND group_id = $2`, f.org.ID, group, dayB, int64(math.MaxInt64))
	require.NoError(t, err)
	// 默认 SQL 汇总和单组 Go 汇总都只能返回错误。
	for _, id := range []int64{0, group} {
		days, groups, window, err := f.repos.OrgUsageByGroup(ctx, f.org.ID, dayA, dayB.AddDate(0, 0, 1), id)
		if id == 0 {
			requireSQLUsageOverflow(t, err)
		} else {
			requireFoldUsageOverflow(t, err)
		}
		require.Nil(t, days)
		require.Nil(t, groups)
		require.Zero(t, window)
	}
}

func TestPGOrgUsageAndKeyUsageScanAllocations(t *testing.T) {
	ctx := t.Context()
	f := newPGOrgFunds(t)
	from := time.Date(2026, 8, 1, 0, 0, 0, 0, time.UTC)
	to := from.AddDate(0, 0, 30)
	require.NoError(t, f.repos.EnsureUsageEntityStatsPartitions(ctx, from, to))
	_, err := f.conn.Exec(ctx, `INSERT INTO usage_entity_stats
		(bucket_time,entity_type,entity_id,model,request_count,error_count,input_tokens,output_tokens,total_tokens,cost,updated_at)
		SELECT $1::timestamptz + d*interval '24 hours', kind, CASE kind WHEN 'org' THEN $2::bigint ELSE id END,
		       'm-'||lpad(id::text,3,'0'),2,1,3,5,8,id,now()
		FROM generate_series(0,29) d CROSS JOIN generate_series(1,100) id CROSS JOIN (VALUES ('org'),('key')) x(kind)`, from, f.org.ID)
	require.NoError(t, err)
	ids := make([]int64, 100)
	for i := range ids {
		ids[i] = int64(100 - i)
	}
	// 包含驱动、连接池和两份输出，预算仍低于任一条查询每行分配一次的成本。
	allocs := testing.AllocsPerRun(3, func() {
		days, models, err := f.repos.OrgUsageByDayAndModel(ctx, f.org.ID, from, to, "")
		require.NoError(t, err)
		keyDays, keys, err := f.repos.UserKeyUsageByDayAndKey(ctx, ids, from, to, "")
		require.NoError(t, err)
		require.Len(t, days, 30)
		require.Len(t, keyDays, 30)
		require.Len(t, models, 100)
		require.Len(t, keys, 100)
		require.LessOrEqual(t, cap(days), 4*len(days))
		require.LessOrEqual(t, cap(models), 4*len(models))
		require.LessOrEqual(t, cap(keyDays), 4*len(keyDays))
		require.LessOrEqual(t, cap(keys), 4*len(keys))
		// 扫完多批后，首批的模型名和累计值仍然有效。
		require.Equal(t, "m-001", models[0].Model)
		require.Equal(t, int64(30), models[0].Cost)
		require.Equal(t, models[0].OrgUsageMeasures, keys[0].OrgUsageMeasures)
	})
	require.Less(t, allocs, float64(30*100))
}
