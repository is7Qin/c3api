// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package service

// probe_rule.go 是探测规则的服务面（spec §5.1 的七条导出方法）。
//
// 这一层做三件事，都不做第四件：
//
//  1. 校验（长度/区间/正则可编译/分组存在）——在**任何**存储读写之前
//  2. 归属（owner 由作用域决定，请求体不携带）
//  3. 旁注（规则测试把上游原文 + 判定旁注一起回执，但**不落库、不推进状态机**）
//
// 它**不**碰路由：规则结论不进 scheduler.RuntimeHealth、不参与选路、不摘账号
// （spec 的边界表第一条）。

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/internal/repository"
)

// ProbeRuleInput 是建/改规则的入参（**不含 owner_uid / revision / 时间戳**）。
//
// 与 domain.ProbeRule 分开是刻意的：请求体里根本不存在 owner 字段，因此「供应商
// 越权建别人规则」这条路径不是被校验拒绝的，而是**不可表达**的。
type ProbeRuleInput struct {
	Name        string
	GroupID     *int64
	Model       string
	Prompt      string
	ExpectRegex string
	IntervalS   int
	Enabled     bool
}

// ProbeRuleStateQuery 是状态格列表的过滤条件。
type ProbeRuleStateQuery struct {
	RuleID       int64
	AccountID    int64
	Outcome      string
	DegradedOnly bool
	Limit        int
	Offset       int
}

// ProbeRuleRunResult 是规则测试的回执（spec §5.1：原样回执 + 判定旁注）。
//
// Skipped=true 表示本轮**没有探测**（字节预算或账号单飞抢不到）：这不是 fail，
// 我们没探它，凭什么说它降智。此时 Verdict 与 Test 都是 nil。
type ProbeRuleRunResult struct {
	Skipped bool
	// Test 是上游原文原样回执（与账号测试同结构）；nil = 没探。
	Test *domain.ProbeResult
	// TestRaw 是原文（规则测试是**人工**路径，允许原文；规则巡检不允许）。
	TestRaw domain.ProbeRawBody
	// Echo 是实际发出的请求回显。
	Echo domain.ProbeEcho
	// Verdict 是判定旁注（不落库）。
	Verdict *domain.ProbeVerdict
	// AccountID 是本次实际探测的账号（0 = 没有可探测账号）。
	AccountID int64
}

// defaultProbeRuleIntervalS 是 interval_s 缺省值（5 分钟）。
//
// 为什么是 300：下限 60 意味着一条规则在 60 秒间隔下会持续占带宽与 token；
// 300 是「够快发现问题、又不至于像压测」的折中。用户可以显式改小到 60。
const defaultProbeRuleIntervalS = 300

// ListProbeRules 列出作用域内全部规则（含已停用）。
//
// 每条都带上**有效作用域**（ScopeEffective）：判据与巡检完全同源
// （resolveProbeRuleGroupID），界面因此只渲染、不判断（C1，见 probe_rule_scope.go）。
func (s *Service) ListProbeRules(ctx context.Context) ([]domain.ProbeRule, error) {
	rules, err := s.store.ListProbeRules(ctx)
	if err != nil {
		return nil, err
	}
	return s.annotateProbeRuleScopes(ctx, rules)
}

// GetProbeRule 取单条（越域/缺失都是 ErrNotFound）。
func (s *Service) GetProbeRule(ctx context.Context, id int64) (*domain.ProbeRule, error) {
	rule, err := s.store.GetProbeRule(ctx, id)
	if err != nil {
		return nil, mapRepoErr(err)
	}
	if err := s.annotateProbeRuleScope(ctx, &rule); err != nil {
		return nil, err
	}
	return &rule, nil
}

// CreateProbeRule 建规则。owner 由作用域决定（repository 侧读取
// domain.AccountScopeFrom），请求体不携带。
func (s *Service) CreateProbeRule(ctx context.Context, in ProbeRuleInput) (*domain.ProbeRule, error) {
	normalized, err := s.validateProbeRuleInput(ctx, in, nil)
	if err != nil {
		return nil, err
	}
	rule, err := s.store.CreateProbeRule(ctx, normalized)
	if err != nil {
		return nil, mapProbeRuleRepoErr(err)
	}
	// 写入的响应同样带作用域：建/改之后界面立刻拿它渲染新行，若这里留空，
	// 前端就必须自己猜一次——那正是 C1 要消灭的第二份判断。
	if err := s.annotateProbeRuleScope(ctx, &rule); err != nil {
		return nil, err
	}
	return &rule, nil
}

