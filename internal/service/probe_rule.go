// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package service

// probe_rule.go 是探测规则的服务面（spec probe-conditions §5.1 的写面 + 读面）。
//
// 这一层做三件事，都不做第四件：
//
//  1. 校验（长度/区间/正则可编译/kind×format×regex×budget 矩阵/选择器上限）
//     ——在**任何**存储读写之前
//  2. 归属（owner 由作用域决定，请求体不携带）
//  3. 旁注（规则测试把上游原文 + 观测旁注一起回执，但**不落库、不推进状态机**）
//
// 它**不**碰路由：规则结论不进 scheduler.RuntimeHealth、不参与选路、不摘账号
// （spec 的边界表第一条）。
//
// 选择器（targets）的三条纪律：
//
//	 写面**不校验引用存活**：不存在/已软删/他人的 id 一律落库成功，由读面的
//	   `unmatched` 报告——写面若拒绝坏引用，写面与读面就会是两套引用判据；
//	 展示面（GetProbeRule/ListProbeRules）对**库内 targets 脏值**返回
//	   `targets={}` + `targets_corrupt=true`（200），否则客户端无法区分「空选择器
//	   = 全部账号」与「脏值」；
//	 行为面（RunProbeRuleOnce 与成员校验）对脏值 **fail-closed 返回 400**：
//	   空选择器的语义是「探全部账号」，把脏值当空选择器求解正是 U2 要消灭的
//	   fail-open。PUT 是全量替换，修它不需要先读懂旧值。

import (
	"context"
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
	Name string
	// Targets 是三维目标选择器（空 = 该 owner 名下全部账号）。维度内 OR、
	// 维度间 AND；空维度必须**省略键**（CanonicalTargets 归一，绝不写 null）。
	Targets domain.ProbeTargets
	Model   string
	Prompt  string
	// ExpectRegex 空串 = 只要求 probe 成功；kind != answer 时必须为空。
	ExpectRegex string
	// Format 空 = openai-chat（四值文本格式；images/search 不进规则面）。
	Format domain.RequestFormat
	// Kind 空 = answer（ProbeKind*）。
	Kind string
	// LatencyBudgetMS 只在 kind=latency 时为正（≥1）；其它 kind 必须为 0。
	LatencyBudgetMS int
	// Labels 是**这条规则声明的 label**（key → {value, when}）。缺省 = 空（该规则不打
	// 任何 label，合法状态）。
	//
	// 服务端**不种子**（spec probe-labels-picker §4.4）：缺省就是没有 label。
	// 「新建 answer 规则默认带 `probe.quality=degraded`」是**前端**的表单初值——
	// 在此处再造一个隐式默认就是第二份口径（而且它与「用户显式清空 label」无法区分）。
	Labels    domain.ProbeLabels
	IntervalS int
	Enabled   bool
}

// ProbeRuleStateQuery 是状态格列表的过滤条件。
type ProbeRuleStateQuery struct {
	RuleID    int64
	AccountID int64
	// LabelFilter 非 nil 时只取命中该 label 的格子（`label=key=value` 参数的解析结果，
	// 由 `domain.ParseLabelKeyValue` 产生）。判据在数据层（SQL 谓词），与
	// `domain.ProbeLabels.Match` 同一份语义（spec §4.3(a)/(b)）。
	LabelFilter *domain.ProbeLabelKeyValue
	Limit       int
	Offset      int
}

