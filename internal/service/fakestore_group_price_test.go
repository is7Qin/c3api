// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package service

// fakestore_group_price_test.go：分组级价格覆盖（spec group-price-override §7.1）的
// service 测试替身面——fakeStore 的 PricingStore 4 方法 + fakeTx 的 TxStore 6 方法
// （WithTx 深拷贝/提交/回滚接线在 fakestore_test.go）。
//
// 语义镜像真实仓储：读返回副本（值语义，外部改写不污染「库内」行）；INNER JOIN 口径
// 天然成立（本 fake 只存有规则的行——rules:[] 的删除路径直接删键）；Get 无覆盖 →
// repository.ErrNotFound；Replace 先 upsert 父行再整体替换子行；Lock 只记录顺序
// 不阻塞（真实互斥由 repository PG 测试钉）。

import (
	"context"
	"fmt"
	"sort"
	"time"

	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/internal/repository"
)

// --- fakeStore：PricingStore 读/组删除清理面 ---

func (f *fakeStore) ListAllGroupPriceOverrides(ctx context.Context) ([]*domain.GroupPriceOverride, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	// ctx 观测：定价写面 reload 必须用 detached（WithoutCancel+30s）ctx——已取消的
	// 请求 ctx 下该槽位仍必须是 nil（spec §5.3 r4 reload ctx detach 用例）。
	f.groupPriceReloadCtxErrs = append(f.groupPriceReloadCtxErrs, ctx.Err())
	out := make([]*domain.GroupPriceOverride, 0, len(f.groupPriceOverrides))
	for _, byModel := range f.groupPriceOverrides {
		for _, ov := range byModel {
			if groupOverrideHasNoRules(ov) {
				continue // INNER JOIN 口径：零子行父行不可见（M4 保真）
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
	byModel := f.groupPriceOverrides[groupID]
	out := make([]*domain.GroupPriceOverride, 0, len(byModel))
	for _, ov := range byModel {
		if groupOverrideHasNoRules(ov) {
			continue // INNER JOIN 口径
		}
		out = append(out, cloneGroupPriceOverride(ov))
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Model < out[j].Model })
	return out, nil
}

func (f *fakeStore) GetGroupPriceOverride(_ context.Context, groupID int64, model string) (*domain.GroupPriceOverride, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if ov, ok := f.groupPriceOverrides[groupID][model]; ok && !groupOverrideHasNoRules(ov) {
		return cloneGroupPriceOverride(ov), nil
	}
	return nil, fmt.Errorf("%w: group=%d model=%q", repository.ErrNotFound, groupID, model)
}

func (f *fakeStore) DeleteGroupPriceOverridesByGroup(_ context.Context, groupID int64) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.deleteGroupPriceOverridesByGroupErr != nil {
		return f.deleteGroupPriceOverridesByGroupErr
	}
	delete(f.groupPriceOverrides, groupID)
	return nil
}

// groupOverrideHasNoRules 零子行父行（ghost）：真实仓储三条读语句是 INNER JOIN，
// 这种行对读面/写面计数都不可见（M4 保真）。写面 Replace 的 ON CONFLICT 复用父行，
// 因此 ghost 被覆盖后重新可见。
func groupOverrideHasNoRules(ov *domain.GroupPriceOverride) bool {
	return ov == nil || len(ov.Rules) == 0
}

// setGroupPriceOverride 测试侧直填覆盖（不经事务；装载/解析用例用）。
func (f *fakeStore) setGroupPriceOverride(ov *domain.GroupPriceOverride) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.groupPriceOverrides[ov.GroupID] == nil {
		f.groupPriceOverrides[ov.GroupID] = make(map[string]*domain.GroupPriceOverride)
	}
	f.groupPriceOverrides[ov.GroupID][ov.Model] = cloneGroupPriceOverride(ov)
}

// --- fakeTx：TxStore 6 方法 ---

func (t *fakeTx) LockGroupPriceWrites(_ context.Context, groupID int64) error {
	t.groupPriceCallOrder = append(t.groupPriceCallOrder, groupPriceCallLock)
	t.groupPriceLockOrder = append(t.groupPriceLockOrder, groupID)
	return nil
}

