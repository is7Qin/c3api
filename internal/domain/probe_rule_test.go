// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package domain

import (
	"encoding/json"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/stretchr/testify/require"
)

// probe_rule_test.go 是观测判定、条件词表与目标选择器的锚点（spec §5.2 / §5.1）。
//
// 每一条都对应一个「做错就静默失效」的具体错误，不是覆盖率装饰：
//   - reason 被填成错误码 ⇒ TestObserveRegexMismatch 红
//   - 截断被算 pass 或算答错 ⇒ TestObserveTruncated / TestTruncatedNeverDegrades 红
//   - label 阈值写成 2 或 4 ⇒ TestLabelsDegradedAfterThresholdFails 第二步红
//   - label 判据用 ConsecutiveFailures ⇒ TestLabelsDegradedRequiresAnswerFailure 红
//   - 两种计数不独立推进 ⇒ TestLabelsDegradedMixedSequences 红
//   - pass 不清零 ⇒ TestPassResetsFailures 红
//   - `min_consecutive_answer_failures` 漏了 kind 前置项 ⇒
//     TestProbeLabelsKindGate 红（这是 probe-labels-picker 的回归防线，spec §4.2）
//   - availability 的 26 条错误分类漏一条 ⇒ TestObserveCoversProbeErrorVocabulary 红
//   - 空维度被序列化成 null ⇒ TestCanonicalTargets 红（那会让 shape CHECK 判 false，
//     把本该 400 的输入变成 500）
//
// 历史：本文件原先是 domain.Judge 的锚点。probe-conditions 把 Judge 换成了 Observe
// （当时事实列与 outcome/reason 兼容镜像一起产出），那一轮的冻结表逐格对照 BASE，用来
// 证明「换实现不换语义」。probe-facts-only 之后镜像列被 `0011_probe_legacy_contract`
// 删除 ⇒ 冻结表**改了期望形状**（不再有 outcome/reason 的期望，降智断言按阈值参数化），
// 所以它现在锚的是「事实列与计数等价」，**不再**声称「期望值一字未改」。

// ruleForObserve 构造一条参与判定的规则（只有 ExpectRegex / Kind / 预算影响结果）。
func ruleForObserve(expectRegex string) ProbeRule {
	return ProbeRule{
		ID: 1, Name: "n", Model: "m", Prompt: "p",
		ExpectRegex: expectRegex, IntervalS: 60, Enabled: true, Revision: 1,
		Format: FormatOpenAIChat, Kind: ProbeKindAnswer,
	}
}

// applyObservation 把观测产物合并回状态行（模拟 repository.SaveState 的写入面）。
func applyObservation(prev ProbeRuleState, o Observation, now time.Time) ProbeRuleState {
	state := prev
	o.ApplyTo(&state)
	state.NextDueAt = now
	state.ObservedAt = now
	state.ProbedAt = &now
	return state
}

// qualityLabels 是**种子 label** 的声明（`probe.quality=degraded`，判据 = 连续答错 ≥ N）。
//
// 测试里显式构造而不是从代码取默认值：服务端**不种子**（spec §4.4「不做服务端种子默认」），
// 种子只存在于 0012 的迁移回填与前端表单初值，Go 侧没有 `ProbeDefaultDegradedThreshold`
// 这种常量可回落——那正是本规格要消灭的全局口径。
func qualityLabels(threshold int64) ProbeLabels {
	return ProbeLabels{
		"probe.quality": {
			Value: "degraded",
			When:  ProbeLabelWhen{ProbeLabelFactMinConsecutiveAnswerFailures: threshold},
		},
	}
}

// matchQualityDegraded 是 `Match` 的布尔投影（种子 label 是否成立）。
func matchQualityDegraded(labels ProbeLabels, state ProbeRuleState) bool {
	return labels.Match(state)["probe.quality"] == "degraded"
}

// TestObservePass：Success=true + preview "21" + 正则 ^\s*21\s*$ ⇒ assertion=true、计数 0。
//
// probe-facts-only 之后 Observation 里**没有** outcome/reason：结论由事实 + 阈值派生
// （`IsDegraded(threshold)`），这里只断言事实列与计数。
func TestObservePass(t *testing.T) {
	res := ProbeResult{Success: true, OutputPreview: " 21\n"}
	o := Observe(ruleForObserve(`^\s*21\s*$`), res, ProbeRuleState{})
	require.Empty(t, o.ErrorClass, "成功路径不得携带 error_class")
	require.Zero(t, o.ConsecutiveFailures)
	require.Zero(t, o.ConsecutiveAnswerFailures)
	require.Equal(t, ProbeConditionStatusTrue, o.AvailabilityStatus)
	require.Equal(t, ProbeConditionStatusTrue, o.AssertionStatus)
	require.False(t, matchQualityDegraded(qualityLabels(3), ProbeRuleState{Kind: ProbeKindAnswer,
		ConsecutiveAnswerFailures: o.ConsecutiveAnswerFailures}), "assertion=true ⇒ 不降智")
}

// TestObserveRegexMismatch：preview "22" 对正则 ^21$ ⇒ assertion=false、error_class
// **必须为空**、两个计数都 +1。error_class 若被填成错误码，require.Empty 红。
func TestObserveRegexMismatch(t *testing.T) {
	res := ProbeResult{Success: true, OutputPreview: "22"}
	o := Observe(ruleForObserve(`^21$`), res, ProbeRuleState{})
	require.Empty(t, o.ErrorClass, "正则不匹配时 error_class 必须为空（答错不产生错误文案）")
	require.Equal(t, 1, o.ConsecutiveFailures)
	require.Equal(t, 1, o.ConsecutiveAnswerFailures)
	require.Equal(t, ProbeConditionStatusTrue, o.AvailabilityStatus, "上游是好的，只是答错了")
	require.Equal(t, ProbeConditionStatusFalse, o.AssertionStatus)
}

// TestObserveEmptyRegex：expect_regex="" + Success=true ⇒ assertion=true（不匹配也能成立）。
func TestObserveEmptyRegex(t *testing.T) {
	o := Observe(ruleForObserve(""), ProbeResult{Success: true, OutputPreview: "anything"}, ProbeRuleState{})
	require.Equal(t, ProbeConditionStatusTrue, o.AssertionStatus)
	require.Zero(t, o.ConsecutiveFailures)
	require.Zero(t, o.ConsecutiveAnswerFailures)
}