// ProbeRuleRunResult 是规则测试的回执（spec §5.1：原样回执 + 观测旁注）。
//
// Skipped=true 表示本轮**没有探测**（字节预算或账号单飞抢不到）：这不是 fail，
// 我们没探它，凭什么说它降智。此时 Observation 与 Test 都是 nil。
type ProbeRuleRunResult struct {
	Skipped bool
	// Test 是上游原文原样回执（与账号测试同结构）；nil = 没探。
	Test *domain.ProbeResult
	// TestRaw 是原文（规则测试是**人工**路径，允许原文；规则巡检不允许）。
	TestRaw domain.ProbeRawBody
	// Echo 是实际发出的请求回显。
	Echo domain.ProbeEcho
	// Observation 是观测旁注（**不落库**）：与巡检同一个 domain.Observe 输出，
	// 因此「按测试按钮看到的判定」与「巡检会写下的判定」不可能分叉。
	Observation *domain.Observation
	// Labels 是本次观测在**规则自己声明的 label** 上求值的结果（key → value，空 = 无）。
	//
	// 由服务层经 `probeRuleLabels`（行为面**唯一入口**：脏值 fail-closed ⇒ 400，文案
	// 点名具体 label 的解析错误）取得声明后再 `Match(state)` 求得（`state.Kind` 取
	// `rule.Kind`：旁注没有落库行，规则是 kind 与 labels 的唯一来源）。handler 只搬运，
	// 不重算——重算就是第二份判据。
	Labels map[string]string
	// AccountID 是本次实际探测的账号（0 = 没有可探测账号）。
	AccountID int64
}

// ProbeTargetUnmatched 是「在本维度内匹配 0 个账号」的引用 id（三维）。
//
// 只表示「在你作用域内匹配 0 个」，**不区分**不存在 / 他人的 / 已软删（§6 不泄露
// 存在性）。三个 slice 恒非 nil（契约里 required），空维度 = 空数组。
type ProbeTargetUnmatched struct {
	Groups    []int64
	Templates []int64
	Accounts  []int64
}

// ProbeTargetSummary 是规则的**只读**目标摘要（读面派生字段）。
//
// Groups/Templates/Accounts 是各维度内**命中 ≥1 个账号**的引用 id（升序），
// Unmatched 是同维度**命中 0 个**的引用 id；两者来自同一次
// CountProbeTargetMatches 往返（列表页 N 条规则共用一次查询，禁止 N+1）。
//
// ResolvedAccounts 是该选择器解析出的账号数，nil = 未能精确计算。当前读面只做
// **每引用**的命中计数，三维合取的基数需要一条专用聚合语句（数据层属上一片，
// 本片不改）；因此只有在「选择器只用了 accounts 维」时可以精确给出——那时合取
// 就退化成逐个账号的命中。其余形态宁可返回 nil（未知）也不返回 0（0 会被读成
// 「一个账号都不探」）。
type ProbeTargetSummary struct {
	Groups           []int64
	Templates        []int64
	Accounts         []int64
	Unmatched        ProbeTargetUnmatched
	ResolvedAccounts *int64
}

// ProbeRuleView 是规则的读面投影：规则本体 + 只读目标摘要 + 脏值标记。
type ProbeRuleView struct {
	Rule domain.ProbeRule
	// TargetsCorrupt 与 Rule.TargetsCorrupt 同值（Rule 上那个字段是非契约的，
	// handler 需要显式读它；这里冗余一份只为让读面调用点读起来更直白）。
	TargetsCorrupt bool
	Summary        ProbeTargetSummary
}

// defaultProbeRuleIntervalS 是 interval_s 缺省值（5 分钟）。
//
// 为什么是 300：下限 60 意味着一条规则在 60 秒间隔下会持续占带宽与 token；
// 300 是「够快发现问题、又不至于像压测」的折中。用户可以显式改小到 60。
const defaultProbeRuleIntervalS = 300

// probeRuleTextFormats 是规则面允许的**四种文本格式**（spec §2 非目标：
// openai-images / openai-search 不进规则面）。
//
// 与迁移 0008 的 probe_rules_format_chk 同值。写成集合而不是「排除 images/search」：
// 新增格式时必须有意地决定它是否进规则面，而不是被默认放进来。
var probeRuleTextFormats = map[domain.RequestFormat]struct{}{
	domain.FormatOpenAIChat:        {},
	domain.FormatOpenAIResponses:   {},
	domain.FormatOpenAIResponsesWS: {},
	domain.FormatAnthropic:         {},
}

