// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package repository

// probe_rule_state_repo.go 是 probe_rule_state 的覆盖写面 + 批量到期查询
// （spec-probe-rules §1.2 / §3.7 / §5.2）。
//
// 本文件是本规格「做错就静默失效」的两个点（评审 B1 / B2）的唯一实现：
//
//	B1  候选集由**账号集合**驱动（DueAndMissing 的驱动表是 accounts，状态表只
//	    LEFT JOIN）—— 否则「规则刚建好、命中 1000 个账号」时一个探测都不发生，
//	    而且没有任何报错。
//	B2  AdvanceDueBulk 的 identity_revision 必须**逐行**（六数组等长 unnest）——
//	    否则一批 256 个账号里只有一个命中，其余 next_due_at 不推进 ⇒ 饥饿环。
//
// 池依赖：AcquireRuleTickLock 需要**专用连接**持有会话级 advisory lock（池连接
// 复用即丢锁，形态逐字对齐 billing_cursor.go 的 AcquireBillingLock）。其余方法
// 双载体（pool 优先，nil 回落 ent driver），与 BillingRepo 同款纪律。

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"entgo.io/ent/dialect"
	entsql "entgo.io/ent/dialect/sql"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/is7qin/c3api/internal/domain"
)

// probeRuleLockNamespace 是探测规则锁的独立命名空间（高 32 位）。
//
// 高 32 位固定为 "prbl"，低 32 位放 ruleID。与既有三个键不相交的**真实理由**
// （实测过，不是「既有键高位都是 0」这种假话）：
//
//	statsAggLockKey        = 0x00000000_53746174  （高 32 位 = 0）
//	billingCursorLockKey   = 0x00000000_62696c63  （高 32 位 = 0）
//	supplierCreditLockKey  = 0x73757070_63726564  （高 32 位 = 0x73757070）
//	本键范围 = [0x7072626c_00000000, 0x7072626c_ffffffff]
//
// 三个既有键都**不在**这个区间内（前两个高 32 位是 0；第三个高 32 位是
// 0x73757070 ≠ 0x7072626c）。⇒ 区间不相交，且本键恒 >= 0x7072626c00000000 > 0，
// 不会退化成 0。
//
// ⚠ 禁用 XOR 取键（即 `base ^ ruleID`）：ruleID 是自增 id，`^ 0x7072626c` 不是到
// 安全区间的双射——ruleID == 0x7072626c 时键退化成 0，而 0 是
// pg_advisory_lock(0) 的合法键，可能与任何东西撞；ruleID 为负数时也可能落进上面
// 三个既有键的值。
const probeRuleLockNamespace int64 = 0x7072626c << 32 // "prbl" 在命名空间位

// ProbeRuleTickLockKey 是该规则的会话级 advisory lock 键（纯函数：同一条规则在
// 所有实例上算出同一键，否则互斥失效）。
//
// id 只占低 32 位且强制非负 ⇒ 键恒 >= probeRuleLockNamespace。
//
// 低 32 位的 id 上界 = 4294967295。probe_rules 是人类手建的配置（量级几十~几百），
// 这个上界实际不可能触发；真超过了也只是两条规则共享一把锁——性能退化成串行，
// **不会产生错误结论**（锁的作用是省资源，不是正确性前提）。
func ProbeRuleTickLockKey(ruleID int64) int64 {
	if ruleID < 0 {
		// 自增 id 理论上非负；真出现负数说明数据坏了，用其绝对值把负数折回非负
		// 低 32 位，仍然稳定。
		ruleID = -ruleID
	}
	return probeRuleLockNamespace | (ruleID & 0xffffffff)
}

// maxAdvanceDueBulkRows 是单条 AdvanceDueBulk 语句的行数上限；超了分片。
//
// 6 个数组 × N 行 = 6 个绑定参数（数组本身是一个参数），所以参数个数与行数无关，
// 这里限的是单语句的 UPDATE 规模（写放大/锁持有期），与 §3.3 的批大小同源。
const maxAdvanceDueBulkRows = 1000

// ProbeRuleStateRepo 是 probe_rule_state 的覆盖写面 + 批量到期查询。
//
// 方法面必须**批量**而不是逐行：DueAndMissing 一次查询同时给出候选与上次结论
// （消灭「先查账号再查状态」的两段式与 N+1），AdvanceDueBulk 一次 unnest 批量
// UPDATE（不在循环里逐条写）。
type ProbeRuleStateRepo struct {
	driver dialect.Driver
	// pool pgx 连接池：advisory lock 的专用连接需要它；nil = 无池装配
	// （AcquireRuleTickLock 返回显式错误——跨实例互斥不可静默缺失）。
	pool *pgxpool.Pool
}

