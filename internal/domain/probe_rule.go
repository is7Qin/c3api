// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package domain

import (
	"encoding/json"
	"fmt"
	"regexp"
	"sort"
	"time"
)

// probe_rule.go 是「探测规则 + 账号×规则状态格 + 观测判定 + 目标选择器 + 账号级
// 条件词表」的共享类型与**唯一**实现（spec probe-conditions §4.3 / §5.2）。
//
// 为什么判定（observe）在 domain 而不是 service：它是纯函数（输入 ProbeResult +
// 规则 + 上次状态，输出观测事实），没有任何 IO；而 repository 的 SaveState 需要先
// 知道「这一行该写成什么」才能构造 UPSERT。放在 domain 让两侧都只依赖一份实现。
// 剧本/调度仍然在 service（见 probe_rule_worker.go）。
//
// **本包的 import 面刻意只有 stdlib**（encoding/json + regexp + sort + time）：
// domain 不做 IO、不认识仓储、不 import service/repository/probe。

// 探测规则的判定词表。outcome **只有两值**——没有 no_output、没有 probe_error、
// 没有 inconclusive（spec §2.2 逐个论证过它们为什么是死格）。
const (
	// ProbeOutcomePass：断言成立（kind 决定断言形态，见 Observe）。
	ProbeOutcomePass = "pass"
	// ProbeOutcomeFail：断言没有成立（含 probe 未成功、含 preview 被截断）。
	// 具体原因由 reason 承载，不是第三个枚举值。
	ProbeOutcomeFail = "fail"

	// ProbeReasonPreviewTruncated 是「output_preview 被 64 KiB 上限截断」的固定
	// reason。截断不是账号事实（是我们主动丢数据），所以它单独成文案而不是落进
	// error_class。
	ProbeReasonPreviewTruncated = "preview truncated"
	// ProbeReasonLatencyBudgetExceeded 是 kind=latency 且超预算时的固定 reason。
	// 它只有 23 字节，落在 reason varchar(64) 内；词表与 ProbeError* 同一纪律：
	// 只允许固定文案，绝不拼入实测时延（那会把一个数字变成每行不同的自由文本）。
	ProbeReasonLatencyBudgetExceeded = "latency budget exceeded"

	// degradedThreshold 是「连续答错几次算降智」的阈值。**代码常量，不开配置**：
	// 它是观测口径而非业务参数（spec §2.3）。0007 的 degraded 索引里写死了同一个
	// 数字 3，二者相等由 TestProbeDegradedIndexMatchesDomainThreshold 锚定。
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
)

// 探测规则的 kind 词表（= 迁移 0008 的 probe_rules_kind_chk）。
//
// kind 决定「断言什么」：
//   - answer：expect_regex 匹配 output_preview（空正则 = 只要求 probe 成功）；
//   - reachability：断言 = availability（上游能不能当这个账号的端点用）；
//   - latency：断言 = 成功且 latency_ms <= latency_budget_ms。
//
// 为什么把 reachability 单列：一条「这个账号还能不能用」的健康检查不该被模型
// 答错牵连——它的断言本就只是可用性。
const (
	ProbeKindAnswer       = "answer"
	ProbeKindReachability = "reachability"
	ProbeKindLatency      = "latency"
)

// 账号级条件的 type 词表（**唯一来源**；迁移 0008 的 account_conditions_type_chk
// 是 DB 兜底，扩类型 = 加迁移 + 改这里，漂移会在写入时响亮失败）。
//
// 两行都从 probe_rule_state 的**事实列**聚合而来（§4.3）：
//   - probe.availability ← availability_status（上游是否可当此账号的可用端点）；
//   - probe.assertion    ← assertion_status（该规则的断言是否成立）。
//
// 「降智」不是第三个 type，而是 probe.assertion 上的派生 label（只读、不落库）。
const (
	ProbeConditionTypeAvailability = "probe.availability"
	ProbeConditionTypeAssertion    = "probe.assertion"
)

// 条件状态词表（三态）。`unknown` 是**一等公民**：探测没成功（超时/限流/无可用
// 输出）或 preview 被截断时，我们对这个账号既不能说 true 也不能说 false——把它
// 压成 false 会制造一批「看起来坏了」的账号，压成 true 则是谎报健康。
const (
	ProbeConditionStatusTrue    = "true"
	ProbeConditionStatusFalse   = "false"
	ProbeConditionStatusUnknown = "unknown"
)

