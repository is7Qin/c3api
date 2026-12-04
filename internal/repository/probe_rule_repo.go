// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package repository

// probe_rule_repo.go 是 probe_rules 的读写面 + 目标选择器的**唯一** SQL 实现
// （spec probe-conditions §5.1）。
//
// **raw SQL，无 ent 实体。** 理由与 AttemptLogRepo 同款（attemptlog_repo.go:36-41）：
// 规则是「简单 CRUD + 显式 owner 谓词」，引入 ent schema 要付 codegen + gen -check
// 一致性的成本，而 owner 谓词本来就必须手写——收益不抵成本。
//
// ⚠ owner 谓词**手写在每一条 SQL 里**：pg_scope_fence_test.go 明说仓库的账号作用域
// 「只消费、不设 fence」，忘了拼不会被任何门禁抓到。因此这里刻意把每条语句写成
// 独立常量，让「哪条语句带 owner 谓词」在 diff 里看得见。
//
// 选择器（targets）这里只做**两件事**：读出来解析成 domain.ProbeTargets（解析失败
// 逐条携带错误），以及把选择器翻译成 SQL 谓词（probeTargetPredicate）。三维语义
// （维度内 OR、维度间 AND、空维不设限、fail-closed）全部在谓词里，别的文件不许
// 再拼第二份——两份谓词是本规格最贵的错误来源（详见 probeTargetPredicate 注释）。
//
// label（`labels`，spec probe-labels-picker §4.2）同理：本文件只负责把它**读出来
// 解析**（`domain.ParseLabels`，失败逐条携带 LabelsErr）与**落库序列化**
// （`domain.MarshalLabels`）。判据（`Match`）与写面校验（`NormalizeLabels`）都不在
// 这一层——数据层不解释 label 的语义。

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"entgo.io/ent/dialect"
	entsql "entgo.io/ent/dialect/sql"

	"github.com/is7qin/c3api/internal/domain"
)

// ProbeRuleRepo 是 probe_rules 的读写面（raw SQL：无 ent 实体，见文件头）。
type ProbeRuleRepo struct {
	driver dialect.Driver
}

// ProbeRuleRow 是一条规则的读取结果：规则本体 + targets 的**解析错误**。
//
// 为什么把错误随行走而不是让整次读取失败：targets 是 jsonb，元素类型没有 DB 约束
// （`{"groups":["abc"]}` 能过 shape CHECK），所以脏值真的可达。一条坏规则不该让
// 整页列表 500（管理员还指望着从列表里看见它并改掉它），也不该让 worker 的整 tick
// 停摆（其它规则照跑）。调用方按面处理：worker 逐条跳过并计数，列表留空摘要，
// 展示面给 targets_corrupt=true，行为面（跑一次/成员校验）fail-closed 返回 400。
//
// Rule.TargetsCorrupt 与 TargetsErr != nil **同点置位**（见 scanProbeRuleRow）。
//
// LabelsErr 是同一套处置的**第二个脏值位**（spec probe-labels-picker §4.2）：`labels`
// 的键是动态的，逐键形状无法用静态 CHECK 表达（0012 只兜 `jsonb_typeof='object'`），
// 因此脏值真的可达。两件事必须分开携带：一条规则可能 targets 好而 labels 坏（或反之），
// 合并会把成因报错给运维。
type ProbeRuleRow struct {
	Rule       domain.ProbeRule
	TargetsErr error
	LabelsErr  error
}

// probeRuleColumns 是 SELECT 的列序（与 scanProbeRuleRow 逐列对应）。
//
// group_id **不在列里**：0008 之后代码停止读写它，0011 的 contract 已经把物理列删掉。
// degraded_threshold **也不在列里**：0013 的 contract 把它删了，语义搬进 labels
// （`probe.quality` 的 `when.min_consecutive_answer_failures`）。
// labels 在列里：它是规则级输入（label 判据的唯一来源，spec probe-labels-picker §4.2）。
const probeRuleColumns = `id, owner_uid, name, targets, model, prompt, expect_regex,
	format, kind, latency_budget_ms, labels, interval_s, enabled, revision,
	created_at, updated_at`

// probeRuleOwnerScope 报告作用域里「该规则属于谁」。创建路径**不信任请求体**：
// scope.Set 恒落 scope.OwnerUID；!scope.Set（管理面）恒落 0（平台规则）。
func probeRuleOwnerScope(scope domain.AccountScope) int64 {
	if scope.Set {
		return scope.OwnerUID
	}
	return 0
}