// dueAndMissingSelect 是 DueAndMissing 的**唯一**整行 SQL 模板。
//
// 历史：0007 时代这里是**两条**完整 SQL（供应商面 / 管理面），因为「拼 owner 谓词」
// 与「不拼」被当成结构差异。probe-conditions 把选择器谓词抽成
// probeTargetPredicate（唯一实现）之后，owner 谓词变成了那个片段的一部分，模板只剩
// 一条：`%s` 是选择器片段（含 owner），`$%d` 是 now / limit 的参数序号。参数序号由
// dueAndMissingQuery 按片段的实际参数个数算，因此供应商面与管理面各自编号仍自洽。
//
// ⚠ **不能传 `$N = 0` 代替省略 owner**：`supplier_user_id = 0` 不匹配任何行（NULL
// 也不匹配 `=`），会把平台账号与所有供应商账号一起静默丢光。这是本条唯一想防的错误。
//
// 模板的三个要点（与 0007 相同、不得回退）：
//
//  1. 驱动表是 **accounts**，状态表只 LEFT JOIN。反过来（状态表驱动）必然漏掉
//     没有状态行的账号 ⇒ 首次探测永远不发生（B1）。
//  2. revision 谓词写在 **ON** 里（读侧挡）。写在 UPDATE 的 WHERE（写侧挡）只能防
//     「别推进」，防不了「该探测却没探测」。
//  3. COALESCE(st.next_due_at,'-infinity')：无状态行天然 due，且 ORDER BY 时排最前
//     ——新账号不被已经到期的老账号挤出 LIMIT 之外。
//
// 占位符：`%s` 是基座谓词（`probeBaseAccountPredicate("a")`，含前导 AND），第二个
// `%s` 是选择器谓词（含 owner），`$%d` 依次是 now / limit 的参数序号。基座谓词必须在
// **模板里**渲染而不是各自拼一份：`failed_at IS NULL` 一旦漏在某条查询上，判死账号就会
// 只被读到一半（列表说 0 个账号、worker 照探）。
//
// 「有没有有效状态行」的判据是 `state_identity_revision` 非空：LEFT JOIN 的 ON 里
// 已经要求 `st.identity_revision = a.identity_revision`，所以命中时它必非空。0007 时代
// 用的是 `st.outcome`，但那一列已经随 0011 的 contract 删除。
const dueAndMissingSelect = `SELECT a.id                  AS account_id,
       a.identity_revision  AS identity_revision,
       a.name               AS account_name,
       st.identity_revision AS state_identity_revision,
       st.consecutive_failures          AS consecutive_failures,
       st.consecutive_answer_failures   AS consecutive_answer_failures,
       NULLIF(COALESCE(st.next_due_at, '-infinity'::timestamptz), '-infinity'::timestamptz) AS next_due_at,
       COALESCE(st.rule_revision, 0)    AS rule_revision
FROM public.accounts a
LEFT JOIN public.probe_rule_state st
       ON st.account_id = a.id
      AND st.rule_id    = $1
      AND st.rule_revision     = $2
      AND st.identity_revision = a.identity_revision
WHERE true
  %s
  %s
  AND COALESCE(st.next_due_at, '-infinity'::timestamptz) <= $%d
ORDER BY COALESCE(st.next_due_at, '-infinity'::timestamptz) ASC,
         a.id ASC
LIMIT $%d`

// DueRow 是 DueAndMissing 的一行：候选账号 + 它**上次的结论**。
//
// 把两者放在一起返回是刻意的：分成「先 ListAccounts 再逐账号查状态」既漏首次探测
// （B1），又是 N+1。一次查询同时给出候选与上次结论，消灭了这个两段式。
type DueRow struct {
	AccountID int64
	// IdentityRevision 是**账号当前**的 identity_revision（来自 accounts，不是来自
	// 状态表）。AdvanceDueBulk 用它做逐行 fencing。
	IdentityRevision int64
	AccountName      string
	// hasState 是「LEFT JOIN 命中有效状态行」的判据（= state_identity_revision 非空）。
	// 首次探测或 revision 已变时它是 false（旧行被 LEFT JOIN 挡掉）。
	hasState                  bool
	ConsecutiveFailures       int
	ConsecutiveAnswerFailures int
	// NextDueAt 无状态行时为零值：SQL 侧用 NULLIF 把 COALESCE 出来的
	// '-infinity' 换回 NULL（Go 的 time.Time 装不下 -Infinity），排序仍用
	// '-infinity' 那个表达式，因此「无行排最前」的语义不受影响。
	NextDueAt    time.Time
	RuleRevision int64
}

// HasState 报告这一行是否带着一条**有效**的状态行。
//
// 判据是 `state_identity_revision` 非空（LEFT JOIN 未命中 ⇒ NULL）。不用 NextDueAt
// 判：那是 '-infinity'，靠时间值猜「有没有状态」是一个模糊判据。
func (r DueRow) HasState() bool { return r.hasState }

// PrevState 把上次计数投影成 domain.ProbeRuleState（喂给 domain.Observe）。
//
// **只填 Observe 真正消费的两个计数**：`IdentityRevision`/`RuleRevision` 由 worker
// 直接写进**新**状态行（它们描述的是「本次写入的 fencing 代际」，不是上次的），
// `NextDueAt`/`ObservedAt`/`ProbedAt` 属调度面与写入面。无状态行时返回零值 ⇒ observe
// 按「首次探测」处理（两个计数从 0 起）。
func (r DueRow) PrevState(ruleID int64) domain.ProbeRuleState {
	return domain.ProbeRuleState{
		RuleID:                    ruleID,
		AccountID:                 r.AccountID,
		ConsecutiveFailures:       r.ConsecutiveFailures,
		ConsecutiveAnswerFailures: r.ConsecutiveAnswerFailures,
	}
}