// UpdateProbeRule 更新规则（全字段）。任何写操作推进 revision ⇒ 旧状态结论作废。
func (s *Service) UpdateProbeRule(ctx context.Context, id int64, in ProbeRuleInput) (*domain.ProbeRule, error) {
	// 先确认它存在且在作用域内：分组存活校验只在「分组确实变化」时才做，而那需要
	// 库里的现有值（current），所以这一读必须在校验**之前**。
	// 复用同一行做存在性检查，不为此新增第二次读。
	current, err := s.store.GetProbeRule(ctx, id)
	if err != nil {
		return nil, mapRepoErr(err)
	}
	normalized, err := s.validateProbeRuleInput(ctx, in, &current)
	if err != nil {
		return nil, err
	}
	rule, err := s.store.UpdateProbeRule(ctx, id, normalized)
	if err != nil {
		return nil, mapProbeRuleRepoErr(err)
	}
	if err := s.annotateProbeRuleScope(ctx, &rule); err != nil {
		return nil, err
	}
	return &rule, nil
}

// DeleteProbeRule 删规则（状态格随外键级联消失）。
func (s *Service) DeleteProbeRule(ctx context.Context, id int64) error {
	if err := s.store.DeleteProbeRule(ctx, id); err != nil {
		return mapProbeRuleRepoErr(err)
	}
	return nil
}

// ListProbeRuleStates 分页列出状态格（含 total）。
func (s *Service) ListProbeRuleStates(ctx context.Context, q ProbeRuleStateQuery) ([]domain.ProbeRuleState, int64, error) {
	return s.store.ListProbeRuleStates(ctx, repository.ProbeRuleStateQuery{
		RuleID:       q.RuleID,
		AccountID:    q.AccountID,
		Outcome:      q.Outcome,
		DegradedOnly: q.DegradedOnly,
		Limit:        q.Limit,
		Offset:       q.Offset,
	})
}

// RunProbeRuleOnce 跑一次规则测试：**原样回执 + 判定旁注，不落库、不推进状态机**。
//
// 目标账号：in.AccountID >0 用它（必须在该规则命中集内，否则 404）；否则取该规则
// 的**第一个候选账号**（到期最早的）。
//
// 走 ProbeAccountRaw：规则测试是**人工**路径，允许原文（与账号测试同一理由）。
// 规则**巡检**绝不走这条（见 probe_rule_exec.go 与 cmd/server 的门禁）。
func (s *Service) RunProbeRuleOnce(ctx context.Context, id int64, in ProbeRuleRunInput) (ProbeRuleRunResult, error) {
	rule, err := s.store.GetProbeRule(ctx, id)
	if err != nil {
		return ProbeRuleRunResult{}, mapRepoErr(err)
	}

	// 覆盖字段（「改之前先试」）：不落库，只用于本次。
	if in.Model != "" {
		rule.Model = in.Model
	}
	if in.Prompt != "" {
		rule.Prompt = in.Prompt
	}
	if in.ExpectRegex != nil {
		rule.ExpectRegex = *in.ExpectRegex
	}
	if err := validateProbeRuleFields(rule); err != nil {
		return ProbeRuleRunResult{}, err
	}

	// 选账号：显式指定 > 该规则命中集的第一个候选。
	accountID := in.AccountID
	if accountID > 0 {
		allowed, aerr := s.probeRuleAccountInScope(ctx, rule, accountID)
		if aerr != nil {
			return ProbeRuleRunResult{}, aerr
		}
		if !allowed {
			return ProbeRuleRunResult{}, fmt.Errorf("%w: account %d is not targeted by this rule", ErrNotFound, accountID)
		}
	} else {
		accountID, err = s.firstProbeRuleAccount(ctx, rule)
		if err != nil {
			return ProbeRuleRunResult{}, err
		}
		if accountID == 0 {
			// 规则没有命中任何账号：这不是「探测失败」，而是一个空规则。
			return ProbeRuleRunResult{Skipped: true}, nil
		}
	}

	// 人工测试路径：走 ProbeAccountRaw（允许原文），并套用规则路径的两道准入，
	// 这样「按了测试按钮」与「巡检真的会探它」是同一件事。抢不到 ⇒ Skipped。
	res, raw, echo, err := s.probeAccountForRuleRaw(ctx, rule, accountID)
	if err != nil {
		if probeRuleSkipError(err) {
			return ProbeRuleRunResult{Skipped: true, AccountID: accountID}, nil
		}
		return ProbeRuleRunResult{}, err
	}

	// 判定旁注：以「无历史」为前值（测试不推进状态机，因此不看已有状态格）。
	verdict := domain.Judge(rule, *res, domain.ProbeRuleState{
		RuleID: rule.ID, AccountID: accountID,
		IdentityRevision: 1, RuleRevision: rule.Revision,
	})
	return ProbeRuleRunResult{
		Test:      res,
		TestRaw:   raw,
		Echo:      echo,
		Verdict:   &verdict,
		AccountID: accountID,
	}, nil
}