// probeRuleSemanticsOrDefault 给 format/kind 补零值默认（openai-chat / answer）。
//
// 为什么必须在写面归一、而不是依赖列的 DEFAULT：写面**显式绑定**这两列（它们要随
// UPDATE 覆盖），显式参数永远不会落到列 DEFAULT 上，于是零值 Format/Kind 会直接撞
// 0008 的词表 CHECK（23514 → 500）。零值语义「等于 DB 默认值」这一点由这里保证，
// 迁移的 DEFAULT 与 Go 的默认解析（Observe 的 kindOrDefault）与它同源。
func probeRuleSemanticsOrDefault(in domain.ProbeRule) (domain.RequestFormat, string) {
	format := in.Format
	if format == "" {
		format = domain.FormatOpenAIChat
	}
	kind := in.Kind
	if kind == "" {
		kind = domain.ProbeKindAnswer
	}
	return format, kind
}

// ProbeTargetRef 是一个目标引用（维度 + id），是 CountProbeTargetMatches 的键。
type ProbeTargetRef struct {
	// Dim 是 domain.ProbeTargetDim*（groups / templates / accounts）。
	Dim string
	ID  int64
}

// ListProbeRules 列出作用域内全部规则（管理面 = 全量；供应商面 = 本人）。
//
// 不过滤 enabled：管理界面要能看见被停用的规则并重新启用它。worker 侧另有
// ListEnabledProbeRules。
func (r *ProbeRuleRepo) ListProbeRules(ctx context.Context) ([]ProbeRuleRow, error) {
	scope := domain.AccountScopeFrom(ctx)
	query := `SELECT ` + probeRuleColumns + ` FROM public.probe_rules`
	var args []any
	if scope.Set {
		query += ` WHERE owner_uid = $1`
		args = append(args, scope.OwnerUID)
	}
	query += ` ORDER BY id`
	return r.queryProbeRuleRows(ctx, query, args)
}

// ListEnabledProbeRules 列出**启用的**规则（worker 每 tick 一次调用）。
//
// 跨 owner：worker 是后台任务，没有请求作用域。它按规则自带的 owner_uid 去物化
// 账号集合，因此这里刻意**不**读 ctx 作用域——那是给 HTTP 面用的。
func (r *ProbeRuleRepo) ListEnabledProbeRules(ctx context.Context) ([]ProbeRuleRow, error) {
	return r.queryProbeRuleRows(ctx,
		`SELECT `+probeRuleColumns+` FROM public.probe_rules WHERE enabled ORDER BY id`, nil)
}

// GetProbeRule 按 id 取规则（作用域内）。越域/缺失都返回 ErrNotFound——两者对
// 调用方是同一种事实「你看不到这条规则」，区分它们就是一个信息泄露面。
func (r *ProbeRuleRepo) GetProbeRule(ctx context.Context, id int64) (ProbeRuleRow, error) {
	scope := domain.AccountScopeFrom(ctx)
	query := `SELECT ` + probeRuleColumns + ` FROM public.probe_rules WHERE id = $1`
	args := []any{id}
	if scope.Set {
		query += ` AND owner_uid = $2`
		args = append(args, scope.OwnerUID)
	}
	rows, err := r.queryProbeRuleRows(ctx, query, args)
	if err != nil {
		return ProbeRuleRow{}, err
	}
	if len(rows) == 0 {
		return ProbeRuleRow{}, fmt.Errorf("probe rule %d: %w", id, ErrNotFound)
	}
	return rows[0], nil
}

