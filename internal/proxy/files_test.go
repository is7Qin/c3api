// SPDX-License-Identifier: AGPL-3.0-or-later
package proxy

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"io"
	"mime/multipart"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"

	"github.com/is7qin/c3api/internal/continuation"
	"github.com/is7qin/c3api/internal/credential"
	"github.com/is7qin/c3api/internal/domain"
)

const filesPath = "/v1/files/file-A"

func filesMetadata(id string, ttl int64) string {
	return fmt.Sprintf(`{"object":"file","id":%q,"filename":"audio.wav","bytes":4,"purpose":"user_data","created_at":%d,"expires_at":%d}`, id, fileTime.Unix(), fileTime.Unix()+ttl)
}

func filesFixture(t *testing.T, handler http.HandlerFunc) (*Proxy, *miniredis.Miniredis, *domain.Account) {
	t.Helper()
	up := httptest.NewServer(handler)
	t.Cleanup(up.Close)
	tpl := &domain.Template{ID: 1, BaseURL: up.URL, CredentialType: credential.TypeAPIKey, SupportedFormats: []domain.RequestFormat{domain.FormatOpenAIResponses}, Models: []string{"gpt-4o"}}
	a := contAcc(1, tpl, "sk-files-test", up.URL)
	a.BaseURL = nil
	other := *tpl
	other.ID = 2
	b := contAcc(2, &other, "sk-unrelated", up.URL)
	b.BaseURL = nil
	p := newPatchProxy(t, nil, map[int64][]*domain.Account{10: {b, a}}, nil, nil, "", nil)
	mr, store, _ := contFixture(t)
	mr.SetTime(fileTime)
	p.cont = store
	p.cfg.FilesModel, p.cfg.FilesTemplateID = "gpt-4o", 1
	p.auth.Upsert("ck-other", activeKey(2, 1, 10))
	return p, mr, a
}

func filesUpload(t *testing.T, parts ...string) *http.Request {
	t.Helper()
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	for _, field := range parts {
		name, value, _ := strings.Cut(field, "=")
		if name == "file" {
			part, err := mw.CreateFormFile(name, value)
			require.NoError(t, err)
			_, err = io.WriteString(part, "WAVE")
			require.NoError(t, err)
		} else {
			require.NoError(t, mw.WriteField(name, value))
		}
	}
	require.NoError(t, mw.Close())
	r := httptest.NewRequest(http.MethodPost, "/v1/files", &buf)
	r.Header.Set("Content-Type", mw.FormDataContentType())
	return r
}

func filesDo(p *Proxy, r *http.Request) *httptest.ResponseRecorder {
	if r.Header.Get("Authorization") == "" {
		r.Header.Set("Authorization", "Bearer ck-1")
	}
	w := httptest.NewRecorder()
	AIRouter(p).ServeHTTP(w, r)
	return w
}

func filesStatus(t *testing.T, p *Proxy, r *http.Request, want int) *httptest.ResponseRecorder {
	t.Helper()
	w := filesDo(p, r)
	require.Equal(t, want, w.Code, "%s %s: %.200s", r.Method, r.URL, w.Body.String())
	if want >= 400 {
		require.NotEmpty(t, gjson.Get(w.Body.String(), "error.message").String())
		require.NotContains(t, w.Body.String(), "file-A")
		require.NotContains(t, w.Body.String(), "private")
		require.NotContains(t, w.Body.String(), "sk-files-test")
	}
	require.Zero(t, p.Inflight())
	require.Zero(t, p.auth.InFlightUsers()[1])
	ri, ok := p.sched.Runtime(1)
	require.True(t, ok)
	require.Zero(t, ri.Concurrency)
	return w
}

