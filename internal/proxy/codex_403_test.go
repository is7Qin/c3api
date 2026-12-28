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
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/credential"
	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/internal/scheduler"
	"github.com/is7qin/c3api/internal/sdkbridge"
)

func codex403Fixture(t *testing.T) *rejectWarnFixture {
	t.Helper()
	resetUpstreamRejectGate()
	t.Cleanup(resetUpstreamRejectGate)
	fx := newRejectWarnFixture(t)
	testProxyLog = fx.logger
	t.Cleanup(func() { testProxyLog = nil })
	return fx
}

func (f *rejectWarnFixture) codex403Records(t *testing.T) []map[string]any {
	t.Helper()
	var evidence []map[string]any
	for _, rec := range f.records(t) {
		if rec["msg"] == "codex responses 403 evidence" {
			evidence = append(evidence, rec)
		}
	}
	return evidence
}

func TestCodex403EvidenceOAuthLanes(t *testing.T) {
	refresh := newCodexWSRefreshMock(t)
	const oauth = credential.TypeCodexOAuth
	testCodex403Lanes(t, oauth)
	t.Run("event", func(t *testing.T) { testCodex403Event(t, oauth, false) })
	t.Run("after delivery", func(t *testing.T) { testCodex403Event(t, oauth, true) })
	t.Run("cancel", func(t *testing.T) { testCodex403CallerCanceled(t, oauth) })
	t.Run("fatal then ordinary", func(t *testing.T) { testCodex403PerAttempt(t, oauth) })
	require.Zero(t, refresh.callsN())
}

func codex403Account(typ credential.Type, id int64) *domain.AccountExt {
	if typ == credential.TypeCodexOAuth {
		return codexOAuthExt(id, fmt.Sprintf("private-at-%d", id), "private-rt")
	}
	return codexPATExt(id, fmt.Sprintf("private-pat-%d", id))
}

func requireUnknownDial403(t *testing.T, rec map[string]any) {
	t.Helper()
	for _, field := range []string{"dial_vs_sdk", "dial_vs_snapshot", "dial_vs_local_commit", "dial_auth_hint", "dial_error_hint", "dial_challenge", "dial_length"} {
		require.Equal(t, "unknown", rec[field], field)
	}
}

func TestCodex403EvidenceSIWC(t *testing.T) {
	fx := codex403Fixture(t)
	up, wire := newCodexHTTPUpstream(t, codexHTTPStep{status: 403})
	testEgressRoundTripper = newFirstFrameGuardTransport(t, up.URL)
	t.Cleanup(func() { testEgressRoundTripper = nil })
	p, _ := newTestCodexRespProxy(t, credential.TypeSIWC,
		map[int64]*domain.AccountExt{10: siwcGuardExt(10, "private-at", "private-rt")},
		up.URL, nil, nil, &captureLogStore{}, withCodexResponsesTransport(domain.CodexResponsesTransportWS))
	srv := httptest.NewServer(AIRouter(p))
	defer srv.Close()
	r := postResponses(t, srv, `{"model":"gpt-4o","input":"hi"}`)
	defer r.Body.Close()
	require.Equal(t, http.StatusBadGateway, r.StatusCode)
	require.Equal(t, 1, wire.callsN())
	records := fx.codex403Records(t)
	require.Len(t, records, 1)
	require.Equal(t, "ws_upgrade", records[0]["stage"])
	requireUnknownDial403(t, records[0])
}

func TestCodex403EvidenceLanes(t *testing.T) {
	testCodex403Lanes(t, credential.TypeCodexPAT)
}

