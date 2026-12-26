// SPDX-License-Identifier: AGPL-3.0-or-later

package handler

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestRiskAdmin(t *testing.T) {
	_, _, do := newListTestRouter(t)
	const policy = "/api/admin/risk/policy"
	const search = "/api/admin/risk/sessions/search"
	t.Run("missing engine never looks empty or disabled", func(t *testing.T) {
		for _, req := range []struct{ method, path, body string }{
			{"GET", policy, ""},
			{"PUT", policy, `{"mode":"off","ttl_hours":24,"capacity":100000}`},
			{"POST", search, `{"session_id":"synthetic-private"}`},
			{"DELETE", "/api/admin/risk/sessions/" + strings.Repeat("A", 43), ""},
		} {
			w := do(req.method, req.path, req.body)
			require.Equal(t, 503, w.Code, req.method)
			require.JSONEq(t, `{"error":"risk control unavailable"}`, w.Body.String())
			if req.method == "POST" {
				require.Equal(t, "no-store", w.Header().Get("Cache-Control"))
			}
		}
	})
	t.Run("malformed inputs are not echoed", func(t *testing.T) {
		for _, body := range []string{`{"synthetic-private":1}`, `{"first_from":"synthetic-private"}`, `{"limit":1} {}`, `null`,
			`{"session_id":null}`, `{"limit":null}`, `{"limit":2,"limit":3}`, `{"session_id":"\ud800"}`} {
			w := do("POST", search, body)
			require.Equal(t, 400, w.Code, body)
			require.Equal(t, "no-store", w.Header().Get("Cache-Control"))
			require.NotContains(t, w.Body.String(), "synthetic-private")
		}
		require.Equal(t, 400, do("POST", search+"?limit=1", `{}`).Code)
		require.Equal(t, 400, do("POST", search, `{"last_to":"0001-01-01T00:00:00Z"}`).Code)
		w := do("PUT", policy, `{"mode":"off","capacity":1,"ttl_hours":2,"synthetic-private":true}`)
		require.Equal(t, 400, w.Code)
		require.NotContains(t, w.Body.String(), "synthetic-private")
	})
}
