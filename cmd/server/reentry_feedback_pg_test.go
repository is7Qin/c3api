// SPDX-License-Identifier: AGPL-3.0-or-later

package main

import (
	"context"
	"errors"
	"net"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/credential"
	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/internal/identityfence"
	"github.com/is7qin/c3api/internal/inputmodel"
	"github.com/is7qin/c3api/internal/latch"
	"github.com/is7qin/c3api/internal/repository"
	"github.com/is7qin/c3api/internal/risk"
	"github.com/is7qin/c3api/internal/rule"
	"github.com/is7qin/c3api/internal/rulepersist"
	"github.com/is7qin/c3api/internal/scheduler"
	"github.com/is7qin/c3api/internal/sdkbridge"
	"github.com/is7qin/c3api/internal/service"
	"github.com/is7qin/c3api/pkg/egress"
	"github.com/is7qin/c3api/pkg/egressapi"
	"github.com/is7qin/c3api/pkg/redisx"
)

// Only the dedicated, initially empty Redis may host fixed health and risk
// keys. Stop the workers first; never scan or delete by prefix.
func reentryRedis(t *testing.T, opened *[]scheduler.HealthKey) *redis.Client {
	t.Helper()
	addr := os.Getenv("TEST_REENTRY_REDIS_ADDR")
	if addr == "" {
		t.Skip("requires dedicated empty loopback Redis 8")
	}
	host, port, err := net.SplitHostPort(addr)
	require.True(t, err == nil && net.ParseIP(host).IsLoopback())
	p, err := strconv.ParseUint(port, 10, 16)
	require.True(t, err == nil && p > 0)
	c, err := redisx.Open(redisx.Options{Addr: addr})
	require.True(t, err == nil)
	t.Cleanup(func() { require.NoError(t, redisx.Close(c)) })
	info, err := c.Info(t.Context(), "server", "clients", "keyspace").Result()
	require.True(t, err == nil && strings.Contains(info, "\nredis_version:8.") && strings.Contains(info, "\nconnected_clients:1\r\n"))
	_, dbs, ok := strings.Cut(info, "# Keyspace\r\n")
	require.True(t, ok && strings.TrimSpace(dbs) == "")
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		keys := []string{"c3api:health:epoch", "c3api:health:generation", "c3api:health:active", "c3api:health:tombstone",
			"c3api:risk:v1:expiry", "c3api:risk:v1:details", "c3api:risk:v1:changes", "c3api:risk:v1:deleted", "c3api:risk:v1:meta"}
		for i, key := range *opened {
			keys = append(keys, "c3api:health:record:"+key.String())
			if i == 0 { // ClearAccount targets the old ID only.
				id := strconv.FormatInt(key.AccountID, 10)
				keys = append(keys, "c3api:health:tombstone:"+key.String(), "c3api:health:tombstone:account:"+id)
				require.NoError(t, c.HDel(ctx, "c3api:health:quota", "@"+id).Err())
			}
		}
		require.NoError(t, c.Del(ctx, keys...).Err())
		n, err := c.DBSize(ctx).Result()
		require.NoError(t, err)
		require.Zero(t, n)
	})
	return c
}

