// SPDX-License-Identifier: AGPL-3.0-or-later
package proxy

import (
	"context"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/coder/websocket"
	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/api"
	"github.com/is7qin/c3api/internal/credential"
	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/internal/sdkbridge"
	"github.com/is7qin/c3api/pkg/logx"
)

// Clean only the fixture's claims; never reset process counters.
func fallbackLog(t *testing.T, p *Proxy, templateID int64, reason sdkbridge.WSFallbackReason) *rejectWarnFixture {
	t.Helper()
	fx := newRejectWarnFixture(t)
	fx.attach(p)
	t.Cleanup(func() {
		wsFallbackGate.Delete(wsFallbackKey{templateID, domain.FormatOpenAIResponses, reason})
		wsFallbackGate.Delete(wsFallbackKey{templateID, domain.FormatOpenAIChat, reason})
	})
	return fx
}

const fallbackChatBody = `{"model":"gpt-4o","messages":[{"role":"user","content":"private-chat-marker"}],"stream":%t}`

func requireFallbackSample(t *testing.T, sample map[string]any, reqID, format, reason, cred string, templateID int64) {
	t.Helper()
	requireFallbackSampleAt(t, sample, reqID, format, reason, cred, 1, 10, templateID)
}

func requireFallbackSampleAt(t *testing.T, sample map[string]any, reqID, format, reason, cred string, ordinal, accountID, templateID int64) {
	t.Helper()
	keys := []string{"level", "msg", "caller", "ts", "request_id", "attempt_ordinal", "account_id", "template_id",
		"format", "route_format", "credential_type", "reason", "phase"}
	phase := "handshake"
	if reason != "upgrade_426" {
		phase = "business"
		keys = append(keys, "frame_bytes", "advertised_limit_bytes", "ws_reused")
		require.IsType(t, float64(0), sample["frame_bytes"])
	}
	require.ElementsMatch(t, keys, slices.Collect(maps.Keys(sample)))
	require.Equal(t, "warn", sample["level"])
	require.Equal(t, "codex websocket fallback to http", sample["msg"])
	require.NotEmpty(t, reqID)
	require.Equal(t, reqID, sample["request_id"])
	require.Equal(t, float64(ordinal), sample["attempt_ordinal"])
	require.Equal(t, float64(accountID), sample["account_id"])
	require.Equal(t, float64(templateID), sample["template_id"])
	require.Equal(t, format, sample["format"])
	require.Equal(t, "openai-responses", sample["route_format"])
	require.Equal(t, cred, sample["credential_type"])
	require.Equal(t, reason, sample["reason"])
	require.Equal(t, phase, sample["phase"])
	text := fmt.Sprint(sample)
	for _, marker := range []string{
		"private-", "gpt-4o", "ck-1", "pat-10", "pat-20", "conv-fallback",
		convInstallation(10), convInstallation(20), "upstream rejected", "127.0.0.1",
	} {
		require.NotContains(t, text, marker)
	}
}

// Keep one HTTP leg pending while inspecting its dispatch or running another one.
func (u *convUpstream) holdPOST(t *testing.T, n int32) (string, <-chan struct{}, chan<- struct{}) {
	t.Helper()
	reached, resume := make(chan struct{}), make(chan struct{})
	var posts atomic.Int32
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost && posts.Add(1) == n {
			close(reached)
			select {
			case <-resume:
			case <-t.Context().Done():
				return
			}
		}
		u.serve(w, r)
	}))
	t.Cleanup(up.Close)
	return up.URL, reached, resume
}

func awaitFallbackPOST(t *testing.T, reached <-chan struct{}, done <-chan *httptest.ResponseRecorder) {
	t.Helper()
	select {
	case <-reached:
	case early := <-done:
		t.Fatalf("request ended before expected POST: %d %s", early.Code, early.Body.String())
	case <-time.After(10 * time.Second):
		t.Fatal("timed out waiting for POST")
	}
}

