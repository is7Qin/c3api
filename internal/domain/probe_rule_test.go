// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package domain

import (
	"testing"
	"time"
	"unicode/utf8"

	"github.com/stretchr/testify/require"
)

// probe_rule_test.go 是判定与降智状态机的锚点（spec §8.1）。
//
// 每一条都对应一个「做错就静默失效」的具体错误，不是覆盖率装饰：
//   - reason 被填成错误码 ⇒ TestJudgeRegexMismatch 红
//   - 截断被算 pass 或算答错 ⇒ TestJudgeTruncated / TestTruncatedIsReasonNotPass 红
//   - 阈值写成 2 或 4 ⇒ TestDegradedAfterThreeFails 第二步红
//   - degraded 用 ConsecutiveFailures ⇒ TestDegradedRequiresAnswerFailure 红
//   - 两种计数不独立推进 ⇒ TestDegradedMixedSequences 红
//   - pass 不清零 ⇒ TestPassResetsFailures 红

// ruleForJudge 构造一条参与判定的规则（只有 ExpectRegex 影响判定结果）。
func ruleForJudge(expectRegex string) ProbeRule {
	return ProbeRule{
		ID: 1, Name: "n", Model: "m", Prompt: "p",
		ExpectRegex: expectRegex, IntervalS: 60, Enabled: true, Revision: 1,
	}
}

// applyVerdict 把 judge 产物合并回状态行（模拟 repository.SaveState 的写入面）。
func applyVerdict(prev ProbeRuleState, v ProbeVerdict, now time.Time) ProbeRuleState {
	return ProbeRuleState{
		RuleID:                    prev.RuleID,
		AccountID:                 prev.AccountID,
		IdentityRevision:          prev.IdentityRevision,
		RuleRevision:              prev.RuleRevision,
		Outcome:                   v.Outcome,
		Reason:                    v.Reason,
		ConsecutiveFailures:       v.ConsecutiveFailures,
		ConsecutiveAnswerFailures: v.ConsecutiveAnswerFailures,
		NextDueAt:                 now,
		ObservedAt:                now,
	}
}

// TestJudgePass：Success=true + preview "21" + 正则 ^\s*21\s*$ ⇒ pass、计数 0。
func TestJudgePass(t *testing.T) {
	res := ProbeResult{Success: true, OutputPreview: " 21\n"}
	v := Judge(ruleForJudge(`^\s*21\s*$`), res, ProbeRuleState{})
	require.Equal(t, ProbeOutcomePass, v.Outcome)
	require.Empty(t, v.Reason, "pass 不得携带 reason")
	require.Zero(t, v.ConsecutiveFailures)
	require.Zero(t, v.ConsecutiveAnswerFailures)
}

// TestJudgeRegexMismatch：preview "22" 对正则 ^21$ ⇒ fail、reason **必须为空**、
// 两个计数都 +1。reason 若被填成错误码，require.Empty 红。
func TestJudgeRegexMismatch(t *testing.T) {
	res := ProbeResult{Success: true, OutputPreview: "22"}
	v := Judge(ruleForJudge(`^21$`), res, ProbeRuleState{})
	require.Equal(t, ProbeOutcomeFail, v.Outcome)
	require.Empty(t, v.Reason, "正则不匹配时 reason 必须为空（空 reason 是降智的唯一驱动条件）")
	require.Equal(t, 1, v.ConsecutiveFailures)
	require.Equal(t, 1, v.ConsecutiveAnswerFailures)
}

// TestJudgeTruncated：PreviewTruncated=true ⇒ fail + reason="preview truncated"，
// ConsecutiveAnswerFailures **不变**（截断不是账号的错）。
func TestJudgeTruncated(t *testing.T) {
	prev := ProbeRuleState{ConsecutiveFailures: 2, ConsecutiveAnswerFailures: 1}
	res := ProbeResult{Success: true, OutputPreview: "21", PreviewTruncated: true}
	v := Judge(ruleForJudge(`^21$`), res, prev)
	require.Equal(t, ProbeOutcomeFail, v.Outcome, "截断不是 pass")
	require.Equal(t, ProbeReasonPreviewTruncated, v.Reason)
	require.Equal(t, 3, v.ConsecutiveFailures, "事实完整：截断也推进 total failures")
	require.Equal(t, 1, v.ConsecutiveAnswerFailures, "截断不推进 answer-failures")
}

