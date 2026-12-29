// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package proxy

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/coder/websocket"
	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/internal/scheduler"
	"github.com/is7qin/c3api/internal/usage"
)

func requireStreamObservation(t *testing.T, row *domain.UsageLog, mask domain.StreamSignals, n int, terminal *bool) {
	t.Helper()
	require.NotNil(t, row.Stream)
	require.Equal(t, mask, row.Stream.Signals)
	require.True(t, row.Stream.BytesKnown)
	require.EqualValues(t, n, row.Stream.BusinessBytes)
	require.Equal(t, terminal, row.Stream.SourceTerminal.Bool())
}

func TestStreamObservationCallers(t *testing.T) {
	const (
		chat     = "/v1/chat/completions"
		messages = "/v1/messages"
		body     = `{"model":"gpt-4o","stream":true,"messages":[{"role":"user","content":"hi"}],"max_tokens":64}`
		stop     = "data: {\"type\":\"message_stop\"}\n\n"
		done     = "data: [DONE]\n\n"
	)
	delta := sseData("", `{"type":"message_delta","delta":{"stop_reason":"end_turn"}}`)
	for _, tc := range []struct {
		name               string
		target             domain.RequestFormat
		dir                domain.ProtocolConvert
		path, body, script string
		terminal           *bool
	}{
		{"chat", domain.FormatOpenAIChat, "", chat, body, done, new(true)},
		{"chat residual", domain.FormatOpenAIChat, "", chat, body, strings.TrimSuffix(done, "\n"), new(false)},
		{"chat finish reason", domain.FormatOpenAIChat, "", chat, body, sseData("", `{"choices":[{"finish_reason":"stop"}]}`), new(false)},
		{"messages", domain.FormatAnthropic, "", messages, body, stop, new(true)},
		{"messages residual", domain.FormatAnthropic, "", messages, body, strings.TrimSuffix(stop, "\n"), new(false)},
		{"images", domain.FormatOpenAIImages, "", "/v1/images/generations", `{"model":"gpt-image-2","stream":true,"prompt":"cat"}`, sseData("", `{"type":"image_generation.completed","data":[{"b64_json":"QUJD"}]}`), nil},
		{"gemini", domain.FormatGemini, "", "/v1beta/models/gemini-2.5-pro:streamGenerateContent", `{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}`, sseData("", `{"candidates":[{"finishReason":"STOP"}]}`), nil},
		{"converted messages", domain.FormatAnthropic, domain.ProtocolConvertChatToMess, chat, body, delta + stop, new(true)},
		{"converted chat", domain.FormatOpenAIChat, domain.ProtocolConvertMessToChat, messages, body, done, new(true)},
		{"converted responses", domain.FormatOpenAIResponses, domain.ProtocolConvertChatToResp, chat, body, sseData("response.completed", t6RespDone), new(true)},
		{"synthetic done", domain.FormatAnthropic, domain.ProtocolConvertChatToMess, chat, body, delta, new(false)},
	} {
		for _, mode := range []string{"short", "success", "uncommitted"} {
			t.Run(tc.name+"/"+mode, func(t *testing.T) {
				var dirs []domain.ProtocolConvert
				if tc.dir != "" {
					dirs = []domain.ProtocolConvert{tc.dir}
				}
				logs, errs := &captureLogStore{}, &captureLogStore{}
				var up *httptest.Server
				if mode == "uncommitted" {
					// A real 200 stream cuts off before its first byte, so the loop owns the row.
					up = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
						w.Header().Set("Content-Type", "text/event-stream")
						w.Header().Set("Content-Length", "1")
						w.WriteHeader(200)
					}))
					t.Cleanup(up.Close)
				} else {
					up = rawSSEUpstream(t, tc.script)
				}
				p := newConvertedTestProxyLogs(t, up.URL, []domain.RequestFormat{tc.target}, dirs, logs, 5*time.Second)
				p.errlog = usage.NewErrLogWorker(usage.ErrLogConfig{QueueSize: 64, FlushInterval: time.Hour}, errs, nil)
				q, flow := wireObserverHarness(t, p)
				r := httptest.NewRequest(http.MethodPost, tc.path, strings.NewReader(tc.body))
				r.Header.Set("Authorization", "Bearer ck-1")
				r.Header.Set("Content-Type", "application/json")
				w := &deliveryCutWriter{frameFailWriter: frameFailWriter{header: http.Header{}}, cut: -1}
				if mode == "short" {
					w.cut = 1
				}
				AIRouter(p).ServeHTTP(w, r)
				us, es := drainSurface(t, p, logs, errs)
				require.Len(t, flow.snapshot(), 1)
				require.Zero(t, q.GlobalInflight())
				require.EqualValues(t, 1, snapshotQualityAttempts(q))
				if mode == "uncommitted" {
					require.Equal(t, 502, w.status, w.body.String())
					require.Empty(t, us)
					require.Len(t, es, 1)
					require.Equal(t, ResultFailed, flow.snapshot()[0].Result)
					require.Equal(t, domain.ErrNetwork, es[0].ErrorType)
					var terminal *bool
					if tc.terminal != nil {
						terminal = new(false)
					}
					requireStreamObservation(t, es[0], 0, 0, terminal)
					return
				}
				require.Equal(t, 200, w.status, w.body.String())
				require.Len(t, us, 1)
				if mode == "success" {
					require.Empty(t, es)
					require.Nil(t, us[0].Stream)
					require.Equal(t, ResultSuccess, flow.snapshot()[0].Result)
					return
				}
				require.Len(t, es, 1)
				require.Equal(t, 1, w.body.Len())
				require.Equal(t, ResultFailed, flow.snapshot()[0].Result)
				require.Equal(t, domain.ErrAbort, es[0].ErrorType)
				requireCommitState(t, es[0], CommitSentAmbiguous)
				requireStreamObservation(t, es[0], 4, 1, tc.terminal)
			})
		}
	}
}

