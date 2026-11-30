// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package service

// group_price_write_test.go：分组级价格覆盖 service 写面/读面的验收（spec
// group-price-override §4.5 r4 判定顺序与校验矩阵、§7.3 方法、§7.4 级联、§8.3
// 失效、§12.1 service 行）。
//
// 覆盖：
//   - 判定顺序 ①–⑤ 全矩阵（表驱动：404/400/短路删除/④a mode 归一/④b–④g 自立价/
//     ⑤b 每模型规则数）；
//   - ⑤a 上限 after 公式（模型数 / 规则数边界；cur==nil 与 cur!=nil 两条路径）；
//   - 写事务先锁（Lock 顺序观测）；删除短路同路径；
//   - 读面 Mode 投影（单查 DB 权威 / 列表单快照）；
//   - 失效（A7）：覆盖写后本实例解析立即生效、成本面不受影响、RequestCompile=0、
//     reload ctx detach（已取消 ctx 仍重载）；
//   - 级联（§7.4）：DeletePriceEntry 同事务删覆盖；DeleteGroup/DeleteGroupsBatch
//     顺序 key → 覆盖 → 软删组、每步失败即返回、重试收敛。
//
// 测试纪律：只用 require、无 t.Parallel、无 time.Sleep。

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/internal/repository"
	"github.com/is7qin/c3api/pkg/logx"
)

// gpoWriteFixture 写面测试夹具：gpFake 的基础价表 + 一个活跃组（id 由 fake 分配）。
func gpoWriteFixture(t *testing.T) (*fakeStore, *Service, int64) {
	t.Helper()
	fs := gpFake(t)
	svc := gpSvc(t, fs, nil)
	g, err := fs.CreateGroup(context.Background(), &domain.Group{Name: "gpo-write"})
	require.NoError(t, err)
	return fs, svc, g.ID
}

// gpoTokenMode / gpoTokenRule 自立价 token 的合法 mode + 完整无条件规则。
func gpoTokenMode() *domain.PriceMode { return new(domain.PriceModeToken) }

func gpoTokenRule(seq int, in, out int64) *domain.PriceVariant {
	return &domain.PriceVariant{Seq: seq, SetInputPerM: new(in), SetOutputPerM: new(out)}
}

// gpoStored 读「库内」覆盖（fake 值语义：返回副本）。
func gpoStored(t *testing.T, fs *fakeStore, groupID int64, model string) *domain.GroupPriceOverride {
	t.Helper()
	ov, err := fs.GetGroupPriceOverride(context.Background(), groupID, model)
	require.NoError(t, err)
	return ov
}

// gpoNoStored 断言「库内」无该覆盖。
func gpoNoStored(t *testing.T, fs *fakeStore, groupID int64, model string) {
	t.Helper()
	_, err := fs.GetGroupPriceOverride(context.Background(), groupID, model)
	require.ErrorIs(t, err, repository.ErrNotFound)
}

