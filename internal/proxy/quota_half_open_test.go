// SPDX-License-Identifier: AGPL-3.0-or-later
package proxy

import (
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/coder/websocket"
	"github.com/openai/openai-go/responses"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"

	"github.com/is7qin/c3api/internal/admission"
	"github.com/is7qin/c3api/internal/credential"
	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/internal/scheduler"
	"github.com/is7qin/c3api/internal/sdkbridge"
	"github.com/is7qin/c3api/pkg/aiclient"
	"github.com/is7qin/c3api/pkg/redisx"
)

func halfOpenHealth(t testing.TB, mr *miniredis.Miniredis) *healthReadback {
	t.Helper()
	c, err := redisx.Open(redisx.Options{Addr: mr.Addr()})
	require.NoError(t, err)
	t.Cleanup(func() { _ = redisx.Close(c) })
	h := scheduler.NewRuntimeHealth(c, "replica", nil, nil)
	require.NoError(t, h.Sync(t.Context()))
	return &healthReadback{h: h, client: c}
}

func halfOpenProxy(t *testing.T, mr *miniredis.Miniredis, url string, tr domain.CodexResponsesTransport, additional ...*domain.Account) (*retryFixture, *healthReadback) {
	t.Helper()
	f, hr, _ := quotaReplica(t, halfOpenHealth(t, mr), newFirstFrameGuardTransport(t, url), tr, codexPATExt(10, "fixture"), additional)
	return f, hr
}

// Seed with the normal dispatch fence and real Lua transition. Move Redis TIME
// to the boundary before entering the handler; no process clock changes.
func suspendForReview(t *testing.T, mr *miniredis.Miniredis, f *retryFixture) time.Time {
	t.Helper()
	now := time.Now().Truncate(time.Millisecond)
	mr.SetTime(now.Add(-10 * time.Minute))
	sel, _ := f.hold(t, domain.FormatOpenAIResponses)
	f.sched.ReportQuota(t.Context(), sel, scheduler.QuotaSource(sel), 10, "usage_limit_reached", time.Time{})
	sel.Handle.Release()
	mr.SetTime(now)
	return now
}

// Read the durable state, not the generation seen by either proxy's local sweep.
func reviewRecord(t *testing.T, h *healthReadback) (stage, until, next int64) {
	t.Helper()
	rows, err := h.client.HGetAll(t.Context(), "c3api:health:quota").Result()
	require.NoError(t, err)
	for key, raw := range rows {
		if !strings.HasPrefix(key, "10:*") {
			continue
		}
		fields := strings.Split(raw, ":")
		require.Len(t, fields, 13)
		for i, val := range map[int]*int64{5: &stage, 11: &until, 12: &next} {
			*val, err = strconv.ParseInt(fields[i], 10, 64)
			require.NoError(t, err)
		}
		return
	}
	t.Fatal("missing durable quota row")
	return
}

func TestQuotaIncidentMatrix(t *testing.T) {
	const prefix = "event: response.created\ndata: " + convCodexRespCreated + "\n\n"
	const delta = "event: response.output_text.delta\ndata: " + convCodexRespDelta + "\n\n"
	const failed = "event: error\ndata: " + codexWSQuotaNoStatusFrame + "\n\n"
	empty429 := []domain.Rule{
		{Name: "empty", Priority: 1, Enabled: true, When: domain.RuleWhen{Kind: new("429")}},
		{Name: "later", Priority: 2, Enabled: true, When: domain.RuleWhen{Kind: new("429"), WindowSeconds: new(60), Count429GE: new(2)}, Then: domain.RuleThen{FailAccount: true}},
	}
	for _, tc := range []struct {
		name, script string
		rules        []domain.Rule
		status       int
	}{
		{"seed_control", prefix + failed, nil, 429},
		{"empty_429_prelude", prefix + failed, empty429, 429},
		{"empty_429_after_delta", prefix + delta + failed, empty429, 200},
	} {
		t.Run(tc.name, func(t *testing.T) {
			up, calls := newCodexRawSSESequenceUpstream(t, tc.script)
			mr := miniredis.RunT(t)
			start := time.Now().Truncate(time.Millisecond)
			mr.SetTime(start)
			var usageCalls atomic.Int32
			replica := func() *quotaBenchFixture {
				return newQuotaBenchFixture(t, mr, quotaLoopback(t, up.URL, &usageCalls), siwcGuardExt(10, "fixture-at", "fixture-rt"), nil, tc.rules...)
			}
			a, b := replica(), replica()
			const other = `{"model":"gpt-4o-mini","stream":true,"input":"hi"}`
			pick, err := b.sched.Select(10, domain.FormatOpenAIResponses, "gpt-4o-mini")
			require.NoError(t, err, "the other model must be routable before suspension")
			pick.Handle.Release()

			first := a.serve(contResponsesReq(siwcGuardPayload))
			require.Equal(t, 1, calls.callsN())
			require.Equal(t, tc.status, first.Code)
			require.Empty(t, first.Header().Values("Retry-After"))
			require.NotContains(t, first.Body.String(), inbandQuotaMsg)
			require.Contains(t, first.Body.String(), "Rate limit exceeded. Please try again later.")
			if tc.status == 200 {
				require.Contains(t, first.Body.String(), "Hello")
			}
			require.Positive(t, a.cmds.n.Load(), "the refusal must write before any health sweep")
			require.Empty(t, b.hr.h.View(), "the second replica has not swept yet")
			a.hr.requireQuota(t, 10, 1)
			b.hr.requireQuota(t, 10, 1)
			require.Equal(t, a.hr.h.View(), b.hr.h.View())
			for _, row := range b.hr.h.View() {
				require.Equal(t, start.Add(10*time.Minute).UnixMilli(), row.ExpiresAt)
			}
			b.cmds.n.Store(0)
			second := b.serve(contResponsesReq(other))
			require.Equal(t, 429, second.Code)
			require.Equal(t, "1", second.Header().Get("Retry-After"))
			require.Equal(t, 1, calls.callsN())
			b.requireNoQuotaWork(t)
			a.requireNoAsyncWork(t)
			require.Zero(t, usageCalls.Load())
			u, e := drainSurface(t, a.Proxy, &a.logs, &a.errs)
			require.Len(t, e, 1)
			require.Equal(t, domain.Err429, e[0].ErrorType)
			require.Equal(t, domain.ResponsesQuotaMessage, *e[0].ErrorMessage)
			if tc.status == 200 {
				require.Len(t, u, 1)
				require.Equal(t, e[0].RequestID, u[0].RequestID)
				require.Equal(t, domain.ResponsesQuotaMessage, *u[0].ErrorMessage)
			} else {
				require.Empty(t, u)
			}
			u, e = drainSurface(t, b.Proxy, &b.logs, &b.errs)
			require.Empty(t, u)
			require.Len(t, e, 1)
			require.Equal(t, domain.ErrNoAccount, e[0].ErrorType)
			require.Nil(t, e[0].AttemptOrdinal)
		})
	}

	t.Run("late_refusals_and_recovery", func(t *testing.T) {
		// Freeze Redis relative to ingress, as in suspendForReview. The peer
		// already has all 150 generations in flight when the first refusal lands.
		const late = 150
		mr := miniredis.RunT(t)
		due := time.Now().Truncate(time.Millisecond)
		mr.SetTime(due.Add(-10 * time.Minute))
		up, calls := newCodexRawSSESequenceUpstream(t, prefix+failed, quotaSuccessSSE(1), prefix+failed)
		var usageCalls atomic.Int32
		loopback := quotaLoopback(t, up.URL, &usageCalls)
		a := newQuotaBenchFixture(t, mr, loopback, siwcGuardExt(10, "fixture-at", "fixture-rt"), nil, empty429...)
		entered, release := make(chan struct{}, late), make(chan struct{})
		rt := roundTripperFuncProxy(func(r *http.Request) (*http.Response, error) {
			if r.Method != http.MethodPost || r.URL.String() != siwcPlatformResponsesURL {
				return loopback.RoundTrip(r)
			}
			defer r.Body.Close()
			entered <- struct{}{}
			select {
			case <-release:
				return &http.Response{Request: r, StatusCode: 429, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(codexWSQuotaNoStatusFrame))}, nil
			case <-r.Context().Done():
				return nil, r.Context().Err()
			}
		})
		b := newQuotaBenchFixture(t, mr, rt, siwcGuardExt(10, "fixture-at", "fixture-rt"), nil, empty429...)
		b.accounts[0].MaxConcurrency = late
		b.reload(t)
		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		var requests sync.WaitGroup
		defer func() { cancel(); requests.Wait() }()
		results := make(chan *httptest.ResponseRecorder, late)
		// Serialize only admission: a lost slot CAS isn't a quota refusal.
		// The single release below makes all 150 upstream errors concurrent.
		for range late {
			requests.Go(func() { results <- b.serve(contResponsesReq(siwcGuardPayload).WithContext(ctx)) })
			select {
			case <-entered:
			case w := <-results:
				t.Fatalf("request ended before release: %d %s", w.Code, w.Body.String())
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
		}
		require.Equal(t, 429, a.serve(contResponsesReq(siwcGuardPayload)).Code)
		stage, _, next := reviewRecord(t, a.hr)
		require.EqualValues(t, 1, stage)
		require.Equal(t, due.UnixMilli(), next)
		mr.SetTime(due.Add(-5 * time.Minute))
		require.Zero(t, b.cmds.n.Load())
		close(release)
		for range late {
			w := <-results
			require.Equal(t, 429, w.Code)
			require.Contains(t, w.Body.String(), domain.ResponsesQuotaMessage)
		}
		require.Empty(t, entered, "a refused generation must not be replayed")
		require.Positive(t, b.cmds.n.Load(), "a stale peer must actually submit a refusal")
		require.NoError(t, b.hr.h.Sync(ctx))
		b.sched.RetryPendingQuota(ctx)
		stage, until, next := reviewRecord(t, b.hr)
		require.EqualValues(t, 1, stage)
		require.Zero(t, until)
		require.Equal(t, due.UnixMilli(), next, "late reports must neither slide the deadline nor advance the stage")
		require.Equal(t, 1, calls.callsN())
		u, e := drainSurface(t, b.Proxy, &b.logs, &b.errs)
		require.Empty(t, u)
		require.Len(t, e, late)
		b.requireReleased(t)

		mr.SetTime(due)
		review := a.serve(contResponsesReq(siwcGuardPayload))
		require.Equal(t, 200, review.Code, review.Body.String())
		require.Contains(t, review.Body.String(), `"type":"response.completed"`)
		require.Empty(t, b.hr.statesFor(t, 10))
		restart := due.Add(time.Minute)
		mr.SetTime(restart)
		require.Equal(t, 429, a.serve(contResponsesReq(siwcGuardPayload)).Code)
		require.Equal(t, 3, calls.callsN())
		stage, until, next = reviewRecord(t, a.hr)
		require.EqualValues(t, 1, stage)
		require.Zero(t, until)
		require.Equal(t, 10*time.Minute, time.UnixMilli(next).Sub(restart))
		a.requireNoAsyncWork(t)
		b.requireNoAsyncWork(t)
		require.Zero(t, usageCalls.Load())
		u, e = drainSurface(t, a.Proxy, &a.logs, &a.errs)
		require.Len(t, u, 1)
		require.Len(t, e, 2)
	})
}

