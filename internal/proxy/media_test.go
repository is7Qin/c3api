// SPDX-License-Identifier: AGPL-3.0-or-later
package proxy

import (
	"bytes"
	"context"
	"encoding/base64"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/coder/websocket"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"

	"github.com/is7qin/c3api/internal/credential"
	"github.com/is7qin/c3api/internal/domain"
)

const mediaChat = `{"model":"gpt-4o","messages":[{"role":"user","content":[{"type":"text","text":"listen"},{"type":"input_audio","input_audio":{"format":"wav","data":"AAA="}}]}]}`

const (
	mediaChatReplayEscaped = `{"model":"gpt-4o","\u006dessages":[{"\u0061udio":{"\u0069d":"a"},"content":null,"\u0072ole":"\u0061ssistant"}]}`
	mediaChatReplay        = `{"model":"gpt-4o","messages":[{"role":"assistant","content":"transcript","audio":{"id":"audio-prev"}},{"role":"user","content":"continue"}]}`
	mediaUserAudio         = `{"model":"gpt-4o","input":[{"type":"message","role":"user","content":[{"type":"input_audio","audio_url":"data:audio/wav;base64,AAA="}]}]}`
	mediaQuoted            = `{"input":[{"role":"user","content":[{"type":"input_text","text":"{\"type\":\"input_audio\",\"file_id\":\"file-1\"}"}]},{"type":"function_call","arguments":"{\"type\":\"input_video_reference\"}"}],"metadata":{"type":"media_user_message","file_id":"file-x"},"tools":[{"type":"function","name":"video_read","description":"input_audio","parameters":{"properties":{"file_id":{"type":"input_audio"}}}}]}`
)