func TestStreamObservationImagesCallback(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
		mask domain.StreamSignals
	}{
		{"success", nil, 0},
		{"generator canceled", context.Canceled, 0},
		{"gateway deadline", context.DeadlineExceeded, 64},
		{"partial", io.ErrUnexpectedEOF, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p, store := newImageStreamTestProxy(t, nil)
			r, w := streamImageReq(t, t.Context())
			events := []domain.ImageStreamEvent{{Type: domain.ImageStreamEventKeepalive}, {Type: domain.ImageStreamEventCompleted, B64JSON: new("QUJD")}}
			var after func(domain.ImageStreamEvent)
			if tc.mask == 64 {
				budget := newH7BudgetCtx(r.Context())
				p.streamBudget = func(context.Context) (context.Context, context.CancelFunc) { return budget, budget.trigger }
				after = func(ev domain.ImageStreamEvent) {
					if ev.Type == domain.ImageStreamEventCompleted {
						budget.trigger()
					}
				}
			}
			_, _, handled, err := p.streamImageGeneration(r.Context(), w, r, "images", 10, time.Now(), streamImageSel(), "gpt-image-2", streamImageCred(), streamImageParams(), fakeStreamGen(events, tc.err, after))
			require.NoError(t, err)
			require.True(t, handled)
			rows := drainLogs(t, p, store)
			require.EqualValues(t, 1, rows[0].CallCount)
			require.EqualValues(t, 5400, rows[0].Cost)
			if tc.err == nil {
				require.Len(t, rows, 1)
				require.Nil(t, rows[0].Stream)
				return
			}
			require.Len(t, rows, 2)
			requireStreamObservation(t, failureRow(t, rows), tc.mask, len("event: image_generation.completed\ndata: {\"b64_json\":\"QUJD\"}\n\n"), nil)
		})
	}
}

// The same Read returns both a frame and an error. A short write or a payload
// rejection stops the relay before it consumes that suffix.
type observationReader struct {
	data string
	err  error
}