// 目标选择器的维度名与规模上限。
//
// 维度名是**契约字段名**（openapi 的 ProbeTargets 三键 + 仓储摘要的 dim 标签），
// 不是内部缩写：给它一份常量是为了让「SQL 里拼的维度名」与「Go 里的维度名」不会
// 各写一遍。
const (
	ProbeTargetDimGroups    = "groups"
	ProbeTargetDimTemplates = "templates"
	ProbeTargetDimAccounts  = "accounts"

	// ProbeTargetsMaxPerDim 是单维上限（与迁移 0008 的 shape CHECK 同值：200）。
	ProbeTargetsMaxPerDim = 200
	// ProbeTargetsMaxTotal 是三维合计上限。它比 3×200 更紧是**有意的**：写面一次
	// 最多把 500 个 id 塞进一次 ANY($n::bigint[])，再大就只是把一个配置面错误变成
	// 一条长 SQL。
	ProbeTargetsMaxTotal = 500
)

// ProbeTargets 是规则的**目标选择器**：三维度、维度内 OR、维度间 AND，
// 任一维度为空 = 不设限，三维皆空 = 该 owner 作用域内全部账号。
//
// 为什么是三个 id 数组而不是「分组 id + 模板 id + 账号 id」三个单值：一条规则常常
// 想覆盖「这一组账号 + 那几个散号」，单值选择器会逼出 O(n) 条规则（每条都是独立的
// prompt/model/interval，改一次要改 n 处）。
//
// 引用**不做存活校验**（spec §5.1 的 fail-closed 裁决）：软删/不存在/他人的 id 一律
// 落库成功，由读面的 `unmatched` 报告。写面若拒绝坏引用，写面与读面就会是两套引用
// 判据——而「软删的分组」正是判据最容易分叉的那一格（行还在、列表里看不见）。
type ProbeTargets struct {
	// Groups / Templates / Accounts 是目标 id（>0；写面校验、读面 fail-closed）。
	// 空 slice 与 nil 等价（都表示「本维度不设限」），规范形**省略键**而不是写 null。
	Groups    []int64
	Templates []int64
	Accounts  []int64
}

// IsZero 报告三维是否都为空（空选择器 = 该 owner 作用域内全部账号）。
func (t ProbeTargets) IsZero() bool {
	return len(t.Groups) == 0 && len(t.Templates) == 0 && len(t.Accounts) == 0
}

// ParseTargets 解析 probe_rules.targets 的 jsonb 值。
//
// 容错范围（判据在**这里**，不在 SQL）：缺失的键、`null` 值、空数组都等价于
// 「本维度不设限」。表外的东西一律报错——**未知键**（`{"group":[5]}`：键名拼错，
// 静默忽略就等于把「本维度不设限」送给一个写错的维度，三维皆空 ⇒「探全部账号」，
// 正是 spec §5.1/U2 要消灭的 fail-open）、元素不是整数（`{"groups":["abc"]}` 能过
// shape CHECK，所以这条路径真的可达）、键值不是数组（`{"groups":1}`）。
//
// 报错必须**向上传播**而不是静默当成空选择器：空选择器的语义是「全部账号」，
// 把脏值折成空选择器等于把一条「不知道探谁」的规则放大成「探所有人」（spec §5.1
// 的失败面）。调用方（repository）把它装进 ProbeRuleRow.TargetsErr 逐条携带。
func ParseTargets(raw []byte) (ProbeTargets, error) {
	var t ProbeTargets
	if len(raw) == 0 {
		return t, nil
	}
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(raw, &obj); err != nil {
		return t, fmt.Errorf("probe targets: %w", err)
	}
	for key := range obj {
		switch key {
		case ProbeTargetDimGroups, ProbeTargetDimTemplates, ProbeTargetDimAccounts:
		default:
			// 未知键是**脏值**，不是「多出来的无害字段」：它能过 shape CHECK（CHECK 只
			// 约束三维自身的形状），因此只能在解析处 fail-closed。
			return ProbeTargets{}, fmt.Errorf("probe targets: unknown dimension %q", key)
		}
	}
	for dim, dst := range map[string]*[]int64{
		ProbeTargetDimGroups:    &t.Groups,
		ProbeTargetDimTemplates: &t.Templates,
		ProbeTargetDimAccounts:  &t.Accounts,
	} {
		rawDim, ok := obj[dim]
		if !ok || string(rawDim) == "null" {
			continue
		}
		var ids []int64
		if err := json.Unmarshal(rawDim, &ids); err != nil {
			return ProbeTargets{}, fmt.Errorf("probe targets: dimension %q: %w", dim, err)
		}
		*dst = ids
	}
	return t, nil
}

