// SPDX-License-Identifier: AGPL-3.0-or-later
package proxy

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/coder/websocket"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"

	"github.com/is7qin/c3api/internal/admission"
	"github.com/is7qin/c3api/internal/continuation"
	"github.com/is7qin/c3api/internal/credential"
	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/internal/scheduler"
	"github.com/is7qin/c3api/pkg/redisx"
)

const fileInput = `{"model":"gpt-4o","input":[{"role":"user","content":[{"type":"input_file","file_id":"file-A"}]}]}`

var fileTime = time.Date(2026, 8, 10, 12, 0, 0, 0, time.UTC)
var issuingOwner = continuation.FileOwner{UserID: 1, GroupID: 10, KeyID: 1}

func fileRecordFor(t *testing.T, a *domain.Account, id string) continuation.FileRecord {
	t.Helper()
	fingerprint, err := scheduler.CandidateFingerprint(a)
	require.NoError(t, err)
	return continuation.FileRecord{ID: id, Filename: "private.bin", Bytes: 42, CreatedAt: fileTime.Unix(), ExpiresAt: fileTime.Add(time.Hour).Unix(), TemplateID: a.TemplateID,
		Binding: continuation.Binding{AccountID: a.ID, Fingerprint: parityFP(t, fingerprint), IdentityRevision: a.IdentityRevision, RedisAcked: true}}
}

func fileRoute(t *testing.T, formats ...domain.RequestFormat) *admissionFixture {
	t.Helper()
	f := newAdmissionRoute(t, formats...)
	for _, a := range f.accounts {
		a.BaseURL = nil
	}
	f.reload(t)
	f.cfg.FilesModel, f.cfg.FilesTemplateID = "gpt-4o", 1
	return f
}

func TestFilesEgressPin(t *testing.T) {
	var uploads atomic.Int32
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method + " " + r.URL.Path {
		case "POST /v1/files":
			id := []string{"file-A", "file-B"}[uploads.Add(1)-1]
			_, _ = w.Write([]byte(filesMetadata(id, 86400)))
		case "POST /v1/responses":
			_, _ = w.Write([]byte(`{"model":"gpt-4o","output":[],"usage":{"input_tokens":3,"output_tokens":2}}`))
		case "GET " + filesPath + "/content":
			_, _ = w.Write([]byte("WAVE"))
		case "DELETE " + filesPath:
			_, _ = w.Write([]byte(`{"object":"file","id":"file-A","deleted":true}`))
		default:
			t.Errorf("unexpected operation: %s %s", r.Method, r.URL.Path)
		}
	}))
	t.Cleanup(up.Close)
	f, lines, _ := multiEgressRoute(t, up.URL, domain.FormatOpenAIResponses)
	f.cfg.FilesModel, f.cfg.FilesTemplateID = "gpt-4o", 1
	for range 2 {
		filesStatus(t, f.Proxy, filesUpload(t, "file=audio.wav", "purpose=user_data"), 200)
	}
	recs, err := f.cont.LookupFiles(t.Context(), issuingOwner, []string{"file-A", "file-B"})
	require.NoError(t, err)
	pin := recs[0].Binding.Egress
	require.NotZero(t, pin)
	require.Equal(t, pin, recs[1].Binding.Egress)
	want := int(pin.ProxyID - 7)
	require.Len(t, lines[want].requested(), 2)
	both := strings.Replace(fileInput, `"content":[`, `"content":[{"type":"input_file","file_id":"file-B"},`, 1)
	require.Equal(t, 200, postMedia(f.Proxy, "/v1/responses", both).Code)
	filesStatus(t, f.Proxy, httptest.NewRequest(http.MethodGet, filesPath+"/content", nil), 200)
	filesStatus(t, f.Proxy, httptest.NewRequest(http.MethodDelete, filesPath, nil), 200)
	require.Len(t, lines[want].requested(), 5)
}

func TestMultiEgressFirstHopFiles(t *testing.T) {
	for _, method := range []string{http.MethodPost, http.MethodGet, http.MethodDelete} {
		t.Run(method, func(t *testing.T) {
			up := newEgressFaceUpstream(t)
			f, lines, _ := multiEgressRoute(t, up.URL, domain.FormatOpenAIResponses)
			f.cfg.FilesModel, f.cfg.FilesTemplateID = "gpt-4o", 1
			a := f.accounts[0]
			idx := fileOwnerHash(issuingOwner) % uint64(len(lines))
			lines[idx].Close()
			rec := fileRecordFor(t, a, "file-A")
			rec.Binding.Egress = testEgressPin(append([]*domain.Proxy{a.Proxy}, a.AdditionalProxies...)[idx])
			require.NoError(t, f.cont.PublishFile(t.Context(), issuingOwner, rec))
			switch method {
			case http.MethodPost:
				filesStatus(t, f.Proxy, filesUpload(t, "file=audio.wav", "purpose=user_data"), 502)
			case http.MethodGet:
				filesStatus(t, f.Proxy, httptest.NewRequest(method, filesPath+"/content", nil), 502)
			case http.MethodDelete:
				filesStatus(t, f.Proxy, httptest.NewRequest(method, filesPath, nil), 502)
			}
			rec.ID = "file-B"
			require.NoError(t, f.cont.PublishFile(t.Context(), issuingOwner, rec))
			filesStatus(t, f.Proxy, httptest.NewRequest(http.MethodGet, "/v1/files/file-B/content", nil), 503)
			hits, _ := up.counts()
			require.Zero(t, hits)
			require.Zero(t, f.sched.RuleEventsSubmitted())
		})
	}
}