// DueAndMissing 一次取回本 tick 该规则的全部候选（**含从未探测过的账号**）。
//
// 候选集由**目标选择器**决定（targets 三维 AND/OR，见 probeTargetPredicate）：
// ownerScope.Scope 由谓词自己拼（管理面整行不拼），调用方因此不再有「情形 A/B」的
// 分支——两套整行 SQL 已合并为一条模板。
func (r *ProbeRuleStateRepo) DueAndMissing(
	ctx context.Context,
	ruleID, ruleRevision int64,
	targets domain.ProbeTargets,
	ownerScope domain.AccountScope,
	now time.Time,
	limit int,
) ([]DueRow, error) {
	if limit <= 0 {
		return nil, nil
	}
	query, args := dueAndMissingQuery(ruleID, ruleRevision, targets, ownerScope, now, limit)
	rows, err := r.queryRows(ctx, query, args)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := make([]DueRow, 0, 32)
	for rows.Next() {
		var row DueRow
		// LEFT JOIN 未命中时**所有**状态列都是 NULL：
		// 计数列与 next_due_at 也必须按可空接收再归一成零值，否则首次探测会在这里
		// scan 失败——而「首次探测」正是 B1 要保证能跑的那条路径（这条在实现第二轮
		// 被真库测试当场抓住）。
		//
		// 用 database/sql 的 Null* 而不是指针：entsql.Rows 的行扫描面只认
		// driver.Valuer/sql.Scanner（仓库既有代码同一个取向，见 ext_codex_repo.go
		// 的 sql.NullTime）。
		var stateIdentity sql.NullInt64
		var failures, answerFailures sql.NullInt32
		var nextDue sql.NullTime
		if err := rows.Scan(
			&row.AccountID, &row.IdentityRevision, &row.AccountName,
			&stateIdentity,
			&failures, &answerFailures,
			&nextDue, &row.RuleRevision,
		); err != nil {
			return nil, err
		}
		row.hasState = stateIdentity.Valid
		row.ConsecutiveFailures = int(failures.Int32)
		row.ConsecutiveAnswerFailures = int(answerFailures.Int32)
		if nextDue.Valid {
			row.NextDueAt = nextDue.Time
		}
		out = append(out, row)
	}
	return out, rows.Err()
}

// dueAndMissingQuery 是 DueAndMissing 的 SQL/参数构造（独立成函数以便用**不连云**
// 的单元测试钉住模板与参数序号——B1 的锚点测试不必依赖 PG）。
//
// 参数序：$1=ruleID、$2=ruleRevision，随后是**选择器片段自己的参数**（owner 与三维
// 数组，顺序由 probeTargetPredicate 决定），最后是 now 与 limit。后两个的序号按片段
// 实际吃掉的参数个数算出来，因此供应商面（多一个 owner 参数）与管理面的编号各自自洽
// ——这就是「两套模板变一条」之后唯一还需要小心的地方。
func dueAndMissingQuery(
	ruleID, ruleRevision int64,
	targets domain.ProbeTargets,
	ownerScope domain.AccountScope,
	now time.Time,
	limit int,
) (string, []any) {
	args := make([]any, 0, 8)
	args = append(args, ruleID, ruleRevision)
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
	predicate := probeTargetPredicate(targets, ownerScope, "a", bind)
	nowArg := len(args) + 1
	limitArg := len(args) + 2
	args = append(args, now, limit)
	return fmt.Sprintf(dueAndMissingSelect, probeBaseAccountPredicate("a"), predicate, nowArg, limitArg), args
}

// advanceDueBulkSQL 是「跳过推进」的批量 UPDATE：只推进 next_due_at / observed_at，
// **不动判定列**（outcome/reason/计数）。
//
// ⚠ revision 谓词必须是**逐行数组**，不是单值 $5/$6（评审 B2）。上一版用单个
// $5(rule_revision)/$6(identity_revision) 过滤整批，这是错的：
//
//   - rule_revision 在同一批里确实相同（一批就是一条规则）——单值可以；
//   - identity_revision 是**账号级**的，同一批里 256 个账号可能各不相同。用单值
//     过滤 ⇒ 除一个账号外**全部不命中** ⇒ 那些账号的 next_due_at 不被推进 ⇒ 它们
//     下一 tick 立即又到期 ⇒ 重新掉进饥饿环（只是换了个触发原因）。
//
// 修法：把两个 revision 都作为与 rule_id/account_id 等长的数组塞进 unnest，在 v 里
// 逐行比较。参数等长也顺便堵死了「双 SRF 位置配对」的对齐陷阱。
//
// 「跳过未探测的账号」不会因为该账号没有状态行而失败：它们本来就没有行要推进
// （下一次 DueAndMissing 会因为 LEFT JOIN 未命中而重新选中它）。
const advanceDueBulkSQL = `UPDATE public.probe_rule_state AS s
SET next_due_at = v.next_due, observed_at = v.observed
FROM (SELECT * FROM unnest(
              $1::bigint[], $2::bigint[],
              $3::bigint[], $4::bigint[],
              $5::timestamptz[], $6::timestamptz[])
          AS t(rule_id, account_id, rule_revision, identity_revision, next_due, observed)) v
WHERE s.rule_id           = v.rule_id
  AND s.account_id        = v.account_id
  AND s.rule_revision     = v.rule_revision
  AND s.identity_revision = v.identity_revision`

