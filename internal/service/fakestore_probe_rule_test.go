// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package service

// fakestore_probe_rule_test.go 给共享的 fakeStore 补上探测规则的持久面。
//
// 为什么补在 fakeStore 上而不是新造一个：service.Store 是**复合接口**，任何
// 嵌进去的子接口都必须在唯一那个 fake 上实现。新造一个 fake 会让「谁实现了
// Store」变成两个，反而更难确认。这里的默认行为是「空实现 + 返回零值」——
// 需要具体行为的用例直接覆写字段（与 fakeStore 其余部分的纪律一致）。

import (
	"context"
	"time"

	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/internal/repository"
)

// fakeStoreProbeRules 是探测规则面的可注入字段（零值 = 空实现）。
type fakeStoreProbeRules struct {
	// probeRules 是 ListProbeRules/ListEnabledProbeRules 的**干净**规则集；
	// probeRuleCorrupt 里的 id 会以「targets 解析失败」的 ProbeRuleRow 出现
	// （一条脏规则不该让整页 500，也不该让 worker 整 tick 停摆）。
	probeRules       []domain.ProbeRule
	probeRuleCorrupt map[int64]bool
	probeRuleByID    map[int64]domain.ProbeRule
	probeRulesErr    error

	probeRuleStates    []domain.ProbeRuleState
	probeRuleStatesErr error
	// probeRuleStateQueries 记录 ListProbeRuleStates 收到的 query（历史命中集与
	// labels 现算都要靠它区分「读的是哪一问」）。
	probeRuleStateQueries []repository.ProbeRuleStateQuery

	probeRuleSavedState []domain.ProbeRuleState
	probeRuleDueRows    []repository.DueRow
	probeRuleDueErr     error
	// probeRuleDueTargets 记录 DueAndMissing 收到的**选择器**（命中集判定的唯一
	// 断言面：nil/空 = 该 owner 名下全部账号）。
	probeRuleDueTargets domain.ProbeTargets
	probeRuleDueCalls   int
	capturedRuleScope   domain.AccountScope
	capturedRuleLatest  int64

	probeRuleLockOK   bool
	probeRuleLockErr  error
	probeRuleAdvanced [][]repository.AdvanceDue
	probeRuleCreated  domain.ProbeRule
	probeRuleUpdated  domain.ProbeRule
	probeRuleUpdateID int64
	probeRuleDeleteID int64
	// probeRuleDeleteAccounts 是 DeleteProbeRule 回传的「删除前历史命中集」：删除后
	// 状态行已随 CASCADE 消失，service 只能靠这个返回值刷新（与编辑路径的分工点）。
	probeRuleDeleteAccounts []int64
	probeRuleTargetErr      map[int64]error

	// probeTargetMatches 是 CountProbeTargetMatches 的返回（缺省 = 全部命中 1）。
	probeTargetMatches    map[repository.ProbeTargetRef]int64
	probeTargetMatchesErr error
	// probeTargetMatchQueries 记录每次 CountProbeTargetMatches 收到的选择器
	// （**整页一次往返**这条只能用调用次数钉住）。
	probeTargetMatchQueries []domain.ProbeTargets

	// probeConditionCalls 记录每次 RefreshProbeConditions 的账号批；返回的删除
	// 行数由 probeConditionDeleted 注入。
	probeConditionCalls   [][]int64
	probeConditionDeleted int64
	probeConditionErr     error
	// probeConditionCtxErr / probeConditionHasDeadline 记录刷新收到 ctx 的状态：
	// 「请求 ctx 已取消仍刷新」与「刷新有期限」两条判据只能在这个边界上钉住。
	probeConditionCtxErr      error
	probeConditionHasDeadline bool

	// probeAccountConditions 是 ListAccountConditions 的返回；probeAccountConditionsErr
	// 注入 DB 故障（读面必须 500，不能返回空列表伪装「无条件」）。
	probeAccountConditions    []domain.AccountCondition
	probeAccountConditionsErr error
	probeAccountConditionsIDs []int64

	// probeLabels / probeLabelsErr 是 labels 现算判据（AccountConditionLabels）的
	// 返回与故障注入；probeConditionLabelIDs 记录每次收到的账号（「labels 走的是 fresh
	// 判据而不是状态列表的 label 筛选」只能在这个替身边界上钉住）。
	//
	// 替身的返回值就是**求值结果**（key → value）：求值本身（Match / SQL 谓词）是
	// domain 与仓储 SQL 的事实，由 domain 单测与 PG 用例钉住；这里只钉「服务面问的是
	// 哪一问、搬得对不对」。
	probeLabels            map[string]string
	probeLabelsErr         error
	probeConditionLabelIDs []int64
}