func TestMediaClassifier(t *testing.T) {
	const audio, video, envelope = credential.MediaAudio, credential.MediaVideo, credential.MediaEnvelope
	const resp = domain.FormatOpenAIResponses
	for _, tc := range []struct {
		name   string
		format domain.RequestFormat
		body   string
		want   credential.Media
	}{
		{"typed message", resp, mediaUserAudio, audio},
		{"standalone audio", resp, `{"input":[{"type":"input_audio","audio_url":"data:audio/wav;base64,AA=="}]}`, audio | envelope},
		{"non-message audio after ordinary audio", resp, `{"input":[{"role":"user","content":[{"type":"input_audio"}]},{"content":[{"type":"input_audio"}],"type":"other"}]}`, audio | envelope},
		{"ordinary audio after non-message audio", resp, `{"input":[{"content":[{"type":"input_audio"}]},{"role":"user","content":[{"type":"input_audio"}]}]}`, audio | envelope},
		{"role after audio content", resp, `{"input":[{"content":[{"type":"input_audio"}],"role":"user"}]}`, audio},
		{"role only", resp, `{"input":[{"role":"user","content":[{"type":"input_audio","file_id":"file-demo"}]}]}`, audio},
		{"envelope", resp, `{"input":[{"type":"media_user_message","role":"user","content":[{"type":"input_audio","audio_url":"https://example.invalid"}]}]}`, audio | envelope},
		{"client video", resp, `{"input":[{"role":"user","content":[{"type":"input_video_reference","execution":"client","video_id":"v"}]}]}`, video},
		{"server video", domain.FormatOpenAIResponsesWS, `{"type":"response.create","input":[{"type":"media_user_message","content":[{"type":"input_video_reference","execution":"server","file_id":"file-v"}]}]}`, video | envelope},
		{"function result", resp, `{"input":[{"type":"function_call_output","output":[{"type":"input_audio","file_id":"file-a"}]}]}`, audio},
		{"custom result", resp, `{"input":[{"type":"custom_tool_call_output","output":[{"type":"input_audio","audio_url":"data:audio/wav;base64,AAA="}]}]}`, audio},
		{"tools", resp, `{"tools":[{"type":"video_read","execution":"server"}]}`, video},
		{"additional tools", resp, `{"input":[{"type":"additional_tools","tools":[{"type":"video_read"}]}]}`, video},
		{"choice", resp, `{"tool_choice":{"type":"video_read"}}`, video},
		{"escaped keys and type values", resp, `{"\u0069nput":[{"role":"user","\u0063ontent":[{"\u0074ype":"input_\u0061udio"},{"type":"input_\u0076ideo_reference"}]}]}`, audio | video},
		{"quoted and schema", resp, mediaQuoted, 0},
		{"output schema", resp, `{"text":{"format":{"type":"json_schema","schema":{"properties":{"file_id":{"type":"string"}}}}}}`, 0},
		{"chat tool schema", domain.FormatOpenAIChat, `{"tools":[{"type":"function","function":{"name":"f","parameters":{"properties":{"file_id":{"type":"string"}}}}}]}`, 0},
		{"other fields", resp, `{"instructions":"input_audio","audio":{"voice":"audio"},"prompt":{"variables":{"type":"input_video_reference"}},"tool_choice":{"type":"function","name":"video_read"}}`, 0},
		{"chat audio", domain.FormatOpenAIChat, mediaChat, audio},
		{"chat assistant replay", domain.FormatOpenAIChat, mediaChatReplay, audio},
		{"chat escaped replay before role", domain.FormatOpenAIChat, mediaChatReplayEscaped, audio},
		{"chat non-references", domain.FormatOpenAIChat, `{"audio":{"id":"preference"},"metadata":{"audio":{"id":"a"}},"messages":[{"role":"assistant","audio":null},{"role":"assistant","audio":{"id":null}},{"role":"assistant","audio":{"voice":"v"}},{"role":"user","audio":{"id":"a"},"content":"{\"audio\":{\"id\":\"a\"}}"}]}`, 0},
		{"chat opaque payloads", domain.FormatOpenAIChat, `{"messages":[{"role":"assistant","tool_calls":[{"function":{"arguments":{"audio":{"id":"a"}}}}]}],"tools":[{"type":"function","function":{"parameters":{"properties":{"audio":{"id":"a"}}}}}]}`, 0},
		{"video with opaque payloads", resp, `{"input":[{"type":"video_read_call","call_id":"v"},{"type":"function_call","arguments":{"call_id":"a","call_id":"b","audio":{},"audio":{}}}],"metadata":{"frames":[],"frames":[]}}`, video},
		{"video with unrelated output", resp, `{"input":[{"type":"video_read_call","call_id":"v"},{"output":{"frames":[],"frames":[],"audio":{},"audio":{}},"type":"function_call_output"}]}`, video},
		{"chat video", domain.FormatOpenAIChat, `{"messages":[{"role":"user","content":[{"type":"video_url","video_url":{"url":"https://example.invalid"}}]}]}`, video},
		{"gemini inline", domain.FormatGemini, `{"contents":[{"parts":[{"inlineData":{"mimeType":"AuDio\/wav","data":"AAA="}}]}]}`, audio},
		{"gemini file", domain.FormatGemini, `{"contents":[{"parts":[{"fileData":{"mimeType":"video/mp4","fileUri":"gs://example/a"}}]}]}`, video},
		{"gemini image", domain.FormatGemini, `{"contents":[{"parts":[{"fileData":{"mimeType":"image/png","fileUri":"gs://audio/video"}}]}]}`, 0},
		{"anthropic", domain.FormatAnthropic, `{"messages":[{"role":"user","content":[{"type":"audio"},{"type":"video"}]}]}`, audio | video},
		{"images", domain.FormatOpenAIImages, "--multipart\r\ninput_audio\r\nfile_id", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, managed := range []bool{false, true} {
				got, err := inspectMedia([]byte(tc.body), tc.format, managed)
				require.NoError(t, err)
				require.Equal(t, tc.want, got.needs)
				if !managed {
					require.Nil(t, got.files)
				}
			}
		})
	}
	for _, typ := range []string{"video_metadata_call", "video_metadata_call_output", "video_read_call", "video_read_call_output"} {
		got, err := inspectMedia([]byte(`{"input":[{"type":"`+typ+`","call_id":"call_demo","output":{"frames":[{"image_url":"url"}],"audio":{"audio_url":"url"}}}]}`), resp, false)
		require.NoError(t, err)
		require.Equal(t, video, got.needs, typ)
	}
}