// CreateProbeRule 建规则。owner_uid 由**作用域**决定（不是入参里的字段）：
// 这是防止供应商越权建别人规则的那一道。
//
// targets 经 domain.MarshalTargets 序列化（空维度省略键、去重升序）：手拼 JSON 会
// 造出 `{"groups":null}` 这种被 shape CHECK 判 false 的形态，把本该 400 的输入变成 500。
func (r *ProbeRuleRepo) CreateProbeRule(ctx context.Context, in domain.ProbeRule) (domain.ProbeRule, error) {
	owner := probeRuleOwnerScope(domain.AccountScopeFrom(ctx))
	targets, err := domain.MarshalTargets(in.Targets)
	if err != nil {
		return domain.ProbeRule{}, err
	}
	format, kind := probeRuleSemanticsOrDefault(in)
	// labels 必须**显式**绑定：0012 的列 DEFAULT 是 `{}`（「这条规则不打任何 label」），
	// 而写面语义是「请求里给什么就存什么」——依赖列默认会让一次显式 `{}` 与「未提供」
	// 在字节上无法区分（虽然结果相同，但写面不该靠默认值表达用户意图）。与 targets
	// 同样经 domain 的序列化器产生字节（空声明写 `{}`，绝不写 `null`）。
	labels, err := domain.MarshalLabels(in.Labels)
	if err != nil {
		return domain.ProbeRule{}, err
	}
	const query = `INSERT INTO public.probe_rules
	(owner_uid, name, targets, model, prompt, expect_regex, format, kind, latency_budget_ms,
	 labels, interval_s, enabled, revision)
	VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, 1)
	RETURNING ` + probeRuleColumns
	rows, err := r.queryProbeRuleRows(ctx, query, []any{
		owner, in.Name, string(targets), in.Model, in.Prompt, in.ExpectRegex,
		string(format), kind, in.LatencyBudgetMS, string(labels),
		in.IntervalS, in.Enabled,
	})
	if err != nil {
		return domain.ProbeRule{}, err
	}
	if len(rows) == 0 {
		return domain.ProbeRule{}, fmt.Errorf("create probe rule: no row returned")
	}
	// 刚写进去的 targets / labels 由本函数序列化，解析失败说明序列化器坏了（内部不变量），
	// 不能降级成 *_corrupt：那样会把一个 bug 伪装成用户的脏数据。
	if rows[0].TargetsErr != nil {
		return domain.ProbeRule{}, fmt.Errorf("create probe rule %d: %w", rows[0].Rule.ID, rows[0].TargetsErr)
	}
	if rows[0].LabelsErr != nil {
		return domain.ProbeRule{}, fmt.Errorf("create probe rule %d: %w", rows[0].Rule.ID, rows[0].LabelsErr)
	}
	return rows[0].Rule, nil
}

// UpdateProbeRule 整字段更新并推进 revision（任何写操作 +1，spec §1.1）。
//
// revision 自增是**状态格 fencing 的唯一驱动**：改了 prompt/regex/选择器之后旧结论
// 不再可比，必须让状态行失效（重新从第一轮计数）。缺了它，改完 prompt 之后旧的
// 「连续答错 3 次」会立刻把账号标降智——一个纯粹由配置编辑制造的假红。
//
// ⚠ 它**不**刷新账号条件投影：观测集合收缩后的重算属调用方（spec §5.3 触发点②），
// 且必须在提交后 best-effort 执行（见 service 的 UpdateProbeRule）。
func (r *ProbeRuleRepo) UpdateProbeRule(ctx context.Context, id int64, in domain.ProbeRule) (domain.ProbeRule, error) {
	scope := domain.AccountScopeFrom(ctx)
	targets, err := domain.MarshalTargets(in.Targets)
	if err != nil {
		return domain.ProbeRule{}, err
	}
	format, kind := probeRuleSemanticsOrDefault(in)
	labels, err := domain.MarshalLabels(in.Labels)
	if err != nil {
		return domain.ProbeRule{}, err
	}
	query := `UPDATE public.probe_rules SET
	name = $2, targets = $3, model = $4, prompt = $5, expect_regex = $6,
	format = $7, kind = $8, latency_budget_ms = $9, labels = $10,
	interval_s = $11, enabled = $12, revision = revision + 1, updated_at = now()
	WHERE id = $1`
	args := []any{
		id, in.Name, string(targets), in.Model, in.Prompt, in.ExpectRegex,
		string(format), kind, in.LatencyBudgetMS, string(labels),
		in.IntervalS, in.Enabled,
	}
	if scope.Set {
		query += ` AND owner_uid = $13`
		args = append(args, scope.OwnerUID)
	}
	query += ` RETURNING ` + probeRuleColumns
	rows, err := r.queryProbeRuleRows(ctx, query, args)
	if err != nil {
		return domain.ProbeRule{}, err
	}
	if len(rows) == 0 {
		// UPDATE 命中 0 行只可能是「不存在或越域」——与 GetProbeRule 同一语义。
		return domain.ProbeRule{}, fmt.Errorf("probe rule %d: %w", id, ErrNotFound)
	}
	if rows[0].TargetsErr != nil {
		return domain.ProbeRule{}, fmt.Errorf("update probe rule %d: %w", id, rows[0].TargetsErr)
	}
	if rows[0].LabelsErr != nil {
		return domain.ProbeRule{}, fmt.Errorf("update probe rule %d: %w", id, rows[0].LabelsErr)
	}
	return rows[0].Rule, nil
}

