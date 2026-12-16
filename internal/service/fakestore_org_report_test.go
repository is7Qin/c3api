// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package service

// fakestore_org_report_test.go 是组织报表轴（P5）的 store 替身（让 *fakeStore 继续
// 满足 service.Store）。报表是**纯只读桶读面**：行为验收在真库
// （internal/repository/org_reports_pg_test.go 的恒等式 / DROP 分区 /
// stats_org_buckets*_test 的分区裁剪与基数上界），本替身只给服务层用例（K17 天数
// 上限、默认窗口、404 语义、汇总口径）提供可控事实。
//
// 桶事实直接复用 fakeStore.entityStats（entity_type='org'/'key'）与
// orgGroupHourly（usage_org_group_hourly 语义），**不另造** `map[org]daily` 的平行
// 事实——替身若与真实读面形态不同，服务层用例就只是在测替身。

import (
	"context"
	"slices"
	"sort"
	"time"

	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/internal/repository"
)

// GetOrgWalletFacts 对账事实替身：未种数据 ⇒ ErrNotFound（钱包行恒存在 ⇒ 只剩数据损坏）。
func (f *fakeStore) GetOrgWalletFacts(ctx context.Context, orgID int64) (*domain.OrgWalletFacts, error) {
	if facts, ok := f.orgWalletFacts[orgID]; ok && facts != nil {
		c := *facts
		return &c, nil
	}
	return nil, repository.ErrNotFound
}

// OrgUsageByDayAndModel 组织用量桶替身（entity_type='org'）：按 UTC 日 × model 折叠，
// 语义与 repository.stat_org_query_repo.go 同形（同日/同模型累加、按日升序、
// 按模型名升序）。
func (f *fakeStore) OrgUsageByDayAndModel(ctx context.Context, orgID int64, from, to time.Time, model string) ([]domain.OrgUsageDay, []domain.OrgUsageModel, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	dayIdx := map[time.Time]int{}
	modelIdx := map[string]int{}
	daily := make([]domain.OrgUsageDay, 0, 8)
	models := make([]domain.OrgUsageModel, 0, 8)
	for _, b := range f.entityStats {
		if b.EntityType != "org" || b.EntityID != orgID {
			continue
		}
		if b.BucketTime.Before(from) || !b.BucketTime.Before(to) {
			continue
		}
		if model != "" && b.Model != model {
			continue
		}
		day := b.BucketTime.UTC().Truncate(24 * time.Hour)
		i, ok := dayIdx[day]
		if !ok {
			i = len(daily)
			dayIdx[day] = i
			daily = append(daily, domain.OrgUsageDay{Day: day})
		}
		m := measuresOfEntityBucket(b)
		if err := daily[i].Add(m); err != nil {
			return nil, nil, err
		}
		j, ok := modelIdx[b.Model]
		if !ok {
			j = len(models)
			modelIdx[b.Model] = j
			models = append(models, domain.OrgUsageModel{Model: b.Model})
		}
		if err := models[j].Add(m); err != nil {
			return nil, nil, err
		}
	}
	sort.SliceStable(daily, func(i, j int) bool { return daily[i].Day.Before(daily[j].Day) })
	sort.SliceStable(models, func(i, j int) bool { return models[i].Model < models[j].Model })
	return daily, models, nil
}

