// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package domain

import (
	"regexp"
	"time"
)

// probe_rule.go 是「探测规则 + 账号×规则状态格」的共享类型与**唯一**判定实现
// （spec-probe-rules §2）。
//
// 为什么判定（judge）在 domain 而不是 service：它是纯函数（输入 ProbeResult +
// 规则，输出结论），没有任何 IO；而 repository 的 SaveState 需要先知道「这一行
// 该写成什么」才能构造 UPSERT。放在 domain 让两侧都只依赖一份实现。剧本/调度
// 仍然在 service（见 probe_rule_worker.go）。
//
// **本包的 import 面刻意只有 regexp + time**：domain 不做 IO、不认识仓储、不
// import service/repository/probe。

// 探测规则的判定词表。outcome **只有两值**——没有 no_output、没有 probe_error、
// 没有 inconclusive（spec §2.2 逐个论证过它们为什么是死格）。
const (
	// ProbeOutcomePass：probe 成功且（无 expect_regex 或正则命中）。
	ProbeOutcomePass = "pass"
	// ProbeOutcomeFail：没拿到预期答案（**含 probe 未成功**、含 preview 被截断）。
	// 具体原因由 reason 承载，不是第三个枚举值。
	ProbeOutcomeFail = "fail"

	// ProbeReasonPreviewTruncated 是 PreviewTruncated=true 时的固定 reason。
	// 它不是第三个 outcome：截断仍然落 fail（事实完整），但**不**增加
	// consecutive_answer_failures——截断是我们主动丢数据，不是账号答错。
	ProbeReasonPreviewTruncated = "preview truncated"

	// degradedThreshold 是「连续答错几次算降智」的阈值。**代码常量，不开配置**：
	// 它是观测口径而非业务参数（spec §2.3）。
	degradedThreshold = 3

	// ProbeRuleReasonMaxLen 是 reason 落库前的截断上限（与迁移里的
	// reason varchar(64) 同值）。reason 取自 domain.ProbeError* 白名单（最长
	// 的一条是 ProbeErrorCodexTokenExpired），截断只是防御，不改变白名单语义。
	ProbeRuleReasonMaxLen = 64
	// ProbeRuleNameMaxLen / ProbeRuleModelMaxLen / ProbeRuleRegexMaxLen 是规则字段
	// 的长度上限（与迁移的 varchar 宽度同值；expect_regex 在 SQL 里是 text，
	// 上限只在 service 校验）。
	ProbeRuleNameMaxLen  = 64
	ProbeRuleModelMaxLen = 128
	ProbeRuleRegexMaxLen = 1024
	// ProbeRulePromptMaxLen 是 prompt 的 UTF-8 字节上限。迁移里是 text（无宽度），
	// 这里给一个显式上限是因为 prompt 会被每条规则每天重发很多次，且它是管理员
	// 手输的——一个 1 MiB 的粘贴会成为每次探测的请求体。
	ProbeRulePromptMaxLen = 8192
	// ProbeRuleMinIntervalS 与迁移的 CHECK (interval_s >= 60) 同值。它不只是数据
	// 卫生：jitterSeconds 用 intervalS/5 计算抖动跨度，更小的值会让抖动退化为 0。
	ProbeRuleMinIntervalS = 60

	// ProbeScopeAll / ProbeScopeGroup 是**有效作用域**（scope_effective）的词表。
	//
	// 它回答的是「这条规则实际会探哪些账号」，而不是「group_id 列里存了什么」：
	// 分组被软删（或行已缺失）时 probe_rules.group_id 仍然指着那个 id，但巡检
	// 会探该 owner 名下**全部**账号（service.resolveProbeRuleGroupID 的唯一判据）。
	// 两者在软删之后分叉，而界面原先只按 `group_id == null` 渲染 ⇒ 列表说
	// 「分组 #N」，实际探全部账号（C1：静默扩大探测范围 + 成本放大，且永久）。
	//
	// **判据只有一处**：service 用与 worker 完全相同的 resolveProbeRuleGroupID
	// 算出这个值，前端只渲染。任何在前端重算「分组是否存活」的写法都会造出第二份
	// 真相——那正是本字段要消灭的东西。
	ProbeScopeAll   = "all"
	ProbeScopeGroup = "group"
)