// probeRuleHistoryDeleteSQL 删规则并**在同一条语句里**取回它的历史命中集。
//
// 为什么合成一条而不是「先 SELECT 再 DELETE」（spec §5.3 的 ①→②）：两条语句之间的
// 窗口里 worker 可能刚好写入一条新状态行，那个账号就永远不会被刷新条件（规则没了，
// 也没有其它触发点）。一条语句的读与删共享同一快照 ⇒ 读到的正是「删除前的历史命中
// 集」，语义上比「同一事务内先读后删」更强（没有窗口，也不需要显式事务）。
//
// CTE 里的 DELETE 效果对主查询**不可见**（PG 文档 7.8.2：同一快照、互相看不见），
// 所以 LEFT JOIN probe_rule_state 拿到的仍是被 CASCADE 删掉之前的行——这正是我们要的
// 「历史命中集」。删了 0 行（不存在/越域）时 deleted_rules=0，调用方据此返回 ErrNotFound。
//
// owner 谓词（`AND r.owner_uid = $2`）**只由供应商面的调用方拼**：管理面必须整行
// 删掉它。写成 `owner_uid = 0` 会把整片历史命中集丢掉（平台规则的 owner 才是 0）。
const probeRuleHistoryDeleteSQL = `WITH deleted AS (
  DELETE FROM public.probe_rules r WHERE r.id = $1%s
  RETURNING r.id
)
SELECT (SELECT count(*) FROM deleted) AS deleted_rules, st.account_id
  FROM deleted d
  LEFT JOIN public.probe_rule_state st ON st.rule_id = d.id`