// probeRuleKinds 是断言形态词表（与迁移 probe_rules_kind_chk 同值）。
var probeRuleKinds = map[string]struct{}{
	domain.ProbeKindAnswer:       {},
	domain.ProbeKindReachability: {},
	domain.ProbeKindLatency:      {},
}

// errProbeRuleTargetsUnreadable 是行为面对脏 targets 的固定错误（400）。
//
// 「PUT to repair」写进文案：DELETE 不是唯一的出路，而 PUT 是全量替换——用户
// 不需要先读懂那个坏值。它**不是** skip：没有探测发生，也没有任何规避路径。
func errProbeRuleTargetsUnreadable() error {
	return fmt.Errorf("%w: rule targets unreadable; PUT to repair", ErrInvalidInput)
}

// errProbeRuleLabelsUnreadable 是行为面对脏 labels 的错误（400）：前缀固定，括注
// 带仓储侧的解析错误（`domain.ParseLabels` 的文案点名**哪条 label 哪个字段**）。
//
// 与 targets 同一处置、同一个理由（spec probe-labels-picker §5 的三面处置）：
// `{}` 是「这条规则不打任何 label」的**合法值**，所以把解析失败折成空声明会让
// 「声明了 0 条」与「声明读不懂」在测试回执里同形——前端据此无法区分「规则本来
// 就没有 label」和「库里的声明坏了」。文案形态（含 `PUT to repair`）与 targets 一致：
// PUT 是全量替换，用户不需要先读懂那个坏值。
//
// `cause` 是仓储随行带回的 `repository.ProbeRuleRow.LabelsErr`。它**只**进文案括注
// （`%v`，不 `%w`）：错误链只该暴露 `ErrInvalidInput` 这一个哨兵——`LabelsErr` 是仓储
// 的解析错误（带行 id 等内部细节），不是给调用方 `errors.Is` 分类用的哨兵，挂进链只会
// 邀请别人对内部解析细节写判据。括注 = **声明原文 + 解析器原文**（形状级错型时
// 还可能带上 `encoding/json` 的 Go 类型名——0012 的 CHECK 只兜顶层 object，
// 像 `{"probe.quality": 5}` 的嵌套错型可达）；不含跨租户数据、不含 SQL、不含
// 凭据；而这句回执只发给已鉴权调用方，所以不写日志、不额外打码，也让「400 文案
// 点名哪条 label 哪个字段」这条权威文本（handler/AGENTS.md 与 spec §5）在
// **测试面**真的成立。
//
// `cause == nil` 而 `LabelsCorrupt` 为真（防御分支：契约上两者同点置位）时退回不含
// 括注的固定句——绝不把 `<nil>` 拼进给用户看的文案。
func errProbeRuleLabelsUnreadable(cause error) error {
	if cause == nil {
		return fmt.Errorf("%w: rule labels unreadable; PUT to repair", ErrInvalidInput)
	}
	return fmt.Errorf("%w: rule labels unreadable (%v); PUT to repair", ErrInvalidInput, cause)
}

// ListProbeRules 列出作用域内全部规则（含已停用）。
//
// 每条都带 target_summary：unmatched 的判据与巡检完全同源（CountProbeTargetMatches
// 里的选择器谓词），界面因此只渲染、不判断。整页摘要**一次往返**（见
// probeTargetSummaries）：一条规则一次查询就是 N+1。
func (s *Service) ListProbeRules(ctx context.Context) ([]ProbeRuleView, error) {
	rows, err := s.store.ListProbeRules(ctx)
	if err != nil {
		return nil, err
	}
	return s.probeRuleViews(ctx, rows)
}

// GetProbeRule 取单条（越域/缺失都是 ErrNotFound）。
func (s *Service) GetProbeRule(ctx context.Context, id int64) (*ProbeRuleView, error) {
	row, err := s.store.GetProbeRule(ctx, id)
	if err != nil {
		return nil, mapRepoErr(err)
	}
	views, err := s.probeRuleViews(ctx, []repository.ProbeRuleRow{row})
	if err != nil {
		return nil, err
	}
	return &views[0], nil
}