func TestQuotaHalfOpenRace(t *testing.T) {
	var calls atomic.Int32
	entered, release := make(chan struct{}), make(chan struct{})
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) == 1 {
			close(entered)
			select {
			case <-release:
			case <-r.Context().Done():
				return
			}
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte(sseData("", t6RespDone)))
	}))
	t.Cleanup(up.Close)
	mr := miniredis.RunT(t)
	a, ha := halfOpenProxy(t, mr, up.URL, "http")
	now := suspendForReview(t, mr, a)
	b, hb := halfOpenProxy(t, mr, up.URL, "http")
	stage, until, next := reviewRecord(t, ha)
	require.EqualValues(t, 1, stage)
	require.Zero(t, until)
	require.Equal(t, now.UnixMilli(), next)
	require.Zero(t, calls.Load())
	req := contResponsesReq(`{"model":"gpt-4o","input":[{"role":"assistant","content":"old"},{"role":"user","content":"new"}],"stream":true}`)
	req.Header.Set("Session-Id", "fixture")
	winner := make(chan *httptest.ResponseRecorder, 1)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	go func() { winner <- a.serve(req.WithContext(ctx)) }()
	select {
	case <-entered:
	case w := <-winner:
		t.Fatalf("due generation rejected before dispatch: %d %s", w.Code, w.Body.String())
	case <-ctx.Done():
		t.Fatal("no dispatch")
	}
	stage, until, next = reviewRecord(t, hb)
	require.EqualValues(t, 1, stage)
	require.Positive(t, until)
	require.Equal(t, until+600000, next)
	b.waiting = admission.New(2)
	b.cfg.ConcurrencyWaitTimeout = time.Hour
	var claims atomic.Int32
	hb.client.AddHook(&filesAfterEval{after: func() error { claims.Add(1); return nil }})
	w := b.serve(contResponsesReq(retryRequest).WithContext(ctx))
	close(release)
	require.EqualValues(t, 1, claims.Load(), "one losing CAS, never poll for another")
	require.Zero(t, b.admission.account.Load())
	require.Equal(t, 429, w.Code)
	require.Equal(t, "1", w.Header().Get("Retry-After"))
	require.Empty(t, b.attempts.snapshot())
	u, e := drainSurface(t, b.Proxy, &b.logs, &b.errs)
	require.Empty(t, u)
	require.Len(t, e, 1)
	require.Equal(t, domain.ErrNoAccount, e[0].ErrorType)
	require.Nil(t, e[0].AttemptOrdinal)
	require.Equal(t, 200, (<-winner).Code)
	require.EqualValues(t, 1, calls.Load())
	require.Empty(t, hb.statesFor(t, 10))
	require.Empty(t, ha.statesFor(t, 10))
	a.drain(t, 0, 200)
	requireNoAccount(t, b.Proxy, "health")
	ri, ok := b.sched.Runtime(10)
	require.True(t, ok)
	require.Zero(t, ri.Concurrency)
}

func TestQuotaHalfOpenEligibility(t *testing.T) {
	up, calls := newCodexHTTPUpstream(t, codexHTTPStep{status: 200, events: []string{t6RespItemEv, t6RespDone}})
	mr := miniredis.RunT(t)
	f, hr := halfOpenProxy(t, mr, up.URL, "http")
	now := suspendForReview(t, mr, f)
	for _, fields := range []string{
		`"input":"a","previous_response_id":"old"`, `"input":"a","generate":false`,
		`"input":[]`, `"input":null`, `"input":[{}]`, `"input":[{"type":"function_call_output","output":"result"}]`,
		`"input":[{"role":"user","content":[{"type":"input_text","text":"file"},{"type":"input_file","file_id":"file-A"}]}]`,
	} {
		w := f.serve(contResponsesReq(`{"model":"gpt-4o",` + fields + `}`))
		require.Equal(t, 429, w.Code, "fields=%s", fields)
		require.Equal(t, "1", w.Header().Get("Retry-After"))
	}
	f.bill = riskHooks(t)
	f.bill.Resolver = fixedToolPrices{}
	w := f.serve(contResponsesReq(retryRequest))
	require.Equal(t, 402, w.Code)
	f.bill = nil
	f.key("ck-1", 1, domain.ProtocolConvertChatToResp)
	chat := func(messages string) *httptest.ResponseRecorder {
		r := httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader(`{"model":"gpt-4o","messages":`+messages+`}`))
		r.Header.Set("Authorization", "Bearer ck-1")
		return f.serve(r)
	}
	require.Equal(t, 429, chat(`[{"role":"tool","tool_call_id":"tc","content":"ok"}]`).Code)
	require.Zero(t, calls.callsN())
	stage, until, next := reviewRecord(t, hr)
	require.EqualValues(t, 1, stage)
	require.Zero(t, until)
	require.Equal(t, now.UnixMilli(), next)
	require.Empty(t, f.attempts.snapshot())
	w = chat(`[{"role":"user","content":"explain the field file_id"}]`)
	require.Equal(t, 200, w.Code, w.Body.String())
	require.Equal(t, 1, calls.callsN())
	require.Empty(t, hr.statesFor(t, 10))
}