// ProbeRuleRunInput 是规则测试的可选覆盖（空 = 用规则自身字段）。
type ProbeRuleRunInput struct {
	Model       string
	Prompt      string
	ExpectRegex *string
	AccountID   int64
}

// probeAccountForRuleRaw 是 ProbeAccountForRule 的**人工测试**变体：同样过两道
// 准入（字节预算 + 账号单飞），但返回原文与回显。
//
// 它存在是因为「规则测试」按钮必须给管理员看上游原文（与账号测试同一理由），
// 而巡检绝不允许携带原文。两条路径共用同一套准入与同一份前处理。
func (s *Service) probeAccountForRuleRaw(ctx context.Context, rule domain.ProbeRule, accountID int64) (*domain.ProbeResult, domain.ProbeRawBody, domain.ProbeEcho, error) {
	if s.rawProber == nil {
		return nil, domain.ProbeRawBody{}, domain.ProbeEcho{}, fmt.Errorf("service: raw probe prober not configured")
	}
	releaseBudget, ok := s.probeBytes.tryAcquire(probeByteCost(rule))
	if !ok {
		return nil, domain.ProbeRawBody{}, domain.ProbeEcho{}, errProbeSkip
	}
	defer releaseBudget()
	if !s.probeFlight.tryAcquire(accountID) {
		return nil, domain.ProbeRawBody{}, domain.ProbeEcho{}, errProbeSkip
	}
	defer s.probeFlight.release(accountID)

	return s.probeAccountWith(ctx, accountID, AccountProbeRequest{
		Model:  rule.Model,
		Format: domain.FormatOpenAIChat,
		Input:  &rule.Prompt,
	}, s.rawProber.ProbeWithRaw)
}

// probeRuleAccountInScope 报告 accountID 是否在该规则的命中集内。
//
// 判据复用 DueAndMissing（它已经实现了 owner + group + enabled + 软删四道谓词），
// 不再手写第二份「账号是否属于这条规则」的判定——两份判定必然分叉。
func (s *Service) probeRuleAccountInScope(ctx context.Context, rule domain.ProbeRule, accountID int64) (bool, error) {
	groupID, err := resolveProbeRuleGroupID(ctx, s.store, rule)
	if err != nil {
		return false, err
	}
	// 用一个很远的 since 让「未到期」的账号也出现：测试按钮不该因为「刚好没到期」
	// 而报 404。（next_due_at 是调度事实；hit set 是配置事实。）
	due, err := s.store.DueAndMissing(ctx, rule.ID, rule.Revision, groupID,
		ruleAccountScope(rule.OwnerUID), farFutureNow(), 1_000_000)
	if err != nil {
		return false, mapRepoErr(err)
	}
	for _, row := range due {
		if row.AccountID == accountID {
			return true, nil
		}
	}
	return false, nil
}

// firstProbeRuleAccount 取该规则命中集里**最先到期**的账号（0 = 命中集为空）。
func (s *Service) firstProbeRuleAccount(ctx context.Context, rule domain.ProbeRule) (int64, error) {
	groupID, err := resolveProbeRuleGroupID(ctx, s.store, rule)
	if err != nil {
		return 0, err
	}
	due, err := s.store.DueAndMissing(ctx, rule.ID, rule.Revision, groupID,
		ruleAccountScope(rule.OwnerUID), farFutureNow(), 1)
	if err != nil {
		return 0, mapRepoErr(err)
	}
	if len(due) == 0 {
		return 0, nil
	}
	return due[0].AccountID, nil
}