// CreateProbeRule 建规则。owner 由作用域决定（repository 侧读取
// domain.AccountScopeFrom），请求体不携带。
func (s *Service) CreateProbeRule(ctx context.Context, in ProbeRuleInput) (*ProbeRuleView, error) {
	normalized, err := validateProbeRuleInput(in)
	if err != nil {
		return nil, err
	}
	rule, err := s.store.CreateProbeRule(ctx, normalized)
	if err != nil {
		return nil, mapProbeRuleRepoErr(err)
	}
	// 响应也带摘要：建/改之后界面立刻渲染新行，若这里留空，前端就必须自己算一次
	// 「哪些引用没命中」——那正是第二份判据。
	return s.probeRuleView(ctx, repository.ProbeRuleRow{Rule: rule})
}

// UpdateProbeRule 更新规则（全字段）。任何写操作推进 revision ⇒ 旧状态结论作废。
//
// 提交后**best-effort** 重算历史命中集的账号条件（§5.3 触发点②）：revision+1 会让
// 旧状态行被 fencing 排除，若不重算，那些账号的 `account_conditions` 会停在派生自
// 已失效规则的旧值上。顺序硬要求：必须在写事务**提交之后**调用（否则重算用的 CTE
// 仍看得见旧 revision），且失败不得让已提交的编辑返回 500。
func (s *Service) UpdateProbeRule(ctx context.Context, id int64, in ProbeRuleInput) (*ProbeRuleView, error) {
	// 存在性/归属先行：越域 id 一律 404，且**不触发任何写活动**（含条件重算）。
	if _, err := s.store.GetProbeRule(ctx, id); err != nil {
		return nil, mapRepoErr(err)
	}
	normalized, err := validateProbeRuleInput(in)
	if err != nil {
		return nil, err
	}
	rule, err := s.store.UpdateProbeRule(ctx, id, normalized)
	if err != nil {
		return nil, mapProbeRuleRepoErr(err)
	}
	s.refreshProbeRuleHistory(ctx, id)
	return s.probeRuleView(ctx, repository.ProbeRuleRow{Rule: rule})
}

// DeleteProbeRule 删规则（状态格随外键级联消失），并在删除提交后**best-effort**
// 重算它历史命中集的账号条件（§5.3 触发点②）。
//
// 与 UpdateProbeRule **同构**：历史命中集由数据层在**删除语句里**取回（删除后状态
// 行已随 CASCADE 消失，事后读不回来），提交之后的刷新走同一个 ctx 构造
// （probeConditionsRefreshContext = WithoutCancel + 30s）与同一个唯一入口
// （refreshProbeConditions），因此两条写路径在 best-effort、取消免疫、
// conditions_refreshed/conditions_deleted 覆盖三点上完全一致。
//
// 越域/缺失 id ⇒ 404 且**零刷新**：repository 返回 ErrNotFound 时拿不到命中集，
// 这里也就在 mapProbeRuleRepoErr 处直接返回，不进入刷新。
func (s *Service) DeleteProbeRule(ctx context.Context, id int64) error {
	accounts, err := s.store.DeleteProbeRule(ctx, id)
	if err != nil {
		return mapProbeRuleRepoErr(err)
	}
	s.refreshProbeRuleDeletedAccounts(ctx, accounts)
	return nil
}

// ListProbeRuleStates 分页列出状态格（含 total）。
func (s *Service) ListProbeRuleStates(ctx context.Context, q ProbeRuleStateQuery) ([]domain.ProbeRuleState, int64, error) {
	return s.store.ListProbeRuleStates(ctx, repository.ProbeRuleStateQuery{
		RuleID:      q.RuleID,
		AccountID:   q.AccountID,
		LabelFilter: q.LabelFilter,
		Limit:       q.Limit,
		Offset:      q.Offset,
	})
}

