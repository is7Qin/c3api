// SPDX-License-Identifier: AGPL-3.0-or-later
package proxy

import (
	"io"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestRecoveryPolicy(t *testing.T) {
	now := time.Date(2026, time.August, 15, 12, 0, 0, 0, time.UTC)
	ordinary503 := recoveryInput{outcome: retryBase(CommitUpstreamResponded, ResultFailed, 503, false), remaining: 1, now: now}
	ordinary429 := ordinary503
	ordinary429.outcome.HTTPStatus, ordinary429.classified = 429, true
	unsentNoHint := ordinary429
	unsentNoHint.evidence.unsent = true
	unsentFuture := unsentNoHint
	unsentFuture.evidence.notBefore = now.Add(2 * time.Second)
	repeated := unsentFuture
	repeated.restrictedUsed = true

	t.Run("immediate next", func(t *testing.T) {
		require.Equal(t, recoveryDecision{first: recoveryNext}, decideRecovery(ordinary503))
		ordinary429.evidence.notBefore = now.Add(2 * time.Second)
		require.Equal(t, recoveryDecision{first: recoveryNext}, decideRecovery(ordinary429))
		fatal := ordinary503
		fatal.outcome.HTTPStatus, fatal.outcome.AccountFatal = 403, true
		require.Equal(t, recoveryDecision{first: recoveryNext}, decideRecovery(fatal))
		network := ordinary503
		network.outcome = retryOutcomeForAttempt(attemptOpt(), 0, io.EOF, t.Context())
		require.Equal(t, recoveryDecision{first: recoveryNext}, decideRecovery(network))
	})
	t.Run("delay only on exhaustion", func(t *testing.T) {
		for _, hint := range []time.Time{{}, now, now.Add(-time.Second)} {
			in := unsentNoHint
			in.evidence.notBefore = hint
			require.Equal(t, recoveryDecision{first: recoveryNext, onExhausted: recoveryPrevious,
				waitBefore: recoveryPrevious, consumeRestricted: true}, decideRecovery(in))
		}
	})
	t.Run("delay before next", func(t *testing.T) {
		require.Equal(t, recoveryDecision{first: recoveryNext, onExhausted: recoveryPrevious,
			waitBefore: recoveryNext, earliest: now.Add(2 * time.Second), consumeRestricted: true}, decideRecovery(unsentFuture))
		require.Zero(t, decideRecovery(repeated))
		var got recoveryDecision
		require.Zero(t, testing.AllocsPerRun(1000, func() { got = decideRecovery(unsentFuture) }))
		require.Equal(t, recoveryNext, got.first)
	})
	t.Run("punishment forbids previous only", func(t *testing.T) {
		in := unsentFuture
		in.punish = true
		require.Equal(t, recoveryDecision{first: recoveryNext, waitBefore: recoveryNext,
			earliest: now.Add(2 * time.Second), consumeRestricted: true}, decideRecovery(in))
		in.evidence.notBefore = time.Time{}
		require.Equal(t, recoveryDecision{first: recoveryNext, consumeRestricted: true}, decideRecovery(in))
	})
	for _, tc := range []struct {
		name   string
		base   recoveryInput
		change func(*recoveryInput)
	}{
		{"invalid identity", ordinary503, func(in *recoveryInput) { in.outcome.IdentityRevision = 0 }},
		{"invalid caller", ordinary503, func(in *recoveryInput) { in.outcome.CallerCategory = "" }},
		{"business frame", ordinary503, func(in *recoveryInput) { in.outcome.BusinessFrameSent = true }},
		{"ambiguous", ordinary503, func(in *recoveryInput) { in.outcome = outcomeForKind("sent_ambiguous", CallerChat, false) }},
		{"terminal", ordinary503, func(in *recoveryInput) { in.outcome.Terminal = true }},
		{"missing error", ordinary503, func(in *recoveryInput) { in.outcome = retryOutcomeForAttempt(attemptOpt(), 0, nil, t.Context()) }},
		{"hard continuation", ordinary503, func(in *recoveryInput) { in.outcome.HardContinuation = true }},
		{"cancellation", ordinary503, func(in *recoveryInput) { in.canceled = true }},
		{"spent budget", unsentFuture, func(in *recoveryInput) { in.remaining = 0 }},
		{"veto", ordinary503, func(in *recoveryInput) { in.evidence.veto = true }},
		{"veto over unsent", unsentFuture, func(in *recoveryInput) { in.evidence.veto = true }},
		{"unclassified", unsentFuture, func(in *recoveryInput) { in.classified = false }},
		{"invalid hint", unsentFuture, func(in *recoveryInput) { in.evidence.invalidHint = true }},
		{"conflicting status", unsentFuture, func(in *recoveryInput) { in.outcome.HTTPStatus = 503 }},
		{"ordinary 4xx", ordinary503, func(in *recoveryInput) { in.outcome = retryBase(CommitUpstreamResponded, ResultFailed, 403, true) }},
		{"excluded 5xx", ordinary503, func(in *recoveryInput) { in.outcome.HTTPStatus = 501 }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tc.change(&tc.base)
			require.Zero(t, decideRecovery(tc.base))
		})
	}
}