// validateProbeRuleInput 归一 + 校验入参，产出待落库的 domain.ProbeRule。
//
// current 是更新路径上**已经从库里读到**的现有规则（创建路径为 nil）。它存在只为
// 一件事：判断分组到底有没有变（见 probeRuleGroupUnchanged）。
//
// 全部校验在**任何存储写之前**完成（除分组存活：它必须查库）。
func (s *Service) validateProbeRuleInput(ctx context.Context, in ProbeRuleInput, current *domain.ProbeRule) (domain.ProbeRule, error) {
	rule := domain.ProbeRule{
		Name:        strings.TrimSpace(in.Name),
		GroupID:     in.GroupID,
		Model:       strings.TrimSpace(in.Model),
		Prompt:      strings.TrimSpace(in.Prompt),
		ExpectRegex: in.ExpectRegex,
		IntervalS:   in.IntervalS,
		Enabled:     in.Enabled,
	}
	if rule.IntervalS == 0 {
		rule.IntervalS = defaultProbeRuleIntervalS
	}
	if err := validateProbeRuleFields(rule); err != nil {
		return domain.ProbeRule{}, err
	}
	if rule.GroupID != nil && *rule.GroupID < 0 {
		return domain.ProbeRule{}, fmt.Errorf("%w: probe rule group_id must be >= 0", ErrInvalidInput)
	}
	// 分组**存活**性：只有「分组确实发生变化」时才要求存活。
	//
	// 为什么豁免「未变化」：规则绑定的分组被软删后，probe_rules.group_id 仍是那个
	// id（FK 只管硬删），而 ListGroups 过滤 deleted_at ⇒ 下拉框里根本没有这个分组。
	// 若一律要求存活，用户只想把 interval 从 60 改成 120 也会 400，且**没有任何
	// 出路**（改不掉、也选不回来）——比 I-1 本身更糟。规则保持不变不是一次
	// 「绑定到界面上不存在的分组」的新动作，界面本来也这么显示（见前端
	// formFromRule 的「#id」兜底），两个面于是重新一致。
	//
	// 为什么仍要拦「变化」：把规则**新绑**到一个软删分组同样是「界面说的与行为
	// 不符」（spec §9.1）——那个分组在下拉里不可选。
	if !probeRuleGroupUnchanged(rule.GroupID, current) {
		if rule.GroupID != nil && *rule.GroupID > 0 {
			if _, err := s.getGroupLive(ctx, *rule.GroupID); err != nil {
				return domain.ProbeRule{}, s.mapProbeRuleGroupErr(ctx, *rule.GroupID, err)
			}
		}
	}
	// group_id = 0 是**查询面**的「未分组」哨兵（spec §3.7），不是可存储的分组 id：
	// probe_rules.group_id 是 groups(id) 的外键（spec §1.1，ON DELETE SET NULL），
	// 0 不可能存在于 groups 里 ⇒ 原样落库会被 23503 拒绝（对外表现是 500 而不是 400）。
	// 存储面只认 NULL（= 该 owner 名下全部账号）/ >0（= 该分组），这里把哨兵归一成 NULL。
	//
	// 为什么不拒绝 0：前端「未分组」选项与状态格的 0 语义（spec §3.7）都依赖它，
	// 拒绝会让一条合法请求 400。归一既保住查询面语义，又让存储面只有两种合法形态。
	//
	// 归一**必须**在上面的「未变化」比对之后：比对的是存储面的形态（NULL / >0），
	// 而 0 在存储面就是 NULL。
	if rule.GroupID != nil && *rule.GroupID == 0 {
		rule.GroupID = nil
	}
	return rule, nil
}

// probeRuleGroupUnchanged 报告「这次提交的分组与库里现有的一致」（分组没被动过）。
//
// 三态全在**存储面**比较（NULL = 全部账号，>0 = 该分组）：0 在存储面就是 NULL
// （见上面的归一），因此 `0` 与 `NULL` 视为未变化——那不是一次改绑，只是前端把
// 「全部账号」编码成了 0。
//
// 创建路径（current == nil）恒为 false：任何非 NULL 且 >0 的 GroupID 都必须存活。
//
// 为什么比对指针而不是解引用：GroupID == nil 是「全部账号」，非 nil 是「某组」，
// 两个非 nil 之间才比较值。
func probeRuleGroupUnchanged(next *int64, current *domain.ProbeRule) bool {
	if current == nil {
		return false
	}
	nextID := int64(0) // 0 = 存储面的 NULL
	if next != nil {
		nextID = *next
	}
	curID := int64(0)
	if current.GroupID != nil {
		curID = *current.GroupID
	}
	return nextID == curID
}