func TestCodexWSFallbackObservation(t *testing.T) {
	for _, stream := range []bool{false, true} {
		t.Run(fmt.Sprintf("SIWC shared client/chat stream=%t", stream), func(t *testing.T) {
			// Stagger admission, not dispatch: hold the direct POST after its SDK callback
			// until the same cached client has completed the converted request.
			u := &convUpstream{closeBusiness: websocket.StatusMessageTooBig}
			url, reached, resume := u.holdPOST(t, 1)
			logs := &captureLogStore{}
			p, _ := newConvertedCodexTestProxy(t, credential.TypeSIWC,
				map[int64]*domain.AccountExt{10: siwcGuardExt(10, "private-at", "private-rt")}, url, nil,
				[]domain.ProtocolConvert{domain.ProtocolConvertChatToResp}, logs, withCodexResponsesTransport(domain.CodexResponsesTransportWS))
			fx := fallbackLog(t, p, 1, sdkbridge.WSFallbackPeer1009)
			attempts := &captureAttemptSink{}
			p.SetAttemptLogs(attempts)
			before := sdkbridge.WSFallbackStatsSnapshot()
			done := make(chan *httptest.ResponseRecorder, 1)
			go func() {
				done <- postConvRecorder(t, p, "ck-1", `{"model":"gpt-4o","stream":true,"input":"private-direct-longer-marker"}`, nil)
			}()
			awaitFallbackPOST(t, reached, done)
			chat := postChatConv(t, p, fmt.Sprintf(fallbackChatBody, stream), convHdr("private-session"))
			close(resume)
			direct := <-done
			require.Empty(t, attempts.snapshot())
			require.Equal(t, http.StatusOK, direct.Code, direct.Body.String())
			require.Equal(t, http.StatusOK, chat.Code, chat.Body.String())
			require.Equal(t, "ws", direct.Header().Get(headerUpstreamTransport))
			require.Empty(t, chat.Header().Get(headerUpstreamTransport))
			require.Contains(t, chat.Body.String(), `"finish_reason":"stop"`)
			require.Equal(t, 4, u.n())
			before.Peer1009 += 2
			require.Equal(t, before, sdkbridge.WSFallbackStatsSnapshot())
			require.NoError(t, p.rec.Close(t.Context()))
			rows, samples := storeRows(logs), fx.records(t)
			require.Len(t, rows, 2)
			require.Len(t, samples, 2)
			// The POSTs complete in reverse order of the WebSocket messages.
			for i, tc := range []struct {
				format, marker string
				stream         bool
			}{
				{"openai-chat", "private-chat-marker", stream},
				{"openai-responses", "private-direct-longer-marker", true},
			} {
				wire := u.wire(t, 1-i)
				require.True(t, wire.ws)
				require.Equal(t, "/v1/responses", wire.path)
				require.NotEmpty(t, wire.frames)
				msg := wire.frames[len(wire.frames)-1]
				require.Contains(t, string(msg), tc.marker)
				require.Equal(t, http.MethodPost, u.wire(t, i+2).method)
				row, sample := rows[i], samples[i]
				require.Equal(t, domain.ErrNone, row.ErrorType)
				require.EqualValues(t, 30, row.TotalTokens)
				require.Equal(t, tc.stream, row.TTFTMS != nil)
				require.Equal(t, tc.format, string(row.Format))
				requireFallbackSample(t, sample, row.RequestID, tc.format, "peer_1009", "siwc", 1)
				require.Equal(t, float64(len(msg)), sample["frame_bytes"])
				require.Equal(t, float64(0), sample["advertised_limit_bytes"])
				require.Equal(t, false, sample["ws_reused"])
			}
		})
	}

	t.Run("upgrade then same thread bypass", func(t *testing.T) {
		up, u := newConvUpstream(t, 426)
		logs := &captureLogStore{}
		p := newConvTestProxy(t, up.URL, convTestOpts{accs: []convTestAcc{{id: 10, maxConc: 1}},
			transport: domain.CodexResponsesTransportWS, pcs: []domain.ProtocolConvert{domain.ProtocolConvertChatToResp}, logs: logs})
		fx := fallbackLog(t, p, 10, sdkbridge.WSFallbackUpgrade426)
		before := sdkbridge.WSFallbackStatsSnapshot()
		direct := postConvRecorder(t, p, "ck-1", convNewTurn1, nil)
		require.Equal(t, http.StatusOK, direct.Code)
		require.Equal(t, "ws", direct.Header().Get(headerUpstreamTransport))
		// Change client format so the gate cannot hide a spurious bypass event.
		chat := postChatConv(t, p, fmt.Sprintf(fallbackChatBody, false), nil)
		require.Equal(t, http.StatusOK, chat.Code)
		require.Equal(t, 3, u.n())
		require.True(t, u.wire(t, 0).ws)
		first, next := u.wire(t, 1), u.wire(t, 2)
		require.False(t, first.ws || next.ws)
		require.NotEmpty(t, first.identity(0).metaThread)
		require.Equal(t, first.identity(0).metaThread, next.identity(0).metaThread)
		before.Upgrade426++
		before.CooldownBypass++
		require.Equal(t, before, sdkbridge.WSFallbackStatsSnapshot())
		require.NoError(t, p.rec.Close(t.Context()))
		rows := storeRows(logs)
		require.Len(t, rows, 2)
		samples := fx.records(t)
		require.Len(t, samples, 1)
		requireFallbackSample(t, samples[0], rows[0].RequestID, "openai-responses", "upgrade_426", "codex-pat", 10)
	})

	t.Run("fallback POST refusal has both independent warnings", func(t *testing.T) {
		up, u := newConvUpstream(t, 426, 400)
		logs := &captureLogStore{}
		p := newConvTestProxy(t, up.URL, convTestOpts{accs: []convTestAcc{{id: 10}}, transport: domain.CodexResponsesTransportWS, logs: logs})
		fx := fallbackLog(t, p, 10, sdkbridge.WSFallbackUpgrade426)
		key := upstreamRejectGateKey{templateID: 10, format: domain.FormatOpenAIResponses}
		upstreamRejectGate.Delete(key)
		t.Cleanup(func() { upstreamRejectGate.Delete(key) })
		attempts := &captureAttemptSink{}
		p.SetAttemptLogs(attempts)
		code, _ := postConv(t, p, "ck-1", convNewTurn1, nil)
		require.Equal(t, http.StatusBadRequest, code)
		require.Equal(t, 2, u.n())
		require.NoError(t, p.rec.Close(t.Context()))
		waitStoreLogs(t, logs, 1)
		rows := storeRows(logs)
		require.Len(t, rows, 1)
		require.Equal(t, domain.Err4xx, rows[0].ErrorType)
		require.Len(t, attempts.snapshot(), 1)
		records := fx.records(t)
		require.NotEmpty(t, records)
		require.Equal(t, wantUpstreamRejectWarnMessage, records[0]["msg"])
		require.ElementsMatch(t, upstreamRejectObservedKeys, slices.Collect(maps.Keys(records[0])))
		require.Len(t, records, 2)
		requireFallbackSample(t, records[1], rows[0].RequestID, "openai-responses", "upgrade_426", "codex-pat", 10)
	})

	t.Run("direct HTTP", func(t *testing.T) {
		up, u := newConvUpstream(t)
		p := newConvTestProxy(t, up.URL, convTestOpts{accs: []convTestAcc{{id: 10}}, transport: domain.CodexResponsesTransportHTTP})
		fx := newRejectWarnFixture(t)
		fx.attach(p)
		before := sdkbridge.WSFallbackStatsSnapshot()
		code, _ := postConv(t, p, "ck-1", convNewTurn1, nil)
		require.Equal(t, http.StatusOK, code)
		require.Equal(t, 1, u.n())
		require.False(t, u.wire(t, 0).ws)
		require.Equal(t, before, sdkbridge.WSFallbackStatsSnapshot())
		require.Empty(t, fx.records(t))
	})
}