// ProbeRule 是一条探测规则：一个 prompt × 一个 model × 一组账号。
//
// owner_uid **不是**请求体字段：创建时由调用方的 domain.AccountScope 决定
// （管理面恒 0，供应商面恒本人）。把它暴露给请求体就等于开一个越权写面。
type ProbeRule struct {
	ID int64
	// OwnerUID 0 = 平台规则；>0 = 该供应商。由作用域在创建时决定，**请求体不携带**。
	OwnerUID int64
	Name     string
	// GroupID nil = 该 owner 名下**全部**账号；非 nil = 仅该分组内账号。
	// 分组被删时外键 ON DELETE SET NULL ⇒ 退化为「全部账号」。
	GroupID *int64
	Model   string
	// Prompt 发给上游的输入。**绝不进日志、绝不进 err_logs**（spec §7）。
	Prompt string
	// ExpectRegex 空串 = 只要求 probe 成功；非空 = RE2 匹配 OutputPreview。
	ExpectRegex string
	// IntervalS 两次探测的最小间隔（秒），下限 ProbeRuleMinIntervalS（DB CHECK 同值）。
	IntervalS int
	Enabled   bool
	// Revision 任何写操作 +1。状态格按它 fencing：不带当前 revision 的旧结论
	// 一律视为「无记录」（重新从第一轮计数）。
	Revision  int64
	CreatedAt time.Time
	UpdatedAt time.Time

	// ScopeEffective 是**派生**的有效作用域（ProbeScopeAll / ProbeScopeGroup），
	// 由 service 用 resolveProbeRuleGroupID 算出后随规则一起返回给界面。
	//
	// **不落库、不是列**：它是「现在这一刻分组还存活吗」的函数，存下来就立刻会
	// 与事实分叉（分组随时可被软删）。零值（空串）表示「不得渲染作用域」——
	// 读取路径必须显式填它（service.ListProbeRules / GetProbeRule /
	// Create / Update 四处都填），否则前端拿不到判据，只能退回去自己猜。
	//
	// 为什么放在 domain 而不是 handler：worker 与人工测试用的也是这条规则，
	// 判据在 service 层是「同一份代码」，界面才有资格说「我看到的与巡检一致」。
	ScopeEffective string
}

// ProbeOutcomeValid 报告 v 是否是 outcome 词表里的值（pass / fail）。
//
// 为什么需要它：契约里 ProbeRuleState.outcome 与 GET /probe-rule-states 的
// outcome query 参数都是 enum [pass, fail]，但 oapi-codegen 只把 enum 生成成
// string 的别名，**不校验值域**。写入面由 DB CHECK 兜住（TestProbeRuleOutcomeCHECK），
// 读面的 query 参数却没有任何一道闸——非法值会一路走到 SQL 的 `s.outcome = $n`，
// 命中 0 行后返回 200 + 空列表，调用方无法区分「没有这种结论」与「你拼错了词」。
//
// 词表与 ProbeOutcomePass/ProbeOutcomeFail 同源，不新增第三份字面量。
func ProbeOutcomeValid(v string) bool {
	return v == ProbeOutcomePass || v == ProbeOutcomeFail
}

// ProbeRegexValid 报告 expectRegex 是否是可编译的 RE2。空串合法（= 不做匹配）。
//
// 单独导出而不是在 judge 里就地编译：创建/更新规则时就要拒绝写坏的正则，
// 否则坏正则会在每次探测时编译失败并静默落 fail。
func ProbeRegexValid(expectRegex string) bool {
	if expectRegex == "" {
		return true
	}
	_, err := regexp.Compile(expectRegex)
	return err == nil
}

// ProbeRuleState 是「账号 × 规则」的一个状态格：**只存最新结论**，不存历史。
//
// 它不影响路由、不影响调度、不摘账号——只是观测面上的一个格子（spec §4）。
type ProbeRuleState struct {
	RuleID    int64
	AccountID int64
	// IdentityRevision 是账号级 fencing：账号 K 变了 ⇒ 旧结论作废。
	IdentityRevision int64
	// RuleRevision 是规则级 fencing：rule.revision 变了 ⇒ 旧结论作废。
	RuleRevision int64
	// Outcome 只有 ProbeOutcomePass / ProbeOutcomeFail（DB 有 CHECK 兜底）。
	Outcome string
	// Reason 空串 = probe 成功但正则不匹配（**唯一驱动降智的情形**）；
	// 否则是 domain.ProbeError* 固定文案或 ProbeReasonPreviewTruncated。
	Reason string
	// ConsecutiveFailures 对**所有** fail +1（信息完整，运维能看出「连续失败 N 次」）。
	ConsecutiveFailures int
	// ConsecutiveAnswerFailures 只对 reason=="" 的 fail +1（模型答了但答错）。
	ConsecutiveAnswerFailures int
	// NextDueAt 是持久化的调度状态。**必须落库**：跳过（抢不到预算/单飞）时也要
	// 推进它，否则形成饥饿环（spec §3.7 缺陷 3）。
	NextDueAt  time.Time
	ObservedAt time.Time

	// RuleName / AccountName 是**展示用**的冗余投影，不参与任何判定。
	//
	// 为什么放在这里而不是让前端二次查询：状态格是「一眼看出哪个账号降智」的
	// 界面，行标只有 #accountID 时管理员还得记 id 再跳去账号页——那层摩擦正是
	// 这张表要消掉的东西。名字来自 JOIN，不落库、不参与 fencing。
	RuleName    string
	AccountName string
}