func TestQuotaHalfOpenLocalValidation(t *testing.T) {
	for _, lane := range []string{"http", "http-ws", "native", "backend"} {
		t.Run(lane, func(t *testing.T) {
			tr := domain.CodexResponsesTransportHTTP
			ext := siwcGuardExt(10, "fixture-at", "fixture-rt")
			var up *httptest.Server
			var calls func() int
			if lane == "native" || lane == "http-ws" {
				srv, ws := newCodexWSScriptUpstream(t, responsesWSCompletedFrame)
				up, calls = srv, ws.upgradesN
				if lane == "http-ws" {
					tr = domain.CodexResponsesTransportWS
				}
			} else {
				srv, httpCalls := newCodexHTTPUpstream(t, codexHTTPStep{status: 200, events: []string{t6RespDone}})
				up, calls = srv, httpCalls.callsN
			}
			// Both histories end with a genuine new turn. Only the orphan search
			// output is invalid; SIWC projects the agent and shell history.
			invalid := `"input":[{"type":"tool_search_output","execution":"client","call_id":"orphan","tools":[]},{"role":"user","content":"next"}]`
			valid := `"input":[{"type":"agent_message","encrypted_content":"private"},{"type":"local_shell_call"},{"role":"user","content":"next"}]`
			if lane == "backend" {
				ext = codexPATExt(10, "fixture")
				invalid = `"input":"next","text":{"format":{"type":"unsupported"}}`
				valid = `"input":"next"`
			}
			mr := miniredis.RunT(t)
			f, hr, _ := quotaReplica(t, halfOpenHealth(t, mr), newFirstFrameGuardTransport(t, up.URL), tr, ext, nil)
			now := suspendForReview(t, mr, f)
			var evals atomic.Int32
			hr.client.AddHook(&filesAfterEval{after: func() error { evals.Add(1); return nil }})
			send := func(fields string) string {
				if lane == "native" {
					c, done := f.openWS(t, `{"type":"response.create","model":"gpt-4o",`+fields+`}`)
					frame := readResponsesWSFrame(t, c)
					_ = c.Close(websocket.StatusNormalClosure, "")
					waitAdmissionWSDone(t, done)
					return string(frame)
				}
				w := f.serve(contResponsesReq(`{"model":"gpt-4o","stream":true,` + fields + `}`))
				return w.Body.String()
			}
			before := sdkbridge.ShapeStatsSnapshot()
			wire := send(invalid)
			require.Equal(t, before, sdkbridge.ShapeStatsSnapshot(), "due validation is read-only")
			require.Empty(t, f.attempts.snapshot())
			require.Zero(t, calls())
			require.Zero(t, evals.Load(), "local shape rejection must not claim a lease: %s", wire)
			require.Contains(t, wire, "no available account")
			stage, until, next := reviewRecord(t, hr)
			require.EqualValues(t, 1, stage)
			require.Zero(t, until)
			require.Equal(t, now.UnixMilli(), next)
			require.Contains(t, send(valid), "response.completed")
			require.Equal(t, 1, calls())
			if lane != "backend" {
				after := sdkbridge.ShapeStatsSnapshot()
				require.Equal(t, before.ShapeSIWCAgentHistoryLosses+1, after.ShapeSIWCAgentHistoryLosses)
				require.Equal(t, before.ShapeSIWCShellHistoryLosses+1, after.ShapeSIWCShellHistoryLosses)
			}
			require.Empty(t, hr.statesFor(t, 10))
			requireNoAccount(t, f.Proxy, "health")
			require.Zero(t, f.Inflight())
		})
	}
}

func TestQuotaHalfOpenHandoff(t *testing.T) {
	for _, scenario := range []string{"revoked", "cancel", "disabled", "replaced", "lost ack", "eligible tail", "ineligible tail", "real failure", "recovery"} {
		t.Run(scenario, func(t *testing.T) {
			step := codexHTTPStep{status: 200, events: []string{t6RespDone}}
			if scenario == "real failure" {
				step = codexHTTPStep{status: 429, body: codexWSQuotaNoStatusFrame}
			}
			up, calls := newCodexHTTPUpstream(t, step)
			mr := miniredis.RunT(t)
			ext := codexPATExt(11, "fixture-2")
			other := &domain.Account{ID: 11, TemplateID: 2, Enabled: true, IdentityRevision: 1, LifecycleRevision: 1, FailureEpoch: 1, MaxConcurrency: 1, Ext: ext,
				Template: &domain.Template{ID: 2, Name: "other", CredentialType: ext.CredentialType, CodexResponsesTransport: "http", Models: []string{"gpt-4o"}, SupportedFormats: []domain.RequestFormat{domain.FormatOpenAIResponses}}}
			f, hr := halfOpenProxy(t, mr, up.URL, "http", other)
			pinWSRoute(f.Proxy, 10)
			suspendForReview(t, mr, f)
			_, flow := wireObserverHarness(t, f.Proxy)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			req := retryRequest
			switch scenario {
			case "eligible tail", "ineligible tail":
				pinWSRoute(f.Proxy, 10, 11)
				f.cfg.FailoverAttempts = 1
				if scenario == "ineligible tail" {
					req = `{"model":"gpt-4o","input":[{"type":"function_call_output","call_id":"call","output":"result"}],"stream":true}`
				}
			case "real failure":
				pinWSRoute(f.Proxy, 11, 10) // the retry cannot review a due account
			}
			var evals atomic.Int32
			hr.client.AddHook(&filesAfterEval{after: func() error {
				if evals.Add(1) != 1 {
					return nil
				}
				switch scenario {
				case "revoked":
					f.auth.Delete("ck-1")
				case "cancel":
					cancel()
				case "disabled":
					f.sched.FailAccount(10)
				case "replaced":
					f.accounts[0].IdentityRevision++
					f.reload(t)
				case "eligible tail", "lost ack":
					return context.DeadlineExceeded
				case "recovery":
					_, err := hr.h.ClearAccount(t.Context(), 10)
					return err
				}
				return nil
			}})
			w := f.serve(contResponsesReq(req).WithContext(ctx))
			for _, id := range []int64{10, 11} {
				if info, ok := f.sched.Runtime(id); ok {
					require.Zero(t, info.Concurrency)
				}
			}
			require.Zero(t, f.Inflight())
			switch scenario {
			case "eligible tail", "ineligible tail", "real failure":
				require.Equal(t, 1, calls.callsN(), w.Body.String())
				rows := flow.snapshot()
				require.Len(t, rows, 1)
				require.EqualValues(t, 11, rows[0].AccountID)
				require.Equal(t, uint8(1), rows[0].Ordinal)
				if scenario == "real failure" {
					require.Equal(t, 429, w.Code)
					require.Contains(t, w.Body.String(), domain.ResponsesQuotaMessage)
					require.Empty(t, w.Header().Get("Retry-After"))
				} else {
					require.Equal(t, 200, w.Code, w.Body.String())
					require.Empty(t, f.attempts.snapshot())
				}
				if scenario == "ineligible tail" {
					require.Zero(t, evals.Load())
				} else {
					require.EqualValues(t, 1, evals.Load())
				}
			default:
				require.Positive(t, evals.Load())
				require.Zero(t, calls.callsN())
				require.Empty(t, f.attempts.snapshot())
				require.Empty(t, flow.snapshot())
				if scenario == "revoked" {
					require.Equal(t, 401, w.Code)
				}
				if scenario == "cancel" {
					require.Empty(t, w.Body.String())
				}
				if scenario == "recovery" {
					require.Empty(t, hr.statesFor(t, 10))
				}
			}
		})
	}
}

func TestQuotaHalfOpenConversionFallback(t *testing.T) {
	mr := miniredis.RunT(t)
	tpl := &domain.Template{ID: 2, Name: "chat", CredentialType: credential.TypeAPIKey, BaseURL: "https://fixture.invalid", SupportedFormats: []domain.RequestFormat{domain.FormatOpenAIChat}, Models: []string{"gpt-4o"}}
	chat := contAcc(11, tpl, "fixture", tpl.BaseURL)
	var paths []string
	var sent []byte
	rt := roundTripperFuncProxy(func(r *http.Request) (*http.Response, error) {
		paths = append(paths, r.URL.Path)
		sent = readFakeUpstreamBody(r)
		return &http.Response{Request: r, StatusCode: 200, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(`{"model":"gpt-4o","choices":[{"index":0,"message":{"role":"assistant","content":"test"},"finish_reason":"stop"}],"usage":{"prompt_tokens":1,"completion_tokens":2}}`))}, nil
	})
	f, hr, _ := quotaReplica(t, halfOpenHealth(t, mr), rt, "http", codexPATExt(10, "fixture"), []*domain.Account{chat})
	f.clients = aiclient.NewFactory(&http.Client{Transport: rt}, aiclient.Config{UpstreamTimeout: time.Second})
	f.cfg.FailoverAttempts = 1
	f.key("ck-1", 1, domain.ProtocolConvertRespToChat)
	suspendForReview(t, mr, f)
	hr.client.AddHook(&filesAfterEval{after: func() error { return context.DeadlineExceeded }})
	_, flow := wireObserverHarness(t, f.Proxy)
	w := f.serve(contResponsesReq(`{"model":"gpt-4o","input":"new"}`))
	require.Equal(t, 200, w.Code, w.Body.String())
	require.Equal(t, []string{"/v1/chat/completions"}, paths)
	require.True(t, gjson.GetBytes(sent, "messages").IsArray())
	rows := flow.snapshot()
	require.Len(t, rows, 1)
	require.EqualValues(t, 11, rows[0].AccountID)
	require.Equal(t, uint8(1), rows[0].Ordinal)
	f.drain(t, 0, 200)
}