// AdvanceDue 是一行「被跳过」的事实：只推进到期时刻，不改判定列。
//
// 每个字段都必须来自**这一行自己**（`DueRow`），尤其是两个 revision——用一个
// 标量填满整批就是 B2 的错误。
type AdvanceDue struct {
	RuleID           int64
	AccountID        int64
	RuleRevision     int64
	IdentityRevision int64
	NextDue          time.Time
	Observed         time.Time
}

// AdvanceDueBulk 一次推进整批被跳过的 (rule, account)。
//
// **一个 tick 一次批量写，不是 N 次。** 上限是该 tick 被跳过的账号数；
// 超过 maxAdvanceDueBulkRows 时按该值分片（每片仍是一条语句，不是逐行）。
//
// 返回**命中行数**（各分片之和）。这不是入参行数：fencing 谓词会把「revision 已经
// 变了」的行挡掉，那是正确行为，但「一整批 0 命中」与「一整批全命中」在调度面上是
// 两件不同的事——前者说明状态行的 revision 已全部过期，后者说明饥饿环解药生效。
// 丢掉这个数字，这两种情况在测试里都无法区分，只剩下「next_due_at 变了没」这一条
// 间接证据。
//
// 调用方（worker）**不看**返回值：命中 0 行与写入失败对它的后果相同（下一 tick
// 重新入选，都是「没有假装探过」），所以它不是控制流。能被断言才是它存在的理由。
func (r *ProbeRuleStateRepo) AdvanceDueBulk(ctx context.Context, rows []AdvanceDue) (int64, error) {
	if len(rows) == 0 {
		return 0, nil
	}
	var affected int64
	for start := 0; start < len(rows); start += maxAdvanceDueBulkRows {
		end := min(start+maxAdvanceDueBulkRows, len(rows))
		n, err := r.advanceDueChunk(ctx, rows[start:end])
		affected += n
		if err != nil {
			return affected, err
		}
	}
	return affected, nil
}

// advanceDueChunk 打包六数组并执行一条 unnest UPDATE，返回影响行数。
//
// **六数组长度相等是结构保证，不需要运行期断言**：六个切片都由同一个 n 分配、
// 由同一个 rows 循环逐下标填充，长度恒等于 len(rows)。曾经这里有一条
// assertEqualLen 断言，但它在这个调用点**恒真**（构造上不可能不等长）——
// 删掉它任何测试都不会红，说明它只是看起来像保护。真正防止将来错位的是
// 「新增分量必须同步改这里的六个 make 与循环」，那由编译器与 review 保证。
//
// 为什么不能改成「按需构造某个数组」：unnest 多 SRF 的位置配对依赖 PG 版本，
// 长度不一致时行为未定义。要加分量，必须同时加 make 与赋值，别做成稀疏构造。
func (r *ProbeRuleStateRepo) advanceDueChunk(ctx context.Context, rows []AdvanceDue) (int64, error) {
	n := len(rows)
	ruleIDs := make([]int64, n)
	accountIDs := make([]int64, n)
	ruleRevisions := make([]int64, n)
	identityRevisions := make([]int64, n)
	nextDues := make([]time.Time, n)
	observeds := make([]time.Time, n)
	for i, row := range rows {
		ruleIDs[i] = row.RuleID
		accountIDs[i] = row.AccountID
		ruleRevisions[i] = row.RuleRevision
		identityRevisions[i] = row.IdentityRevision
		nextDues[i] = row.NextDue
		observeds[i] = row.Observed
	}
	return r.execAffected(ctx, advanceDueBulkSQL,
		[]any{ruleIDs, accountIDs, ruleRevisions, identityRevisions, nextDues, observeds})
}

