// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package repository_test

// group_price_override_repo_pg_test.go：分组级价格覆盖持久面的真实 PG 验收
// （spec group-price-override §7.2/§12.1 repository 行）：CRUD roundtrip、唯一约束、
// seq 唯一、FK 级联（硬删）、ON CONFLICT 更新 mode、INNER JOIN 排序、零子行父行
// 不可见（ghost）、Count 的 EXISTS 口径、DeleteByModel 行数、Lock 互斥（channel
// 屏障 + 独立连接 lock_timeout 断言 55P03）、Replace 全事务原子（失败回滚零残留）、
// WithTx 内六方法 roundtrip。

import (
	"context"
	"errors"
	"sync"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/internal/repository"
)

// gpoGroupPriceOverrideLockNamespace 镜像 repo 内部的锁 namespace 常量
// （group_price_override_repo.go 的 groupPriceOverrideLockNamespace），只用于
// 在测试里构造**同一个键**做互斥/超时观测。
const gpoGroupPriceOverrideLockNamespace int64 = 0x4750524f00000000 // "GPRO"

// gpoRule 构造一条带单效果的规则（seq 由调用方给）。
func gpoRule(seq int, in int64) *domain.PriceVariant {
	return &domain.PriceVariant{Seq: seq, SetInputPerM: new(in)}
}

// gpoRuleFull 构造一条含全部条件与全部效果的规则（roundtrip 逐字段对拍用）。
func gpoRuleFull(seq int) *domain.PriceVariant {
	return &domain.PriceVariant{
		Seq:                  seq,
		ServiceTier:          new("priority"),
		CtxMin:               new(int64(100)),
		CtxMax:               new(int64(200)),
		TimeStart:            new("09:00"),
		TimeEnd:              new("17:00"),
		DowMask:              new(62),
		MultBP:               new(8000),
		SetInputPerM:         new(int64(11)),
		SetOutputPerM:        new(int64(12)),
		SetCacheReadPerM:     new(int64(13)),
		SetCacheCreationPerM: new(int64(14)),
		SetPricePerCall:      new(int64(15)),
		SetImgInTokPerM:      new(int64(16)),
		SetImgOutTokPerM:     new(int64(17)),
		SetPricePerImage:     new(int64(18)),
	}
}

// requireGPOEqual 对覆盖做逐字段比较（Rules 按 seq 序逐字段；规则 Model 由 DB
// 读面回填父行 model，故 want 里不需要填）。
func requireGPOEqual(t *testing.T, want, got *domain.GroupPriceOverride) {
	t.Helper()
	require.NotNil(t, got)
	require.Equal(t, want.GroupID, got.GroupID)
	require.Equal(t, want.Model, got.Model)
	require.Equal(t, want.Mode, got.Mode)
	require.Len(t, got.Rules, len(want.Rules))
	for i := range want.Rules {
		w := want.Rules[i]
		g := got.Rules[i]
		require.Equal(t, got.Model, g.Model, "规则 Model 必须回填父行 model")
		require.Equal(t, w.Seq, g.Seq)
		require.Equal(t, w.ServiceTier, g.ServiceTier)
		require.Equal(t, w.CtxMin, g.CtxMin)
		require.Equal(t, w.CtxMax, g.CtxMax)
		require.Equal(t, w.TimeStart, g.TimeStart)
		require.Equal(t, w.TimeEnd, g.TimeEnd)
		require.Equal(t, w.DowMask, g.DowMask)
		require.Equal(t, w.MultBP, g.MultBP)
		require.Equal(t, w.SetInputPerM, g.SetInputPerM)
		require.Equal(t, w.SetOutputPerM, g.SetOutputPerM)
		require.Equal(t, w.SetCacheReadPerM, g.SetCacheReadPerM)
		require.Equal(t, w.SetCacheCreationPerM, g.SetCacheCreationPerM)
		require.Equal(t, w.SetPricePerCall, g.SetPricePerCall)
		require.Equal(t, w.SetImgInTokPerM, g.SetImgInTokPerM)
		require.Equal(t, w.SetImgOutTokPerM, g.SetImgOutTokPerM)
		require.Equal(t, w.SetPricePerImage, g.SetPricePerImage)
		// I1 契约：Replace 同事务回读 ⇒ 回显规则带持久化时间戳（非零），与随后
		// Get 的真值一致。这里要求读面必然非零；相等性由 echo 用例逐字段断言。
		require.False(t, g.CreatedAt.IsZero(), "规则回显必须带持久化 created_at（I1）")
		require.False(t, g.UpdatedAt.IsZero(), "规则回显必须带持久化 updated_at（I1）")
	}
}