func TestMediaAmbiguous(t *testing.T) {
	for _, body := range []string{
		`{"\u0069nput":[],"input":[{"type":"media_user_message"}]}`,
		`{"input":[{"type":"message","content":[{"type":"input_text","type":"input_audio"}]}]}`,
		`{"input":[{"type":"custom_tool_call_output","output":[{"type":"input_audio"}],"output":[]}]}`,
		`{"tools":[{"type":"video_read"}],"tools":[]}`,
		`{"input":[{"role":"user","content":[{"type":"input_video_reference","execution":"server","execution":"client","video_id":"v"}]}]}`,
		`{"input":[{"type":"video_metadata_call","video_id":"one","video_id":"two"}]}`,
	} {
		_, err := inspectMedia([]byte(body), domain.FormatOpenAIResponses, false)
		require.Error(t, err)
	}
}

func TestMediaReplayAmbiguous(t *testing.T) {
	for _, tc := range []struct {
		name   string
		format domain.RequestFormat
		body   string
	}{
		{"call_id", domain.FormatOpenAIResponses, `{"input":[{"call_id":"a","\u0063all_id":"b","type":"video_metadata_call"}]}`},
		{"frames", domain.FormatOpenAIResponsesWS, `{"input":[{"output":{"\u0066rames":[],"frames":[]},"type":"video_read_call_output"}]}`},
		{"audio", domain.FormatOpenAIResponses, `{"input":[{"type":"video_read_call_output","output":{"audio":{},"\u0061udio":null}}]}`},
		{"assistant id", domain.FormatOpenAIChat, `{"messages":[{"role":"assistant","audio":{"id":"a","\u0069d":"b"}}]}`},
	} {
		for _, managed := range []bool{false, true} {
			t.Run(tc.name+"/files="+strconv.FormatBool(managed), func(t *testing.T) {
				_, err := inspectMedia([]byte(tc.body), tc.format, managed)
				require.ErrorIs(t, err, errInvalidMedia)
			})
		}
	}
}

func TestMediaManagedReferences(t *testing.T) {
	const resp = domain.FormatOpenAIResponses
	body := []byte(`{"input":[{"role":"user","content":[{"type":"input_file","\u0066ile_id":"file\u005fa"},{"type":"input_audio","file_id":"file-b"}]},{"type":"video_read_call","file_id":"fileVID"},{"type":"video_read_call_output","output":{"frames":[{"file_id":"file_a"}],"audio":{"file_id":"file-Z"}}},{"type":"function_call_output","output":[{"type":"input_image","file_id":"file4"}]}]}`)
	got, err := inspectMedia(body, resp, true)
	require.NoError(t, err)
	require.Equal(t, []string{"file_a", "file-b", "fileVID", "file-Z", "file4"}, got.files)
	got, err = inspectMedia([]byte(mediaQuoted), resp, true)
	require.NoError(t, err)
	require.Nil(t, got.files)
}

func TestMediaManagedCarriers(t *testing.T) {
	const part = `{"file_id":"file-X","type":"input_audio"}`
	for _, item := range []string{
		`{"content":[` + part + `],"type":"message","role":"user"}`,
		`{"\u0063ontent":[{"\u0066ile_id":"file-X","\u0074ype":"\u0069nput_image"}],"\u0074ype":"\u006dedia_user_message"}`,
		`{"content":[{"type":"input_file","file_id":"file-X"}],"role":"user"}`,
		`{"type":"media_user_message","content":[{"type":"input_video_reference","execution":"server","file_id":"file-X"}]}`,
		`{"output":[{"type":"input_image","file_id":"file-X"}],"type":"function_call_output"}`,
		`{"output":[` + part + `],"type":"custom_tool_call_output"}`,
		`{"file_id":"file-X","type":"video_metadata_call"}`,
		`{"output":{"frames":[{"file_id":"file-X"}],"audio":{"file_id":"file-X"}},"type":"video_read_call_output"}`,
	} {
		body := []byte(`{"input":[` + item + `]}`)
		got, err := inspectMedia(body, domain.FormatOpenAIResponsesWS, true)
		require.NoError(t, err)
		require.Equal(t, []string{"file-X"}, got.files)
	}
	for _, item := range []string{
		`{"junk":{"file_id":"file-X"}}`,
		`{"junk":{"properties":{"file_id":"file-X"}}}`,
		`{"type":"input_file","file_id":"file-X","content":[` + part + `]}`,
		`{"type":"input_text","file_id":"file-X"}`,
		`{"role":"user","file_id":"file-X"}`,
		`{"type":"function_call","content":[` + part + `]}`,
		`{"role":"user","output":[` + part + `]}`,
		`{"role":"user","content":[{"type":"input_audio","extra":{"file_id":"file-X"}}]}`,
		`{"role":"user","content":[` + part + `,{"type":"input_text","file_id":"file-X"}]}`,
		`{"role":"user","content":[[` + part + `]]}`,
		`{"role":"user","content":` + part + `}`,
		`{"type":"video_read_call_output","output":{"junk":[{"file_id":"file-X"}]}}`,
		`{"type":"video_read_call_output","output":{"frames":[{"sub":{"file_id":"file-X"}}]}}`,
		`{"type":"custom_tool_call_output","output":{"audio":{"file_id":"file-X"}}}`,
		`{"type":"function_call_output","output":[{"type":"video_read_call","file_id":"file-X"}]}`,
	} {
		body := []byte(`{"input":[` + item + `]}`)
		_, err := inspectMedia(body, domain.FormatOpenAIResponses, true)
		require.Error(t, err, "unsupported file position: %s", item)
		got, err := inspectMedia(body, domain.FormatOpenAIResponses, false)
		require.NoError(t, err)
		require.Nil(t, got.files)
	}
}

