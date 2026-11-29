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

// 下面这些字段由需要探测规则行为的用例按需赋值；零值 = 空实现。
type fakeStoreProbeRules struct {
	probeRules          []domain.ProbeRule
	probeRuleByID       map[int64]domain.ProbeRule
	probeRulesErr       error
	probeRuleStates     []domain.ProbeRuleState
	probeRuleStatesErr  error
	probeRuleSavedState []domain.ProbeRuleState
	probeRuleDueRows    []repository.DueRow
	probeRuleDueErr     error
	// probeRuleDueGroup / probeRuleDueCalls 记录 DueAndMissing 收到的分组与调用
	// 次数（nil = 调用方要「全部账号」）。命中集判定的唯一断言面就在这里。
	probeRuleDueGroup *int64
	probeRuleDueCalls int
	// probeRuleGroupErr 注入 GetGroup 的失败（nil = 按 groups 表查找）。
	// 分组存活状态「读不出来」是**唯一**不得退化为全部账号的情形，必须能注入。
	// GetGroup 的实现在 fakestore_test.go（fakeStore 的组面就在那里）。
	probeRuleGroupErr  error
	probeRuleLockOK    bool
	probeRuleLockErr   error
	probeRuleAdvanced  [][]repository.AdvanceDue
	capturedRuleScope  domain.AccountScope
	capturedRuleLatest int64
	probeRuleCreated   domain.ProbeRule
	// probeRuleUpdated 记录 UpdateProbeRule 收到的 in（含归一后的 GroupID）。
	// 没有它，「update 路径也把 0 归一成 NULL」只能去读 probeRuleCreated——
	// 那还是上一次 create 的值，断言恒真，等于没测。
	probeRuleUpdated    domain.ProbeRule
	probeRuleUpdateID   int64
	probeRuleDeleteID   int64
	probeRuleLastNextAt time.Time
}

// ListProbeRules 见 ProbeRuleStore。
func (f *fakeStore) ListProbeRules(context.Context) ([]domain.ProbeRule, error) {
	if f.probeRulesErr != nil {
		return nil, f.probeRulesErr
	}
	return f.probeRules, nil
}

// GetProbeRule 见 ProbeRuleStore。
func (f *fakeStore) GetProbeRule(_ context.Context, id int64) (domain.ProbeRule, error) {
	if f.probeRulesErr != nil {
		return domain.ProbeRule{}, f.probeRulesErr
	}
	if rule, ok := f.probeRuleByID[id]; ok {
		return rule, nil
	}
	return domain.ProbeRule{}, repository.ErrNotFound
}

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
	f.probeRuleUpdateID = id
	in.ID = id
	in.Revision = 2
	f.probeRuleUpdated = in
	return in, nil
}

// DeleteProbeRule 见 ProbeRuleStore。
func (f *fakeStore) DeleteProbeRule(_ context.Context, id int64) error {
	if f.probeRulesErr != nil {
		return f.probeRulesErr
	}
	f.probeRuleDeleteID = id
	return nil
}

// ListEnabledProbeRules 见 ProbeRuleStore（worker 面）。
func (f *fakeStore) ListEnabledProbeRules(context.Context) ([]domain.ProbeRule, error) {
	if f.probeRulesErr != nil {
		return nil, f.probeRulesErr
	}
	out := make([]domain.ProbeRule, 0, len(f.probeRules))
	for _, rule := range f.probeRules {
		if rule.Enabled {
			out = append(out, rule)
		}
	}
	return out, nil
}

// DueAndMissing 见 ProbeRuleStore。
//
// 分组三态必须被记下来（软删 ⇒ nil 与「仍然过滤该组」只能靠它区分）。拷贝值而
// 不是保存调用方的指针：调用方（Service）手里那个指针可能被后续代码改写。
func (f *fakeStore) DueAndMissing(_ context.Context, _ int64, ruleRevision int64, groupID *int64,
	ownerScope domain.AccountScope, _ time.Time, _ int) ([]repository.DueRow, error) {
	f.capturedRuleScope = ownerScope
	f.capturedRuleLatest = ruleRevision
	f.probeRuleDueCalls++
	f.probeRuleDueGroup = nil
	if groupID != nil {
		v := *groupID
		f.probeRuleDueGroup = &v
	}
	return f.probeRuleDueRows, f.probeRuleDueErr
}

// SaveState 见 ProbeRuleStore。
func (f *fakeStore) SaveState(_ context.Context, state domain.ProbeRuleState) error {
	f.probeRuleSavedState = append(f.probeRuleSavedState, state)
	f.probeRuleLastNextAt = state.NextDueAt
	return nil
}

// AdvanceDueBulk 见 ProbeRuleStore。
func (f *fakeStore) AdvanceDueBulk(_ context.Context, rows []repository.AdvanceDue) (int64, error) {
	f.probeRuleAdvanced = append(f.probeRuleAdvanced, rows)
	if len(rows) > 0 {
		f.probeRuleLastNextAt = rows[0].NextDue
	}
	// 替身按「全部命中」回报：它不模拟 revision fencing（那是真库的职责，见
	// probe_rule_state_pg_test.go）。返回真实行数而不是恒 0，否则任何依赖它的
	// 断言都会在这个替身上恒假。
	return int64(len(rows)), nil
}

// ListProbeRuleStates 见 ProbeRuleStore。
func (f *fakeStore) ListProbeRuleStates(_ context.Context, _ repository.ProbeRuleStateQuery) ([]domain.ProbeRuleState, int64, error) {
	if f.probeRuleStatesErr != nil {
		return nil, 0, f.probeRuleStatesErr
	}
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