// TestPGGroupPriceOverrideReplaceEchoesPersistedTimestamps P3 审 I1：Replace 的
// **返回对象**（管理面 PUT 响应回显源）必须携带持久化 created_at/updated_at，且与
// 随后 GET 的持久化真值逐字段相等（Mode/Seq/规则效果/时间戳）。
func TestPGGroupPriceOverrideReplaceEchoesPersistedTimestamps(t *testing.T) {
	repos := newPGReposShared(t)
	ctx := context.Background()
	g := seedPGGroup(t, repos, "gpo-echo-g")

	rules := []*domain.PriceVariant{gpoRule(1, 11), gpoRule(2, 22)}
	echo := replaceViaTx(t, repos, g.ID, "m-echo", new(domain.PriceModeCall), rules)
	require.NotNil(t, echo)
	require.Len(t, echo.Rules, len(rules))
	for i := range echo.Rules {
		require.False(t, echo.Rules[i].CreatedAt.IsZero(), "PUT 回显规则 %d created_at 不得为零值", i)
		require.False(t, echo.Rules[i].UpdatedAt.IsZero(), "PUT 回显规则 %d updated_at 不得为零值", i)
	}

	got, err := repos.GetGroupPriceOverride(ctx, g.ID, "m-echo")
	require.NoError(t, err)
	require.Equal(t, echo.GroupID, got.GroupID)
	require.Equal(t, echo.Model, got.Model)
	require.Equal(t, echo.Mode, got.Mode)
	require.Len(t, got.Rules, len(echo.Rules))
	for i := range echo.Rules {
		require.Equal(t, echo.Rules[i].Seq, got.Rules[i].Seq)
		require.Equal(t, echo.Rules[i].SetInputPerM, got.Rules[i].SetInputPerM)
		require.Equal(t, echo.Rules[i].SetPricePerCall, got.Rules[i].SetPricePerCall)
		require.Equal(t, echo.Rules[i].CreatedAt, got.Rules[i].CreatedAt,
			"PUT 回显 created_at 必须等于随后 GET 的持久化真值")
		require.Equal(t, echo.Rules[i].UpdatedAt, got.Rules[i].UpdatedAt,
			"PUT 回显 updated_at 必须等于随后 GET 的持久化真值")
	}
}

// replaceViaTx 在 WithTx 里按 service 写路径顺序（Lock→Replace）落一行覆盖。
func replaceViaTx(t *testing.T, repos *repository.Repository, groupID int64, model string,
	mode *domain.PriceMode, rules []*domain.PriceVariant) *domain.GroupPriceOverride {
	t.Helper()
	var out *domain.GroupPriceOverride
	require.NoError(t, repos.WithTx(context.Background(), func(tx repository.TxStore) error {
		if err := tx.LockGroupPriceWrites(context.Background(), groupID); err != nil {
			return err
		}
		var err error
		out, err = tx.ReplaceGroupPriceOverride(context.Background(), groupID, model, mode, rules)
		return err
	}))
	return out
}

