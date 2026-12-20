// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package handler

// fakestore_probe_rule_test.go 给 handler 侧的共享 fakeStore 补上探测规则的持久面。
//
// service.Store 是复合接口，新增子接口方法必须在唯一的 fake 上实现；
// attemptChainFakeStore 内嵌 *fakeStore，因此这一处补全覆盖两个 fake。
//
// 默认行为是「空集 + 不报错」：handler 测试关心的是契约搬运（状态码/JSON 形状），
// 需要具体数据时用 probeRules/probeRuleStates/probeAccountConditions 字段注入。

import (
	"context"
	"time"

	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/internal/repository"
)

// ListProbeRules 见 service.ProbeRuleStore。
//
// **必须镜像真实 repo 的 owner 谓词**（probe_rule_repo.go 的 ListProbeRules：
// `WHERE owner_uid = $1`，管理面不拼）。替身若一律返回全量，供应商面作用域的
// handler 用例就恒绿——它测不到任何东西，而真实仓库里忘了拼谓词就是跨租户泄露。
// 这条替换成一个恒返回全量的实现会让 TestProbeRuleSupplierScopeSeesOnlyOwnRules 红。
func (f *fakeStore) ListProbeRules(ctx context.Context) ([]repository.ProbeRuleRow, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	scope := domain.AccountScopeFrom(ctx)
	out := make([]repository.ProbeRuleRow, 0, len(f.probeRules))
	for _, rule := range f.probeRules {
		if scope.Set && rule.OwnerUID != scope.OwnerUID {
			continue
		}
		out = append(out, f.probeRuleRowLocked(rule))
	}
	return out, nil
}

// GetProbeRule 见 service.ProbeRuleStore。
//
// 与 ListProbeRules 同一立场：越域与缺失都是 repository.ErrNotFound（真实 repo
// 就是「你看不到这条规则」，两者不该可区分——那是存在性泄漏面）。
func (f *fakeStore) GetProbeRule(ctx context.Context, id int64) (repository.ProbeRuleRow, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	rule, ok := f.probeRulesByID[id]
	if !ok {
		return repository.ProbeRuleRow{}, repository.ErrNotFound
	}
	if scope := domain.AccountScopeFrom(ctx); scope.Set && rule.OwnerUID != scope.OwnerUID {
		return repository.ProbeRuleRow{}, repository.ErrNotFound
	}
	return f.probeRuleRowLocked(rule), nil
}

// probeRuleRowLocked 按 probeRuleCorrupt / probeRuleLabelsCorrupt 注入解析错误
// （与真 repo 的「同点置位」一致：Err 非 nil ⟺ Corrupt 为真）。
func (f *fakeStore) probeRuleRowLocked(rule domain.ProbeRule) repository.ProbeRuleRow {
	row := repository.ProbeRuleRow{Rule: rule}
	if f.probeRuleCorrupt[rule.ID] {
		row.Rule.Targets = domain.ProbeTargets{}
		row.Rule.TargetsCorrupt = true
		row.TargetsErr = probeRuleCorruptErr{}
	}
	if f.probeRuleLabelsCorrupt[rule.ID] {
		row.Rule.Labels = domain.ProbeLabels{}
		row.Rule.LabelsCorrupt = true
		row.LabelsErr = probeRuleLabelsCorruptErr{}
	}
	return row
}

// probeRuleLabelsCorruptErr 模拟 domain.ParseLabels 的错误（只用于替身）。
type probeRuleLabelsCorruptErr struct{}

func (probeRuleLabelsCorruptErr) Error() string { return "probe labels: fake corrupt value" }

// probeRuleCorruptErr 模拟 domain.ParseTargets 的错误（只用于替身）。
type probeRuleCorruptErr struct{}

func (probeRuleCorruptErr) Error() string { return "probe targets: fake corrupt value" }

// CreateProbeRule 见 service.ProbeRuleStore。
func (f *fakeStore) CreateProbeRule(_ context.Context, in domain.ProbeRule) (domain.ProbeRule, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.probeRuleCreateErr != nil {
		return domain.ProbeRule{}, f.probeRuleCreateErr
	}
	in.ID = 1
	in.Revision = 1
	f.probeRuleCreated = &in
	return in, nil
}

// UpdateProbeRule 见 service.ProbeRuleStore。
func (f *fakeStore) UpdateProbeRule(_ context.Context, id int64, in domain.ProbeRule) (domain.ProbeRule, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	in.ID = id
	in.Revision = 2
	return in, nil
}

// DeleteProbeRule 见 service.ProbeRuleStore（越域/缺失 ⇒ ErrNotFound；handler 面不
// 关心回传的历史命中集，刷新在 service 侧）。
func (f *fakeStore) DeleteProbeRule(_ context.Context, id int64) ([]int64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if _, ok := f.probeRulesByID[id]; !ok {
		return nil, repository.ErrNotFound
	}
	f.probeRuleDeleted = id
	return nil, nil
}