func TestFilesEgressStale(t *testing.T) {
	for _, how := range []string{"mixed files", "previous conflict", "legacy", "changed on wake"} {
		t.Run(how, func(t *testing.T) {
			up := newEgressFaceUpstream(t)
			f, _, _ := multiEgressRoute(t, up.URL, domain.FormatOpenAIResponses)
			f.cfg.FilesModel, f.cfg.FilesTemplateID = "gpt-4o", 1
			a := f.accounts[0]
			rec := fileRecordFor(t, a, "file-A")
			if how != "legacy" {
				rec.Binding.Egress = testEgressPin(a.AdditionalProxies[0])
			}
			require.NoError(t, f.cont.PublishFile(t.Context(), issuingOwner, rec))
			body := fileInput
			switch how {
			case "mixed files":
				rec.ID, rec.Binding.Egress = "file-B", testEgressPin(a.Proxy)
				require.NoError(t, f.cont.PublishFile(t.Context(), issuingOwner, rec))
				body = strings.Replace(body, `"content":[`, `"content":[{"type":"input_file","file_id":"file-B"},`, 1)
			case "previous conflict":
				bindPreviousEgress(t, f, contProtocolREST, "resp_prev", testEgressPin(a.Proxy))
				body = `{"previous_response_id":"resp_prev",` + body[1:]
			}
			var w *httptest.ResponseRecorder
			if how == "changed on wake" {
				holder, _ := f.hold(t, domain.FormatOpenAIResponses)
				done := f.follow(t, body)
				a.AdditionalProxies[0].Port = a.Proxy.Port
				f.reload(t)
				holder.Handle.Release()
				w = <-done
			} else {
				w = postMedia(f.Proxy, "/v1/responses", body)
			}
			require.Equal(t, 409, w.Code, w.Body.String())
			hits, _ := up.counts()
			require.Zero(t, hits)
		})
	}
}

func TestFileOwnershipBeforeReservation(t *testing.T) {
	const resp = domain.FormatOpenAIResponses
	for _, tc := range []struct {
		name   string
		status int
	}{
		{"missing", 404}, {"foreign user", 404}, {"foreign group", 404}, {"foreign key", 404}, {"expired", 404}, {"revoked", 404},
		{"wrong template", 409}, {"stale K", 409}, {"stale fingerprint", 409}, {"missing second", 404}, {"conflicting account", 409}, {"conflicting K", 409}, {"conflicting fingerprint", 409},
		{"storage down", 503}, {"no store", 503}, {"project", 400}, {"organization", 400}, {"wrong carrier", 400}, {"bad ID", 400}, {"container", 400}, {"prompt", 400}, {"ambiguous previous", 400},
		{"previous mismatch", 409}, {"missing previous", 410}, {"no conversion", 409},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := fileRoute(t, resp, resp)
			mr, store, hook := contFixture(t)
			mr.SetTime(fileTime)
			f.cont = store
			rec := fileRecordFor(t, f.accounts[0], "file-A")
			owner, body := issuingOwner, fileInput
			headers := map[string]string{"Authorization": "Bearer ck-1"}
			switch tc.name {
			case "foreign user":
				owner.UserID++
			case "foreign group":
				owner.GroupID++
			case "foreign key":
				owner.KeyID++
			case "wrong template":
				rec.TemplateID++
			case "stale K":
				rec.Binding.IdentityRevision++
			case "stale fingerprint":
				rec.Binding.Fingerprint[0] ^= 1
			case "missing second", "conflicting account", "conflicting K", "conflicting fingerprint":
				// Keep the first file usable: an implementation that ignores the second must dispatch and fail this test.
				body = strings.Replace(body, `"file_id":"file-A"}`, `"file_id":"file-A"},{"type":"input_image","file_id":"file-B"}`, 1)
				other := rec
				other.ID = "file-B"
				switch tc.name {
				case "conflicting account":
					other.Binding.AccountID++
				case "conflicting K":
					other.Binding.IdentityRevision++
				case "conflicting fingerprint":
					other.Binding.Fingerprint[0] ^= 1
				}
				if tc.name != "missing second" {
					require.NoError(t, store.PublishFile(t.Context(), owner, other))
				}
			case "no store":
				f.cont = nil
			case "project":
				headers["OpenAI-Project"] = "private-project"
			case "organization":
				headers["OpenAI-Organization"] = ""
			case "wrong carrier":
				body = strings.Replace(body, "input_file", "input_text", 1)
			case "bad ID":
				body = strings.Replace(body, "file-A", "file-A/other", 1)
			case "container":
				body = `{"model":"gpt-4o","tools":[{"container":{"file_ids":["file-A"]}}]}`
			case "prompt":
				body = `{"model":"gpt-4o","prompt":{"variables":{"file":{"file_id":"file-A"}}}}`
			case "ambiguous previous":
				body = `{"previous_response_id":null,"previous_response_id":"resp_other",` + body[1:]
			case "missing previous", "previous mismatch":
				body = `{"previous_response_id":"resp_other",` + body[1:]
				if tc.name == "previous mismatch" {
					_, err := store.CreateOrRefresh(t.Context(), 1, 10, contRouteID(t, resp, "gpt-4o", domain.OpResponses), contProtocolREST, "resp_other", 2, rec.Binding.Fingerprint, 1)
					require.NoError(t, err)
				}
			case "no conversion":
				f.key("ck-1", 1, domain.ProtocolConvertRespToChat)
				f.accounts[1].Template.SupportedFormats = []domain.RequestFormat{domain.FormatOpenAIChat}
				f.reload(t)
				f.sched.PublishDecisionForTest(scheduler.RouteRefFor(10, string(resp), "gpt-4o"), nil)
			}
			if tc.name != "missing" {
				require.NoError(t, store.PublishFile(t.Context(), owner, rec))
			}
			switch tc.name {
			case "expired":
				mr.FastForward(time.Hour)
				mr.SetTime(fileTime.Add(time.Hour))
			case "revoked":
				require.NoError(t, store.RevokeFile(t.Context(), owner, rec))
			case "storage down":
				mr.SetError("ERR private-storage")
			}
			hook.n.Store(0)
			w := postViaRouter(f.Proxy, "/v1/responses", headers, []byte(body))
			require.Equal(t, tc.status, w.Code, w.Body.String())
			require.NotContains(t, w.Body.String(), "file-A")
			require.NotContains(t, w.Body.String(), "private-")
			if tc.status == 400 {
				require.Zero(t, hook.n.Load())
			}
			require.Empty(t, f.calls)
			require.Empty(t, f.attempts.snapshot())
			require.Zero(t, f.admission.account.Load())
			for _, a := range f.accounts {
				ri, _ := f.sched.Runtime(a.ID)
				require.Nil(t, ri.LastUsedAt, "must not reserve before proof of ownership and agreement")
			}
		})
	}
}

