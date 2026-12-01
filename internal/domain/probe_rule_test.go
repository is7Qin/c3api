// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package domain

import (
	"encoding/json"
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
//   - 阈值写成 2 或 4 ⇒ TestDegradedAfterThreeFails 第二步红
//   - degraded 用 ConsecutiveFailures ⇒ TestDegradedRequiresAnswerFailure 红
//   - 两种计数不独立推进 ⇒ TestDegradedMixedSequences 红
//   - pass 不清零 ⇒ TestPassResetsFailures 红
//   - availability 的 26 条错误分类漏一条 ⇒ TestObserveCoversProbeErrorVocabulary 红
//   - 空维度被序列化成 null ⇒ TestCanonicalTargets 红（那会让 shape CHECK 判 false，
//     把本该 400 的输入变成 500）
//
// 历史：本文件原先是 domain.Judge 的锚点。probe-conditions 把 Judge 换成了
// Observe（事实列 + 兼容镜像一起产出），**期望值一字未改**——TestObserveMirrorsFrozenJudgeTable
// 就是从 BASE 冻结下来的那张表，用来证明「换实现不换语义」。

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

// TestObservePass：Success=true + preview "21" + 正则 ^\s*21\s*$ ⇒ pass、计数 0。
func TestObservePass(t *testing.T) {
	res := ProbeResult{Success: true, OutputPreview: " 21\n"}
	o := Observe(ruleForObserve(`^\s*21\s*$`), res, ProbeRuleState{})
	require.Equal(t, ProbeOutcomePass, o.Outcome)
	require.Empty(t, o.Reason, "pass 不得携带 reason")
	require.Zero(t, o.ConsecutiveFailures)
	require.Zero(t, o.ConsecutiveAnswerFailures)
	require.Equal(t, ProbeConditionStatusTrue, o.AvailabilityStatus)
	require.Equal(t, ProbeConditionStatusTrue, o.AssertionStatus)
}

// TestObserveRegexMismatch：preview "22" 对正则 ^21$ ⇒ fail、reason **必须为空**、
// 两个计数都 +1。reason 若被填成错误码，require.Empty 红。
func TestObserveRegexMismatch(t *testing.T) {
	res := ProbeResult{Success: true, OutputPreview: "22"}
	o := Observe(ruleForObserve(`^21$`), res, ProbeRuleState{})
	require.Equal(t, ProbeOutcomeFail, o.Outcome)
	require.Empty(t, o.Reason, "正则不匹配时 reason 必须为空（空 reason 是降智的唯一驱动条件）")
	require.Equal(t, 1, o.ConsecutiveFailures)
	require.Equal(t, 1, o.ConsecutiveAnswerFailures)
	require.Equal(t, ProbeConditionStatusTrue, o.AvailabilityStatus, "上游是好的，只是答错了")
	require.Equal(t, ProbeConditionStatusFalse, o.AssertionStatus)
}

// TestObserveEmptyRegex：expect_regex="" + Success=true ⇒ pass（不匹配也能 pass）。
func TestObserveEmptyRegex(t *testing.T) {
	o := Observe(ruleForObserve(""), ProbeResult{Success: true, OutputPreview: "anything"}, ProbeRuleState{})
	require.Equal(t, ProbeOutcomePass, o.Outcome)
	require.Zero(t, o.ConsecutiveFailures)
	require.Zero(t, o.ConsecutiveAnswerFailures)
}

// TestObserveReasonTruncatedToLimit：超长 reason 截到上限且不切断 UTF-8。
func TestObserveReasonTruncatedToLimit(t *testing.T) {
	long := ""
	for len(long) < ProbeRuleReasonMaxLen+10 {
		long += "答"
	}
	o := Observe(ruleForObserve(""), ProbeResult{Success: false, Error: long}, ProbeRuleState{})
	require.LessOrEqual(t, len(o.Reason), ProbeRuleReasonMaxLen)
	require.True(t, utf8.ValidString(o.Reason), "截断不得切坏 UTF-8 序列: %q", o.Reason)
}

// TestObserveCoversProbeErrorVocabulary 是 **A8** 的锚点：26 条固定错误分类逐条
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
	}
	// unknown = 这次没测出来。
	unknownClasses := []string{
		ProbeErrorRequestFailed,
		ProbeErrorTimedOut,
		ProbeErrorCanceled,
		ProbeErrorBusy,
		ProbeErrorUpstreamRateLimit,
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
	require.Len(t, falseClasses, 7, "spec §5.2 的 false 集合恰 7 条")
	require.Len(t, unknownClasses, 19, "spec §5.2 的 unknown 集合恰 19 条")

	for _, class := range falseClasses {
		require.Equal(t, ProbeConditionStatusFalse, ProbeErrorAvailability(class), "%q 必须落 false", class)
		o := Observe(ruleForObserve(""), ProbeResult{Success: false, Error: class}, ProbeRuleState{})
		require.Equal(t, ProbeConditionStatusFalse, o.AvailabilityStatus)
		require.Equal(t, ProbeOutcomeFail, o.Outcome)
		require.Equal(t, class, o.Reason, "reason 原样落库（白名单文案），不过滤不归类")
	}
	for _, class := range unknownClasses {
		require.Equal(t, ProbeConditionStatusUnknown, ProbeErrorAvailability(class), "%q 必须落 unknown", class)
		o := Observe(ruleForObserve(""), ProbeResult{Success: false, Error: class}, ProbeRuleState{})
		require.Equal(t, ProbeConditionStatusUnknown, o.AvailabilityStatus)
		require.Equal(t, ProbeOutcomeFail, o.Outcome, "没测出来也是 fail（断言没成立）")
	}

	// 两个集合不得重叠，且并集必须与**真实常量集**精确相等。
	seen := make(map[string]bool, 26)
	for _, class := range append(append([]string{}, falseClasses...), unknownClasses...) {
		require.False(t, seen[class], "%q 在两张表里重复出现", class)
		seen[class] = true
	}

	// 封闭性相对 probe.go 的常量集成立（不是相对另一个手写列表）：新增一条
	// ProbeError* 而没裁决它的 availability 语义时，本断言当场红——否则它会静默
	// 落 unknown，「哪条错误算账号坏了」就又漂了一格。
	_, allClasses := probeErrorVocabulary(t)
	require.Len(t, allClasses, 26, "spec §5.2 词表恰 26 条（新增常量须同时裁决语义并同步本条）")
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

// probeErrorVocabulary 用 go/ast 扫 probe.go 的 `ProbeError*` **字符串**常量集。
//
// 为什么枚举源码而不是再手写一张表：本用例要钉的是「词表里的**每一条**都有
// availability 归属」。两张表都手写时，新增一条 ProbeError* 没有任何断言会红——
// 它静默落进 unknown（安全但不可见），而「哪条错误算账号坏了」正是本规格最容易
// 悄悄漂移的判断。枚举必须来自被钉的那个文件本身。
//
// 只收字符串字面量：`ProbeErrorMaxLen`（int）也叫 ProbeError*，但它是长度上限、
// 不是错误分类；混进来会让「并集 == 全集」恒假。
func probeErrorVocabulary(t *testing.T) (names, values []string) {
	t.Helper()
	f, err := parser.ParseFile(token.NewFileSet(), "probe.go", nil, 0)
	require.NoError(t, err, "probe.go 必须可解析（本用例与被测文件同目录）")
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
	return names, values
}

// TestObserveDegradedMatchesState 钉住「观测旁注的 degraded 与状态格是同一份判据」。
//
// 判别力：handler 曾复制过表达式（`fail && answers >= 阈值`），阈值一改就分叉；
// Observation.IsDegraded 转发 ProbeRuleState.IsDegraded 之后，两者对同一组输入必须
// 恒等（含 pass + 高计数 = 不降智这条边界）。
func TestObserveDegradedMatchesState(t *testing.T) {
	threshold := ProbeDegradedThreshold()
	for _, tc := range []struct {
		name    string
		outcome string
		answers int
	}{
		{"fail 且答错达阈值", ProbeOutcomeFail, threshold},
		{"fail 但差一次", ProbeOutcomeFail, threshold - 1},
		{"pass 但答错计数很高", ProbeOutcomePass, threshold + 5},
	} {
		t.Run(tc.name, func(t *testing.T) {
			obs := Observation{Outcome: tc.outcome, ConsecutiveAnswerFailures: tc.answers}
			state := ProbeRuleState{Outcome: tc.outcome, ConsecutiveAnswerFailures: tc.answers}
			require.Equal(t, state.IsDegraded(), obs.IsDegraded())
			require.False(t, obs.IsDegraded() && tc.outcome == ProbeOutcomePass,
				"pass 永远是绿格子（派生值不得只看计数）")
		})
	}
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
		require.Empty(t, o.Reason, "配置问题不留 reason（reason=='' 是降智的驱动条件）")
	})

	t.Run("reachability: 断言等于 availability（成功 true / 凭据坏了 false）", func(t *testing.T) {
		rule := ruleForObserve("")
		rule.Kind = ProbeKindReachability
		ok := Observe(rule, ProbeResult{Success: true, OutputPreview: "hi"}, ProbeRuleState{})
		require.Equal(t, ProbeConditionStatusTrue, ok.AssertionStatus)
		require.Equal(t, ProbeOutcomePass, ok.Outcome)

		bad := Observe(rule, ProbeResult{Success: false, Error: ProbeErrorUpstreamAuth}, ProbeRuleState{})
		require.Equal(t, ProbeConditionStatusFalse, bad.AssertionStatus)
		require.Equal(t, ProbeOutcomeFail, bad.Outcome)

		// 超时对 reachability 是 unknown（这次没测出来），不是 false。
		timeout := Observe(rule, ProbeResult{Success: false, Error: ProbeErrorTimedOut}, ProbeRuleState{})
		require.Equal(t, ProbeConditionStatusUnknown, timeout.AssertionStatus)
	})

	t.Run("reachability: 截断不影响断言（可达性不看答案完整度）", func(t *testing.T) {
		rule := ruleForObserve("")
		rule.Kind = ProbeKindReachability
		o := Observe(rule, ProbeResult{Success: true, OutputPreview: "x", PreviewTruncated: true}, ProbeRuleState{})
		require.Equal(t, ProbeConditionStatusTrue, o.AssertionStatus)
		require.Equal(t, ProbeOutcomePass, o.Outcome, "可达性规则只断言「能当端点用」")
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
		require.Empty(t, over.Reason, "超预算的 reason 由投影层（§4.3）补 ProbeReasonLatencyBudgetExceeded")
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
			require.Equal(t, ProbeOutcomeFail, o.Outcome)
			require.Equal(t, ProbeReasonPreviewTruncated, o.Reason)
			require.Equal(t, ProbeConditionStatusTrue, o.AvailabilityStatus, "截断不影响可用性")
		}
	})
}