func TestFilesLifecycle(t *testing.T) {
	for _, ttl := range []int64{86400, 3600} {
		t.Run(fmt.Sprint(ttl), func(t *testing.T) {
			r := filesUpload(t, "file=audio.wav", "purpose=user_data")
			if ttl == 3600 {
				r = filesUpload(t, "purpose=user_data", "expires_after[seconds]=3600", "file=audio.wav", "expires_after[anchor]=created_at")
			}
			r.Header.Set("X-Private-Test", "private")
			r.Header.Set("Cookie", "private")
			original := r.Header.Get("Content-Type")
			var calls atomic.Int32
			var store *continuation.Store
			p, _, _ := filesFixture(t, func(w http.ResponseWriter, req *http.Request) {
				calls.Add(1)
				if req.Header.Get("Authorization") != "Bearer sk-files-test" || req.Header.Get("X-Private-Test") != "" || req.Header.Get("Cookie") != "" || req.URL.RawQuery != "" {
					t.Error("wrong account or relayed client data")
				}
				w.Header().Set("X-Private-Test", "private")
				switch req.Method + " " + req.URL.Path {
				case "POST /v1/files":
					if req.Header.Get("Content-Type") == original || req.ParseMultipartForm(1024) != nil {
						t.Error("not a freshly built multipart request")
						return
					}
					if len(req.MultipartForm.Value) != 3 || req.FormValue("purpose") != "user_data" || req.FormValue("expires_after[anchor]") != "created_at" || req.FormValue("expires_after[seconds]") != fmt.Sprint(ttl) {
						t.Error("incorrect upstream fields")
					}
					f, fh, err := req.FormFile("file")
					if err != nil {
						t.Error(err)
						return
					}
					defer f.Close()
					data, err := io.ReadAll(f)
					if err != nil || string(data) != "WAVE" || fh.Filename != "audio.wav" {
						t.Error("uploaded bytes or filename changed")
					}
					io.WriteString(w, strings.TrimSuffix(filesMetadata("file-A", ttl), "}")+`,"status_details":"private"}`)
				case "POST /v1/responses":
					data, err := io.ReadAll(req.Body)
					if err != nil || gjson.GetBytes(data, "input.0.content.0.file_id").String() != "file-A" {
						t.Error("file not delivered")
					}
					io.WriteString(w, `{"model":"gpt-4o","output":[],"usage":{"input_tokens":3,"output_tokens":2}}`)
				case "GET " + filesPath + "/content":
					w.Header().Set("Content-Type", "text/html")
					w.Header().Set("Content-Disposition", "inline")
					io.WriteString(w, "WAVE")
				case "DELETE " + filesPath:
					if _, err := store.LookupFiles(req.Context(), issuingOwner, []string{"file-A"}); err != continuation.ErrFileNotFound {
						t.Error("DELETE dispatched before revocation")
					}
					io.WriteString(w, `{"object":"file","id":"file-A","deleted":true,"extra":"private"}`)
				default:
					t.Errorf("unexpected provider operation %s %s", req.Method, req.URL)
				}
			})
			store = p.cont
			meta := filesMetadata("file-A", ttl)
			w := filesStatus(t, p, r, 200)
			require.JSONEq(t, meta, w.Body.String())
			require.Empty(t, w.Header().Get("X-Private-Test"))
			require.Zero(t, p.rec.Pending())
			w = postMedia(p, "/v1/responses", fileInput)
			require.Equal(t, 200, w.Code, w.Body.String())
			require.EqualValues(t, 1, p.rec.Pending())
			for _, path := range []string{filesPath, filesPath + "/content", "/v1/files"} {
				req := httptest.NewRequest("GET", path, nil)
				req.Header.Set("Authorization", "Bearer ck-other")
				status := 404
				if path == "/v1/files" {
					status = 200
				}
				w = filesStatus(t, p, req, status)
				require.NotContains(t, w.Body.String(), "audio.wav")
			}
			foreign := httptest.NewRequest("DELETE", filesPath, nil)
			foreign.Header.Set("Authorization", "Bearer ck-other")
			filesStatus(t, p, foreign, 404)
			w = filesStatus(t, p, httptest.NewRequest("GET", filesPath, nil), 200)
			require.JSONEq(t, meta, w.Body.String())
			w = filesStatus(t, p, httptest.NewRequest("GET", "/v1/files", nil), 200)
			require.JSONEq(t, `{"object":"list","data":[`+meta+`],"has_more":false,"first_id":"file-A","last_id":"file-A"}`, w.Body.String())
			require.EqualValues(t, 2, calls.Load())
			w = filesStatus(t, p, httptest.NewRequest("GET", filesPath+"/content", nil), 200)
			require.Equal(t, "WAVE", w.Body.String())
			require.Equal(t, "4", w.Header().Get("Content-Length"))
			require.Equal(t, "application/octet-stream", w.Header().Get("Content-Type"))
			require.Equal(t, "nosniff", w.Header().Get("X-Content-Type-Options"))
			require.Contains(t, w.Header().Get("Content-Disposition"), "attachment")
			require.Empty(t, w.Header().Get("X-Private-Test"))
			w = filesStatus(t, p, httptest.NewRequest("DELETE", filesPath, nil), 200)
			require.JSONEq(t, `{"object":"file","id":"file-A","deleted":true}`, w.Body.String())
			filesStatus(t, p, httptest.NewRequest("DELETE", filesPath, nil), 404)
			filesStatus(t, p, httptest.NewRequest("GET", filesPath, nil), 404)
			require.EqualValues(t, 1, p.rec.Pending(), "only inference may emit usage")
			require.Equal(t, 404, postMedia(p, "/v1/responses", fileInput).Code)
			require.EqualValues(t, 4, calls.Load())
		})
	}
}