func TestCodexWSFallbackRetry(t *testing.T) {
	t.Run("direct HTTP", func(t *testing.T) {
		testCodexWSFallbackRetry(t, domain.CodexResponsesTransportHTTP, []int{426, 503, 200}, 1)
	})
	t.Run("two WS fallbacks", func(t *testing.T) {
		t.Cleanup(func() {
			wsFallbackGate.Delete(wsFallbackKey{20, domain.FormatOpenAIChat, sdkbridge.WSFallbackUpgrade426})
		})
		testCodexWSFallbackRetry(t, domain.CodexResponsesTransportWS, []int{426, 503, 426, 200}, 2)
	})
}

func testCodexWSFallbackRetry(t *testing.T, retry domain.CodexResponsesTransport, statuses []int, wantSamples int) {
	testHealthSink.reset()
	u := &convUpstream{statuses: statuses}
	url, reached, resume := u.holdPOST(t, 2)
	logs := &captureLogStore{}
	p := newConvTestProxy(t, url, convTestOpts{
		accs:  []convTestAcc{{id: 10, transport: domain.CodexResponsesTransportWS}, {id: 20, transport: retry}},
		order: []int64{10, 20}, pcs: []domain.ProtocolConvert{domain.ProtocolConvertChatToResp}, logs: logs,
	})
	fx := fallbackLog(t, p, 10, sdkbridge.WSFallbackUpgrade426)
	before := sdkbridge.WSFallbackStatsSnapshot()
	attempts := &captureAttemptSink{}
	p.SetAttemptLogs(attempts)
	done := make(chan *httptest.ResponseRecorder, 1)
	go func() { done <- postChatConv(t, p, fmt.Sprintf(fallbackChatBody, false), nil) }()
	awaitFallbackPOST(t, reached, done)
	beforeRetryCompletes := fx.records(t)
	failed := attempts.snapshot()
	close(resume)
	rec := <-done
	require.Empty(t, beforeRetryCompletes)
	require.Len(t, failed, 1)
	require.EqualValues(t, 10, failed[0].AccountID)
	require.EqualValues(t, 1, failed[0].Ordinal)
	require.Equal(t, 503, failed[0].StatusCode)
	require.Len(t, attempts.snapshot(), 1)
	require.Equal(t, http.StatusOK, rec.Code)
	require.Empty(t, rec.Header().Get(headerUpstreamTransport))
	require.Equal(t, len(statuses), u.n())
	for i, status := range statuses {
		wire := u.wire(t, i)
		require.Equal(t, status == 426, wire.ws)
		if !wire.ws {
			require.Equal(t, http.MethodPost, wire.method)
		}
		accountID := int64(10)
		if i >= 2 {
			accountID = 20
		}
		require.Equal(t, "Bearer "+convPAT(accountID), wire.header.Get("Authorization"))
	}
	before.Upgrade426 += int64(wantSamples)
	require.Equal(t, before, sdkbridge.WSFallbackStatsSnapshot())
	requireConvertedChatUsage(t, p, logs, 1, 20)
	require.Equal(t, failed[0].RequestID, storeRows(logs)[0].RequestID)
	samples := fx.records(t)
	require.Len(t, samples, wantSamples)
	requireFallbackSample(t, samples[0], failed[0].RequestID, "openai-chat", "upgrade_426", "codex-pat", 10)
	if wantSamples == 2 {
		requireFallbackSampleAt(t, samples[1], failed[0].RequestID, "openai-chat", "upgrade_426", "codex-pat", 2, 20, 20)
	}
}