// TestGroupPriceOverrideValidationMatrix 钉住 §4.5 r4 判定顺序与校验矩阵全分支。
func TestGroupPriceOverrideValidationMatrix(t *testing.T) {
	ctx := context.Background()

	type testCase struct {
		name      string
		model     string
		mode      *domain.PriceMode
		rules     []*domain.PriceVariant
		wantErr   error
		wantModel string // 成功路径：期望库内 Model（空 = 不检查）
	}
	cases := []testCase{
		// ④a：基底存在且 mode 非空 ⇒ 不报错，写库归一 mode=NULL（§4.4.8）。
		{name: "base_present_mode_normalized", model: "gp-base", mode: gpoTokenMode(),
			rules: []*domain.PriceVariant{{Seq: 1, SetInputPerM: new(int64(42))}}, wantModel: "gp-base"},
		// 基底存在 + mult_bp（对已定价分量乘算，语义正常）。
		{name: "base_present_mult_ok", model: "gp-base", mode: nil,
			rules: []*domain.PriceVariant{{Seq: 1, MultBP: new(8000)}}, wantModel: "gp-base"},
		// ② rules==[] ⇒ 短路删除；base 缺失模型删除也必须 200（不经 ④b）。
		{name: "rules_empty_deletes_base_absent", model: "gp-absent-model", mode: nil,
			rules: []*domain.PriceVariant{}},
		// ③a 无效果 / mult 越界 / ③b seq。
		{name: "no_effect", model: "gp-base", mode: nil,
			rules: []*domain.PriceVariant{{Seq: 1}}, wantErr: ErrInvalidInput},
		{name: "mult_out_of_range", model: "gp-base", mode: nil,
			rules: []*domain.PriceVariant{{Seq: 1, MultBP: new(100001)}}, wantErr: ErrInvalidInput},
		{name: "seq_zero", model: "gp-base", mode: nil,
			rules: []*domain.PriceVariant{{Seq: 0, SetInputPerM: new(int64(1))}}, wantErr: ErrInvalidInput},
		{name: "seq_duplicate", model: "gp-base", mode: nil,
			rules: []*domain.PriceVariant{
				{Seq: 2, SetInputPerM: new(int64(1))},
				{Seq: 2, SetOutputPerM: new(int64(1))},
			}, wantErr: ErrInvalidInput},
		{name: "null_rule", model: "gp-base", mode: nil,
			rules: []*domain.PriceVariant{nil}, wantErr: ErrInvalidInput},
		// ⑤b 每模型 ≤16（纯内存）。
		{name: "too_many_rules", model: "gp-base", mode: nil,
			rules: gpoManyRules(domain.GroupPriceMaxRulesPerModel + 1), wantErr: ErrInvalidInput},
		// ④b 自立价：无基底且 mode 空/非法。
		{name: "standalone_no_mode", model: "gp-absent-model", mode: nil,
			rules: []*domain.PriceVariant{gpoTokenRule(1, 1, 2)}, wantErr: ErrInvalidInput},
		{name: "standalone_invalid_mode", model: "gp-absent-model", mode: new(domain.PriceMode("bogus")),
			rules: []*domain.PriceVariant{gpoTokenRule(1, 1, 2)}, wantErr: ErrInvalidInput},
		// ④c/④g 无条件规则数 ≠ 1。
		{name: "standalone_no_unconditional", model: "gp-absent-model", mode: gpoTokenMode(),
			rules:   []*domain.PriceVariant{{Seq: 1, ServiceTier: new("priority"), SetInputPerM: new(int64(1)), SetOutputPerM: new(int64(2))}},
			wantErr: ErrInvalidInput},
		{name: "standalone_two_unconditional", model: "gp-absent-model", mode: gpoTokenMode(),
			rules:   []*domain.PriceVariant{gpoTokenRule(1, 1, 2), gpoTokenRule(2, 3, 4)},
			wantErr: ErrInvalidInput},
		// ④d 无条件规则必须 seq 最大（排最后）。
		{name: "standalone_unconditional_not_last", model: "gp-absent-model", mode: gpoTokenMode(),
			rules: []*domain.PriceVariant{
				gpoTokenRule(1, 1, 2),
				{Seq: 2, ServiceTier: new("priority"), SetInputPerM: new(int64(9))},
			}, wantErr: ErrInvalidInput},
		// ④f 无条件规则不得带 mult_bp。
		{name: "standalone_unconditional_mult", model: "gp-absent-model", mode: gpoTokenMode(),
			rules:   []*domain.PriceVariant{{Seq: 1, MultBP: new(8000), SetInputPerM: new(int64(1)), SetOutputPerM: new(int64(2))}},
			wantErr: ErrInvalidInput},
		// ④e 完整无条件规则（按 mode 三分量）。
		{name: "standalone_token_incomplete", model: "gp-absent-model", mode: gpoTokenMode(),
			rules: []*domain.PriceVariant{{Seq: 1, SetInputPerM: new(int64(1))}}, wantErr: ErrInvalidInput},
		{name: "standalone_call_incomplete", model: "gp-absent-model", mode: new(domain.PriceModeCall),
			rules: []*domain.PriceVariant{{Seq: 1, SetInputPerM: new(int64(1))}}, wantErr: ErrInvalidInput},
		{name: "standalone_image_incomplete", model: "gp-absent-model", mode: new(domain.PriceModeImage),
			rules: []*domain.PriceVariant{gpoTokenRule(1, 1, 2)}, wantErr: ErrInvalidInput},
		// 合法自立价：mode + 完整无条件规则（排最后）+ 稀疏条件规则叠加（④h）。
		{name: "standalone_token_with_conditional", model: "gp-absent-model", mode: gpoTokenMode(),
			rules: []*domain.PriceVariant{
				{Seq: 1, ServiceTier: new("priority"), SetInputPerM: new(int64(9))},
				gpoTokenRule(2, 1, 2),
			}, wantModel: "gp-absent-model"},
		{name: "standalone_call_ok", model: "gp-absent-call", mode: new(domain.PriceModeCall),
			rules: []*domain.PriceVariant{{Seq: 1, SetPricePerCall: new(int64(7))}}, wantModel: "gp-absent-call"},
		{name: "standalone_image_ok", model: "gp-absent-image", mode: new(domain.PriceModeImage),
			rules: []*domain.PriceVariant{{Seq: 1, SetPricePerImage: new(int64(7))}}, wantModel: "gp-absent-image"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fs, svc, gid := gpoWriteFixture(t)
			_, err := svc.ReplaceGroupPriceOverride(ctx, gid, tc.model, tc.mode, tc.rules)
			if tc.wantErr != nil {
				require.ErrorIs(t, err, tc.wantErr)
				gpoNoStored(t, fs, gid, tc.model)
				return
			}
			require.NoError(t, err)
			if len(tc.rules) == 0 {
				gpoNoStored(t, fs, gid, tc.model)
				return
			}
			stored := gpoStored(t, fs, gid, tc.model)
			require.Equal(t, tc.wantModel, stored.Model)
			// ④a：基底存在 ⇒ 库内 mode 归一 NULL；基底缺失 ⇒ 保留传入 mode。
			_, baseErr := fs.GetPriceEntry(ctx, tc.model)
			if baseErr == nil {
				require.Nil(t, stored.Mode, "基底存在时 mode 必须归一为 NULL")
			} else {
				require.NotNil(t, stored.Mode, "自立价必须保留 mode")
			}
			// Rules 按 Seq 升序（首中即停语义依赖）。
			for i := 1; i < len(stored.Rules); i++ {
				require.Less(t, stored.Rules[i-1].Seq, stored.Rules[i].Seq)
			}
		})
	}

	t.Run("group_missing_404", func(t *testing.T) {
		_, svc, _ := gpoWriteFixture(t)
		_, err := svc.ReplaceGroupPriceOverride(ctx, 9999, "gp-base", nil,
			[]*domain.PriceVariant{{Seq: 1, MultBP: new(8000)}})
		require.ErrorIs(t, err, ErrNotFound)
	})
	t.Run("group_soft_deleted_404", func(t *testing.T) {
		fs, svc, gid := gpoWriteFixture(t)
		now := gpAt()
		fs.groups[gid].DeletedAt = &now
		_, err := svc.ReplaceGroupPriceOverride(ctx, gid, "gp-base", nil,
			[]*domain.PriceVariant{{Seq: 1, MultBP: new(8000)}})
		require.ErrorIs(t, err, ErrNotFound)
	})
	t.Run("empty_model_400", func(t *testing.T) {
		_, svc, gid := gpoWriteFixture(t)
		_, err := svc.ReplaceGroupPriceOverride(ctx, gid, "", nil,
			[]*domain.PriceVariant{{Seq: 1, MultBP: new(8000)}})
		require.ErrorIs(t, err, ErrInvalidInput)
	})
}

// gpoManyRules 构造 n 条互异 seq 的规则（⑤b 上限用例）。
func gpoManyRules(n int) []*domain.PriceVariant {
	out := make([]*domain.PriceVariant, 0, n)
	for i := 1; i <= n; i++ {
		out = append(out, &domain.PriceVariant{Seq: i, SetInputPerM: new(int64(i))})
	}
	return out
}

