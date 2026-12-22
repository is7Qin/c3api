// SPDX-License-Identifier: AGPL-3.0-or-later
package proxy

import (
	"net/http/httptest"
	"strings"
	"testing"
	"testing/synctest"

	"github.com/coder/websocket"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"

	"github.com/is7qin/c3api/internal/credential"
	"github.com/is7qin/c3api/internal/domain"
)

const mediaClientVideo = `{"model":"gpt-4o","tools":[{"type":"video_read","execution":"client"}],"input":[{"role":"user","content":[{"type":"input_video_reference","execution":"client","video_id":"private-video"}]},{"type":"video_read_call","id":"vr_1","call_id":"call_1","video_id":"private-video","execution":"client","status":"completed"},{"type":"video_read_call_output","call_id":"call_1","output":{"frames":[{"timestamp_seconds":1,"image_url":"data:image/png;base64,AA=="}]}}]}`

func TestMediaProviderOnly(t *testing.T) {
	const resp = domain.FormatOpenAIResponses
	for _, tc := range []struct {
		name   string
		status int
	}{
		{"free", 400}, {"held", 400}, {"missing model", 404}, {"disabled sibling", 429},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				f := newAdmissionRoute(t, resp, resp)
				if tc.name != "disabled sibling" {
					f.accounts[1].Template.SupportedFormats = []domain.RequestFormat{domain.FormatOpenAIChat}
				}
				f.replaceWithBPS(t, 1)
				body := mediaUserAudio
				switch tc.name {
				case "held":
					f.hold(t, resp)
				case "missing model":
					f.key("ck-1", 1, domain.ProtocolConvertRespToChat)
					body = strings.Replace(body, "gpt-4o", "unlisted", 1)
				case "disabled sibling":
					f.sched.FailAccount(2)
				}
				before := f.sched.RuleEventsSubmitted()
				w := postMedia(f.Proxy, "/v1/responses", body)
				require.Equal(t, tc.status, w.Code)
				if tc.status == 400 {
					require.Equal(t, "invalid_request_error", gjson.GetBytes(w.Body.Bytes(), "error.type").String())
					require.Empty(t, w.Header().Get("Retry-After"))
				}
				if tc.name != "held" {
					ri, _ := f.sched.Runtime(1)
					require.Nil(t, ri.LastUsedAt)
				}
				require.Empty(t, f.calls)
				require.Empty(t, f.attempts.snapshot())
				require.Zero(t, f.admission.account.Load())
				require.Zero(t, f.rec.Pending())
				require.Equal(t, before, f.sched.RuleEventsSubmitted())
			})
		})
	}
}

func TestMediaPreferredAndWake(t *testing.T) {
	const resp = domain.FormatOpenAIResponses
	for _, parked := range []bool{false, true} {
		synctest.Test(t, func(t *testing.T) {
			f := newAdmissionRoute(t, resp, resp)
			f.replaceWithBPS(t, 1)
			publishAdmissionAffinity(f.Proxy, resp, 1, 2)
			bad, _ := f.hold(t, resp)
			require.EqualValues(t, 1, bad.AccountID)
			r := contResponsesReq(mediaUserAudio)
			r.Header.Set("Session-Id", "sticky")
			w := httptest.NewRecorder()
			if parked {
				good, _ := f.hold(t, resp)
				go f.HandleResponses(w, r)
				f.parked(t)
				bad.Handle.Release()
				f.parked(t)
				require.EqualValues(t, 1, f.admission.account.Load(), "incompatible release must not trigger a second wait")
				good.Handle.Release()
			} else {
				f.HandleResponses(w, r)
				require.Zero(t, f.admission.account.Load(), "no grace for an incompatible preference")
			}
			f.dispatched(t, w, 2)
			require.Zero(t, f.admission.affinitySpill.Load())
		})
	}
}