// TestObserveErrorClassTruncatedToLimit：超长错误文案截到上限且不切断 UTF-8。
//
// `truncateProbeReason` 保留至今是因为 `error_class` 仍是落库列（probe_rule_state
// 与 account_conditions.reason 的值域上限 varchar(64) 与它同值）。
func TestObserveErrorClassTruncatedToLimit(t *testing.T) {
	long := ""
	for len(long) < ProbeRuleReasonMaxLen+10 {
		long += "答"
	}
	o := Observe(ruleForObserve(""), ProbeResult{Success: false, Error: long}, ProbeRuleState{})
	require.LessOrEqual(t, len(o.ErrorClass), ProbeRuleReasonMaxLen)
	require.True(t, utf8.ValidString(o.ErrorClass), "截断不得切坏 UTF-8 序列: %q", o.ErrorClass)
}

// TestObserveCoversProbeErrorVocabulary 是 **A8/A15** 的锚点：28 条固定错误分类逐条
// 落表，且 false / unknown 两个集合与 spec §5.2 精确相等（不是「大致」）。
//
// 为什么要逐条：availability_status 会被聚合进账号条件，「哪条错误算账号坏了」
// 是本规格最容易悄悄漂移的一处判断——漏一条会退化成 unknown（安全），错一条会
// 把「这次超时」写成「这个账号不能用了」（危险）。表外值必须 unknown。
func TestObserveCoversProbeErrorVocabulary(t *testing.T) {
	// false = 确定性、重试也不会变的账号/端点事实。
	falseClasses := []string{
		ProbeErrorUpstreamAuth,
		ProbeErrorUpstreamNotFound,
		ProbeErrorUpstreamRejected,
		ProbeErrorUpstream,
		ProbeErrorUpstreamRedirect,
		ProbeErrorBlockedRedirect,
		ProbeErrorCodexTokenExpired,
		ProbeErrorSIWCTokenExpired,
	}
	// unknown = 这次没测出来。
	unknownClasses := []string{
		ProbeErrorRequestFailed,
		ProbeErrorTimedOut,
		ProbeErrorCanceled,
		ProbeErrorBusy,
		ProbeErrorUpstreamRateLimit,
		ProbeErrorUpstreamNotIncluded,
		ProbeErrorNoUsableOutput,
		ProbeErrorStreamFailed,
		ProbeErrorBodyTooLarge,
		ProbeErrorImageBodyTooLarge,
		ProbeErrorImageFetchFailed,
		ProbeErrorImageInvalid,
		ProbeErrorImageTooLarge,
		ProbeErrorInputEmpty,
		ProbeErrorInputTooLarge,
		ProbeErrorImageModeInvalid,
		ProbeErrorImageModeUnexpected,
		ProbeErrorImageURLRequired,
		ProbeErrorImageURLInvalid,
		ProbeErrorImageURLTooLarge,
	}
	require.Len(t, falseClasses, 8, "spec §5.2 的 false 集合恰 8 条（SIWC 过期是确定性凭据事实）")
	require.Len(t, unknownClasses, 20, "spec §5.2 的 unknown 集合恰 20 条")

	for _, class := range falseClasses {
		require.Equal(t, ProbeConditionStatusFalse, ProbeErrorAvailability(class), "%q 必须落 false", class)
		o := Observe(ruleForObserve(""), ProbeResult{Success: false, Error: class}, ProbeRuleState{})
		require.Equal(t, ProbeConditionStatusFalse, o.AvailabilityStatus)
		require.Equal(t, class, o.ErrorClass, "error_class 原样落库（白名单文案），不过滤不归类")
	}
	for _, class := range unknownClasses {
		require.Equal(t, ProbeConditionStatusUnknown, ProbeErrorAvailability(class), "%q 必须落 unknown", class)
		o := Observe(ruleForObserve(""), ProbeResult{Success: false, Error: class}, ProbeRuleState{})
		require.Equal(t, ProbeConditionStatusUnknown, o.AvailabilityStatus)
		require.Equal(t, ProbeConditionStatusUnknown, o.AssertionStatus, "没测出来 ⇒ 断言不可判定")
	}

	// 两个集合不得重叠，且并集必须与**真实常量集**精确相等。
	seen := make(map[string]bool, 28)
	for _, class := range append(append([]string{}, falseClasses...), unknownClasses...) {
		require.False(t, seen[class], "%q 在两张表里重复出现", class)
		seen[class] = true
	}

	// 封闭性相对 probe.go 的常量集成立（不是相对另一个手写列表）：新增一条
	// ProbeError* 而没裁决它的 availability 语义时，本断言当场红——否则它会静默
	// 落 unknown，「哪条错误算账号坏了」就又漂了一格。
	_, allClasses := probeErrorVocabulary(t)
	require.Len(t, allClasses, 28, "spec §5.2 词表恰 28 条（新增常量须同时裁决语义并同步本条）")
	allSet := make(map[string]bool, len(allClasses))
	for _, class := range allClasses {
		allSet[class] = true
	}
	require.Len(t, allSet, len(allClasses), "probe.go 的 ProbeError* 常量值不得重复")
	require.Equal(t, allSet, seen,
		"false ∪ unknown 必须与 probe.go 的 ProbeError* 常量集精确相等（漏登记会静默落 unknown）")

	// 表外值（含空串）：默认 unknown。这是唯一安全的默认值——
	// 新增常量漏登记只会退化成「暂不可判定」，不会静默宣称账号坏了。
	for _, outside := range []string{
		"", "some future class", "probe request failed ", strings.ToUpper(ProbeErrorUpstreamAuth),
	} {
		require.Equal(t, ProbeConditionStatusUnknown, ProbeErrorAvailability(outside),
			"表外值 %q 必须落 unknown（fail-safe 默认）", outside)
	}
}

// probeErrorVocabulary 用 go/ast 扫**包内全部非测试 `*.go`** 的 `ProbeError*`
// **字符串**常量集。
//
// 为什么枚举源码而不是再手写一张表：本用例要钉的是「词表里的**每一条**都有
// availability 归属」。两张表都手写时，新增一条 ProbeError* 没有任何断言会红——
// 它静默落进 unknown（安全但不可见），而「哪条错误算账号坏了」正是本规格最容易
// 悄悄漂移的判断。枚举必须来自被钉的那些文件本身。
//
// 为什么是包级而不是单个 probe.go：词表已经不只住在一个文件里（probe_decl.go
// 是新判定表）。只扫 probe.go 会让新文件里写的常量绕过 26 条裁决——那正是这个
// 门自己的漏洞。
//
// 只收字符串字面量：`ProbeErrorMaxLen`（int）也叫 ProbeError*，但它是长度上限、
// 不是错误分类；混进来会让「并集 == 全集」恒假。
func probeErrorVocabulary(t *testing.T) (names, values []string) {
	t.Helper()
	entries, err := os.ReadDir(".")
	require.NoError(t, err)
	fset := token.NewFileSet()
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".go") ||
			strings.HasSuffix(entry.Name(), "_test.go") {
			continue
		}
		f, perr := parser.ParseFile(fset, filepath.Join(".", entry.Name()), nil, 0)
		require.NoError(t, perr, "%s 必须可解析", entry.Name())
		ast.Inspect(f, func(n ast.Node) bool {
			spec, ok := n.(*ast.ValueSpec)
			if !ok {
				return true
			}
			for i, name := range spec.Names {
				if !strings.HasPrefix(name.Name, "ProbeError") || i >= len(spec.Values) {
					continue
				}
				lit, ok := spec.Values[i].(*ast.BasicLit)
				if !ok || lit.Kind != token.STRING {
					continue
				}
				value, uerr := strconv.Unquote(lit.Value)
				require.NoError(t, uerr, "%s 必须是可解析的字符串字面量", name.Name)
				names = append(names, name.Name)
				values = append(values, value)
			}
			return true
		})
	}
	return names, values
}