// TestGroupPriceOverrideModelLimit ⑤a 模型数上限（after 公式，cur==nil 路径）：
// 499 → 新增第 500 个允许；第 501 个 400 且事务回滚零残留；替换既有模型不涨计数。
func TestGroupPriceOverrideModelLimit(t *testing.T) {
	ctx := context.Background()
	fs, svc, gid := gpoWriteFixture(t)
	for i := 0; i < domain.GroupPriceMaxModelsPerGroup-1; i++ {
		fs.setGroupPriceOverride(&domain.GroupPriceOverride{
			GroupID: gid, Model: fmt.Sprintf("gpo-lim-%03d", i),
			Rules: []*domain.PriceVariant{{Seq: 1, SetInputPerM: new(int64(1))}},
		})
	}
	// cur==nil + models=499 ⇒ afterModels=500 = 上限（允许）。
	_, err := svc.ReplaceGroupPriceOverride(ctx, gid, "gpo-lim-new-a", gpoTokenMode(),
		[]*domain.PriceVariant{gpoTokenRule(1, 10, 20)})
	require.NoError(t, err)

	// cur==nil + models=500 ⇒ afterModels=501 > 上限（400；事务回滚，零残留）。
	_, err = svc.ReplaceGroupPriceOverride(ctx, gid, "gpo-lim-new-b", gpoTokenMode(),
		[]*domain.PriceVariant{gpoTokenRule(1, 10, 20)})
	require.ErrorIs(t, err, ErrInvalidInput)
	gpoNoStored(t, fs, gid, "gpo-lim-new-b")

	// cur!=nil（替换既有模型）⇒ afterModels 不涨，仍允许。
	_, err = svc.ReplaceGroupPriceOverride(ctx, gid, "gpo-lim-000", gpoTokenMode(),
		[]*domain.PriceVariant{gpoTokenRule(1, 11, 21)})
	require.NoError(t, err)

	rows, err := fs.ListGroupPriceOverrides(ctx, gid)
	require.NoError(t, err)
	require.Len(t, rows, domain.GroupPriceMaxModelsPerGroup)
}

// TestGroupPriceOverrideRuleLimit ⑤a 规则总数上限（after 公式，curRules 扣除）：
// 已有 125 模型 × 16 规则 = 2000；替换既有 16 条规则允许；新增模型触顶 400。
func TestGroupPriceOverrideRuleLimit(t *testing.T) {
	ctx := context.Background()
	fs, svc, gid := gpoWriteFixture(t)
	const models = 125
	const perModel = domain.GroupPriceMaxRulesPerModel
	entries := make([]*domain.PriceEntry, 0, models)
	for i := 0; i < models; i++ {
		model := fmt.Sprintf("gpo-rule-%03d", i)
		entries = append(entries, &domain.PriceEntry{Model: model, Mode: domain.PriceModeToken,
			InputPerM: new(int64(1)), OutputPerM: new(int64(2)), Source: domain.PricingSourceManual})
		rules := make([]*domain.PriceVariant, 0, perModel)
		for j := 1; j <= perModel; j++ {
			rules = append(rules, &domain.PriceVariant{Seq: j, SetInputPerM: new(int64(j))})
		}
		fs.setGroupPriceOverride(&domain.GroupPriceOverride{GroupID: gid, Model: model, Rules: rules})
	}
	_, err := fs.UpsertPriceEntriesFromLiteLLM(ctx, entries)
	require.NoError(t, err)
	require.NoError(t, svc.ReloadPricingCtx(ctx))

	// afterRules = 2000 - 16 + 16 = 2000 = 上限（允许）；afterModels 不变。
	newRules := make([]*domain.PriceVariant, 0, perModel)
	for j := 1; j <= perModel; j++ {
		newRules = append(newRules, &domain.PriceVariant{Seq: j, SetOutputPerM: new(int64(j))})
	}
	_, err = svc.ReplaceGroupPriceOverride(ctx, gid, "gpo-rule-000", nil, newRules)
	require.NoError(t, err)

	// 新增模型 1 条规则 ⇒ afterRules=2001 > 上限 → 400（模型数未超）。
	_, err = svc.ReplaceGroupPriceOverride(ctx, gid, "gpo-rule-new", nil,
		[]*domain.PriceVariant{{Seq: 1, SetInputPerM: new(int64(1))}})
	require.ErrorIs(t, err, ErrInvalidInput)
	gpoNoStored(t, fs, gid, "gpo-rule-new")
}

// TestGroupPriceOverrideWriteLocksFirst 写路径（替换与删除）必须在事务内**按序**执行：
// 先取 advisory 组锁，再 Get(当前) → Count(上限) → Replace（替换路径），或
// Lock → Delete（删除路径）。fakeTx 记录调用序，WithTx 回写到 store。
func TestGroupPriceOverrideWriteLocksFirst(t *testing.T) {
	ctx := context.Background()
	fs, svc, gid := gpoWriteFixture(t)

	_, err := svc.ReplaceGroupPriceOverride(ctx, gid, "gp-base", nil,
		[]*domain.PriceVariant{{Seq: 1, MultBP: new(8000)}})
	require.NoError(t, err)
	require.Equal(t, []int64{gid}, fs.groupPriceLockOrder, "替换路径必须加组锁")
	require.Equal(t, []string{groupPriceCallLock, groupPriceCallGet, groupPriceCallCount, groupPriceCallReplace},
		fs.groupPriceCallOrder, "替换路径事务内序必须是 lock → get → count → replace（spec §4.5）")

	// rules:[] 删除路径同样走 WithTx{Lock → Delete}，且不读基底/不计数。
	fs.groupPriceCallOrder = nil
	_, err = svc.ReplaceGroupPriceOverride(ctx, gid, "gp-base", nil, []*domain.PriceVariant{})
	require.NoError(t, err)
	require.Equal(t, []int64{gid, gid}, fs.groupPriceLockOrder, "删除路径必须加组锁")
	require.Equal(t, []string{groupPriceCallLock, groupPriceCallDelete}, fs.groupPriceCallOrder,
		"rules:[] 删除路径事务内序必须是 lock → delete（不 get/count）")

	// 显式 DELETE 端点同路径。
	fs.groupPriceCallOrder = nil
	require.NoError(t, svc.DeleteGroupPriceOverride(ctx, gid, "gp-call"))
	require.Equal(t, []int64{gid, gid, gid}, fs.groupPriceLockOrder)
	require.Equal(t, []string{groupPriceCallLock, groupPriceCallDelete}, fs.groupPriceCallOrder,
		"显式 DELETE 事务内序必须是 lock → delete")
}

