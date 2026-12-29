// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package handler

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/domain"
)

func TestStreamObservationWirePG(t *testing.T) {
	repos, doUser := newUserTempPGRouter(t)
	_, doAdmin := overviewPGRouter(t, repos, fakeSched{}, OpsOptions{})
	token, uid := registerPGUser(t, doUser, "logs@example.com", "s3cret-pass")
	at := time.Date(2026, 8, 10, 12, 0, 0, 0, time.UTC)
	ctx := t.Context()
	require.NoError(t, repos.EnsureErrLogPartitions(ctx, at, at.Add(time.Hour)))
	const diagnostic = "private proxy_id=23 sdk_read_canceled"
	logs := []*domain.UsageLog{
		{RequestID: "old", ErrorType: domain.Err429},
		{RequestID: "other-user", ErrorType: domain.Err5xx, UserID: uid + 1, Stream: &domain.StreamObservation{BytesKnown: true, BusinessBytes: 999}},
		{RequestID: "zero", ErrorType: domain.Err5xx, Stream: &domain.StreamObservation{BytesKnown: true, SourceTerminal: domain.StreamTerminalUnseen}},
		{RequestID: "before-output", ErrorType: domain.ErrAbort, Stream: &domain.StreamObservation{Signals: domain.StreamRequestDeadline}},
		{RequestID: "read", ErrorType: domain.ErrAbort, StatusCode: 499, CommitState: new("response_started"),
			Stream: &domain.StreamObservation{BytesKnown: true, BusinessBytes: 83912, SourceTerminal: domain.StreamTerminalSeen,
				Signals: domain.StreamRequestCanceled | domain.StreamDownstreamIOError | domain.StreamWriteBudgetClaimed | domain.StreamSDKReadCanceled | domain.StreamGatewayBudgetExpired}},
	}
	for _, l := range logs {
		l.Format, l.CreatedAt, l.AccountID, l.ErrorMessage = domain.FormatOpenAIChat, at, 23, new(diagnostic)
		if l.UserID == 0 {
			l.UserID = uid
		}
	}
	require.NoError(t, repos.InsertErrLogBatch(ctx, logs))
	const path = "/err_logs?from=2026-08-10T00:00:00Z&to=2026-08-10T23:59:59Z"
	require.Equal(t, http.StatusUnauthorized, doUser(http.MethodGet, "/api/user"+path, "", "").Code)
	type page struct {
		Rows []struct {
			ID                                 int64
			RequestID, ErrorType, ErrorMessage string
			StatusCode                         int
			CommitState                        string `json:"commit_state"`
			Stream                             json.RawMessage
		}
		Next     *int64          `json:"next_cursor"`
		Excluded json.RawMessage `json:"aborts_excluded"`
	}
	for _, audience := range []string{"admin", "user"} {
		get := func(query string) *httptest.ResponseRecorder {
			if audience == "admin" {
				return doAdmin(http.MethodGet, "/api/admin"+path+fmt.Sprintf("&user_id=%d", uid)+query)
			}
			return doUser(http.MethodGet, "/api/user"+path+fmt.Sprintf("&user_id=%d", uid+1)+query, "", token)
		}
		read := func(t *testing.T, query string) page {
			t.Helper()
			rec := get(query)
			require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
			if audience == "user" {
				for _, private := range []string{"other-user", "proxy_id", "AccountID", "TemplateID", "sdk_read_canceled", "write_budget_claimed", "gateway_budget_expired"} {
					require.NotContains(t, rec.Body.String(), private)
				}
			}
			var p page
			require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &p))
			return p
		}
		t.Run(audience+"/projection", func(t *testing.T) {
			p := read(t, "")
			require.Nil(t, p.Excluded)
			require.Len(t, p.Rows, 4)
			row := p.Rows[0]
			require.Equal(t, "abort", row.ErrorType)
			require.Equal(t, 499, row.StatusCode)
			require.Equal(t, "response_started", row.CommitState)
			if audience == "admin" {
				require.Equal(t, diagnostic, row.ErrorMessage)
				require.JSONEq(t, `{"signals":["request_canceled","downstream_io_error","write_budget_claimed","sdk_read_canceled","gateway_budget_expired"],"business_bytes":83912,"source_terminal_seen":true}`, string(row.Stream))
			} else {
				require.Equal(t, "Upstream request failed", row.ErrorMessage)
				require.JSONEq(t, `{"signals":["request_canceled","downstream_io_error","write_interrupted","read_canceled","time_budget_expired"],"business_bytes":83912,"source_terminal_seen":true}`, string(row.Stream))
			}
			require.JSONEq(t, `{"signals":["request_deadline"],"business_bytes":null,"source_terminal_seen":null}`, string(p.Rows[1].Stream))
			require.JSONEq(t, `{"signals":[],"business_bytes":0,"source_terminal_seen":false}`, string(p.Rows[2].Stream))
			require.Nil(t, p.Rows[3].Stream)
		})
		t.Run(audience+"/cursor", func(t *testing.T) {
			all := read(t, "&exclude_aborts=false&limit=2")
			require.Nil(t, all.Excluded)
			require.Len(t, all.Rows, 2)
			require.Equal(t, "read", all.Rows[0].RequestID)
			require.Equal(t, "before-output", all.Rows[1].RequestID)
			aborts := read(t, "&error_type=abort")
			require.Len(t, aborts.Rows, 2)
			require.Nil(t, aborts.Excluded)
			first := read(t, "&exclude_aborts=true&limit=1")
			require.Len(t, first.Rows, 1)
			require.Equal(t, "zero", first.Rows[0].RequestID)
			require.Equal(t, "true", string(first.Excluded))
			require.Equal(t, &first.Rows[0].ID, first.Next)
			last := read(t, fmt.Sprintf("&exclude_aborts=true&limit=1&cursor=%d", *first.Next))
			require.Len(t, last.Rows, 1)
			require.Equal(t, "old", last.Rows[0].RequestID)
			require.Equal(t, "true", string(last.Excluded))
			require.Nil(t, last.Next)
		})
		t.Run(audience+"/conflict", func(t *testing.T) {
			require.Equal(t, http.StatusBadRequest, get("&exclude_aborts=true&error_type=abort").Code)
			require.Equal(t, http.StatusBadRequest, get("&exclude_aborts=invalid").Code)
		})
	}
}