func TestRecoveryRevisedInputPolicy(t *testing.T) {
	base := recoveryInput{outcome: retryBase(CommitUpstreamResponded, ResultFailed, 400, true), remaining: 1,
		classified: true, canRevise: true, restrictedUsed: true}
	var got recoveryDecision
	require.Zero(t, testing.AllocsPerRun(1000, func() { got = decideRecovery(base) }))
	require.Equal(t, recoveryDecision{first: recoveryRevised}, got)
	require.False(t, CanRetry(CallerChat, base.outcome))
	for _, tc := range []struct {
		name   string
		change func(*recoveryInput)
	}{
		{"unavailable", func(in *recoveryInput) { in.canRevise = false }},
		{"repeat", func(in *recoveryInput) { in.correctionUsed = true }},
		{"committed", func(in *recoveryInput) { in.committed = true }},
		{"canceled", func(in *recoveryInput) { in.canceled = true }},
		{"spent", func(in *recoveryInput) { in.remaining = 0 }},
		{"unclassified", func(in *recoveryInput) { in.classified = false }},
		{"punitive", func(in *recoveryInput) { in.punish = true }},
		{"veto", func(in *recoveryInput) { in.evidence.veto = true }},
		{"unsent", func(in *recoveryInput) { in.evidence.unsent = true }},
		{"hint", func(in *recoveryInput) { in.evidence.notBefore = time.Unix(1, 0) }},
		{"invalid hint", func(in *recoveryInput) { in.evidence.invalidHint = true }},
		{"pin", func(in *recoveryInput) { in.outcome.HardContinuation = true }},
		{"invalid identity", func(in *recoveryInput) { in.outcome.Ordinal = 0 }},
		{"not sent", func(in *recoveryInput) { in.outcome.Commit = CommitNotSent }},
		{"ambiguous", func(in *recoveryInput) { in.outcome.Commit = CommitSentAmbiguous }},
		{"business frame", func(in *recoveryInput) { in.outcome.BusinessFrameSent = true }},
		{"other status", func(in *recoveryInput) { in.outcome.HTTPStatus = 403 }},
		{"local", func(in *recoveryInput) { in.outcome.Result = ResultLocalReject }},
		{"malformed", func(in *recoveryInput) { in.outcome.IsMalformed = true }},
		{"fatal", func(in *recoveryInput) { in.outcome.AccountFatal = true }},
		{"usage", func(in *recoveryInput) { in.outcome.Usage.CallCount = 1 }},
		{"invalid nonterminal", func(in *recoveryInput) { in.outcome.Terminal = false }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			in := base
			tc.change(&in)
			require.Zero(t, decideRecovery(in))
		})
	}
	base.correctionUsed = true
	require.Zero(t, testing.AllocsPerRun(1000, func() { got = decideRecovery(base) }))
	require.Zero(t, got)
	// Only a revised transition can project a nonterminal, nonfatal 400.
	o := base.outcome
	o.Terminal = false
	require.Error(t, o.Validate())
	o.RevisedInput = true
	require.NoError(t, o.Validate())
	require.False(t, CanRetry(CallerChat, o))
	for _, change := range []func(*AttemptOutcome){
		func(o *AttemptOutcome) { o.AccountFatal = true }, func(o *AttemptOutcome) { o.Terminal = true },
		func(o *AttemptOutcome) { o.HTTPStatus = 429 }, func(o *AttemptOutcome) { o.HardContinuation = true },
		func(o *AttemptOutcome) { o.Usage.InputTokens = 1 }, func(o *AttemptOutcome) { o.Commit = CommitNotSent },
	} {
		invalid := o
		change(&invalid)
		require.Error(t, invalid.Validate())
	}
}