// TestGroupPriceOverrideEmptyRulesSkipsBaseRead rules:[] 短路（spec §4.5 ②）：
// 不读全局基底、不受基底存储错误影响（fake 注入 GetPriceEntry 普通错误仍 200 删除）；
// 非空规则的反证会撞同一注入错误且**不是** 400（错误原样透传，handler 侧 500）。
func TestGroupPriceOverrideEmptyRulesSkipsBaseRead(t *testing.T) {
	ctx := context.Background()
	fs, svc, gid := gpoWriteFixture(t)
	fs.priceEntryErr = errors.New("store exploded")

	_, err := svc.ReplaceGroupPriceOverride(ctx, gid, "gp-manual-del", nil, []*domain.PriceVariant{})
	require.NoError(t, err, "rules:[] 短路必须先于 ④ GetPriceEntry：基底读取错误不影响删除")
	gpoNoStored(t, fs, gid, "gp-manual-del")

	_, err = svc.ReplaceGroupPriceOverride(ctx, gid, "gp-base", nil,
		[]*domain.PriceVariant{{Seq: 1, SetInputPerM: new(int64(1))}})
	require.Error(t, err, "非空规则必须读基底：注入错误应透传")
	require.NotErrorIs(t, err, ErrInvalidInput, "存储错误不得被吞成 400 校验失败")
	require.NotErrorIs(t, err, ErrNotFound, "存储错误不得被当成无基底")
	gpoNoStored(t, fs, gid, "gp-base")
}

// TestGroupPriceOverrideReplaceEchoesTimestamps（I1，fake 面）Replace 返回对象是管理面
// PUT 回显源：fake 已镜像真实仓储的同事务回读，返回规则必须带时间戳且与随后 Get 相等。
func TestGroupPriceOverrideReplaceEchoesTimestamps(t *testing.T) {
	ctx := context.Background()
	fs, svc, gid := gpoWriteFixture(t)

	echo, err := svc.ReplaceGroupPriceOverride(ctx, gid, "gp-base", nil,
		[]*domain.PriceVariant{{Seq: 1, MultBP: new(8000)}})
	require.NoError(t, err)
	require.NotNil(t, echo)
	require.Len(t, echo.Rules, 1)
	require.False(t, echo.Rules[0].CreatedAt.IsZero(), "PUT 回显 created_at 不得为零值")
	require.False(t, echo.Rules[0].UpdatedAt.IsZero(), "PUT 回显 updated_at 不得为零值")

	got := gpoStored(t, fs, gid, "gp-base")
	require.Equal(t, echo.Mode, got.Mode)
	require.Len(t, got.Rules, len(echo.Rules))
	require.Equal(t, echo.Rules[0].Seq, got.Rules[0].Seq)
	require.Equal(t, echo.Rules[0].MultBP, got.Rules[0].MultBP)
	require.Equal(t, echo.Rules[0].CreatedAt, got.Rules[0].CreatedAt, "PUT 回显与 GET 时间戳必须一致")
	require.Equal(t, echo.Rules[0].UpdatedAt, got.Rules[0].UpdatedAt, "PUT 回显与 GET 时间戳必须一致")
}

// TestGroupPriceRuleValidationShared 审 M6：全局变体与组规则共用同一效果校验实现
// （validatePriceRuleEffects）——nil 规则/无效果/倍数越界的判定与哨兵一致（字段
// 清单只此一份，防写面契约漂移）。
func TestGroupPriceRuleValidationShared(t *testing.T) {
	ctx := context.Background()
	fs := newFakeStore()
	svc := newPricingSvc(t, fs)

	// 全局变体：nil 规则（旧实现直接解引用会 panic）→ 400 而非 500。
	_, err := svc.ReplacePriceVariants(ctx, "m", []*domain.PriceVariant{nil})
	require.ErrorIs(t, err, ErrInvalidInput)
	// 无效果 → 400。
	_, err = svc.ReplacePriceVariants(ctx, "m", []*domain.PriceVariant{{Model: "m", Seq: 1}})
	require.ErrorIs(t, err, ErrInvalidInput)
	// 倍数越界（万分 100001 = 10.0001）→ 400。
	_, err = svc.ReplacePriceVariants(ctx, "m", []*domain.PriceVariant{{Model: "m", Seq: 1, MultBP: new(100001)}})
	require.ErrorIs(t, err, ErrInvalidInput)
	// 空/nil 规则列表仍合法（DELETE /prices/variants 走 ReplacePriceVariants(nil)）。
	_, err = svc.ReplacePriceVariants(ctx, "m", nil)
	require.NoError(t, err)

	// 组覆盖规则：同一实现、同一哨兵。
	_, svcG, gid := gpoWriteFixture(t)
	_, err = svcG.ReplaceGroupPriceOverride(ctx, gid, "gpo-shared", nil, []*domain.PriceVariant{nil})
	require.ErrorIs(t, err, ErrInvalidInput)
	_, err = svcG.ReplaceGroupPriceOverride(ctx, gid, "gpo-shared", nil,
		[]*domain.PriceVariant{{Seq: 1, MultBP: new(100001)}})
	require.ErrorIs(t, err, ErrInvalidInput)
}