func TestFileExactRouteAcrossInstances(t *testing.T) {
	const resp = domain.FormatOpenAIResponses
	for _, how := range []string{"alias", "default + previous", "hard 500", "busy"} {
		t.Run(how, func(t *testing.T) {
			f := fileRoute(t, resp, resp, resp)
			tpl := f.accounts[0].Template
			f.accounts[1].Template, f.accounts[1].TemplateID = tpl, tpl.ID
			f.cfg.FailoverAttempts = 3
			mr, store, hook := contFixture(t)
			mr.SetTime(fileTime)
			f.cont = store
			client, err := redisx.Open(redisx.Options{Addr: mr.Addr()})
			require.NoError(t, err)
			t.Cleanup(func() { _ = redisx.Close(client) })
			issuer, err := continuation.New(client, "cont-test-secret-0123456789")
			require.NoError(t, err)
			body := strings.Replace(fileInput, `"content":[`, `"content":[{"type":"input_audio","file_id":"file-B"},`, 1)
			expected, reads := 200, 1
			if how == "alias" {
				tpl.ModelMapping = domain.ModelMapping{"alias": {MappedModel: "gpt-4o", Mode: domain.ModelMappingModeExplicit}}
				body = strings.Replace(body, "gpt-4o", "alias", 1)
			}
			if how == "default + previous" {
				for _, a := range f.accounts {
					a.Template.Models = nil
				}
			}
			f.reload(t)
			rec := fileRecordFor(t, f.accounts[1], "file-A")
			require.NoError(t, issuer.PublishFile(t.Context(), issuingOwner, rec))
			rec.ID = "file-B"
			require.NoError(t, issuer.PublishFile(t.Context(), issuingOwner, rec))
			switch how {
			case "hard 500":
				f.status, expected = 500, 502
			case "busy":
				f.hold(t, resp)
				f.hold(t, resp)
				f.waiting, expected = nil, 429
			case "default + previous":
				f.sched.PublishDecisionForTest(scheduler.RouteRefFor(10, string(resp), "gpt-4o"), nil)
				_, err = issuer.CreateOrRefresh(t.Context(), 1, 10, contRouteID(t, resp, "", domain.OpResponses), contProtocolREST, "resp_prev", 2, rec.Binding.Fingerprint, 1)
				require.NoError(t, err)
				body, reads = `{"previous_response_id":"resp_prev",`+body[1:], 2
			}
			w := postMedia(f.Proxy, "/v1/responses", body)
			require.Equal(t, expected, w.Code, w.Body.String())
			require.EqualValues(t, reads, hook.n.Load(), "one batch for two files; independent response lookup only when requested")
			if how == "busy" {
				require.Empty(t, f.calls)
				return
			}
			require.Len(t, f.calls, 1)
			require.EqualValues(t, 2, f.calls[0].AccountID)
			require.EqualValues(t, 1, f.calls[0].Ordinal)
			if how == "alias" {
				require.Equal(t, "gpt-4o", f.calls[0].MappedModel)
			}
			for _, id := range []int64{1, 3} {
				ri, _ := f.sched.Runtime(id)
				require.Nil(t, ri.LastUsedAt)
			}
		})
	}
}

func TestFileWaitRevalidatesBeforePromotion(t *testing.T) {
	const resp = domain.FormatOpenAIResponses
	for _, how := range []string{"revoked", "expired", "reissued", "K", "same origin override", "class drift", "storage down", "unchanged"} {
		t.Run(how, func(t *testing.T) {
			f := fileRoute(t, resp, resp)
			mr, store, hook := contFixture(t)
			mr.SetTime(fileTime)
			f.cont = store
			rec := fileRecordFor(t, f.accounts[0], "file-A")
			require.NoError(t, store.PublishFile(t.Context(), issuingOwner, rec))
			holder, _ := f.hold(t, resp)
			done := f.follow(t, fileInput)
			want := 404
			switch how {
			case "revoked":
				require.NoError(t, store.RevokeFile(t.Context(), issuingOwner, rec))
			case "expired", "reissued":
				mr.FastForward(time.Hour)
				mr.SetTime(fileTime.Add(time.Hour))
				if how == "reissued" {
					rec.CreatedAt, rec.ExpiresAt = rec.ExpiresAt, rec.ExpiresAt+3600
					require.NoError(t, store.PublishFile(t.Context(), issuingOwner, rec))
					want = 409
				}
			case "K":
				f.accounts[0].IdentityRevision++
				f.reload(t)
				want = 409
			case "class drift":
				f.sched.PublishDecisionForTest(scheduler.RouteRefFor(10, string(resp), ""), &scheduler.RouteDecision{Primary: compiledCandidates([]int64{1, 2})})
				f.sched.PublishDecisionForTest(scheduler.RouteRefFor(10, string(resp), "gpt-4o"), nil)
				want = 409
			case "same origin override":
				f.accounts[0].BaseURL = new(f.accounts[0].Template.BaseURL)
				f.reload(t)
				want = 409
			case "storage down":
				mr.SetError("ERR private-storage")
				want = 503
			case "unchanged":
				want = 200
			}
			hook.n.Store(0)
			holder.Handle.Release()
			select {
			case w := <-done:
				require.Equal(t, want, w.Code, w.Body.String())
				if want == 200 {
					require.Len(t, f.calls, 1)
					require.EqualValues(t, 1, f.calls[0].AccountID)
					require.EqualValues(t, 1, f.admission.admitted.Load())
				} else {
					require.Empty(t, f.calls)
					require.Zero(t, f.admission.admitted.Load())
				}
				if want == 200 || want == 404 {
					require.EqualValues(t, 1, hook.n.Load())
				}
			case <-time.After(4 * time.Second):
				t.Fatal("stuck after lease wake")
			}
			n, size := f.waiting.Depth()
			require.Zero(t, n)
			require.Zero(t, size)
			require.Zero(t, f.auth.InFlightUsers()[1])
			require.Zero(t, f.auth.gate.store.Load().keys[1].Load())
			for _, id := range []int64{1, 2} {
				ri, _ := f.sched.Runtime(id)
				require.Zero(t, ri.Concurrency)
			}
		})
	}
}

