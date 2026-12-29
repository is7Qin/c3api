// SPDX-License-Identifier: AGPL-3.0-or-later
package proxy

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/internal/supplier"
	"github.com/is7qin/c3api/internal/usage"
)

// cut counts accepted wire bytes across writes; a negative cut allows the whole stream.
type deliveryCutWriter struct {
	frameFailWriter
	cut, flushAt int
	cancelAt     int
	cancel       context.CancelFunc
}

func (w *deliveryCutWriter) Write(p []byte) (int, error) {
	n := len(p)
	if w.cut >= 0 {
		n = min(n, w.cut-w.body.Len())
	}
	written, err := w.frameFailWriter.Write(p[:n])
	if w.cancel != nil && w.body.Len() >= w.cancelAt {
		w.cancel()
	}
	if err == nil && n < len(p) {
		err = io.ErrClosedPipe
	}
	return written, err
}

func (w *deliveryCutWriter) FlushError() error {
	w.Flush()
	if w.flushAt > 0 && w.body.Len() >= w.flushAt {
		return io.ErrClosedPipe
	}
	return nil
}

func enableDeliveryBilling(t *testing.T, p *Proxy, logs *captureLogStore) (*proxyQuotaProbe, *captureQuotaWriter) {
	t.Helper()
	q := &captureQuotaWriter{}
	require.NoError(t, p.rec.Close(t.Context()))
	p.rec = usage.New(usage.UsageConfig{BatchSize: 100, FlushInterval: time.Hour, QuotaFlushInterval: time.Hour, QuotaWriter: q}, logs, nil)
	p.bill = &BillingHooks{Resolver: &fakePriceLookup{entries: toolBillingPrices(t)}, Balances: reloadBalances(t, map[int64]int64{1: domain.MoneyUnitsPerUSD})}
	probe := enableKeyQuota(t, p, domain.MoneyUnitsPerUSD)
	require.Zero(t, probe.consumed())
	return probe, q
}