// ListProbeRules 见 ProbeRuleStore。
func (f *fakeStore) ListProbeRules(context.Context) ([]repository.ProbeRuleRow, error) {
	if f.probeRulesErr != nil {
		return nil, f.probeRulesErr
	}
	return f.probeRuleRows(f.probeRules), nil
}

// GetProbeRule 见 ProbeRuleStore。
func (f *fakeStore) GetProbeRule(_ context.Context, id int64) (repository.ProbeRuleRow, error) {
	if f.probeRulesErr != nil {
		return repository.ProbeRuleRow{}, f.probeRulesErr
	}
	rule, ok := f.probeRuleByID[id]
	if !ok {
		return repository.ProbeRuleRow{}, repository.ErrNotFound
	}
	return f.probeRuleRow(rule), nil
}

// probeRuleRows 把规则集投影成读面行（含注入的 targets 解析错误）。
func (f *fakeStore) probeRuleRows(rules []domain.ProbeRule) []repository.ProbeRuleRow {
	out := make([]repository.ProbeRuleRow, 0, len(rules))
	for _, rule := range rules {
		out = append(out, f.probeRuleRow(rule))
	}
	return out
}

// probeRuleRow 按 probeRuleCorrupt 注入 TargetsErr（与真 repo 同点置位
// TargetsCorrupt）。
func (f *fakeStore) probeRuleRow(rule domain.ProbeRule) repository.ProbeRuleRow {
	row := repository.ProbeRuleRow{Rule: rule}
	if f.probeRuleCorrupt[rule.ID] {
		row.Rule.Targets = domain.ProbeTargets{}
		row.Rule.TargetsCorrupt = true
		row.TargetsErr = errFakeTargetsCorrupt
	}
	return row
}

// errFakeTargetsCorrupt 模拟 domain.ParseTargets 的错误（只用于替身）。
var errFakeTargetsCorrupt = errorString("probe targets: fake corrupt value")

// errFakeLabelsCorrupt 是 labels 脏值的独立注入点（与 targets 不同位）。
var errFakeLabelsCorrupt = errorString("probe labels: fake corrupt value")

// errorString 是测试用的最小 error 实现（避免为一行引入 errors.New 的包级变量
// 命名冲突）。
type errorString string

func (e errorString) Error() string { return string(e) }

// CreateProbeRule 见 ProbeRuleStore。
func (f *fakeStore) CreateProbeRule(_ context.Context, in domain.ProbeRule) (domain.ProbeRule, error) {
	if f.probeRulesErr != nil {
		return domain.ProbeRule{}, f.probeRulesErr
	}
	in.ID = 1
	in.Revision = 1
	f.probeRuleCreated = in
	return in, nil
}

// UpdateProbeRule 见 ProbeRuleStore。
func (f *fakeStore) UpdateProbeRule(_ context.Context, id int64, in domain.ProbeRule) (domain.ProbeRule, error) {
	if f.probeRulesErr != nil {
		return domain.ProbeRule{}, f.probeRulesErr
	}
	if err, ok := f.probeRuleTargetErr[id]; ok {
		return domain.ProbeRule{}, err
	}
	f.probeRuleUpdateID = id
	in.ID = id
	in.Revision = 2
	f.probeRuleUpdated = in
	return in, nil
}

// DeleteProbeRule 见 ProbeRuleStore。
//
// 越域/缺失必须与真 repo 同形（repository.ErrNotFound 且**不**回传任何账号）：
// §6 的「他人规则 id ⇒ 404 且不刷新」只能在替身上精确断言。回传的命中集由
// probeRuleDeleteAccounts 注入——删除后状态行已随 CASCADE 消失，service 拿不到
// 别的来源（这一点与编辑路径不同，正是两个刷新入口的分工）。
func (f *fakeStore) DeleteProbeRule(_ context.Context, id int64) ([]int64, error) {
	if f.probeRulesErr != nil {
		return nil, f.probeRulesErr
	}
	if _, ok := f.probeRuleByID[id]; !ok {
		return nil, repository.ErrNotFound
	}
	f.probeRuleDeleteID = id
	return append([]int64(nil), f.probeRuleDeleteAccounts...), nil
}

// ListEnabledProbeRules 见 probeRuleStore（worker 面）。
func (f *fakeStore) ListEnabledProbeRules(context.Context) ([]repository.ProbeRuleRow, error) {
	if f.probeRulesErr != nil {
		return nil, f.probeRulesErr
	}
	enabled := make([]domain.ProbeRule, 0, len(f.probeRules))
	for _, rule := range f.probeRules {
		if rule.Enabled {
			enabled = append(enabled, rule)
		}
	}
	return f.probeRuleRows(enabled), nil
}