// DeleteProbeRuleWithHistory 删规则并返回它**删除前**的历史命中账号（去重）。
//
// 返回的账号集合是「账号条件投影的刷新输入」：规则被删后观测集合收缩，那些账号的
// 条件必须按剩余观测重算，否则会永远停在一条派生自已删规则的行上（spec §5.3）。本
// 方法只负责「删 + 取回命中集」这一步的原子性；刷新由调用方（service）在**提交后**
// 走唯一的 refreshProbeConditions 入口 best-effort 执行——数据层不复制那三条纪律。
func (r *ProbeRuleRepo) DeleteProbeRuleWithHistory(ctx context.Context, id int64) ([]int64, error) {
	scope := domain.AccountScopeFrom(ctx)
	ownerPred := ""
	args := []any{id}
	if scope.Set {
		ownerPred = ` AND r.owner_uid = $2`
		args = append(args, scope.OwnerUID)
	}
	rows, err := r.queryRows(ctx, fmt.Sprintf(probeRuleHistoryDeleteSQL, ownerPred), args)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	deleted := int64(-1)
	accounts := make([]int64, 0, 16)
	seen := make(map[int64]struct{}, 16)
	for rows.Next() {
		var n int64
		var accountID *int64
		if err := rows.Scan(&n, &accountID); err != nil {
			return nil, err
		}
		deleted = n
		if accountID == nil {
			continue
		}
		if _, ok := seen[*accountID]; ok {
			continue
		}
		seen[*accountID] = struct{}{}
		accounts = append(accounts, *accountID)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if deleted <= 0 {
		// 影响行数是「作用域真的生效了吗」的唯一证据：一个恒返回成功的实现（不检查
		// 行数）会让越域删除静默成功。此处的行数来自 CTE 的 count(*)，比 RowsAffected
		// 更直白（这条语句的主查询恒返回 ≥1 行）。
		return nil, fmt.Errorf("probe rule %d: %w", id, ErrNotFound)
	}
	return accounts, nil
}

// CountProbeRules 是 owner 作用域下的规则总数（供应商面配额/列表头用）。
func (r *ProbeRuleRepo) CountProbeRules(ctx context.Context) (int64, error) {
	scope := domain.AccountScopeFrom(ctx)
	query := `SELECT count(*) FROM public.probe_rules`
	var args []any
	if scope.Set {
		query += ` WHERE owner_uid = $1`
		args = append(args, scope.OwnerUID)
	}
	rows, err := r.queryRows(ctx, query, args)
	if err != nil {
		return 0, err
	}
	defer rows.Close()
	if !rows.Next() {
		return 0, rows.Err()
	}
	var n int64
	return n, rows.Scan(&n)
}

// —— 目标选择器的唯一 SQL 实现（spec §5.1） ——

// probeTargetBinder 渲染选择器谓词里的两类参数。
//
// 两类必须分开，不能收敛成一个 `func(any) string`：
//   - owner 恒是**真实占位符**（管理面根本不调用它），而且谓词文本里必须显式写出
//     `$%d`——仓库作用域门禁按字面量识别 rawSQL fence 站点；
//   - id 数组有两种形态：真参数（DueAndMissing）或行内表达式 ARRAY[r.id]
//     （CountProbeTargetMatches 的 per-ref 命中判定）。
type probeTargetBinder struct {
	// owner 绑定 owner uid 并返回参数序号。
	owner func(uid int64) int
	// ids 绑定一个 id 数组并返回它的 SQL 表达式（通常是 $N）。
	ids func(ids []int64) string
}

// probeTargetPredicate 生成「账号 alias 命中目标选择器」的 AND 片段（含前导 AND）。
//
// **全仓唯一实现**：DueAndMissing（本 tick 探谁）与 CountProbeTargetMatches（unmatched
// 摘要）必须共用它。两份谓词的后果不是「有点冗余」，而是读面说「这条规则覆盖
// 账号 A」、worker 实际只探账号 B——两者都自洽，没有任何报错。
//
// 语义（维度间 AND、维度内 OR）：
//
//	scope.Set       ⇒ AND a.supplier_user_id = <owner>            （供应商面收窄）
//	Groups 非空     ⇒ AND EXISTS(account_groups ⋈ 存活 groups …)
//	Templates 非空  ⇒ AND EXISTS(存活 templates ⋈ a.template_id …)
//	Accounts 非空   ⇒ AND a.id = ANY(...)
//
// 任一维度为空 = 该维不设限；三维皆空 = 该 owner 作用域内全部账号。存活判据必须
// **显式**写出来：软删的分组/模板行仍在表里（软删只置 deleted_at），漏掉 deleted_at
// 就会把「已下线的分组」继续当成有效目标。
//
// fail-closed：引用不存在/已软删/属他人 ⇒ 只是不匹配。**绝不**退化成「全部账号」——
// 那正是 U2 裁决要消灭的 fail-open（旧 worker 在分组解析失败时探该 owner 全部账号，
// 一次配置失误放大成全量探测）。
//
// bind 把参数值装进调用方的参数列表并返回它的 SQL 表达式（通常是 `$N`）：谓词因此
// 既能嵌进「整体选择器」查询（DueAndMissing），也能嵌进「单个 ref 命中数」查询
// （CountProbeTargetMatches 用行内 ARRAY[r.id] 表达式，见那边的注释）。
func probeTargetPredicate(
	targets domain.ProbeTargets,
	scope domain.AccountScope,
	alias string,
	bind probeTargetBinder,
) string {
	var b strings.Builder
	if scope.Set {
		// 供应商面：数据由 a.supplier_user_id 收窄（§6 的「不泄露存在性」）。
		// 管理面**整行删掉**这个谓词，绝不写成 supplier_user_id = 0（NULL 也不匹配
		// `=`，那会把平台账号与所有供应商账号一起静默丢光）。
		//
		// 这里的 owner 谓词**必须是一段含 `$` 的字面量模板**：仓库的作用域门禁
		// （pg_scope_fence_test.go）按字面量识别 rawSQL fence 站点，把占位符拼在
		// 字面量之外会让该站点在门禁里"消失"，从而漏掉它的三态行为行。
		fmt.Fprintf(&b, " AND %s.supplier_user_id = $%d", alias, bind.owner(scope.OwnerUID))
	}
	if len(targets.Groups) > 0 {
		// 存活判据显式：软删的分组 account_groups 行仍在，必须 JOIN 回 groups 看 deleted_at。
		b.WriteString(" AND EXISTS (SELECT 1 FROM public.account_groups ag JOIN public.\"groups\" gr ON gr.id = ag.group_id AND gr.deleted_at IS NULL WHERE ag.account_id = ")
		b.WriteString(alias)
		b.WriteString(".id AND ag.group_id = ANY(")
		b.WriteString(bind.ids(canonicalIDsOf(targets.Groups)))
		b.WriteString("::bigint[]))")
	}
	if len(targets.Templates) > 0 {
		// 同上：软删的模板 account 行仍指向它。
		b.WriteString(" AND EXISTS (SELECT 1 FROM public.\"templates\" t WHERE t.id = ")
		b.WriteString(alias)
		b.WriteString(".template_id AND t.deleted_at IS NULL AND t.id = ANY(")
		b.WriteString(bind.ids(canonicalIDsOf(targets.Templates)))
		b.WriteString("::bigint[]))")
	}
	if len(targets.Accounts) > 0 {
		b.WriteString(" AND ")
		b.WriteString(alias)
		b.WriteString(".id = ANY(")
		b.WriteString(bind.ids(canonicalIDsOf(targets.Accounts)))
		b.WriteString("::bigint[])")
	}
	return b.String()
}

// canonicalIDsOf 让谓词里的数组参数恒为去重升序（同一条规则 → 同一份参数，便于
// 结构测试比对，也让「同一条选择器」在两次解析之间稳定）。
func canonicalIDsOf(ids []int64) []int64 {
	return domain.CanonicalTargets(domain.ProbeTargets{Accounts: ids}).Accounts
}

// probeBaseAccountPredicate 是**服务域基座谓词**的唯一实现（spec probe-facts-only §5.1）。
//
// 定义：`enabled AND deleted_at IS NULL AND failed_at IS NULL`——即「这个账号现在真的
// 能被网关拿去用」。三个合取项各有来源：
//   - enabled / deleted_at：既有服务域（0001 的 accounts）；
//   - failed_at：运行时判死（0005 的 failure_epoch 家族）。判死账号**不再进入周期探测**：
//     继续探它既是无效工作（路由已经不会选它），也会让「恢复」这件事看起来像探测的
//     职责。/recover 清掉 failed_at 后它自动重新进入目标集。
//
// **唯一实现**：DueAndMissing（本 tick 探谁）与 CountProbeTargetMatches（unmatched
// 摘要）都从这里渲染。两份基座谓词的后果与两份选择器谓词同款——读面说「这条规则覆盖
// 账号 A」而 worker 只探 B，两边都不报错。源码门 `TestProbeBasePredicateSingleSource`
// 断言 `failed_at IS NULL` 在 repository 生产代码里只出现一次（就是这里）。
//
// alias 是账号表的别名（两处调用都是 `a`）。返回串**自带前导 AND**，可直接拼进
// WHERE。判死是「服务域」而非「选择器」的一部分：它不受 targets 三维影响，也不出现在
// unmatched 的 per-ref 命中数语义之外。
func probeBaseAccountPredicate(alias string) string {
	return " AND " + alias + ".enabled AND " + alias + ".deleted_at IS NULL AND " + alias + ".failed_at IS NULL"
}

// probeTargetMatchSQL 是 CountProbeTargetMatches 的语句骨架。
//
// 形状（spec §5.1）：`unnest(dim,id)` → LEFT JOIN 目标账号集 → `GROUP BY dim, id`。
// 三个维度各一段：`(r.dim = $g<该维谓词>)`——谓词片段自带前导 ` AND `，因此这里的
// 拼接不额外写 AND（空维度 ⇒ 片段为空 ⇒ 该分支退化成 `r.dim = $g`，而 refs 里根本
// 没有那个维度的行，语义上恒不成立，不会产生「恒真」漏洞）。谓词仍来自
// probeTargetPredicate（唯一实现），只是把「数组参数」换成行内 ARRAY[r.id] 表达式，
// 因此每行 ref 都拿它自己的 id 去判命中，而不是把三组合取在一起。
//
// 基座谓词由 probeBaseAccountPredicate(「a」) 渲染（与 DueAndMissing **同源**，
// 含 `failed_at IS NULL`）：判死账号不计入 resolved_accounts，显式选中它时落在
// unmatched（spec §5.1）。
//
// 占位符：%s=dim 数组、%s=id 数组、%s=基座谓词（含前导 AND）、%s=owner 谓词
// （管理面为空串）、随后三对 (dim 值, 该维谓词)。
const probeTargetMatchSQL = `WITH refs AS (
  SELECT * FROM unnest(%s::text[], %s::bigint[]) AS t(dim, id)
)
SELECT r.dim, r.id, count(x.account_id) AS matches
  FROM refs r
  LEFT JOIN LATERAL (
        SELECT a.id AS account_id
          FROM public.accounts a
         WHERE true%s%s
           AND ((r.dim = %s%s)
             OR (r.dim = %s%s)
             OR (r.dim = %s%s))
       ) x ON true
 GROUP BY r.dim, r.id`

// CountProbeTargetMatches 返回**每个目标引用**在 owner 作用域内命中的账号数（0 = 未命中）。
//
// 「未命中」是 per-id 可判定的：某个 id 在本维度内（叠加 owner scope 与基座谓词）
// 命中 0 个账号。它与三维合取结果无关——这正是 `unmatched` 要报告的语义（「你写的
// 这个 id 在你能看到的范围内没有任何账号」，不区分不存在/他人/已软删，§6 不泄露
// 存在性）。读不出（DB 故障）⇒ 整页报错，绝不返回空摘要伪装「全都命中」。
func (r *ProbeRuleRepo) CountProbeTargetMatches(
	ctx context.Context,
	targets domain.ProbeTargets,
	scope domain.AccountScope,
) (map[ProbeTargetRef]int64, error) {
	query, args, n := probeTargetMatchQuery(targets, scope)
	out := make(map[ProbeTargetRef]int64, n)
	if n == 0 {
		return out, nil
	}
	rows, err := r.queryRows(ctx, query, args)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var ref ProbeTargetRef
		var matches int64
		if err := rows.Scan(&ref.Dim, &ref.ID, &matches); err != nil {
			return nil, err
		}
		out[ref] = matches
	}
	return out, rows.Err()
}