// TestPGGroupPriceOverrideCRUD 覆盖读/写 roundtrip（含全部条件/效果列与 mode）、
// Get 的 ErrNotFound、ListByGroup 的 model 序。
func TestPGGroupPriceOverrideCRUD(t *testing.T) {
	repos := newPGReposShared(t)
	ctx := context.Background()
	g1 := seedPGGroup(t, repos, "gpo-crud-g1")
	g2 := seedPGGroup(t, repos, "gpo-crud-g2")

	full := gpoRuleFull(2)
	other := gpoRule(1, 900)
	replaceViaTx(t, repos, g1.ID, "m-full", new(domain.PriceModeToken), []*domain.PriceVariant{other, full})

	got, err := repos.GetGroupPriceOverride(ctx, g1.ID, "m-full")
	require.NoError(t, err)
	requireGPOEqual(t, &domain.GroupPriceOverride{
		GroupID: g1.ID, Model: "m-full", Mode: new(domain.PriceModeToken),
		Rules: []*domain.PriceVariant{other, full},
	}, got)

	// 无覆盖 → ErrNotFound（且不得返回空结构，写面靠这个区分「无」）。
	_, err = repos.GetGroupPriceOverride(ctx, g1.ID, "m-missing")
	require.ErrorIs(t, err, repository.ErrNotFound)
	_, err = repos.GetGroupPriceOverride(ctx, g2.ID, "m-full")
	require.ErrorIs(t, err, repository.ErrNotFound)

	// ListByGroup：本组全部覆盖，按 model 升序。
	replaceViaTx(t, repos, g1.ID, "m-a", nil, []*domain.PriceVariant{gpoRule(1, 1)})
	list, err := repos.ListGroupPriceOverrides(ctx, g1.ID)
	require.NoError(t, err)
	require.Len(t, list, 2)
	require.Equal(t, "m-a", list[0].Model)
	require.Equal(t, "m-full", list[1].Model)
	require.Nil(t, list[0].Mode, "mode NULL 读成 nil")
	require.NotNil(t, list[1].Mode)

	all, err := repos.ListAllGroupPriceOverrides(ctx)
	require.NoError(t, err)
	require.Len(t, all, 2)

	// 删除（tx 版）+ 组删除清理（PricingStore 版）都幂等。
	require.NoError(t, repos.WithTx(ctx, func(tx repository.TxStore) error {
		return tx.DeleteGroupPriceOverride(ctx, g1.ID, "m-a")
	}))
	_, err = repos.GetGroupPriceOverride(ctx, g1.ID, "m-a")
	require.ErrorIs(t, err, repository.ErrNotFound)
	require.NoError(t, repos.DeleteGroupPriceOverridesByGroup(ctx, g1.ID))
	left, err := repos.ListGroupPriceOverrides(ctx, g1.ID)
	require.NoError(t, err)
	require.Empty(t, left, "组删除清理后本组覆盖清零")
	require.NoError(t, repos.DeleteGroupPriceOverridesByGroup(ctx, g1.ID), "幂等：再删一次也成功")
}

// TestPGGroupPriceOverrideUpsertReplacesRules 覆盖 ON CONFLICT 更新 mode + 子行整体
// 替换（旧 seq 不得残留）+ (group_id, model) 唯一约束。
func TestPGGroupPriceOverrideUpsertReplacesRules(t *testing.T) {
	repos := newPGReposShared(t)
	ctx := context.Background()
	g := seedPGGroup(t, repos, "gpo-upsert-g")

	replaceViaTx(t, repos, g.ID, "m", new(domain.PriceModeToken), []*domain.PriceVariant{gpoRule(1, 1), gpoRule(2, 2)})
	replaceViaTx(t, repos, g.ID, "m", new(domain.PriceModeCall), []*domain.PriceVariant{gpoRule(3, 3)})

	got, err := repos.GetGroupPriceOverride(ctx, g.ID, "m")
	require.NoError(t, err)
	require.NotNil(t, got.Mode)
	require.Equal(t, domain.PriceModeCall, *got.Mode, "ON CONFLICT DO UPDATE 更新 mode")
	require.Len(t, got.Rules, 1, "旧子行必须被整体替换")
	require.Equal(t, 3, got.Rules[0].Seq)

	// (group_id, model) 唯一约束：绕过 upsert 直接重复 INSERT 必须 23505。
	conn := pgSharedConn(t)
	_, err = conn.Exec(ctx, `INSERT INTO public.group_price_overrides (group_id, model) VALUES ($1, 'm')`, g.ID)
	requirePGCode(t, err, "23505", "同一 (group, model) 只能有一份覆盖")
}