// TestProbeLabelsMatch 钉住 label 判据的**词表面**：三条事实各自的比较、AND 关系、
// 空声明、以及未知事实键的 fail-closed。
//
// 判别力（每条都对应一个真实错误形态）：
//   - `min_consecutive_answer_failures` 漏 kind 前置项 ⇒ 非 answer 分支红（见
//     TestProbeLabelsKindGate 的陈旧计数反例）；
//   - 比较写成 `>`（差一次）⇒ 边界子用例红；
//   - `when` 空对象被当成「恒真」⇒ 空判据子用例红；
//   - 未知事实键被静默忽略 ⇒ 最后一条红。
func TestProbeLabelsMatch(t *testing.T) {
	t.Run("三条事实各自成立/不成立", func(t *testing.T) {
		labels := ProbeLabels{
			"probe.quality": {Value: "degraded", When: ProbeLabelWhen{
				ProbeLabelFactMinConsecutiveAnswerFailures: 3}},
			"probe.failing": {Value: "flaky", When: ProbeLabelWhen{
				ProbeLabelFactMinConsecutiveFailures: 2}},
			"probe.slow": {Value: "slow", When: ProbeLabelWhen{
				ProbeLabelFactMinLatencyMS: 1500}},
		}
		answer := ProbeRuleState{Kind: ProbeKindAnswer, ConsecutiveFailures: 2,
			ConsecutiveAnswerFailures: 3, LatencyMS: 1500}
		got := labels.Match(answer)
		require.Equal(t, map[string]string{
			"probe.quality": "degraded", "probe.failing": "flaky", "probe.slow": "slow",
		}, got, "三条事实都成立（边界值 >= 必须命中）")

		// 差一格：answer-failures 2 < 3、时延 1499 < 1500、failures 1 < 2 ⇒ 全不命中。
		below := ProbeRuleState{Kind: ProbeKindAnswer, ConsecutiveFailures: 1,
			ConsecutiveAnswerFailures: 2, LatencyMS: 1499}
		require.Empty(t, labels.Match(below), "低于阈值一律不命中（比较必须是 >=，且边界取等）")
	})

	t.Run("when 是 AND：任一事实不成立即不命中", func(t *testing.T) {
		labels := ProbeLabels{"probe.both": {Value: "both", When: ProbeLabelWhen{
			ProbeLabelFactMinConsecutiveFailures:       5,
			ProbeLabelFactMinConsecutiveAnswerFailures: 2,
		}}}
		require.Empty(t, labels.Match(ProbeRuleState{Kind: ProbeKindAnswer,
			ConsecutiveFailures: 5, ConsecutiveAnswerFailures: 1}), "answer-failures 差一格 ⇒ 不命中")
		require.Equal(t, map[string]string{"probe.both": "both"},
			labels.Match(ProbeRuleState{Kind: ProbeKindAnswer,
				ConsecutiveFailures: 5, ConsecutiveAnswerFailures: 2}))
	})

	t.Run("空声明与空判据", func(t *testing.T) {
		require.Empty(t, ProbeLabels(nil).Match(ProbeRuleState{Kind: ProbeKindAnswer}),
			"未声明任何 label ⇒ 空对象（合法状态，不是错误）")
		require.Empty(t, ProbeLabels{}.Match(ProbeRuleState{Kind: ProbeKindAnswer}))
		// 手拼的空 when（解析器会拒绝）在判据上必须 fail-closed，不能恒真。
		require.Empty(t, ProbeLabels{"probe.anything": {Value: "x", When: ProbeLabelWhen{}}}.
			Match(ProbeRuleState{Kind: ProbeKindAnswer, ConsecutiveFailures: 99}),
			"空判据若被当成恒真，条件表的每一行都会带上它")
		// 未知事实键同理（解析器会拒绝；Match 也必须 fail-closed）。
		require.Empty(t, ProbeLabels{"probe.anything": {Value: "x", When: ProbeLabelWhen{
			"min_something_else": 1}}}.Match(ProbeRuleState{Kind: ProbeKindAnswer}),
			"未知事实键不得被静默忽略")
	})
}

// TestProbeLabelsKindGate 是 **`min_consecutive_answer_failures` 的 kind 前置项**锚点
// （spec §4.2 / 评审 C3 的真库证伪）。
//
// 证伪的事实：`Observe` 在非 answer 规则上**保持前值**（初值取 prev.ConsecutiveAnswerFailures），
// 所以一条 answer 规则改成 reachability 之后，状态行里的旧计数会继续存在直到下一次探测
// 重写它；而 states 列表面**不判新鲜度**（§4.3(b)/U5）。⇒「非 answer 规则的计数器恒 0」
// 是假的，删掉 kind 前置项会让陈旧计数命中一条它根本不该命中的 label。
//
// 判别力：把 matchState 里的 `probeKindIsAnswer(state.Kind)` 判据删掉，第一条子用例立刻红。
func TestProbeLabelsKindGate(t *testing.T) {
	labels := qualityLabels(3)

	stale := ProbeRuleState{Kind: ProbeKindReachability,
		ConsecutiveAnswerFailures: 3, ConsecutiveFailures: 3}
	require.False(t, matchQualityDegraded(labels, stale),
		"reachability 规则上的陈旧 answer 计数（kind 已改成 reachability）不得命中 answer 类 label")
	require.True(t, matchQualityDegraded(labels, ProbeRuleState{Kind: ProbeKindAnswer,
		ConsecutiveAnswerFailures: 3}), "同计数在 answer 规则上必须命中")

	// 非 answer 侧的其它事实不受 kind 影响（min_consecutive_failures / min_latency_ms
	// 对任何 kind 都自增/记录，因此**没有** kind 前置项）。
	failing := ProbeLabels{"probe.failing": {Value: "flaky", When: ProbeLabelWhen{
		ProbeLabelFactMinConsecutiveFailures: 2}}}
	require.Equal(t, map[string]string{"probe.failing": "flaky"},
		failing.Match(ProbeRuleState{Kind: ProbeKindReachability, ConsecutiveFailures: 2}),
		"min_consecutive_failures 对任何 kind 都成立（它没有 kind 前置项）")
	slow := ProbeLabels{"probe.slow": {Value: "slow", When: ProbeLabelWhen{
		ProbeLabelFactMinLatencyMS: 1500}}}
	require.Equal(t, map[string]string{"probe.slow": "slow"},
		slow.Match(ProbeRuleState{Kind: ProbeKindLatency, LatencyMS: 1500}),
		"min_latency_ms 对任何 kind 都成立（所有 kind 都记时延）")
}