func baseOutcome() AttemptOutcome {
	return AttemptOutcome{
		ID: "attempt-1", RouteClassID: "rc1", QualityClassID: "qc1", Fingerprint: "fp1",
		TemplateID: 1, AccountID: 1, RequestedModel: "gpt-4o", MappedModel: "gpt-4o",
		CallerCategory: CallerChat, OperationTag: "chat_completions", Ordinal: 1,
		IdentityRevision: 1, Lane: LanePrimary, Generation: 1,
		Timing: AttemptTiming{LatencyMS: 10}, Usage: AttemptUsage{},
		Terminal: false, BusinessFrameSent: false, HardContinuation: false,
	}
}

func outcomeForKind(kind string, cat CallerCategory, hard bool) AttemptOutcome {
	o := baseOutcome()
	o.CallerCategory, o.HardContinuation, o.Result = cat, hard, ResultFailed
	switch kind {
	case "not_sent":
		o.Commit = CommitNotSent
	case "429":
		o.Commit, o.HTTPStatus, o.Terminal = CommitUpstreamResponded, 429, hard
	case "5xx":
		o.Commit, o.HTTPStatus = CommitUpstreamResponded, 500
	case "sent_ambiguous":
		o.Commit, o.BusinessFrameSent, o.Terminal = CommitSentAmbiguous, true, true
	case "response_started":
		o.Commit, o.HTTPStatus, o.BusinessFrameSent, o.Terminal = CommitResponseStarted, 500, true, true
	case "client_cancel":
		o.Commit, o.Result, o.Terminal = CommitNotSent, ResultClientCancel, true
	case "malformed":
		o.Commit, o.HTTPStatus, o.IsMalformed, o.Terminal = CommitUpstreamResponded, 400, true, true
	default:
		o.Result = ResultUnknown
	}
	return o
}