func TestMediaFailureAndContinuation(t *testing.T) {
	const resp = domain.FormatOpenAIResponses
	for _, pinned := range []bool{false, true} {
		var f *admissionFixture
		body := mediaUserAudio
		want := int64(1)
		if pinned {
			f = newAdmissionRoute(t, resp, resp, resp) // free third account must not receive a retry
			a, _ := f.hold(t, resp)
			b, bound := f.hold(t, resp)
			f.bind(t, bound)
			b.Handle.Release()
			a.Handle.Release()
			body = `{"previous_response_id":"resp_prev",` + body[1:]
			want = 2
		} else {
			f = newAdmissionRoute(t, resp, resp)
			f.replaceWithBPS(t, 2)
		}
		f.status, f.cfg.FailoverAttempts = 500, 2
		w := postMedia(f.Proxy, "/v1/responses", body)
		require.Equal(t, 502, w.Code)
		require.Len(t, f.calls, 1)
		require.Equal(t, want, f.calls[0].AccountID)
		require.EqualValues(t, 1, f.calls[0].Ordinal)
		require.Len(t, f.attempts.snapshot(), 1)
		if !pinned {
			ri, _ := f.sched.Runtime(2)
			require.Nil(t, ri.LastUsedAt, "incompatible retry must not acquire a lease")
		}
	}
}

func TestMediaSDKLoopback(t *testing.T) {
	const audio = `{"type":"input_audio","audio_url":"data:audio/wav;base64,AA=="}`
	const nested = `{"model":"gpt-4o","input":[{"role":"user","content":[` + audio + `]},{"type":"function_call_output","call_id":"a","output":[` + audio + `]},{"type":"custom_tool_call_output","call_id":"b","output":[` + audio + `]}]}`
	for _, tc := range []struct {
		kind credential.Type
		ext  *domain.AccountExt
	}{
		{credential.TypeSIWC, siwcGuardExt(10, "at-demo", "rt-demo")},
		{credential.TypeCodexOAuth, codexOAuthExt(10, "at-demo", "rt-demo")},
		{credential.TypeCodexPAT, codexPATExt(10, "pat-demo")},
	} {
		t.Run(string(tc.kind), func(t *testing.T) {
			up, hooks := newCodexHTTPUpstream(t, codexHTTPStep{status: 200, events: []string{t6RespCreated, t6RespDelta, t6RespDone}})
			testEgressRoundTripper = newFirstFrameGuardTransport(t, up.URL)
			t.Cleanup(func() { testEgressRoundTripper = nil })
			p, _ := newTestCodexRespProxy(t, tc.kind, map[int64]*domain.AccountExt{10: tc.ext}, up.URL, nil, nil, &captureLogStore{})
			for _, body := range []string{
				mediaUserAudio, nested, mediaClientVideo,
				strings.Replace(mediaUserAudio, `"message"`, `"media_user_message"`, 1),
				`{"model":"gpt-4o","input":[` + audio + `]}`,
				`{"model":"gpt-4o","input":[{"type":"other","content":[` + audio + `]}]}`,
			} {
				before, rules := hooks.callsN(), p.sched.RuleEventsSubmitted()
				w := postMedia(p, "/v1/responses", `{"stream":true,`+body[1:])
				if tc.kind == credential.TypeSIWC && body != mediaUserAudio && body != nested {
					require.Equal(t, 400, w.Code)
					require.Equal(t, "invalid_request_error", gjson.GetBytes(w.Body.Bytes(), "error.type").String())
					require.Equal(t, before, hooks.callsN())
					require.Equal(t, rules, p.sched.RuleEventsSubmitted())
					continue
				}
				require.Equal(t, 200, w.Code)
				require.Equal(t, before+1, hooks.callsN())
				got := hooks.body(before)
				for _, key := range []string{"input", "tools"} {
					if want := gjson.Get(body, key); want.Exists() {
						require.JSONEq(t, want.Raw, gjson.GetBytes(got, key).Raw)
					}
				}
			}
		})
	}
}