// CanonicalTargets 返回选择器的**规范形**：每维去重 + 升序，空维度收敛成 nil
// （⇒ 序列化时省略键）。
//
// 为什么必须规范化：规范化是「同一条规则」的判据。没有它，`{"groups":[3,1,1]}` 与
// `{"groups":[1,3]}` 是两条看起来不同的规则（界面 diff、缓存键、幂等比较都会分叉），
// 而它们在语义上完全同一。它也是读面的形状：列表页拿到的 targets 恒是升序去重过的。
//
// 不 shrink 非法值（<=0）：那是**写面校验**的职责（service 返回 ErrInvalidInput），
// 在这里静默删掉一个 0 会让「用户提交了 0 却被无声拒绝」成为可能。
func CanonicalTargets(t ProbeTargets) ProbeTargets {
	return ProbeTargets{
		Groups:    canonicalIDs(t.Groups),
		Templates: canonicalIDs(t.Templates),
		Accounts:  canonicalIDs(t.Accounts),
	}
}

// canonicalIDs 去重 + 升序；空输入返回 nil（不是空 slice——序列化时要省略键）。
func canonicalIDs(ids []int64) []int64 {
	if len(ids) == 0 {
		return nil
	}
	out := make([]int64, len(ids))
	copy(out, ids)
	sort.Slice(out, func(i, j int) bool { return out[i] < out[j] })
	n := 1
	for i := 1; i < len(out); i++ {
		if out[i] != out[n-1] {
			out[n] = out[i]
			n++
		}
	}
	return out[:n]
}

// MarshalTargets 把选择器序列化成落库用的 jsonb 字节。
//
// 规范形要求（spec §5.1）：空维度**省略键**，绝不写 `null`——`{"groups":null}` 会被
// 0008 的 shape CHECK 判 false（`jsonb_typeof` 得到 'null' 而不是 NULL），于是本来
// 该是 400 的输入变成 500。写面因此只能经本函数产生 targets 字节，不许手拼 JSON。
func MarshalTargets(t ProbeTargets) ([]byte, error) {
	c := CanonicalTargets(t)
	obj := make(map[string][]int64, 3)
	if len(c.Groups) > 0 {
		obj[ProbeTargetDimGroups] = c.Groups
	}
	if len(c.Templates) > 0 {
		obj[ProbeTargetDimTemplates] = c.Templates
	}
	if len(c.Accounts) > 0 {
		obj[ProbeTargetDimAccounts] = c.Accounts
	}
	body, err := json.Marshal(obj)
	if err != nil {
		return nil, fmt.Errorf("probe targets: %w", err)
	}
	return body, nil
}