// TestPGGroupPriceOverrideRuleSeqUnique Replace 内 seq 重复 → 唯一约束失败并整体
// 回滚（旧配置零损伤）。这是「Replace 全事务原子」的验收。
func TestPGGroupPriceOverrideRuleSeqUnique(t *testing.T) {
	repos := newPGReposShared(t)
	ctx := context.Background()
	g := seedPGGroup(t, repos, "gpo-seq-g")

	replaceViaTx(t, repos, g.ID, "m", nil, []*domain.PriceVariant{gpoRule(1, 1)})

	err := repos.WithTx(ctx, func(tx repository.TxStore) error {
		if err := tx.LockGroupPriceWrites(ctx, g.ID); err != nil {
			return err
		}
		_, err := tx.ReplaceGroupPriceOverride(ctx, g.ID, "m", nil,
			[]*domain.PriceVariant{gpoRule(7, 7), gpoRule(7, 8)})
		return err
	})
	requirePGCode(t, err, "23505", "seq 重复必须失败")

	got, err := repos.GetGroupPriceOverride(ctx, g.ID, "m")
	require.NoError(t, err)
	requireGPOEqual(t, &domain.GroupPriceOverride{GroupID: g.ID, Model: "m",
		Rules: []*domain.PriceVariant{gpoRule(1, 1)}}, got)
}

// TestPGGroupPriceOverrideReplaceFailureRollsBack 覆盖「Replace 失败回滚零残留」：
// 第二条规则违反 mult CHECK（DB 手改防御；合法写面 P3 会 400）→ 整个事务回滚，
// 新 (group, model) 不存在、旧覆盖不变。
func TestPGGroupPriceOverrideReplaceFailureRollsBack(t *testing.T) {
	repos := newPGReposShared(t)
	ctx := context.Background()
	g := seedPGGroup(t, repos, "gpo-rollback-g")

	replaceViaTx(t, repos, g.ID, "keep", nil, []*domain.PriceVariant{gpoRule(1, 1)})

	bad := &domain.PriceVariant{Seq: 1, MultBP: new(100001)} // CHECK mult_bp <= 100000
	err := repos.WithTx(ctx, func(tx repository.TxStore) error {
		if err := tx.LockGroupPriceWrites(ctx, g.ID); err != nil {
			return err
		}
		if _, err := tx.ReplaceGroupPriceOverride(ctx, g.ID, "new", nil, []*domain.PriceVariant{gpoRule(1, 5)}); err != nil {
			return err
		}
		_, err := tx.ReplaceGroupPriceOverride(ctx, g.ID, "bad", nil, []*domain.PriceVariant{bad})
		return err
	})
	requirePGCode(t, err, "23514", "mult_bp 越界由 CHECK 兜底")

	// 同事务内先写入的 "new" 也必须回滚（零残留）。
	for _, model := range []string{"new", "bad"} {
		_, err := repos.GetGroupPriceOverride(ctx, g.ID, model)
		require.ErrorIs(t, err, repository.ErrNotFound, "失败事务整体回滚：%s 零残留", model)
	}
	got, err := repos.GetGroupPriceOverride(ctx, g.ID, "keep")
	require.NoError(t, err)
	requireGPOEqual(t, &domain.GroupPriceOverride{GroupID: g.ID, Model: "keep",
		Rules: []*domain.PriceVariant{gpoRule(1, 1)}}, got)
}

// TestPGGroupPriceOverrideGhostParentInvisible 覆盖「零子行父行不可见」（spec §4.6/
// §7.2）：绕过写面直接插父行（DB 手改）→ 装载/列表/单查/Count 都不看见它。
func TestPGGroupPriceOverrideGhostParentInvisible(t *testing.T) {
	repos := newPGReposShared(t)
	ctx := context.Background()
	g := seedPGGroup(t, repos, "gpo-ghost-g")
	replaceViaTx(t, repos, g.ID, "real", nil, []*domain.PriceVariant{gpoRule(1, 1)})

	conn := pgSharedConn(t)
	_, err := conn.Exec(ctx, `INSERT INTO public.group_price_overrides (group_id, model, mode) VALUES ($1, 'ghost', 'token')`, g.ID)
	require.NoError(t, err, "非法写面数据（DB 手改）可插入父行")

	all, err := repos.ListAllGroupPriceOverrides(ctx)
	require.NoError(t, err)
	require.Len(t, all, 1, "INNER JOIN：ghost 父行不进装载视图")
	require.Equal(t, "real", all[0].Model)

	_, err = repos.GetGroupPriceOverride(ctx, g.ID, "ghost")
	require.ErrorIs(t, err, repository.ErrNotFound, "单查同样看不见零子行父行")

	list, err := repos.ListGroupPriceOverrides(ctx, g.ID)
	require.NoError(t, err)
	require.Len(t, list, 1)

	models, rules, err := repos.CountGroupPriceOverrides(ctx, g.ID)
	require.NoError(t, err)
	require.Equal(t, int64(1), models, "Count models 用 EXISTS 口径：ghost 父行不计")
	require.Equal(t, int64(1), rules)

	// 反向对照：给 ghost 父行补一条子行后立刻可见（证明不可见性来自 JOIN 而非数据没落）。
	_, err = conn.Exec(ctx, `INSERT INTO public.group_price_override_rules (override_id, seq, set_input_per_m)
		SELECT id, 1, 42 FROM public.group_price_overrides WHERE group_id=$1 AND model='ghost'`, g.ID)
	require.NoError(t, err)
	got, err := repos.GetGroupPriceOverride(ctx, g.ID, "ghost")
	require.NoError(t, err)
	require.Len(t, got.Rules, 1)
	models, _, err = repos.CountGroupPriceOverrides(ctx, g.ID)
	require.NoError(t, err)
	require.Equal(t, int64(2), models)
}