func TestQuotaHalfOpenHTTPBudget(t *testing.T) {
	for _, mode := range []string{"aggregate", "stream", "parent"} {
		t.Run(mode, func(t *testing.T) {
			mr := miniredis.RunT(t)
			var deadline, receipt time.Time
			w := &reviewWriteDeadline{ResponseRecorder: httptest.NewRecorder()}
			rt := roundTripperFuncProxy(func(r *http.Request) (*http.Response, error) {
				_ = r.Body.Close()
				require.Zero(t, w.current, "an upstream POST must not own the downstream deadline")
				deadline, _ = r.Context().Deadline()
				body := quotaCloseBody{strings.NewReader(sseData("", t6RespDone)), func() {
					require.Zero(t, w.current, "no downstream guard during upstream Close")
				}}
				return &http.Response{Request: r, StatusCode: 200, Header: http.Header{}, Body: body}, nil
			})
			f, hr, _ := quotaReplica(t, halfOpenHealth(t, mr), rt, "http", codexPATExt(10, "fixture"), nil)
			suspendForReview(t, mr, f)
			hr.client.AddHook(&filesAfterEval{after: func() error {
				if receipt.IsZero() {
					receipt = time.Now()
				}
				return nil
			}})
			req, budget := retryRequest, f.cfg.UpstreamStreamTimeout
			if mode == "aggregate" {
				req, budget = `{"model":"gpt-4o","input":"new"}`, f.cfg.UpstreamTimeout
			}
			parent := time.Now().Add(time.Minute)
			if mode == "parent" {
				parent = time.Now().Add(3 * time.Second)
			}
			ctx, cancel := context.WithDeadline(t.Context(), parent)
			defer cancel()
			before := time.Now()
			f.HandleResponses(w, contResponsesReq(req).WithContext(ctx))
			require.Equal(t, 200, w.Code, w.Body.String())
			require.Equal(t, deadline, w.onWrite, "the same absolute review deadline must protect downstream delivery")
			require.Equal(t, deadline, w.onFlush)
			if mode == "aggregate" {
				require.Equal(t, deadline, w.onHeader)
			}
			require.Zero(t, w.current)
			if mode == "parent" {
				require.True(t, deadline.Equal(parent))
			} else {
				require.False(t, deadline.Before(before.Add(budget)))
				require.False(t, deadline.After(receipt.Add(budget)), "CAS latency is part of dispatch budget")
			}
			require.NoError(t, ctx.Err())
			require.Empty(t, hr.statesFor(t, 10))
		})
	}
}

type reviewWriteDeadline struct {
	*httptest.ResponseRecorder
	current, onHeader, onWrite, onFlush time.Time
}

func (w *reviewWriteDeadline) SetWriteDeadline(d time.Time) error { w.current = d; return nil }
func (w *reviewWriteDeadline) WriteHeader(code int) {
	w.onHeader = w.current
	w.ResponseRecorder.WriteHeader(code)
}
func (w *reviewWriteDeadline) FlushError() error {
	w.onFlush = w.current
	w.Flush()
	return nil
}
func (w *reviewWriteDeadline) Write(p []byte) (int, error) {
	w.onWrite = w.current
	return w.ResponseRecorder.Write(p)
}

func TestQuotaHalfOpenDeadlineHandoff(t *testing.T) {
	for _, stream := range []bool{false, true} {
		t.Run("stream="+strconv.FormatBool(stream), func(t *testing.T) {
			mr := miniredis.RunT(t)
			up, calls := newCodexHTTPUpstream(t, codexHTTPStep{status: 503}, codexHTTPStep{status: 200, events: []string{t6RespDone}})
			ext := codexPATExt(11, "fixture-2")
			other := &domain.Account{ID: 11, TemplateID: 2, Enabled: true, IdentityRevision: 1, LifecycleRevision: 1, FailureEpoch: 1, MaxConcurrency: 1, Ext: ext,
				Template: &domain.Template{ID: 2, Name: "other", CredentialType: ext.CredentialType, CodexResponsesTransport: "http", Models: []string{"gpt-4o"}, SupportedFormats: []domain.RequestFormat{domain.FormatOpenAIResponses}}}
			f, hr := halfOpenProxy(t, mr, up.URL, "http", other)
			pinWSRoute(f.Proxy, 10)
			suspendForReview(t, mr, f)
			pinWSRoute(f.Proxy, 10, 11)
			w := &reviewWriteDeadline{ResponseRecorder: httptest.NewRecorder()}
			f.HandleResponses(w, contResponsesReq(`{"model":"gpt-4o","input":"new","stream":`+strconv.FormatBool(stream)+`}`))
			require.Equal(t, 2, calls.callsN(), w.Body.String())
			require.Equal(t, 200, w.Code)
			require.NotEmpty(t, w.Body.String())
			require.True(t, w.onWrite.IsZero(), "an ordinary retry must not inherit the review write deadline")
			stage, until, _ := reviewRecord(t, hr)
			require.EqualValues(t, 1, stage)
			require.Zero(t, until)
		})
	}
}

func TestQuotaHalfOpenNoWait(t *testing.T) {
	up, calls := newCodexHTTPUpstream(t, codexHTTPStep{status: 200, events: []string{t6RespDone}})
	mr := miniredis.RunT(t)
	f, hr := halfOpenProxy(t, mr, up.URL, "http")
	f.waiting = admission.New(2)
	f.cfg.ConcurrencyWaitTimeout = time.Minute
	now := time.Now().Truncate(time.Millisecond)
	mr.SetTime(now.Add(-10 * time.Minute))
	busy, _ := f.hold(t, domain.FormatOpenAIResponses)
	f.sched.ReportQuota(t.Context(), busy, scheduler.QuotaSource(busy), 10, "usage_limit_reached", time.Time{})
	mr.SetTime(now)
	hook := &contHook{}
	hr.client.AddHook(hook)
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	w := f.serve(contResponsesReq(retryRequest).WithContext(ctx))
	require.Equal(t, 429, w.Code)
	require.Equal(t, "1", w.Header().Get("Retry-After"))
	require.Zero(t, f.admission.account.Load())
	busy.Handle.Release()
	// Waiting and a slow request body do not replace the original ingress.
	r := contResponsesReq(retryRequest)
	rm := &reqMeta{format: domain.FormatOpenAIResponses, meta: projectKey(activeKey(1, 1, 10))}
	in := f.firstRoute(ctx, r, rm, "early", "gpt-4o", 128)
	in.entered = now.Add(-time.Millisecond)
	for _, restricted := range []string{"early", "files", "non-generation"} {
		if restricted == "files" {
			in.entered = now
			in.media.files = []string{"owned"}
		}
		if restricted == "non-generation" {
			in.media.files = nil
			in.nonInference = true
		}
		d := f.admitFirst(&in)
		require.Nil(t, d.sel, restricted)
		require.Error(t, d.err)
	}
	require.Zero(t, hook.n.Load())
	require.Zero(t, calls.callsN())
	require.Empty(t, f.attempts.snapshot())
	_, err := hr.h.ClearAccount(ctx, 10)
	require.NoError(t, err)
	hook.n.Store(0)
	require.Equal(t, 200, f.serve(contResponsesReq(retryRequest)).Code)
	require.Zero(t, hook.n.Load(), "an ordinary successful Codex dispatch never contacts quota Redis")
}

