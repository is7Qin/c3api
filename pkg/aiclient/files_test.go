// SPDX-License-Identifier: AGPL-3.0-or-later
package aiclient

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestFilesEgress(t *testing.T) {
	var calls atomic.Int32
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.Header.Get("Authorization") != "Bearer synthetic" || r.Header.Get("Accept-Encoding") != "identity" || r.URL.RawQuery != "" {
			t.Error("unexpected headers or query")
		}
		switch r.Method + " " + r.URL.Path {
		case "POST /v1/files":
			if r.ContentLength <= 4 || r.FormValue("purpose") != "user_data" || r.FormValue("expires_after[seconds]") != "3600" || r.FormValue("expires_after[anchor]") != "created_at" {
				t.Error("missing bounded multipart fields")
			}
		case "GET /v1/files/file-A/content", "DELETE /v1/files/file-A":
		default:
			t.Error("request outside fixed endpoints")
		}
		http.Redirect(w, r, "/private", 302)
	}))
	defer up.Close()
	f := NewFactory(nil, Config{})
	hc := up.Client()
	check := func(resp *http.Response, err error) {
		t.Helper()
		require.NoError(t, err)
		defer resp.Body.Close()
		require.Equal(t, 302, resp.StatusCode)
	}
	check(f.FilesCreate(t.Context(), up.URL+"/", "synthetic", "audio.wav", 3600, strings.NewReader("WAVE"), 4, hc))
	check(f.FilesContent(t.Context(), up.URL, "synthetic", "file-A", hc))
	check(f.FilesDelete(t.Context(), up.URL, "synthetic", "file-A", hc))
	require.Nil(t, hc.CheckRedirect)
	for _, id := range []string{"", "..", "file-A/other", "file-A?x", "file-A#x", "file-A%2Fother"} {
		_, err := f.FilesDelete(t.Context(), up.URL, "synthetic", id, hc)
		require.Error(t, err, id)
	}
	_, err := f.FilesContent(t.Context(), up.URL, "synthetic", "file-A", nil)
	require.ErrorIs(t, err, errNilEgressClient)
	_, err = f.FilesCreate(t.Context(), up.URL, "synthetic", "a\nname", 3600, io.LimitReader(strings.NewReader("WAVE"), 4), 4, hc)
	require.Error(t, err)
	require.EqualValues(t, 3, calls.Load())
}
