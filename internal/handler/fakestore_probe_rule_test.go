// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package handler

// fakestore_probe_rule_test.go 给 handler 侧的共享 fakeStore 补上探测规则的持久面。
//
// service.Store 是复合接口，新增子接口（ProbeRuleStore）必须在唯一的 fake 上实现；
// attemptChainFakeStore 内嵌 *fakeStore，因此这一处补全覆盖两个 fake。
//
// 默认行为是「空集 + 不报错」：handler 测试关心的是契约搬运（状态码/JSON 形状），
// 需要具体数据时用 probeRules/probeRuleStates 字段注入。

import (
	"context"
	"time"

	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/internal/repository"
)

// ListProbeRules 见 service.ProbeRuleStore。
func (f *fakeStore) ListProbeRules(context.Context) ([]domain.ProbeRule, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]domain.ProbeRule(nil), f.probeRules...), nil
}

// GetProbeRule 见 service.ProbeRuleStore。
func (f *fakeStore) GetProbeRule(_ context.Context, id int64) (domain.ProbeRule, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	rule, ok := f.probeRulesByID[id]
	if !ok {
		return domain.ProbeRule{}, repository.ErrNotFound
	}
	return rule, nil
}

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

// DeleteProbeRule 见 service.ProbeRuleStore。
func (f *fakeStore) DeleteProbeRule(_ context.Context, id int64) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.probeRuleDeleted = id
	return nil
}

// ListEnabledProbeRules 见 service.ProbeRuleStore。
func (f *fakeStore) ListEnabledProbeRules(context.Context) ([]domain.ProbeRule, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]domain.ProbeRule, 0, len(f.probeRules))
	for _, rule := range f.probeRules {
		if rule.Enabled {
			out = append(out, rule)
		}
	}
	return out, nil
}

// DueAndMissing 见 service.ProbeRuleStore。
func (f *fakeStore) DueAndMissing(context.Context, int64, int64, *int64, domain.AccountScope,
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
func (f *fakeStore) AdvanceDueBulk(_ context.Context, rows []repository.AdvanceDue) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.probeRuleAdvanced = append(f.probeRuleAdvanced, rows)
	return nil
}

// ListProbeRuleStates 见 service.ProbeRuleStore。
func (f *fakeStore) ListProbeRuleStates(context.Context, repository.ProbeRuleStateQuery) ([]domain.ProbeRuleState, int64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]domain.ProbeRuleState(nil), f.probeRuleStates...), int64(len(f.probeRuleStates)), nil
}

// AcquireRuleTickLock 见 service.ProbeRuleStore（handler 面不驱动 worker，恒不抢锁）。
func (f *fakeStore) AcquireRuleTickLock(context.Context, int64) (func(), bool, error) {
	return nil, false, nil
}