func (r observationReader) Read(b []byte) (int, error) { return copy(b, r.data), r.err }

func TestStreamObservationRead(t *testing.T) {
	const done = "data: [DONE]\n\n"
	for _, tc := range []struct {
		name, data string
		err        error
		cut        int
		mask       domain.StreamSignals
		n          int
		terminal   *bool
	}{
		{"consumed", chatNormalFrame, context.Canceled, -1, 32, len(chatNormalFrame), new(false)},
		{"unconsumed", done, context.Canceled, 1, 4, 1, new(true)},
		{"intercept", chatNormalFrame + chatErrFrame, context.Canceled, -1, 0, len(chatNormalFrame), nil},
		{"seen before intercept", done + chatErrFrame, context.Canceled, -1, 0, len(done), new(true)},
		{"prior", done, fmt.Errorf("prior: %w", context.Canceled), -1, 0, len(done), new(true)},
		{"same text", done, errors.New("context canceled"), -1, 0, len(done), new(true)},
		{"supplement fails", chatNormalFrame + chatErrFrame, io.ErrUnexpectedEOF, len(chatNormalFrame), 0, len(chatNormalFrame), nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p, logs, errs := attemptLogProxy(t, "https://cont.invalid", 1, nil)
			sel, err := p.sched.Select(10, domain.FormatOpenAIChat, "gpt-4o")
			require.NoError(t, err)
			sel.Egress = testEgressPool(roundTripperFuncProxy(func(r *http.Request) (*http.Response, error) {
				return &http.Response{Request: r, StatusCode: 200, Header: http.Header{}, Body: io.NopCloser(observationReader{tc.data, tc.err})}, nil
			})).Direct()
			r := chatRequest("ck-1", true)
			w := &deliveryCutWriter{frameFailWriter: frameFailWriter{header: http.Header{}}, cut: tc.cut}
			_, _, handled, _ := (&chatCaller{p}).Call(r.Context(), w, r, "read", 10, time.Now(), sel, "fixture", []byte(`{"model":"gpt-4o","stream":true}`), true)
			require.True(t, handled)
			us, es := drainSurface(t, p, logs, errs)
			require.Len(t, us, 1)
			require.Len(t, es, 1)
			requireStreamObservation(t, es[0], tc.mask, tc.n, tc.terminal)
		})
	}
}

func TestStreamObservationConcurrentRead(t *testing.T) {
	for _, tc := range []struct {
		name string
		mask domain.StreamSignals
	}{
		{"heartbeat write failed", 4 | 32},
		{"ingress canceled", 1 | 32},
		{"ingress deadline", 2 | 32},
		{"stream budget", 64 | 32},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				store := &captureLogStore{}
				tpl := customPatchTpl(t, 1, "http://127.0.0.1", []domain.RequestFormat{domain.FormatOpenAIChat}, "")
				p := newPatchProxy(t, tpl, nil, nil, store, "", roundTripperFuncProxy(func(r *http.Request) (*http.Response, error) {
					r.Body.Close()
					in, out := io.Pipe()
					context.AfterFunc(r.Context(), func() { _ = out.CloseWithError(context.Canceled) })
					return &http.Response{Request: r, StatusCode: 200, Header: http.Header{}, Body: in}, nil
				}))
				r := chatRequest("ck-1", true)
				w := &frameFailWriter{header: http.Header{}, failFrom: 1}
				switch tc.name {
				case "heartbeat write failed":
					p.cfg.StreamKeepaliveInterval = time.Second
				case "ingress canceled":
					ctx, cancel := context.WithCancel(r.Context())
					defer cancel()
					time.AfterFunc(time.Second, cancel)
					r = r.WithContext(ctx)
				case "ingress deadline":
					ctx, cancel := context.WithTimeout(r.Context(), time.Second)
					defer cancel()
					r = r.WithContext(ctx)
				case "stream budget":
					p.cfg.UpstreamStreamTimeout = time.Second
				}
				p.HandleChat(w, r)
				rows := drainLogs(t, p, store)
				require.Len(t, rows, 1)
				require.Equal(t, domain.ErrAbort, rows[0].ErrorType)
				requireStreamObservation(t, rows[0], tc.mask, 0, new(false))
			})
		})
	}
}