// OrgUsageByGroup 组织×分组用量的桶替身：**小时桶 + 读时合成 UTC 日**（与真实读面
// 同形：`bucket_time` 落窗口、`(day, group)` 折一行）。替身若直接存日行，服务层
// 用例就不再覆盖「小时→日」这一折（round-1 修正的核心），所以这里保持小时语义。
//
// 与真实读面同步的**有界语义（F2）**：groupID == 0 ⇒ 只回窗口内按组聚合（daily 为
// 空切片）；groupID > 0 ⇒ 只回该组的按日序列 + 该组一行窗口汇总。永不返回天×组全交叉。
func (f *fakeStore) OrgUsageByGroup(ctx context.Context, orgID int64, from, to time.Time, groupID int64) ([]domain.OrgUsageGroupDay, []domain.OrgUsageGroup, domain.OrgUsageGroupWindow, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	type dayGroupKey struct {
		day     time.Time
		groupID int64
	}
	rowIdx := map[dayGroupKey]int{}
	dayRows := make([]domain.OrgUsageGroupDay, 0, 8)
	groupIdx := map[int64]int{}
	groups := make([]domain.OrgUsageGroup, 0, 8)
	for _, b := range f.orgGroupHourly {
		if b.OrgID != orgID {
			continue
		}
		if groupID > 0 && b.GroupID != groupID {
			continue
		}
		if b.BucketTime.Before(from) || !b.BucketTime.Before(to) {
			continue
		}
		m := domain.OrgUsageMeasures{
			Requests: b.RequestCount, Errors: b.ErrorCount,
			InputTokens: b.InputTokens, OutputTokens: b.OutputTokens,
			TotalTokens: b.TotalTokens, Cost: b.Cost,
		}
		if groupID > 0 {
			day := b.BucketTime.UTC().Truncate(24 * time.Hour)
			key := dayGroupKey{day: day, groupID: b.GroupID}
			if i, ok := rowIdx[key]; ok {
				if err := dayRows[i].Add(m); err != nil {
					return nil, nil, domain.OrgUsageGroupWindow{}, err
				}
			} else {
				rowIdx[key] = len(dayRows)
				dayRows = append(dayRows, domain.OrgUsageGroupDay{Day: day, GroupID: b.GroupID, OrgUsageMeasures: m})
			}
		}
		i, ok := groupIdx[b.GroupID]
		if !ok {
			i = len(groups)
			groupIdx[b.GroupID] = i
			groups = append(groups, domain.OrgUsageGroup{GroupID: b.GroupID})
		}
		if err := groups[i].Add(m); err != nil {
			return nil, nil, domain.OrgUsageGroupWindow{}, err
		}
	}
	sort.SliceStable(dayRows, func(i, j int) bool {
		if !dayRows[i].Day.Equal(dayRows[j].Day) {
			return dayRows[i].Day.Before(dayRows[j].Day)
		}
		return dayRows[i].GroupID < dayRows[j].GroupID
	})
	sort.SliceStable(groups, func(i, j int) bool { return groups[i].GroupID < groups[j].GroupID })
	// 窗口总量与真实仓储同语义：**LIMIT 之前**的精确总和 + 分组总数（替身不截断，
	// 但 TotalGroups 必须与 groups 行数一致——服务层据它算 truncated）。
	var window domain.OrgUsageGroupWindow
	if groupID == 0 {
		for _, g := range groups {
			if err := window.Add(g.OrgUsageMeasures); err != nil {
				return nil, nil, domain.OrgUsageGroupWindow{}, err
			}
		}
		window.TotalGroups = int64(len(groups))
		return []domain.OrgUsageGroupDay{}, groups, window, nil
	}
	for _, row := range dayRows {
		if err := window.Add(row.OrgUsageMeasures); err != nil {
			return nil, nil, domain.OrgUsageGroupWindow{}, err
		}
	}
	if len(dayRows) > 0 {
		window.TotalGroups = 1
	}
	return dayRows, groups, window, nil
}

// UserKeyUsageByDayAndKey 用户 key 用量桶替身（entity_type='key'）：仅统计 keyIDs 集合。
func (f *fakeStore) UserKeyUsageByDayAndKey(ctx context.Context, keyIDs []int64, from, to time.Time, model string) ([]domain.UserKeyUsageDay, []domain.UserKeyUsage, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(keyIDs) == 0 {
		return nil, nil, nil
	}
	dayIdx := map[time.Time]int{}
	keyIdx := map[int64]int{}
	daily := make([]domain.UserKeyUsageDay, 0, 8)
	keys := make([]domain.UserKeyUsage, 0, len(keyIDs))
	for _, b := range f.entityStats {
		if b.EntityType != "key" || !slices.Contains(keyIDs, b.EntityID) {
			continue
		}
		if b.BucketTime.Before(from) || !b.BucketTime.Before(to) {
			continue
		}
		if model != "" && b.Model != model {
			continue
		}
		day := b.BucketTime.UTC().Truncate(24 * time.Hour)
		i, ok := dayIdx[day]
		if !ok {
			i = len(daily)
			dayIdx[day] = i
			daily = append(daily, domain.UserKeyUsageDay{Day: day})
		}
		m := measuresOfEntityBucket(b)
		if err := daily[i].Add(m); err != nil {
			return nil, nil, err
		}
		j, ok := keyIdx[b.EntityID]
		if !ok {
			j = len(keys)
			keyIdx[b.EntityID] = j
			keys = append(keys, domain.UserKeyUsage{KeyID: b.EntityID})
		}
		if err := keys[j].Add(m); err != nil {
			return nil, nil, err
		}
	}
	sort.SliceStable(daily, func(i, j int) bool { return daily[i].Day.Before(daily[j].Day) })
	return daily, keys, nil
}

// measuresOfEntityBucket 实体桶 → 用量测量列（口径：error_count 是「已交付失败子集」，
// 与真实桶读面的投影一致；未参与列恒不映射）。
func measuresOfEntityBucket(b *domain.EntityStatBucket) domain.OrgUsageMeasures {
	return domain.OrgUsageMeasures{
		Requests:     b.RequestCount,
		Errors:       b.ErrorCount,
		InputTokens:  b.InputTokens,
		OutputTokens: b.OutputTokens,
		TotalTokens:  b.TotalTokens,
		Cost:         b.Cost,
	}
}