// probeTargetMatchQuery 构造 CountProbeTargetMatches 的语句与参数（独立成函数以便用
// **不连云**的单元测试钉住 SQL 形态——占位符与片段拼接的错位是这条语句唯一的
// 高发 bug：空维度会拼出悬空 ` AND `，多一个参数会让 $N 指向别的东西，两者都是
// 42601/22P02 级的真库才炸的错误）。
//
// 返回 refCount（三维 id 总数）：0 表示不必查库。
func probeTargetMatchQuery(
	targets domain.ProbeTargets,
	scope domain.AccountScope,
) (query string, args []any, refCount int) {
	canonical := domain.CanonicalTargets(targets)
	// 逐维展开成 (dim, id) 平行数组（与 SQL 的 unnest 一一对应）。
	dims := make([]string, 0, 3*domain.ProbeTargetsMaxPerDim)
	ids := make([]int64, 0, 3*domain.ProbeTargetsMaxPerDim)
	appendDim := func(dim string, list []int64) {
		for _, id := range list {
			dims = append(dims, dim)
			ids = append(ids, id)
		}
	}
	appendDim(domain.ProbeTargetDimGroups, canonical.Groups)
	appendDim(domain.ProbeTargetDimTemplates, canonical.Templates)
	appendDim(domain.ProbeTargetDimAccounts, canonical.Accounts)
	if len(ids) == 0 {
		return "", nil, 0
	}

	// 三维片段：每一行 ref 用自己的 id 当数组内容，因此这里不装参数（行内表达式）。
	inline := probeTargetBinder{
		owner: func(uid int64) int { return 0 }, // 平台作用域下不会调用
		ids:   func([]int64) string { return "ARRAY[r.id]" },
	}
	groupsPred := probeTargetPredicate(
		domain.ProbeTargets{Groups: canonical.Groups}, domain.PlatformAccountScope(), "a", inline)
	templatesPred := probeTargetPredicate(
		domain.ProbeTargets{Templates: canonical.Templates}, domain.PlatformAccountScope(), "a", inline)
	accountsPred := probeTargetPredicate(
		domain.ProbeTargets{Accounts: canonical.Accounts}, domain.PlatformAccountScope(), "a", inline)

	args = make([]any, 0, 7)
	bind := probeTargetBinder{
		owner: func(uid int64) int {
			args = append(args, uid)
			return len(args)
		},
		ids: func(ids []int64) string {
			args = append(args, ids)
			return fmt.Sprintf("$%d", len(args))
		},
	}
	ownerPred := probeTargetPredicate(
		domain.ProbeTargets{}, scope, "a", bind) // 空选择器 ⇒ 只剩 owner 谓词
	bindStr := func(v any) string {
		args = append(args, v)
		return fmt.Sprintf("$%d", len(args))
	}
	dimArg := bindStr(dims)
	idArg := bindStr(ids)
	groupsDimArg := bindStr(domain.ProbeTargetDimGroups)
	templatesDimArg := bindStr(domain.ProbeTargetDimTemplates)
	accountsDimArg := bindStr(domain.ProbeTargetDimAccounts)

	query = fmt.Sprintf(probeTargetMatchSQL, dimArg, idArg, probeBaseAccountPredicate("a"), ownerPred,
		groupsDimArg, groupsPred, templatesDimArg, templatesPred, accountsDimArg, accountsPred)
	return query, args, len(ids)
}