// TestJudgeEmptyRegex：expect_regex="" + Success=true ⇒ pass（不匹配也能 pass）。
func TestJudgeEmptyRegex(t *testing.T) {
	v := Judge(ruleForJudge(""), ProbeResult{Success: true, OutputPreview: "anything"}, ProbeRuleState{})
	require.Equal(t, ProbeOutcomePass, v.Outcome)
	require.Zero(t, v.ConsecutiveFailures)
	require.Zero(t, v.ConsecutiveAnswerFailures)
}

// TestJudgeProbeErrorIsFailNoAnswer：Success=false ⇒ fail + reason 原样落库，
// 且**不**推进 answer-failures。
func TestJudgeProbeErrorIsFailNoAnswer(t *testing.T) {
	res := ProbeResult{Success: false, Error: ProbeErrorUpstreamRateLimit}
	v := Judge(ruleForJudge(`^21$`), res, ProbeRuleState{})
	require.Equal(t, ProbeOutcomeFail, v.Outcome)
	require.Equal(t, ProbeErrorUpstreamRateLimit, v.Reason, "reason 原样落库，不过滤不归类")
	require.Equal(t, 1, v.ConsecutiveFailures)
	require.Zero(t, v.ConsecutiveAnswerFailures, "没拿到答案不推高降智计数")
}

// TestJudgeReasonTruncatedToLimit：超长 reason 截到上限且不切断 UTF-8。
func TestJudgeReasonTruncatedToLimit(t *testing.T) {
	long := ""
	for len(long) < ProbeRuleReasonMaxLen+10 {
		long += "答"
	}
	v := Judge(ruleForJudge(""), ProbeResult{Success: false, Error: long}, ProbeRuleState{})
	require.LessOrEqual(t, len(v.Reason), ProbeRuleReasonMaxLen)
	require.True(t, utf8.ValidString(v.Reason), "截断不得切坏 UTF-8 序列: %q", v.Reason)
}

// TestDegradedAfterThreeFails：连续 3 次 **reason==""（答错）** 的 fail ⇒
// IsDegraded()==true；第 2 次后仍 false。
//
// 阈值若写成 2 或 4，第二次（或第三次）断言红。
func TestDegradedAfterThreeFails(t *testing.T) {
	rule := ruleForJudge(`^21$`)
	state := ProbeRuleState{RuleID: rule.ID, AccountID: 7, RuleRevision: rule.Revision}
	// 模型每次都答 "42"（正则要求 21）⇒ 答错。
	res := ProbeResult{Success: true, OutputPreview: "42"}

	for i := 1; i <= ProbeRuleDegradedThresholdForTest(); i++ {
		state = applyVerdict(state, Judge(rule, res, state), time.Now())
		require.Equal(t, i, state.ConsecutiveAnswerFailures, "第 %d 次答错后 answer-failures", i)
		if i < ProbeRuleDegradedThresholdForTest() {
			require.False(t, state.IsDegraded(), "第 %d 次后还不到降智阈值", i)
			continue
		}
		require.True(t, state.IsDegraded(), "连续答错 %d 次必须标记降智", i)
	}
}

// ProbeRuleDegradedThresholdForTest 让本文件不必写死 3（阈值只有一个真值源）。
func ProbeRuleDegradedThresholdForTest() int { return degradedThreshold }

// TestDegradedRequiresAnswerFailure：连续 3 次 Success=false + 凭据过期 ⇒
// ConsecutiveFailures=3 但 ConsecutiveAnswerFailures=0、IsDegraded()==false。
//
// 这是本规格最重要的一条：token 过期不驱动降智。若用 ConsecutiveFailures
// 判据，断言红。
func TestDegradedRequiresAnswerFailure(t *testing.T) {
	rule := ruleForJudge(`^21$`)
	state := ProbeRuleState{RuleID: rule.ID, AccountID: 7, RuleRevision: rule.Revision}
	res := ProbeResult{Success: false, Error: ProbeErrorCodexTokenExpired}

	for i := 1; i <= degradedThreshold; i++ {
		state = applyVerdict(state, Judge(rule, res, state), time.Now())
	}
	require.Equal(t, 3, state.ConsecutiveFailures, "所有 fail 都要推进 total failures")
	require.Zero(t, state.ConsecutiveAnswerFailures,
		"凭据过期是永久性、非账号质量的条件：模型质量未知，不得计入 answer-failures")
	require.False(t, state.IsDegraded(), "凭据过期 3 次**不得**标记降智")
	require.Equal(t, ProbeErrorCodexTokenExpired, state.Reason, "reason 原样落库供运维判断该重新登录")
}