func TestFilesScopeAndPagination(t *testing.T) {
	p, mr, a := filesFixture(t, func(http.ResponseWriter, *http.Request) { t.Error("unexpected upstream call") })
	for _, id := range []string{"file-B", "file-C", "file-A"} {
		rec := fileRecordFor(t, a, id)
		if id == "file-C" {
			rec.CreatedAt--
		}
		require.NoError(t, p.cont.PublishFile(t.Context(), issuingOwner, rec))
	}
	for _, tc := range []struct {
		query, ids string
		more       bool
	}{
		{"", `["file-B","file-A","file-C"]`, false},
		{"?purpose=user_data&limit=1", `["file-B"]`, true},
		{"?order=desc&after=file-B&limit=1", `["file-A"]`, true},
		{"?order=asc&limit=100", `["file-C","file-A","file-B"]`, false},
		{"?order=asc&after=file-A", `["file-B"]`, false},
		{"?after=file-C", `[]`, false},
	} {
		w := filesStatus(t, p, httptest.NewRequest("GET", "/v1/files"+tc.query, nil), 200)
		require.JSONEq(t, tc.ids, gjson.Get(w.Body.String(), "data.#.id").Raw)
		require.Equal(t, tc.more, gjson.Get(w.Body.String(), "has_more").Bool())
	}
	for _, query := range []string{"limit=0", "limit=101", "limit=%2B1", "order=ASC", "purpose=assistants", "after=", "limit=1&limit=2", "order=asc&&limit=2", "model=x", "after=file%2FA", "purpose=%ff", "limit=1%xx"} {
		filesStatus(t, p, httptest.NewRequest("GET", "/v1/files?"+query, nil), 400)
	}
	filesStatus(t, p, httptest.NewRequest("GET", "/v1/files?after=file-missing", nil), 404)
	for _, bad := range []string{"file-A%2Fextra", "file-A%3Fcontent", "file-A%5Cfoo", "file-A?extra=1", "..", "file"} {
		filesStatus(t, p, httptest.NewRequest("DELETE", "/v1/files/"+bad, nil), 400)
	}
	for _, method := range []string{"GET", "DELETE", "POST"} {
		r := httptest.NewRequest(method, filesPath, nil)
		if method == "POST" {
			r = filesUpload(t, "file=audio.wav", "purpose=user_data")
		}
		r.Header.Set("OpenAI-Organization", "")
		filesStatus(t, p, r, 400)
	}
	p.cfg.FilesTemplateID = 2
	filesStatus(t, p, httptest.NewRequest("DELETE", filesPath, nil), 409)
	p.cfg.FilesTemplateID = 1
	filesStatus(t, p, httptest.NewRequest("GET", filesPath, nil), 200)
	mr.SetError("ERR private")
	filesStatus(t, p, httptest.NewRequest("DELETE", filesPath, nil), 503)
	filesStatus(t, p, httptest.NewRequest("GET", "/v1/files", nil), 503)
	mr.SetError("")
	filesStatus(t, p, httptest.NewRequest("GET", filesPath, nil), 200)
	m := activeKey(1, 1, 10)
	m.GroupEntitled = false
	p.auth.Upsert("ck-1", m)
	filesStatus(t, p, httptest.NewRequest("GET", "/v1/files", nil), 403)
	filesStatus(t, p, filesUpload(t, "file=audio.wav", "purpose=user_data"), 403)
	r := httptest.NewRequest("GET", filesPath, nil)
	r.Header.Set("Authorization", "Bearer bad-key")
	filesStatus(t, p, r, 401)
	p.cfg.FilesModel, p.cfg.FilesTemplateID = "", 0
	for _, req := range []*http.Request{httptest.NewRequest("GET", filesPath, nil), httptest.NewRequest("GET", "/v1/files", nil), httptest.NewRequest("DELETE", filesPath, nil), httptest.NewRequest("GET", filesPath+"/content", nil), filesUpload(t)} {
		require.Equal(t, 404, filesDo(p, req).Code)
	}
}