func testCodex403Lanes(t *testing.T, typ credential.Type) {
	const rejection = `{"error":{"message":"upstream rejected request","type":"upstream_error"}}`
	const body403 = `{"error":{"code":"model_not_found"}}`
	for _, tc := range []struct {
		name, entry, selected, stage, refreshed string
		template                                domain.CodexResponsesTransport
		converted                               bool
		body                                    string
	}{
		{"upgrade stream", "rest_stream", "ws", "ws_upgrade", "no", "ws", false, ""},
		{"upgrade nonstream", "rest_nonstream", "ws", "ws_upgrade", "no", "ws", false, ""},
		{"inbound WS ignores HTTP template", "ws_dial", "ws", "ws_upgrade", "no", "http", false, ""},
		{"HTTP empty", "rest_nonstream", "http", "sdk_http_error", "unknown", "", false, ""},
		{"HTTP body", "rest_stream", "http", "sdk_http_error", "unknown", "http", false, body403},
		{"converted HTTP stream", "rest_stream", "http", "sdk_http_error", "unknown", "http", true, ""},
		{"converted HTTP nonstream", "rest_nonstream", "http", "sdk_http_error", "unknown", "http", true, ""},
		{"converted WS stream", "rest_stream", "ws", "ws_upgrade", "no", "ws", true, ""},
		{"converted WS nonstream", "rest_nonstream", "ws", "ws_upgrade", "no", "ws", true, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			testHealthSink.reset()
			fx := codex403Fixture(t)
			attempts := &captureAttemptSink{}
			wsCtx, cancel := context.WithCancel(t.Context())
			defer cancel()
			var afterTerminal atomic.Bool
			testCodexWarnGate = sdkbridge.NewWarnGate(time.Minute, func() time.Time {
				if tc.entry == "ws_dial" {
					afterTerminal.Store(wsCtx.Err() != nil)
				} else {
					afterTerminal.Store(len(attempts.snapshot()) == 1)
				}
				return time.Date(2026, 8, 13, 0, 0, 0, 0, time.UTC)
			})
			t.Cleanup(func() { testCodexWarnGate = nil })
			up, mock := newCodexHTTPUpstream(t, codexHTTPStep{status: 403, body: tc.body})
			logs := &captureLogStore{}
			ext := codex403Account(typ, 10)
			ext.SnapshotRowXID = 704
			p, failures := newTestCodexRespProxy(t, typ,
				map[int64]*domain.AccountExt{10: ext}, up.URL, nil, nil, logs, withCodexResponsesTransport(tc.template),
				func(tpl *domain.Template, acc *domain.Account, _ *scheduler.Config) {
					acc.IdentityRevision, acc.FailureEpoch = 5, 9
					if tc.entry == "ws_dial" {
						tpl.SupportedFormats = []domain.RequestFormat{domain.FormatOpenAIResponsesWS}
					}
				})
			p.SetAttemptLogs(attempts)
			wsDone := make(chan struct{})
			router := AIRouter(p)
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if tc.entry == "ws_dial" {
					defer close(wsDone)
					r = r.WithContext(wsCtx)
				}
				router.ServeHTTP(w, r)
			}))
			defer srv.Close()
			headers := map[string]string{"X-Request-Id": "private-id", "Session-Id": "private-session"}
			stream := tc.entry == "rest_stream"
			switch {
			case tc.entry == "ws_dial":
				c := dialResponsesWSHeaders(t, srv, http.Header{"Authorization": {"Bearer ck-1"}, "X-Request-Id": {"private-id"}})
				defer c.CloseNow()
				require.NoError(t, c.Write(context.Background(), websocket.MessageText,
					[]byte(`{"type":"response.create","model":"gpt-4o","input":"private-input"}`)))
				require.Equal(t, `{"error":{"message":"upstream rejected request"},"type":"error"}`, string(readResponsesWSFrame(t, c)))
				// 错误帧已读、关闭握手未完成：此时取消不能抹掉拨号时已具备的资格。
				cancel()
				readResponsesWSClose(t, c, websocket.StatusNormalClosure)
				select {
				case <-wsDone:
				case <-time.After(10 * time.Second):
					t.Fatal("WS handler did not exit")
				}
			case tc.converted:
				key := activeKey(1, 1, 10)
				key.ProtocolConverts = []domain.ProtocolConvert{domain.ProtocolConvertChatToResp}
				p.auth.Upsert("ck-1", key)
				r := postChatConv(t, p, fmt.Sprintf(`{"model":"gpt-4o","messages":[{"role":"user","content":"private-input"}],"stream":%t}`, stream), headers)
				require.Equal(t, http.StatusBadGateway, r.Code)
				require.Equal(t, rejection+"\n", r.Body.String())
				require.Empty(t, r.Header().Get(headerUpstreamTransport))
			default:
				r := postResponsesWithHeaders(t, srv, fmt.Sprintf(`{"model":"gpt-4o","input":"private-input","stream":%t}`, stream), headers)
				defer r.Body.Close()
				b, err := io.ReadAll(r.Body)
				require.NoError(t, err)
				require.Equal(t, http.StatusBadGateway, r.StatusCode)
				require.Equal(t, rejection+"\n", string(b))
				require.Equal(t, tc.selected, r.Header.Get(headerUpstreamTransport))
			}
			calls := mock.callsN()
			require.Equal(t, 1, calls)
			require.Equal(t, codexOfficialRespPath, mock.path(0))
			require.Zero(t, recorderCalls(failures))
			require.Empty(t, testHealthSink.throttlesFor(10))
			rows := codexFatalRows(t, p, logs, 1)
			require.Len(t, rows, 1)
			require.Equal(t, logTracks{errs: 1}, trackRows(rows))
			row := rows[0]
			require.Equal(t, domain.Err4xx, row.ErrorType)
			require.Equal(t, http.StatusForbidden, row.StatusCode)
			require.NotEmpty(t, row.RequestID)
			require.NotEqual(t, "private-id", row.RequestID)
			require.NotNil(t, row.ErrorMessage)
			shape, family := "empty", "unknown"
			switch {
			case tc.entry == "ws_dial":
				require.Contains(t, *row.ErrorMessage, "403")
			case tc.body != "":
				require.Equal(t, tc.body, *row.ErrorMessage)
				shape, family = "json", "endpoint"
			default:
				require.Equal(t, "codexsdk: upstream HTTP 403", *row.ErrorMessage)
			}
			var evidence, generic []map[string]any
			for _, rec := range fx.records(t) {
				switch rec["msg"] {
				case "codex responses 403 evidence":
					evidence = append(evidence, rec)
				case wantUpstreamRejectWarnMessage:
					generic = append(generic, rec)
				}
			}
			if tc.body != "" {
				require.Len(t, generic, 1)
				require.Equal(t, row.RequestID, generic[0]["request_id"])
			} else {
				require.Empty(t, generic)
			}
			require.Len(t, evidence, 1)
			rec := evidence[0]
			require.NotContains(t, fmt.Sprint(rec), "private-")
			require.Equal(t, "warn", rec["level"])
			require.Equal(t, "fixture", rec["instance_src"])
			require.Equal(t, row.RequestID, rec["request_id"])
			require.Equal(t, float64(10), rec["account_id"])
			require.Equal(t, float64(5), rec["source_identity_revision"])
			require.Equal(t, float64(9), rec["source_failure_epoch"])
			require.Equal(t, float64(704), rec["snapshot_row_xid"])
			require.Equal(t, true, rec["entry_current"])
			require.Equal(t, false, rec["entry_rotation_committed"])
			require.Equal(t, tc.entry, rec["entrypoint"])
			require.Equal(t, tc.selected, rec["selected_transport"])
			require.Equal(t, tc.stage, rec["stage"])
			require.Equal(t, tc.refreshed, rec["dial_refreshed"])
			// 本夹具在首次请求就拒绝；不能单凭 sdk_http_error 推断实际链路。
			require.Equal(t, tc.selected == "ws", len(mock.body(0)) == 0, "upgrade carries no POST body")
			require.Equal(t, shape, rec["body_shape"])
			require.Equal(t, family, rec["declared_family"])
			require.True(t, afterTerminal.Load(), "403 gate ran before attempt record or WS terminal handling")
			require.Zero(t, row.Cost)
			if tc.entry == "ws_dial" {
				require.Empty(t, attempts.snapshot(), "native WS handles the refusal before returning to the loop")
			} else {
				attempt := attempts.snapshot()
				require.Len(t, attempt, 1)
				require.Equal(t, row.RequestID, attempt[0].RequestID)
				require.Equal(t, 403, attempt[0].StatusCode)
			}
			if typ == credential.TypeCodexOAuth && tc.stage == "ws_upgrade" {
				require.True(t, mock.auth(0) == "Bearer private-at-10")
				require.Equal(t, "same", rec["dial_vs_sdk"])
				require.Equal(t, "same", rec["dial_vs_snapshot"])
				require.Equal(t, "unknown", rec["dial_vs_local_commit"])
				require.Equal(t, "absent", rec["dial_auth_hint"])
				require.Equal(t, "absent", rec["dial_error_hint"])
				require.Equal(t, "neither", rec["dial_challenge"])
				require.Equal(t, "zero", rec["dial_length"])
			} else {
				requireUnknownDial403(t, rec)
			}
		})
	}
}