// SaveState 覆盖写一个状态格（真跑过的才写，数量 ≤ 批大小/tick）。
//
// 单行 UPSERT：主键 (rule_id, account_id)。identity_revision/rule_revision 每次都
// 写**当前值**——这既是写入，也是 fencing 的刷新（旧 revision 的行被本次覆盖）。
//
// 它是 probe_rule_state 的**唯一写点**：七个事实列（availability/assertion/latency/
// status_code/error_class/preview_truncated/probed_at）+ 两个计数全由本语句写，
// `AdvanceDueBulk` 一律不碰它们（它只推进 next_due_at/observed_at）。源码门
// `TestProbeStateSingleWriteSite` 钉住「唯一写点」，A13 的另一半钉住「不再写
// outcome/reason 这对已删除的镜像列」（0011 之后它们连列都不存在）。
//
// probed_at 用 COALESCE 保护：它是「真观测时刻」，只有本函数会写；万一带了 nil
// （调用方 bug 或跳过路径误调），不得把**已经存在的**真观测时刻抹掉——那会让一条
// 探过的状态格退回「从未探过」，账号条件投影随即把它当成不存在。
func (r *ProbeRuleStateRepo) SaveState(ctx context.Context, state domain.ProbeRuleState) error {
	const query = `INSERT INTO public.probe_rule_state
	(rule_id, account_id, identity_revision, rule_revision,
	 consecutive_failures, consecutive_answer_failures, next_due_at, observed_at,
	 availability_status, assertion_status, latency_ms, status_code, error_class,
	 preview_truncated, probed_at)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15)
ON CONFLICT (rule_id, account_id) DO UPDATE SET
	identity_revision = EXCLUDED.identity_revision,
	rule_revision = EXCLUDED.rule_revision,
	consecutive_failures = EXCLUDED.consecutive_failures,
	consecutive_answer_failures = EXCLUDED.consecutive_answer_failures,
	next_due_at = EXCLUDED.next_due_at,
	observed_at = EXCLUDED.observed_at,
	availability_status = EXCLUDED.availability_status,
	assertion_status = EXCLUDED.assertion_status,
	latency_ms = EXCLUDED.latency_ms,
	status_code = EXCLUDED.status_code,
	error_class = EXCLUDED.error_class,
	preview_truncated = EXCLUDED.preview_truncated,
	probed_at = COALESCE(EXCLUDED.probed_at, public.probe_rule_state.probed_at)`
	_, err := r.execAffected(ctx, query, []any{
		state.RuleID, state.AccountID, state.IdentityRevision, state.RuleRevision,
		state.ConsecutiveFailures, state.ConsecutiveAnswerFailures,
		state.NextDueAt, state.ObservedAt,
		orUnknownStatus(state.AvailabilityStatus), orUnknownStatus(state.AssertionStatus),
		state.LatencyMS, state.StatusCode, state.ErrorClass, state.PreviewTruncated, state.ProbedAt,
	})
	return err
}

// orUnknownStatus 把空状态归一成 unknown。
//
// 事实列是 NOT NULL + 词表 CHECK（0008）：空串会被 DB 拒绝（500）。归一放在**唯一
// 写点**最划算——调用方漏填只会退化成「暂不可判定」，那是三态里唯一安全的默认值
// （反过来说，把未知压成 false 会制造一批看起来坏了的账号，压成 true 是谎报健康）。
func orUnknownStatus(status string) string {
	if status == "" {
		return domain.ProbeConditionStatusUnknown
	}
	return status
}

// ProbeRuleStateQuery 是状态格列表的过滤条件（分页 + 可选筛选）。
type ProbeRuleStateQuery struct {
	// RuleID >0 只看该规则；0 = 全部规则。
	RuleID int64
	// AccountID >0 只看该账号；0 = 全部账号。
	AccountID int64
	// LabelFilter 非 nil 时只取**命中该 label 声明**的格子（spec probe-labels-picker
	// §4.3(a)）：key + value 由调用方从 `label=key=value` 参数解析（`domain.ParseLabelKeyValue`）。
	//
	// 判据是 SQL 谓词 `probeLabelFilterPredicate`（本文件唯一实现）：它求值的是
	// **该行所属规则声明的 labels**（`r.labels`）在这**一行状态事实**上是否成立——
	// 与 `domain.ProbeLabels.Match` 同一条判据、同一份输入，等价性由真库对撞测试
	// `TestLabelsSQLMatchesDomain` 锚定（A7）。
	LabelFilter *domain.ProbeLabelKeyValue
	Limit       int
	Offset      int
}

const probeRuleStateColumns = `s.rule_id, s.account_id, s.identity_revision, s.rule_revision,
	s.consecutive_failures, s.consecutive_answer_failures,
	s.next_due_at, s.observed_at, r.name AS rule_name, COALESCE(a.name, '') AS account_name,
	s.availability_status, s.assertion_status, s.latency_ms, s.status_code,
	s.error_class, s.preview_truncated, s.probed_at, r.labels, r.kind`

const probeRuleStateFrom = `
FROM public.probe_rule_state s
JOIN public.probe_rules r ON r.id = s.rule_id`

func (r *ProbeRuleStateRepo) queryCount(ctx context.Context, query string, args []any) (int64, error) {
	rows, err := r.queryRows(ctx, query, args)
	if err != nil {
		return 0, err
	}
	defer rows.Close()
	var total int64
	if rows.Next() {
		if err := rows.Scan(&total); err != nil {
			return 0, err
		}
	}
	return total, rows.Err()
}