// TestObserveAssertion 是 **A9** 的锚点：assertion_status 的三 kind 分支 + 截断。
func TestObserveAssertion(t *testing.T) {
	now := time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)
	_ = now

	t.Run("answer: 正则命中 true / 不命中 false / 空正则恒 true", func(t *testing.T) {
		ok := Observe(ruleForObserve(`^21$`), ProbeResult{Success: true, OutputPreview: "21"}, ProbeRuleState{})
		require.Equal(t, ProbeConditionStatusTrue, ok.AssertionStatus)
		bad := Observe(ruleForObserve(`^21$`), ProbeResult{Success: true, OutputPreview: "22"}, ProbeRuleState{})
		require.Equal(t, ProbeConditionStatusFalse, bad.AssertionStatus)
		any := Observe(ruleForObserve(""), ProbeResult{Success: true, OutputPreview: "随便"}, ProbeRuleState{})
		require.Equal(t, ProbeConditionStatusTrue, any.AssertionStatus)
	})

	t.Run("answer: 坏正则按答错处理（false，不是 pass 也不是 unknown）", func(t *testing.T) {
		o := Observe(ruleForObserve(`^(21$`), ProbeResult{Success: true, OutputPreview: "21"}, ProbeRuleState{})
		require.Equal(t, ProbeConditionStatusFalse, o.AssertionStatus)
		require.Empty(t, o.ErrorClass, "配置问题不留错误文案（它只装 ProbeError* 白名单）")
	})

	t.Run("reachability: 断言等于 availability（成功 true / 凭据坏了 false）", func(t *testing.T) {
		rule := ruleForObserve("")
		rule.Kind = ProbeKindReachability
		ok := Observe(rule, ProbeResult{Success: true, OutputPreview: "hi"}, ProbeRuleState{})
		require.Equal(t, ProbeConditionStatusTrue, ok.AssertionStatus)

		bad := Observe(rule, ProbeResult{Success: false, Error: ProbeErrorUpstreamAuth}, ProbeRuleState{})
		require.Equal(t, ProbeConditionStatusFalse, bad.AssertionStatus)

		// 超时对 reachability 是 unknown（这次没测出来），不是 false。
		timeout := Observe(rule, ProbeResult{Success: false, Error: ProbeErrorTimedOut}, ProbeRuleState{})
		require.Equal(t, ProbeConditionStatusUnknown, timeout.AssertionStatus)
	})

	t.Run("reachability: 截断不影响断言（可达性不看答案完整度）", func(t *testing.T) {
		rule := ruleForObserve("")
		rule.Kind = ProbeKindReachability
		o := Observe(rule, ProbeResult{Success: true, OutputPreview: "x", PreviewTruncated: true}, ProbeRuleState{})
		require.Equal(t, ProbeConditionStatusTrue, o.AssertionStatus,
			"可达性规则只断言「能当端点用」（截断不看答案完整度）")
	})

	t.Run("latency: 卡在预算上算通过、超出算 false", func(t *testing.T) {
		rule := ruleForObserve("")
		rule.Kind = ProbeKindLatency
		rule.LatencyBudgetMS = 1500
		under := Observe(rule, ProbeResult{Success: true, LatencyMS: 1499}, ProbeRuleState{})
		require.Equal(t, ProbeConditionStatusTrue, under.AssertionStatus)
		exact := Observe(rule, ProbeResult{Success: true, LatencyMS: 1500}, ProbeRuleState{})
		require.Equal(t, ProbeConditionStatusTrue, exact.AssertionStatus, "预算 <= 比较：正卡在预算上算通过")
		over := Observe(rule, ProbeResult{Success: true, LatencyMS: 1501}, ProbeRuleState{})
		require.Equal(t, ProbeConditionStatusFalse, over.AssertionStatus)
		require.Empty(t, over.ErrorClass, "超预算不是错误文案（它不是 ProbeError* 白名单）")
		require.Equal(t, ProbeConditionStatusTrue, over.AvailabilityStatus, "超预算不是「上游坏了」")
	})

	t.Run("latency: 坏配置（预算 <=0）按 false，不静默 pass", func(t *testing.T) {
		rule := ruleForObserve("")
		rule.Kind = ProbeKindLatency
		o := Observe(rule, ProbeResult{Success: true, LatencyMS: 0}, ProbeRuleState{})
		require.Equal(t, ProbeConditionStatusFalse, o.AssertionStatus)
	})

	t.Run("截断：answer/latency 的断言是 unknown（答案可能在 64 KiB 之外）", func(t *testing.T) {
		for _, kind := range []string{ProbeKindAnswer, ProbeKindLatency} {
			rule := ruleForObserve(`^21$`)
			rule.Kind = kind
			rule.LatencyBudgetMS = 5000
			o := Observe(rule, ProbeResult{
				Success: true, OutputPreview: "21 truncated", PreviewTruncated: true, LatencyMS: 10,
			}, ProbeRuleState{})
			require.Equal(t, ProbeConditionStatusUnknown, o.AssertionStatus, "kind=%s", kind)
			require.Equal(t, ProbeConditionStatusTrue, o.AvailabilityStatus, "截断不影响可用性")
		}
	})
}