func TestFileNamespaceIsolation(t *testing.T) {
	const resp = domain.FormatOpenAIResponses
	for _, how := range []string{"chat conversion", "chat direct file", "gemini count", "search", "images", "converted retry", "ordinary header"} {
		t.Run(how, func(t *testing.T) {
			f := fileRoute(t, resp)
			path, body := "/v1/chat/completions", `{"model":"gpt-4o","messages":[{"role":"user","content":"hi"}]}`
			f.key("ck-1", 1, domain.ProtocolConvertChatToResp)
			headers := map[string]string{"Authorization": "Bearer ck-1"}
			switch how {
			case "chat direct file":
				f = fileRoute(t, resp, domain.FormatOpenAIChat)
				body = `{"model":"gpt-4o","messages":[{"role":"user","content":[{"type":"file","file":{"file_id":"file-A"}}]}]}`
			case "gemini count":
				f = fileRoute(t, resp, domain.FormatGemini)
				path, body = "/v1beta/models/gpt-4o:countTokens", `{"contents":[{"parts":[{"file_id":"file-A"}]}]}`
			case "search":
				f = fileRoute(t, resp, domain.FormatOpenAISearch)
				path, body = "/v1/alpha/search", fileInput
			case "images":
				f.accounts[0].Template.SupportedFormats = []domain.RequestFormat{resp, domain.FormatOpenAIImages}
				f.accounts[0].Template.Models = []string{"gpt-4o", "gpt-image-1"}
				f.reload(t)
				data, contentType := buildImagesEditsMultipart(t)
				headers["Content-Type"] = contentType
				path, body = "/v1/images/edits", string(data)
			case "converted retry":
				f = fileRoute(t, resp, resp)
				f.cfg.FilesTemplateID, f.cfg.FailoverAttempts, f.status = 2, 2, 500
				f.key("ck-1", 1, domain.ProtocolConvertChatToResp)
			case "ordinary header":
				path, body = "/v1/responses", `{"model":"gpt-4o","input":"hello"}`
				headers["OpenAI-Project"] = "private-project"
			}
			w := postViaRouter(f.Proxy, path, headers, []byte(body))
			if how == "converted retry" {
				require.Equal(t, 502, w.Code)
				require.Len(t, f.calls, 1)
				require.EqualValues(t, 1, f.calls[0].AccountID)
			} else {
				require.GreaterOrEqual(t, w.Code, 400, w.Body.String())
				if how == "chat direct file" || how == "gemini count" || how == "search" || how == "ordinary header" {
					require.Equal(t, 400, w.Code)
				}
				require.Empty(t, f.calls)
			}
			ri, _ := f.sched.Runtime(f.cfg.FilesTemplateID)
			require.Nil(t, ri.LastUsedAt)
		})
	}
}

func TestGeminiCountTokensTransportScope(t *testing.T) {
	for _, fixed := range []bool{false, true} {
		formats := []domain.RequestFormat{domain.FormatGemini}
		if fixed {
			formats = append(formats, domain.FormatGemini)
		}
		f := fileRoute(t, formats...)
		want := GeminiCountTokensUnsupported()
		if fixed {
			tpl := f.accounts[1].Template
			tpl.CredentialType = credential.TypeCustom
			tpl.Upstream = domain.NewTemplateUpstream(map[string]string{"gemini": "models/{model}:generateContent"}, nil)
			f.reload(t)
			want++ // only the in-scope fixed action proves a mismatch
		}
		w := postMedia(f.Proxy, "/v1beta/models/gpt-4o:countTokens", `{"contents":[]}`)
		require.Equal(t, 404, w.Code, w.Body.String())
		require.Equal(t, want, GeminiCountTokensUnsupported())
		require.Empty(t, f.calls)
		require.Empty(t, f.attempts.snapshot())
		for _, a := range f.accounts {
			ri, _ := f.sched.Runtime(a.ID)
			require.Nil(t, ri.LastUsedAt)
		}
	}
}

func TestFileMediaTransportScope(t *testing.T) {
	const resp = domain.FormatOpenAIResponses
	for _, tc := range []struct {
		name   string
		status int
	}{
		{"excluded plus incompatible", 400}, {"disabled sibling", 429}, {"lossless winner", 200},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := fileRoute(t, resp, resp, resp)
			if tc.name == "excluded plus incompatible" {
				f.accounts[2].Template.SupportedFormats = []domain.RequestFormat{domain.FormatOpenAIChat}
			}
			f.replaceWithBPS(t, 2)
			if tc.name == "disabled sibling" {
				f.sched.FailAccount(3)
			}
			f.key("ck-1", 1, domain.ProtocolConvertRespToChat)
			r := contResponsesReq(mediaClientVideo)
			r.Header.Set("OpenAI-Organization", "")
			w := httptest.NewRecorder()
			f.HandleResponses(w, r)
			require.Equal(t, tc.status, w.Code, w.Body.String())
			if tc.status == 400 {
				require.Contains(t, w.Body.String(), errMediaUnsupported.msg)
			}
			if tc.status == 200 {
				require.Len(t, f.calls, 1)
				require.EqualValues(t, 3, f.calls[0].AccountID)
				require.EqualValues(t, 1, f.calls[0].Ordinal)
			} else {
				require.Empty(t, f.calls)
				require.Empty(t, f.attempts.snapshot())
			}
			require.Zero(t, f.admission.account.Load())
			for _, id := range []int64{1, 2} {
				ri, _ := f.sched.Runtime(id)
				require.Nil(t, ri.LastUsedAt)
			}
		})
	}
}