func TestQuotaHalfOpenUpgrade(t *testing.T) {
	for _, phase := range []string{"prewarm", "upgrade", "native", "incomplete", "wrong status", "rejected warmup"} {
		t.Run(phase, func(t *testing.T) {
			up, ws := newCodexWSScriptUpstream(t, codexWSQuotaNoStatusFrame)
			if phase == "prewarm" {
				ws.prewarmScript = []string{codexWSQuotaNoStatusFrame}
			}
			var uncertain string
			switch phase {
			case "incomplete":
				uncertain = respTermIncomplete
			case "wrong status":
				uncertain = `{"type":"response.completed","response":{"id":"r","status":"incomplete"}}`
			}
			if uncertain != "" {
				up, ws = newCodexWSScriptUpstream(t, uncertain)
			}
			var calls *codexHTTPUpstream
			if phase == "upgrade" {
				up, calls = newCodexHTTPUpstream(t, codexHTTPStep{status: 426, body: codexWSQuotaNoStatusFrame})
			}
			mr := miniredis.RunT(t)
			f, hr := halfOpenProxy(t, mr, up.URL, "ws")
			if phase == "native" {
				f.accounts[0].Ext = siwcGuardExt(10, "at", "rt")
				f.accounts[0].Template.CredentialType = f.accounts[0].Ext.CredentialType
				f.reload(t)
			}
			now := suspendForReview(t, mr, f)
			if phase == "prewarm" {
				w := f.serve(contResponsesReq(retryRequest))
				require.Equal(t, 429, w.Code)
				require.Len(t, ws.prewarmsSnapshot(), 1)
				require.Empty(t, ws.framesSnapshot())
			} else {
				first := wsRoundCreate
				if phase == "rejected warmup" {
					first = `{"type":"response.create","model":"gpt-4o","input":"test","generate":false}`
				}
				c, done := f.openWS(t, first)
				if uncertain != "" || phase == "rejected warmup" {
					wire := readResponsesWSFrame(t, c)
					if uncertain != "" {
						require.JSONEq(t, uncertain, string(wire))
					} else {
						require.Contains(t, string(wire), "no available account")
						require.Zero(t, ws.upgradesN())
					}
					_ = c.Close(websocket.StatusNormalClosure, "")
					waitAdmissionWSDone(t, done)
				} else {
					readQuotaWS(t, c, done)
				}
				if phase == "upgrade" {
					require.Equal(t, 1, calls.callsN())
				}
			}
			stage, until, next := reviewRecord(t, hr)
			require.Zero(t, until)
			if uncertain != "" {
				require.EqualValues(t, 1, stage)
				require.Equal(t, now.Add(10*time.Minute).UnixMilli(), next)
			} else if phase == "rejected warmup" {
				require.EqualValues(t, 1, stage)
				require.Equal(t, now.UnixMilli(), next)
			} else {
				require.EqualValues(t, 2, stage)
				require.Equal(t, now.Add(5*time.Hour).UnixMilli(), next)
			}
		})
	}
}

func openHalfWS(t *testing.T, f *retryFixture, peers <-chan *websocket.Conn) *wsRoundSession {
	t.Helper()
	c, done := f.openWS(t, wsRoundCreate)
	select {
	case peer := <-peers:
		t.Cleanup(func() { _ = peer.CloseNow() })
		require.Equal(t, "response.create", gjson.GetBytes(readResponsesWSFrame(t, peer), "type").Str)
		return &wsRoundSession{client: c, peer: peer, done: done}
	case <-done:
		t.Fatal("rejected WS first generation before dial")
	case <-time.After(3 * time.Second):
		t.Fatal("no WS dial")
	}
	return nil
}

func TestQuotaHalfOpenWSBudget(t *testing.T) {
	up, peers := wsRoundUpstream(t)
	mr := miniredis.RunT(t)
	f, hr := halfOpenProxy(t, mr, up.URL, "ws")
	f.cfg.UpstreamStreamTimeout = time.Second
	f.accounts[0].MaxConcurrency = 4
	f.reload(t)
	writes := make(chan *retryWSDeadline, 2)
	f.codexWSTransportWrap = func(up wsRelayTransport) wsRelayTransport {
		tr := &retryWSDeadline{wsRelayTransport: up}
		writes <- tr
		return tr
	}
	suspendForReview(t, mr, f)
	first := openHalfWS(t, f, peers)
	first.reply(t, string(roundWireCompleted("first", 2, 1)))
	require.Eventually(t, func() bool { return len(hr.h.View()) == 0 }, 3*time.Second, time.Millisecond)
	// A later holder that stalls after a first frame must expire. Its expiry
	// is the barrier proving the successful connection outlived its own budget.
	now := suspendForReview(t, mr, f)
	stalled := openHalfWS(t, f, peers)
	stalled.reply(t, string(roundWireCreated("stalled")))
	readResponsesWSClose(t, stalled.client, websocket.StatusInternalError)
	waitAdmissionWSDone(t, stalled.done)
	stage, until, next := reviewRecord(t, hr)
	require.EqualValues(t, 1, stage)
	require.Zero(t, until)
	require.Equal(t, now.Add(10*time.Minute).UnixMilli(), next)
	_, err := hr.h.ClearAccount(t.Context(), 10)
	require.NoError(t, err)
	require.NoError(t, first.client.Write(t.Context(), websocket.MessageText, []byte(wsRoundCreate)))
	require.Equal(t, "response.create", gjson.GetBytes(readResponsesWSFrame(t, first.peer), "type").Str)
	first.reply(t, string(roundWireCompleted("next", 3, 1)))
	_ = first.peer.Close(websocket.StatusNormalClosure, "")
	readResponsesWSClose(t, first.client, websocket.StatusNormalClosure)
	waitAdmissionWSDone(t, first.done)
	got := (<-writes).writes
	require.Len(t, got, 2)
	require.False(t, got[0].IsZero())
	require.True(t, got[0].Before(time.Now()))
	require.True(t, got[1].IsZero())
	f.requireReleased(t)
}

func TestQuotaHalfOpenWS(t *testing.T) {
	up, peers := wsRoundUpstream(t)
	mr := miniredis.RunT(t)
	f, hr := halfOpenProxy(t, mr, up.URL, "ws")
	f.accounts[0].MaxConcurrency = 4
	f.reload(t)
	open := func() *wsRoundSession { return openHalfWS(t, f, peers) }
	send := func(s *wsRoundSession) {
		require.NoError(t, s.client.Write(t.Context(), websocket.MessageText, []byte(wsRoundCreate)))
	}
	old := open()
	old.reply(t, string(roundWireCompleted("first", 2, 1)))
	send(old)
	require.Equal(t, "response.create", gjson.GetBytes(readResponsesWSFrame(t, old.peer), "type").Str)
	old.reply(t, string(roundWireCreated("old")))
	now := suspendForReview(t, mr, f)
	send(old)
	require.Equal(t, "no available account", gjson.GetBytes(readResponsesWSFrame(t, old.client), "error.message").Str)
	current := open()
	current.reply(t, string(roundWireCreated("review")))
	send(current)
	require.Equal(t, "no available account", gjson.GetBytes(readResponsesWSFrame(t, current.client), "error.message").Str)
	current.reply(t, string(roundWireCompleted("review", 3, 2)))
	require.Eventually(t, func() bool { return len(hr.h.View()) == 0 }, 3*time.Second, time.Millisecond)
	mr.FastForward(time.Minute)
	mr.SetTime(now.Add(time.Minute))
	require.NoError(t, old.peer.Write(t.Context(), websocket.MessageText, []byte(`{"type":"response.failed","response":{"id":"old","error":{"code":"insufficient_quota"}}}`)))
	readQuotaWS(t, old.client, old.done)
	require.Empty(t, hr.statesFor(t, 10), "a prior ticket cannot overwrite automatic recovery")
	send(current)
	require.Equal(t, "response.create", gjson.GetBytes(readResponsesWSFrame(t, current.peer), "type").Str)
	require.NoError(t, current.peer.Write(t.Context(), websocket.MessageText, []byte(codexWSQuotaNoStatusFrame)))
	readQuotaWS(t, current.client, current.done)
	stage, until, next := reviewRecord(t, hr)
	require.EqualValues(t, 1, stage, "a new real round must start from the first stage")
	require.Zero(t, until)
	require.Equal(t, now.Add(11*time.Minute).UnixMilli(), next)
	f.requireReleased(t)
	u, e := drainSurface(t, f.Proxy, &f.logs, &f.errs)
	require.Len(t, u, 3) // two completions and an already delivered old create
	require.Len(t, e, 2)
}