// TestGroupPriceOverrideFakeFidelity 审 M4：组覆盖 fake 与真实仓储对齐——
// ① 读面/计数走 INNER JOIN/EXISTS 口径（ghost 父行不可见）；② WithTx 深拷贝在锁内，
// 回滚零残留、提交才可见；③ ghost 被 Replace 覆盖（ON CONFLICT 复用父行）后重新可见。
func TestGroupPriceOverrideFakeFidelity(t *testing.T) {
	ctx := context.Background()
	fs, svc, gid := gpoWriteFixture(t)

	// ① ghost：只有父行、没有规则（DB 手改/历史残留），读面与计数都不可见。
	fs.mu.Lock()
	if fs.groupPriceOverrides[gid] == nil {
		fs.groupPriceOverrides[gid] = make(map[string]*domain.GroupPriceOverride)
	}
	fs.groupPriceOverrides[gid]["gpo-ghost"] = &domain.GroupPriceOverride{GroupID: gid, Model: "gpo-ghost"}
	fs.mu.Unlock()

	rows, err := svc.ListGroupPriceOverrides(ctx, gid)
	require.NoError(t, err)
	require.Empty(t, rows, "ghost 父行对列表不可见（INNER JOIN）")
	ghost, err := svc.GetGroupPriceOverride(ctx, gid, "gpo-ghost")
	require.NoError(t, err)
	require.Empty(t, ghost.Rules, "ghost 单查返回空结构（service 把 ErrNotFound 归一为空）")

	var models, rules int64
	require.NoError(t, fs.WithTx(ctx, func(tx repository.TxStore) error {
		var err error
		models, rules, err = tx.CountGroupPriceOverrides(ctx, gid)
		return err
	}))
	require.Zero(t, models, "ghost 不计入模型数（Count 用 EXISTS）")
	require.Zero(t, rules)

	// ② WithTx 深拷贝/回滚：事务内可见自己的写，回滚后主视图零残留。
	require.Error(t, fs.WithTx(ctx, func(tx repository.TxStore) error {
		if _, err := tx.ReplaceGroupPriceOverride(ctx, gid, "gpo-tx-rollback", nil,
			[]*domain.PriceVariant{{Seq: 1, SetInputPerM: new(int64(1))}}); err != nil {
			return err
		}
		if _, err := tx.GetGroupPriceOverride(ctx, gid, "gpo-tx-rollback"); err != nil {
			return err
		}
		return errors.New("rollback")
	}))
	gpoNoStored(t, fs, gid, "gpo-tx-rollback")

	// 提交路径可见。
	require.NoError(t, fs.WithTx(ctx, func(tx repository.TxStore) error {
		_, err := tx.ReplaceGroupPriceOverride(ctx, gid, "gpo-tx-commit", nil,
			[]*domain.PriceVariant{{Seq: 1, SetInputPerM: new(int64(2))}})
		return err
	}))
	require.NotNil(t, gpoStored(t, fs, gid, "gpo-tx-commit"))

	// ③ ghost 被写面 Replace 覆盖后重新可见，模型计数从 0 → 1（after 公式 cur=nil）。
	echo, err := svc.ReplaceGroupPriceOverride(ctx, gid, "gpo-ghost", gpoTokenMode(),
		[]*domain.PriceVariant{gpoTokenRule(1, 1, 2)})
	require.NoError(t, err)
	require.NotNil(t, echo)
	rows, err = svc.ListGroupPriceOverrides(ctx, gid)
	require.NoError(t, err)
	require.Len(t, rows, 2, "ghost 被覆盖后可见（ON CONFLICT 复用父行）；另一条是上面的提交路径")
	visible := make(map[string]bool, len(rows))
	for _, row := range rows {
		visible[row.Model] = true
	}
	require.True(t, visible["gpo-ghost"])
	require.NoError(t, fs.WithTx(ctx, func(tx repository.TxStore) error {
		var err error
		models, rules, err = tx.CountGroupPriceOverrides(ctx, gid)
		return err
	}))
	require.Equal(t, int64(2), models, "ghost 覆盖后计 1 个模型；合计 2")
	require.Equal(t, int64(2), rules)
}

// TestDeletePriceEntryLogsCascadeCount（审 M8）删手动价条目时把同事务清理的组覆盖
// 行数写进日志：price entry deleted + model + group_overrides_deleted=N（可观测性，
// 不是只喊「日志已加」）。
func TestDeletePriceEntryLogsCascadeCount(t *testing.T) {
	ctx := context.Background()
	fs := gpFake(t)
	// 两个组的同模型覆盖 → 删条目时级联行数 = 2。
	fs.setGroupPriceOverride(&domain.GroupPriceOverride{GroupID: 1, Model: "gp-base",
		Rules: []*domain.PriceVariant{{Seq: 1, SetInputPerM: new(int64(1))}}})
	fs.setGroupPriceOverride(&domain.GroupPriceOverride{GroupID: 2, Model: "gp-base",
		Rules: []*domain.PriceVariant{{Seq: 1, SetInputPerM: new(int64(2))}}})
	fs.setGroupPriceOverride(&domain.GroupPriceOverride{GroupID: 1, Model: "gp-keep",
		Rules: []*domain.PriceVariant{{Seq: 1, SetInputPerM: new(int64(3))}}})

	logPath := filepath.Join(t.TempDir(), "cascade.log")
	lg, err := logx.New("info", logPath)
	require.NoError(t, err)
	t.Cleanup(func() { _ = lg.Close() })
	svc := New(Deps{Store: fs, Invalidate: NopInvalidator{}, EmailCodeStore: testEmailCodes, Log: lg})
	require.NoError(t, svc.ReloadPricingCtx(ctx))

	require.NoError(t, svc.DeletePriceEntry(ctx, "gp-base"))
	require.NoError(t, lg.Sync())
	raw, err := os.ReadFile(logPath)
	require.NoError(t, err)
	logs := string(raw)
	require.Contains(t, logs, `"msg":"price entry deleted"`, "级联日志缺失或被改名")
	require.Contains(t, logs, `"group_overrides_deleted":2`, "级联行数必须是同事务实际删除数")
	require.Contains(t, logs, `"model":"gp-base"`)
	require.Contains(t, logs, `"level":"info"`)
	// 其它模型覆盖不受影响（日志与事实一致）。
	require.NotNil(t, gpoStored(t, fs, 1, "gp-keep"))
}