type filesDeadlineConn struct {
	net.Conn
	deadline time.Time
}

func (c *filesDeadlineConn) SetWriteDeadline(deadline time.Time) error {
	c.deadline = deadline
	return c.Conn.SetWriteDeadline(deadline)
}

type filesBlockedWriter struct {
	*httptest.ResponseRecorder
	*filesDeadlineConn
	err error
}

func (w *filesBlockedWriter) Write(b []byte) (int, error) {
	n, err := w.Conn.Write(b)
	w.err = err
	return n, err
}

func TestFilesJSONBackpressure(t *testing.T) {
	p, _, a := filesFixture(t, func(http.ResponseWriter, *http.Request) { t.Error("unexpected upstream call") })
	require.NoError(t, p.cont.PublishFile(t.Context(), issuingOwner, fileRecordFor(t, a, "file-A")))
	p.cfg.UpstreamTimeout = 20 * time.Millisecond
	for _, tc := range []struct {
		path, key string
		status    int
	}{
		{"/v1/files", "ck-1", 200}, {filesPath, "ck-1", 200},
		{"/v1/files?limit=0", "ck-1", 400}, {"/v1/files", "bad-key", 401},
	} {
		server, client := net.Pipe()
		// No reader: only the gateway write deadline should unblock Write.
		watchdog := time.AfterFunc(3*time.Second, func() { _ = client.Close() })
		w := &filesBlockedWriter{ResponseRecorder: httptest.NewRecorder(), filesDeadlineConn: &filesDeadlineConn{Conn: server}}
		r := httptest.NewRequest("GET", tc.path, nil)
		r.Header.Set("Authorization", "Bearer "+tc.key)
		AIRouter(p).ServeHTTP(w, r)
		watchdog.Stop()
		_ = server.Close()
		_ = client.Close()
		require.Equal(t, tc.status, w.Code)
		require.ErrorIs(t, w.err, os.ErrDeadlineExceeded)
		require.NotZero(t, w.deadline, "deadline must cover finalization after the handler returns")
		require.Zero(t, p.Inflight())
		require.Zero(t, p.auth.InFlightUsers()[1])
	}
	filesStatus(t, p, httptest.NewRequest("GET", "/v1/files", nil), 200)
}

// Give net/http one real, unbuffered connection. Serve returns after the
// second Accept; the first request still runs through finishRequest.
type filesPipeListener struct {
	conn     net.Conn
	accepted bool
}

func (l *filesPipeListener) Accept() (net.Conn, error) {
	if l.accepted {
		return nil, net.ErrClosed
	}
	l.accepted = true
	return l.conn, nil
}
func (l *filesPipeListener) Addr() net.Addr { return l.conn.LocalAddr() }
func (l *filesPipeListener) Close() error   { return nil }

func TestFilesFinalFlush(t *testing.T) {
	for _, mode := range []string{"JSON", "content", "keepalive"} {
		t.Run(mode, func(t *testing.T) {
			p, _, a := filesFixture(t, func(w http.ResponseWriter, r *http.Request) {
				io.WriteString(w, "WAVE")
			})
			rec := fileRecordFor(t, a, "file-A")
			rec.Bytes = 4
			require.NoError(t, p.cont.PublishFile(t.Context(), issuingOwner, rec))
			p.cfg.UpstreamTimeout = 200 * time.Millisecond
			server, client := net.Pipe()
			defer client.Close()
			defer server.Close()
			require.NoError(t, client.SetDeadline(time.Now().Add(4*time.Second)))
			state := make(chan http.ConnState, 3)
			srv := http.Server{Handler: AIRouter(p), ConnState: func(_ net.Conn, s http.ConnState) {
				if s == http.StateClosed || s == http.StateIdle {
					state <- s
				}
			}}
			conn := &filesDeadlineConn{Conn: server}
			require.ErrorIs(t, srv.Serve(&filesPipeListener{conn: conn}), net.ErrClosed)
			request := func(path string) {
				_, err := fmt.Fprintf(client, "GET %s HTTP/1.1\r\nHost: local\r\nAuthorization: Bearer ck-1\r\n\r\n", path)
				require.NoError(t, err)
			}
			if mode == "keepalive" {
				br := bufio.NewReader(client)
				for _, path := range []string{"/v1/files", filesPath + "/content"} {
					request(path)
					resp, err := http.ReadResponse(br, nil)
					require.NoError(t, err)
					body, err := io.ReadAll(resp.Body)
					resp.Body.Close()
					require.NoError(t, err)
					require.Equal(t, 200, resp.StatusCode)
					if path == "/v1/files" {
						require.Equal(t, "file-A", gjson.GetBytes(body, "data.0.id").String())
					} else {
						require.Equal(t, "WAVE", string(body))
					}
					select {
					case s := <-state:
						require.Equal(t, http.StateIdle, s)
						require.Zero(t, conn.deadline, "no stale deadline on a reusable connection")
					case <-time.After(2 * time.Second):
						t.Fatal("connection did not become reusable")
					}
				}
				return
			}
			if mode == "content" {
				request(filesPath + "/content")
			} else {
				request("/v1/files")
			}
			// No client read: even small responses buffered by net/http must time out.
			select {
			case s := <-state:
				require.Equal(t, http.StateClosed, s)
			case <-time.After(2 * time.Second):
				t.Fatal("final net/http flush still blocked after the Files deadline")
			}
			require.Zero(t, p.Inflight())
		})
	}
}