func TestMediaManagedID(t *testing.T) {
	for _, id := range []string{"fileA", "file-aZ_9", "file" + strings.Repeat("a", 60)} {
		require.True(t, domain.ValidManagedFileID(id))
	}
	for _, id := range []string{"file", "file" + strings.Repeat("a", 61), "File-x", "file.x", "file%20", "file/x", "file中", "file x"} {
		require.False(t, domain.ValidManagedFileID(id))
	}
}

func TestMediaManagedLimits(t *testing.T) {
	const resp = domain.FormatOpenAIResponses
	var parts []string
	for i := range 17 {
		parts = append(parts, `{"type":"input_file","file_id":"file-`+strconv.Itoa(i)+`"}`)
	}
	got, err := inspectMedia([]byte(`{"input":[`+strings.Join(parts[:16], ",")+`,`+parts[0]+`]}`), resp, true)
	require.NoError(t, err)
	require.Len(t, got.files, 16)
	for _, bad := range []string{
		`{"input":[` + strings.Join(parts, ",") + `]}`,
		`{"input":[{"type":"input_file","\u0066ile_id":"file-abc","file_id":"file-def"}]}`,
		`{"input":[{"type":"input_file","file_id":null}]}`,
		`{"input":[{"type":"input_file","file_id":["file-a"]}]}`,
		`{"input":[{"type":"input_file","file_id":"file-a/../b"}]}`,
		`{"file_id":"file-1"}`,
		`{"tools":[{"type":"code_interpreter","container":{"file_ids":["file-x"]}}]}`,
		`{"tools":[{"type":"other","resource":{"file_id":"file-a"}}]}`,
		`{"input":[{"type":"additional_tools","tools":[{"file_id":"file-a"}]}]}`,
		`{"input":[{"type":"function_call_output","output":{"container":{"file_ids":["file-a"]}}}]}`,
		`{"prompt":{"variables":{"doc":{"type":"input_file","file_id":"file-x"}}}}`,
		`{"prompt":{"variables":{"metadata":{"type":"input_file","file_id":"file-x"}}}}`,
		`{"input":[{"type":"function_call_output","output":` + strings.Repeat("[", 1000) + `{"file_id":"file-x"}` + strings.Repeat("]", 1000) + `}]}`,
	} {
		_, err = inspectMedia([]byte(bad), resp, true)
		require.Error(t, err)
		got, err = inspectMedia([]byte(bad), resp, false)
		require.NoError(t, err)
		require.Nil(t, got.files)
	}
	chat := []byte(`{"messages":[{"role":"user","content":[{"type":"file","file":{"file_id":"file-x"}}]}]}`)
	_, err = inspectMedia(chat, domain.FormatOpenAIChat, true)
	require.Error(t, err)
	got, err = inspectMedia(chat, domain.FormatOpenAIChat, false)
	require.NoError(t, err)
	require.Zero(t, got.needs)
}

