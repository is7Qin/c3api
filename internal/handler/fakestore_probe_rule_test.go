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
//
// **必须镜像真实 repo 的 owner 谓词**（probe_rule_repo.go 的 ListProbeRules：
// `WHERE owner_uid = $1`，管理面不拼）。替身若一律返回全量，供应商面作用域的
// handler 用例就恒绿——它测不到任何东西，而真实仓库里忘了拼谓词就是跨租户泄露。
// 这条替换成一个恒返回全量的实现会让 TestProbeRuleSupplierScopeSeesOnlyOwnRules 红。
func (f *fakeStore) ListProbeRules(ctx context.Context) ([]domain.ProbeRule, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	scope := domain.AccountScopeFrom(ctx)
	out := make([]domain.ProbeRule, 0, len(f.probeRules))
	for _, rule := range f.probeRules {
		if scope.Set && rule.OwnerUID != scope.OwnerUID {
			continue
		}
		out = append(out, rule)
	}
	return out, nil
}

// GetProbeRule 见 service.ProbeRuleStore。
//
// 与 ListProbeRules 同一立场：越域与缺失都是 repository.ErrNotFound（真实 repo
// 就是「你看不到这条规则」，两者不该可区分——那是存在性泄漏面）。
func (f *fakeStore) GetProbeRule(ctx context.Context, id int64) (domain.ProbeRule, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	rule, ok := f.probeRulesByID[id]
	if !ok {
		return domain.ProbeRule{}, repository.ErrNotFound
	}
	if scope := domain.AccountScopeFrom(ctx); scope.Set && rule.OwnerUID != scope.OwnerUID {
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
func (f *fakeStore) AdvanceDueBulk(_ context.Context, rows []repository.AdvanceDue) (int64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.probeRuleAdvanced = append(f.probeRuleAdvanced, rows)
	return int64(len(rows)), nil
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