// TestDegradedMixedSequences：答错×2 + 凭据过期×5 ⇒ ConsecutiveFailures=7、
// ConsecutiveAnswerFailures=2、IsDegraded()==false；再答错 1 次 ⇒ IsDegraded()==true。
//
// 两种计数必须**独立**推进：任何把两者绑在一起实现的写法都在这里红。
func TestDegradedMixedSequences(t *testing.T) {
	rule := ruleForJudge(`^21$`)
	state := ProbeRuleState{RuleID: rule.ID, AccountID: 7, RuleRevision: rule.Revision}

	answerWrong := ProbeResult{Success: true, OutputPreview: "42"}
	noAnswer := ProbeResult{Success: false, Error: ProbeErrorCodexTokenExpired}

	for i := 0; i < 2; i++ {
		state = applyVerdict(state, Judge(rule, answerWrong, state), time.Now())
	}
	for i := 0; i < 5; i++ {
		state = applyVerdict(state, Judge(rule, noAnswer, state), time.Now())
	}
	require.Equal(t, 7, state.ConsecutiveFailures)
	require.Equal(t, 2, state.ConsecutiveAnswerFailures, "模型质量停在 2（凭据坏了，没测到）")
	require.False(t, state.IsDegraded(), "答案是 2 次，还不到阈值")

	state = applyVerdict(state, Judge(rule, answerWrong, state), time.Now())
	require.Equal(t, 8, state.ConsecutiveFailures)
	require.Equal(t, 3, state.ConsecutiveAnswerFailures)
	require.True(t, state.IsDegraded(), "第 3 次答错必须标记降智")
}

// TestPassResetsFailures：3 次 fail 后 pass ⇒ 两个计数归零、IsDegraded()==false。
//
// pass 不清零时红。
func TestPassResetsFailures(t *testing.T) {
	rule := ruleForJudge(`^21$`)
	state := ProbeRuleState{RuleID: rule.ID, AccountID: 7, RuleRevision: rule.Revision}
	wrong := ProbeResult{Success: true, OutputPreview: "42"}
	for i := 0; i < degradedThreshold; i++ {
		state = applyVerdict(state, Judge(rule, wrong, state), time.Now())
	}
	require.True(t, state.IsDegraded())

	state = applyVerdict(state, Judge(rule, ProbeResult{Success: true, OutputPreview: "21"}, state), time.Now())
	require.Zero(t, state.ConsecutiveFailures, "pass 必须清零 total failures")
	require.Zero(t, state.ConsecutiveAnswerFailures, "pass 必须清零 answer-failures")
	require.False(t, state.IsDegraded(), "一次 pass 就把红色格子翻绿")
	require.Empty(t, state.Reason)
}

// TestTruncatedIsReasonNotPass：截断既不是 pass，也不算答错。
func TestTruncatedIsReasonNotPass(t *testing.T) {
	rule := ruleForJudge(`^21$`)
	prev := ProbeRuleState{RuleID: rule.ID, AccountID: 7, RuleRevision: rule.Revision}
	res := ProbeResult{Success: true, OutputPreview: "21 truncated", PreviewTruncated: true}
	state := applyVerdict(prev, Judge(rule, res, prev), time.Now())

	require.Equal(t, ProbeOutcomeFail, state.Outcome)
	require.Equal(t, ProbeReasonPreviewTruncated, state.Reason)
	require.Equal(t, 1, state.ConsecutiveFailures)
	require.Zero(t, state.ConsecutiveAnswerFailures, "截断不算答错")
	require.False(t, state.IsDegraded())
}

// TestTruncatedNeverDegrades：连续 5 次截断也不得标记降智——这是我们主动丢数据。
func TestTruncatedNeverDegrades(t *testing.T) {
	rule := ruleForJudge(`^21$`)
	state := ProbeRuleState{RuleID: rule.ID, AccountID: 7, RuleRevision: rule.Revision}
	res := ProbeResult{Success: true, OutputPreview: "x", PreviewTruncated: true}
	for i := 0; i < 5; i++ {
		state = applyVerdict(state, Judge(rule, res, state), time.Now())
	}
	require.Equal(t, 5, state.ConsecutiveFailures)
	require.Zero(t, state.ConsecutiveAnswerFailures)
	require.False(t, state.IsDegraded())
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