func TestMediaNoNewAllocs(t *testing.T) {
	const resp, chat = domain.FormatOpenAIResponses, domain.FormatOpenAIChat
	for _, tc := range []struct {
		format domain.RequestFormat
		body   string
	}{
		{resp, `{"model":"gpt-4o","input":"hi"}`}, {resp, mediaQuoted}, {resp, mediaUserAudio}, {resp, mediaClientVideo},
		{chat, mediaChatReplay}, {chat, mediaChatReplayEscaped},
	} {
		body := []byte(tc.body)
		for _, managed := range []bool{false, true} {
			require.Zero(t, testing.AllocsPerRun(500, func() {
				if _, err := inspectMedia(body, tc.format, managed); err != nil {
					panic(err)
				}
			}))
		}
	}
}

func BenchmarkMedia(b *testing.B) {
	for name, text := range map[string]string{"text": `{"model":"gpt-4o","input":"hello"}`, "quoted": mediaQuoted, "audio": mediaUserAudio} {
		b.Run(name, func(b *testing.B) {
			body := []byte(text)
			b.ReportAllocs()
			for b.Loop() {
				_, _ = inspectMedia(body, domain.FormatOpenAIResponses, false)
			}
		})
	}
}

func postMedia(p *Proxy, path, body string) *httptest.ResponseRecorder {
	return postViaRouter(p, path, map[string]string{"Authorization": "Bearer ck-1"}, []byte(body))
}

func TestMediaGeminiFunctionResponse(t *testing.T) {
	const path = "/v1beta/models/gpt-4o:generateContent"
	const body = `{"contents":[{"role":"model","parts":[{"functionCall":{"name":"fetch","args":{}}}]},{"role":"user","parts":[{"functionResponse":{"name":"fetch","response":{"ok":true},"parts":[{"inlineData":{"mimeType":"audio/wav","data":"AAA="}},{"fileData":{"mimeType":"video/mp4","fileUri":"gs://example/a"}}]}}]}]}`
	t.Run("converted only", func(t *testing.T) {
		f := newAdmissionRoute(t, domain.FormatOpenAIResponses)
		f.key("ck-1", 1, domain.ProtocolConvertGeminiToResp)
		w := postMedia(f.Proxy, path, body)
		require.Zero(t, len(f.calls))
		require.Equal(t, 400, w.Code)
		require.Equal(t, "INVALID_ARGUMENT", gjson.GetBytes(w.Body.Bytes(), "error.status").String())
	})
	t.Run("native", func(t *testing.T) {
		up, capture := newPatchUpstream(t, 200, `{"candidates":[]}`)
		p := newTestProxyFormat(t, up.URL, domain.FormatGemini)
		require.Equal(t, 200, postMedia(p, path, body).Code)
		require.True(t, bytes.Equal(capture.only(t).Body, []byte(body)))
	})
	got, err := inspectMedia([]byte(body), domain.FormatGemini, false)
	require.NoError(t, err)
	require.Equal(t, credential.MediaAudio|credential.MediaVideo, got.needs)
	_, err = inspectMedia([]byte(strings.Replace(body, `"functionResponse":`, `"functionResponse":{},"functionResponse":`, 1)), domain.FormatGemini, false)
	require.Error(t, err)
	// Provider-defined payloads named like parts are not Gemini protocol parts.
	got, err = inspectMedia([]byte(`{"contents":[{"parts":[{"functionResponse":{"name":"fetch","response":{"parts":[{"inlineData":{"mimeType":"audio/wav"}}]}}}]}]}`), domain.FormatGemini, false)
	require.NoError(t, err)
	require.Zero(t, got.needs)
}

