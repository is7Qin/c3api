// SPDX-License-Identifier: AGPL-3.0-or-later
package proxy

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"entgo.io/ent/dialect"
	entsql "entgo.io/ent/dialect/sql"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/internal/repository"
	"github.com/is7qin/c3api/internal/rule"
	"github.com/is7qin/c3api/internal/testsupport/pgtest"
	"github.com/is7qin/c3api/internal/usage"
)

func TestCapacityRetryPG(t *testing.T) {
	testCapacityRetryPG(t, domain.CodexResponsesTransportHTTP)
}

func TestCapacityStreamRetryPG(t *testing.T) {
	testCapacityRetryPG(t, domain.CodexResponsesTransportWS)
}

func testCapacityRetryPG(t *testing.T, transport domain.CodexResponsesTransport) {
	t.Helper()
	ctx := t.Context()
	pool := pgtest.OpenPool(t, pgtest.Clone(t))
	db := stdlib.OpenDBFromPool(pool)
	t.Cleanup(func() { _ = db.Close() })
	repos, err := repository.New(entsql.OpenDB(dialect.Postgres, db), false)
	require.NoError(t, err)
	now := time.Now()
	require.NoError(t, repos.EnsureAllTablePartitions(ctx, now, now.AddDate(0, 0, 1)))

	const completed = `{"type":"response.completed","response":{"id":"rsp_retry","status":"completed","model":"gpt-4o","output":[],"usage":{"input_tokens":3,"output_tokens":5,"total_tokens":8}}}`
	for _, tc := range []struct {
		name          string
		success       int32
		ids, punished []int64
	}{
		{"all refused", 0, []int64{1, 1, 2}, []int64{1, 2}},
		{"A success", 2, []int64{1, 1}, nil},
		{"B success", 3, []int64{1, 1, 2}, []int64{1}},
		{"renamed seed", 2, []int64{1, 2}, []int64{1}},
	} {
		if transport == domain.CodexResponsesTransportWS && tc.name == "renamed seed" {
			continue // a POST-only control for the legacy spill policy
		}
		t.Run(tc.name, func(t *testing.T) {
			var posts atomic.Int32
			var peers []*codexWSUpstream
			var rt http.RoundTripper
			if transport == domain.CodexResponsesTransportWS {
				for i := range tc.ids {
					script := []string{orderedTurn}
					if i == 0 {
						script = []string{t6RespCreated, progressFrame, orderedWarm}
					} else if int32(i+1) == tc.success {
						script = []string{completed}
					}
					peers = append(peers, &codexWSUpstream{frameScript: script})
				}
				rt = capacityPeers(t, false, peers...)
			} else {
				up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if r.Method != http.MethodPost {
						w.WriteHeader(405)
						return
					}
					n := posts.Add(1)
					if n == tc.success {
						w.Header().Set("Content-Type", "text/event-stream")
						_, _ = io.WriteString(w, sseData("", completed))
						return
					}
					if n == 1 {
						w.Header().Set("Retry-After", "1")
					}
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(429)
					_, _ = io.WriteString(w, capacityBody)
				}))
				defer up.Close()
				rt = newProxyOfficialRewriteTransportWithAssert(t, up.URL)
			}
			f := &retryFixture{}
			re := rule.New(rule.Config{}, repos.Rules, nil, &f.health, nil)
			f.setupRetry(t, rt, transport, 2, nil, re)
			// Force a second read: the marker must survive a database round trip,
			// but not a persisted rename with identical actions.
			if tc.name == "renamed seed" {
				rules, err := repos.Rules.ListRules(ctx, new(true))
				require.NoError(t, err)
				for _, r := range rules {
					if r.Name == "seed-429" {
						original := r
						r.Name = "custom"
						require.NoError(t, repos.Rules.UpdateRule(ctx, r))
						t.Cleanup(func() { require.NoError(t, repos.Rules.UpdateRule(ctx, original)) })
						break
					}
				}
			}
			require.NoError(t, re.Reload(ctx))
			_, punitive, seed := re.ClassifyWithDefault429(rule.Event{Kind: rule.Kind429, AccountID: 1, HTTPStatus: new(429)})
			require.True(t, punitive)
			require.Equal(t, tc.name != "renamed seed", seed)
			f.rec = usage.New(usage.UsageConfig{BatchSize: 100, FlushInterval: time.Hour, QuotaFlushInterval: time.Hour}, repos.Usages, nil)
			f.errlog = usage.NewErrLogWorker(usage.ErrLogConfig{QueueSize: 64, FlushInterval: time.Hour}, repos.ErrLogs, nil)
			attempts, err := usage.NewAttemptLogWorker(usage.AttemptLogConfig{}, repos.AttemptLogs, nil)
			require.NoError(t, err)
			f.SetAttemptLogs(attempts)
			f.cfg.BillingCapture = true
			f.bill = &BillingHooks{Resolver: &fakePriceLookup{entries: map[string]*domain.PriceEntry{"gpt-4o": proxyPricing()}}, Balances: reloadBalances(t, map[int64]int64{1: 5000})}
			q, flow := wireObserverHarness(t, f.Proxy)
			w := f.serve(contResponsesReq(retryRequest))
			require.NoError(t, attempts.Close(ctx))
			require.NoError(t, f.errlog.Close(ctx))
			require.NoError(t, f.rec.Close(ctx))
			f.requireReleased(t)
			if transport == domain.CodexResponsesTransportHTTP {
				require.EqualValues(t, len(tc.ids), posts.Load())
			} else {
				for _, peer := range peers {
					require.Len(t, peer.prewarmsSnapshot(), 1)
					require.Len(t, peer.framesSnapshot(), 1)
				}
				require.NotContains(t, w.Body.String(), "resp_t6")
			}
			requireCapacityFlow(t, q, flow, tc.ids)
			requireCapacityHealth(t, f, tc.punished...)
			failures := len(tc.ids)
			if tc.success == 0 {
				require.Equal(t, 429, w.Code)
				require.Equal(t, 1, strings.Count(w.Body.String(), "rate limited"))
			} else {
				failures--
				require.Equal(t, 200, w.Code)
				require.Equal(t, 1, strings.Count(w.Body.String(), "rsp_retry"))
				require.NotContains(t, w.Body.String(), capacityMessage)
			}
			reqID := strings.TrimSuffix(string(flow.snapshot()[0].ID), ":1")
			var ordinals []int16
			var accounts []int64
			var valid bool
			require.NoError(t, pool.QueryRow(ctx, `SELECT array_agg(attempt_ordinal ORDER BY attempt_ordinal),array_agg(account_id ORDER BY attempt_ordinal),
				bool_and(status_code=429 AND outcome='429' AND commit_state IS NOT DISTINCT FROM 'upstream_responded')
				FROM attempt_logs WHERE request_id=$1`, reqID).Scan(&ordinals, &accounts, &valid))
			require.NotEmpty(t, reqID)
			require.True(t, valid)
			require.Equal(t, []int16{1, 2, 3}[:failures], ordinals)
			require.Equal(t, tc.ids[:failures], accounts)
			var usageCount, errCount, cost, raw, tokens int
			winner := tc.ids[len(tc.ids)-1]
			require.NoError(t, pool.QueryRow(ctx, `SELECT count(*),coalesce(sum(cost),0),coalesce(sum(raw_cost),0),coalesce(sum(total_tokens),0),
				coalesce(bool_and((user_id=1 AND key_id=1 AND payer_kind IS NULL AND payer_id IS NULL AND NOT billed AND account_id=$2) IS TRUE),true)
				FROM usage_logs WHERE request_id=$1`, reqID, winner).Scan(&usageCount, &cost, &raw, &tokens, &valid))
			require.True(t, valid)
			require.NoError(t, pool.QueryRow(ctx, `SELECT count(*),coalesce(bool_and((status_code=429 AND attempt_ordinal=3 AND account_id=$2 AND commit_state='upstream_responded') IS TRUE),true)
				FROM err_logs WHERE request_id=$1`, reqID, winner).Scan(&errCount, &valid))
			require.True(t, valid)
			want := [5]int{0, 1, 0, 0, 0}
			if tc.success != 0 {
				want = [5]int{1, 0, 130, 130, 8}
			}
			require.Equal(t, want, [5]int{usageCount, errCount, cost, raw, tokens})
		})
	}
}