func TestFileFallbackKeepsDirectRefusal(t *testing.T) {
	const resp, chat = domain.FormatOpenAIResponses, domain.FormatOpenAIChat
	for _, tc := range []struct {
		name                     string
		formats                  []domain.RequestFormat
		override, busy, disabled bool
		status                   int
		winner                   int64
	}{
		{"project and missing conversion", []domain.RequestFormat{resp}, true, false, false, 400, 0},
		{"project and empty conversion", []domain.RequestFormat{resp, chat}, true, false, false, 400, 0},
		{"project and excluded conversion", []domain.RequestFormat{resp}, true, false, false, 400, 0},
		{"project and usable conversion", []domain.RequestFormat{resp, chat}, true, false, false, 200, 2},
		{"project and busy conversion", []domain.RequestFormat{resp, chat}, true, true, false, 429, 0},
		{"project and missing model", []domain.RequestFormat{resp, chat}, true, false, false, 404, 0},
		{"busy direct and dedicated fallback", []domain.RequestFormat{resp, chat}, false, true, false, 429, 0},
		{"busy direct and mixed static fallback", []domain.RequestFormat{resp, chat, resp}, false, true, false, 429, 0},
		{"ready direct and dedicated fallback", []domain.RequestFormat{resp, chat}, false, false, false, 200, 2},
		{"missing direct and dedicated fallback", []domain.RequestFormat{resp}, false, false, false, 404, 0},
		{"busy direct and usable fallback", []domain.RequestFormat{resp, chat, resp}, false, true, false, 200, 3},
		{"disabled allows fallback", []domain.RequestFormat{resp, chat}, false, true, true, 200, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := fileRoute(t, tc.formats...)
			f.waiting = nil
			switch tc.name {
			case "project and empty conversion":
				f.accounts[1].Enabled = false
				f.reload(t)
			case "project and excluded conversion":
				f.accounts[0].Template.SupportedFormats = []domain.RequestFormat{resp, chat}
				f.reload(t)
			case "busy direct and mixed static fallback":
				f.replaceWithBPS(t, 3)
			}
			if tc.disabled {
				f.cfg.FilesModel, f.cfg.FilesTemplateID = "", 0
			}
			if tc.busy {
				f.hold(t, chat)
			}
			var w *httptest.ResponseRecorder
			if tc.override {
				f.key("ck-1", 1, domain.ProtocolConvertRespToChat)
				body := `{"model":"gpt-4o","input":"hello"}`
				if tc.name == "project and missing model" {
					body = `{"model":"unknown","input":"hello"}`
				}
				r := contResponsesReq(body)
				r.Header.Set("OpenAI-Project", "private-project")
				w = httptest.NewRecorder()
				f.HandleResponses(w, r)
			} else {
				f.key("ck-1", 1, domain.ProtocolConvertChatToResp)
				w = chatOnce(f.Proxy, "ck-1")
			}
			require.Equal(t, tc.status, w.Code, w.Body.String())
			if tc.status == 400 {
				require.Equal(t, "invalid_request_error", gjson.GetBytes(w.Body.Bytes(), "error.type").String())
				require.Contains(t, w.Body.String(), errFileHeaders.msg)
				require.Empty(t, w.Header().Get("Retry-After"))
			}
			if tc.status == 429 {
				require.Equal(t, "1", w.Header().Get("Retry-After"))
			}
			if tc.winner == 0 {
				require.Empty(t, f.calls)
			} else {
				require.Len(t, f.calls, 1)
				require.Equal(t, tc.winner, f.calls[0].AccountID)
				require.EqualValues(t, 1, f.calls[0].Ordinal)
			}
			if !tc.disabled {
				ri, _ := f.sched.Runtime(1)
				require.Nil(t, ri.LastUsedAt)
			}
		})
	}
}

func TestFileConvertedResponsesRepinKeepsEligibility(t *testing.T) {
	const resp = domain.FormatOpenAIResponses
	f := fileRoute(t, resp, resp, resp)
	f.replaceWithBPS(t, 2)
	ctx, r, rm := holdAdmissionGate(t, f.Proxy, "ck-1")
	for _, id := range []int64{1, 2} { // named namespace, then native-only provider
		in := f.firstRoute(ctx, r, rm, "repin", "gpt-4o", 32)
		in.fallback = domain.ProtocolConvertChatToResp
		d := f.admitFirst(&in)
		require.NoError(t, d.err)
		require.Nil(t, d.local)
		require.EqualValues(t, 3, d.attempt.AccountID)
		bound := fileRecordFor(t, f.accounts[id-1], "file-A").Binding
		d.binding = &bound
		in.pinTo(d.attempt.RouteClassID, &d)
		d.dropLease()
		f.acquireFirst(&in, &d)
		require.Same(t, errContStale, d.local)
		require.Nil(t, d.sel)
		ri, _ := f.sched.Runtime(id)
		require.Nil(t, ri.LastUsedAt)
	}
}

func TestFileExcludedFallbackPreservesDirectWait(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := fileRoute(t, domain.FormatOpenAIResponses, domain.FormatOpenAIChat)
		f.key("ck-1", 1, domain.ProtocolConvertChatToResp)
		holder, _ := f.hold(t, domain.FormatOpenAIChat)
		w := httptest.NewRecorder()
		go f.HandleChat(w, chatRequest("ck-1", false))
		f.parked(t)
		holder.Handle.Release()
		f.dispatched(t, w, 2)
		ri, _ := f.sched.Runtime(1)
		require.Nil(t, ri.LastUsedAt)
	})
}