const codex403Frame = `{"type":"error","status":403,"error":{"message":"denied"}}`

func TestCodex403EvidenceUpgradedErrorFrame(t *testing.T) {
	testCodex403Event(t, credential.TypeCodexPAT, false)
}

func TestCodex403EvidenceAfterDelivery(t *testing.T) {
	testCodex403Event(t, credential.TypeCodexPAT, true)
}

func testCodex403Event(t *testing.T, typ credential.Type, delivered bool) {
	fx := codex403Fixture(t)
	frames := []string{codex403Frame}
	if delivered {
		frames = []string{t6RespCreated, codexWSContentDeltaFrame, codex403Frame}
	}
	up, mock := newCodexWSScriptUpstream(t, frames...)
	p, failures := newTestCodexRespProxy(t, typ, map[int64]*domain.AccountExt{10: codex403Account(typ, 10)},
		up.URL, nil, nil, &captureLogStore{}, withCodexResponsesTransport(domain.CodexResponsesTransportWS))
	pinWSRoute(p, 10)
	srv := httptest.NewServer(AIRouter(p))
	defer srv.Close()
	if delivered {
		resp, body := postStreamResponses(t, srv)
		require.Equal(t, http.StatusOK, resp.StatusCode)
		require.Contains(t, string(body), `"delta":"hi"`)
		require.Equal(t, 1, mock.upgradesN())
		require.Zero(t, recorderCalls(failures))
		require.Empty(t, fx.codex403Records(t))
		return
	}
	resp := postResponses(t, srv, `{"model":"gpt-4o","input":"hi","stream":false}`)
	defer resp.Body.Close()
	require.Equal(t, http.StatusBadGateway, resp.StatusCode)
	require.Equal(t, 1, mock.upgradesN())
	require.Len(t, mock.framesSnapshot(), 1, "upgrade succeeded before the error frame")
	require.Zero(t, recorderCalls(failures))
	records := fx.codex403Records(t)
	require.Len(t, records, 1)
	require.Equal(t, "rest_nonstream", records[0]["entrypoint"])
	require.Equal(t, "ws", records[0]["selected_transport"])
	require.Equal(t, "sdk_http_error", records[0]["stage"])
	require.Equal(t, "unknown", records[0]["dial_refreshed"])
	requireUnknownDial403(t, records[0])
}