// TestLabelsDegradedAfterThresholdFails：连续答错 ⇒ 达到**该规则声明的** label 阈值
// 那一次起 `Match` 产出 `probe.quality=degraded`。
//
// 两条阈值同时跑（3 与 5）：阈值若被写成包级常量，第二条子用例必然红——
// 这正是「label 是数据、判据随规则声明走」的可验证后果（spec §4.2 结论 1）。
func TestLabelsDegradedAfterThresholdFails(t *testing.T) {
	for _, threshold := range []int64{3, 5} {
		t.Run(fmt.Sprintf("threshold=%d", threshold), func(t *testing.T) {
			rule := ruleForObserve(`^21$`)
			labels := qualityLabels(threshold)
			state := ProbeRuleState{RuleID: rule.ID, AccountID: 7, RuleRevision: rule.Revision,
				Kind: rule.Kind}
			// 模型每次都答 "42"（正则要求 21）⇒ 答错。
			res := ProbeResult{Success: true, OutputPreview: "42"}

			for i := int64(1); i <= threshold; i++ {
				state = applyObservation(state, Observe(rule, res, state), time.Now())
				require.Equal(t, int(i), state.ConsecutiveAnswerFailures, "第 %d 次答错后 answer-failures", i)
				if i < threshold {
					require.False(t, matchQualityDegraded(labels, state),
						"第 %d 次后还不到阈值 %d", i, threshold)
					continue
				}
				require.True(t, matchQualityDegraded(labels, state),
					"连续答错 %d 次必须标记降智（阈值 %d）", i, threshold)
			}
		})
	}
}

// TestLabelsDegradedRequiresAnswerFailure：连续 3 次 Success=false + 凭据过期 ⇒
// ConsecutiveFailures=3 但 ConsecutiveAnswerFailures=0、label 不命中。
//
// 这是本规格最重要的一条：token 过期不驱动降智。若 label 判据用
// ConsecutiveFailures（`min_consecutive_failures`），断言红。
func TestLabelsDegradedRequiresAnswerFailure(t *testing.T) {
	rule := ruleForObserve(`^21$`)
	labels := qualityLabels(3)
	state := ProbeRuleState{RuleID: rule.ID, AccountID: 7, RuleRevision: rule.Revision,
		Kind: rule.Kind}
	res := ProbeResult{Success: false, Error: ProbeErrorCodexTokenExpired}

	for i := 0; i < 3; i++ {
		state = applyObservation(state, Observe(rule, res, state), time.Now())
	}
	require.Equal(t, 3, state.ConsecutiveFailures, "所有 fail 都要推进 total failures")
	require.Zero(t, state.ConsecutiveAnswerFailures,
		"凭据过期是永久性、非账号质量的条件：模型质量未知，不得计入 answer-failures")
	require.False(t, matchQualityDegraded(labels, state), "凭据过期 3 次**不得**标记降智")
	require.Equal(t, ProbeErrorCodexTokenExpired, state.ErrorClass, "错误文案原样落库供运维判断该重新登录")
	require.Equal(t, ProbeConditionStatusFalse, state.AvailabilityStatus,
		"凭据过期是确定性账号事实 ⇒ availability=false")
}

// TestLabelsDegradedMixedSequences：答错×2 + 凭据过期×5 ⇒ ConsecutiveFailures=7、
// ConsecutiveAnswerFailures=2、label 不命中；再答错 1 次 ⇒ 命中。
//
// 两种计数必须**独立**推进：任何把两者绑在一起实现的写法都在这里红。
func TestLabelsDegradedMixedSequences(t *testing.T) {
	rule := ruleForObserve(`^21$`)
	labels := qualityLabels(3)
	state := ProbeRuleState{RuleID: rule.ID, AccountID: 7, RuleRevision: rule.Revision,
		Kind: rule.Kind}

	answerWrong := ProbeResult{Success: true, OutputPreview: "42"}
	noAnswer := ProbeResult{Success: false, Error: ProbeErrorCodexTokenExpired}

	for i := 0; i < 2; i++ {
		state = applyObservation(state, Observe(rule, answerWrong, state), time.Now())
	}
	for i := 0; i < 5; i++ {
		state = applyObservation(state, Observe(rule, noAnswer, state), time.Now())
	}
	require.Equal(t, 7, state.ConsecutiveFailures)
	require.Equal(t, 2, state.ConsecutiveAnswerFailures, "模型质量停在 2（凭据坏了，没测到）")
	require.False(t, matchQualityDegraded(labels, state), "答案是 2 次，还不到阈值")

	state = applyObservation(state, Observe(rule, answerWrong, state), time.Now())
	require.Equal(t, 8, state.ConsecutiveFailures)
	require.Equal(t, 3, state.ConsecutiveAnswerFailures)
	require.True(t, matchQualityDegraded(labels, state), "第 3 次答错必须标记降智")
}

// TestPassResetsFailures：3 次 fail 后 pass ⇒ 两个计数归零、label 不再命中。
//
// pass 不清零时红。
func TestPassResetsFailures(t *testing.T) {
	rule := ruleForObserve(`^21$`)
	labels := qualityLabels(3)
	state := ProbeRuleState{RuleID: rule.ID, AccountID: 7, RuleRevision: rule.Revision,
		Kind: rule.Kind}
	wrong := ProbeResult{Success: true, OutputPreview: "42"}
	for i := 0; i < 3; i++ {
		state = applyObservation(state, Observe(rule, wrong, state), time.Now())
	}
	require.True(t, matchQualityDegraded(labels, state))

	state = applyObservation(state,
		Observe(rule, ProbeResult{Success: true, OutputPreview: "21"}, state), time.Now())
	require.Zero(t, state.ConsecutiveFailures, "pass 必须清零 total failures")
	require.Zero(t, state.ConsecutiveAnswerFailures, "pass 必须清零 answer-failures")
	require.False(t, matchQualityDegraded(labels, state), "一次 pass 就把红色格子翻绿")
	require.Empty(t, state.ErrorClass, "pass 不携带错误文案")
}

// TestTruncatedNeverDegrades：连续 5 次截断也不得标记降智——这是我们主动丢数据。
func TestTruncatedNeverDegrades(t *testing.T) {
	rule := ruleForObserve(`^21$`)
	labels := qualityLabels(3)
	state := ProbeRuleState{RuleID: rule.ID, AccountID: 7, RuleRevision: rule.Revision,
		Kind: rule.Kind}
	res := ProbeResult{Success: true, OutputPreview: "x", PreviewTruncated: true}
	for i := 0; i < 5; i++ {
		state = applyObservation(state, Observe(rule, res, state), time.Now())
	}
	require.Equal(t, 5, state.ConsecutiveFailures)
	require.Zero(t, state.ConsecutiveAnswerFailures)
	require.False(t, matchQualityDegraded(labels, state))
}