func TestFileResourceAdmission(t *testing.T) {
	const resp = domain.FormatOpenAIResponses
	for _, how := range []string{"upload", "delete", "wrong template", "stale record", "busy", "upload busy", "no matching route", "project", "disabled"} {
		t.Run(how, func(t *testing.T) {
			f := fileRoute(t, resp, resp, resp)
			f.cfg.FilesTemplateID = 2
			f.accounts[2].Template, f.accounts[2].TemplateID = f.accounts[1].Template, 2
			f.reload(t)
			mr, store, _ := contFixture(t)
			mr.SetTime(fileTime)
			f.cont = store
			r := httptest.NewRequest(http.MethodPost, "/v1/files", nil)
			r.Header.Set("Authorization", "Bearer ck-1")
			ctx, rm, _, ok := f.guardPipeline(httptest.NewRecorder(), r, resp, "resource", time.Now(), true)
			require.True(t, ok)
			defer f.inflight.Add(-1)
			defer rm.releaseGate()
			require.Equal(t, issuingOwner, fileOwner(rm))
			var rec *continuation.FileRecord
			want, account := 0, int64(2)
			switch how {
			case "delete", "wrong template", "stale record", "busy":
				account = 3
				if how == "wrong template" {
					account, want = 1, 409
				}
				rec = new(fileRecordFor(t, f.accounts[account-1], "file-A"))
				require.NoError(t, store.PublishFile(t.Context(), issuingOwner, *rec))
				if how == "stale record" {
					rec.Binding.IdentityRevision++
					want = 409
				}
			case "no matching route":
				f.cfg.FilesTemplateID, want = 77, 503
			case "project":
				r.Header.Set("OpenAI-Project", "test")
				want = 400
			case "disabled":
				f.cfg.FilesTemplateID, f.cfg.FilesModel, want = 0, "", 404
			}
			if how == "busy" || how == "upload busy" {
				f.waiting = nil
				other, _ := f.hold(t, resp)
				f.hold(t, resp)
				f.hold(t, resp)
				other.Handle.Release() // the unrelated account must remain unused
				want = 429
			}
			d := f.admitFileResource(ctx, r, rm, "resource", rec)
			defer d.release()
			require.NoError(t, d.err)
			if want != 0 {
				require.Nil(t, d.sel)
				require.NotNil(t, d.local)
				require.Equal(t, want, d.local.status)
			} else {
				require.Nil(t, d.local)
				require.Equal(t, account, d.sel.AccountID)
				require.Nil(t, d.binding, "file IDs are not response bindings")
				require.EqualValues(t, 1, d.attempt.Ordinal)
				require.Equal(t, "gpt-4o", d.attempt.RequestedModel)
				ri, _ := f.sched.Runtime(account)
				require.EqualValues(t, 1, ri.Concurrency)
				d.release()
				ri, _ = f.sched.Runtime(account)
				require.Zero(t, ri.Concurrency)
			}
			require.Empty(t, f.calls)
			require.Empty(t, f.attempts.snapshot())
			require.Zero(t, f.rec.Pending())
		})
	}
}

func TestFileResourceGateOnWake(t *testing.T) {
	const resp = domain.FormatOpenAIResponses
	for _, how := range []string{"tier", "group revoked", "expired", "canceled"} {
		t.Run(how, func(t *testing.T) {
			f := fileRoute(t, resp)
			mr, store, _ := contFixture(t)
			mr.SetTime(fileTime)
			f.cont = store
			m := activeKey(1, 1, 10)
			m.ServiceTierForce = domain.ServiceTierForce{"priority": {"gpt-4o"}}.Compile()
			f.auth.Upsert("ck-1", m)
			client, cancel := context.WithCancel(t.Context())
			defer cancel()
			r := httptest.NewRequestWithContext(client, http.MethodGet, "/v1/files/file-A/content", nil)
			r.Header.Set("Authorization", "Bearer ck-1")
			ctx, rm, _, ok := f.guardPipeline(httptest.NewRecorder(), r, resp, "resource", time.Now(), true)
			require.True(t, ok)
			defer f.inflight.Add(-1)
			defer rm.releaseGate()
			if how == "canceled" {
				cancel()
				d := f.admitFileResource(ctx, r, rm, "resource", nil)
				defer d.release()
				require.Same(t, errAdmissionCancelled, d.local)
				require.Nil(t, d.sel)
				return
			}
			rec := fileRecordFor(t, f.accounts[0], "file-A")
			require.NoError(t, store.PublishFile(t.Context(), issuingOwner, rec))
			holder, _ := f.hold(t, resp)
			done := make(chan firstDispatch, 1)
			go func() { done <- f.admitFileResource(ctx, r, rm, "resource", &rec) }()
			require.Eventually(t, func() bool { return f.admission.account.Load() == 1 }, 2*time.Second, time.Millisecond)
			switch how {
			case "expired":
				mr.FastForward(time.Hour)
				mr.SetTime(fileTime.Add(time.Hour))
			case "group revoked":
				m.GroupEntitled = false
				f.auth.Upsert("ck-1", m)
			}
			holder.Handle.Release()
			select {
			case d := <-done:
				defer d.release()
				switch how {
				case "expired":
					require.Same(t, errFileNotFound, d.local)
				case "group revoked":
					require.Same(t, errGroupNotEntitled, d.local)
				case "tier":
					require.Nil(t, d.local, "resource requests do not apply inference tier policy")
					require.NotNil(t, d.sel)
					require.Nil(t, d.wait, "lease must be promoted")
				}
			case <-time.After(3 * time.Second):
				t.Fatal("resource did not finish admission")
			}
		})
	}
}

func TestFileHeaderContinuationPin(t *testing.T) {
	const resp = domain.FormatOpenAIResponses
	for _, tc := range []struct {
		name   string
		status int
	}{
		{"project", 400}, {"organization no wait", 400}, {"stale K", 409}, {"stale fingerprint", 409}, {"missing previous", 410},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := fileRoute(t, resp, resp)
			target, a := f.hold(t, resp)
			require.Equal(t, f.cfg.FilesTemplateID, target.TemplateID)
			target.Handle.Release()
			r := contResponsesReq(admissionFollowUp)
			header := "OpenAI-Project"
			switch tc.name {
			case "organization no wait":
				header, f.waiting = "OpenAI-Organization", nil
			case "stale K":
				a.IdentityRevision++
			case "stale fingerprint":
				a.CandidateFingerprint = strings.Repeat("f", 64)
			case "missing previous":
				r = contResponsesReq(strings.Replace(admissionFollowUp, "resp_prev", "resp_missing", 1))
			}
			hook := f.bind(t, a)
			r.Header.Set(header, "private-override")
			w := httptest.NewRecorder()
			f.HandleResponses(w, r)
			require.Equal(t, tc.status, w.Code, w.Body.String())
			if tc.status == 400 {
				require.Contains(t, w.Body.String(), errFileHeaders.msg)
				require.Equal(t, "invalid_request_error", gjson.GetBytes(w.Body.Bytes(), "error.type").String())
			}
			require.NotContains(t, w.Body.String(), "private-")
			require.EqualValues(t, 1, hook.n.Load())
			require.Empty(t, f.calls)
			require.Empty(t, f.attempts.snapshot())
			require.Zero(t, f.admission.account.Load())
			ri, _ := f.sched.Runtime(2)
			require.NotNil(t, ri.LastUsedAt, "ordinary sibling should win provisionally")
			require.Zero(t, ri.Concurrency, "provisional lease must be released")
		})
	}
}