// ProbeRule 是一条探测规则：一个 prompt × 一个 model × 一个**目标选择器**。
//
// owner_uid **不是**请求体字段：创建时由调用方的 domain.AccountScope 决定
// （管理面恒 0，供应商面恒本人）。把它暴露给请求体就等于开一个越权写面。
type ProbeRule struct {
	ID int64
	// OwnerUID 0 = 平台规则；>0 = 该供应商。由作用域在创建时决定，**请求体不携带**。
	OwnerUID int64
	Name     string
	// Targets 是三维选择器（空 = 该 owner 名下全部账号）。既有的
	// probe_rules.group_id 由 0008 回填进 Targets.Groups，代码不再读写那一列。
	Targets ProbeTargets
	Model   string
	// Prompt 发给上游的输入。**绝不进日志、绝不进 err_logs**（spec §7）。
	Prompt string
	// ExpectRegex 空串 = 只要求 probe 成功；非空 = RE2 匹配 OutputPreview。
	// kind != answer 时必须为空（迁移不约束，service 校验）。
	ExpectRegex string
	// Format 是探测请求的文本格式（四值；openai-images/openai-search 不进规则面）。
	Format RequestFormat
	// Kind 是断言形态（ProbeKind*），决定 Observe 怎么判 assertion_status。
	Kind string
	// LatencyBudgetMS 只在 kind=latency 时为正（DB CHECK 双向等价）。
	LatencyBudgetMS int
	// IntervalS 两次探测的最小间隔（秒），下限 ProbeRuleMinIntervalS（DB CHECK 同值）。
	IntervalS int
	Enabled   bool
	// Revision 任何写操作 +1。状态格按它 fencing：不带当前 revision 的旧结论
	// 一律视为「无记录」（重新从第一轮计数）。
	Revision  int64
	CreatedAt time.Time
	UpdatedAt time.Time

	// TargetsCorrupt 报告「库内 targets 解析失败」（非契约字段，由 repository 解析
	// 后置位；handler 映射到契约的 targets_corrupt）。
	//
	// 它存在的理由：脏值与空选择器在数据面上是同一个 `{}`，而语义相反——空选择器
	// 是「探全部账号」，脏值是「不知道探谁」。没有这个位，展示面就只能二选一地撒谎。
	// 它与 repository.ProbeRuleRow.TargetsErr **同点置位**（TargetsCorrupt ≡
	// TargetsErr != nil）：一个给展示/行为面判 400，一个给 worker 逐条跳过。
	TargetsCorrupt bool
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

// ProbeConditionStatusValid 报告 s 是否是条件状态词表里的值（true/false/unknown）。
// 与 ProbeOutcomeValid 同一立场：读面的 query 参数没有 DB CHECK 兜底。
func ProbeConditionStatusValid(s string) bool {
	return s == ProbeConditionStatusTrue || s == ProbeConditionStatusFalse ||
		s == ProbeConditionStatusUnknown
}

// ProbeRegexValid 报告 expectRegex 是否是可编译的 RE2。空串合法（= 不做匹配）。
//
// 单独导出而不是在 observe 里就地编译：创建/更新规则时就要拒绝写坏的正则，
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
	//
	// 它是**兼容镜像**：由 assertion_status 派生（`assertion_status='true'` ⇒ pass），
	// 保留是为了既有读面/筛选语义不变（spec §4.3）。写点只有 SaveState 一处。
	Outcome string
	// Reason 空串 = 断言不成立但没有原因（kind=answer 的「答错」，唯一驱动降智的
	// 情形）；否则是 domain.ProbeError* 固定文案 / ProbeReasonPreviewTruncated /
	// ProbeReasonLatencyBudgetExceeded。同样是兼容镜像。
	Reason string
	// ConsecutiveFailures 对**所有** fail +1（信息完整，运维能看出「连续失败 N 次」）。
	ConsecutiveFailures int
	// ConsecutiveAnswerFailures 只对 kind=answer 且断言为 false 的 fail +1
	// （模型答了但答错）。断言为 unknown（超时/限流/截断）时保持前值。
	ConsecutiveAnswerFailures int
	// NextDueAt 是持久化的调度状态。**必须落库**：跳过（抢不到预算/单飞）时也要
	// 推进它，否则形成饥饿环（spec §3.7 缺陷 3）。
	NextDueAt  time.Time
	ObservedAt time.Time

	// —— 以下七列是 0008 加的观测事实（spec §4.3）。——

	// AvailabilityStatus 上游是否可当此账号的可用端点（三态）。判定口径是
	// ProbeErrorAvailability 的穷举表：「确定性、重试也不会变的账号/端点事实」
	// 才落 false，其余（超时/限流/取消/过大/预览类）落 unknown。
	AvailabilityStatus string
	// AssertionStatus 该规则的断言是否成立（三态）。kind 决定断言形态。
	AssertionStatus string
	// LatencyMS 本次探测的实测时延（status_code=0 的本地失败也记实测值）。
	LatencyMS int64
	// StatusCode 上游 HTTP 状态码（0 = 没拿到响应）。
	StatusCode int
	// ErrorClass 固定错误文案（domain.ProbeError*），成功路径恒空。
	ErrorClass string
	// PreviewTruncated output_preview 是否被 64 KiB 上限截断。
	PreviewTruncated bool
	// ProbedAt 是**真观测**时刻：只有 SaveState 写，跳过路径保持原值（nil = 从未
	// 真探过）。它与 ObservedAt 是两个位：后者会被 AdvanceDueBulk 在跳过时推进。
	ProbedAt *time.Time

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

// AccountCondition 是账号级条件投影的一行（`account_conditions`）。
//
// 只存最新值、不落观测历史（spec §2 非目标）。两列时间戳**都非单调**：
//   - ObservedAt = 支撑该 status 的观测集合里 MAX(probed_at)。规则被删/改/停用后
//     观测集合收缩，它会**回退**——回退是正确值，不是陈旧；
//   - LastTransitionAt = 最近一次 status 改变时那一批的 ObservedAt（批级近似）。
type AccountCondition struct {
	AccountID int64
	// Type 是 ProbeConditionType*（availability / assertion）。
	Type string
	// Status 是三态词表（ProbeConditionStatus*）。
	Status string
	// Reason 固定词表（ProbeError* / ProbeReason*），空串 = 无原因。
	Reason           string
	ObservedAt       time.Time
	LastTransitionAt time.Time
	// ObservedGeneration 是聚合时账号的 identity_revision：读面据此识别
	// 「这条条件早于账号身份变更」（旧条件不会被误当成对现身份的判断）。
	ObservedGeneration int64
}

// Observation 是一次探测的观测产物：**事实列 + 兼容镜像列 + 两个计数**。
//
// 单独成型而不是直接返回 ProbeRuleState，是因为 Observe 不知道 next_due_at /
// observed_at / probed_at（那是调度面与写入面的事实）——返回整行会让调用方以为
// 可以整行写，那就把调度与判定混成一处。
type Observation struct {
	// AvailabilityStatus / AssertionStatus 是事实列（条件投影的唯一输入）。
	AvailabilityStatus string
	AssertionStatus    string
	// Outcome / Reason 是 §4.3 的兼容镜像（既有读面/筛选语义不变）。
	Outcome string
	Reason  string
	// 两个计数（probe_rule_state 的既有列）。
	ConsecutiveFailures       int
	ConsecutiveAnswerFailures int
	// 其余事实列直接从 ProbeResult 抄写（写入面不许再各自解释一遍）。
	LatencyMS        int64
	StatusCode       int
	ErrorClass       string
	PreviewTruncated bool
}

// ApplyTo 把观测产物投影到状态格的事实列与镜像列。
//
// 存在的理由：这九个字段的映射只有一份（SaveState 是**唯一写点**，但构造那一行的
// 九个字段是调用方的事）。让 service 手抄九个赋值等于给「镜像列与事实列不同源」
// 留一条缝——那正是 A11 的「镜像 == 公式复算 == 冻结 Judge 表」要钉住的东西。
func (o Observation) ApplyTo(state *ProbeRuleState) {
	state.AvailabilityStatus = o.AvailabilityStatus
	state.AssertionStatus = o.AssertionStatus
	state.Outcome = o.Outcome
	state.Reason = o.Reason
	state.ConsecutiveFailures = o.ConsecutiveFailures
	state.ConsecutiveAnswerFailures = o.ConsecutiveAnswerFailures
	state.LatencyMS = o.LatencyMS
	state.StatusCode = o.StatusCode
	state.ErrorClass = o.ErrorClass
	state.PreviewTruncated = o.PreviewTruncated
}

// IsDegraded 是观测旁注上的**派生**标记（与 ProbeRuleState.IsDegraded 同一条判据）。
//
// 为什么需要两个方法而不是让调用方写表达式：规则测试的旁注是 Observation（未落库），
// 巡检读面是 ProbeRuleState，两者表达的必须是同一件事。判据本体只有一处
// （ProbeRuleState.IsDegraded），这里**转发**而不是复制比较——handler 里再写一遍
// `Outcome==fail && ConsecutiveAnswerFailures>=阈值` 就是第二份判据，阈值一改就分叉。
func (o Observation) IsDegraded() bool {
	return ProbeRuleState{
		Outcome:                   o.Outcome,
		ConsecutiveAnswerFailures: o.ConsecutiveAnswerFailures,
	}.IsDegraded()
}

// Observe 是一次探测的**唯一**判定实现：从 (规则, 结果, 上次状态) 算出观测事实。
//
// 判定顺序（spec §5.2 逐条落地）：
//
//  1. availability：Success ⇒ true；否则按 ProbeErrorAvailability 的词表分 false
//     （确定性账号/端点事实）与 unknown（本次没测出来）。
//  2. assertion：kind=reachability ⇒ 等于 availability；其余 kind 在
//     !Success 或 PreviewTruncated 时是 unknown（我们没看到完整答案），否则按 kind
//     判断言：answer = 正则匹配（空正则恒真），latency = 成功且时延 <= 预算。
//  3. outcome = assertion=='true' ? pass : fail（兼容镜像，§4.3）。
//  4. reason = error_class ?: (preview_truncated ? 截断文案 : ”)（兼容镜像）。
//  5. 计数：pass ⇒ 两计数归零；fail ⇒ consecutive_failures+1，且**只有 kind=answer**
//     时按 assertion 推进 consecutive_answer_failures（false ⇒ +1，unknown ⇒ 保持）。
//
// 第 5 条的效果：degraded（`outcome='fail' && answer_failures>=阈值`）只由
// kind=answer 的规则驱动——与 label 名 `probe.quality` 的口径一致。
func Observe(rule ProbeRule, res ProbeResult, prev ProbeRuleState) Observation {
	obs := Observation{
		ConsecutiveFailures:       prev.ConsecutiveFailures,
		ConsecutiveAnswerFailures: prev.ConsecutiveAnswerFailures,
		LatencyMS:                 res.LatencyMS,
		StatusCode:                res.StatusCode,
		PreviewTruncated:          res.PreviewTruncated,
	}
	// error_class 只在失败时有值：ProbeResult.Error 是白名单文案，成功路径恒空
	// （这里再挡一次，防「成功却带着上一次的错误文案」这种调用方 bug 污染事实列）。
	if !res.Success {
		obs.ErrorClass = truncateProbeReason(res.Error)
	}

	obs.AvailabilityStatus = ProbeConditionStatusTrue
	if !res.Success {
		obs.AvailabilityStatus = ProbeErrorAvailability(res.Error)
	}

	switch {
	case rule.kindOrDefault() == ProbeKindReachability:
		// 可达性规则的断言**就是**可用性：一条「这个账号还能不能用」的健康检查
		// 不该被模型答错牵连。
		obs.AssertionStatus = obs.AvailabilityStatus
	case !res.Success:
		// 没拿到答案：断言不可判定（不是 false——把超时算成账号答错会制造假降智）。
		obs.AssertionStatus = ProbeConditionStatusUnknown
	case res.PreviewTruncated:
		// 截断是我们主动丢数据：答案可能正好在那 64 KiB 之外。
		obs.AssertionStatus = ProbeConditionStatusUnknown
	default:
		obs.AssertionStatus = rule.judgeAssertion(res)
	}

	if obs.AssertionStatus == ProbeConditionStatusTrue {
		obs.Outcome = ProbeOutcomePass
		obs.ConsecutiveFailures = 0
		obs.ConsecutiveAnswerFailures = 0
	} else {
		obs.Outcome = ProbeOutcomeFail
		obs.ConsecutiveFailures++
		if rule.kindOrDefault() == ProbeKindAnswer {
			switch obs.AssertionStatus {
			case ProbeConditionStatusFalse:
				obs.ConsecutiveAnswerFailures++
			case ProbeConditionStatusUnknown:
				// 保持前值：这次没测出答案，不能算它答错。
			}
		}
	}

	// reason 的三段式（§4.3）：错误文案优先，其次截断，最后空（= 答错）。
	switch {
	case obs.ErrorClass != "":
		obs.Reason = obs.ErrorClass
	case res.PreviewTruncated:
		obs.Reason = ProbeReasonPreviewTruncated
	default:
		obs.Reason = ""
	}
	return obs
}

// kindOrDefault 把空 kind 归一成 answer：零值规则（存量数据/测试夹具）按 answer
// 解释是既有语义，不给它一个「未知 kind ⇒ 永假」的静默失败面。
func (r ProbeRule) kindOrDefault() string {
	if r.Kind == "" {
		return ProbeKindAnswer
	}
	return r.Kind
}

// judgeAssertion 判「答案是否成立」（只在 probe 成功且未被截断时调用）。
//
// latency 的时延比较用 <=（预算是上限，正卡在预算上算通过）；预算 <=0 是坏配置
// （DB CHECK 保证 kind=latency 时 budget>0），按最保守的 false 处理。
//
// answer 的正则编译失败按「答错」处理（reason 留空）：这是**规则配置问题**而不是
// 账号问题，但既然 service 在建/改规则时已经拒绝坏正则（ProbeRegexValid），走到
// 这里说明存量数据坏了——按最保守的 false 处理，不静默判 pass。
func (r ProbeRule) judgeAssertion(res ProbeResult) string {
	switch r.kindOrDefault() {
	case ProbeKindLatency:
		if r.LatencyBudgetMS <= 0 || res.LatencyMS > int64(r.LatencyBudgetMS) {
			return ProbeConditionStatusFalse
		}
		return ProbeConditionStatusTrue
	default:
		if r.ExpectRegex == "" {
			return ProbeConditionStatusTrue
		}
		re, err := regexp.Compile(r.ExpectRegex)
		if err != nil || !re.MatchString(res.OutputPreview) {
			return ProbeConditionStatusFalse
		}
		return ProbeConditionStatusTrue
	}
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