// TestObserveCountersNonAnswerKinds：非 answer 的规则**不碰** answer-failures。
//
// latency 超预算与 reachability 失败都是「测出来了但不是我们要的结果」，它们不该
// 推高「降智」（那是模型质量的口径）。任何把三者合并的实现都在这里红。
func TestObserveCountersNonAnswerKinds(t *testing.T) {
	for _, kind := range []string{ProbeKindReachability, ProbeKindLatency} {
		rule := ruleForObserve("")
		rule.Kind = kind
		rule.LatencyBudgetMS = 100
		prev := ProbeRuleState{ConsecutiveFailures: 1, ConsecutiveAnswerFailures: 2}
		res := ProbeResult{Success: false, Error: ProbeErrorUpstreamAuth}
		o := Observe(rule, res, prev)
		require.NotEqual(t, ProbeConditionStatusTrue, o.AssertionStatus, "kind=%s", kind)
		require.Equal(t, 2, o.ConsecutiveFailures, "所有 fail 都推进 total failures")
		require.Equal(t, 2, o.ConsecutiveAnswerFailures,
			"kind=%s 不得推进 answer-failures（种子 label probe.quality=degraded 只由 kind=answer 驱动）", kind)
	}
}

// frozenJudgeRow 是从 BASE（7a151e1）的 domain.Judge 冻结下来的一行期望值。
//
// 冻结而不是重新推导：本单把 Judge 换成了 Observe（多出 availability/assertion
// 两个事实列），语义必须逐条不变。probe-facts-only 之后行形状改为
// **`(success, truncated, regex, kind) → (availability, assertion, counters)`**：
// 结论（outcome/reason）已经不是这一层的产物，降智由测试按阈值参数化地现算。
type frozenJudgeRow struct {
	name         string
	expectRegex  string
	result       ProbeResult
	kind         string
	budgetMS     int
	prevFailures int
	prevAnswers  int
	// 冻结的事实列与计数（BASE 的 Judge 表逐条等价）。
	wantAvailability string
	wantAssertion    string
	wantFailures     int
	wantAnswers      int
}

// frozenJudgeTable 覆盖 BASE Judge 的全部六条路径（spec 评审 r7 的 P1–P6）加三条
// 非 answer 口径（kind 是本表新增的一维：BASE 没有 kind，见评审 O-3）。
func frozenJudgeTable() []frozenJudgeRow {
	return []frozenJudgeRow{
		{
			name:             "P1 pass",
			expectRegex:      `^21$`,
			result:           ProbeResult{Success: true, OutputPreview: "21"},
			kind:             ProbeKindAnswer,
			wantAvailability: ProbeConditionStatusTrue,
			wantAssertion:    ProbeConditionStatusTrue,
		},
		{
			name:        "P2 正则不匹配（答错：error_class 空、两计数 +1）",
			expectRegex: `^21$`,
			result:      ProbeResult{Success: true, OutputPreview: "42"},
			kind:        ProbeKindAnswer,
			// 从 1/1 起，验证 +1 而不是归零
			prevFailures: 1, prevAnswers: 1,
			wantAvailability: ProbeConditionStatusTrue,
			wantAssertion:    ProbeConditionStatusFalse,
			wantFailures:     2, wantAnswers: 2,
		},
		{
			name:        "P3 无正则 success",
			expectRegex: "",
			result:      ProbeResult{Success: true, OutputPreview: "anything"},
			kind:        ProbeKindAnswer,
			// BASE 的 Judge 在这条路径上直接返回零值 verdict ⇒ pass 清零计数。
			prevFailures: 4, prevAnswers: 3,
			wantAvailability: ProbeConditionStatusTrue,
			wantAssertion:    ProbeConditionStatusTrue,
			wantFailures:     0, wantAnswers: 0,
		},
		{
			name:         "P4 probe 未成功（error_class=错误文案，仅 total+1）",
			expectRegex:  `^21$`,
			result:       ProbeResult{Success: false, Error: ProbeErrorUpstreamRateLimit},
			kind:         ProbeKindAnswer,
			prevFailures: 2, prevAnswers: 1,
			wantAvailability: ProbeConditionStatusUnknown,
			wantAssertion:    ProbeConditionStatusUnknown,
			wantFailures:     3, wantAnswers: 1,
		},
		{
			name:         "P5 截断（断言不可判定，仅 total+1）",
			expectRegex:  `^21$`,
			result:       ProbeResult{Success: true, OutputPreview: "21", PreviewTruncated: true},
			kind:         ProbeKindAnswer,
			prevFailures: 0, prevAnswers: 2,
			wantAvailability: ProbeConditionStatusTrue,
			wantAssertion:    ProbeConditionStatusUnknown,
			wantFailures:     1, wantAnswers: 2,
		},
		{
			name:         "P6 坏正则（按答错：error_class 空、两计数 +1）",
			expectRegex:  `^(21$`,
			result:       ProbeResult{Success: true, OutputPreview: "21"},
			kind:         ProbeKindAnswer,
			prevFailures: 1, prevAnswers: 0,
			wantAvailability: ProbeConditionStatusTrue,
			wantAssertion:    ProbeConditionStatusFalse,
			wantFailures:     2, wantAnswers: 1,
		},
		{
			name:             "P7 reachability 成功（断言 = availability）",
			expectRegex:      "",
			result:           ProbeResult{Success: true, OutputPreview: "hi"},
			kind:             ProbeKindReachability,
			wantAvailability: ProbeConditionStatusTrue,
			wantAssertion:    ProbeConditionStatusTrue,
		},
		{
			name:         "P8 reachability 凭据被拒（断言 = false，但**不**推进 answer-failures）",
			expectRegex:  "",
			result:       ProbeResult{Success: false, Error: ProbeErrorUpstreamAuth},
			kind:         ProbeKindReachability,
			prevFailures: 0, prevAnswers: 0,
			wantAvailability: ProbeConditionStatusFalse,
			wantAssertion:    ProbeConditionStatusFalse,
			wantFailures:     1, wantAnswers: 0,
		},
		{
			name:         "P9 latency 超预算（断言 false、answer-failures 不动）",
			expectRegex:  "",
			result:       ProbeResult{Success: true, LatencyMS: 2500},
			kind:         ProbeKindLatency,
			budgetMS:     1500,
			prevFailures: 3, prevAnswers: 4,
			wantAvailability: ProbeConditionStatusTrue,
			wantAssertion:    ProbeConditionStatusFalse,
			wantFailures:     4, wantAnswers: 4,
		},
	}
}

