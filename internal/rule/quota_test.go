// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package rule

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/domain"
)

func TestQuotaRuleFloor(t *testing.T) {
	ev := Event{AccountID: 1, TemplateID: 2, GroupID: new(int64(3)), Model: "mapped", Kind: Kind429,
		HTTPStatus: new(429), ErrorMessage: "Rate limit exceeded. Please try again later.", OccurredAt: at(0)}
	sink := newFakeSink(1)
	route := openThrottleMs(900_000)
	route.Scope = domain.ThrottleScopeAccountRoute
	e, _ := newTestEngineWithSink(t, sink, nil,
		domain.Rule{Enabled: true, Priority: 40, When: domain.RuleWhen{
			Kind: new("429"), AccountID: new(int64(1)), TemplateID: new(int64(2)), GroupID: new(int64(3)),
			HTTPStatusIn: []int{429}, ModelIn: []string{"mapped"}, ErrorMessageContainsIn: []string{"Rate limit exceeded"},
		}, Then: domain.RuleThen{Throttle: openThrottleMs(720_000)}},
		domain.Rule{Enabled: true, Priority: 10, When: domain.RuleWhen{Count429GE: new(2)}, Then: domain.RuleThen{Throttle: openThrottle()}},
		domain.Rule{Enabled: true, Priority: 20, Then: domain.RuleThen{Throttle: route}},
		domain.Rule{Enabled: true, Priority: 30, When: domain.RuleWhen{ModelIn: []string{"other"}}, Then: domain.RuleThen{Throttle: openThrottle()}},
	)
	for range cap(e.ch) {
		e.Enqueue(evAt(KindOK, 0))
	}
	require.Equal(t, 12*time.Minute, e.QuotaFloor(ev))
	other := ev
	other.GroupID = new(int64(4))
	require.Zero(t, e.QuotaFloor(other), "no matching group")
	routed := ev
	routed.RouteClassID = "route"
	require.Equal(t, 12*time.Minute, e.QuotaFloor(routed), "incomplete route is inapplicable")
	routed.QualityClassID = "quality"
	require.Zero(t, e.QuotaFloor(routed), "matching route stops lookup without widening its scope")
	require.Zero(t, e.AdmissionDropped())
	require.Zero(t, e.PersistQueued())
	require.Zero(t, sink.countThrottle())

	ordinary := evAt(Kind429, 1)
	e.HandleEvent(t.Context(), ordinary)
	require.Equal(t, 1, e.wm.Snapshot(1, 60, at(1)).t429)
	require.Zero(t, sink.countThrottle())
	e.HandleEvent(t.Context(), evAt(Kind429, 2))
	require.Equal(t, 1, sink.countThrottle(), "only ordinary 429s count towards the threshold")

	retry := domain.ThrottleAction{Scope: domain.ThrottleScopeAccount, Mode: domain.ThrottleModeRetryAfter, UseReset: true}
	explicit := retry
	explicit.DurationMs = new(int64(780_001))
	for _, tc := range []struct {
		name string
		then domain.RuleThen
		want time.Duration
	}{
		{"empty", domain.RuleThen{}, 0},
		{"fail only", domain.RuleThen{FailAccount: true}, 0},
		{"no duration", domain.RuleThen{Throttle: &retry}, 0},
		{"retry_after", domain.RuleThen{Throttle: &explicit}, 13*time.Minute + time.Millisecond},
		{"negative", domain.RuleThen{Throttle: openThrottleMs(-1)}, 0},
		{"overflow", domain.RuleThen{Throttle: openThrottleMs(1 << 44)}, 0},
		{"unknown mode", domain.RuleThen{Throttle: &domain.ThrottleAction{Scope: domain.ThrottleScopeAccount, Mode: "unknown", DurationMs: new(int64(1))}}, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sink := newFakeSink(1)
			e, _ := newTestEngineWithSink(t, sink, nil,
				domain.Rule{Enabled: true, Priority: 20, Then: domain.RuleThen{Throttle: openThrottle()}},
				domain.Rule{Enabled: true, Priority: 10, Then: tc.then},
			)
			require.Equal(t, tc.want, e.QuotaFloor(ev))
			require.Empty(t, e.ch)
			require.Zero(t, e.PersistQueued())
			require.Zero(t, sink.countFail())
			require.Zero(t, sink.countThrottle())
		})
	}
}