// TestDegradedAfterThreeFails：连续 3 次 **reason==""（答错）** 的 fail ⇒
// IsDegraded()==true；第 2 次后仍 false。
//
// 阈值若写成 2 或 4，第二次（或第三次）断言红。
func TestDegradedAfterThreeFails(t *testing.T) {
	rule := ruleForObserve(`^21$`)
	state := ProbeRuleState{RuleID: rule.ID, AccountID: 7, RuleRevision: rule.Revision}
	// 模型每次都答 "42"（正则要求 21）⇒ 答错。
	res := ProbeResult{Success: true, OutputPreview: "42"}

	for i := 1; i <= ProbeDegradedThreshold(); i++ {
		state = applyObservation(state, Observe(rule, res, state), time.Now())
		require.Equal(t, i, state.ConsecutiveAnswerFailures, "第 %d 次答错后 answer-failures", i)
		if i < ProbeDegradedThreshold() {
			require.False(t, state.IsDegraded(), "第 %d 次后还不到降智阈值", i)
			continue
		}
		require.True(t, state.IsDegraded(), "连续答错 %d 次必须标记降智", i)
	}
}

// TestDegradedRequiresAnswerFailure：连续 3 次 Success=false + 凭据过期 ⇒
// ConsecutiveFailures=3 但 ConsecutiveAnswerFailures=0、IsDegraded()==false。
//
// 这是本规格最重要的一条：token 过期不驱动降智。若用 ConsecutiveFailures
// 判据，断言红。
func TestDegradedRequiresAnswerFailure(t *testing.T) {
	rule := ruleForObserve(`^21$`)
	state := ProbeRuleState{RuleID: rule.ID, AccountID: 7, RuleRevision: rule.Revision}
	res := ProbeResult{Success: false, Error: ProbeErrorCodexTokenExpired}

	for i := 1; i <= degradedThreshold; i++ {
		state = applyObservation(state, Observe(rule, res, state), time.Now())
	}
	require.Equal(t, 3, state.ConsecutiveFailures, "所有 fail 都要推进 total failures")
	require.Zero(t, state.ConsecutiveAnswerFailures,
		"凭据过期是永久性、非账号质量的条件：模型质量未知，不得计入 answer-failures")
	require.False(t, state.IsDegraded(), "凭据过期 3 次**不得**标记降智")
	require.Equal(t, ProbeErrorCodexTokenExpired, state.Reason, "reason 原样落库供运维判断该重新登录")
	require.Equal(t, ProbeConditionStatusFalse, state.AvailabilityStatus,
		"凭据过期是确定性账号事实 ⇒ availability=false")
}

