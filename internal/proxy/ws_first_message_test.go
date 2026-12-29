// SPDX-License-Identifier: AGPL-3.0-or-later
package proxy

import (
	"bufio"
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
	"testing/synctest"
	"time"

	"github.com/coder/websocket"
	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/internal/usage"
)

const (
	firstTimeoutKey = "ws_first_message_timeout_total"
	firstContextKey = "ws_first_message_context_done_total"
	firstReadKey    = "ws_first_message_read_error_total"
)

func requireWSFirstMessage(t *testing.T, p *Proxy, want string) {
	t.Helper()
	s := NewAdmissionStats(p).Stats().(map[string]int64)
	sum := s[firstTimeoutKey] + s[firstContextKey] + s[firstReadKey]
	if want == "" {
		require.Zero(t, sum)
		return
	}
	require.EqualValues(t, 1, sum)
	require.EqualValues(t, 1, s[want], "%v", s)
}

// Exercise the real client and upgrade; retain the underlying pipe only to split a message.
func openFirstMessage(t *testing.T, handle http.HandlerFunc) (*websocket.Conn, net.Conn, <-chan struct{}) {
	t.Helper()
	done := make(chan struct{})
	gw := pressureUpgrade(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer close(done)
		handle(w, r)
	}))
	var wire net.Conn
	rt := roundTripperFuncProxy(func(r *http.Request) (*http.Response, error) {
		resp, err := gw.RoundTrip(r)
		if err == nil {
			wire = resp.Body.(net.Conn)
		}
		return resp, err
	})
	c, _, err := websocket.Dial(t.Context(), "ws://fixture/v1/responses", &websocket.DialOptions{
		HTTPClient: &http.Client{Transport: rt}, HTTPHeader: http.Header{"Authorization": {"Bearer ck-1"}},
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = c.CloseNow() })
	synctest.Wait()
	return c, wire, done
}

// Masked text "{}", FIN clear: valid JSON isn't a complete message.
var firstFragment = []byte{0x01, 0x82, 1, 2, 3, 4, '{' ^ 1, '}' ^ 2}