// TestPGGroupPriceOverrideOrdering 覆盖 INNER JOIN 列表排序：ListAll 全局按
// (group_id, model) 升序、每覆盖内 Rules 按 seq 升序（与插入顺序无关）。
func TestPGGroupPriceOverrideOrdering(t *testing.T) {
	repos := newPGReposShared(t)
	ctx := context.Background()
	g1 := seedPGGroup(t, repos, "gpo-order-g1")
	g2 := seedPGGroup(t, repos, "gpo-order-g2")

	// seq 故意乱序传入（写面 P3 要求升序，但 repo 按 ORDER BY 返回，不依赖入参序）。
	replaceViaTx(t, repos, g2.ID, "b", nil, []*domain.PriceVariant{gpoRule(9, 9), gpoRule(2, 2), gpoRule(5, 5)})
	replaceViaTx(t, repos, g2.ID, "a", nil, []*domain.PriceVariant{gpoRule(1, 1)})
	replaceViaTx(t, repos, g1.ID, "z", nil, []*domain.PriceVariant{gpoRule(1, 1)})

	all, err := repos.ListAllGroupPriceOverrides(ctx)
	require.NoError(t, err)
	require.Len(t, all, 3)
	require.Equal(t, []int64{g1.ID, g2.ID, g2.ID}, []int64{all[0].GroupID, all[1].GroupID, all[2].GroupID})
	require.Equal(t, "z", all[0].Model)
	require.Equal(t, "a", all[1].Model)
	require.Equal(t, "b", all[2].Model)
	require.Equal(t, []int{2, 5, 9}, []int{all[2].Rules[0].Seq, all[2].Rules[1].Seq, all[2].Rules[2].Seq},
		"Rules 按 seq 升序返回（首中即停依赖全序）")
}

// TestPGGroupPriceOverrideDeleteByModel 覆盖 DeletePriceEntry 级联删除的行数与
// 只删命中模型（返回父行数供 service 记日志）。
func TestPGGroupPriceOverrideDeleteByModel(t *testing.T) {
	repos := newPGReposShared(t)
	ctx := context.Background()
	g1 := seedPGGroup(t, repos, "gpo-delmodel-g1")
	g2 := seedPGGroup(t, repos, "gpo-delmodel-g2")
	replaceViaTx(t, repos, g1.ID, "m", nil, []*domain.PriceVariant{gpoRule(1, 1)})
	replaceViaTx(t, repos, g2.ID, "m", nil, []*domain.PriceVariant{gpoRule(1, 1)})
	replaceViaTx(t, repos, g1.ID, "other", nil, []*domain.PriceVariant{gpoRule(1, 1)})

	n, err := repos.DeleteGroupPriceOverridesByModel(ctx, "m")
	require.NoError(t, err)
	require.Equal(t, int64(2), n, "两个组各删一行父行")
	n, err = repos.DeleteGroupPriceOverridesByModel(ctx, "m")
	require.NoError(t, err)
	require.Zero(t, n, "幂等：再删 0 行")

	_, err = repos.GetGroupPriceOverride(ctx, g2.ID, "m")
	require.ErrorIs(t, err, repository.ErrNotFound)
	got, err := repos.GetGroupPriceOverride(ctx, g1.ID, "other")
	require.NoError(t, err)
	require.Equal(t, "other", got.Model)
}