// ListProbeRuleStates 分页列出状态格，返回本页行与**总行数**（供分页 UI）。
//
// owner 谓词拼在 **probe_rules** 上（状态表自己没有 owner 列——归属是规则的）：
// 供应商面只能看到自己规则的格子。这一条忘拼就是一个跨租户泄露面，因此 SQL 里
// 写成显式片段而不是靠调用方传对参数。
func (r *ProbeRuleStateRepo) ListProbeRuleStates(ctx context.Context, q ProbeRuleStateQuery) ([]domain.ProbeRuleState, int64, error) {
	scope := domain.AccountScopeFrom(ctx)
	where, whereArgs := probeRuleStateWhere(q, scope)

	// 总数与页行走同一段 WHERE（否则分页器与列表不一致）。
	total, err := r.queryCount(ctx, `SELECT count(*)`+probeRuleStateFrom+where, whereArgs)
	if err != nil {
		return nil, 0, err
	}

	limit := q.Limit
	if limit <= 0 {
		limit = 100
	}
	offset := q.Offset
	if offset < 0 {
		offset = 0
	}
	args := append(append([]any{}, whereArgs...), limit, offset)
	// r.name / a.name 是展示冗余：状态格要能直接读出「哪个账号」，只给 id 等于
	// 把查找成本转给用户。LEFT JOIN accounts 而不是 INNER：账号被硬删时状态行
	// 会级联消失（FK ON DELETE CASCADE），但软删的账号仍在 accounts 里，
	// 保持能显示名字而非整行消失。
	// 读面**增选**七个事实列 + 该行规则的 `labels` 与 `kind`：观测面板要能显示「这次
	// 到底看到了什么」，而 label 由 `domain.ProbeLabels.Match(state)` 现算（服务端派生、
	// 从不落库，spec §4.3(b)）。
	//
	// **`r.kind` 是 label 判据的必需输入**（不是展示冗余）：`min_consecutive_answer_failures`
	// 带 kind 前置项（§4.2 / 评审 C3），没有它 Match 无法区分「计数器有意义」与「陈旧值」。
	// 这也是本 SELECT 相对上一版新增的两列——零额外往返（原来就 JOIN probe_rules）。
	query := `SELECT ` + probeRuleStateColumns + probeRuleStateFrom + `
LEFT JOIN public.accounts a ON a.id = s.account_id` + where + `
ORDER BY s.rule_id, s.account_id
LIMIT $` + fmt.Sprint(len(whereArgs)+1) + ` OFFSET $` + fmt.Sprint(len(whereArgs)+2)

	rows, err := r.queryRows(ctx, query, args)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()
	out := make([]domain.ProbeRuleState, 0, 32)
	for rows.Next() {
		var s domain.ProbeRuleState
		if err := scanProbeRuleState(rows, &s); err != nil {
			return nil, 0, err
		}
		out = append(out, s)
	}
	if err := rows.Err(); err != nil {
		return nil, 0, err
	}
	return out, total, nil
}

// ProbeRuleGridCell 仅供账号视图使用，不改变 worker 的状态模型。
type ProbeRuleGridCell struct {
	domain.ProbeRuleState
	AccountStatus string
	Historical    bool
}

// cells 内联到筛选与整行展开两处，共用归属围栏；按账号聚合时不物化名称和 labels。
const probeRuleGridSQL = `WITH cells AS NOT MATERIALIZED (
	SELECT ` + probeRuleStateColumns + `,
		CASE WHEN a.deleted_at IS NOT NULL THEN 'deleted'
		     WHEN NOT a.enabled THEN 'disabled'
		     WHEN a.failed_at IS NOT NULL THEN 'failed'
		     ELSE 'active' END AS account_status,
		(a.deleted_at IS NOT NULL OR NOT a.enabled OR NOT r.enabled
		 OR s.identity_revision <> a.identity_revision OR s.rule_revision <> r.revision) AS historical` + probeRuleStateFrom + `
	JOIN public.accounts a ON a.id = s.account_id
	WHERE $1::bigint IS NULL OR (r.owner_uid = $1 AND a.supplier_user_id = $1)
), qualified AS (
	SELECT account_id, MAX(probed_at) FILTER (
		WHERE $2::text NOT IN ('current','issues') OR NOT historical
	) AS latest
	FROM cells
	GROUP BY account_id
	HAVING bool_or(CASE $2
		WHEN 'current' THEN account_status = 'failed' OR NOT historical
		WHEN 'issues' THEN account_status = 'failed' OR (NOT historical AND probed_at IS NOT NULL
			AND (assertion_status = 'false' OR availability_status = 'false' OR error_class <> ''))
		WHEN 'disabled' THEN account_status = 'disabled'
		WHEN 'history' THEN historical
		WHEN 'all' THEN true
	END)
), totals AS (
	SELECT count(*) AS total FROM qualified
), page AS (
	SELECT account_id, latest FROM qualified
	ORDER BY latest DESC NULLS LAST, account_id DESC LIMIT $3
	OFFSET (SELECT LEAST($4, GREATEST(total - 1, 0)) FROM totals)
)
SELECT c.*, t.total FROM page p JOIN cells c ON c.account_id = p.account_id
CROSS JOIN totals t
ORDER BY p.latest DESC NULLS LAST, p.account_id DESC, c.rule_id`

// ListProbeRuleGrid 先分页账号、后展开该页全部状态格。越界时末账号仅携带同一快照的总数，不入页。
func (r *ProbeRuleStateRepo) ListProbeRuleGrid(ctx context.Context, grid string, limit, offset int) ([]ProbeRuleGridCell, int64, error) {
	var owner any
	if scope := domain.AccountScopeFrom(ctx); scope.Set {
		owner = scope.OwnerUID
	}
	rows, err := r.queryRows(ctx, probeRuleGridSQL, []any{owner, grid, limit, offset})
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()
	var total int64
	var out []ProbeRuleGridCell
	for rows.Next() {
		var cell ProbeRuleGridCell
		if err := scanProbeRuleState(rows, &cell.ProbeRuleState, &cell.AccountStatus, &cell.Historical, &total); err != nil {
			return nil, 0, err
		}
		if int64(offset) >= total {
			return nil, total, nil
		}
		out = append(out, cell)
	}
	if err := rows.Err(); err != nil {
		return nil, 0, err
	}
	return out, total, nil
}