func TestCodexWSFallbackGate(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const format, cred = domain.FormatOpenAIChat, credential.TypeCodexPAT
		event := sdkbridge.WSFallbackEvent{Reason: sdkbridge.WSFallbackPeer1009, Phase: sdkbridge.WSFallbackBusiness, FrameBytes: 99}
		CaptureCodexWSFallback(t.Context(), event) // no dispatch owner
		var missing *dispatchScope
		require.Nil(t, missing.sampleWSFallback(nil, format, cred))
		d := &dispatchScope{attempt: api.Attempt{TemplateID: 31, AccountID: 41, Ordinal: 2}}
		require.Nil(t, d.sampleWSFallback(nil, format, cred))
		ctx := context.WithValue(t.Context(), ctxKeyDispatch{}, d)
		CaptureCodexWSFallback(ctx, event)
		// All contenders read identical by-value facts. Fake time is fixed throughout each wave.
		wave := func() {
			t.Helper()
			var wg sync.WaitGroup
			start := make(chan struct{})
			winners := make(chan wsFallbackSample, 24)
			for range 24 {
				wg.Go(func() {
					<-start
					for _, sample := range d.sampleWSFallback(nil, format, cred) {
						winners <- sample
					}
				})
			}
			synctest.Wait()
			close(start)
			wg.Wait()
			require.Len(t, winners, 1)
			require.Equal(t, wsFallbackSample{event: event, accountID: 41, templateID: 31, ordinal: 2, cred: cred}, <-winners)
		}
		defer wsFallbackGate.Delete(wsFallbackKey{31, format, sdkbridge.WSFallbackPeer1009})
		wave()
		<-time.After(time.Minute - time.Nanosecond)
		other := *d
		other.attempt.AccountID = 42
		other.wsFallback.Phase, other.wsFallback.FrameBytes = sdkbridge.WSFallbackPrewarm, 999
		require.Nil(t, other.sampleWSFallback(nil, format, cred), "account, phase and size must not split a window")
		<-time.After(time.Nanosecond)
		wave()
		for _, k := range []wsFallbackKey{
			{31, format, sdkbridge.WSFallbackLocalOversize},
			{31, domain.FormatOpenAIResponses, sdkbridge.WSFallbackPeer1009},
			{32, format, sdkbridge.WSFallbackPeer1009},
		} {
			defer wsFallbackGate.Delete(k)
			x := *d
			x.attempt.TemplateID, x.wsFallback.Reason = k.templateID, k.reason
			require.Len(t, x.sampleWSFallback(nil, k.format, cred), 1)
		}
	})
}