func TestQuotaHalfOpenRedirectedCompletion(t *testing.T) {
	mr := miniredis.RunT(t)
	rt := roundTripperFuncProxy(func(r *http.Request) (*http.Response, error) {
		_ = r.Body.Close()
		redirect := r.Clone(r.Context())
		redirect.Response = &http.Response{StatusCode: http.StatusTemporaryRedirect}
		return &http.Response{Request: redirect, StatusCode: 200, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(sseData("", t6RespDone)))}, nil
	})
	f, hr, _ := quotaReplica(t, halfOpenHealth(t, mr), rt, "http", codexPATExt(10, "fixture"), nil)
	suspendForReview(t, mr, f)
	w := f.serve(contResponsesReq(retryRequest))
	require.Equal(t, 200, w.Code)
	require.Contains(t, w.Body.String(), "response.completed")
	stage, _, _ := reviewRecord(t, hr)
	require.EqualValues(t, 1, stage)
}

func TestQuotaHalfOpenAggregateProof(t *testing.T) {
	const done = "data: " + t6RespDone
	const partial = "data: " + siwcPartial + "\n\n"
	for _, tc := range []struct {
		name, wire, status string
		stage              int64
	}{
		{"EOF before delimiter", done + "\n", "completed", 1},
		{"undelimited DONE", done + "\ndata: [DONE]\n\n", "completed", 1},
		{"incomplete first", "data: {\"type\":\"response.incomplete\"}\n\n" + done + "\n\n", "completed", 1},
		{"conflicting event", done + "\nevent: response.incomplete\n\n", "completed", 1},
		{"ambiguous object", `data: {"type":"response.completed","response":{"id":"a","id":"b"}}` + "\n\n", "completed", 1},
		{"completed first", done + "\n\n" + partial, "completed", 0},
		{"partial first", partial + done + "\n\n", "incomplete", 1},
		{"WS invalid", `{"type":"response.completed","response":`, "completed", 1},
		{"WS valid", t6RespDone, "completed", 0},
		{"WS partial", siwcPartial, "incomplete", 1},
		{"lazy incomplete", "data: {\"type\":\"response.incomplete\"}\n\n" + done + "\n\n", "completed", 1},
		{"lazy partial", partial, "incomplete", 1},
		{"lazy valid", done + "\n\n", "completed", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tr := domain.CodexResponsesTransportHTTP
			var up *httptest.Server
			if strings.HasPrefix(tc.name, "WS") {
				tr = domain.CodexResponsesTransportWS
				up, _ = newCodexWSScriptUpstream(t, tc.wire)
			} else {
				up, _ = newCodexRawSSESequenceUpstream(t, tc.wire)
				if strings.HasPrefix(tc.name, "lazy") {
					tr = domain.CodexResponsesTransportWS
					ws, script := newCodexWSCloseUpstream(t, websocket.StatusMessageTooBig)
					post := up.Config.Handler
					up = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
						if r.Method == http.MethodPost {
							post.ServeHTTP(w, r)
							return
						}
						ws.Config.Handler.ServeHTTP(w, r)
					}))
					t.Cleanup(up.Close)
					defer func() { require.Len(t, script.framesSnapshot(), 1) }()
				}
			}
			mr := miniredis.RunT(t)
			f, hr := halfOpenProxy(t, mr, up.URL, tr)
			now := suspendForReview(t, mr, f)
			w := f.serve(contResponsesReq(`{"model":"gpt-4o","input":"new"}`))
			require.Equal(t, 200, w.Code, w.Body.String())
			require.Equal(t, tc.status, gjson.Get(w.Body.String(), "status").Str)
			if tc.status == "incomplete" {
				require.EqualValues(t, 45, gjson.Get(w.Body.String(), "usage.total_tokens").Int())
				require.EqualValues(t, 45, f.drain(t, 0, 200).TotalTokens)
			}
			stage, until, next := reviewRecord(t, hr)
			require.Equal(t, tc.stage, stage)
			require.Zero(t, until)
			if stage != 0 {
				require.Equal(t, now.Add(10*time.Minute).UnixMilli(), next)
			}
			f.requireReleased(t)
		})
	}
}

// A real blocked pipe models a downstream that never reads. The watchdog
// closes the peer only if neither Write nor Flush is bounded by the review.
type reviewPipeWriter struct {
	*httptest.ResponseRecorder
	conn     net.Conn
	buffered bool
	err      error
	returned func()
}

func (w *reviewPipeWriter) SetWriteDeadline(d time.Time) error { return w.conn.SetWriteDeadline(d) }
func (w *reviewPipeWriter) Write(p []byte) (int, error) {
	if w.buffered {
		return w.ResponseRecorder.Write(p)
	}
	n, err := w.conn.Write(p)
	w.err = err
	if w.returned != nil {
		w.returned()
	}
	return n, err
}
func (w *reviewPipeWriter) FlushError() error {
	_, w.err = w.conn.Write(w.Body.Bytes())
	return w.err
}

func TestQuotaHalfOpenBlockedWrite(t *testing.T) {
	for _, mode := range []string{"aggregate", "converted flush", "stream", "stream pipe first", "stream timer first"} {
		t.Run(mode, func(t *testing.T) {
			up, calls := newCodexHTTPUpstream(t, codexHTTPStep{status: 200, events: []string{t6RespItemEv, t6RespDone}})
			mr := miniredis.RunT(t)
			f, hr := halfOpenProxy(t, mr, up.URL, "http")
			f.cfg.UpstreamTimeout, f.cfg.UpstreamStreamTimeout = time.Second, time.Second
			now := suspendForReview(t, mr, f)
			conn, peer := net.Pipe()
			defer conn.Close()
			defer peer.Close()
			watchdog := time.AfterFunc(4*time.Second, func() { _ = peer.Close() })
			defer watchdog.Stop()
			w := &reviewPipeWriter{ResponseRecorder: httptest.NewRecorder(), conn: conn, buffered: mode == "converted flush"}
			switch mode {
			case "converted flush":
				f.key("ck-1", 1, domain.ProtocolConvertChatToResp)
				r := httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader(`{"model":"gpt-4o","messages":[{"role":"user","content":"new"}]}`))
				r.Header.Set("Authorization", "Bearer ck-1")
				f.HandleChat(w, r)
			case "stream pipe first", "stream timer first":
				// Both legs have the same real pipe error and the same elapsed D.
				// Only the second leg has an independent gateway cancellation signal.
				wire := &pressureReviewConn{Conn: conn}
				w.conn = wire
				var d time.Time
				f.streamBudget = func(parent context.Context) (context.Context, context.CancelFunc) {
					d, _ = parent.Deadline()
					require.NotZero(t, d)
					budget := context.WithCancel
					if mode == "stream pipe first" {
						budget = lagReviewDone
					}
					ctx, cancel := budget(parent)
					w.returned = func() {
						require.ErrorIs(t, w.err, os.ErrDeadlineExceeded)
						require.False(t, time.Now().Before(d))
						if mode == "stream pipe first" {
							require.NoError(t, ctx.Err())
						} else {
							waitReviewDeadline(t, ctx)
							require.ErrorIs(t, context.Cause(ctx), errGatewayUpstreamTimeout)
						}
					}
					return ctx, cancel
				}
				f.HandleResponses(w, contResponsesReq(retryRequest))
				require.Equal(t, []time.Time{d}, wire.deadlines)
				us, es := drainSurface(t, f.Proxy, &f.logs, &f.errs)
				require.Empty(t, us)
				require.Len(t, es, 1)
				require.Empty(t, f.attempts.snapshot())
				if mode == "stream pipe first" {
					require.Equal(t, domain.ErrAbort, es[0].ErrorType)
					requireCommitState(t, es[0], CommitNotSent)
				} else {
					require.Equal(t, domain.ErrTimeout, es[0].ErrorType)
					requireCommitState(t, es[0], CommitUpstreamResponded)
				}
			case "stream":
				f.HandleResponses(w, contResponsesReq(retryRequest))
			default:
				f.HandleResponses(w, contResponsesReq(`{"model":"gpt-4o","input":"new"}`))
			}
			require.ErrorIs(t, w.err, os.ErrDeadlineExceeded)
			require.Equal(t, 1, calls.callsN())
			stage, until, next := reviewRecord(t, hr)
			require.EqualValues(t, 1, stage)
			require.Zero(t, until)
			require.Equal(t, now.Add(10*time.Minute).UnixMilli(), next)
			f.requireReleased(t)
		})
	}
}