// TestGroupPriceOverrideWriteAppliesImmediately 失效（A7）：覆盖写后本实例解析立即
// 生效（快照经统一出口重载），成本面不受影响，且覆盖写不触发 RequestCompile。
func TestGroupPriceOverrideWriteAppliesImmediately(t *testing.T) {
	ctx := context.Background()
	fs := gpFake(t)
	g, err := fs.CreateGroup(ctx, &domain.Group{Name: "gpo-reload"})
	require.NoError(t, err)
	pr := &pubRecorder{}
	compileCalls := 0
	svc := New(Deps{
		Store: fs, Invalidate: NopInvalidator{}, EmailCodeStore: testEmailCodes,
		Publisher:     pr,
		CompileNotify: compileTriggerFunc(func() { compileCalls++ }),
	})
	require.NoError(t, svc.ReloadPricingCtx(ctx))

	// 覆盖前：gp-base token in=100000。
	before, ok := svc.ResolvePricesForGroup(g.ID, "gp-base", 0, "auto", gpAt())
	require.True(t, ok)
	require.Equal(t, int64(100000), *before.InputPerM)

	_, err = svc.ReplaceGroupPriceOverride(ctx, g.ID, "gp-base", nil,
		[]*domain.PriceVariant{{Seq: 1, SetInputPerM: new(int64(42))}})
	require.NoError(t, err)

	// 本实例解析立即生效（唯一出口重载了快照）。
	after, ok := svc.ResolvePricesForGroup(g.ID, "gp-base", 0, "auto", gpAt())
	require.True(t, ok)
	require.Equal(t, int64(42), *after.InputPerM)

	// 覆盖写不触发编译（成本面 ResolvedPricesByModel 不含覆盖，spec §5.3）。
	require.Zero(t, compileCalls, "覆盖写不得触发 RequestCompile")
	// 成本面完全无感（A8 回归）。
	cost, ok := svc.ResolvePrices("gp-base", 0, "auto", gpAt())
	require.True(t, ok)
	require.Equal(t, int64(100000), *cost.InputPerM)

	// NOTIFY：Pricing 位发布（不新增 NOTIFY 位，只置既有 Pricing）。
	require.False(t, pr.total() < 1)
	last := pr.last()
	require.True(t, last.Pricing)
	require.False(t, last.Keys || last.Multipliers || last.Templates || last.Rules || last.Users || last.Settings || len(last.Groups) > 0,
		"覆盖写只发 Pricing 位，不得新增/复用其它位")
}

// TestGroupPriceOverrideStandalonePricedAndUnpriced 402 语义（spec §6/§4.6）：自立价
// 覆盖使该组该模型可计价（不再 402），其它组仍无价；删除覆盖后重新无价——402 只
// 表示「未配价」，倍率 0 仍放行（倍率语义不变，由 proxy 侧钉）。
func TestGroupPriceOverrideStandalonePricedAndUnpriced(t *testing.T) {
	ctx := context.Background()
	fs, svc, gid := gpoWriteFixture(t)
	other, err := fs.CreateGroup(ctx, &domain.Group{Name: "gpo-standalone-other"})
	require.NoError(t, err)
	model := "gpo-standalone"

	_, ok := svc.ResolvePricesForGroup(gid, model, 0, "", gpAt())
	require.False(t, ok, "全局无价 + 无覆盖 = 未配价（402 语义）")

	_, err = svc.ReplaceGroupPriceOverride(ctx, gid, model, gpoTokenMode(),
		[]*domain.PriceVariant{gpoTokenRule(1, 5, 6)})
	require.NoError(t, err)
	rp, ok := svc.ResolvePricesForGroup(gid, model, 0, "", gpAt())
	require.True(t, ok, "自立价覆盖使该组该模型可计价")
	require.Equal(t, int64(5), *rp.InputPerM)
	require.Equal(t, int64(6), *rp.OutputPerM)
	require.Equal(t, domain.PriceModeToken, rp.Mode)

	// 其它组无覆盖 → 仍无价（覆盖只作用于本组）。
	_, ok = svc.ResolvePricesForGroup(other.ID, model, 0, "", gpAt())
	require.False(t, ok)

	// 删除覆盖 → 重新无价。
	require.NoError(t, svc.DeleteGroupPriceOverride(ctx, gid, model))
	_, ok = svc.ResolvePricesForGroup(gid, model, 0, "", gpAt())
	require.False(t, ok)
}

// TestGroupPriceOverrideReloadCtxDetached reload ctx detach（spec §5.3 r4）：传入已
// 取消的请求 ctx，DB 重载仍以 detached（WithoutCancel）ctx 发生。
func TestGroupPriceOverrideReloadCtxDetached(t *testing.T) {
	fs, svc, gid := gpoWriteFixture(t)
	ctx, cancel := context.WithCancel(context.Background())
	cancel() // 模拟客户端断开

	_, err := svc.ReplaceGroupPriceOverride(ctx, gid, "gp-base", nil,
		[]*domain.PriceVariant{{Seq: 1, SetInputPerM: new(int64(42))}})
	require.NoError(t, err)

	require.NotEmpty(t, fs.groupPriceReloadCtxErrs, "reload 必须发生（第三路装载被调用）")
	for i, ctxErr := range fs.groupPriceReloadCtxErrs {
		require.NoError(t, ctxErr, "第 %d 次 reload 的 ctx 必须已 detach（WithoutCancel）", i)
	}
}