// TestPGGroupPriceOverrideGroupCascade 覆盖硬删组时 FK ON DELETE CASCADE 清覆盖行
// （软删不触发，故 service 另有显式清理——本用例只验 DB 兜底）。
func TestPGGroupPriceOverrideGroupCascade(t *testing.T) {
	repos := newPGReposShared(t)
	ctx := context.Background()
	g := seedPGGroup(t, repos, "gpo-cascade-g")
	replaceViaTx(t, repos, g.ID, "m", nil, []*domain.PriceVariant{gpoRule(1, 1), gpoRule(2, 2)})

	conn := pgSharedConn(t)
	_, err := conn.Exec(ctx, `DELETE FROM public."groups" WHERE id = $1`, g.ID)
	require.NoError(t, err)

	all, err := repos.ListAllGroupPriceOverrides(ctx)
	require.NoError(t, err)
	require.Empty(t, all, "组硬删 → 父行级联删 → 装载视图为空")
	var parents, rules int64
	require.NoError(t, conn.QueryRow(ctx, `SELECT count(*) FROM public.group_price_overrides`).Scan(&parents))
	require.NoError(t, conn.QueryRow(ctx, `SELECT count(*) FROM public.group_price_override_rules`).Scan(&rules))
	require.Zero(t, parents)
	require.Zero(t, rules, "子行随父行 ON DELETE CASCADE 一起消失")
}

// TestPGGroupPriceOverrideLockTimeout 覆盖 LockGroupPriceWrites 的互斥：事务 A 持锁
// （channel 屏障观测）→ 独立等待连接上的加锁在 300ms lock_timeout 下确定性失败，
// SQLSTATE 55P03（不真等 5s；先例 pg_ext_transfer_interleave_test.go:240）。
// A 释放后同键加锁必须重新成功（锁确实在事务结束时释放）。
func TestPGGroupPriceOverrideLockTimeout(t *testing.T) {
	repos := newPGReposShared(t)
	ctx := context.Background()
	g := seedPGGroup(t, repos, "gpo-locktimeout-g")

	locked := make(chan struct{})
	release := make(chan struct{})
	var wg sync.WaitGroup
	var firstErr error
	wg.Go(func() {
		firstErr = repos.WithTx(ctx, func(tx repository.TxStore) error {
			if err := tx.LockGroupPriceWrites(ctx, g.ID); err != nil {
				return err
			}
			close(locked)
			<-release
			return nil
		})
	})
	<-locked // A 已持 advisory xact lock（持锁到事务结束）

	conn := pgSharedConn(t)
	_, err := conn.Exec(ctx, "SET lock_timeout='300ms'")
	require.NoError(t, err)
	tx, err := conn.Begin(ctx)
	require.NoError(t, err)
	_, err = tx.Exec(ctx, `SELECT pg_advisory_xact_lock($1)`, gpoGroupPriceOverrideLockNamespace^g.ID)
	requirePGCode(t, err, "55P03", "持锁期间同键加锁必须超时（lock_timeout 生效）")
	require.NoError(t, tx.Rollback(ctx))

	close(release)
	wg.Wait()
	require.NoError(t, firstErr, "持锁事务正常提交")

	// 锁在事务结束时自动释放：同键加锁立即成功。
	require.NoError(t, repos.WithTx(ctx, func(tx repository.TxStore) error {
		return tx.LockGroupPriceWrites(ctx, g.ID)
	}))
}