func suppressedFallback(tb testing.TB) func() {
	tb.Helper()
	const format, cred = domain.FormatOpenAIResponses, credential.TypeSIWC
	d := &dispatchScope{attempt: api.Attempt{TemplateID: 88, AccountID: 10, Ordinal: 1}}
	ctx := context.WithValue(tb.Context(), ctxKeyDispatch{}, d)
	event := sdkbridge.WSFallbackEvent{Reason: sdkbridge.WSFallbackPeer1009, Phase: sdkbridge.WSFallbackBusiness, FrameBytes: 4000}
	tb.Cleanup(func() { wsFallbackGate.Delete(wsFallbackKey{88, format, event.Reason}) })
	CaptureCodexWSFallback(ctx, event)
	require.Len(tb, d.sampleWSFallback(nil, format, cred), 1)
	return func() {
		CaptureCodexWSFallback(ctx, event)
		if d.sampleWSFallback(nil, format, cred) != nil {
			tb.Fatal("second sample inside the window")
		}
	}
}

func TestCodexWSFallbackSuppressedAllocs(t *testing.T) {
	require.LessOrEqual(t, reflect.TypeFor[dispatchScope]().Size(), uintptr(352))
	require.Zero(t, testing.AllocsPerRun(1000, suppressedFallback(t)))
}

func BenchmarkCodexWSFallbackSuppressed(b *testing.B) {
	captureAndSample := suppressedFallback(b)
	for b.Loop() {
		captureAndSample()
	}
}

var escapedFallbackOwner *dispatchScope

func BenchmarkCodexWSFallbackOwner(b *testing.B) {
	for b.Loop() {
		escapedFallbackOwner = &dispatchScope{}
	}
}

func BenchmarkCodexWSFallbackWarn(b *testing.B) {
	logger, err := logx.New("warn", os.DevNull)
	require.NoError(b, err)
	defer logger.Close()
	p := &Proxy{log: logger}
	samples := []wsFallbackSample{{accountID: 10, templateID: 1, ordinal: 1, cred: credential.TypeSIWC,
		event: sdkbridge.WSFallbackEvent{Reason: sdkbridge.WSFallbackPeer1009, Phase: sdkbridge.WSFallbackBusiness, FrameBytes: 4000}}}
	for b.Loop() {
		p.warnWSFallbacks("req-bench", domain.FormatOpenAIResponses, "", samples)
	}
}