func TestWSFirstMessageAccounting(t *testing.T) {
	for _, tc := range []struct{ name, want string }{
		{"early close", firstReadKey}, {"capture off", firstReadKey}, {"timeout", firstTimeoutKey},
		{"parent cancel", firstContextKey}, {"parent deadline", firstContextKey},
		{"fragment", firstReadKey}, {"read limit", firstReadKey}, {"shutdown", firstReadKey},
		{"empty", ""}, {"invalid JSON", ""}, {"duplicate model", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				f := newAdmissionRoute(t, domain.FormatOpenAIResponsesWS)
				quality, flow := wireObserverHarness(t, f.Proxy)
				before, ok := f.sched.Runtime(1)
				require.True(t, ok)
				key := quotaKeyWith(1000)
				key.UserMaxConc, key.KeyMaxConc = 1, 1
				f.auth.Upsert("ck-1", key)
				f.cfg.BillingCapture, f.cfg.UsageCapture = true, tc.name != "capture off"
				var usageLogs captureLogStore
				var quota captureQuotaWriter
				f.rec = usage.New(usage.UsageConfig{QuotaWriter: &quota}, &usageLogs, nil)

				parent, cancel := context.WithCancel(t.Context())
				defer cancel()
				if tc.name == "parent deadline" {
					var stop context.CancelFunc
					parent, stop = context.WithTimeout(parent, time.Second)
					defer stop()
				}
				c, wire, done := openFirstMessage(t, func(w http.ResponseWriter, r *http.Request) {
					f.HandleResponsesWS(w, r.WithContext(parent))
				})
				f.wsConns.mu.Lock()
				live := len(f.wsConns.conns)
				f.wsConns.mu.Unlock()
				require.Equal(t, 1, live)
				require.EqualValues(t, 1, f.Inflight())
				require.EqualValues(t, 1, f.auth.InFlightUsers()[1])
				require.EqualValues(t, 1, f.auth.gate.store.Load().keys[1].Load())
				requireWSFirstMessage(t, f.Proxy, "")
				switch tc.name {
				case "timeout":
					<-time.After(60*time.Second - time.Nanosecond)
					synctest.Wait()
					requireWSFirstMessage(t, f.Proxy, "")
					require.EqualValues(t, 1, f.Inflight())
					<-time.After(time.Nanosecond)
				case "parent cancel":
					cancel()
				case "parent deadline":
					<-parent.Done()
				case "fragment":
					_, err := wire.Write(firstFragment)
					require.NoError(t, err)
					synctest.Wait()
					requireWSFirstMessage(t, f.Proxy, "")
					// A Close frame interrupts Read. A bare EOF between fragments
					// can instead be returned as a successful Read by the transport.
					require.NoError(t, c.Close(websocket.StatusGoingAway, ""))
				case "read limit":
					require.NoError(t, c.Write(t.Context(), websocket.MessageBinary, make([]byte, (16<<20)+1)))
					readResponsesWSClose(t, c, websocket.StatusMessageTooBig)
				case "shutdown":
					f.StopAdmission()
					f.CloseAllWS(t.Context())
				case "empty", "invalid JSON", "duplicate model":
					data, detail := "", "invalid JSON"
					if tc.name == "invalid JSON" {
						data = "{"
					} else if tc.name == "duplicate model" {
						data, detail = `{"model":"x","model":"y"}`, "duplicate model key"
					}
					require.NoError(t, c.Write(t.Context(), websocket.MessageText, []byte(data)))
					require.Contains(t, string(readResponsesWSFrame(t, c)), detail)
					readResponsesWSClose(t, c, websocket.StatusNormalClosure)
				default:
					require.NoError(t, c.Close(websocket.StatusNormalClosure, ""))
				}
				waitAdmissionWSDone(t, done)
				require.Empty(t, f.wsConns.conns)
				require.Zero(t, f.Inflight())
				require.Zero(t, f.auth.InFlightUsers()[1])
				require.Zero(t, f.auth.gate.store.Load().keys[1].Load())
				requireGateDepth(t, f.Proxy, 0, 0)
				requireNoAccount(t, f.Proxy, "")
				after, ok := f.sched.Runtime(1)
				require.True(t, ok)
				require.Equal(t, before, after)
				require.Empty(t, f.calls)
				require.Empty(t, f.attempts.snapshot())
				require.Empty(t, flow.snapshot())
				require.Zero(t, quality.GlobalInflight())
				require.Zero(t, snapshotQualityAttempts(quality))
				require.Zero(t, f.sched.RuleEventsSubmitted())
				us, es := drainSurface(t, f.Proxy, &usageLogs, &f.logs)
				require.Zero(t, (&proxyQuotaProbe{f.Proxy}).consumed())
				require.Empty(t, quota.total)
				require.Empty(t, us, "usage=%d errors=%d", len(us), len(es))
				require.Empty(t, es)
				requireWSFirstMessage(t, f.Proxy, tc.want)
			})
		})
	}
}

// Return an already-read final continuation header only after the first read's
// deadline closed the socket. The message reader can still complete with EOF.
type pendingFirstFIN struct {
	net.Conn
	release <-chan struct{}
}

func (c pendingFirstFIN) Read(p []byte) (int, error) {
	n, err := c.Conn.Read(p)
	if n == 6 && p[0] == 0x80 {
		<-c.release
	}
	return n, err
}

type pendingFINUpgrade struct {
	http.ResponseWriter
	release <-chan struct{}
}

func (w pendingFINUpgrade) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	conn, rw, err := w.ResponseWriter.(http.Hijacker).Hijack()
	return pendingFirstFIN{conn, w.release}, rw, err
}

func TestWSFirstMessageSuccessAtDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newAdmissionRoute(t, domain.FormatOpenAIResponsesWS)
		release := make(chan struct{})
		_, wire, done := openFirstMessage(t, func(w http.ResponseWriter, r *http.Request) {
			f.HandleResponsesWS(pendingFINUpgrade{w, release}, r)
		})
		_, err := wire.Write(firstFragment)
		require.NoError(t, err)
		synctest.Wait()
		_, err = wire.Write([]byte{0x80, 0x80, 1, 2, 3, 4}) // empty, masked final continuation
		require.NoError(t, err)
		start := time.Now()
		require.NoError(t, wire.SetReadDeadline(start.Add(61*time.Second)))
		_, err = wire.Read(make([]byte, 1))
		close(release)
		require.ErrorIs(t, err, io.EOF)
		require.Equal(t, 60*time.Second, time.Since(start))
		waitAdmissionWSDone(t, done)
		requireWSFirstMessage(t, f.Proxy, "")
		// A complete {} reaches normal missing-model rejection despite the expired read ctx.
		_, rows := drainSurface(t, f.Proxy, &captureLogStore{}, &f.logs)
		require.Len(t, rows, 1)
		require.Equal(t, 404, rows[0].StatusCode)
		require.Equal(t, domain.ErrNoAccount, rows[0].ErrorType)
	})
}