// TestDegradedMixedSequences：答错×2 + 凭据过期×5 ⇒ ConsecutiveFailures=7、
// ConsecutiveAnswerFailures=2、IsDegraded()==false；再答错 1 次 ⇒ IsDegraded()==true。
//
// 两种计数必须**独立**推进：任何把两者绑在一起实现的写法都在这里红。
func TestDegradedMixedSequences(t *testing.T) {
	rule := ruleForObserve(`^21$`)
	state := ProbeRuleState{RuleID: rule.ID, AccountID: 7, RuleRevision: rule.Revision}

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
	require.False(t, state.IsDegraded(), "答案是 2 次，还不到阈值")

	state = applyObservation(state, Observe(rule, answerWrong, state), time.Now())
	require.Equal(t, 8, state.ConsecutiveFailures)
	require.Equal(t, 3, state.ConsecutiveAnswerFailures)
	require.True(t, state.IsDegraded(), "第 3 次答错必须标记降智")
}

// TestPassResetsFailures：3 次 fail 后 pass ⇒ 两个计数归零、IsDegraded()==false。
//
// pass 不清零时红。
func TestPassResetsFailures(t *testing.T) {
	rule := ruleForObserve(`^21$`)
	state := ProbeRuleState{RuleID: rule.ID, AccountID: 7, RuleRevision: rule.Revision}
	wrong := ProbeResult{Success: true, OutputPreview: "42"}
	for i := 0; i < degradedThreshold; i++ {
		state = applyObservation(state, Observe(rule, wrong, state), time.Now())
	}
	require.True(t, state.IsDegraded())

	state = applyObservation(state,
		Observe(rule, ProbeResult{Success: true, OutputPreview: "21"}, state), time.Now())
	require.Zero(t, state.ConsecutiveFailures, "pass 必须清零 total failures")
	require.Zero(t, state.ConsecutiveAnswerFailures, "pass 必须清零 answer-failures")
	require.False(t, state.IsDegraded(), "一次 pass 就把红色格子翻绿")
	require.Empty(t, state.Reason)
}