// mapProbeRuleGroupErr 把「分组不能绑」的两种事实翻成两种文案（都是 400）。
//
// 为什么必须分开：分组行还在、只是 deleted_at 有值时，说它「does not exist」与
// 事实不符——用户会去找一个在分组管理页明明看得见的分组。getGroupLive 把「行缺失」
// 与「已软删」都归成 ErrNotFound（它对调用方只承诺「不可用」），所以这里再读一次
// 只为分清是哪一种；这条路径是**错误路径**（正常保存不会走到），多读一次换来的是
// 一句不骗人的话。
//
// 为什么不改 getGroupLive 的签名：建 key / 授 assignment 三个调用点要的正是
// 「可用/不可用」两态，为一句文案给它们全部加返回值是反向的改动面。
func (s *Service) mapProbeRuleGroupErr(ctx context.Context, groupID int64, err error) error {
	if !errors.Is(err, ErrNotFound) {
		return mapRepoErr(err)
	}
	if g, gerr := s.store.GetGroup(ctx, groupID); gerr == nil && g != nil && g.DeletedAt != nil {
		return fmt.Errorf("%w: probe rule group %d has been deleted", ErrInvalidInput, groupID)
	}
	return fmt.Errorf("%w: probe rule group %d does not exist", ErrInvalidInput, groupID)
}

// validateProbeRuleFields 是纯字段校验（不查库），供建/改/测试三处共用。
func validateProbeRuleFields(rule domain.ProbeRule) error {
	if rule.Name == "" {
		return fmt.Errorf("%w: probe rule name is empty", ErrInvalidInput)
	}
	if len(rule.Name) > domain.ProbeRuleNameMaxLen {
		return fmt.Errorf("%w: probe rule name exceeds %d bytes", ErrInvalidInput, domain.ProbeRuleNameMaxLen)
	}
	if rule.Model == "" {
		return fmt.Errorf("%w: probe rule model is empty", ErrInvalidInput)
	}
	if len(rule.Model) > domain.ProbeRuleModelMaxLen {
		return fmt.Errorf("%w: probe rule model exceeds %d bytes", ErrInvalidInput, domain.ProbeRuleModelMaxLen)
	}
	if rule.Prompt == "" {
		return fmt.Errorf("%w: probe rule prompt is empty", ErrInvalidInput)
	}
	if len(rule.Prompt) > domain.ProbeRulePromptMaxLen {
		return fmt.Errorf("%w: probe rule prompt exceeds %d bytes", ErrInvalidInput, domain.ProbeRulePromptMaxLen)
	}
	if len(rule.ExpectRegex) > domain.ProbeRuleRegexMaxLen {
		return fmt.Errorf("%w: probe rule expect_regex exceeds %d bytes", ErrInvalidInput, domain.ProbeRuleRegexMaxLen)
	}
	// 坏正则在写入时拒绝——否则它会在每次探测时编译失败并静默落 fail。
	if !domain.ProbeRegexValid(rule.ExpectRegex) {
		// **不回显 expect_regex 原值**（spec §7：它可能被粘贴了密钥）。
		return fmt.Errorf("%w: probe rule expect_regex is not a valid RE2 pattern", ErrInvalidInput)
	}
	if rule.IntervalS < domain.ProbeRuleMinIntervalS {
		return fmt.Errorf("%w: probe rule interval_s must be >= %d", ErrInvalidInput, domain.ProbeRuleMinIntervalS)
	}
	return nil
}

// mapProbeRuleRepoErr 把仓储错误映射成服务面哨兵。
//
// 规则表的唯一约束是 (owner_uid, name)：撞上它是**重名**（409），不是内部故障。
func mapProbeRuleRepoErr(err error) error {
	if err == nil {
		return nil
	}
	if strings.Contains(err.Error(), "probe_rules_owner_name") {
		return fmt.Errorf("%w: a probe rule with this name already exists", ErrConflict)
	}
	return mapRepoErr(err)
}