func TestStreamObservationManagedRead(t *testing.T) {
	for _, mode := range []string{"ws", "1009", "426", "http"} {
		t.Run(mode, func(t *testing.T) {
			ws := &codexWSUpstream{last: 200, frameScript: []string{}, closeCode: websocket.StatusMessageTooBig}
			up := newCodexWSServer(t, ws)
			synctest.Test(t, func(t *testing.T) {
				if mode == "ws" {
					ws.onCreate = func(c *websocket.Conn) { _, _, _ = c.Read(t.Context()) }
				}
				tr := domain.CodexResponsesTransportWS
				if mode == "http" {
					tr = domain.CodexResponsesTransportHTTP
				}
				posts := 0
				f := newRetryFixture(t, roundTripperFuncProxy(func(r *http.Request) (*http.Response, error) {
					if r.Method == http.MethodGet {
						if mode == "426" {
							return &http.Response{Request: r, StatusCode: 426, Header: http.Header{}, Body: http.NoBody}, nil
						}
						return pressureUpgrade(up.Config.Handler).RoundTrip(r)
					}
					posts++
					in, out := io.Pipe()
					context.AfterFunc(r.Context(), func() { _ = out.CloseWithError(context.Canceled) })
					return &http.Response{Request: r, StatusCode: 200, Header: http.Header{}, Body: in}, nil
				}), tr, 2, true)
				q, flow := wireObserverHarness(t, f.Proxy)
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				time.AfterFunc(time.Second, cancel) // synctest: both relay and peer are blocked in Read
				f.serve(contResponsesReq(retryRequest).WithContext(ctx))
				us, es := drainSurface(t, f.Proxy, &f.logs, &f.errs)
				require.Empty(t, us)
				require.Len(t, es, 1)
				require.Equal(t, 200, es[0].StatusCode)
				require.Equal(t, domain.ErrAbort, es[0].ErrorType)
				require.Empty(t, f.attempts.snapshot())
				require.Len(t, flow.snapshot(), 1)
				require.Equal(t, ResultClientCancel, flow.snapshot()[0].Result)
				require.Zero(t, snapshotQualityAttempts(q))
				require.Zero(t, q.GlobalInflight())
				require.Zero(t, f.sched.RuleEventsSubmitted())
				f.requireReleased(t)
				if mode == "ws" {
					require.Zero(t, posts)
					requireStreamObservation(t, es[0], 1|16, 0, new(false))
				} else {
					require.Equal(t, 1, posts)
					requireStreamObservation(t, es[0], 1|32, 0, new(false))
				}
			})
		})
	}
}

func TestStreamObservationDispatchBeforeOutput(t *testing.T) {
	for _, tc := range []struct {
		name   string
		stream bool
		want   *domain.StreamObservation
	}{
		{"cancel", true, &domain.StreamObservation{Signals: 1}},
		{"deadline", true, &domain.StreamObservation{Signals: 2}},
		{"nonstream", false, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sink := &captureAttemptSink{}
			p, logs, errs := attemptLogProxy(t, "https://cont.invalid", 2, sink)
			const format = domain.FormatOpenAIChat
			sel, plan, attempt, err := p.selectWithPlan(10, format, "gpt-4o", scheduler.AttemptPlanIdentity{RequestID: "cancel", UserID: 1}, scheduler.Execution{})
			require.NoError(t, err)
			ctx, cancel := context.WithCancel(t.Context())
			cancel()
			if tc.name == "deadline" {
				ctx, cancel = context.WithDeadline(t.Context(), time.Time{})
				defer cancel()
			}
			r := chatReq("ck-1").WithContext(ctx)
			p.failoverLoopWithPlan(ctx, httptest.NewRecorder(), r, format, "cancel", 10, time.Now(), "gpt-4o", nil,
				sel, plan, attempt, attemptState{stream: tc.stream}, rejectedPipelineAttempt{}, &httpSink{}, false)
			us, es := drainSurface(t, p, logs, errs)
			require.Empty(t, us)
			require.Len(t, es, 1)
			require.Equal(t, 499, es[0].StatusCode)
			require.Equal(t, tc.want, es[0].Stream)
			require.Len(t, sink.snapshot(), 1)
			require.Equal(t, "client_cancel", sink.snapshot()[0].Outcome)
			require.Zero(t, p.sched.RuleEventsSubmitted())
		})
	}
}