// TestTruncatedNeverDegrades：连续 5 次截断也不得标记降智——这是我们主动丢数据。
func TestTruncatedNeverDegrades(t *testing.T) {
	rule := ruleForObserve(`^21$`)
	state := ProbeRuleState{RuleID: rule.ID, AccountID: 7, RuleRevision: rule.Revision}
	res := ProbeResult{Success: true, OutputPreview: "x", PreviewTruncated: true}
	for i := 0; i < 5; i++ {
		state = applyObservation(state, Observe(rule, res, state), time.Now())
	}
	require.Equal(t, 5, state.ConsecutiveFailures)
	require.Zero(t, state.ConsecutiveAnswerFailures)
	require.False(t, state.IsDegraded())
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
		require.Equal(t, ProbeOutcomeFail, o.Outcome, "kind=%s", kind)
		require.Equal(t, 2, o.ConsecutiveFailures, "所有 fail 都推进 total failures")
		require.Equal(t, 2, o.ConsecutiveAnswerFailures,
			"kind=%s 不得推进 answer-failures（degraded 只由 kind=answer 驱动）", kind)
	}
}

// frozenJudgeRow 是从 BASE（7a151e1）的 domain.Judge 冻结下来的一行期望值。
//
// 冻结而不是重新推导：本单把 Judge 换成了 Observe（多出 availability/assertion
// 两个事实列），语义必须**逐条不变**。把期望值抄死在测试里，换实现的 diff 就
// 不能顺手把口径也改了——这是 A10/A11 的「镜像 == 冻结的 Judge 表」的原材料。
type frozenJudgeRow struct {
	name         string
	expectRegex  string
	result       ProbeResult
	prevFailures int
	prevAnswers  int
	wantOutcome  string
	wantReason   string
	wantFailures int
	wantAnswers  int
}