// queryProbeRuleRows 执行一条返回 probeRuleColumns 的查询并扫描成切片。
func (r *ProbeRuleRepo) queryProbeRuleRows(ctx context.Context, query string, args []any) ([]ProbeRuleRow, error) {
	rows, err := r.queryRows(ctx, query, args)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]ProbeRuleRow, 0, 16)
	for rows.Next() {
		row, serr := scanProbeRuleRow(rows)
		if serr != nil {
			return nil, serr
		}
		out = append(out, row)
	}
	return out, rows.Err()
}

// scanProbeRuleRow 按 probeRuleColumns 的列序扫描一行，并解析 targets / labels。
//
// targets 与 labels 的**任何**解析失败都降级成 `*Err` + `*Corrupt`（而不是让整次读取
// 失败）：坏规则必须能被看见、被修掉，否则它会永远挡住列表页。SQL 层错（schema 漂移、
// 列类型不对）仍然原样返回错误——那是我们的 bug，不是数据脏。
//
// 两个脏值位**互不影响**：targets 坏而 labels 好时，labels 照旧可用（它们是两件正交的
// 事实）；`Corrupt` 只表达「这一位不可用」，不是「整行不可用」。
func scanProbeRuleRow(rows rowScanner) (ProbeRuleRow, error) {
	var row ProbeRuleRow
	var rawTargets, rawLabels []byte
	err := rows.Scan(
		&row.Rule.ID, &row.Rule.OwnerUID, &row.Rule.Name, &rawTargets, &row.Rule.Model,
		&row.Rule.Prompt, &row.Rule.ExpectRegex, &row.Rule.Format, &row.Rule.Kind,
		&row.Rule.LatencyBudgetMS, &rawLabels,
		&row.Rule.IntervalS, &row.Rule.Enabled,
		&row.Rule.Revision, &row.Rule.CreatedAt, &row.Rule.UpdatedAt,
	)
	if err != nil {
		return ProbeRuleRow{}, err
	}
	labels, lerr := domain.ParseLabels(rawLabels)
	if lerr != nil {
		row.LabelsErr = fmt.Errorf("probe rule %d: %w", row.Rule.ID, lerr)
		row.Rule.LabelsCorrupt = true
	} else {
		row.Rule.Labels = labels
	}
	targets, terr := domain.ParseTargets(rawTargets)
	if terr != nil {
		row.TargetsErr = fmt.Errorf("probe rule %d: %w", row.Rule.ID, terr)
		row.Rule.TargetsCorrupt = true
		return row, nil
	}
	row.Rule.Targets = domain.CanonicalTargets(targets)
	return row, nil
}