func TestResponsesDeliveryBilling(t *testing.T) {
	done := string(roundWireCompleted("resp_t6", 3, 5))
	incomplete := strings.ReplaceAll(done, "completed", "incomplete")
	const tool = `{"type":"response.output_item.done","item":{"type":"web_search_call","id":"search","status":"completed"}}`
	for _, tc := range []struct {
		name, first string
		cost        int64
	}{
		{"completed", done, 130},
		{"incomplete", incomplete, 130},
		{"output_item.done", tool, domain.DefaultWebSearchToolCallPriceMillis},
	} {
		frames := []string{tc.first}
		first := "event:response." + tc.name + "\ndata:" + tc.first + "\n\n"
		wire := first
		if tc.first == tool {
			// End the stream without adding tokens or replacing the observed tool count.
			terminal := string(roundWireCompletedNoUsage("resp_t6"))
			frames = append(frames, terminal)
			wire += "event:response.completed\ndata:" + terminal + "\n\n"
		}
		if tc.first != incomplete {
			wire += sseData("", "[DONE]")
		}
		const metadata = `{"type":"response.metadata"}`
		const createdWire = "event:response.created\ndata:" + t6RespCreated + "\n\n"
		const metadataWire = "event:response.metadata\ndata:" + metadata + "\n\n"
		overflow := make([]string, 65)
		for i := range overflow {
			overflow[i] = metadata
		}
		for _, pre := range []struct {
			name, wire string
			frames     []string
		}{
			{"no_prefix", "", nil},
			{"created", createdWire, []string{t6RespCreated}},
			{"non_pair", createdWire + metadataWire, []string{t6RespCreated, metadata}},
			{"pair", createdWire + "event:response.in_progress\ndata:" + progressFrame + "\n\n", []string{t6RespCreated, progressFrame}},
			{"overflow", strings.Repeat(metadataWire, 65), overflow},
		} {
			for _, c := range []struct {
				name         string
				cut, flushAt int
				want         string
				commit       CommitState
			}{
				{"prefix_one", 1, 0, "", CommitNotSent},
				{"zero", len(pre.wire), 0, pre.wire, CommitNotSent},
				{"one", len(pre.wire) + 1, 0, pre.wire + first[:1], CommitSentAmbiguous},
				{"flush", -1, len(pre.wire + first), pre.wire + first, CommitSentAmbiguous},
				{"success", -1, 0, pre.wire + wire, CommitResponseStarted},
				{"disconnect", -1, 0, pre.wire + first, CommitResponseStarted},
			} {
				if c.name == "prefix_one" {
					if pre.wire == "" {
						continue
					}
					c.want = pre.wire[:1]
				}
				t.Run(pre.name+"/"+tc.name+"/"+c.name, func(t *testing.T) {
					up, ws := newCodexWSScriptUpstream(t, append(pre.frames, frames...)...)
					f := newRetryFixture(t, newFirstFrameGuardTransport(t, up.URL), domain.CodexResponsesTransportWS, 2, true)
					for _, a := range f.accounts {
						a.SupplierUserID = 100
					}
					f.useSIWC(t)
					snap := supplier.NewSupplierSnapshot(time.Minute)
					snap.Store(map[int64]int64{1: 100, 2: 100}, map[int64]int{100: 5000}, time.Date(2026, 8, 1, 0, 0, 0, 0, time.UTC))
					f.sched.SetSupplierAdmission(snap)
					probe, q := enableDeliveryBilling(t, f.Proxy, &f.logs)
					w := &deliveryCutWriter{frameFailWriter: frameFailWriter{header: http.Header{}}, cut: c.cut, flushAt: c.flushAt}
					r := contResponsesReq(retryRequest)
					if c.name == "disconnect" {
						ctx, cancel := context.WithCancel(r.Context())
						defer cancel()
						r = r.WithContext(ctx)
						w.cancel, w.cancelAt = cancel, len(c.want)
					}
					AIRouter(f.Proxy).ServeHTTP(w, r)
					used, errs := drainSurface(t, f.Proxy, &f.logs, &f.errs)
					f.requireReleased(t)
					require.Len(t, ws.framesSnapshot(), 1)
					require.Positive(t, w.writes)
					require.Equal(t, c.want, w.body.String())
					var l *domain.UsageLog
					if c.name == "success" {
						require.Empty(t, errs)
						require.Len(t, used, 1)
						l = used[0]
						require.Equal(t, domain.ErrNone, l.ErrorType)
						require.Nil(t, l.Stream)
					} else {
						require.Len(t, errs, 1)
						l = errs[0]
						require.Equal(t, domain.ErrAbort, l.ErrorType)
						mask := domain.StreamSignals(4)
						if c.name == "disconnect" {
							mask = 1
						}
						early := c.name == "prefix_one" && (pre.name == "pair" || pre.name == "overflow")
						requireStreamObservation(t, l, mask, max(0, len(c.want)-len(pre.wire)), new(!early && tc.first != tool))
					}
					requireCommitState(t, l, c.commit)
					require.EqualValues(t, 1, l.KeyID)
					require.EqualValues(t, 100, l.SupplierUserID)
					if (pre.name == "overflow" || pre.name == "pair") && c.name == "prefix_one" {
						// The relay failed before it even read the business event.
						require.Zero(t, l.TotalTokens)
						require.Zero(t, l.CallCount)
					} else if tc.first == tool {
						require.EqualValues(t, 1, l.CallCount)
						require.EqualValues(t, 1, l.ToolCalls.WebSearch)
						require.Zero(t, l.TotalTokens)
					} else {
						require.EqualValues(t, 3, l.InputTokens)
						require.EqualValues(t, 5, l.OutputTokens)
						require.EqualValues(t, 8, l.TotalTokens)
						require.Zero(t, l.CallCount)
					}
					consumed, flushed := probe.consumed(), roundQuotaSum(q)
					t.Logf("wire=%d usage=%d err=%d commit=%s cost=%d raw=%d supplier=%d consumed=%d flushed=%d",
						w.body.Len(), len(used), len(errs), *l.CommitState, l.Cost, l.RawCost, l.SupplierEarnMillis, consumed, flushed)
					if c.commit == CommitNotSent {
						require.Empty(t, used)
						require.Zero(t, l.Cost)
						require.Zero(t, l.RawCost)
						require.Zero(t, l.SupplierEarnMillis)
						require.Zero(t, consumed)
						require.Zero(t, flushed)
						return
					}
					require.Len(t, used, 1)
					require.False(t, used[0].Billed)
					require.Equal(t, l.RequestID, used[0].RequestID)
					require.Equal(t, tc.cost, used[0].Cost)
					require.Equal(t, tc.cost, l.Cost)
					require.Equal(t, tc.cost, l.RawCost)
					require.Equal(t, tc.cost/2, l.SupplierEarnMillis)
					require.Equal(t, tc.cost, consumed)
					require.Equal(t, tc.cost, flushed)
					require.Equal(t, tc.cost, q.total[l.KeyID])
				})
			}
		}
	}
}

func TestHTTPBillableEffectsChatStream(t *testing.T) {
	up := rawSSEUpstream(t, sseData("", `{"object":"chat.completion.chunk","choices":[],"usage":{"prompt_tokens":3,"completion_tokens":5}}`))
	p, us, es := attemptLogProxy(t, up.URL, 1, nil)
	probe, q := enableDeliveryBilling(t, p, us)
	r := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"gpt-4o","stream":true,"messages":[]}`))
	r.Header.Set("Authorization", "Bearer ck-1")
	w := &deliveryCutWriter{frameFailWriter: frameFailWriter{header: http.Header{}}, cut: 0}
	AIRouter(p).ServeHTTP(w, r)
	used, errs := drainSurface(t, p, us, es)
	require.Empty(t, used)
	require.Len(t, errs, 1)
	requireCommitState(t, errs[0], CommitNotSent)
	require.Equal(t, domain.ErrAbort, errs[0].ErrorType)
	require.EqualValues(t, 8, errs[0].TotalTokens)
	require.Zero(t, errs[0].Cost)
	require.Zero(t, errs[0].RawCost)
	require.Zero(t, probe.consumed())
	require.Zero(t, roundQuotaSum(q))
}