func (t *fakeTx) GetGroupPriceOverride(_ context.Context, groupID int64, model string) (*domain.GroupPriceOverride, error) {
	t.groupPriceCallOrder = append(t.groupPriceCallOrder, groupPriceCallGet)
	if ov, ok := t.groupPriceOverrides[groupID][model]; ok && !groupOverrideHasNoRules(ov) {
		return cloneGroupPriceOverride(ov), nil
	}
	return nil, fmt.Errorf("%w: group=%d model=%q", repository.ErrNotFound, groupID, model)
}

func (t *fakeTx) CountGroupPriceOverrides(_ context.Context, groupID int64) (int64, int64, error) {
	t.groupPriceCallOrder = append(t.groupPriceCallOrder, groupPriceCallCount)
	var models, rules int64
	for _, ov := range t.groupPriceOverrides[groupID] {
		if groupOverrideHasNoRules(ov) {
			continue // EXISTS 口径：零子行父行不计模型数（与真实仓储一致，M4）
		}
		models++
		rules += int64(len(ov.Rules))
	}
	return models, rules, nil
}

func (t *fakeTx) ReplaceGroupPriceOverride(_ context.Context, groupID int64, model string,
	mode *domain.PriceMode, rules []*domain.PriceVariant) (*domain.GroupPriceOverride, error) {
	t.groupPriceCallOrder = append(t.groupPriceCallOrder, groupPriceCallReplace)
	// 时间戳保真（P3 审 I1）：真实仓储 Replace 同事务回读取持久化 created_at/
	// updated_at；fake 用固定夹具时间填同一份值，让 PUT 回显与随后 GET 一致。
	now := fakeGroupPriceRuleTime
	for _, rule := range rules {
		if rule == nil {
			continue
		}
		rule.CreatedAt, rule.UpdatedAt = now, now
	}
	ov := &domain.GroupPriceOverride{GroupID: groupID, Model: model, Mode: mode, Rules: rules}
	t.groupPriceOverrides[groupID] = ensureGroupPriceModelMap(t.groupPriceOverrides[groupID])
	t.groupPriceOverrides[groupID][model] = cloneGroupPriceOverride(ov)
	return cloneGroupPriceOverride(ov), nil
}

func (t *fakeTx) DeleteGroupPriceOverride(_ context.Context, groupID int64, model string) error {
	t.groupPriceCallOrder = append(t.groupPriceCallOrder, groupPriceCallDelete)
	delete(t.groupPriceOverrides[groupID], model)
	return nil
}

// fakeGroupPriceRuleTime 规则时间戳夹具（仓库纪律：不注入 time.Now；PUT 回显与
// GET 一致性只要求同一份持久化值）。
var fakeGroupPriceRuleTime = time.Date(2026, 8, 24, 12, 0, 0, 0, time.UTC)

const (
	groupPriceCallLock    = "lock"
	groupPriceCallGet     = "get"
	groupPriceCallCount   = "count"
	groupPriceCallReplace = "replace"
	groupPriceCallDelete  = "delete"
)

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

// ensureGroupPriceModelMap 保证 groupID 的 model→覆盖 map 存在（写面首写场景）。
func ensureGroupPriceModelMap(m map[string]*domain.GroupPriceOverride) map[string]*domain.GroupPriceOverride {
	if m == nil {
		return make(map[string]*domain.GroupPriceOverride)
	}
	return m
}

// cloneGroupPriceOverride 深拷贝一层：覆盖结构 + Rules 切片 + 每条规则结构体。
// 规则内的指针（条件/效果值）与真实仓储读面一样是不可变快照语义，不逐指针深拷。
//
// Rules 按 Seq 升序返回（真实仓储 `ORDER BY … r.seq`，首中即停依赖该序）；
// 相等 Seq 用 stable 保持插入序——真实表有 `(override_id, seq)` 唯一约束，等 Seq
// 只可能出现在测试直填的非法夹具里，stable 让 fake 行为可预测而不是随机 map 序。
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