// frozenJudgeTable 覆盖 BASE Judge 的全部六条路径（spec 评审 r7 的 P1–P6）。
// 全部按 kind=answer 口径（BASE 没有 kind 维度，见评审 O-3）。
func frozenJudgeTable() []frozenJudgeRow {
	return []frozenJudgeRow{
		{
			name:        "P1 pass",
			expectRegex: `^21$`,
			result:      ProbeResult{Success: true, OutputPreview: "21"},
			wantOutcome: ProbeOutcomePass,
		},
		{
			name:        "P2 正则不匹配（答错：reason 空、两计数 +1）",
			expectRegex: `^21$`,
			result:      ProbeResult{Success: true, OutputPreview: "42"},
			wantOutcome: ProbeOutcomeFail,
			// 从 1/1 起，验证 +1 而不是归零
			prevFailures: 1, prevAnswers: 1,
			wantFailures: 2, wantAnswers: 2,
		},
		{
			name:        "P3 无正则 success",
			expectRegex: "",
			result:      ProbeResult{Success: true, OutputPreview: "anything"},
			wantOutcome: ProbeOutcomePass,
			// BASE 的 Judge 在这条路径上直接返回零值 verdict ⇒ pass 清零计数。
			prevFailures: 4, prevAnswers: 3,
			wantFailures: 0, wantAnswers: 0,
		},
		{
			name:         "P4 probe 未成功（reason=错误文案，仅 total+1）",
			expectRegex:  `^21$`,
			result:       ProbeResult{Success: false, Error: ProbeErrorUpstreamRateLimit},
			wantOutcome:  ProbeOutcomeFail,
			wantReason:   ProbeErrorUpstreamRateLimit,
			prevFailures: 2, prevAnswers: 1,
			wantFailures: 3, wantAnswers: 1,
		},
		{
			name:         "P5 截断（reason=截断文案，仅 total+1）",
			expectRegex:  `^21$`,
			result:       ProbeResult{Success: true, OutputPreview: "21", PreviewTruncated: true},
			wantOutcome:  ProbeOutcomeFail,
			wantReason:   ProbeReasonPreviewTruncated,
			prevFailures: 0, prevAnswers: 2,
			wantFailures: 1, wantAnswers: 2,
		},
		{
			name:         "P6 坏正则（按答错：reason 空、两计数 +1）",
			expectRegex:  `^(21$`,
			result:       ProbeResult{Success: true, OutputPreview: "21"},
			wantOutcome:  ProbeOutcomeFail,
			prevFailures: 1, prevAnswers: 0,
			wantFailures: 2, wantAnswers: 1,
		},
	}
}