func TestMediaWSProviderAndFollowup(t *testing.T) {
	up, hooks := newCodexWSUpstream(t, nil, 2)
	testEgressRoundTripper = newFirstFrameGuardTransport(t, up.URL)
	t.Cleanup(func() { testEgressRoundTripper = nil })
	logs := &captureLogStore{}
	p, _ := newTestCodexWSProxy(t, credential.TypeSIWC, map[int64]*domain.AccountExt{10: siwcGuardExt(10, "at-demo", "rt-demo")}, up.URL, nil, logs)
	f := &admissionFixture{Proxy: p}
	video := `{"type":"response.create",` + mediaClientVideo[1:]
	check := func(t *testing.T, c *websocket.Conn) {
		t.Helper()
		b := readResponsesWSFrame(t, c)
		require.Equal(t, "error", gjson.GetBytes(b, "type").String())
		require.EqualValues(t, 400, gjson.GetBytes(b, "status").Int())
		require.Equal(t, "invalid_request_error", gjson.GetBytes(b, "error.type").String())
		require.NotContains(t, string(b), "private-video")
	}
	t.Run("first", func(t *testing.T) {
		c, done := f.openWS(t, video)
		check(t, c)
		readResponsesWSClose(t, c, websocket.StatusNormalClosure)
		waitAdmissionWSDone(t, done)
		require.Zero(t, hooks.upgradesN())
	})
	t.Run("later", func(t *testing.T) {
		c, done := f.openWS(t, admissionWSFirst)
		for _, kind := range []string{"response.created", "response.output_text.delta", "response.completed", "echo"} {
			require.Equal(t, kind, gjson.GetBytes(readResponsesWSFrame(t, c), "type").String())
		}
		before := p.sched.RuleEventsSubmitted()
		for _, frame := range []string{video, `{"model":"gpt-4o","input":[{"type":"video_metadata_call_output","call_id":"private-video"}]}`} {
			require.NoError(t, c.Write(t.Context(), websocket.MessageText, []byte(frame)))
			check(t, c)
		}
		require.EqualValues(t, 1, p.rec.Pending(), "local media rejections must not settle another round")
		got := relayedFrame(t, c, []byte(`{"type":"response.create",`+mediaUserAudio[1:]))
		require.JSONEq(t, gjson.Get(mediaUserAudio, "input").Raw, gjson.GetBytes(got, "input").Raw)
		terminal := readResponsesWSFrame(t, c)
		require.Equal(t, "response.completed", gjson.GetBytes(terminal, "type").Str)
		require.Equal(t, "rsp_ws_2", gjson.GetBytes(terminal, "response.id").Str)
		readResponsesWSClose(t, c, websocket.StatusNormalClosure)
		waitAdmissionWSDone(t, done)
		require.Equal(t, 1, hooks.upgradesN())
		require.Len(t, hooks.framesSnapshot(), 2)
		require.Equal(t, before, p.sched.RuleEventsSubmitted())
		rows := drainRows(t, p, logs)
		require.Len(t, rows, 2, "first create and accepted audio followup")
		for i := 1; i <= 2; i++ {
			row := roundRowOf(t, rows, i)
			require.Equal(t, domain.ErrNone, row.ErrorType)
			require.Equal(t, 200, row.StatusCode)
			require.EqualValues(t, 11, row.TotalTokens)
		}
	})
}

func TestMediaWSFollowupNoNewAllocs(t *testing.T) {
	frame := []byte(admissionWSFirst)
	for _, cfg := range []Config{{}, {FilesTemplateID: 1, FilesModel: "gpt-4o"}} {
		p := &Proxy{cfg: cfg}
		ctx := t.Context()
		require.Zero(t, testing.AllocsPerRun(500, func() {
			if err := p.checkWSFollowup(ctx, frame, credential.TypeSIWC, nil); err != nil {
				panic(err)
			}
		}))
	}
}

func TestMediaWSPendingAndControls(t *testing.T) {
	f, hooks := newAdmissionWS(t, 1)
	holder, _ := f.hold(t, domain.FormatOpenAIResponsesWS)
	c, _ := f.openWS(t, admissionWSFirst)
	f.parkedWS(t, hooks)
	ambiguous := `{"type":"response.create","input":[],"input":[{"type":"input_audio"}]}`
	require.NoError(t, c.Write(t.Context(), websocket.MessageBinary, []byte(ambiguous)))
	holder.Handle.Release()
	// The local error and the first turn's upstream echo have independent writers.
	rejected, echo := readResponsesWSFrame(t, c), readResponsesWSFrame(t, c)
	if gjson.GetBytes(rejected, "type").String() == "echo" {
		rejected, echo = echo, rejected
	}
	require.Equal(t, "echo", gjson.GetBytes(echo, "type").String())
	require.Equal(t, "error", gjson.GetBytes(rejected, "type").String())
	require.EqualValues(t, 400, gjson.GetBytes(rejected, "status").Int())
	for _, control := range []string{`{"type":"response.cancel","response_id":"video"}`, "not-json input_audio"} {
		require.Equal(t, control, string(relayedFrame(t, c, []byte(control))))
	}
	require.Len(t, hooks.snapshotFrames(), 3)
}