// TestPGGroupPriceOverrideTxRoundtrip 覆盖 WithTx 内六方法 roundtrip：Lock → Get
// (ErrNotFound) → Count(0,0) → Replace → Get(tx 读回) → Delete；并验证提交后
// 主视图一致、回滚则整体丢弃。
func TestPGGroupPriceOverrideTxRoundtrip(t *testing.T) {
	repos := newPGReposShared(t)
	ctx := context.Background()
	g := seedPGGroup(t, repos, "gpo-tx-g")

	require.NoError(t, repos.WithTx(ctx, func(tx repository.TxStore) error {
		require.NoError(t, tx.LockGroupPriceWrites(ctx, g.ID))

		_, err := tx.GetGroupPriceOverride(ctx, g.ID, "m")
		require.ErrorIs(t, err, repository.ErrNotFound, "锁后无现有覆盖")

		models, rules, err := tx.CountGroupPriceOverrides(ctx, g.ID)
		require.NoError(t, err)
		require.Zero(t, models)
		require.Zero(t, rules)

		replaced, err := tx.ReplaceGroupPriceOverride(ctx, g.ID, "m", new(domain.PriceModeImage),
			[]*domain.PriceVariant{{Seq: 1, SetPricePerImage: new(int64(5400))}})
		require.NoError(t, err)
		require.Equal(t, "m", replaced.Model)

		cur, err := tx.GetGroupPriceOverride(ctx, g.ID, "m")
		require.NoError(t, err)
		require.Len(t, cur.Rules, 1, "同一事务内读回刚替换的规则")

		models, rules, err = tx.CountGroupPriceOverrides(ctx, g.ID)
		require.NoError(t, err)
		require.Equal(t, int64(1), models)
		require.Equal(t, int64(1), rules)
		return nil
	}))

	got, err := repos.GetGroupPriceOverride(ctx, g.ID, "m")
	require.NoError(t, err)
	require.Len(t, got.Rules, 1)
	require.NotNil(t, got.Mode)
	require.Equal(t, domain.PriceModeImage, *got.Mode)

	// tx 版 Delete + 回滚：删除在回滚后必须"复活"。
	sentinel := errors.New("rollback")
	err = repos.WithTx(ctx, func(tx repository.TxStore) error {
		if err := tx.DeleteGroupPriceOverride(ctx, g.ID, "m"); err != nil {
			return err
		}
		if _, err := tx.GetGroupPriceOverride(ctx, g.ID, "m"); !errors.Is(err, repository.ErrNotFound) {
			return errors.New("事务内删除后应不可见")
		}
		return sentinel
	})
	require.ErrorIs(t, err, sentinel)
	if _, err := repos.GetGroupPriceOverride(ctx, g.ID, "m"); err != nil {
		t.Fatalf("回滚后覆盖必须恢复: %v", err)
	}

	// 提交删除。
	require.NoError(t, repos.WithTx(ctx, func(tx repository.TxStore) error {
		return tx.DeleteGroupPriceOverride(ctx, g.ID, "m")
	}))
	_, err = repos.GetGroupPriceOverride(ctx, g.ID, "m")
	require.ErrorIs(t, err, repository.ErrNotFound)
}

// TestPGGroupPriceOverrideListAllMatchesCount 微断言：ListAll/ListByGroup 返回的
// 装载视图与 Count 的 EXISTS 口径一致（防止有人把 INNER JOIN 改成 LEFT JOIN 并在
// Go 侧过滤）。
func TestPGGroupPriceOverrideListAllMatchesCount(t *testing.T) {
	repos := newPGReposShared(t)
	ctx := context.Background()
	g := seedPGGroup(t, repos, "gpo-count-g")
	replaceViaTx(t, repos, g.ID, "a", nil, []*domain.PriceVariant{gpoRule(1, 1), gpoRule(2, 2)})
	replaceViaTx(t, repos, g.ID, "b", nil, []*domain.PriceVariant{gpoRule(1, 1)})

	conn := pgSharedConn(t)
	_, err := conn.Exec(ctx, `INSERT INTO public.group_price_overrides (group_id, model) VALUES ($1, 'ghost')`, g.ID)
	require.NoError(t, err)

	models, rules, err := repos.CountGroupPriceOverrides(ctx, g.ID)
	require.NoError(t, err)
	require.Equal(t, int64(2), models)
	require.Equal(t, int64(3), rules)

	list, err := repos.ListGroupPriceOverrides(ctx, g.ID)
	require.NoError(t, err)
	var total int
	for _, ov := range list {
		total += len(ov.Rules)
	}
	require.Equal(t, rules, int64(total), "列表规则总数与 Count rules 同口径")
}

// requirePGCode 断言 err 链里有 *pgconn.PgError 且 SQLSTATE 恰为 want。
func requirePGCode(t *testing.T, err error, want, msgAndArgs string) {
	t.Helper()
	require.Error(t, err, msgAndArgs)
	var pgErr *pgconn.PgError
	require.ErrorAs(t, err, &pgErr, "%s: 必须是 PG 错误（%s）", msgAndArgs, want)
	require.Equal(t, want, pgErr.Code, msgAndArgs)
}