func TestFileHeaderAffectsOnlyDedicatedTemplate(t *testing.T) {
	const resp = domain.FormatOpenAIResponses
	f := fileRoute(t, resp, resp)
	r := contResponsesReq(`{"model":"gpt-4o","input":"text"}`)
	r.Header.Set("OpenAI-Organization", "private-org")
	w := httptest.NewRecorder()
	f.HandleResponses(w, r)
	require.Equal(t, 200, w.Code)
	require.Len(t, f.calls, 1)
	require.EqualValues(t, 2, f.calls[0].AccountID)
	ri, _ := f.sched.Runtime(1)
	require.Nil(t, ri.LastUsedAt)
}

func TestFileOrdinaryNoNewAllocs(t *testing.T) {
	f := fileRoute(t, domain.FormatOpenAIResponses)
	r := contResponsesReq(`{}`)
	rm := &reqMeta{meta: projectKey(activeKey(1, 1, 10)), format: domain.FormatOpenAIResponses}
	body := []byte(`{"model":"gpt-4o","input":"hi"}`)
	measure := func() float64 {
		return testing.AllocsPerRun(500, func() {
			in := f.firstRoute(r.Context(), r, rm, "simple", "gpt-4o", cap(body))
			in.media, _ = inspectMedia(body, rm.format, f.filesEnabled())
			d := f.admitFirst(&in)
			if !f.promoteFirst(&in, &d) {
				panic("no lease")
			}
			d.release()
		})
	}
	enabled := measure()
	f.cfg.FilesTemplateID, f.cfg.FilesModel = 0, ""
	require.Equal(t, measure(), enabled)
}

func TestFileNoLookupOnUnmanagedInput(t *testing.T) {
	f := fileRoute(t, domain.FormatOpenAIResponses)
	mr, store, hook := contFixture(t)
	mr.SetTime(fileTime)
	f.cont = store
	for _, body := range []string{`{"model":"gpt-4o","input":"file_id"}`, mediaClientVideo, `{"model":"gpt-4o","metadata":{"file_id":"file-A"}}`} {
		require.Equal(t, 200, postMedia(f.Proxy, "/v1/responses", body).Code)
	}
	f.cfg.FilesModel, f.cfg.FilesTemplateID = "", 0
	require.Equal(t, 200, postMedia(f.Proxy, "/v1/responses", fileInput).Code)
	require.Zero(t, hook.n.Load())
}