func TestQuotaCancelledOnClose(t *testing.T) {
	for _, phase := range []string{"aggregate", "stream", "guard", "upgrade", "dial", "review", "ordinary", "incomplete"} {
		t.Run(phase, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			req, status, wire := retryRequest, 429, codexWSQuotaNoStatusFrame
			ext := codexPATExt(10, "fixture")
			tr := domain.CodexResponsesTransportHTTP
			switch phase {
			case "aggregate":
				req = strings.Replace(req, "true", "false", 1)
				status, wire = 200, sseData("", quotaFailedFrame)
			case "guard":
				ext = siwcGuardExt(10, "fixture-at", "fixture-rt")
				status, wire = 200, sseData("", quotaFailedFrame)
			case "upgrade", "dial":
				tr, status = domain.CodexResponsesTransportWS, 426
			case "ordinary":
				wire = `{"error":{"code":"rate_limit_exceeded"}}`
			}
			calls := 0
			rt := roundTripperFuncProxy(func(r *http.Request) (*http.Response, error) {
				calls++
				if r.Body != nil {
					_ = r.Body.Close()
				}
				length := int64(len(wire))
				if phase == "incomplete" {
					length++
				}
				return &http.Response{Request: r, StatusCode: status, Header: http.Header{}, ContentLength: length,
					Body: quotaCloseBody{strings.NewReader(wire), cancel}}, nil
			})
			mr := miniredis.RunT(t)
			f, hr, _ := quotaReplica(t, halfOpenHealth(t, mr), rt, tr, ext, nil)
			var now time.Time
			if phase == "review" {
				now = suspendForReview(t, mr, f)
			}
			if phase == "dial" {
				done := make(chan struct{})
				gw := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					defer close(done)
					f.HandleResponsesWS(w, r.WithContext(ctx))
				}))
				defer gw.Close()
				c := dialPatchWS(t, gw, nil)
				defer c.CloseNow()
				require.NoError(t, c.Write(t.Context(), websocket.MessageText, []byte(wsRoundCreate)))
				waitAdmissionWSDone(t, done)
				_, data, err := c.Read(t.Context())
				require.Error(t, err)
				require.Empty(t, data)
			} else {
				w := f.serve(contResponsesReq(req).WithContext(ctx))
				require.Empty(t, w.Body.String())
			}
			require.ErrorIs(t, ctx.Err(), context.Canceled)
			require.Equal(t, 1, calls)
			require.Equal(t, domain.ErrAbort, f.drain(t, 1, 499).ErrorType)
			require.Zero(t, f.sched.RuleEventsSubmitted())
			if phase == "ordinary" || phase == "incomplete" {
				require.Empty(t, hr.statesFor(t, 10))
				return
			}
			hr.requireQuota(t, 10, 7)
			if phase == "review" {
				stage, until, next := reviewRecord(t, hr)
				require.EqualValues(t, 2, stage)
				require.Zero(t, until)
				require.Equal(t, now.Add(5*time.Hour).UnixMilli(), next)
			}
		})
	}
}

// Inspect the real quota record both before the attempt is released and
// after the downstream has either accepted or failed the last write.
func testProgressReview(t *testing.T) {
	prefix := progressWire(t6RespCreated, progressFrame)
	for _, tc := range []struct {
		name, last string
		stage      int64
	}{
		{"quota", codexWSQuotaNoStatusFrame, 2},
		{"unsafe", progressUnsafe, 1},
		{"ordinary", wsRoundLimit, 1},
		{"completed", t6RespDone, 0},
		{"terminal_flush_failed", t6RespDone, 1},
		{"opening_write_failed", t6RespDone, 1},
		{"quota_group_failed", codexWSQuotaNoStatusFrame, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			up, ws := newCodexWSScriptUpstream(t, t6RespCreated, progressFrame, tc.last)
			mr := miniredis.RunT(t)
			f, hr, _ := quotaReplica(t, halfOpenHealth(t, mr), newFirstFrameGuardTransport(t, up.URL), "ws", siwcGuardExt(10, "fixture-at", "fixture-rt"), nil)
			now := suspendForReview(t, mr, f)
			var atAttempt int64
			f.SetAttemptLogs(retryInterrupt{&f.attempts, func() { atAttempt, _, _ = reviewRecord(t, hr) }})
			w := &deliveryCutWriter{frameFailWriter: frameFailWriter{header: http.Header{}}, cut: -1}
			switch tc.name {
			case "opening_write_failed":
				w.cut = 1
			case "terminal_flush_failed":
				w.flushAt = len(prefix) + 1
			case "quota_group_failed":
				w.cut = len(prefix) + 2
			}
			AIRouter(f.Proxy).ServeHTTP(w, contResponsesReq(retryRequest))
			require.Len(t, ws.framesSnapshot(), 1)
			stage, until, next := reviewRecord(t, hr)
			require.Equal(t, tc.stage, stage)
			require.Zero(t, until)
			if stage == 1 {
				require.Equal(t, now.Add(10*time.Minute).UnixMilli(), next)
			}
			if stage == 2 {
				require.EqualValues(t, 2, atAttempt, "quota CAS must precede release and Finish(false)")
				require.Equal(t, now.Add(5*time.Hour).UnixMilli(), next)
				require.Zero(t, f.sched.RuleEventsSubmitted())
			}
			wire := w.body.String()
			switch tc.name {
			case "completed":
				require.Equal(t, prefix+progressWire(t6RespDone)+"data: [DONE]\n\n", wire)
				f.drain(t, 0, 200)
			case "opening_write_failed", "terminal_flush_failed":
				us, es := drainSurface(t, f.Proxy, &f.logs, &f.errs)
				f.requireReleased(t)
				require.Len(t, es, 1)
				require.Equal(t, domain.ErrAbort, es[0].ErrorType)
				if tc.name == "opening_write_failed" {
					require.Equal(t, prefix[:1], wire)
					require.Empty(t, us)
					require.Zero(t, es[0].TotalTokens)
				} else {
					require.Equal(t, prefix+progressWire(t6RespDone), wire)
					require.Len(t, us, 1)
					requireCommitState(t, es[0], CommitSentAmbiguous)
				}
			case "quota_group_failed":
				require.Equal(t, prefix+"ev", wire)
				f.drain(t, 1, 429)
			default:
				message, code := "rate limited", 429
				if tc.name == "unsafe" {
					message, code = "Upstream request failed", 0
				}
				if tc.name == "quota" {
					message = domain.ResponsesQuotaMessage
				}
				requireProgressError(t, wire, prefix, message)
				requireCommitState(t, f.drain(t, 1, code), CommitUpstreamResponded)
			}
		})
	}
}