func TestFilesCancellationDoesNotFlush(t *testing.T) {
	p, _, _ := filesFixture(t, func(http.ResponseWriter, *http.Request) { t.Error("unexpected upstream call") })
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	r := httptest.NewRequest("GET", "/v1/files", nil).WithContext(ctx)
	r.Header.Set("Authorization", "Bearer ck-1")
	w := &httptest.ResponseRecorder{Body: new(bytes.Buffer)} // Code stays zero only if nothing was committed.
	AIRouter(p).ServeHTTP(w, r)
	require.Zero(t, w.Code)
	require.False(t, w.Flushed)
	require.Empty(t, w.Body.String())
	require.Zero(t, p.Inflight())
}

func TestFilesGuardAndPinnedDelete(t *testing.T) {
	p, _, a := filesFixture(t, func(http.ResponseWriter, *http.Request) { t.Error("unexpected provider call") })
	require.NoError(t, p.cont.PublishFile(t.Context(), issuingOwner, fileRecordFor(t, a, "file-A")))
	a.IdentityRevision++
	require.NoError(t, p.sched.InvalidateAllSync())
	publishTestRoutes(t, p.sched)
	filesStatus(t, p, httptest.NewRequest("DELETE", filesPath, nil), 409)
	filesStatus(t, p, httptest.NewRequest("GET", filesPath, nil), 200) // no revoke without a valid lease
	p.cfg.FilesTemplateID = 999
	filesStatus(t, p, filesUpload(t, "file=audio.wav", "purpose=user_data"), 503)
	p.cfg.FilesTemplateID = 1
	p.cfg.BillingCapture = true
	key := activeKey(1, 1, 10)
	key.HasQuota, key.Quota, key.QuotaUsed = true, 1, 1
	p.auth.Upsert("ck-1", key)
	filesStatus(t, p, httptest.NewRequest("GET", "/v1/files", nil), 429)
	filesStatus(t, p, filesUpload(t, "file=audio.wav", "purpose=user_data"), 429)
	require.Zero(t, p.rec.Pending())
}

// Interleave with the actual Lua publication, after the command but before
// its result reaches the HTTP handler.
type filesAfterEval struct {
	contHook
	after func() error
}

func (h *filesAfterEval) ProcessHook(next redis.ProcessHook) redis.ProcessHook {
	return func(ctx context.Context, cmd redis.Cmder) error {
		err := next(ctx, cmd)
		if err == nil && cmd.Name() == "eval" {
			return h.after()
		}
		return err
	}
}

func filesInterceptPublish(t *testing.T, mr *miniredis.Miniredis, after func() error) *continuation.Store {
	t.Helper()
	client := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	t.Cleanup(func() { _ = client.Close() })
	client.AddHook(&filesAfterEval{after: after})
	store, err := continuation.New(client, "cont-test-secret-0123456789")
	require.NoError(t, err)
	return store
}

func TestFilesLostACKDoesNotDelete(t *testing.T) {
	p, mr, _ := filesFixture(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "POST" {
			t.Error("destructive compensation after lost acknowledgement")
		}
		io.WriteString(w, filesMetadata("file-A", 86400))
	})
	reader := p.cont
	p.cont = filesInterceptPublish(t, mr, func() error { return io.ErrUnexpectedEOF })
	filesStatus(t, p, filesUpload(t, "file=audio.wav", "purpose=user_data"), 503)
	_, err := reader.LookupFiles(t.Context(), issuingOwner, []string{"file-A"})
	require.NoError(t, err, "the binding really was committed")
}