// ListProbeRuleGrid 按账号而非状态格分页；历史遍历仍走 ListProbeRuleStates。
func (s *Service) ListProbeRuleGrid(ctx context.Context, grid string, limit, offset int) ([]repository.ProbeRuleGridCell, int64, error) {
	switch grid {
	case "current", "issues", "disabled", "history", "all":
	default:
		return nil, 0, fmt.Errorf("%w: invalid probe grid", ErrInvalidInput)
	}
	if limit <= 0 || offset < 0 {
		return nil, 0, fmt.Errorf("%w: limit must be positive and offset nonnegative", ErrInvalidInput)
	}
	return s.store.ListProbeRuleGrid(ctx, grid, min(limit, 100), offset)
}

// RunProbeRuleOnce 跑一次规则测试：**原样回执 + 观测旁注，不落库、不推进状态机**。
//
// 目标账号：in.AccountID >0 用它（必须在该规则命中集内，否则 404）；否则取该规则
// 的**第一个候选账号**（到期最早的）。
//
// 走 ProbeAccountRaw：规则测试是**人工**路径，允许原文（与账号测试同一理由）。
// 规则**巡检**绝不走这条（见 probe_rule_exec.go 与 cmd/server 的门禁）。
//
// 脏 targets ⇒ 400（fail-closed，§5.1）：这是行为面唯一说得通的方向——空选择器
// 的语义是「全部账号」，把它当成空选择器求解会把一条「不知道探谁」的规则放大成
// 「探所有人」，而那正是 U2 要消灭的 fail-open。
//
// 脏 labels ⇒ 同样是 400（§4.2/§5 的三面处置）：`{}` 是「不打任何 label」的合法
// 声明，解析失败若被折成空声明，测试回执的 `labels` 就会把「读不懂」显示成「没声明」。
// 回执**点名**到具体 label 的解析错误（见 `probeRuleLabels` / `errProbeRuleLabelsUnreadable`）。
func (s *Service) RunProbeRuleOnce(ctx context.Context, id int64, in ProbeRuleRunInput) (ProbeRuleRunResult, error) {
	row, err := s.store.GetProbeRule(ctx, id)
	if err != nil {
		return ProbeRuleRunResult{}, mapRepoErr(err)
	}
	rule := row.Rule
	if row.TargetsErr != nil || rule.TargetsCorrupt {
		return ProbeRuleRunResult{}, errProbeRuleTargetsUnreadable()
	}
	labels, err := probeRuleLabels(row)
	if err != nil {
		return ProbeRuleRunResult{}, err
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

	// 观测旁注：以「无历史」为前值（测试不推进状态机，因此不看已有状态格）。
	// 与巡检同一个 domain.Observe ⇒ 旁注与实际写入的判定不可能分叉。
	obs := domain.Observe(rule, *res, domain.ProbeRuleState{
		RuleID: rule.ID, AccountID: accountID,
		IdentityRevision: 1, RuleRevision: rule.Revision,
	})
	// 旁注的 label：在**规则自己声明的** labels 上求值，kind 取规则自己的（旁注没有
	// 落库行）。`ApplyTo` 把计数/时延/事实搬进 state，`Kind` 单独填——它不属观测产物。
	verdictState := domain.ProbeRuleState{Kind: rule.Kind}
	obs.ApplyTo(&verdictState)
	return ProbeRuleRunResult{
		Test:        res,
		TestRaw:     raw,
		Echo:        echo,
		Observation: &obs,
		Labels:      labels.Match(verdictState),
		AccountID:   accountID,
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
		return nil, domain.ProbeRawBody{}, domain.ProbeEcho{}, errProbeSkipBudget
	}
	defer releaseBudget()
	if !s.probeFlight.tryAcquire(accountID) {
		return nil, domain.ProbeRawBody{}, domain.ProbeEcho{}, errProbeSkipFlight
	}
	defer s.probeFlight.release(accountID)

	return s.probeAccountWith(ctx, accountID, AccountProbeRequest{
		Model:  rule.Model,
		Format: probeRuleFormat(rule),
		Input:  &rule.Prompt,
	}, s.rawProber.ProbeWithRaw)
}

// probeRuleFormat 是规则的**有效**格式（空 ⇒ openai-chat）。
//
// 空值只在存量行/测试夹具里出现（写面已归一）。归一放在这里而不是每个调用点：
// 空的 RequestFormat 不是任何 probeFormats 的键，直接透传会被前处理判
// 「invalid probe format」——那会把一条语义完整的规则变成永远 400。
func probeRuleFormat(rule domain.ProbeRule) domain.RequestFormat {
	if rule.Format == "" {
		return domain.FormatOpenAIChat
	}
	return rule.Format
}

// probeRuleAccountInScope 报告 accountID 是否在该规则的命中集内。
//
// 判据复用 DueAndMissing（选择器谓词、owner、enabled、软删四道都在那里），不再
// 手写第二份「账号是否属于这条规则」的判定——两份判定必然分叉。
func (s *Service) probeRuleAccountInScope(ctx context.Context, rule domain.ProbeRule, accountID int64) (bool, error) {
	targets, err := probeRuleTargets(rule)
	if err != nil {
		return false, err
	}
	// 用一个很远的 since 让「未到期」的账号也出现：测试按钮不该因为「刚好没到期」
	// 而报 404。（next_due_at 是调度事实；hit set 是配置事实。）
	due, err := s.store.DueAndMissing(ctx, rule.ID, rule.Revision, targets,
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
	targets, err := probeRuleTargets(rule)
	if err != nil {
		return 0, err
	}
	due, err := s.store.DueAndMissing(ctx, rule.ID, rule.Revision, targets,
		ruleAccountScope(rule.OwnerUID), farFutureNow(), 1)
	if err != nil {
		return 0, mapRepoErr(err)
	}
	if len(due) == 0 {
		return 0, nil
	}
	return due[0].AccountID, nil
}

// probeRuleTargets 是**行为面**读取规则的唯一入口：脏值 fail-closed。
//
// 成员校验与首账号选择都经它 ⇒ 「脏值不得被当成空选择器求解」这条不变量只有一份
// 实现（不是每个调用点各判一次）。
func probeRuleTargets(rule domain.ProbeRule) (domain.ProbeTargets, error) {
	if rule.TargetsCorrupt {
		return domain.ProbeTargets{}, errProbeRuleTargetsUnreadable()
	}
	return rule.Targets, nil
}

// probeRuleLabels 是**行为面**读取规则 label 声明的唯一入口：脏值 fail-closed。
//
// 与 `probeRuleTargets` 同形（同一条不变量只写一份），差别只在脏值信号挂在行上：
// 仓储解析 `labels` 失败时**同时**置 `row.Rule.LabelsCorrupt` 与 `row.LabelsErr`
// （worker 靠后者跳过并计数），这里把两者收口成一次判定，调用点不再各判一半。
//
// 400 文案**点名坏在哪**：`LabelsErr` 是 `domain.ParseLabels` 的点名文案（该修哪条
// label 的哪个字段），随错误一起进回执（见 `errProbeRuleLabelsUnreadable`）。不点名
// 的固定句会让「测试回执 400」只说出「坏了一个字段」，与两面权威文本的手写承诺
// （handler/AGENTS.md「文案点名哪条 label 哪个字段」、spec §5）不符。
//
// 返回的声明只用于**求值**（`Match`）：展示面仍走 `{}` + `labels_corrupt`，两条面
// 处置不同是 spec §5 的三面分工，不是分叉。
func probeRuleLabels(row repository.ProbeRuleRow) (domain.ProbeLabels, error) {
	if row.LabelsErr != nil || row.Rule.LabelsCorrupt {
		return nil, errProbeRuleLabelsUnreadable(row.LabelsErr)
	}
	return row.Rule.Labels, nil
}

// probeRuleCounters 让巡检 worker 与本 Service 共用**同一份**八计数。
func (s *Service) probeRuleCounters() *probeRuleStats { return &s.probeRuleStats }

// probeRuleView 把已提交的规则投影成读面视图（单条 + 摘要一次往返）。
func (s *Service) probeRuleView(ctx context.Context, row repository.ProbeRuleRow) (*ProbeRuleView, error) {
	views, err := s.probeRuleViews(ctx, []repository.ProbeRuleRow{row})
	if err != nil {
		return nil, err
	}
	return &views[0], nil
}

// probeRuleViews 把一批规则投影成读面视图（**摘要一次往返**，禁止 N+1）。
//
// 脏值行不进摘要查询：它的 targets 不可读，摘要只能是空的（契约里 targets_corrupt
// 标注了这一点）；整页因此也不会因为它 500。
func (s *Service) probeRuleViews(ctx context.Context, rows []repository.ProbeRuleRow) ([]ProbeRuleView, error) {
	clean := make([]domain.ProbeRule, 0, len(rows))
	for i := range rows {
		if rows[i].TargetsErr != nil {
			rows[i].Rule.TargetsCorrupt = true
			// 展示面契约：脏值时 targets 返回 `{}`（repository 解析失败已把 Targets
			// 置零；这里再显式清一次，防将来有人让 ParseTargets 半填）。
			rows[i].Rule.Targets = domain.ProbeTargets{}
			continue
		}
		clean = append(clean, rows[i].Rule)
	}
	summaries, err := s.probeTargetSummaries(ctx, clean)
	if err != nil {
		return nil, mapRepoErr(err)
	}
	out := make([]ProbeRuleView, 0, len(rows))
	for i := range rows {
		view := ProbeRuleView{Rule: rows[i].Rule, TargetsCorrupt: rows[i].Rule.TargetsCorrupt}
		if !view.TargetsCorrupt {
			view.Summary = summaries[rows[i].Rule.ID]
		}
		out = append(out, view)
	}
	return out, nil
}

// validateProbeRuleInput 归一 + 校验入参，产出待落库的 domain.ProbeRule。
//
// 全部校验在**任何存储写之前**完成，且**不查库**：引用存活校验已按 U2 的裁决整体
// 删除（软删/不存在/他人的 id 一律 200 落库，由 unmatched 报告）。这条删除不是
// 偷懒——两套引用判据（写面要求存活、读面按谓词匹配）必然分叉，而分叉的那一格
// 正是「软删的分组」（行还在、列表里看不见）。
func validateProbeRuleInput(in ProbeRuleInput) (domain.ProbeRule, error) {
	rule := domain.ProbeRule{
		Name:            strings.TrimSpace(in.Name),
		Targets:         domain.CanonicalTargets(in.Targets),
		Model:           strings.TrimSpace(in.Model),
		Prompt:          strings.TrimSpace(in.Prompt),
		ExpectRegex:     in.ExpectRegex,
		Format:          in.Format,
		Kind:            in.Kind,
		LatencyBudgetMS: in.LatencyBudgetMS,
		IntervalS:       in.IntervalS,
		Enabled:         in.Enabled,
	}
	if rule.IntervalS == 0 {
		rule.IntervalS = defaultProbeRuleIntervalS
	}
	if rule.Format == "" {
		rule.Format = domain.FormatOpenAIChat
	}
	if rule.Kind == "" {
		rule.Kind = domain.ProbeKindAnswer
	}
	if err := validateProbeRuleTargets(rule.Targets); err != nil {
		return domain.ProbeRule{}, err
	}
	// labels 的**唯一**校验入口是 `domain.NormalizeLabels`（Marshal + Parse 往返，
	// 与读面的 fail-closed 解析器同一份判据）：写面能存的与读面能读的因此不可能分叉。
	// 失败文案由 domain 给出并点名 label key/字段（spec §5：文案指明哪条 label 哪个字段）。
	labels, err := domain.NormalizeLabels(in.Labels)
	if err != nil {
		return domain.ProbeRule{}, fmt.Errorf("%w: %w", ErrInvalidInput, err)
	}
	rule.Labels = labels
	if err := validateProbeRuleFields(rule); err != nil {
		return domain.ProbeRule{}, err
	}
	return rule, nil
}

// validateProbeRuleTargets 校验选择器（id > 0、单维 ≤200、合计 ≤500）。
//
// 上限与迁移 0008 的 shape CHECK 同值（200/维）且更紧一档（合计 500 < 3×200）：
// DB CHECK 只能看单维长度（length 检查在 jsonb 上做不了跨维求和而不写烂函数），
// 合计上限因此只能由写面守。它挡的是「一条规则一 tick 把 owner 名下所有账号都探
// 一遍」这种成本放大。
func validateProbeRuleTargets(targets domain.ProbeTargets) error {
	total := 0
	for _, dim := range []struct {
		name string
		ids  []int64
	}{
		{domain.ProbeTargetDimGroups, targets.Groups},
		{domain.ProbeTargetDimTemplates, targets.Templates},
		{domain.ProbeTargetDimAccounts, targets.Accounts},
	} {
		if len(dim.ids) > domain.ProbeTargetsMaxPerDim {
			return fmt.Errorf("%w: probe rule targets.%s exceeds %d ids",
				ErrInvalidInput, dim.name, domain.ProbeTargetsMaxPerDim)
		}
		for _, id := range dim.ids {
			if id <= 0 {
				return fmt.Errorf("%w: probe rule targets.%s ids must be > 0", ErrInvalidInput, dim.name)
			}
		}
		total += len(dim.ids)
	}
	if total > domain.ProbeTargetsMaxTotal {
		return fmt.Errorf("%w: probe rule targets total %d exceeds %d ids",
			ErrInvalidInput, total, domain.ProbeTargetsMaxTotal)
	}
	return nil
}

// validateProbeRuleFields 是纯字段校验（不查库），供建/改/测试三处共用。
//
// kind × format × expect_regex × latency_budget 的**交叉**约束在这里一次落全
// （DB 的 CHECK 是兜底，不是第二份定义）：
//   - format 只允许四种文本格式（images/search 不进规则面）；
//   - kind 只允许 answer/reachability/latency；
//   - kind != answer ⇒ expect_regex 必须为空（可达性/时延规则的断言与答案无关，
//     留着正则是用户对语义的误解，静默忽略比 400 更糟）；
//   - kind = latency ⇒ budget ≥ 1；kind != latency ⇒ budget 必须为 0（与迁移的
//     `(kind='latency') = (latency_budget_ms > 0)` 双向等价——不拦的话它就撞
//     23514 变成 500）；
//
// labels 的形状/语义校验**不在这里**：它由 `domain.NormalizeLabels`（唯一解析器的往返）
// 在 `validateProbeRuleInput` 里完成，`RunProbeRuleOnce` 的覆盖字段路径也不碰 labels
// （测试按钮不修改规则声明）。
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
	if rule.Format != "" {
		if _, ok := probeRuleTextFormats[rule.Format]; !ok {
			return fmt.Errorf("%w: probe rule format %q is not a text format", ErrInvalidInput, rule.Format)
		}
	}
	if rule.Kind != "" {
		if _, ok := probeRuleKinds[rule.Kind]; !ok {
			return fmt.Errorf("%w: probe rule kind %q is unknown", ErrInvalidInput, rule.Kind)
		}
	}
	kind := rule.Kind
	if kind == "" {
		kind = domain.ProbeKindAnswer
	}
	if kind != domain.ProbeKindAnswer && rule.ExpectRegex != "" {
		return fmt.Errorf("%w: probe rule expect_regex must be empty for kind %q", ErrInvalidInput, kind)
	}
	switch kind {
	case domain.ProbeKindLatency:
		if rule.LatencyBudgetMS < 1 {
			return fmt.Errorf("%w: probe rule latency_budget_ms must be >= 1 for kind latency", ErrInvalidInput)
		}
	default:
		if rule.LatencyBudgetMS != 0 {
			return fmt.Errorf("%w: probe rule latency_budget_ms must be 0 unless kind is latency", ErrInvalidInput)
		}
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