func TestRetryMatrix(t *testing.T) {
	cats := AllCallerCategories()
	require.Len(t, cats, 10)

	type row struct {
		name   string
		cat    CallerCategory
		mutate func(o *AttemptOutcome)
		expect bool
	}
	rows := []row{
		{"chat not_sent network true", CallerChat, func(o *AttemptOutcome) {
			o.Commit = CommitNotSent
			o.Result = ResultFailed
			o.HTTPStatus = 0
			o.BusinessFrameSent = false
			o.Terminal = false
			o.HardContinuation = false
		}, true},
		{"responses not_sent network true", CallerResponses, func(o *AttemptOutcome) {
			o.Commit = CommitNotSent
			o.Result = ResultFailed
			o.HTTPStatus = 0
			o.BusinessFrameSent = false
			o.Terminal = false
		}, true},
		{"search not_sent network true", CallerSearch, func(o *AttemptOutcome) {
			o.Commit = CommitNotSent
			o.Result = ResultFailed
			o.HTTPStatus = 0
			o.BusinessFrameSent = false
			o.Terminal = false
		}, true},
		{"chat 429 ordinary upstream_responded true", CallerChat, func(o *AttemptOutcome) {
			o.Commit = CommitUpstreamResponded
			o.Result = ResultFailed
			o.HTTPStatus = 429
			o.BusinessFrameSent = false
			o.HardContinuation = false
			o.Terminal = false
		}, true},
		{"responses_ws 429 ordinary pre-frame true", CallerResponsesWS, func(o *AttemptOutcome) {
			o.Commit = CommitUpstreamResponded
			o.Result = ResultFailed
			o.HTTPStatus = 429
			o.BusinessFrameSent = false
			o.HardContinuation = false
			o.Terminal = false
		}, true},
		{"codex_ws 429 ordinary true", CallerCodexWS, func(o *AttemptOutcome) {
			o.Commit = CommitUpstreamResponded
			o.Result = ResultFailed
			o.HTTPStatus = 429
			o.BusinessFrameSent = false
			o.HardContinuation = false
			o.Terminal = false
		}, true},
		{"chat 429 hard REST false", CallerChat, func(o *AttemptOutcome) {
			o.Commit = CommitUpstreamResponded
			o.Result = ResultFailed
			o.HTTPStatus = 429
			o.BusinessFrameSent = false
			o.HardContinuation = true
			o.Terminal = true
		}, false},
		{"responses 429 hard false", CallerResponses, func(o *AttemptOutcome) {
			o.Commit = CommitUpstreamResponded
			o.Result = ResultFailed
			o.HTTPStatus = 429
			o.BusinessFrameSent = false
			o.HardContinuation = true
			o.Terminal = true
		}, false},
		{"responses_ws 429 hard false", CallerResponsesWS, func(o *AttemptOutcome) {
			o.Commit = CommitUpstreamResponded
			o.Result = ResultFailed
			o.HTTPStatus = 429
			o.BusinessFrameSent = false
			o.HardContinuation = true
			o.Terminal = true
		}, false},
		{"codex_ws 429 hard false", CallerCodexWS, func(o *AttemptOutcome) {
			o.Commit = CommitUpstreamResponded
			o.Result = ResultFailed
			o.HTTPStatus = 429
			o.BusinessFrameSent = false
			o.HardContinuation = true
			o.Terminal = true
		}, false},
		{"chat 429 wrong not_sent invalid false", CallerChat, func(o *AttemptOutcome) {
			o.Commit = CommitNotSent
			o.Result = ResultFailed
			o.HTTPStatus = 429
			o.BusinessFrameSent = false
			o.Terminal = false
		}, false},
		{"chat 4xx ordinary terminal false", CallerChat, func(o *AttemptOutcome) {
			o.Commit = CommitUpstreamResponded
			o.Result = ResultFailed
			o.HTTPStatus = 400
			o.BusinessFrameSent = false
			o.Terminal = true
		}, false},
		{"chat 5xx false", CallerChat, func(o *AttemptOutcome) {
			o.Commit = CommitUpstreamResponded
			o.Result = ResultFailed
			o.HTTPStatus = 500
			o.Terminal = true
		}, false},
		{"responses_ws 5xx false", CallerResponsesWS, func(o *AttemptOutcome) {
			o.Commit = CommitUpstreamResponded
			o.Result = ResultFailed
			o.HTTPStatus = 503
			o.Terminal = true
		}, false},
		{"search 5xx false", CallerSearch, func(o *AttemptOutcome) {
			o.Commit = CommitUpstreamResponded
			o.Result = ResultFailed
			o.HTTPStatus = 599
			o.Terminal = true
		}, false},
		{"chat sent_ambiguous false", CallerChat, func(o *AttemptOutcome) {
			o.Commit = CommitSentAmbiguous
			o.Result = ResultFailed
			o.HTTPStatus = 0
			o.BusinessFrameSent = true
			o.Terminal = true
		}, false},
		{"chat response_started false", CallerChat, func(o *AttemptOutcome) {
			o.Commit = CommitResponseStarted
			o.Result = ResultFailed
			o.HTTPStatus = 500
			o.BusinessFrameSent = true
			o.Terminal = true
		}, false},
		{"chat client_cancel not_sent false", CallerChat, func(o *AttemptOutcome) {
			o.Commit = CommitNotSent
			o.Result = ResultClientCancel
			o.HTTPStatus = 0
			o.BusinessFrameSent = false
			o.Terminal = true
		}, false},
		{"chat client_cancel response_started false", CallerChat, func(o *AttemptOutcome) {
			o.Commit = CommitResponseStarted
			o.Result = ResultClientCancel
			o.HTTPStatus = 0
			o.BusinessFrameSent = true
			o.Terminal = true
		}, false},
		{"chat malformed upstream_responded false", CallerChat, func(o *AttemptOutcome) {
			o.Commit = CommitUpstreamResponded
			o.Result = ResultFailed
			o.HTTPStatus = 400
			o.IsMalformed = true
			o.Terminal = true
		}, false},
		{"chat malformed response_started false", CallerChat, func(o *AttemptOutcome) {
			o.Commit = CommitResponseStarted
			o.Result = ResultFailed
			o.HTTPStatus = 0
			o.IsMalformed = true
			o.BusinessFrameSent = true
			o.Terminal = true
		}, false},
		{"chat terminal not_sent invalid false", CallerChat, func(o *AttemptOutcome) {
			o.Commit = CommitNotSent
			o.Result = ResultFailed
			o.HTTPStatus = 0
			o.BusinessFrameSent = false
			o.Terminal = true
		}, false},
		{"chat local reject false", CallerChat, func(o *AttemptOutcome) {
			*o = AttemptOutcome{ID: "a1", Commit: CommitNotSent, Result: ResultLocalReject, HTTPStatus: 0, Terminal: false}
		}, false},
		{"chat reservation reject false", CallerChat, func(o *AttemptOutcome) {
			*o = AttemptOutcome{ID: "a1", Commit: CommitNotSent, Result: ResultReservationReject, HTTPStatus: 0}
		}, false},
		{"chat unknown invalid false", CallerChat, func(o *AttemptOutcome) { o.Commit = CommitNotSent; o.Result = ResultUnknown; o.HTTPStatus = 0 }, false},
		{"responses_ws not_sent after business frame invalid false", CallerResponsesWS, func(o *AttemptOutcome) {
			o.Commit = CommitNotSent
			o.Result = ResultFailed
			o.HTTPStatus = 0
			o.BusinessFrameSent = true
		}, false},
		{"chat 1xx invalid false", CallerChat, func(o *AttemptOutcome) {
			o.Commit = CommitUpstreamResponded
			o.Result = ResultFailed
			o.HTTPStatus = 100
			o.Terminal = true
		}, false},
		{"chat 3xx invalid false", CallerChat, func(o *AttemptOutcome) {
			o.Commit = CommitUpstreamResponded
			o.Result = ResultFailed
			o.HTTPStatus = 301
			o.Terminal = true
		}, false},
		{"chat >599 invalid false", CallerChat, func(o *AttemptOutcome) {
			o.Commit = CommitUpstreamResponded
			o.Result = ResultFailed
			o.HTTPStatus = 600
			o.Terminal = true
		}, false},
		{"chat success ambiguous invalid false", CallerChat, func(o *AttemptOutcome) {
			o.Commit = CommitSentAmbiguous
			o.Result = ResultSuccess
			o.HTTPStatus = 200
			o.BusinessFrameSent = true
			o.Terminal = true
		}, false},
		{"chat success upstream_responded invalid false", CallerChat, func(o *AttemptOutcome) {
			o.Commit = CommitUpstreamResponded
			o.Result = ResultSuccess
			o.HTTPStatus = 200
			o.Terminal = true
		}, false},
		{"chat zero generation invalid false", CallerChat, func(o *AttemptOutcome) {
			o.Commit = CommitNotSent
			o.Result = ResultFailed
			o.HTTPStatus = 0
			o.Generation = 0
			o.BusinessFrameSent = false
			o.Terminal = false
		}, false},
		{"chat zero revision invalid false", CallerChat, func(o *AttemptOutcome) {
			o.Commit = CommitNotSent
			o.Result = ResultFailed
			o.HTTPStatus = 0
			o.IdentityRevision = 0
			o.Terminal = false
		}, false},
	}
	for _, r := range rows {
		t.Run(r.name, func(t *testing.T) {
			o := baseOutcome()
			r.mutate(&o)
			got := CanRetry(r.cat, o)
			require.Equal(t, r.expect, got, "cat=%s hard=%v commit=%v status=%d business=%v terminal=%v result=%v malformed=%v err=%v", r.cat, o.HardContinuation, o.Commit, o.HTTPStatus, o.BusinessFrameSent, o.Terminal, o.Result, o.IsMalformed, o.Validate())
		})
	}
	t.Run("10callers ordinary 429 true hard 429 false", func(t *testing.T) {
		for _, cat := range cats {
			oOrd := baseOutcome()
			oOrd.Commit = CommitUpstreamResponded
			oOrd.Result = ResultFailed
			oOrd.HTTPStatus = 429
			oOrd.BusinessFrameSent = false
			oOrd.HardContinuation = false
			oOrd.Terminal = false
			require.True(t, CanRetry(cat, oOrd), "ordinary 429 must be true for %s", cat)
			oHard := baseOutcome()
			oHard.Commit = CommitUpstreamResponded
			oHard.Result = ResultFailed
			oHard.HTTPStatus = 429
			oHard.BusinessFrameSent = false
			oHard.HardContinuation = true
			oHard.Terminal = true
			require.False(t, CanRetry(cat, oHard), "hard 429 must be false for %s", cat)
		}
	})
	t.Run("all 5xx false", func(t *testing.T) {
		for _, cat := range cats {
			o := baseOutcome()
			o.Commit = CommitUpstreamResponded
			o.Result = ResultFailed
			o.HTTPStatus = 500
			o.Terminal = true
			require.False(t, CanRetry(cat, o))
		}
	})
	t.Run("all not_sent true when valid", func(t *testing.T) {
		for _, cat := range cats {
			o := baseOutcome()
			o.Commit = CommitNotSent
			o.Result = ResultFailed
			o.HTTPStatus = 0
			o.BusinessFrameSent = false
			o.Terminal = false
			require.True(t, CanRetry(cat, o))
		}
	})
}