func TestStreamObservationDispatch(t *testing.T) {
	t.Run("new attempt without output replaces previous evidence", func(t *testing.T) {
		f, sends := newStaticFailureFixture(t, preDeliveryReply{200, boundaryMeta}, preDeliveryReply{400, `{}`})
		w := f.serve(contResponsesReq(retryRequest))
		require.Equal(t, 400, w.Code)
		require.Equal(t, 2, sends.attempts())
		row := f.drain(t, 2, 400)
		require.Nil(t, row.Stream)
		require.Equal(t, new(int16(2)), row.AttemptOrdinal)
	})
	t.Run("retry success", func(t *testing.T) {
		f, sends := boundaryHTTP(t, "native", boundaryMeta, preDeliveryOKScript)
		f.serve(contResponsesReq(retryRequest))
		require.Equal(t, 2, sends.attempts())
		require.Nil(t, f.drain(t, 1, 200).Stream)
	})
	t.Run("cancel during retry admission", func(t *testing.T) {
		f, sends := boundaryHTTP(t, "native", boundaryMeta, preDeliveryOKScript)
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		f.SetAttemptLogs(retryInterrupt{&f.attempts, cancel})
		f.serve(contResponsesReq(retryRequest).WithContext(ctx))
		require.Equal(t, 1, sends.attempts())
		row := f.drain(t, 1, 499)
		require.Nil(t, row.AttemptOrdinal)
		require.Nil(t, row.Stream, "retry admission does not own the preceding open stream")
	})
	t.Run("rejected before classification", func(t *testing.T) {
		f, _ := boundaryHTTP(t, "native", sseData("error", `{"type":"error","error":{"code":"invalid_prompt"}}`))
		f.serve(contResponsesReq(retryRequest))
		requireStreamObservation(t, f.drain(t, 1, 400), 0, 0, nil)
	})
	for _, lane := range []string{"native", "codex"} {
		t.Run(lane+"/cancel on release", func(t *testing.T) {
			f, sends := boundaryHTTP(t, lane, boundaryMeta, preDeliveryOKScript)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			// The loop releases this uncommitted writer before the disconnect gate.
			f.streamBudget = func(parent context.Context) (context.Context, context.CancelFunc) {
				budget, stop := context.WithCancel(parent)
				return budget, func() { stop(); cancel() }
			}
			f.serve(contResponsesReq(retryRequest).WithContext(ctx))
			require.Equal(t, 1, sends.attempts())
			requireStreamObservation(t, f.drain(t, 1, 499), 1, 0, new(false))
		})
		t.Run(lane+"/bound", func(t *testing.T) {
			prefix := strings.Repeat(boundaryMeta, 65)
			f, sends := boundaryHTTP(t, lane, prefix, preDeliveryOKScript)
			w := f.serve(contResponsesReq(retryRequest))
			require.True(t, strings.HasPrefix(w.Body.String(), prefix+"event: error\n"))
			require.Equal(t, 1, sends.attempts())
			us, es := drainSurface(t, f.Proxy, &f.logs, &f.errs)
			require.Empty(t, us)
			require.Len(t, es, 1)
			require.Equal(t, new(int16(1)), es[0].AttemptOrdinal)
			requireStreamObservation(t, es[0], 0, 0, new(false))
			f.requireReleased(t)
		})
	}
}