func TestFileWSFirstAndFollowups(t *testing.T) {
	const resp, ws = domain.FormatOpenAIResponses, domain.FormatOpenAIResponsesWS
	for _, how := range []string{"unknown first", "project handshake", "mixed project", "active round", "later foreign key", "wrong lease", "pending", "dial failure"} {
		t.Run(how, func(t *testing.T) {
			var upgrades, received atomic.Int32
			complete := make(chan struct{})
			up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				upgrades.Add(1)
				if how == "dial failure" {
					w.WriteHeader(500)
					return
				}
				c, err := websocket.Accept(w, r, nil)
				if err != nil {
					return
				}
				defer c.CloseNow()
				if _, _, err = c.Read(t.Context()); err != nil {
					return
				}
				received.Add(1)
				if c.Write(t.Context(), websocket.MessageText, []byte(`{"type":"response.created","response":{"id":"resp_ws"}}`)) != nil {
					return
				}
				select {
				case <-complete:
				case <-t.Context().Done():
					return
				}
				if c.Write(t.Context(), websocket.MessageText, []byte(`{"type":"response.completed","response":{"id":"resp_ws","usage":{"input_tokens":3,"output_tokens":5}}}`)) != nil {
					return
				}
				for {
					typ, b, err := c.Read(t.Context())
					if err != nil {
						return
					}
					received.Add(1)
					if c.Write(t.Context(), typ, b) != nil {
						return
					}
				}
			}))
			t.Cleanup(up.Close)
			mr, store, hook := contFixture(t)
			mr.SetTime(fileTime)
			tpl := &domain.Template{ID: 1, BaseURL: up.URL, CredentialType: credential.TypeAPIKey, SupportedFormats: []domain.RequestFormat{resp, ws}, Models: []string{"gpt-4o"}}
			a, b := contAcc(1, tpl, "sk-a", up.URL), contAcc(2, tpl, "sk-b", up.URL)
			a.BaseURL, b.BaseURL, a.MaxConcurrency = nil, nil, 1
			if how == "mixed project" {
				other := *tpl
				other.ID = 2
				a.TemplateID, a.Template = other.ID, &other
			}
			f := &admissionFixture{Proxy: contProxy(t, ws, []*domain.Account{a, b}, store)}
			f.cfg.FilesModel, f.cfg.FilesTemplateID = "gpt-4o", 1
			owner, issuing := issuingOwner, a
			if how == "later foreign key" {
				owner.KeyID++
			}
			if how == "wrong lease" || how == "mixed project" {
				issuing = b
			}
			rec := fileRecordFor(t, issuing, "file-A")
			if how != "unknown first" {
				require.NoError(t, store.PublishFile(t.Context(), owner, rec))
			}
			first := fileInput // even with missing response.create type
			if how == "later foreign key" || how == "wrong lease" {
				first = admissionWSFirst
			}
			if how == "project handshake" || how == "mixed project" {
				gw := contWSServer(t, f.Proxy)
				headers := http.Header{"OpenAI-Organization": {"other"}}
				if how == "mixed project" {
					_, err := store.CreateOrRefresh(t.Context(), 1, 10, contRouteID(t, ws, "gpt-4o", domain.OpResponsesWS), contProtocolWS, "resp_prev", b.ID, rec.Binding.Fingerprint, b.IdentityRevision)
					require.NoError(t, err)
					pinned := dialPatchWS(t, gw, headers)
					defer pinned.CloseNow()
					require.NoError(t, pinned.Write(t.Context(), websocket.MessageText, []byte(`{"type":"response.create",`+admissionFollowUp[1:])))
					requireFileWSError(t, readResponsesWSFrame(t, pinned), 400)
					require.Zero(t, upgrades.Load())
				}
				c := dialPatchWS(t, gw, headers)
				defer c.CloseNow()
				hook.n.Store(0)
				require.NoError(t, c.Write(t.Context(), websocket.MessageText, []byte(admissionWSFirst)))
				if how == "mixed project" {
					require.Equal(t, "response.created", gjson.GetBytes(readResponsesWSFrame(t, c), "type").String())
					hook.n.Store(0)
					require.NoError(t, c.Write(t.Context(), websocket.MessageText, []byte(fileInput)))
				}
				requireFileWSError(t, readResponsesWSFrame(t, c), 400)
				require.Zero(t, hook.n.Load())
				if how == "project handshake" {
					require.Zero(t, upgrades.Load())
				}
				return
			}
			var release func()
			if how == "pending" {
				f.cfg.ConcurrencyWaitTimeout = 5 * time.Second
				f.waiting = admission.New(4)
				holder, _ := f.hold(t, ws)
				release = holder.Handle.Release
			}
			c, done := f.openWS(t, first)
			if how == "unknown first" || how == "dial failure" {
				frame := readResponsesWSFrame(t, c)
				if how == "unknown first" {
					requireFileWSError(t, frame, 404)
					require.Zero(t, upgrades.Load())
				} else {
					require.Equal(t, "error", gjson.GetBytes(frame, "type").String())
					require.EqualValues(t, 1, upgrades.Load())
				}
				return
			}
			if how == "pending" {
				require.Eventually(t, func() bool { return f.admission.account.Load() == 1 }, 2*time.Second, time.Millisecond)
				require.NoError(t, c.Write(t.Context(), websocket.MessageBinary, []byte(strings.Replace(fileInput, "file-A", "file-X", 1))))
				release()
			}
			created := readResponsesWSFrame(t, c)
			if how == "pending" {
				rejected := readResponsesWSFrame(t, c)
				if gjson.GetBytes(created, "type").String() == "error" {
					created, rejected = rejected, created
				}
				requireFileWSError(t, rejected, 404)
			}
			require.Equal(t, "response.created", gjson.GetBytes(created, "type").String())
			reject := func(frame string, status int) {
				t.Helper()
				require.NoError(t, c.Write(t.Context(), websocket.MessageText, []byte(frame)))
				requireFileWSError(t, readResponsesWSFrame(t, c), status)
			}
			switch how {
			case "active round":
				reject(strings.Replace(fileInput, "file-A", "file-X", 1), 404)
				reject(strings.Replace(fileInput, "input_file", "input_text", 1), 400)
				reject(`{"previous_response_id":"missing",`+fileInput[1:], 410)
				reject(`{"type":"response.create",`+fileInput[1:len(fileInput)-1], 400)
				stale := rec
				stale.ID, stale.Binding.IdentityRevision = "file-B", 2
				require.NoError(t, store.PublishFile(t.Context(), owner, stale))
				reject(strings.Replace(fileInput, "file-A", "file-B", 1), 409)
				stale = rec
				stale.ID = "file-C"
				stale.Binding.Fingerprint[0] ^= 1
				require.NoError(t, store.PublishFile(t.Context(), owner, stale))
				reject(strings.Replace(fileInput, "file-A", "file-C", 1), 409)
				_, err := store.CreateOrRefresh(t.Context(), 1, 10, contRouteID(t, ws, "gpt-4o", domain.OpResponsesWS), contProtocolWS, "other", 2, rec.Binding.Fingerprint, 1)
				require.NoError(t, err)
				reject(`{"type":"response.create","previous_response_id":"other",`+fileInput[1:], 409)
				mr.SetError("ERR private-storage")
				reject(fileInput, 503)
				mr.SetError("")
			case "later foreign key":
				reject(fileInput, 404)
			case "wrong lease":
				reject(fileInput, 409)
			}
			close(complete)
			require.Equal(t, "response.completed", gjson.GetBytes(readResponsesWSFrame(t, c), "type").String())
			expect := int32(2)
			if how == "active round" {
				good := `{"previous_response_id":"resp_ws",` + fileInput[1:]
				require.NoError(t, c.Write(t.Context(), websocket.MessageText, []byte(good)))
				require.JSONEq(t, good, string(readResponsesWSFrame(t, c)))
				expect++
				require.NoError(t, store.RevokeFile(t.Context(), owner, rec))
				reject(fileInput, 404)
			}
			hook.n.Store(0)
			// The echo must not introduce a new response_id (that legitimately binds in Redis).
			const control = `{"type":"response.cancel","response_id":"resp_ws","event_id":"file-A"}`
			require.NoError(t, c.Write(t.Context(), websocket.MessageText, []byte(control)))
			require.Equal(t, control, string(readResponsesWSFrame(t, c)))
			require.Zero(t, hook.n.Load())
			require.Equal(t, expect, received.Load())
			require.EqualValues(t, 1, upgrades.Load())
			_ = c.CloseNow()
			waitAdmissionWSDone(t, done)
			require.EqualValues(t, 1, f.rec.Pending())
		})
	}
}

func requireFileWSError(t *testing.T, frame []byte, status int) {
	t.Helper()
	require.Equal(t, "error", gjson.GetBytes(frame, "type").String(), string(frame))
	require.EqualValues(t, status, gjson.GetBytes(frame, "status").Int(), string(frame))
	require.NotContains(t, string(frame), "file-A")
	require.NotContains(t, string(frame), "private-")
}