func TestRetryMatrix_Regressions(t *testing.T) {
	base := baseOutcome
	t.Run("hard REST 429 false", func(t *testing.T) {
		o := base()
		o.Commit = CommitUpstreamResponded
		o.Result = ResultFailed
		o.HTTPStatus = 429
		o.HardContinuation = true
		o.BusinessFrameSent = false
		o.Terminal = true
		require.False(t, CanRetry(CallerChat, o))
	})
	t.Run("ordinary WS pre-business-frame 429 true", func(t *testing.T) {
		o := base()
		o.Commit = CommitUpstreamResponded
		o.Result = ResultFailed
		o.HTTPStatus = 429
		o.HardContinuation = false
		o.BusinessFrameSent = false
		o.Terminal = false
		require.True(t, CanRetry(CallerResponsesWS, o))
	})
	t.Run("hard WS 429 false", func(t *testing.T) {
		o := base()
		o.Commit = CommitUpstreamResponded
		o.Result = ResultFailed
		o.HTTPStatus = 429
		o.HardContinuation = true
		o.BusinessFrameSent = false
		o.Terminal = true
		require.False(t, CanRetry(CallerResponsesWS, o))
	})
	t.Run("terminal not_sent false", func(t *testing.T) {
		o := base()
		o.Commit = CommitNotSent
		o.Result = ResultFailed
		o.HTTPStatus = 0
		o.Terminal = true
		require.False(t, CanRetry(CallerChat, o))
		require.Error(t, o.Validate())
	})
	t.Run("local reject status0 false", func(t *testing.T) {
		o := AttemptOutcome{ID: "a1", Commit: CommitNotSent, Result: ResultLocalReject, HTTPStatus: 0}
		require.False(t, CanRetry(CallerChat, o))
	})
	t.Run("reservation reject false", func(t *testing.T) {
		o := AttemptOutcome{ID: "a1", Commit: CommitNotSent, Result: ResultReservationReject, HTTPStatus: 0}
		require.False(t, CanRetry(CallerChat, o))
	})
	t.Run("unknown false", func(t *testing.T) {
		o := base()
		o.Result = ResultUnknown
		require.False(t, CanRetry(CallerChat, o))
		require.Error(t, o.Validate())
	})
	t.Run("WS not_sent after business frame false", func(t *testing.T) {
		o := base()
		o.Commit = CommitNotSent
		o.Result = ResultFailed
		o.HTTPStatus = 0
		o.BusinessFrameSent = true
		require.False(t, CanRetry(CallerResponsesWS, o))
		require.Error(t, o.Validate())
	})
	t.Run("429 using wrong not_sent false", func(t *testing.T) {
		o := base()
		o.Commit = CommitNotSent
		o.Result = ResultFailed
		o.HTTPStatus = 429
		o.Terminal = false
		require.False(t, CanRetry(CallerChat, o))
		require.Error(t, o.Validate())
	})
}