// TestObserveMirrorsFrozenJudgeTable 是 **A14** 的锚点：Observe 必须与 BASE 的 Judge
// 在 `(success, truncated, regex, kind)` 全维上逐行等价（事实列与计数），并且
// **label 断言按声明参数化**——同一行在不同 label 声明下得出不同结论，是「label 是
// 数据」在判定层的可验证后果。
func TestObserveMirrorsFrozenJudgeTable(t *testing.T) {
	thresholds := []int64{1, 3, 5, 100}
	for _, tc := range frozenJudgeTable() {
		t.Run(tc.name, func(t *testing.T) {
			rule := ruleForObserve(tc.expectRegex)
			rule.Kind = tc.kind
			rule.LatencyBudgetMS = tc.budgetMS
			prev := ProbeRuleState{
				ConsecutiveFailures:       tc.prevFailures,
				ConsecutiveAnswerFailures: tc.prevAnswers,
			}
			o := Observe(rule, tc.result, prev)
			require.Equal(t, tc.wantAvailability, o.AvailabilityStatus)
			require.Equal(t, tc.wantAssertion, o.AssertionStatus)
			require.Equal(t, tc.wantFailures, o.ConsecutiveFailures)
			require.Equal(t, tc.wantAnswers, o.ConsecutiveAnswerFailures)

			// error_class 与事实列自洽：只有 probe 失败才带固定文案。
			if !tc.result.Success {
				require.Equal(t, tc.result.Error, o.ErrorClass, "错误文案原样进 error_class")
			} else {
				require.Empty(t, o.ErrorClass, "成功路径不得携带 error_class")
			}

			// 种子 label 按声明阈值参数化：answer 类判据带 kind 前置项，因此非 answer
			// 规则的行**永不**命中（陈旧计数反例，spec §4.2）。
			state := ProbeRuleState{Kind: tc.kind,
				ConsecutiveFailures:       tc.wantFailures,
				ConsecutiveAnswerFailures: tc.wantAnswers}
			for _, threshold := range thresholds {
				want := tc.kind == ProbeKindAnswer && tc.wantAnswers >= int(threshold)
				require.Equal(t, want, matchQualityDegraded(qualityLabels(threshold), state),
					"kind=%s answers=%d threshold=%d", tc.kind, tc.wantAnswers, threshold)
			}
		})
	}
}

// TestJudgeSymbolsRemoved 钉住「唯一判定实现」真的是唯一的：domain 里不得再有
// Judge / ProbeVerdict 两个符号（spec §5.2 明确删除）。留下它们等于留一条与
// Observe 分叉的判定路径。
func TestJudgeSymbolsRemoved(t *testing.T) {
	entries, err := os.ReadDir(".")
	require.NoError(t, err)
	fset := token.NewFileSet()
	found := make([]string, 0, 2)
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".go") ||
			strings.HasSuffix(entry.Name(), "_test.go") {
			continue
		}
		f, err := parser.ParseFile(fset, filepath.Join(".", entry.Name()), nil, 0)
		require.NoError(t, err)
		for _, decl := range f.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if ok && (fn.Name.Name == "Judge" || fn.Name.Name == "ProbeVerdict") {
				found = append(found, fn.Name.Name)
			}
			gen, ok := decl.(*ast.GenDecl)
			if !ok {
				continue
			}
			for _, spec := range gen.Specs {
				ts, ok := spec.(*ast.TypeSpec)
				if ok && ts.Name.Name == "ProbeVerdict" {
					found = append(found, ts.Name.Name)
				}
			}
		}
	}
	require.Empty(t, found, "domain.Judge / domain.ProbeVerdict 必须已删除（Observe 是唯一判定实现）")
}

// TestCanonicalTargets 是 **A6（domain 半）** 的锚点：去重升序、空维度省略键、
// `groups:null` 归一为省略键（不是 null）。
func TestCanonicalTargets(t *testing.T) {
	t.Run("去重 + 升序（每维独立）", func(t *testing.T) {
		got := CanonicalTargets(ProbeTargets{
			Groups:    []int64{3, 1, 1, 2},
			Templates: []int64{9},
			Accounts:  []int64{5, 4},
		})
		require.Equal(t, []int64{1, 2, 3}, got.Groups)
		require.Equal(t, []int64{9}, got.Templates)
		require.Equal(t, []int64{4, 5}, got.Accounts)
	})

	t.Run("空维度收敛成 nil（序列化时省略键）", func(t *testing.T) {
		got := CanonicalTargets(ProbeTargets{Groups: []int64{}, Templates: nil})
		require.Nil(t, got.Groups)
		require.Nil(t, got.Templates)
		body, err := MarshalTargets(ProbeTargets{})
		require.NoError(t, err)
		require.JSONEq(t, `{}`, string(body), "空选择器必须序列化成 {}（三维都不设限）")
	})

	t.Run("不静默丢弃非法值（<=0 是写面校验的事，不是规范化的）", func(t *testing.T) {
		got := CanonicalTargets(ProbeTargets{Accounts: []int64{0, -3, 2}})
		require.Equal(t, []int64{-3, 0, 2}, got.Accounts,
			"规范化只去重排序；把 0 静默删掉会让「用户提交 0 被无声接受」成为可能")
	})

	t.Run("不得输入 nil 切片给 JSON（null 会被 shape CHECK 判 false）", func(t *testing.T) {
		body, err := MarshalTargets(ProbeTargets{Groups: nil, Templates: []int64{}, Accounts: []int64{7}})
		require.NoError(t, err)
		require.JSONEq(t, `{"accounts":[7]}`, string(body))
		require.NotContains(t, string(body), "null", "空维度必须省略键，绝不写 null")
	})
}