func TestCodex403EvidenceCallerCanceled(t *testing.T) {
	testCodex403CallerCanceled(t, credential.TypeCodexPAT)
}

func testCodex403CallerCanceled(t *testing.T, typ credential.Type) {
	for _, stream := range []bool{false, true} {
		t.Run(fmt.Sprintf("stream=%t", stream), func(t *testing.T) {
			fx := codex403Fixture(t)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			calls := 0
			testEgressRoundTripper = roundTripperFuncProxy(func(r *http.Request) (*http.Response, error) {
				calls++
				cancel()
				return &http.Response{Request: r, StatusCode: 403, Header: http.Header{}, Body: http.NoBody}, nil
			})
			t.Cleanup(func() { testEgressRoundTripper = nil })
			logs := &captureLogStore{}
			transport := domain.CodexResponsesTransportHTTP
			if typ == credential.TypeCodexOAuth {
				transport = domain.CodexResponsesTransportWS
			}
			p, _ := newTestCodexRespProxy(t, typ, map[int64]*domain.AccountExt{10: codex403Account(typ, 10)},
				"", nil, nil, logs, withCodexResponsesTransport(transport))
			body := fmt.Sprintf(`{"model":"gpt-4o","input":"hi","stream":%t}`, stream)
			req := httptest.NewRequestWithContext(ctx, http.MethodPost, "/v1/responses", strings.NewReader(body))
			req.Header.Set("Authorization", "Bearer ck-1")
			req.Header.Set("Content-Type", "application/json")
			AIRouter(p).ServeHTTP(httptest.NewRecorder(), req)
			require.Equal(t, 1, calls)
			rows := codexFatalRows(t, p, logs, 1)
			require.Len(t, rows, 1)
			require.Equal(t, statusClientClosedRequest, rows[0].StatusCode)
			require.Empty(t, fx.codex403Records(t))
		})
	}
}