// TestGroupPriceOverrideReadProjection 读面 Mode 投影（§7.3 r4 数据源）：单查用 DB
// 权威、列表用单次快照；基底存在 ⇒ Mode=null（陈值忽略），基底缺失 ⇒ 保留。
func TestGroupPriceOverrideReadProjection(t *testing.T) {
	ctx := context.Background()
	fs, svc, gid := gpoWriteFixture(t)
	// 陈旧自立价：gp-base 已有全局基底，但库内保留 mode（§4.4.8 允许的状态）。
	fs.setGroupPriceOverride(&domain.GroupPriceOverride{
		GroupID: gid, Model: "gp-base", Mode: new(domain.PriceModeImage),
		Rules: []*domain.PriceVariant{{Seq: 1, SetInputPerM: new(int64(7))}},
	})
	// 真自立价：无全局基底的 ghost 模型，mode 是权威值。
	fs.setGroupPriceOverride(&domain.GroupPriceOverride{
		GroupID: gid, Model: "gpo-ghost", Mode: gpoTokenMode(),
		Rules: []*domain.PriceVariant{gpoTokenRule(1, 1, 2)},
	})
	require.NoError(t, svc.ReloadPricingCtx(ctx))

	ov, err := svc.GetGroupPriceOverride(ctx, gid, "gp-base")
	require.NoError(t, err)
	require.Nil(t, ov.Mode, "单查：基底存在 ⇒ Mode 投影 null（DB 权威）")
	require.Len(t, ov.Rules, 1)

	ov, err = svc.GetGroupPriceOverride(ctx, gid, "gpo-ghost")
	require.NoError(t, err)
	require.NotNil(t, ov.Mode)
	require.Equal(t, domain.PriceModeToken, *ov.Mode, "单查：基底缺失 ⇒ 保留 mode")

	rows, err := svc.ListGroupPriceOverrides(ctx, gid)
	require.NoError(t, err)
	require.Len(t, rows, 2)
	byModel := make(map[string]*domain.GroupPriceOverride, len(rows))
	for _, row := range rows {
		require.NotEmpty(t, row.Model)
		byModel[row.Model] = row
	}
	require.Nil(t, byModel["gp-base"].Mode, "列表：基底存在 ⇒ Mode 投影 null（单快照判定）")
	require.NotNil(t, byModel["gpo-ghost"].Mode)
	require.Equal(t, domain.PriceModeToken, *byModel["gpo-ghost"].Mode)

	// 无覆盖：200 空结构（Mode=nil，Rules 空）。
	ov, err = svc.GetGroupPriceOverride(ctx, gid, "gp-call")
	require.NoError(t, err)
	require.Equal(t, "gp-call", ov.Model)
	require.Nil(t, ov.Mode)
	require.Empty(t, ov.Rules)

	// 组不存在/软删 → 404。
	_, err = svc.GetGroupPriceOverride(ctx, 9999, "gp-base")
	require.ErrorIs(t, err, ErrNotFound)
	_, err = svc.ListGroupPriceOverrides(ctx, 9999)
	require.ErrorIs(t, err, ErrNotFound)

	// model 空 → 400。
	_, err = svc.GetGroupPriceOverride(ctx, gid, "")
	require.ErrorIs(t, err, ErrInvalidInput)
}

// TestDeleteGroupPriceOverride 显式删除端点：幂等；组 404 / model 空 400。
func TestDeleteGroupPriceOverride(t *testing.T) {
	ctx := context.Background()
	fs, svc, gid := gpoWriteFixture(t)
	fs.setGroupPriceOverride(&domain.GroupPriceOverride{
		GroupID: gid, Model: "gp-base",
		Rules: []*domain.PriceVariant{{Seq: 1, SetInputPerM: new(int64(7))}},
	})
	require.NoError(t, svc.ReloadPricingCtx(ctx))

	require.NoError(t, svc.DeleteGroupPriceOverride(ctx, gid, "gp-base"))
	gpoNoStored(t, fs, gid, "gp-base")
	require.NoError(t, svc.DeleteGroupPriceOverride(ctx, gid, "gp-base"), "不存在必须幂等成功")

	require.ErrorIs(t, svc.DeleteGroupPriceOverride(ctx, 9999, "gp-base"), ErrNotFound)
	require.ErrorIs(t, svc.DeleteGroupPriceOverride(ctx, gid, ""), ErrInvalidInput)
}

// TestDeletePriceEntryCascadesGroupOverrides §7.4：DeletePriceEntry 同事务级联删除
// 全部组对该模型的覆盖（日志行数由生产 logger 记录；测试断言终态行数），其它模型
// 的覆盖不受影响；manual 删除冲突（litellm 行）时整体回滚，覆盖保留。
func TestDeletePriceEntryCascadesGroupOverrides(t *testing.T) {
	ctx := context.Background()
	fs, svc, gid := gpoWriteFixture(t)
	other, err := fs.CreateGroup(ctx, &domain.Group{Name: "gpo-cascade-other"})
	require.NoError(t, err)
	for _, groupID := range []int64{gid, other.ID} {
		fs.setGroupPriceOverride(&domain.GroupPriceOverride{
			GroupID: groupID, Model: "gp-base",
			Rules: []*domain.PriceVariant{{Seq: 1, SetInputPerM: new(int64(7))}},
		})
	}
	fs.setGroupPriceOverride(&domain.GroupPriceOverride{
		GroupID: gid, Model: "gp-call",
		Rules: []*domain.PriceVariant{{Seq: 1, SetPricePerCall: new(int64(9))}},
	})
	require.NoError(t, svc.ReloadPricingCtx(ctx))

	require.NoError(t, svc.DeletePriceEntry(ctx, "gp-base"))
	gpoNoStored(t, fs, gid, "gp-base")
	gpoNoStored(t, fs, other.ID, "gp-base")
	require.NotNil(t, gpoStored(t, fs, gid, "gp-call"), "其它模型的覆盖不得被级联删除")
	_, baseErr := fs.GetPriceEntry(ctx, "gp-base")
	require.ErrorIs(t, baseErr, repository.ErrNotFound)

	// manual 删除冲突（litellm 行）→ 事务整体回滚：覆盖保留。
	fs.priceEntries["gpo-litellm"] = &domain.PriceEntry{Model: "gpo-litellm", Source: domain.PricingSourceLitellm}
	fs.setGroupPriceOverride(&domain.GroupPriceOverride{
		GroupID: gid, Model: "gpo-litellm",
		Rules: []*domain.PriceVariant{{Seq: 1, SetInputPerM: new(int64(7))}},
	})
	err = svc.DeletePriceEntry(ctx, "gpo-litellm")
	require.ErrorIs(t, err, ErrConflict)
	require.NotNil(t, gpoStored(t, fs, gid, "gpo-litellm"), "删除失败必须整体回滚，覆盖零损伤")
}