func TestMediaNoLossyConversion(t *testing.T) {
	for _, tc := range []struct {
		conv       domain.ProtocolConvert
		path, body string
	}{
		{domain.ProtocolConvertChatToResp, "/v1/chat/completions", mediaChat},
		{domain.ProtocolConvertRespToChat, "/v1/responses", `{"model":"gpt-4o","input":[{"role":"user","content":[{"type":"input_text","text":"listen"},{"type":"input_audio","audio_url":"https://example.invalid/a"}]}]}`},
		{domain.ProtocolConvertMessToResp, "/v1/messages", `{"model":"gpt-4o","max_tokens":32,"messages":[{"role":"user","content":[{"type":"text","text":"watch"},{"type":"video","source":{"type":"base64","media_type":"video/mp4","data":"AAA="}}]}]}`},
		{domain.ProtocolConvertGeminiToResp, "/v1beta/models/gpt-4o:generateContent", `{"contents":[{"role":"user","parts":[{"text":"watch"},{"fileData":{"mimeType":"video/mp4","fileUri":"gs://example/a"}}]}]}`},
	} {
		t.Run(string(tc.conv), func(t *testing.T) {
			f := newAdmissionRoute(t, tc.conv.Target())
			f.key("ck-1", 1, tc.conv)
			w := postMedia(f.Proxy, tc.path, tc.body)
			require.Zero(t, len(f.calls), "conversion must not contact any provider")
			require.Equal(t, 400, w.Code)
			if tc.conv.Client() == domain.FormatGemini {
				require.Equal(t, "INVALID_ARGUMENT", gjson.GetBytes(w.Body.Bytes(), "error.status").String())
			} else {
				require.Equal(t, "invalid_request_error", gjson.GetBytes(w.Body.Bytes(), "error.type").String())
			}
		})
	}
}

func TestMediaChatReplay(t *testing.T) {
	const path = "/v1/chat/completions"
	for _, managed := range []bool{false, true} {
		t.Run("files="+strconv.FormatBool(managed), func(t *testing.T) {
			up, capture := newPatchUpstream(t, 200, `{"model":"gpt-4o","choices":[]}`)
			p := newTestProxyFormat(t, up.URL, domain.FormatOpenAIChat)
			f := newAdmissionRoute(t, domain.FormatOpenAIResponses)
			f.key("ck-1", 1, domain.ProtocolConvertChatToResp)
			if managed {
				p.cfg.FilesModel, p.cfg.FilesTemplateID = "gpt-4o", 99
				f.cfg.FilesModel, f.cfg.FilesTemplateID = "gpt-4o", 99
			}
			for i, body := range []string{mediaChatReplay, mediaChatReplayEscaped} {
				require.Equal(t, 200, postMedia(p, path, body).Code)
				require.Equal(t, body, string(capture.snapshot()[i].Body))
				w := postMedia(f.Proxy, path, body)
				require.Equal(t, 400, w.Code, w.Body.String())
				require.Contains(t, w.Body.String(), errMediaUnsupported.msg)
			}
			require.Empty(t, f.calls)
			require.Empty(t, f.attempts.snapshot())
			require.Zero(t, f.admission.account.Load())
			ri, _ := f.sched.Runtime(1)
			require.Nil(t, ri.LastUsedAt)
		})
	}
}

func TestMediaDisabledDirectFallback(t *testing.T) {
	const chat, resp = domain.FormatOpenAIChat, domain.FormatOpenAIResponses
	for _, tc := range []struct {
		name    string
		formats []domain.RequestFormat
		status  int
	}{
		{"missing target", []domain.RequestFormat{chat}, 404},
		{"missing target no wait", []domain.RequestFormat{chat}, 404},
		{"present target", []domain.RequestFormat{chat, resp}, 400},
		{"held target", []domain.RequestFormat{chat, resp}, 400},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				f := newAdmissionRoute(t, tc.formats...)
				f.key("ck-1", 1, domain.ProtocolConvertChatToResp)
				f.accounts[0].Enabled = false
				f.reload(t)
				switch tc.name {
				case "missing target no wait":
					f.waiting = nil
				case "held target":
					f.hold(t, resp)
				}
				w := postMedia(f.Proxy, "/v1/chat/completions", mediaChat)
				require.Equal(t, tc.status, w.Code, w.Body.String())
				if tc.status == 400 {
					require.Contains(t, w.Body.String(), errMediaUnsupported.msg)
				}
				require.Empty(t, w.Header().Get("Retry-After"))
				require.Empty(t, f.calls)
				require.Empty(t, f.attempts.snapshot())
				require.Zero(t, f.admission.account.Load())
				if tc.name == "present target" {
					ri, _ := f.sched.Runtime(2)
					require.Nil(t, ri.LastUsedAt)
				}
			})
		})
	}
}