func TestReentryFeedbackPG(t *testing.T) {
	for _, priorFailure := range []bool{false, true} {
		t.Run(map[bool]string{false: "threshold", true: "historical_failure"}[priorFailure], func(t *testing.T) {
			ctx := t.Context()
			repos, pool := newOpsPGRepos(t)
			var opened []scheduler.HealthKey
			rdb := reentryRedis(t, &opened)
			health := scheduler.NewRuntimeHealth(rdb, "feedback", nil, nil)
			require.NoError(t, health.Sync(ctx))
			locks, hub := latch.NewLatchStore(), latch.NewHub()
			sink := scheduler.NewLatchSink(health, locks, hub, nil)
			engine := rule.New(rule.Config{}, repos.Rules, nil, sink, rulepersist.NewRulePersistFunc(repos, locks, nil, nil))
			s := scheduler.New(scheduler.Config{SyncInterval: time.Hour, Egress: egress.NewPool(nil)}, repos.Groups, engine, health, nil, locks, hub)
			svc := service.New(service.Deps{Store: repos, Scheduler: s, Invalidate: service.NopInvalidator{}, EmailCodeStore: testEmailCodes})
			group, err := repos.CreateGroup(ctx, &domain.Group{Name: "feedback", Visibility: domain.GroupVisibilityPublic, PriceMultiplier: 10000})
			require.NoError(t, err)
			tpl, err := repos.CreateTemplate(ctx, &domain.Template{Name: "oauth", CredentialType: credential.TypeCodexOAuth, Models: []string{"m"}, ModelMapping: domain.ModelMapping{}, SupportedFormats: []domain.RequestFormat{domain.FormatOpenAIResponses}})
			require.NoError(t, err)
			var exits []int64
			for i := range 2 {
				id, err := repos.CreateProxy(ctx, repository.ProxyCreate{ProxyFields: repository.ProxyFields{
					Name: "line-" + strconv.Itoa(i), Scheme: domain.ProxySchemeHTTP, Host: "127.0.0.1", Port: 3101 + i, Enabled: true}})
				require.NoError(t, err)
				exits = append(exits, id)
			}
			add := func() rule.Event {
				a, _ := reentryImport(t, svc, pool, tpl.ID, group.ID, "feedback", domain.CodexImportConfig{ProxyIDs: &exits})
				acct, err := repos.GetAccountWithTemplate(ctx, a)
				require.NoError(t, err)
				fp, err := identityfence.CandidateFingerprint(acct)
				require.NoError(t, err)
				return rule.Event{AccountID: a, CandidateFingerprint: fp, ExpectedIdentityRevision: acct.IdentityRevision, ExpectedFailureEpoch: acct.FailureEpoch,
					TemplateID: tpl.ID, GroupID: &group.ID, Kind: rule.Kind5xx, HTTPStatus: new(503), OccurredAt: time.Date(2026, 8, 29, 12, 0, 0, 0, time.UTC)}
			}
			old := add()
			for _, r := range []domain.Rule{
				{Name: "pinned", Enabled: true, Priority: 1, When: domain.RuleWhen{Kind: new("network"), AccountID: &old.AccountID}, Then: domain.RuleThen{ResponseCode: new(508)}},
				{Name: "scoped", Enabled: true, Priority: 2, When: domain.RuleWhen{Kind: new("5xx"), GroupID: &group.ID, TemplateID: &tpl.ID, CountFailureGE: new(2), WindowSeconds: new(60)}, Then: domain.RuleThen{FailAccount: true}},
			} {
				require.NoError(t, rule.ValidateWhen(r.When))
				require.NoError(t, rule.ValidateThen(r.Then))
				_, err = repos.Rules.CreateRule(ctx, r)
				require.NoError(t, err)
			}
			require.NoError(t, engine.Reload(ctx))
			require.NoError(t, s.Start(ctx, &scheduler.CompilerSources{}))
			t.Cleanup(func() { require.NoError(t, s.Close(context.Background())) })
			ref := scheduler.RouteRefFor(group.ID, string(domain.FormatOpenAIResponses), "m")
			reentryReserve(t, s, reentryCompile(t, s, ref), old.AccountID)
			probe, err := svc.CreateProbeRule(ctx, service.ProbeRuleInput{Name: "pinned", Enabled: true, Targets: domain.ProbeTargets{Accounts: []int64{old.AccountID}}, Model: "m", Format: domain.FormatOpenAIResponses, Prompt: "hi"})
			require.NoError(t, err)
			require.Empty(t, probe.Summary.Unmatched.Accounts)
			mark := risk.New(repos, rdb, nil)
			require.NoError(t, mark.SavePolicy(ctx, domain.RiskPolicy{Mode: "enforce", TTLHours: 1, Capacity: 10}))
			require.NoError(t, mark.Start(ctx))
			t.Cleanup(func() { require.NoError(t, mark.Close(context.Background())) })
			u, err := repos.CreateUser(ctx, &domain.User{Email: "caller@example.invalid", PasswordHash: "fixture", Role: domain.RoleUser, Status: domain.UserStatusActive, MaxConcurrency: 2})
			require.NoError(t, err)
			key, err := repos.CreateKey(ctx, &domain.Key{UserID: u.ID, GroupID: group.ID, Name: "risk", KeyRaw: "ck-feedback", Status: domain.KeyStatusActive})
			require.NoError(t, err)
			ev := risk.Event{KeyID: key.ID, UserID: u.ID, GroupID: group.ID, AccountID: old.AccountID, Model: "m", Source: "session-id", Session: "local-test"}
			mark.Observe(ev)
			mark.Wake()
			marked := func() bool { now := time.Now(); return mark.Match(ev.KeyID, ev.Session, now, now) }
			waitFlush(t, marked)
			// Force the same conversation hint on the two real projections. A
			// failed primary must divert the old instance but not its successor.
			exit := func(e rule.Event, fail bool) int64 {
				t.Helper()
				p, err := s.NewAttemptPlan(scheduler.AttemptPlanIdentity{RequestID: "feedback"}, ref, scheduler.Execution{Conversation: true}, scheduler.Eligibility{})
				require.NoError(t, err)
				sel, _, err := s.ReserveAttempt(&p)
				require.NoError(t, err)
				defer sel.Handle.Release()
				require.Equal(t, e.AccountID, sel.AccountID)
				require.NoError(t, scheduler.FinalizeEgress(&p, sel, scheduler.EgressHint{Set: true}))
				pin := scheduler.SelectedPin(&p)
				if fail {
					require.True(t, scheduler.NoteProxyFailure(&p, &egressapi.ProxyFailure{Key: pin.Key}, time.Now()))
				}
				return pin.ProxyID
			}
			started := time.Now()
			require.Equal(t, exits[0], exit(old, true))
			require.Equal(t, exits[1], exit(old, false))
			fire := func(e rule.Event) { engine.Enqueue(e); engine.Flush(ctx) }
			fire(old)
			require.Zero(t, engine.MatchedActions())
			if priorFailure {
				fire(old)
				a, err := svc.GetAccount(ctx, old.AccountID)
				require.NoError(t, err)
				require.Equal(t, new(domain.FailureSourceRule), a.FailureSource)
			}
			open := func(e rule.Event) {
				opened = append(opened, scheduler.HealthKey{AccountID: e.AccountID, Quality: "*", Identity: e.CandidateFingerprint, IdentityRevision: e.ExpectedIdentityRevision})
				require.NoError(t, sink.Throttle(e, domain.ThrottleAction{Scope: domain.ThrottleScopeAccount, Mode: domain.ThrottleModeOpen, DurationMs: new(int64(60000))}))
			}
			state := func(e rule.Event) scheduler.HealthState {
				return health.EffectiveState(e.AccountID, "*", e.CandidateFingerprint, e.ExpectedIdentityRevision)
			}
			latched := func(e rule.Event) bool {
				return locks.IsLatched(e.AccountID, e.CandidateFingerprint, e.ExpectedIdentityRevision)
			}
			open(old)
			require.Equal(t, scheduler.StateOPEN, state(old))
			locks.TryAcquire(old.AccountID, old.CandidateFingerprint, old.ExpectedIdentityRevision)
			require.True(t, latched(old))
			require.NoError(t, svc.DeleteAccount(ctx, old.AccountID))
			next := add()
			route := reentryCompile(t, s, ref)
			require.True(t, marked())
			now := time.Now()
			require.False(t, mark.Match(ev.KeyID+1, ev.Session, now, now))
			require.False(t, mark.Match(ev.KeyID, "other", now, now))
			stored, err := svc.GetProbeRule(ctx, probe.Rule.ID)
			require.NoError(t, err)
			require.Equal(t, []int64{old.AccountID}, stored.Rule.Targets.Accounts)
			// Read the durable rule too. Reloading this engine would reset its
			// window and make the cross-account threshold test vacuous.
			rules, err := repos.Rules.ListRules(ctx, new(true))
			require.NoError(t, err)
			var persisted []int64
			for _, r := range rules {
				if r.Name == "pinned" && r.When.AccountID != nil {
					persisted = append(persisted, *r.When.AccountID)
				}
			}
			require.Equal(t, []int64{old.AccountID}, persisted)
			pinned := func(e rule.Event) bool {
				e.Kind = rule.KindNetwork
				e.HTTPStatus = nil
				then, _ := engine.Classify(e)
				return then.ResponseCode != nil && *then.ResponseCode == 508
			}
			require.True(t, pinned(old))
			then, matched := engine.Classify(next)
			require.True(t, matched && then.FailAccount)
			wrong := next
			wrong.GroupID = new(group.ID + 1)
			_, matched = engine.Classify(wrong)
			require.False(t, matched)
			wrong = next
			wrong.TemplateID++
			_, matched = engine.Classify(wrong)
			require.False(t, matched)
			at := old.OccurredAt
			require.NoError(t, repos.SaveState(ctx, domain.ProbeRuleState{AccountID: old.AccountID, IdentityRevision: old.ExpectedIdentityRevision, RuleID: probe.Rule.ID, RuleRevision: probe.Rule.Revision,
				ConsecutiveFailures: 1, ConsecutiveAnswerFailures: 1, NextDueAt: at.Add(time.Hour), ObservedAt: at, ProbedAt: &at, AvailabilityStatus: domain.ProbeConditionStatusTrue, AssertionStatus: domain.ProbeConditionStatusFalse, StatusCode: 200}))
			_, err = repos.RefreshProbeConditions(ctx, []int64{old.AccountID, next.AccountID})
			require.NoError(t, err)
			conditions, err := svc.GetAccountConditions(ctx, next.AccountID)
			require.NoError(t, err)
			var rows int
			require.NoError(t, pool.QueryRow(ctx, `SELECT count(*) FROM probe_rule_state WHERE account_id=$1 AND rule_id=$2 AND consecutive_failures=1`, old.AccountID, probe.Rule.ID).Scan(&rows))
			require.Equal(t, 1, rows)
			before := engine.MatchedActions()
			fire(next)
			cross := engine.MatchedActions() - before
			fire(old) // late old 503: threshold reached on the old key, never on its successor
			sdk := func(e rule.Event) error {
				return sdkbridge.HandleFailure(ctx, sdkbridge.FailureDeps{Store: repos.Accounts, Failer: s, Latch: locks}, sdkbridge.CredentialFailure{AccountID: e.AccountID, SourceRevision: e.ExpectedIdentityRevision, SourceFailureEpoch: e.ExpectedFailureEpoch, Cause: errors.New("fixture terminal")})
			}
			stale := sdk(old)
			rotate := repos.AccountExts.WriteOAuthRotationCAS(ctx, domain.RotationWrite{AccountID: old.AccountID, ExpectedIdentityRevision: old.ExpectedIdentityRevision, ExpectedAccessToken: "fixture", AccessToken: "late", RefreshToken: "late"})
			a, err := svc.GetAccount(ctx, next.AccountID)
			require.NoError(t, err)
			t.Logf("A=%d->%d unmatched=%d ID rule followed=%t cross-threshold actions=%d late old actions=%d failed=%t", old.AccountID, next.AccountID, len(stored.Summary.Unmatched.Accounts), pinned(next), cross, engine.MatchedActions()-before-cross, a.FailedAt != nil)
			require.Zero(t, cross)
			require.Equal(t, before+1, engine.MatchedActions())
			require.Equal(t, []int64{old.AccountID}, stored.Summary.Unmatched.Accounts)
			require.False(t, pinned(next))
			require.Empty(t, conditions.Items)
			require.Empty(t, conditions.Labels)
			if !priorFailure {
				require.ErrorIs(t, stale, sdkbridge.ErrStaleFailureRevision)
			} else {
				require.NoError(t, stale)
			}
			require.ErrorIs(t, rotate, repository.ErrStaleIdentityRevision)
			var unchanged bool
			require.NoError(t, pool.QueryRow(ctx, `SELECT codex_oauth_token=$2 AND codex_oauth_refresh_token=$3 FROM account_exts WHERE account_id=$1`, next.AccountID, "fixture", "refresh").Scan(&unchanged))
			require.True(t, unchanged)
			require.Nil(t, a.FailedAt)
			require.Nil(t, a.FailureSource)
			require.True(t, a.Enabled)
			list, total, err := svc.ListAccounts(ctx, inputmodel.ListQuery{Limit: 10})
			require.NoError(t, err)
			require.EqualValues(t, 1, total)
			require.Len(t, list, 1)
			require.Equal(t, next.AccountID, list[0].ID)
			require.Nil(t, list[0].FailedAt)
			require.Equal(t, scheduler.StateReady, state(next))
			require.False(t, latched(next))
			require.Equal(t, exits[0], exit(next, false))
			require.Less(t, time.Since(started), 5*time.Second, "old exit avoidance must still be active")
			reentryReserve(t, s, route, next.AccountID)
			if priorFailure {
				require.NoError(t, sdk(next))
			} else {
				fire(next)
			}
			open(next)
			locks.TryAcquire(next.AccountID, next.CandidateFingerprint, next.ExpectedIdentityRevision)
			locks.Clear(old.AccountID)
			_, err = health.ClearAccount(ctx, old.AccountID)
			require.NoError(t, err)
			require.True(t, latched(next))
			require.Equal(t, scheduler.StateOPEN, state(next))
			a, err = svc.GetAccount(ctx, next.AccountID)
			require.NoError(t, err)
			require.NotNil(t, a.FailedAt)
			want := domain.FailureSourceRule
			if priorFailure {
				want = domain.FailureSourceSDK
			}
			require.Equal(t, &want, a.FailureSource)
			_, err = s.Select(group.ID, domain.FormatOpenAIResponses, "m")
			require.Error(t, err)
		})
	}
}