// TestDeleteGroupCascadesGroupPriceOverrides §7.4：顺序 key → 覆盖 → 软删组，任一步
// 失败即返回；覆盖删除失败时 key 已删、组未删（重试收敛）。
func TestDeleteGroupCascadesGroupPriceOverrides(t *testing.T) {
	ctx := context.Background()
	fs := gpFake(t)
	pr := &pubRecorder{}
	svc := New(Deps{Store: fs, Invalidate: NopInvalidator{}, EmailCodeStore: testEmailCodes, Publisher: pr})
	require.NoError(t, svc.ReloadPricingCtx(ctx))
	g, err := fs.CreateGroup(ctx, &domain.Group{Name: "gpo-delete"})
	require.NoError(t, err)
	fs.setGroupPriceOverride(&domain.GroupPriceOverride{
		GroupID: g.ID, Model: "gp-base",
		Rules: []*domain.PriceVariant{{Seq: 1, SetInputPerM: new(int64(7))}},
	})
	require.NoError(t, svc.ReloadPricingCtx(ctx))
	fs.keys[1] = &domain.Key{ID: 1, GroupID: g.ID, KeyRaw: "ck-gpo"}

	// 第一步失败（删 key）→ 组未删、覆盖未删、key 未删。
	fs.deleteKeysByGroupErr = errors.New("delete keys failed")
	require.Error(t, svc.DeleteGroup(ctx, g.ID))
	require.Nil(t, fs.groups[g.ID].DeletedAt)
	require.Nil(t, fs.keys[1].DeletedAt)
	require.NotNil(t, gpoStored(t, fs, g.ID, "gp-base"))

	// 第二步失败（删覆盖）→ key 已删、组未删、覆盖仍在（重试收敛）。
	fs.deleteKeysByGroupErr = nil
	fs.deleteGroupPriceOverridesByGroupErr = errors.New("delete overrides failed")
	require.Error(t, svc.DeleteGroup(ctx, g.ID))
	require.NotNil(t, fs.keys[1].DeletedAt, "key 已删（Auth 已移除，不提供服务）")
	require.Nil(t, fs.groups[g.ID].DeletedAt)
	require.NotNil(t, gpoStored(t, fs, g.ID, "gp-base"))

	// 第三步失败（软删组）→ key 已删、覆盖已删、组未删（重试收敛）。
	fs.deleteGroupPriceOverridesByGroupErr = nil
	fs.deleteGroupErr = errors.New("delete group failed")
	require.Error(t, svc.DeleteGroup(ctx, g.ID))
	require.NotNil(t, fs.keys[1].DeletedAt, "key 已删")
	gpoNoStored(t, fs, g.ID, "gp-base") // 覆盖已删（本步之后才软删组）
	require.Nil(t, fs.groups[g.ID].DeletedAt, "软删组失败：组必须仍未删（重试收敛）")

	// 清除注入后重试 → 完整收敛（组软删 + 覆盖清零）。
	fs.deleteGroupErr = nil
	require.NoError(t, svc.DeleteGroup(ctx, g.ID))
	require.NotNil(t, fs.groups[g.ID].DeletedAt)
	gpoNoStored(t, fs, g.ID, "gp-base")
	// 价格快照已重载：该组不再有覆盖槽位，解析回落基底价。
	rp, ok := svc.ResolvePricesForGroup(g.ID, "gp-base", 0, "auto", gpAt())
	require.True(t, ok)
	require.Equal(t, int64(100000), *rp.InputPerM, "组删除后快照必须重载（覆盖槽位消失）")
	// 两条 NOTIFY：Pricing（唯一价格出口）+ Multipliers/Keys（组删除路径）。
	require.True(t, pr.last().Multipliers && pr.last().Keys)
	pricingCalls := 0
	pr.mu.Lock()
	for _, ch := range pr.calls {
		if ch.Pricing {
			pricingCalls++
		}
	}
	pr.mu.Unlock()
	require.Equal(t, 1, pricingCalls, "Pricing 位由唯一出口发布恰好一次")
}

// TestDeleteGroupsBatchCascadesGroupPriceOverrides §7.4 批量：预扫描 → 逐组删 key →
// 逐组删覆盖 → 批量软删 → 唯一价格出口重载一次；失败即返回、重试收敛。
func TestDeleteGroupsBatchCascadesGroupPriceOverrides(t *testing.T) {
	ctx := context.Background()
	fs := gpFake(t)
	svc := New(Deps{Store: fs, Invalidate: NopInvalidator{}, EmailCodeStore: testEmailCodes})
	require.NoError(t, svc.ReloadPricingCtx(ctx))
	g1, err := fs.CreateGroup(ctx, &domain.Group{Name: "gpo-batch-1"})
	require.NoError(t, err)
	g2, err := fs.CreateGroup(ctx, &domain.Group{Name: "gpo-batch-2"})
	require.NoError(t, err)
	fs.keys[1] = &domain.Key{ID: 1, GroupID: g1.ID, KeyRaw: "ck-b1"}
	fs.keys[2] = &domain.Key{ID: 2, GroupID: g2.ID, KeyRaw: "ck-b2"}
	for _, groupID := range []int64{g1.ID, g2.ID} {
		fs.setGroupPriceOverride(&domain.GroupPriceOverride{
			GroupID: groupID, Model: "gp-base",
			Rules: []*domain.PriceVariant{{Seq: 1, SetInputPerM: new(int64(7))}},
		})
	}
	require.NoError(t, svc.ReloadPricingCtx(ctx))

	// 覆盖清理失败 → 整批返回错误；key 已删、组未删（重试收敛）。
	fs.deleteGroupPriceOverridesByGroupErr = errors.New("delete overrides failed")
	require.Error(t, svc.DeleteGroupsBatch(ctx, []int64{g1.ID, g2.ID}))
	require.NotNil(t, fs.keys[1].DeletedAt)
	require.NotNil(t, fs.keys[2].DeletedAt)
	require.Nil(t, fs.groups[g1.ID].DeletedAt)
	require.Nil(t, fs.groups[g2.ID].DeletedAt)

	fs.deleteGroupPriceOverridesByGroupErr = nil
	require.NoError(t, svc.DeleteGroupsBatch(ctx, []int64{g1.ID, g2.ID}))
	require.NotNil(t, fs.groups[g1.ID].DeletedAt)
	require.NotNil(t, fs.groups[g2.ID].DeletedAt)
	gpoNoStored(t, fs, g1.ID, "gp-base")
	gpoNoStored(t, fs, g2.ID, "gp-base")
}