// IsDegraded 是**派生**标记，不单独存列（避免与 outcome/计数不一致的第二真值源）。
//
// 用 ConsecutiveAnswerFailures 而非 ConsecutiveFailures：只有「模型答了但答错」
// 才能推高降智标记。「没拿到答案」（凭据过期/限流/超时）不推高——那种情况下
// 模型质量未知，标降智是在报告一个没测过的结论（spec §2.2c）。
func (s ProbeRuleState) IsDegraded() bool {
	return s.Outcome == ProbeOutcomeFail && s.ConsecutiveAnswerFailures >= degradedThreshold
}

// ProbeDegradedThreshold 暴露阈值给 API/前端（degraded 是派生字段，前端不该
// 复制这个数字）。
func ProbeDegradedThreshold() int { return degradedThreshold }

// ProbeRuleStateKey 是状态格的唯一键（与迁移的 PRIMARY KEY 同序）。
type ProbeRuleStateKey struct {
	RuleID    int64
	AccountID int64
}

// ProbeVerdict 是 judge 的产物：一个状态格**除了时间戳以外**的全部列。
//
// 单独成型而不是直接返回 ProbeRuleState，是因为 judge 不知道 next_due_at /
// observed_at（那是调度面的事实，由 worker 算）——返回半个结构体会让调用方
// 以为可以整行写，那就把调度与判定混成一处。
type ProbeVerdict struct {
	Outcome                   string
	Reason                    string
	ConsecutiveFailures       int
	ConsecutiveAnswerFailures int
}

// Judge 是一次探测结论的**唯一**判定实现（spec §2.1 的伪代码逐条落地）。
//
// prev 是本轮之前那格的状态（首轮/被 fencing 掉时传零值）：
//   - pass ⇒ 两个计数归零
//   - fail + reason=="" ⇒ 两个计数都 +1（模型答了但答错）
//   - fail + reason!="" ⇒ 只有 ConsecutiveFailures +1（模型质量未知）
//
// 两条 fail 路径互斥且完备：Success=false 时 res.Error 恒非空（domain.ProbeError*
// 白名单），所以那种情形必然落在 reason!="" 分支；Success=true 但正则不匹配时
// reason 恒为空。不需要额外的二义性判断。
func Judge(rule ProbeRule, res ProbeResult, prev ProbeRuleState) ProbeVerdict {
	verdict := ProbeVerdict{
		Outcome:                   ProbeOutcomePass,
		ConsecutiveFailures:       prev.ConsecutiveFailures,
		ConsecutiveAnswerFailures: prev.ConsecutiveAnswerFailures,
	}

	reason := ""
	switch {
	case !res.Success:
		// probe 未成功（凭据/限流/超时/无可用输出）。res.Error 是白名单文案。
		reason = res.Error
	case res.PreviewTruncated:
		// 截断不单独成态：它只是「这次没看到全貌」。落 fail（事实完整），
		// 但不算答错（是我们主动丢数据）。
		reason = ProbeReasonPreviewTruncated
	case rule.ExpectRegex == "":
		// 无正则 ⇒ 只要 probe 成功就是 pass。
		return ProbeVerdict{Outcome: ProbeOutcomePass}
	default:
		// 有正则：编译失败按「答错」处理（reason 留空）。这是**规则配置问题**
		// 而不是账号问题，但既然 service 在建/改规则时已经拒绝坏正则
		// （ProbeRegexValid），走到这里说明存量数据坏了——按最保守的 fail 处理，
		// 不静默判 pass。
		re, err := regexp.Compile(rule.ExpectRegex)
		if err != nil || !re.MatchString(res.OutputPreview) {
			verdict.Outcome = ProbeOutcomeFail
			verdict.ConsecutiveFailures++
			verdict.ConsecutiveAnswerFailures++
			return verdict
		}
		return ProbeVerdict{Outcome: ProbeOutcomePass}
	}

	verdict.Outcome = ProbeOutcomeFail
	verdict.Reason = truncateProbeReason(reason)
	verdict.ConsecutiveFailures++
	// reason != "" ⇒ 模型质量未知，**不**推高 answer-failures。
	return verdict
}

// truncateProbeReason 把 reason 截到 ProbeRuleReasonMaxLen（按字节，且不切断
// UTF-8 序列）。白名单文案远短于此，这里只是防「未来有人往 reason 里塞自由文本」。
func truncateProbeReason(reason string) string {
	if len(reason) <= ProbeRuleReasonMaxLen {
		return reason
	}
	// 白名单文案是纯 ASCII；非 ASCII 时回退到 rune 边界。
	cut := ProbeRuleReasonMaxLen
	for cut > 0 && (reason[cut]&0xC0) == 0x80 {
		cut--
	}
	return reason[:cut]
}