func TestCodex403EvidenceHandoff(t *testing.T) {
	const body = `{"error":{"message":"denied"}}`
	for _, tc := range []struct {
		name           string
		status         int
		stream, budget bool
	}{
		{"stream", 403, true, false},
		{"nonstream", 403, false, false},
		{"gateway budget", 403, false, true},
		{"other status", 400, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fx := codex403Fixture(t)
			ctx, cancel := context.WithCancelCause(t.Context())
			defer cancel(nil)
			testEgressRoundTripper = roundTripperFuncProxy(func(r *http.Request) (*http.Response, error) {
				if tc.budget {
					cancel(errGatewayUpstreamTimeout)
				}
				return &http.Response{Request: r, StatusCode: tc.status, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(body))}, nil
			})
			t.Cleanup(func() { testEgressRoundTripper = nil })
			p, _ := newTestCodexRespProxy(t, credential.TypeCodexPAT,
				map[int64]*domain.AccountExt{10: codexPATExt(10, "pat-10")}, "", nil, nil, &captureLogStore{})
			sel := selectCodexAccount(t, p, 10)
			defer sel.HandleOrDetached().Release()
			req := httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
			code, rb, handled, err := p.callCodexResponses(ctx, httptest.NewRecorder(), req, "req", 10, time.Now(), sel,
				[]byte(`{"model":"gpt-4o","input":"hi"}`), tc.stream, nil)
			require.False(t, handled)
			require.Equal(t, tc.status, code)
			require.Equal(t, body, string(rb))
			env, ok := errors.AsType[*sdkbridge.EnvelopeError](err)
			require.True(t, ok)
			if code == 403 {
				require.Equal(t, env.Error(), err.Error())
				require.Equal(t, tc.budget, errors.Is(err, errGatewayUpstreamTimeout))
				err = errors.Unwrap(unwrapPreDelivery(err, attemptState{}, false))
			}
			if tc.budget {
				require.IsType(t, gatewayBudgetError{}, err)
				require.ErrorIs(t, err, errGatewayUpstreamTimeout)
				err = errors.Unwrap(err)
			}
			require.Same(t, env, err, "exact original envelope after handoff")
			require.Empty(t, fx.codex403Records(t), "call alone must not sample")
		})
	}
}

func TestCodex403EvidencePerAttempt(t *testing.T) {
	testCodex403PerAttempt(t, credential.TypeCodexPAT)
}

func testCodex403PerAttempt(t *testing.T, typ credential.Type) {
	fx := codex403Fixture(t)
	// 第一跳有真实 403，但属 SDK 判死，只有第二跳的普通 403 能出样。
	up, mock := newCodexHTTPUpstream(t, codexHTTPStep{status: 403, body: codexWSIneligible403Frame}, codexHTTPStep{status: 403})
	exts := map[int64]*domain.AccountExt{10: codex403Account(typ, 10), 11: codex403Account(typ, 11)}
	exts[10].SnapshotRowXID, exts[11].SnapshotRowXID = 704, 705
	transport := domain.CodexResponsesTransportHTTP
	if typ == credential.TypeCodexOAuth {
		transport = domain.CodexResponsesTransportWS
	}
	p, failures := newTestCodexRespProxy(t, typ, exts, up.URL, nil, nil, &captureLogStore{}, withCodexResponsesTransport(transport))
	attempts := &captureAttemptSink{}
	p.SetAttemptLogs(attempts)
	srv := httptest.NewServer(AIRouter(p))
	defer srv.Close()
	resp := postResponses(t, srv, `{"model":"gpt-4o","input":"hi","stream":false}`)
	defer resp.Body.Close()
	require.Equal(t, http.StatusBadGateway, resp.StatusCode)
	require.Equal(t, 2, mock.callsN())
	require.Equal(t, 1, recorderCalls(failures))
	rows := attempts.snapshot()
	require.Len(t, rows, 2)
	require.NotEqual(t, rows[0].AccountID, rows[1].AccountID)
	require.Equal(t, 403, rows[0].StatusCode)
	require.Equal(t, 403, rows[1].StatusCode)
	records := fx.codex403Records(t)
	require.Len(t, records, 1)
	require.Equal(t, rows[1].RequestID, records[0]["request_id"])
	require.Equal(t, float64(rows[1].AccountID), records[0]["account_id"])
	require.Equal(t, float64(exts[rows[1].AccountID].SnapshotRowXID), records[0]["snapshot_row_xid"])
	require.Equal(t, "empty", records[0]["body_shape"])
	if typ == credential.TypeCodexOAuth {
		require.True(t, mock.auth(1) == fmt.Sprintf("Bearer private-at-%d", rows[1].AccountID))
		require.Equal(t, "same", records[0]["dial_vs_snapshot"])
		require.Equal(t, "zero", records[0]["dial_length"])
	}
}