// TestParseTargets 钉住脏值容忍的**边界**：可空/缺失容忍，未知键与类型错误必须
// 报错（不能折成空选择器 = 全部账号）。
func TestParseTargets(t *testing.T) {
	t.Run("缺失键 / null / 空对象 都等于不设限", func(t *testing.T) {
		for _, raw := range []string{``, `{}`, `null`, `{"groups":null}`, `{"groups":[],"accounts":null}`} {
			got, err := ParseTargets([]byte(raw))
			require.NoError(t, err, "raw=%q", raw)
			require.True(t, got.IsZero(), "raw=%q 必须解析成空选择器", raw)
		}
	})

	t.Run("三维正常解析", func(t *testing.T) {
		got, err := ParseTargets([]byte(`{"groups":[3,1],"templates":[9],"accounts":[5]}`))
		require.NoError(t, err)
		require.Equal(t, []int64{3, 1}, got.Groups, "解析不做规范化（规范化是 CanonicalTargets 的事）")
		require.Equal(t, []int64{9}, got.Templates)
		require.Equal(t, []int64{5}, got.Accounts)
	})

	// 未知键是**脏值**，不是「多出来的无害字段」：静默忽略它等于把「本维度不设限」
	// 送给一个拼错的维度——三维皆空就会把规则放大成「探全部账号」（U2 的反面）。
	t.Run("未知键必须报错（拼错键不得变成「全部账号」）", func(t *testing.T) {
		for _, raw := range []string{
			`{"group":[5]}`,
			`{"groups":[1],"future_dim":[2]}`,
			`{"Groups":[1]}`,
		} {
			_, err := ParseTargets([]byte(raw))
			require.Error(t, err, "raw=%q 是脏值：未知键必须报错，不得折成「全部账号」", raw)
		}
	})

	t.Run("元素类型错误必须报错（脏值可达：shape CHECK 只查长度）", func(t *testing.T) {
		for _, raw := range []string{
			`{"groups":["abc"]}`,
			`{"groups":1}`,
			`{"accounts":[1.5]}`,
			`[]`,
			`not json`,
		} {
			_, err := ParseTargets([]byte(raw))
			require.Error(t, err, "raw=%q 必须是解析错误，不得静默折成「全部账号」", raw)
		}
	})

	t.Run("parse → canonical → marshal 往返稳定，且只产出三个规范键", func(t *testing.T) {
		got, err := ParseTargets([]byte(`{"groups":[3,1,1],"accounts":[2]}`))
		require.NoError(t, err)
		body, err := MarshalTargets(got)
		require.NoError(t, err)
		require.JSONEq(t, `{"groups":[1,3],"accounts":[2]}`, string(body))

		// 键集必须恰是三维：多出来的键会被 ParseTargets 判脏值（同一份判据的两面），
		// 往返因此是闭合的。
		var keys map[string]json.RawMessage
		require.NoError(t, json.Unmarshal(body, &keys))
		require.Len(t, keys, 2)
		for key := range keys {
			require.Contains(t,
				[]string{ProbeTargetDimGroups, ProbeTargetDimTemplates, ProbeTargetDimAccounts}, key,
				"MarshalTargets 只允许产出三个规范键（否则写出去的字节自己就读不回来）")
		}

		again, err := ParseTargets(body)
		require.NoError(t, err)
		require.Equal(t, CanonicalTargets(got), again)
	})
}

// TestProbeTargetsBounds 钉住写面上限的常量值（与迁移 0008 的 shape CHECK 同值）。
// 值漂移不会让任何用例变红，只会让「Go 放行 / DB 拒绝」分叉成 500——所以在这里钉。
func TestProbeTargetsBounds(t *testing.T) {
	require.Equal(t, 200, ProbeTargetsMaxPerDim)
	require.Equal(t, 500, ProbeTargetsMaxTotal)
}

// TestLabelVocabulary：label 面的封闭词表与规模上限（spec §4.2）。
//
// probe-labels-picker 之后**没有**阈值常量（`ProbeDefaultDegradedThreshold` /
// `ProbeMaxDegradedThreshold` 随 0013 的 contract 一起删除）：label 的阈值是**数据**，
// 种子只存在于 0012 的迁移回填与前端表单初值。因此这里钉的是词表本身——
// 三条事实的字符串是 wire 契约（写进 JSONB），漂移等于静默丢判据。
func TestLabelVocabulary(t *testing.T) {
	require.Equal(t, "min_consecutive_failures", ProbeLabelFactMinConsecutiveFailures)
	require.Equal(t, "min_consecutive_answer_failures", ProbeLabelFactMinConsecutiveAnswerFailures)
	require.Equal(t, "min_latency_ms", ProbeLabelFactMinLatencyMS)
	require.Equal(t, 8, ProbeMaxLabelsPerRule, "单条规则的 label 上限")
	require.Equal(t, 3, ProbeLabelMaxWhenFacts, "单个 label 的 when 事实上限")
}

// TestConditionVocabulary：条件 type/status 词表是 DB CHECK 的同源副本
// （迁移 0008 的 account_conditions_type_chk / status_chk）。
func TestConditionVocabulary(t *testing.T) {
	require.Equal(t, "probe.availability", ProbeConditionTypeAvailability)
	require.Equal(t, "probe.assertion", ProbeConditionTypeAssertion)
	require.Equal(t, "true", ProbeConditionStatusTrue)
	require.Equal(t, "false", ProbeConditionStatusFalse)
	require.Equal(t, "unknown", ProbeConditionStatusUnknown)
	for _, s := range []string{
		ProbeConditionStatusTrue, ProbeConditionStatusFalse, ProbeConditionStatusUnknown,
	} {
		require.True(t, ProbeConditionStatusValid(s), "%q 必须是合法状态", s)
	}
	for _, s := range []string{"", "TRUE", "1", "ok"} {
		require.False(t, ProbeConditionStatusValid(s), "%q 不是合法状态", s)
	}
	// reason 词表必须落在 varchar(64) 内（DB 宽度，超了是写入 500 而不是 400）。
	require.LessOrEqual(t, len(ProbeReasonLatencyBudgetExceeded), ProbeRuleReasonMaxLen)
	require.LessOrEqual(t, len(ProbeReasonPreviewTruncated), ProbeRuleReasonMaxLen)
}

// TestLabelsNonAnswerNeverDegrades：非 answer 规则的行**永不**命中 answer 类 label，
// 即使计数很高（陈旧计数/人工修库/0012 之前的旧写都可能造出这种行）。
//
// 判据必须自洽，而不是靠上游保证：kind 前置项就在 `matchState` 里。
func TestLabelsNonAnswerNeverDegrades(t *testing.T) {
	stale := ProbeRuleState{Kind: ProbeKindReachability,
		ConsecutiveAnswerFailures: 99, ConsecutiveFailures: 99}
	require.False(t, matchQualityDegraded(qualityLabels(1), stale),
		"非 answer 规则永远是绿格子（kind 前置项）")
	require.True(t, matchQualityDegraded(qualityLabels(1),
		ProbeRuleState{Kind: ProbeKindAnswer, ConsecutiveAnswerFailures: 99}),
		"同一行在 answer 规则下就是降智")
	// 阈值来自**行所属规则声明的 label**：同一个计数在两行上可以有不同的结论。
	require.False(t, matchQualityDegraded(qualityLabels(100),
		ProbeRuleState{Kind: ProbeKindAnswer, ConsecutiveAnswerFailures: 99}),
		"计数 99 < 阈值 100 ⇒ 不降智")
}

// TestProbeRegexValid 钉住正则校验的唯一入口：空串合法，坏正则非法，RE2 合法。
func TestProbeRegexValid(t *testing.T) {
	require.True(t, ProbeRegexValid(""), "空串 = 不做匹配，合法")
	require.True(t, ProbeRegexValid(`^\s*21\s*$`))
	require.False(t, ProbeRegexValid(`^(21$`), "不平衡的括号必须被判非法")
	require.False(t, ProbeRegexValid(`(?P<n>21`), "残缺的命名组必须被判非法")
}