func scanProbeRuleState(rows *probeRuleRows, s *domain.ProbeRuleState, extra ...any) error {
	// probed_at 可空（遗留行没有真观测时刻）⇒ 必须按 sql.NullTime 收，
	// 否则一行遗留数据会让整个列表 scan 失败（0008 之前写下的状态格全是 NULL）。
	var probedAt sql.NullTime
	// r.labels 随行带回并在**这里**解析（解析失败 ⇒ Labels 置空 + LabelsCorrupt
	// 置位）。⚠ 它**不是** SQL 谓词那四道门的对称物：SQL 是**逐条 spec** 的形状门
	// （①② 只兜 `spec`/`when` 非 object，③ 是 kind 前置项，④ 是阈值类型），而
	// `ParseLabels` 是**整块** fail-closed（任一键未知/任一 value 非法/超 8 条 ⇒
	// 整份声明都读不出来）。两条面的分叉点因此只可能在「顶层 object、但含未知
	// 事实键/非法 value/超 8 条」这类脏值上：states 面给 `labels={}` +
	// `LabelsCorrupt`，conditions 面仍按门内的 spec 产出 label。这是有意的取舍
	// （SQL 表达不了封闭词表，硬塞就是第二套判据）：A7 的等价性只对**可解析**的
	// 声明成立，别指望 Go 侧跟着 SQL 逐条降级。
	var rawLabels []byte
	fields := []any{&s.RuleID, &s.AccountID, &s.IdentityRevision, &s.RuleRevision,
		&s.ConsecutiveFailures, &s.ConsecutiveAnswerFailures,
		&s.NextDueAt, &s.ObservedAt, &s.RuleName, &s.AccountName,
		&s.AvailabilityStatus, &s.AssertionStatus, &s.LatencyMS, &s.StatusCode,
		&s.ErrorClass, &s.PreviewTruncated, &probedAt, &rawLabels, &s.Kind}
	if err := rows.Scan(append(fields, extra...)...); err != nil {
		return err
	}
	labels, lerr := domain.ParseLabels(rawLabels)
	if lerr != nil {
		s.LabelsCorrupt = true
	} else {
		s.Labels = labels
	}
	if probedAt.Valid {
		at := probedAt.Time
		s.ProbedAt = &at
	}
	return nil
}

// probeLabelFilterPredicate 是「这一行状态格命中某个 (label key, value)」的**唯一 SQL
// 表达**（spec probe-labels-picker §4.3(a)）。`%d` 是两个参数序号（key、value）。
//
// 逐条解释四处评审修出来的硬要求（每一处删掉都会让判据静默变成 fail-open，A6 的
// 三条杀变异正是逐个删它们）：
//
//  1. **别名是 `AS l(key, spec)`**（不是 `(key, value)`）：`jsonb_each` 的列名是
//     `key`/`value`，写作 `AS l(key, spec)` 之后一律用 `l.spec`。照抄 `l.value` 会得到
//     `ERROR: column l.value does not exist`（真库实测，评审 C1）。
//  2. **`jsonb_typeof(l.spec) = 'object'` 是硬门**：spec 为 `null`/数字/数组时三个
//     `?` 全都 false ⇒ 三个 `NOT (...)` 全都 true ⇒ 那条 label **命中所有行**
//     （fail-open，评审 I1 真库实测）。
//  3. **`r.kind = 'answer'` 前置项**：`consecutive_answer_failures` 在非 answer 规则上
//     **保持前值**（`domain.Observe` 的初值取 prev），所以「计数器恒 0」是假的——一条
//     answer 规则改成 reachability 之后旧计数会继续存在直到下一次探测（评审 C3）。
//  4. **阈值先过 `jsonb_typeof(...) = 'number'` 再 `::numeric`**：`'abc'::int` 抛
//     22P02 ⇒ 整页 500（MUST-1 实测），而且永远到不了 `labels_corrupt`。`AND` 的求值
//     顺序不被保证，所以类型门必须写在同一分支里。用 `::numeric` 而不是 `::int`：
//     阈值允许 ≥1 无上界，`::int` 会在大值上溢出（与 0013 的 down 回填同款约束）。
//
// `when` 为空对象由 `domain.ParseLabels` 在写面拒绝；这里的 `jsonb_typeof(...)='object'`
// 只防库内脏值。
const probeLabelFilterPredicate = `EXISTS (
  SELECT 1 FROM jsonb_each(r.labels) AS l(key, spec)
   WHERE jsonb_typeof(l.spec) = 'object'
     AND l.key = $%d AND l.spec->>'value' = $%d
     AND (jsonb_typeof(l.spec->'when') = 'object')
     AND (NOT (l.spec->'when' ? 'min_consecutive_failures')
          OR (jsonb_typeof(l.spec->'when'->'min_consecutive_failures') = 'number'
              AND s.consecutive_failures >= (l.spec->'when'->>'min_consecutive_failures')::numeric))
     AND (NOT (l.spec->'when' ? 'min_consecutive_answer_failures')
          OR (r.kind = 'answer'
              AND jsonb_typeof(l.spec->'when'->'min_consecutive_answer_failures') = 'number'
              AND s.consecutive_answer_failures >= (l.spec->'when'->>'min_consecutive_answer_failures')::numeric))
     AND (NOT (l.spec->'when' ? 'min_latency_ms')
          OR (jsonb_typeof(l.spec->'when'->'min_latency_ms') = 'number'
              AND s.latency_ms >= (l.spec->'when'->>'min_latency_ms')::numeric))
)`