func TestWSFirstMessageBoundaries(t *testing.T) {
	t.Run("upgrade rejected", func(t *testing.T) {
		p := admissionGateProxy(t, 1, 1)
		r := httptest.NewRequest(http.MethodGet, "/v1/responses", nil)
		r.Header.Set("Authorization", "Bearer ck-1")
		r.Header.Set("Connection", "Upgrade")
		r.Header.Set("Upgrade", "websocket")
		w := httptest.NewRecorder()
		p.HandleResponsesWS(w, r)
		require.GreaterOrEqual(t, w.Code, 400)
		require.Zero(t, p.Inflight())
		requireWSFirstMessage(t, p, "")
	})
	t.Run("close while queued", func(t *testing.T) {
		f, hooks := newAdmissionWS(t, 1)
		f.hold(t, domain.FormatOpenAIResponsesWS)
		c, done := f.openWS(t, admissionWSFirst)
		f.parkedWS(t, hooks)
		require.NoError(t, c.CloseNow())
		f.wsRejection(t, hooks, done, 499)
		requireWSFirstMessage(t, f.Proxy, "")
	})
	t.Run("close after completed round", func(t *testing.T) {
		up := fakeResponsesWS(t, &fakeWSHooks{})
		defer up.Close()
		f := &admissionFixture{}
		f.Proxy = newTestProxyFormatLogs(t, up.URL, domain.FormatOpenAIResponsesWS, &f.logs)
		c, done := f.openWS(t, admissionWSFirst)
		readResponsesWSFrame(t, c) // created
		readResponsesWSFrame(t, c) // delta
		require.JSONEq(t, responsesWSCompletedFrame, string(readResponsesWSFrame(t, c)))
		require.NoError(t, c.Close(websocket.StatusNormalClosure, ""))
		waitAdmissionWSDone(t, done)
		rows, _ := drainSurface(t, f.Proxy, &f.logs, &captureLogStore{})
		require.Len(t, rows, 1)
		require.Equal(t, 200, rows[0].StatusCode)
		require.EqualValues(t, 11, rows[0].TotalTokens)
		requireWSFirstMessage(t, f.Proxy, "")
	})
}

// Include the real in-memory upgrade and wait for the handler, not just peer close.
func BenchmarkWSFirstMessageFailure(b *testing.B) {
	p := admissionGateProxy(b, 1, 1)
	p.cfg.UsageCapture = true
	p.rec = usage.New(usage.UsageConfig{BatchSize: 100}, noopLogStore{}, nil)
	p.errlog = usage.NewErrLogWorker(usage.ErrLogConfig{QueueSize: 4096}, noopErrLogStore{}, nil)
	done := make(chan struct{})
	gw := pressureUpgrade(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p.HandleResponsesWS(w, r)
		done <- struct{}{}
	}))
	opts := &websocket.DialOptions{HTTPClient: &http.Client{Transport: gw}, HTTPHeader: http.Header{"Authorization": {"Bearer ck-1"}}}
	b.ReportAllocs()
	for b.Loop() {
		c, _, err := websocket.Dial(b.Context(), "ws://fixture/v1/responses", opts)
		if err != nil {
			b.Fatal(err)
		}
		if err := c.Close(websocket.StatusNormalClosure, ""); err != nil {
			b.Fatal(err)
		}
		<-done
	}
	stats := NewAdmissionStats(p).Stats().(map[string]int64)
	failures := stats[firstReadKey] + stats[firstContextKey] + stats[firstTimeoutKey]
	b.ReportMetric(float64(failures)/float64(b.N), "first-failures/op")
	b.ReportMetric(float64(p.rec.Pending())/float64(b.N), "usage/op")
	b.ReportMetric(float64(p.errlog.Queued()+int(p.errlog.DroppedExempt()))/float64(b.N), "errlogs/op")
	require.NoError(b, p.rec.Close(b.Context()))
	require.NoError(b, p.errlog.Close(b.Context()))
}