func TestFilesPublicationFailure(t *testing.T) {
	valid := filesMetadata("file-A", 86400)
	for _, tc := range []struct {
		name, response string
		status         int
	}{
		{"non-2xx", "private", 502}, {"redirect", "private", 502}, {"missing", `{}`, 502},
		{"oversized", valid + strings.Repeat(" ", 64<<10), 502}, {"trailing", valid + `{}`, 502},
		{"wrong object", strings.Replace(valid, `"file"`, `"other"`, 1), 502},
		{"wrong purpose", strings.Replace(valid, "user_data", "assistants", 1), 502},
		{"wrong name", strings.Replace(valid, "audio.wav", "private.wav", 1), 502},
		{"unsafe id", filesMetadata("file-A/other", 86400), 502},
		{"leaked key", filesMetadata("file-sk-files-test", 86400), 502},
		{"duplicate", `{"id":"file-B",` + valid[1:], 502},
		{"wrong size", strings.Replace(valid, `"bytes":4`, `"bytes":40`, 1), 502},
		{"wrong expiry", filesMetadata("file-A", 86401), 502}, {"shorter expiry", filesMetadata("file-A", 3600), 502},
		{"storage down", valid, 503}, {"collision", valid, 409}, {"owner cap", valid, 429},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var creates, deletes atomic.Int32
			p, mr, a := filesFixture(t, func(w http.ResponseWriter, r *http.Request) {
				if r.Method == "DELETE" && r.URL.Path == filesPath && r.Header.Get("Authorization") == "Bearer sk-files-test" {
					deletes.Add(1)
					w.WriteHeader(500)
					return
				}
				creates.Add(1)
				if tc.name == "non-2xx" {
					w.WriteHeader(500)
				} else if tc.name == "redirect" {
					http.Redirect(w, r, "/private", 302)
					return
				}
				io.WriteString(w, tc.response)
			})
			store := p.cont
			other := issuingOwner
			other.KeyID++
			switch tc.name {
			case "collision":
				require.NoError(t, p.cont.PublishFile(t.Context(), other, fileRecordFor(t, a, "file-A")))
			case "owner cap":
				for i := range 100 {
					require.NoError(t, p.cont.PublishFile(t.Context(), issuingOwner, fileRecordFor(t, a, fmt.Sprintf("file-%d", i))))
				}
				// No fence on a limit refusal. Another owner can claim the ID
				// before this handler even receives that refusal.
				p.cont = filesInterceptPublish(t, mr, func() error {
					return store.PublishFile(t.Context(), other, fileRecordFor(t, a, "file-A"))
				})
			case "storage down":
				mr.SetError("ERR private")
			}
			filesStatus(t, p, filesUpload(t, "file=audio.wav", "purpose=user_data"), tc.status)
			require.EqualValues(t, 1, creates.Load())
			mr.SetError("")
			_, err := store.LookupFiles(t.Context(), issuingOwner, []string{"file-A"})
			require.ErrorIs(t, err, continuation.ErrFileNotFound)
			if tc.name == "collision" || tc.name == "owner cap" {
				_, err = store.LookupFiles(t.Context(), other, []string{"file-A"})
				require.NoError(t, err)
			}
			require.Zero(t, deletes.Load(), "a refused publication never authorizes remote deletion")
			require.Zero(t, p.rec.Pending())
		})
	}
}

func TestFilesDeleteFailsClosed(t *testing.T) {
	for _, code := range []int{0, 404, 500, 200} {
		t.Run(fmt.Sprint(code), func(t *testing.T) {
			var hits atomic.Int32
			p, _, a := filesFixture(t, func(w http.ResponseWriter, r *http.Request) {
				hits.Add(1)
				if code == 0 {
					panic(http.ErrAbortHandler)
				}
				w.WriteHeader(code)
				io.WriteString(w, `{"object":"file","id":"file-private","deleted":true}`)
			})
			require.NoError(t, p.cont.PublishFile(t.Context(), issuingOwner, fileRecordFor(t, a, "file-A")))
			want := 502
			if code == 404 {
				want = 200
			}
			w := filesStatus(t, p, httptest.NewRequest("DELETE", filesPath, nil), want)
			require.NotContains(t, w.Body.String(), "private")
			filesStatus(t, p, httptest.NewRequest("DELETE", filesPath, nil), 404)
			filesStatus(t, p, httptest.NewRequest("GET", filesPath+"/content", nil), 404)
			require.EqualValues(t, 1, hits.Load())
		})
	}
}