// A PE in the same Read used to skip the pending completed but pass review.
// The quota record and the bytes accepted by the downstream must agree.
func TestResponsesTerminalThrough(t *testing.T) {
	delta, done := sseData("", t6RespDelta), sseData("", t6RespDone)
	tail := sseData("", `{"type":"response.metadata","error":{"type":"server_error","message":"probe-tail"}}`)
	failed := sseData("", strings.ReplaceAll(t6RespDone, "completed", "failed"))
	partial := sseData("", strings.ReplaceAll(t6RespDone, "completed", "incomplete"))
	for _, tc := range []struct {
		name, script, want string
		cut, flushAt       int
		stage              int64
	}{
		{"same_read", delta + done + tail, delta + done, -1, 0, 0},
		{"read_error", delta + done, delta + done, -1, 0, 0},
		{"read_error_done", done + "data: [DONE]\n\n", done + "data: [DONE]\n\n", -1, 0, 0},
		{"same_read_done", done + "data: [DONE]\n\n" + tail, done + "data: [DONE]\n\n", -1, 0, 0},
		{"same_read_done_write", done + "data: [DONE]\n\n" + tail, done, len(done), 0, 1},
		{"before_terminal", delta + done, delta, -1, 0, 1},
		{"before_flush", delta + done, delta + done, -1, 0, 1},
		// Success, but the scheduler still requires a live budget to clear a review.
		{"after_flush", delta + done, delta + done, -1, 0, 1},
		{"first", done + tail, done, -1, 0, 0},
		{"later_done", partial + done, partial + done, -1, 0, 1},
		{"failed", failed, failed, -1, 0, 1},
		{"conflict", sseData("response.incomplete", t6RespDone), sseData("response.incomplete", t6RespDone), -1, 0, 1},
		{"trailing_done", delta + done + sseData("", "[DONE]"), delta + done + sseData("", "[DONE]"), -1, 0, 0},
		{"no_terminal", delta + tail, delta, -1, 0, 1},
		{"terminal_zero", delta + done + tail, delta, len(delta), 0, 1},
		{"terminal_one", delta + done + tail, delta + done[:1], len(delta) + 1, 0, 1},
		{"second_delta_boundary", delta + delta + done + tail, delta + delta, 2 * len(delta), 0, 1},
		{"terminal_flush", delta + done + tail, delta + done, -1, len(delta + done), 1},
		{"tail_write", done + sseData("", "[DONE]"), done, len(done), 0, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := &deliveryCutWriter{frameFailWriter: frameFailWriter{header: http.Header{}}, cut: tc.cut, flushAt: tc.flushAt}
			rt, budget := terminalStream(t, tc.name, tc.script, w)
			mr := miniredis.RunT(t)
			f, hr, _ := quotaReplica(t, halfOpenHealth(t, mr), rt, "http", codexPATExt(10, "fixture"), nil)
			f.streamBudget = budget
			suspendForReview(t, mr, f)
			AIRouter(f.Proxy).ServeHTTP(w, contResponsesReq(retryRequest))
			f.requireReleased(t)
			stage, _, _ := reviewRecord(t, hr)
			wire := w.body.String()
			events, err := decodeOpenAIEvents[responses.ResponseStreamEventUnion](wire)
			completed := false
			for _, ev := range events {
				completed = completed || ev.Type == "response.completed"
			}
			if tc.stage == 0 || tc.name == "after_flush" {
				require.NoError(t, err)
				require.True(t, completed, "review stage=%d wire=%q", stage, wire)
			}
			require.Equal(t, tc.stage, stage)
			us, es := drainSurface(t, f.Proxy, &f.logs, &f.errs)
			require.Len(t, us, 1)
			if tc.name == "no_terminal" {
				require.ErrorContains(t, err, "probe-tail")
				require.True(t, strings.HasPrefix(wire, delta+"event: error\n"))
				require.Len(t, es, 1)
				return
			}
			require.Equal(t, tc.want, wire)
			timeout := tc.name == "before_terminal" || tc.name == "before_flush"
			if tc.cut >= 0 || tc.flushAt > 0 || timeout {
				require.Len(t, es, 1)
				if timeout {
					require.Equal(t, domain.ErrTimeout, es[0].ErrorType)
				} else {
					require.Equal(t, domain.ErrAbort, es[0].ErrorType)
				}
				requireCommitState(t, es[0], CommitSentAmbiguous)
			} else {
				require.Empty(t, es)
				require.Equal(t, domain.ErrNone, us[0].ErrorType)
			}
			if tc.name == "failed" || tc.name == "before_terminal" {
				require.Zero(t, us[0].TotalTokens)
			} else {
				require.EqualValues(t, 20, us[0].OutputTokens)
			}
		})
	}
}

func TestQuotaHalfOpenCancelled(t *testing.T) {
	done := sseData("", t6RespDone)
	cancelled := sseData("", `{"type":"response.cancelled"}`)
	for _, tc := range []struct {
		name, wire string
		stage      int64
	}{
		{"typed", cancelled + done, 1},
		{"event only", "event: response.cancelled\n\n" + done, 1},
		{"named", sseData("response.cancelled", `{"response":{"status":"cancelled"}}`) + done, 1},
		{"named delta", sseData("response.cancelled", t6RespDelta) + done, 1},
		{"escaped value", sseData("", "{\"type\":\"response\\u002ecancelled\"}") + done, 1},
		{"escaped key", sseData("", "{\"\\u0074ype\":\"response.cancelled\"}") + done, 1},
		{"completed first", done + cancelled, 0},
		{"ordinary text", sseData("", `{"type":"response.output_text.delta","delta":"response.cancelled"}`) + done, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			up, calls := newCodexRawSSESequenceUpstream(t, tc.wire)
			mr := miniredis.RunT(t)
			f, hr := halfOpenProxy(t, mr, up.URL, "http")
			now := suspendForReview(t, mr, f)
			w := f.serve(contResponsesReq(retryRequest))
			require.Equal(t, 1, calls.callsN())
			require.Equal(t, 200, w.Code)
			require.Equal(t, tc.wire, w.Body.String())
			require.EqualValues(t, 20, f.drain(t, 0, 200).OutputTokens)
			stage, until, next := reviewRecord(t, hr)
			require.Equal(t, tc.stage, stage)
			require.Zero(t, until)
			if stage != 0 {
				require.Equal(t, now.Add(10*time.Minute).UnixMilli(), next)
			}
		})
	}
}

func TestQuotaHalfOpenDelivery(t *testing.T) {
	for _, scenario := range []string{"partial", "failed write", "failed flush", "stream write", "cancel", "panic", "conflicting terminal", "malformed terminal", "truncated terminal", "conflicting name", "wrong status", "rejected first"} {
		t.Run(scenario, func(t *testing.T) {
			body := sseData("", t6RespDone)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			w := httptest.NewRecorder()
			var writer http.ResponseWriter = w
			req := `{"model":"gpt-4o","input":"review"}`
			switch scenario {
			case "partial":
				writer = shortCountWriter{w}
			case "failed write":
				writer = &failWriter{w}
			case "failed flush":
				writer = &flushFailWriter{ResponseRecorder: w, err: io.ErrClosedPipe}
			case "stream write":
				writer, req = &frameFailWriter{header: http.Header{}, failFrom: 1}, retryRequest
			case "cancel":
				writer = recoveryWriter{w, cancel}
			case "panic":
				writer = recoveryWriter{w, func() { panic("write") }}
			case "conflicting terminal":
				body, req = "event: response.incomplete\ndata: "+t6RespDone+"\n\n", retryRequest
			case "malformed terminal":
				body, req = "data: {\"type\":\"response.completed\",\"response\":\n\n", retryRequest
			case "conflicting name":
				body, req = sseData("response.created", t6RespDone), retryRequest
			case "wrong status":
				body, req = sseData("", `{"type":"response.completed","response":{"status":"incomplete"}}`), retryRequest
			case "rejected first":
				body, req = sseData("", `{"type":"response.rejected","response":{"error":{"code":"unrecognized"}}}`)+body, retryRequest
			case "truncated terminal":
				body, req = "data: "+t6RespDone+"\n", retryRequest
			}
			up, _ := newCodexRawSSESequenceUpstream(t, body)
			mr := miniredis.RunT(t)
			f, hr := halfOpenProxy(t, mr, up.URL, "http")
			now := suspendForReview(t, mr, f)
			serve := func() { f.HandleResponses(writer, contResponsesReq(req).WithContext(ctx)) }
			if scenario == "panic" {
				require.PanicsWithValue(t, "write", serve)
			} else {
				serve()
			}
			stage, until, next := reviewRecord(t, hr)
			require.EqualValues(t, 1, stage)
			require.Zero(t, until)
			require.Equal(t, now.Add(10*time.Minute).UnixMilli(), next)
			f.requireReleased(t)
		})
	}
}

func TestQuotaHalfOpenOutcomes(t *testing.T) {
	for _, tc := range []struct {
		name   string
		stream bool
		frames []string
		stage  int64
	}{
		{"aggregate", false, []string{t6RespDone}, 0},
		{"stream", true, []string{t6RespDone}, 0},
		{"aggregate exhausted", false, []string{quotaFailedFrame}, 2},
		{"committed exhausted", true, []string{t6RespDelta, quotaFailedFrame}, 2},
		{"incomplete", true, []string{`{"type":"response.incomplete","response":{"status":"incomplete"}}`, t6RespDone}, 1},
		{"eof", true, []string{t6RespDelta}, 1},
		{"ordinary failure", true, []string{wsRoundBad}, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			up, calls := newCodexHTTPUpstream(t, codexHTTPStep{status: 200, events: tc.frames})
			mr := miniredis.RunT(t)
			f, hr := halfOpenProxy(t, mr, up.URL, "http")
			now := suspendForReview(t, mr, f)
			w := f.serve(contResponsesReq(`{"model":"gpt-4o","input":"generation","stream":` + strconv.FormatBool(tc.stream) + `}`))
			require.Equal(t, 1, calls.callsN(), "wire=%d %s", w.Code, w.Body.String())
			stage, until, next := reviewRecord(t, hr)
			require.Equal(t, tc.stage, stage)
			require.Zero(t, until)
			switch stage {
			case 0:
				require.Equal(t, 200, w.Code)
				require.Zero(t, next)
			case 1:
				require.Equal(t, now.Add(10*time.Minute).UnixMilli(), next)
			case 2:
				require.Equal(t, now.Add(5*time.Hour).UnixMilli(), next)
				require.Contains(t, w.Body.String(), domain.ResponsesQuotaMessage)
			}
			f.requireReleased(t)
		})
	}
}
