// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package handler

// fakestore_group_price_test.go：分组级价格覆盖（spec group-price-override §7.1）的
// handler 测试替身面——fakeStore 的 PricingStore 4 方法（装载第三路 + 读面）与
// fakeTx 的 TxStore 6 方法（WithTx 深拷贝/提交/回滚接线在 fakestore_test.go）。
// 语义与服务包的 fake 对齐；真实 DB 语义由 repository PG 测试钉。

import (
	"context"
	"fmt"
	"sort"
	"time"

	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/internal/repository"
)

// --- fakeStore：PricingStore 读/组删除清理面 ---

func (f *fakeStore) ListAllGroupPriceOverrides(_ context.Context) ([]*domain.GroupPriceOverride, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]*domain.GroupPriceOverride, 0, len(f.groupPriceOverrides))
	for _, byModel := range f.groupPriceOverrides {
		for _, ov := range byModel {
			if handlerGroupPriceOverrideHasNoRules(ov) {
				continue // INNER JOIN 口径（与服务 fake/真实仓储一致）
			}
			out = append(out, cloneGroupPriceOverride(ov))
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].GroupID != out[j].GroupID {
			return out[i].GroupID < out[j].GroupID
		}
		return out[i].Model < out[j].Model
	})
	return out, nil
}

func (f *fakeStore) ListGroupPriceOverrides(_ context.Context, groupID int64) ([]*domain.GroupPriceOverride, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.groupPriceStoreErr != nil {
		return nil, f.groupPriceStoreErr // 注入普通存储错误（500 透传契约用例）
	}
	byModel := f.groupPriceOverrides[groupID]
	out := make([]*domain.GroupPriceOverride, 0, len(byModel))
	for _, ov := range byModel {
		if handlerGroupPriceOverrideHasNoRules(ov) {
			continue
		}
		out = append(out, cloneGroupPriceOverride(ov))
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Model < out[j].Model })
	return out, nil
}

func (f *fakeStore) GetGroupPriceOverride(_ context.Context, groupID int64, model string) (*domain.GroupPriceOverride, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.groupPriceStoreErr != nil {
		return nil, f.groupPriceStoreErr
	}
	if ov, ok := f.groupPriceOverrides[groupID][model]; ok && !handlerGroupPriceOverrideHasNoRules(ov) {
		return cloneGroupPriceOverride(ov), nil
	}
	return nil, fmt.Errorf("%w: group=%d model=%q", repository.ErrNotFound, groupID, model)
}

func (f *fakeStore) DeleteGroupPriceOverridesByGroup(_ context.Context, groupID int64) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.groupPriceOverrides, groupID)
	return nil
}

// --- fakeTx：TxStore 6 方法 ---

func (t *fakeTx) LockGroupPriceWrites(_ context.Context, groupID int64) error {
	t.groupPriceLockOrder = append(t.groupPriceLockOrder, groupID)
	return nil
}

func (t *fakeTx) GetGroupPriceOverride(_ context.Context, groupID int64, model string) (*domain.GroupPriceOverride, error) {
	if ov, ok := t.groupPriceOverrides[groupID][model]; ok && !handlerGroupPriceOverrideHasNoRules(ov) {
		return cloneGroupPriceOverride(ov), nil
	}
	return nil, fmt.Errorf("%w: group=%d model=%q", repository.ErrNotFound, groupID, model)
}

func (t *fakeTx) CountGroupPriceOverrides(_ context.Context, groupID int64) (int64, int64, error) {
	var models, rules int64
	for _, ov := range t.groupPriceOverrides[groupID] {
		if handlerGroupPriceOverrideHasNoRules(ov) {
			continue // EXISTS 口径
		}
		models++
		rules += int64(len(ov.Rules))
	}
	return models, rules, nil
}

func (t *fakeTx) ReplaceGroupPriceOverride(_ context.Context, groupID int64, model string,
	mode *domain.PriceMode, rules []*domain.PriceVariant) (*domain.GroupPriceOverride, error) {
	// 时间戳保真（P3 审 I1）：真实仓储同事务回读持久化 created_at/updated_at；
	// fake 用固定夹具时间，让 PUT 回显与随后 GET 逐字段一致。
	for _, rule := range rules {
		if rule == nil {
			continue
		}
		rule.CreatedAt, rule.UpdatedAt = handlerGroupPriceRuleTime, handlerGroupPriceRuleTime
	}
	ov := &domain.GroupPriceOverride{GroupID: groupID, Model: model, Mode: mode, Rules: rules}
	if t.groupPriceOverrides[groupID] == nil {
		t.groupPriceOverrides[groupID] = make(map[string]*domain.GroupPriceOverride)
	}
	t.groupPriceOverrides[groupID][model] = cloneGroupPriceOverride(ov)
	return cloneGroupPriceOverride(ov), nil
}

// handlerGroupPriceRuleTime 规则时间戳夹具（PUT 回显与 GET 一致性）。
var handlerGroupPriceRuleTime = time.Date(2026, 8, 24, 12, 0, 0, 0, time.UTC)

// handlerGroupPriceOverrideHasNoRules 零子行父行（INNER JOIN 不可见）。
func handlerGroupPriceOverrideHasNoRules(ov *domain.GroupPriceOverride) bool {
	return ov == nil || len(ov.Rules) == 0
}

func (t *fakeTx) DeleteGroupPriceOverride(_ context.Context, groupID int64, model string) error {
	delete(t.groupPriceOverrides[groupID], model)
	return nil
}

func (t *fakeTx) DeleteGroupPriceOverridesByModel(_ context.Context, model string) (int64, error) {
	var n int64
	for _, byModel := range t.groupPriceOverrides {
		if _, ok := byModel[model]; ok {
			delete(byModel, model)
			n++
		}
	}
	return n, nil
}

// --- 克隆辅助 ---

// cloneGroupPriceOverride 深拷贝一层：覆盖结构 + Rules 切片 + 每条规则结构体。
//
// Rules 按 Seq 升序返回（真实仓储 `ORDER BY … r.seq`，首中即停依赖该序）；与
// service 同源 fake 的 cloneGroupPriceOverride 保持同一 SliceStable 块（P2 审
// C3 顺延项：handler 同源 fake 必须镜像 service 的 Seq 排序）。
func cloneGroupPriceOverride(ov *domain.GroupPriceOverride) *domain.GroupPriceOverride {
	if ov == nil {
		return nil
	}
	c := *ov
	if ov.Rules != nil {
		c.Rules = make([]*domain.PriceVariant, len(ov.Rules))
		for i, r := range ov.Rules {
			if r == nil {
				continue
			}
			rc := *r
			c.Rules[i] = &rc
		}
		sort.SliceStable(c.Rules, func(i, j int) bool {
			// nil 规则排最后（真实读面不会产生 nil；仅防御测试误填）。
			if c.Rules[i] == nil {
				return false
			}
			if c.Rules[j] == nil {
				return true
			}
			return c.Rules[i].Seq < c.Rules[j].Seq
		})
	}
	return &c
}

// cloneGroupPriceOverrideMap 深拷贝 groupID → model → 覆盖 二级视图（WithTx 暂存用）。
func cloneGroupPriceOverrideMap(m map[int64]map[string]*domain.GroupPriceOverride) map[int64]map[string]*domain.GroupPriceOverride {
	out := make(map[int64]map[string]*domain.GroupPriceOverride, len(m))
	for groupID, byModel := range m {
		inner := make(map[string]*domain.GroupPriceOverride, len(byModel))
		for model, ov := range byModel {
			inner[model] = cloneGroupPriceOverride(ov)
		}
		out[groupID] = inner
	}
	return out
}