// ListEnabledProbeRules 见 service.ProbeRuleStore。
func (f *fakeStore) ListEnabledProbeRules(context.Context) ([]repository.ProbeRuleRow, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]repository.ProbeRuleRow, 0, len(f.probeRules))
	for _, rule := range f.probeRules {
		if rule.Enabled {
			out = append(out, f.probeRuleRowLocked(rule))
		}
	}
	return out, nil
}

// DueAndMissing 见 service.ProbeRuleStore。
func (f *fakeStore) DueAndMissing(context.Context, int64, int64, domain.ProbeTargets, domain.AccountScope,
	time.Time, int) ([]repository.DueRow, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.probeRuleDue, nil
}

// SaveState 见 service.ProbeRuleStore。
func (f *fakeStore) SaveState(_ context.Context, s domain.ProbeRuleState) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.probeRuleSavedStates = append(f.probeRuleSavedStates, s)
	return nil
}

// AdvanceDueBulk 见 service.ProbeRuleStore。
func (f *fakeStore) AdvanceDueBulk(_ context.Context, rows []repository.AdvanceDue) (int64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.probeRuleAdvanced = append(f.probeRuleAdvanced, rows)
	return int64(len(rows)), nil
}

func (*fakeStore) ListProbeRuleGrid(context.Context, string, int, int) ([]repository.ProbeRuleGridCell, int64, error) {
	panic("unexpected grid read; use probePGBase")
}

// ListProbeRuleStates 见 service.ProbeRuleStore。
//
// 记录最近一次收到的 query（**追加**而不是只留最后一次：同一用例会连打「缺席 /
// 非法 / 合法」多次，只看最后一次就分不清哪一次丢了态）。这是 handler 层
// 「query 参数到底有没有传到 service」的唯一断言面——不记录的话，「rule_id 被
// 丢掉了」与「筛选恰好没命中任何行」在响应上完全一样。
func (f *fakeStore) ListProbeRuleStates(_ context.Context, q repository.ProbeRuleStateQuery) ([]domain.ProbeRuleState, int64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.probeRuleStateQueries = append(f.probeRuleStateQueries, q)
	return append([]domain.ProbeRuleState(nil), f.probeRuleStates...), int64(len(f.probeRuleStates)), nil
}

// AcquireRuleTickLock 见 service.ProbeRuleStore（handler 面不驱动 worker，恒不抢锁）。
func (f *fakeStore) AcquireRuleTickLock(context.Context, int64) (func(), bool, error) {
	return nil, false, nil
}

// CountProbeTargetMatches 见 service.ProbeRuleStore。
//
// 缺省「每个引用命中 1」；需要 unmatched 的用例显式注入 0。
func (f *fakeStore) CountProbeTargetMatches(_ context.Context, targets domain.ProbeTargets,
	_ domain.AccountScope) (map[repository.ProbeTargetRef]int64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.probeTargetMatchQueries = append(f.probeTargetMatchQueries, targets)
	out := make(map[repository.ProbeTargetRef]int64, len(targets.Groups)+len(targets.Templates)+len(targets.Accounts))
	for _, dim := range []struct {
		name string
		ids  []int64
	}{
		{domain.ProbeTargetDimGroups, targets.Groups},
		{domain.ProbeTargetDimTemplates, targets.Templates},
		{domain.ProbeTargetDimAccounts, targets.Accounts},
	} {
		for _, id := range dim.ids {
			ref := repository.ProbeTargetRef{Dim: dim.name, ID: id}
			if injected, ok := f.probeTargetMatches[ref]; ok {
				out[ref] = injected
				continue
			}
			out[ref] = 1
		}
	}
	return out, nil
}

// RefreshProbeConditions 见 service.ProbeRuleStore（handler 面不会调用它：刷新在
// service/worker 侧；这里只为满足复合接口）。
func (f *fakeStore) RefreshProbeConditions(context.Context, []int64) (int64, error) {
	return 0, nil
}

// ListAccountConditions 见 service.ProbeRuleStore。
func (f *fakeStore) ListAccountConditions(_ context.Context, accountID int64) ([]domain.AccountCondition, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.probeAccountConditionsIDs = append(f.probeAccountConditionsIDs, accountID)
	if f.probeAccountConditionsErr != nil {
		return nil, f.probeAccountConditionsErr
	}
	return append([]domain.AccountCondition(nil), f.probeAccountConditions...), nil
}

// AccountConditionLabels 见 service.ProbeRuleStore。
//
// labels 的 fresh 判据（probed_at + 双向 fencing）与求值是**仓储 SQL 的事实**，由 PG
// 用例钉住；handler 面只关心这个 map 被原样搬进响应的 `labels`（空 map 不是 null）。
func (f *fakeStore) AccountConditionLabels(_ context.Context, accountID int64) (map[string]string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.probeConditionLabelIDs = append(f.probeConditionLabelIDs, accountID)
	if f.probeLabelsErr != nil {
		return nil, f.probeLabelsErr
	}
	out := make(map[string]string, len(f.probeLabels))
	for k, v := range f.probeLabels {
		out[k] = v
	}
	return out, nil
}