func TestMediaNativeAdmission(t *testing.T) {
	const path = "/v1/chat/completions"
	f := newAdmissionRoute(t, domain.FormatOpenAIResponses)
	require.Equal(t, 404, postMedia(f.Proxy, path, mediaChat).Code)
	f.key("ck-1", 1, domain.ProtocolConvertChatToResp)
	w := postMedia(f.Proxy, path, `{"model":"gpt-4o","messages":[{"role":"user","content":"explain input_audio and video_read"}]}`)
	require.Equal(t, 200, w.Code)
	require.Len(t, f.calls, 1)
	t.Run("direct busy", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			f := newAdmissionRoute(t, domain.FormatOpenAIChat, domain.FormatOpenAIResponses)
			f.key("ck-1", 1, domain.ProtocolConvertChatToResp)
			f.hold(t, domain.FormatOpenAIChat)
			w := postMedia(f.Proxy, path, mediaChat)
			require.Equal(t, 429, w.Code)
			require.Zero(t, len(f.calls))
			require.EqualValues(t, 1, f.admission.timeout.Load())
		})
	})
	t.Run("duplicate content", func(t *testing.T) {
		f := newAdmissionRoute(t, domain.FormatOpenAIChat)
		w := postMedia(f.Proxy, path, strings.Replace(mediaChat, `"content":`, `"content":"text","content":`, 1))
		require.Equal(t, 400, w.Code)
		require.Zero(t, len(f.calls))
	})
}

// 12 MiB, mono 16-bit PCM, 16 kHz. Its base64 alone fills the legacy limit.
func mediaLargeFrame() []byte {
	wav := make([]byte, 12<<20)
	copy(wav, "RIFF\xf8\xff\xbf\x00WAVEfmt \x10\x00\x00\x00\x01\x00\x01\x00\x80\x3e\x00\x00\x00\x7d\x00\x00\x02\x00\x10\x00data\xd4\xff\xbf\x00")
	return []byte(`{"type":"response.create","model":"gpt-4o","input":[{"type":"message","role":"user","content":[{"type":"input_audio","audio_url":"data:audio/wav;base64,` + base64.StdEncoding.EncodeToString(wav) + `"}]}]}`)
}

func TestMediaNativeAccounting(t *testing.T) {
	const video = `{"type":"video_read_call","id":"vr_1","status":"completed"}`
	const response = `{"id":"rsp_1","model":"gpt-4o","status":"completed","output":[` + video + `],"usage":{"input_tokens":10,"input_tokens_details":{"audio_tokens":7,"cached_tokens":2},"output_tokens":2,"total_tokens":12}}`
	const completed = `{"type":"response.completed","response":` + response + `}`
	check := func(t *testing.T, rows []*domain.UsageLog) {
		t.Helper()
		require.Len(t, rows, 1)
		l := rows[0]
		require.Equal(t, 200, l.StatusCode)
		require.EqualValues(t, 8, l.InputTokens)
		require.EqualValues(t, 2, l.CacheReadTokens)
		require.EqualValues(t, 2, l.OutputTokens)
		require.EqualValues(t, 12, l.TotalTokens)
		require.Zero(t, l.ImageCalls)
		require.Zero(t, l.ToolCalls)
		require.Zero(t, l.CallCount)
		require.Nil(t, l.PricePerCallMillis)
		require.EqualValues(t, 120, l.Cost) // proxyPricingEntry: 8×10 + 2×20; no cache or per-call price
	}
	t.Run("HTTP and SSE", func(t *testing.T) {
		up := fakeSSEResponses(t, []string{sseChunk(string(wsItemDone(video))), sseChunk(completed)}, response, false)
		for _, stream := range []string{"false", "true"} {
			logs := &captureLogStore{}
			p := toolLaneProxy(t, up.URL, domain.FormatOpenAIResponses, false, logs, nil)
			postResponsesProxy(t, p, `{"model":"gpt-4o","stream":`+stream+`,"input":"watch","tools":[{"type":"video_read"}]}`)
			check(t, drainRows(t, p, logs))
		}
	})
	t.Run("WS", func(t *testing.T) {
		ft := &fakeTransport{readQueue: []fakeRead{roundText(roundWireCreated("rsp_1")), roundText(wsItemDone(video)), roundText([]byte(completed)), roundCloseNormal()}}
		env, c := newToolRoundServer(t, ft, []byte(admissionWSFirst))
		for range 3 {
			readResponsesWSFrame(t, c)
		}
		readResponsesWSClose(t, c, websocket.StatusNormalClosure)
		require.True(t, (<-env.out).handled)
		check(t, env.drain(t))
	})
}