// probeRuleStateWhere 构造 ListProbeRuleStates 的 WHERE 片段与参数。
//
// owner 谓词只在供应商面出现（scope.Set）；管理面不拼 —— 与 DueAndMissing 的
// 「两套完整 SQL」同一立场：拼与不拼是结构差异，不是参数取值差异。
func probeRuleStateWhere(q ProbeRuleStateQuery, scope domain.AccountScope) (string, []any) {
	clauses := make([]string, 0, 5)
	var args []any
	add := func(format string, value any) {
		args = append(args, value)
		clauses = append(clauses, fmt.Sprintf(format, len(args)))
	}
	if scope.Set {
		add("r.owner_uid = $%d", scope.OwnerUID)
	}
	if q.RuleID > 0 {
		add("s.rule_id = $%d", q.RuleID)
	}
	if q.AccountID > 0 {
		add("s.account_id = $%d", q.AccountID)
	}
	if q.LabelFilter != nil {
		// 谓词本体是常量（静态文本、不含用户输入），只有 (key, value) 走参数。
		// 两个占位符的序号由 `add` 分配 ⇒ 参数顺序与 `$N` 恒一致（少了这一步就是
		// 「$3 指向 owner 而不是 key」这类静默错值）。
		keyArg := len(args) + 1
		valueArg := len(args) + 2
		args = append(args, q.LabelFilter.Key, q.LabelFilter.Value)
		clauses = append(clauses, fmt.Sprintf(probeLabelFilterPredicate, keyArg, valueArg))
	}
	if len(clauses) == 0 {
		return "", args
	}
	where := " WHERE " + clauses[0]
	for _, c := range clauses[1:] {
		where += " AND " + c
	}
	return where, args
}

// AcquireRuleTickLock 抢占该规则的会话级 advisory lock（pg_try_advisory_lock）。
//
// **专用连接持有到 release**——池连接复用即丢锁，形态逐字对齐
// billing_cursor.go 的 AcquireBillingLock。ok=false ⇒ 另一实例正在跑这条规则，
// 本实例本 tick 跳过（**不是错误**）。
//
// release 必须恰好调用一次；解锁失败静默（连接归还后会话级锁随连接生命周期消失，
// 无泄漏）。
//
// pool 未注入 ⇒ 显式错误：跨实例互斥不可静默缺失。这条比「静默退化成
// 每实例各跑一遍」重要——后者会让两个实例同时写同一行状态，两个
// consecutive_failures 计数互相覆盖，降智标记时有时无。
func (r *ProbeRuleStateRepo) AcquireRuleTickLock(ctx context.Context, ruleID int64) (release func(), ok bool, err error) {
	if r.pool == nil {
		return nil, false, fmt.Errorf("probe rule state repo: pgx pool not configured; cannot acquire rule tick lock")
	}
	conn, err := r.pool.Acquire(ctx)
	if err != nil {
		return nil, false, err
	}
	key := ProbeRuleTickLockKey(ruleID)
	var acquired bool
	if err := conn.QueryRow(ctx, `SELECT pg_try_advisory_lock($1)`, key).Scan(&acquired); err != nil {
		conn.Release()
		return nil, false, err
	}
	if !acquired {
		conn.Release()
		return nil, false, nil
	}
	return func() {
		// 解锁用 Background：ctx 可能已取消，而归还一条仍持锁的连接会把锁带进
		// 下一个使用者（会话级锁跟连接走）。
		_, _ = conn.Exec(context.Background(), `SELECT pg_advisory_unlock($1)`, key)
		conn.Release()
	}, true, nil
}

// queryRows 双载体查询（pool 优先，nil 回落 ent driver）。
func (r *ProbeRuleStateRepo) queryRows(ctx context.Context, query string, args []any) (*probeRuleRows, error) {
	if r.pool != nil {
		rows, err := r.pool.Query(ctx, query, args...)
		if err != nil {
			return nil, err
		}
		return &probeRuleRows{rowScanner: rows, closeFunc: func() { rows.Close() }}, nil
	}
	if r.driver == nil {
		return nil, errors.New("probe rule state repo: neither pgx pool nor ent driver is configured")
	}
	rows := &entsql.Rows{}
	if err := r.driver.Query(ctx, query, args, rows); err != nil {
		return nil, err
	}
	return &probeRuleRows{rowScanner: rows, closeFunc: func() { _ = rows.Close() }}, nil
}

// execAffected 双载体执行（pool 优先，nil 回落 ent driver），返回影响行数。
func (r *ProbeRuleStateRepo) execAffected(ctx context.Context, query string, args []any) (int64, error) {
	if r.pool != nil {
		tag, err := r.pool.Exec(ctx, query, args...)
		if err != nil {
			return 0, err
		}
		return tag.RowsAffected(), nil
	}
	if r.driver == nil {
		return 0, errors.New("probe rule state repo: neither pgx pool nor ent driver is configured")
	}
	exe := &entSettleTx{drv: r.driver}
	return exe.ExecAffected(ctx, query, args)
}