func TestFilesContentBoundaries(t *testing.T) {
	for _, mode := range []string{"short", "long", "encoded", "failure", "over limit", "stream short", "stream long", "stream exact"} {
		t.Run(mode, func(t *testing.T) {
			var calls atomic.Int32
			p, _, a := filesFixture(t, func(w http.ResponseWriter, req *http.Request) {
				calls.Add(1)
				if strings.HasPrefix(mode, "stream") {
					w.(http.Flusher).Flush()
					io.WriteString(w, strings.Repeat("x", 64<<10))
				} else if mode == "failure" {
					w.WriteHeader(403)
				} else if mode == "encoded" {
					w.Header().Set("Content-Encoding", "gzip")
				}
				if strings.HasSuffix(mode, "short") {
					io.WriteString(w, "WAV")
				} else if mode == "stream exact" || mode == "encoded" {
					io.WriteString(w, "WAVE")
				} else {
					io.WriteString(w, "WAVEprivate")
				}
			})
			rec := fileRecordFor(t, a, "file-A")
			rec.Bytes = 4
			if strings.HasPrefix(mode, "stream") {
				rec.Bytes += 64 << 10
			}
			require.NoError(t, p.cont.PublishFile(t.Context(), issuingOwner, rec))
			if mode == "over limit" {
				p.cfg.MaxBodySize = 3
			}
			if !strings.HasPrefix(mode, "stream") {
				want := 502
				if mode == "over limit" {
					want = 413
				}
				filesStatus(t, p, httptest.NewRequest("GET", filesPath+"/content", nil), want)
				if mode == "over limit" {
					require.Zero(t, calls.Load())
				}
				return
			}
			gateway := httptest.NewServer(AIRouter(p))
			defer gateway.Close()
			req, err := http.NewRequestWithContext(t.Context(), "GET", gateway.URL+filesPath+"/content", nil)
			require.NoError(t, err)
			req.Header.Set("Authorization", "Bearer ck-1")
			resp, err := gateway.Client().Do(req)
			require.NoError(t, err)
			defer resp.Body.Close()
			require.Equal(t, 200, resp.StatusCode)
			body, err := io.ReadAll(resp.Body)
			if mode == "stream exact" {
				require.NoError(t, err)
				require.Equal(t, strings.Repeat("x", 64<<10)+"WAVE", string(body))
			} else {
				require.Error(t, err)
				require.Less(t, int64(len(body)), rec.Bytes)
				require.NotContains(t, string(body), "private")
				require.NotContains(t, string(body), "error")
			}
		})
	}
}

func filesTemp(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	for _, key := range []string{"TMPDIR", "TEMP", "TMP"} {
		t.Setenv(key, dir)
	}
	return dir
}

func TestFilesMultipartParameterAliases(t *testing.T) {
	t.Run("extended boundary", func(t *testing.T) {
		p, _, _ := filesFixture(t, func(http.ResponseWriter, *http.Request) { t.Error("unexpected upstream call") })
		r := filesUpload(t, "file=audio.wav", "purpose=user_data")
		r.Header.Set("Content-Type", strings.Replace(r.Header.Get("Content-Type"), "boundary=", "boundary*=utf-8''", 1))
		filesStatus(t, p, r, 400)
	})
	for _, tc := range []struct {
		name, disposition string
		status            int
	}{
		{"extended shadows filename", `name="file"; filename="audio.wav"; filename*=UTF-8''%2A%3B`, 400},
		{"extended first", `FILENAME*=utf-8''%2A%3B; name="file"; filename="audio.wav"`, 400},
		{"extended name", `name*=utf-8''file; filename="audio.wav"`, 400},
		{"quoted punctuation", `name="file"; filename="*;"`, 200},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls atomic.Int32
			p, _, _ := filesFixture(t, func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				io.WriteString(w, strings.Replace(filesMetadata("file-A", 86400), "audio.wav", "*;", 1))
			})
			r := filesUpload(t, "file=audio.wav", "purpose=user_data")
			b, err := io.ReadAll(r.Body)
			require.NoError(t, err)
			r.Body, r.ContentLength = io.NopCloser(strings.NewReader(strings.Replace(string(b), `name="file"; filename="audio.wav"`, tc.disposition, 1))), -1
			filesStatus(t, p, r, tc.status)
			if tc.status == 400 {
				require.Zero(t, calls.Load())
			} else {
				require.EqualValues(t, 1, calls.Load())
			}
		})
	}
}