// queryRows 走 ent driver 载体的查询（规则表只有 ent driver 一个载体：它没有
// 需要 pgx 专有能力的列——没有数组、没有 COPY；Ring 的 advisory lock 走
// ProbeRuleStateRepo，那边才需要池）。
func (r *ProbeRuleRepo) queryRows(ctx context.Context, query string, args []any) (*probeRuleRows, error) {
	if r.driver == nil {
		return nil, errors.New("probe rule repo: ent driver is not configured")
	}
	rows := &entsql.Rows{}
	if err := r.driver.Query(ctx, query, args, rows); err != nil {
		return nil, err
	}
	return &probeRuleRows{rowScanner: rows, closeFunc: func() { _ = rows.Close() }}, nil
}

// execAffected 执行一条写语句，返回影响行数。
func (r *ProbeRuleRepo) execAffected(ctx context.Context, query string, args []any) (int64, error) {
	if r.driver == nil {
		return 0, errors.New("probe rule repo: ent driver is not configured")
	}
	exe := &entSettleTx{drv: r.driver}
	return exe.ExecAffected(ctx, query, args)
}

// probeRuleRows 是归一化的行集句柄：rowScanner + Close。
//
// 两个载体（*pgx.Rows 与 *entsql.Rows）的 Close 签名不同（pgx 无返回值、entsql
// 返回 error），因此在这里收敛成一个无返回值的 Close——与 billingRows 同款纪律。
type probeRuleRows struct {
	rowScanner
	closeFunc func()
}

// Close 释放行集（幂等语义由底层驱动保证；非事务读路径无可处置的错误）。
func (p *probeRuleRows) Close() { p.closeFunc() }