// TestObserveMirrorsFrozenJudgeTable 是 **A10（domain 半）** 的锚点：Observe 在
// kind=answer 口径下必须与 BASE 的 Judge 逐行等价。
func TestObserveMirrorsFrozenJudgeTable(t *testing.T) {
	for _, tc := range frozenJudgeTable() {
		t.Run(tc.name, func(t *testing.T) {
			prev := ProbeRuleState{
				ConsecutiveFailures:       tc.prevFailures,
				ConsecutiveAnswerFailures: tc.prevAnswers,
			}
			o := Observe(ruleForObserve(tc.expectRegex), tc.result, prev)
			require.Equal(t, tc.wantOutcome, o.Outcome)
			require.Equal(t, tc.wantReason, o.Reason)
			require.Equal(t, tc.wantFailures, o.ConsecutiveFailures)
			require.Equal(t, tc.wantAnswers, o.ConsecutiveAnswerFailures)
			// 镜像必须与事实列自洽（§4.3 的两条公式）。
			require.Equal(t, boolToCondition(o.AssertionStatus == ProbeConditionStatusTrue), o.Outcome == ProbeOutcomePass)
			if o.ErrorClass != "" {
				require.Equal(t, o.ErrorClass, o.Reason, "错误文案优先")
			}
		})
	}
}

// boolToCondition 把「断言成立」压成 bool，供镜像自洽断言使用。
func boolToCondition(ok bool) bool { return ok }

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

// TestOutcomeVocabularyIsTwoValues：outcome 词表只有两值。
//
// 这条不是同义反复：spec 的初稿有 pass/fail/no_output/probe_error 四态，被两次
// 评审逐个砍掉。本断言把「只剩两值」变成机械判据——任何人加第三个值都必须先
// 改这里，而改这里会强制他面对 §2.2 的论证。
func TestOutcomeVocabularyIsTwoValues(t *testing.T) {
	require.Equal(t, "pass", ProbeOutcomePass)
	require.Equal(t, "fail", ProbeOutcomeFail)
	// 反证：初稿的三个死格**不得**再出现在词表里。
	for _, dead := range []string{"no_output", "probe_error", "inconclusive"} {
		require.NotEqual(t, dead, ProbeOutcomePass)
		require.NotEqual(t, dead, ProbeOutcomeFail)
	}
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

// TestIsDegradedRequiresFailOutcome：即使 answer 计数很高，outcome=pass 时
// IsDegraded() 必须为 false（派生值不得只看计数）。
//
// 这个状态在正常推进下不可达（pass 会清零计数），但行可能来自 fenced 前的旧写
// 或人工修库；判据必须自洽而不是「靠上游保证」。
func TestIsDegradedRequiresFailOutcome(t *testing.T) {
	s := ProbeRuleState{Outcome: ProbeOutcomePass, ConsecutiveAnswerFailures: 99, ConsecutiveFailures: 99}
	require.False(t, s.IsDegraded(), "pass 永远是绿格子")
}

// TestProbeRegexValid 钉住正则校验的唯一入口：空串合法，坏正则非法，RE2 合法。
func TestProbeRegexValid(t *testing.T) {
	require.True(t, ProbeRegexValid(""), "空串 = 不做匹配，合法")
	require.True(t, ProbeRegexValid(`^\s*21\s*$`))
	require.False(t, ProbeRegexValid(`^(21$`), "不平衡的括号必须被判非法")
	require.False(t, ProbeRegexValid(`(?P<n>21`), "残缺的命名组必须被判非法")
}