func TestFilesMultipartBoundaries(t *testing.T) {
	p, _, _ := filesFixture(t, func(http.ResponseWriter, *http.Request) { t.Error("unexpected upstream call") })
	dir := filesTemp(t)
	for _, parts := range [][]string{
		{"purpose=user_data"}, {"file=audio.wav"}, {"file=../bad", "purpose=user_data"}, {`file=C:\bad`, "purpose=user_data"},
		{"file=a\nb", "purpose=user_data"}, {"file=", "purpose=user_data"}, {"file=audio.wav", "purpose=assistants"},
		{"file=audio.wav", "purpose=user_data", "model=gpt-4o"}, {"file=audio.wav", "file=b.wav", "purpose=user_data"},
		{"purpose=user_data", "file=audio.wav", "purpose=user_data"}, {"file=audio.wav", "purpose=user_data", "expires_after[seconds]=3600"},
		{"file=audio.wav", "purpose=user_data", "expires_after[anchor]=created_at"},
		{"file=audio.wav", "purpose=user_data", "expires_after[anchor]=created_at", "expires_after[seconds]=3599"},
		{"file=audio.wav", "purpose=user_data", "expires_after[anchor]=created_at", "expires_after[seconds]=86401"},
		{"file=audio.wav", "purpose=user_data", "expires_after[anchor]=updated_at", "expires_after[seconds]=3600"},
	} {
		filesStatus(t, p, filesUpload(t, parts...), 400)
	}
	for _, edit := range []struct{ old, new string }{
		{"WAVE", ""}, {`filename="audio.wav"`, `filename="audio.wav"; filename="audio.wav"`},
		{`name="file"`, `name="file"; name="file"`}, {"Content-Type:", "Content-Transfer-Encoding: quoted-printable\r\nContent-Type:"},
	} {
		r := filesUpload(t, "file=audio.wav", "purpose=user_data")
		b, err := io.ReadAll(r.Body)
		require.NoError(t, err)
		r.Body, r.ContentLength = io.NopCloser(strings.NewReader(strings.Replace(string(b), edit.old, edit.new, 1))), -1
		filesStatus(t, p, r, 400)
	}
	for _, extra := range []bool{true, false} {
		r := filesUpload(t, "file=audio.wav", "purpose=user_data")
		p.cfg.MaxBodySize = r.ContentLength - 1
		if extra {
			p.cfg.MaxBodySize++
			r.Body = io.NopCloser(io.MultiReader(r.Body, strings.NewReader("extra")))
		}
		r.ContentLength, r.TransferEncoding = -1, []string{"chunked"}
		filesStatus(t, p, r, 413)
	}
	entries, err := os.ReadDir(dir)
	require.NoError(t, err)
	require.Empty(t, entries)
}

func TestFilesUploadConcurrencyAndCleanup(t *testing.T) {
	p, _, _ := filesFixture(t, func(http.ResponseWriter, *http.Request) { t.Error("cancelled upload sent") })
	dir := filesTemp(t)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan int, 4)
	for range 4 {
		r := filesUpload(t, "file=audio.wav", "purpose=user_data").WithContext(ctx)
		b, err := io.ReadAll(r.Body)
		require.NoError(t, err)
		reader, writer := io.Pipe()
		t.Cleanup(func() { _ = writer.Close() })
		r.Body, r.ContentLength = reader, -1
		go func() { defer reader.Close(); done <- filesDo(p, r).Code }()
		// A second write waits for the first chunk to be parsed and spooled.
		_, err = writer.Write(b[:bytes.Index(b, []byte("WAVE"))+4])
		require.NoError(t, err)
		_, err = writer.Write([]byte("more"))
		require.NoError(t, err)
	}
	entries, err := os.ReadDir(dir)
	require.NoError(t, err)
	require.Len(t, entries, 4)
	require.Equal(t, 429, filesDo(p, filesUpload(t, "file=audio.wav", "purpose=user_data")).Code)
	cancel()
	for range 4 {
		select {
		case <-done:
		case <-time.After(3 * time.Second):
			t.Fatal("cancelled spool did not close")
		}
	}
	entries, err = os.ReadDir(dir)
	require.NoError(t, err)
	require.Empty(t, entries)
	require.Zero(t, p.Inflight())
}