func TestMediaDirectUnchanged(t *testing.T) {
	up, capture := newPatchUpstream(t, 200, `{"model":"gpt-4o","output":[],"usage":{"input_tokens":1,"output_tokens":1}}`)
	tpl := customPatchTpl(t, 1, up.URL, []domain.RequestFormat{domain.FormatOpenAIResponses, domain.FormatOpenAIChat}, "")
	p := newPatchProxy(t, tpl, nil, []domain.ProtocolConvert{domain.ProtocolConvertRespToChat}, nil, "", nil)
	// One second of mono 16-bit PCM at 16 kHz. Never format the payload on failure.
	wav := make([]byte, 32044)
	copy(wav, "RIFF\x24\x7d\x00\x00WAVEfmt \x10\x00\x00\x00\x01\x00\x01\x00\x80\x3e\x00\x00\x00\x7d\x00\x00\x02\x00\x10\x00data\x00\x7d\x00\x00")
	body := `{"model":"gpt-4o","stream":false,"input":[{"role":"user","content":[{"type":"input_audio","audio_url":"data:audio/wav;base64,` + base64.StdEncoding.EncodeToString(wav) + `"}]}]}`
	require.Equal(t, 200, postMedia(p, "/v1/responses", body).Code)
	requests := capture.snapshot()
	require.Equal(t, 1, len(requests))
	require.Equal(t, "/v1/responses", requests[0].Path)
	require.True(t, bytes.Equal(requests[0].Body, []byte(body)))
}

func TestMediaWSClientReadBoundaries(t *testing.T) {
	for _, tc := range []struct{ configured, want int64 }{
		{-1, 16 << 20}, {0, 16 << 20}, {1, 16 << 20}, {16 << 20, 16 << 20},
		{16<<20 + 1, 16<<20 + 1}, {32 << 20, 32 << 20}, {64 << 20, 64 << 20}, {64<<20 + 1, 64 << 20},
	} {
		require.Equal(t, tc.want, responsesWSClientReadLimit(tc.configured))
	}
}

func TestMediaWSReadLimit(t *testing.T) {
	frame := mediaLargeFrame()
	for _, tc := range []struct {
		name  string
		limit int64
		body  []byte
		want  int
	}{
		{"configured", 64 << 20, frame, 200},
		{"legacy", 0, frame, 1009},
		{"ambiguous", 64 << 20, []byte(`{"type":"response.create","model":"gpt-4o","input":[],"input":[{"type":"media_user_message"}]}`), 400},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
			defer cancel()
			var dials atomic.Int32
			up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				dials.Add(1)
				c, err := websocket.Accept(w, r, nil)
				if err != nil {
					return
				}
				defer c.CloseNow()
				c.SetReadLimit(64 << 20)
				_, got, err := c.Read(ctx)
				if err != nil || !bytes.Equal(frame, got) {
					t.Errorf("upstream frame: bytes=%d err=%v", len(got), err)
					return
				}
				_ = c.Write(ctx, websocket.MessageText, []byte(responsesWSCompletedFrame))
				_ = c.Close(websocket.StatusNormalClosure, "")
			}))
			defer up.Close()
			p := newTestProxyFormat(t, up.URL, domain.FormatOpenAIResponsesWS)
			p.cfg.MaxBodySize = tc.limit
			gw := httptest.NewServer(AIRouter(p))
			defer gw.Close()
			c := dialResponsesWS(t, gw)
			defer c.CloseNow()
			require.NoError(t, c.Write(ctx, websocket.MessageText, tc.body))
			_, reply, err := c.Read(ctx)
			switch tc.want {
			case 200:
				require.NoError(t, err)
				require.True(t, bytes.Equal(reply, []byte(responsesWSCompletedFrame)))
				require.EqualValues(t, 1, dials.Load())
			case 1009:
				require.Equal(t, websocket.StatusMessageTooBig, websocket.CloseStatus(err))
				require.Zero(t, dials.Load())
			case 400:
				require.NoError(t, err)
				require.EqualValues(t, 400, gjson.GetBytes(reply, "status").Int())
				require.Zero(t, dials.Load())
			}
		})
	}
}