// DueAndMissing 见 ProbeRuleStore。
//
// 选择器必须被记下来（脏值 fail-closed 与「空选择器 = 全部账号」只能靠它区分）。
func (f *fakeStore) DueAndMissing(_ context.Context, _ int64, ruleRevision int64, targets domain.ProbeTargets,
	ownerScope domain.AccountScope, _ time.Time, _ int) ([]repository.DueRow, error) {
	f.capturedRuleScope = ownerScope
	f.capturedRuleLatest = ruleRevision
	f.probeRuleDueCalls++
	f.probeRuleDueTargets = targets
	return f.probeRuleDueRows, f.probeRuleDueErr
}

// SaveState 见 ProbeRuleStore。
func (f *fakeStore) SaveState(_ context.Context, state domain.ProbeRuleState) error {
	f.probeRuleSavedState = append(f.probeRuleSavedState, state)
	return nil
}

// AdvanceDueBulk 见 ProbeRuleStore。
func (f *fakeStore) AdvanceDueBulk(_ context.Context, rows []repository.AdvanceDue) (int64, error) {
	f.probeRuleAdvanced = append(f.probeRuleAdvanced, rows)
	// 替身按「全部命中」回报：它不模拟 revision fencing（那是真库的职责）。
	return int64(len(rows)), nil
}

func (*fakeStore) ListProbeRuleGrid(context.Context, string, int, int) ([]repository.ProbeRuleGridCell, int64, error) {
	panic("unexpected grid read; history uses ListProbeRuleStates")
}

// ListProbeRuleStates 见 ProbeRuleStore。
func (f *fakeStore) ListProbeRuleStates(_ context.Context, q repository.ProbeRuleStateQuery) ([]domain.ProbeRuleState, int64, error) {
	if f.probeRuleStatesErr != nil {
		return nil, 0, f.probeRuleStatesErr
	}
	f.probeRuleStateQueries = append(f.probeRuleStateQueries, q)
	return f.probeRuleStates, int64(len(f.probeRuleStates)), nil
}

// AcquireRuleTickLock 见 ProbeRuleStore。
func (f *fakeStore) AcquireRuleTickLock(context.Context, int64) (func(), bool, error) {
	if f.probeRuleLockErr != nil {
		return nil, false, f.probeRuleLockErr
	}
	if !f.probeRuleLockOK {
		return nil, false, nil
	}
	return func() {}, true, nil
}

// CountProbeTargetMatches 见 ProbeRuleStore。
//
// 缺省（未注入）返回「每个引用命中 1」，这样未被用例关心的规则摘要恒为「全都
// 命中」——需要 unmatched 的用例必须显式注入 0。
func (f *fakeStore) CountProbeTargetMatches(_ context.Context, targets domain.ProbeTargets,
	_ domain.AccountScope) (map[repository.ProbeTargetRef]int64, error) {
	if f.probeTargetMatchesErr != nil {
		return nil, f.probeTargetMatchesErr
	}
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
			if _, injected := f.probeTargetMatches[ref]; injected {
				out[ref] = f.probeTargetMatches[ref]
				continue
			}
			out[ref] = 1
		}
	}
	return out, nil
}

// RefreshProbeConditions 见 ProbeRuleStore。
//
// 同时记下刷新 ctx 的取消状态与期限：两条写路径（编辑/删除）都必须传
// WithTimeout(WithoutCancel(请求 ctx))，这条断言只有在替身边界上才可能。
func (f *fakeStore) RefreshProbeConditions(ctx context.Context, accountIDs []int64) (int64, error) {
	f.probeConditionCalls = append(f.probeConditionCalls, append([]int64(nil), accountIDs...))
	f.probeConditionCtxErr = ctx.Err()
	_, f.probeConditionHasDeadline = ctx.Deadline()
	if f.probeConditionErr != nil {
		return 0, f.probeConditionErr
	}
	return f.probeConditionDeleted, nil
}

// ListAccountConditions 见 ProbeRuleStore。
func (f *fakeStore) ListAccountConditions(_ context.Context, accountID int64) ([]domain.AccountCondition, error) {
	f.probeAccountConditionsIDs = append(f.probeAccountConditionsIDs, accountID)
	if f.probeAccountConditionsErr != nil {
		return nil, f.probeAccountConditionsErr
	}
	return f.probeAccountConditions, nil
}

// AccountConditionLabels 见 ProbeRuleStore。
//
// 替身只回求值结果：fresh 判据（probed_at + 双向 fencing）与 label 求值是**仓储 SQL
// 的事实**，由 PG 用例钉住（account_conditions_repo_test.go /
// probe_rule_conditions_pg_test.go）；这里要钉的是「服务面问的是哪一问」——labels 必须
// 走本方法，不再借道 ListProbeRuleStates 的 label 筛选（P7-F1）。
func (f *fakeStore) AccountConditionLabels(_ context.Context, accountID int64) (map[string]string, error) {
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
