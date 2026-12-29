// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package proxy

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"

	"github.com/is7qin/c3api/internal/credential"
	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/internal/rule"
	"github.com/is7qin/c3api/internal/scheduler"
	"github.com/is7qin/c3api/internal/sdkbridge"
	"github.com/is7qin/c3api/internal/usage"
	"github.com/is7qin/c3api/pkg/aiclient"
	"github.com/is7qin/c3api/pkg/sserelay"
)

// --- 协议转换 → codex 上游（chat/mess → resp）接线测试 ---
// 现象：分组 protocol_convert=[chat_to_resp] + 账号模板 codex（BaseURL==""）时，
// 客户端发 chat → 协议转换路径 convertedCaller 拿空 base 走通用 aiclient →
// Post "/v1/responses": unsupported protocol scheme ""。修复：转换路径命中 codex
// 凭证且目标协议 = resp 时，上游走 codex SDK 适配层，再把 responses 输出反向映射
// 回客户端协议。本文件覆盖 spec §5.1-5.9。

// 转换路径 codex 上游事件 fixture：在既有 t6 事件（created / output_item.done /
// completed）基础上新增 response.output_text.delta——mapRespToChat 仅对 delta /
// created / completed 等事件出帧，纯 output_item.done 会被丢弃（chat_resp.go:
// 704-707），故 delta 是 chat 文本 chunk 的必要面。
const (
	convCodexRespCreated = `{"type":"response.created","response":{"id":"resp_cc","object":"response","status":"in_progress","model":"gpt-5.6"}}`
	convCodexRespDelta   = `{"type":"response.output_text.delta","item_id":"msg_1","output_index":0,"content_index":0,"delta":"Hello"}`
	convCodexRespItem    = `{"id":"msg_1","status":"completed","type":"message","role":"assistant","content":[{"type":"output_text","text":"Hello"}]}`
	convCodexRespItemEv  = `{"type":"response.output_item.done","item":` + convCodexRespItem + `}`
	convCodexRespUsage   = `{"input_tokens":10,"output_tokens":20,"total_tokens":30,"input_tokens_details":{"cached_tokens":2,"cache_write_tokens":4}}`
	convCodexRespDone    = `{"type":"response.completed","response":{"id":"resp_cc","object":"response","status":"completed","usage":` + convCodexRespUsage + `}}`
)

// newConvertedCodexTestProxy 构造「协议转换 → codex 上游」测试代理：模板为
// credType 类型 + openai-responses 格式 + BaseURL=""（codex 端点归 SDK 官方默认）
// + 携带 Ext 的账号（同组 10）；KeyMeta 携带组级 protocol_convert 方向集合 pcs。
// 装配 codex 适配层（official-rewrite transport 重写到 mock 上游）——与
// newTestCodexRespProxy 同款骨架，差异在 pcs 与 SupportedFormats；opts 为模板
// 微调（如出站传输开关）。
func newConvertedCodexTestProxy(t *testing.T, credType credential.Type, accounts map[int64]*domain.AccountExt, upstream string, mapping map[string]domain.ModelMappingEntry, pcs []domain.ProtocolConvert, logs *captureLogStore, opts ...codexRespProxyOption) (*Proxy, *fakeFailureStore) {
	t.Helper()
	tpl := &domain.Template{
		ID: 1, Name: "t", BaseURL: "",
		CredentialType:   credType,
		SupportedFormats: []domain.RequestFormat{domain.FormatOpenAIResponses},
		Models:           []string{"gpt-4o"},
		ModelMapping:     mapping,
	}
	accs := make(map[int64][]*domain.Account, 1)
	schedCfg := scheduler.Config{SyncInterval: time.Hour}
	for id, ext := range accounts {
		acc := &domain.Account{
			ID: id, TemplateID: tpl.ID, Template: tpl, UpstreamKey: "",
			Enabled: true, LifecycleRevision: 1, IdentityRevision: 1, FailureEpoch: 1, MaxConcurrency: 4, Ext: ext,
		}
		for _, opt := range opts {
			opt(tpl, acc, &schedCfg)
		}
		accs[10] = append(accs[10], acc)
	}
	rec := usage.New(usage.UsageConfig{
		BatchSize: 100, FlushInterval: time.Hour,
		QuotaFlushInterval: time.Hour,
	}, logs, nil)
	cfg := Config{
		MaxBodySize: 1 << 20, FailoverAttempts: 2,
		UpstreamTimeout:       5 * time.Second,
		UpstreamStreamTimeout: 30 * time.Second,
		UsageCapture:          true,
	}
	re := rule.New(rule.Config{}, &fakeRuleStore{rules: map[int64]domain.Rule{}, next: 1}, nil, testHealthSink, nil)
	require.NoError(t, re.Reload(context.Background()))
	// 出口池：调度器快照与 codex 适配层用**同一个**（M3 起 codex 客户端的
	// transport 取自 sel.Egress.HTTP().Transport，两者不同源就等于没接线——
	// 请求会绕过测试替身直接打真实 codex 端点）。
	rt := newProxyOfficialRewriteTransportWithAssert(t, upstream)
	if credType == credential.TypeSIWC {
		rt = newFirstFrameGuardTransport(t, upstream)
	}
	egPool := testEgressPool(rt)
	// 线程退役与配置批次（活跃集 + 账号删除）出口与生产同形：先构造共享表，再交给调度器与适配层。
	codexClients := sdkbridge.NewClientTable()
	schedCfg.Egress = egPool
	schedCfg.RetireThread = codexClients.RetireThread
	schedCfg.ClientResources = codexClients
	sched := scheduler.New(schedCfg, noopLoader{accs: accs}, re, nil, nil, nil, nil)
	require.NoError(t, sched.InvalidateAllSync())
	publishTestRoutes(t, sched)

	key := activeKey(1, 1, 10)
	key.ProtocolConverts = pcs
	auth := NewAuth(noopKeyLoader{keys: map[string]domain.KeyMeta{
		"ck-1": key,
	}}, noopUserLoader{}, nil, nil, true)
	require.NoError(t, auth.Reload(context.Background()))
	hc := &http.Client{Transport: http.DefaultTransport}
	clients := aiclient.NewFactory(hc, aiclient.Config{
		UpstreamTimeout:       5 * time.Second,
		UpstreamStreamTimeout: 30 * time.Second,
	})
	store := &fakeFailureStore{}
	failure := sdkbridge.NewFailureHandler(sdkbridge.FailureDeps{Store: store, Failer: sched, Log: nil})
	errlogW := usage.NewErrLogWorker(usage.ErrLogConfig{
		QueueSize: 4096, BatchSize: 100,
		FlushInterval: 20 * time.Millisecond,
	}, logs, nil)
	wctx, wcancel := context.WithCancel(context.Background())
	require.NoError(t, errlogW.Start(wctx))
	t.Cleanup(func() { wcancel(); _ = errlogW.Close(context.Background()) })
	codex := sdkbridge.NewCodex(failure, egPool, codexClients, sdkbridge.RotationDeps{}, sdkbridge.Options{WSFallbackObserver: CaptureCodexWSFallback})
	p := New(cfg, sched, rec, clients, auth, nil, nil, errlogW, Deps{Codex: codex})
	return p, store
}

// postChatConv 经 AIRouter 发 chat 请求（Bearer ck-1），返回 recorder。
func postChatConv(t *testing.T, p *Proxy, body string, hdr map[string]string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer ck-1")
	req.Header.Set("Content-Type", "application/json")
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	AIRouter(p).ServeHTTP(rec, req)
	return rec
}

// doAnthropic 向网关发 anthropic messages 请求（Bearer ck-1），返回 recorder。
func postAnthropicConv(t *testing.T, p *Proxy, body string, hdr map[string]string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer ck-1")
	req.Header.Set("Content-Type", "application/json")
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	p.HandleAnthropic(rec, req)
	return rec
}

// codexOfficialRespPath SDK 官方 codex responses 端点路径（official-rewrite
// transport 断言目标——上游 mock 收到的 r.URL.Path）。
const codexOfficialRespPath = "/backend-api/codex/responses"

// 不假设 relay 的分批边界：只拒绝最末的 ] 或它的 wire flush，业务帧都已交付。
type geminiCloseFailWriter struct {
	*httptest.ResponseRecorder
	failFlush bool
	failures  int
}

func (w *geminiCloseFailWriter) Write(b []byte) (int, error) {
	if !w.failFlush && len(b) > 0 && b[len(b)-1] == ']' {
		w.failures++
		n, _ := w.ResponseRecorder.Write(b[:len(b)-1])
		return n, io.ErrClosedPipe
	}
	return w.ResponseRecorder.Write(b)
}

func (w *geminiCloseFailWriter) FlushError() error {
	if w.failFlush && strings.HasSuffix(w.Body.String(), "]") {
		w.failures++
		return io.ErrClosedPipe
	}
	w.Flush()
	return nil
}

// 1 字节阈值强制 ] 在 WriteFrame 内写错；默认阈值下则由 DrainFlush 触发。
func TestGeminiArrayCloseWriteFrameFailure(t *testing.T) {
	w := &geminiCloseFailWriter{ResponseRecorder: httptest.NewRecorder()}
	out := sserelay.NewOutput(w, 0, sserelay.OutputOptions{FlushBytes: 1})
	defer out.Release()
	gw := geminiFrameWriter{array: true}
	_, err := out.WriteFrame(gw.frame([]byte(`{}`)))
	require.NoError(t, err)
	require.ErrorIs(t, gw.closeArrayIfNeeded(out), io.ErrClosedPipe)
	require.Equal(t, "[{}", w.Body.String())
}

func TestGeminiArrayCloseFailure(t *testing.T) {
	for _, lane := range []string{"codex", "converted", "native"} {
		for _, fail := range []string{"write", "flush"} {
			t.Run(lane+"/"+fail, func(t *testing.T) {
				// 转换两车道发完终态后截断；原生干净 EOF。三者都要在 relay 外补 ]。
				format, total := domain.FormatOpenAIResponses, 30
				frames := []string{convCodexRespCreated, convCodexRespDelta, convCodexRespItemEv, convCodexRespDone}
				if lane == "native" {
					frames = []string{geminiNativeReply}
					format, total = domain.FormatGemini, 16
				}
				mock := &geminiUpstream{frames: frames, noDone: true, abortAfterDone: lane != "native"}
				up := mock.srv(t)
				store := &captureLogStore{}
				pcs := []domain.ProtocolConvert{domain.ProtocolConvertGeminiToResp}
				var p *Proxy
				if lane == "codex" {
					p, _ = newConvertedCodexTestProxy(t, credential.TypeCodexOAuth,
						map[int64]*domain.AccountExt{10: codexOAuthExt(10, "at-10", "rt-10"), 11: codexOAuthExt(11, "at-11", "rt-11")},
						up.URL, nil, pcs, store)
				} else {
					tpl := convTpl(1, up.URL)
					tpl.SupportedFormats = []domain.RequestFormat{format}
					accs := map[int64][]*domain.Account{10: {convAcc(10, tpl), convAcc(11, tpl)}}
					p = newConvertedTestProxyAccsLogs(t, accs, pcs, store, 30*time.Second)
				}
				_, fc := wireObserverHarness(t, p)
				w := &geminiCloseFailWriter{ResponseRecorder: httptest.NewRecorder(), failFlush: fail == "flush"}
				AIRouter(p).ServeHTTP(w, geminiPost("/v1beta/models/gpt-4o:streamGenerateContent", geminiBody))
				require.NoError(t, p.rec.Close(t.Context()))
				rows := storeRows(store)
				require.Equal(t, 1, mock.callCount(), "已交付不得换号")
				require.Equal(t, http.StatusOK, w.Code)
				require.Equal(t, 1, w.failures, "只在收尾失败一次")
				require.Equal(t, 1, strings.Count(w.Body.String(), `"finishReason":"STOP"`))
				require.NotContains(t, w.Body.String(), `"error"`)
				require.Equal(t, w.failFlush, json.Valid(w.Body.Bytes()))
				require.Equal(t, logTracks{usage: 1, errs: 1, abort: 1}, inbandTracks(rows))
				row := failureRow(t, rows)
				requireCommitState(t, row, CommitSentAmbiguous)
				var terminal *bool
				if lane != "native" {
					terminal = new(true)
				}
				requireStreamObservation(t, row, 4, w.Body.Len(), terminal)
				require.EqualValues(t, total, row.TotalTokens)
				require.NotNil(t, row.TTFTMS)
				require.Zero(t, p.observationRejected.Load())
				flow := fc.snapshot()
				if lane == "codex" {
					require.Empty(t, flow, "Codex 0c 只记 abort，不投递成功观测")
				} else {
					require.Len(t, flow, 1)
					require.Equal(t, ResultFailed, flow[0].Result)
					require.Equal(t, CommitSentAmbiguous, flow[0].Commit)
					require.True(t, flow[0].BusinessFrameSent)
				}
				require.Equal(t, domain.FormatGemini, row.Format)
			})
		}
	}
}

// 同一 Responses 上游，直连和转换的 0c 日志均取客户端协议；Gemini 见 TestGeminiArrayCloseFailure。
func TestConvertedCodexAbortLogFormat(t *testing.T) {
	const messages = `{"model":"gpt-4o","messages":[{"role":"user","content":"hi"}],"max_tokens":100,"stream":true}`
	for _, tc := range []struct {
		format             domain.RequestFormat
		path, body, failOn string
	}{
		{domain.FormatOpenAIResponses, "/v1/responses", `{"model":"gpt-4o","input":"hi","stream":true}`, "[DONE]"},
		{domain.FormatOpenAIChat, "/v1/chat/completions", messages, "[DONE]"},
		{domain.FormatAnthropic, "/v1/messages", messages, "event: message_stop"},
	} {
		t.Run(string(tc.format), func(t *testing.T) {
			up, mock := newCodexHTTPUpstream(t, codexHTTPStep{status: 200, events: []string{
				convCodexRespCreated, convCodexRespDelta, convCodexRespItemEv, convCodexRespDone,
			}})
			store := &captureLogStore{}
			p, _ := newConvertedCodexTestProxy(t, credential.TypeCodexOAuth,
				map[int64]*domain.AccountExt{10: codexOAuthExt(10, "at-10", "rt-10")},
				up.URL, nil, []domain.ProtocolConvert{domain.ProtocolConvertChatToResp, domain.ProtocolConvertMessToResp}, store)
			w := &frameFailWriter{header: make(http.Header), failContains: []byte(tc.failOn)}
			req := httptest.NewRequest(http.MethodPost, tc.path, strings.NewReader(tc.body))
			req.Header.Set("Authorization", "Bearer ck-1")
			AIRouter(p).ServeHTTP(w, req)
			require.NoError(t, p.rec.Close(t.Context()))
			require.Equal(t, 1, mock.callsN())
			require.Equal(t, http.StatusOK, w.status)
			require.NotContains(t, w.body.String(), tc.failOn)
			row := failureRow(t, storeRows(store))
			require.Equal(t, domain.ErrAbort, row.ErrorType)
			requireCommitState(t, row, CommitSentAmbiguous)
			require.EqualValues(t, 30, row.TotalTokens)
			require.Equal(t, tc.format, row.Format)
		})
	}
}

func requireConvertedChatUsage(t *testing.T, p *Proxy, logs *captureLogStore, count int, accountID int64) {
	t.Helper()
	require.NoError(t, p.rec.Close(t.Context()))
	rows := storeRows(logs)
	require.Equal(t, count, len(rows))
	for _, row := range rows {
		require.Equal(t, domain.ErrNone, row.ErrorType)
		require.Equal(t, domain.FormatOpenAIChat, row.Format)
		require.Equal(t, accountID, row.AccountID)
		require.EqualValues(t, 30, row.TotalTokens)
	}
}

func TestConvertedCodexTransportFailover(t *testing.T) {
	testHealthSink.reset()
	up, u := newConvUpstream(t, http.StatusServiceUnavailable, http.StatusOK)
	logs := &captureLogStore{}
	p := newConvTestProxy(t, up.URL, convTestOpts{
		accs: []convTestAcc{
			{id: 10, transport: domain.CodexResponsesTransportWS},
			{id: 20, transport: domain.CodexResponsesTransportHTTP},
		},
		order: []int64{10, 20}, pcs: []domain.ProtocolConvert{domain.ProtocolConvertChatToResp}, logs: logs,
	})
	rec := postChatConv(t, p, `{"model":"gpt-4o","messages":[{"role":"user","content":"hi"}]}`, nil)
	require.Equal(t, 2, u.n())
	first, second := u.wire(t, 0), u.wire(t, 1)
	require.True(t, first.ws && first.header.Get("Authorization") == "Bearer "+convPAT(10), "首跳必须尝试 WS 升级")
	require.Zero(t, len(first.frames))
	require.True(t, !second.ws && second.method == http.MethodPost && second.header.Get("Authorization") == "Bearer "+convPAT(20), "换号后须按第二个模板 POST")
	require.True(t, gjson.GetBytes(second.body, `input.#(role=="user").content.0.text`).Str == "hi")
	require.Equal(t, http.StatusOK, rec.Code)
	require.Empty(t, rec.Header().Get(headerUpstreamTransport))
	requireConvertedCodexReply(t, rec, domain.ProtocolConvertChatToResp, "json")
	requireConvertedChatUsage(t, p, logs, 1, 20)
}

func TestConvertedCodexGeminiRetryBeforeDelivery(t *testing.T) {
	for _, q := range []string{"", "?alt=sse"} {
		up, calls := newCodexAbortUpstream(t, convCodexRespCreated)
		p, _ := newConvertedCodexTestProxy(t, credential.TypeCodexOAuth,
			map[int64]*domain.AccountExt{10: codexOAuthExt(10, "at-10", "rt-10"), 11: codexOAuthExt(11, "at-11", "rt-11")},
			up.URL, nil, []domain.ProtocolConvert{domain.ProtocolConvertGeminiToResp}, &captureLogStore{})
		rec := httptest.NewRecorder()
		AIRouter(p).ServeHTTP(rec, geminiPost("/v1beta/models/gpt-4o:streamGenerateContent"+q, geminiBody))
		require.EqualValues(t, 2, atomic.LoadInt32(calls), "仅收到 created，没有交付客户端语义帧，应换号")
		require.Equal(t, http.StatusBadGateway, rec.Code, rec.Body.String())
		require.EqualValues(t, 502, gjson.GetBytes(rec.Body.Bytes(), "error.code").Int())
	}
}

func TestConvertedCodexGeminiStream(t *testing.T) {
	mapping := map[string]domain.ModelMappingEntry{
		"gpt-4o": {MappedModel: "gpt-5.6", Mode: domain.ModelMappingModeImplicit},
	}
	for _, q := range []string{"", "?alt=sse"} {
		for _, tc := range []struct {
			name, terminal, reason string
			interrupt              bool
		}{
			{"completed", convCodexRespDone, "STOP", false},
			{"incomplete", convCodexRespIncomplete, "MAX_TOKENS", false},
			{"eof", "", "OTHER", false},
			{"after_delta", "", "", true},
			{"after_terminal", convCodexRespDone, "STOP", true},
		} {
			t.Run(tc.name+q, func(t *testing.T) {
				events := []string{convCodexRespCreated, convCodexRespDelta}
				if tc.terminal != "" {
					events = append(events, convCodexRespItemEv, tc.terminal)
				}
				var up *httptest.Server
				var calls *int32
				if tc.interrupt {
					up, calls = newCodexAbortUpstream(t, strings.Join(events, "\n\ndata: "))
				} else {
					up, _ = newCodexHTTPUpstream(t, codexHTTPStep{status: 200, events: events})
				}
				store := &captureLogStore{}
				p, _ := newConvertedCodexTestProxy(t, credential.TypeCodexOAuth,
					map[int64]*domain.AccountExt{10: codexOAuthExt(10, "at-10", "rt-10"), 11: codexOAuthExt(11, "at-11", "rt-11")},
					up.URL, mapping, []domain.ProtocolConvert{domain.ProtocolConvertGeminiToResp}, store)
				rec := httptest.NewRecorder()
				AIRouter(p).ServeHTTP(rec, geminiPost("/v1beta/models/gpt-4o:streamGenerateContent"+q, geminiBody))
				require.NoError(t, p.rec.Close(t.Context()))
				require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
				if calls != nil {
					require.EqualValues(t, 1, atomic.LoadInt32(calls), "已交付不得换号")
				}
				var frames []json.RawMessage
				if q == "" {
					require.True(t, json.Valid(rec.Body.Bytes()), rec.Body.String())
					require.Equal(t, "application/json", rec.Header().Get("Content-Type"))
					require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &frames))
				} else {
					require.True(t, strings.HasPrefix(rec.Body.String(), "data:"), rec.Body.String())
					require.Equal(t, "text/event-stream", rec.Header().Get("Content-Type"))
					for _, block := range strings.Split(strings.TrimSuffix(rec.Body.String(), "\n\n"), "\n\n") {
						data, ok := strings.CutPrefix(block, "data: ")
						require.True(t, ok)
						require.True(t, json.Valid([]byte(data)), data)
						frames = append(frames, json.RawMessage(data))
					}
				}
				require.Len(t, frames, 2)
				require.Equal(t, "Hello", gjson.GetBytes(frames[0], "candidates.0.content.parts.0.text").String())
				require.Equal(t, "gpt-4o", gjson.GetBytes(frames[0], "modelVersion").String())
				last := gjson.ParseBytes(frames[1])
				store.mu.Lock()
				defer store.mu.Unlock()
				require.Len(t, store.logs, 1)
				row := store.logs[0]
				require.Equal(t, domain.FormatGemini, row.Format)
				require.NotNil(t, row.TTFTMS)
				if tc.reason == "" {
					require.EqualValues(t, 502, last.Get("error.code").Int())
					require.NotEmpty(t, last.Get("error.message").String())
					require.False(t, last.Get("candidates").Exists())
					require.Equal(t, domain.ErrNetwork, row.ErrorType)
					return
				}
				require.Equal(t, domain.ErrNone, row.ErrorType)
				require.Equal(t, tc.reason, last.Get("candidates.0.finishReason").String())
				require.Equal(t, "gpt-4o", last.Get("modelVersion").String())
				if tc.terminal != "" {
					require.EqualValues(t, 30, last.Get("usageMetadata.totalTokenCount").Int())
					require.EqualValues(t, 30, row.TotalTokens)
				}
			})
		}
	}
}

// TestConvertedCodexChatToRespStreaming spec §5.1/§5.2：分组 chat_to_resp +
// codex 账号，客户端发 chat 流式 → 200 + 客户端收 chat SSE；上游收官方
// /backend-api/codex/responses POST 且带 SDK 伪装（client_metadata）；恰好一个
// data: [DONE]（计数断言）；delta → chat chunk；usage 正确。
func TestConvertedCodexChatToRespStreaming(t *testing.T) {
	up, upc := newCodexHTTPUpstream(t, codexHTTPStep{status: 200, events: []string{
		convCodexRespCreated, convCodexRespDelta, convCodexRespItemEv, convCodexRespDone,
	}})
	defer up.Close()
	store := &captureLogStore{}
	p, _ := newConvertedCodexTestProxy(t, credential.TypeCodexOAuth,
		map[int64]*domain.AccountExt{10: codexOAuthExt(10, "at-10", "rt-10")},
		up.URL, nil, []domain.ProtocolConvert{domain.ProtocolConvertChatToResp}, store)

	rec := postChatConv(t, p, `{"model":"gpt-4o","messages":[{"role":"user","content":"hi"}],"stream":true}`, nil)
	require.Equal(t, http.StatusOK, rec.Code, "body=%s", rec.Body.String())
	require.Equal(t, "text/event-stream", rec.Header().Get("Content-Type"))
	got := rec.Body.String()

	// 客户端收 chat 格式（非 responses）。
	require.Contains(t, got, `"object":"chat.completion.chunk"`, "客户端收 chat chunk 流")
	require.Contains(t, got, `"delta":{"content":"Hello"}`, "response.output_text.delta → chat chunk")
	require.NotContains(t, got, `"type":"response.`, "上游 responses 事件不外泄")

	// 终止帧：映射分支恰产一个 data: [DONE]（不得重复补发）。
	require.Equal(t, 1, strings.Count(got, "data: [DONE]"), "恰好一个 data: [DONE]")

	// usage = codex 直连口径（completed 帧内联 usage）。
	require.Contains(t, got, `"completion_tokens":20`)
	require.Contains(t, got, `"prompt_tokens":10`)
	require.Contains(t, got, `"total_tokens":30`)

	// 上游断言：官方 codex responses 端点 + SDK 伪装。
	require.Equal(t, 1, upc.callsN())
	require.Equal(t, codexOfficialRespPath, upc.path(0), "请求打到 SDK 官方 codex responses 端点")
	require.Equal(t, "Bearer at-10", upc.auth(0), "codex 凭据经适配层传递")
	cm := gjson.GetBytes(upc.body(0), "client_metadata")
	require.True(t, cm.Get("session_id").Exists(), "SDK 伪装：client_metadata 注入")
	require.True(t, isUUIDv7(cm.Get("session_id").String()), "槽身份 UUIDv7")
}

// TestConvertedCodexChatToRespNonStreaming spec §5.3：客户端 chat 非流式 → 上游
// resp 合成体 → 客户端收 chat completion JSON。
func TestConvertedCodexChatToRespNonStreaming(t *testing.T) {
	up, upc := newCodexHTTPUpstream(t, codexHTTPStep{status: 200, events: []string{
		convCodexRespCreated, convCodexRespDelta, convCodexRespItemEv, convCodexRespDone,
	}})
	defer up.Close()
	store := &captureLogStore{}
	p, _ := newConvertedCodexTestProxy(t, credential.TypeCodexOAuth,
		map[int64]*domain.AccountExt{10: codexOAuthExt(10, "at-10", "rt-10")},
		up.URL, nil, []domain.ProtocolConvert{domain.ProtocolConvertChatToResp}, store)

	rec := postChatConv(t, p, `{"model":"gpt-4o","messages":[{"role":"user","content":"hi"}]}`, nil)
	require.Equal(t, http.StatusOK, rec.Code, "body=%s", rec.Body.String())
	require.Equal(t, "application/json", rec.Header().Get("Content-Type"))

	var out map[string]any
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &out))
	require.Equal(t, "chat.completion", out["object"])
	choices := out["choices"].([]any)
	msg := choices[0].(map[string]any)["message"].(map[string]any)
	require.Equal(t, "Hello", msg["content"], "合成体 message 文本 → chat choices.message")
	require.Equal(t, "stop", choices[0].(map[string]any)["finish_reason"])
	usage := out["usage"].(map[string]any)
	require.Equal(t, float64(10), usage["prompt_tokens"])
	require.Equal(t, float64(20), usage["completion_tokens"])
	require.Equal(t, float64(30), usage["total_tokens"])

	require.Equal(t, 1, upc.callsN())
	require.Equal(t, codexOfficialRespPath, upc.path(0))

	// 日志口径（§4.3）：转换路由按客户端格式记录（openai-chat），非 codex 口径。
	require.NoError(t, p.rec.Close(context.Background()))
	store.mu.Lock()
	defer store.mu.Unlock()
	require.Len(t, store.logs, 1)
	require.Equal(t, domain.FormatOpenAIChat, store.logs[0].Format, "转换路由日志 format = 客户端格式")
}

// TestConvertedCodexResponseModelBackfill spec §5.5：客户端模型回填——隐式映射
// 下客户端响应 model = 请求模型（非上游模型名），流式与非流式皆然。
func TestConvertedCodexResponseModelBackfill(t *testing.T) {
	implicit := map[string]domain.ModelMappingEntry{
		"gpt-4o": {MappedModel: "gpt-5.6", Mode: domain.ModelMappingModeImplicit},
	}
	t.Run("streaming", func(t *testing.T) {
		up, upc := newCodexHTTPUpstream(t, codexHTTPStep{status: 200, events: []string{
			convCodexRespCreated, convCodexRespDelta, convCodexRespItemEv, convCodexRespDone,
		}})
		defer up.Close()
		p, _ := newConvertedCodexTestProxy(t, credential.TypeCodexOAuth,
			map[int64]*domain.AccountExt{10: codexOAuthExt(10, "at-10", "rt-10")},
			up.URL, implicit, []domain.ProtocolConvert{domain.ProtocolConvertChatToResp}, &captureLogStore{})

		rec := postChatConv(t, p, `{"model":"gpt-4o","messages":[{"role":"user","content":"hi"}],"stream":true}`, nil)
		require.Equal(t, http.StatusOK, rec.Code, "body=%s", rec.Body.String())
		got := rec.Body.String()
		require.Contains(t, got, `"model":"gpt-4o"`, "客户端模型 = 请求模型（回填）")
		require.NotContains(t, got, `"model":"gpt-5.6"`, "上游映射模型名不外泄")
		require.Equal(t, "gpt-5.6", gjson.GetBytes(upc.body(0), "model").String(), "上游 wire model = 映射目标")
	})
	t.Run("nonstreaming", func(t *testing.T) {
		up, upc := newCodexHTTPUpstream(t, codexHTTPStep{status: 200, events: []string{
			convCodexRespCreated, convCodexRespDelta, convCodexRespItemEv, convCodexRespDone,
		}})
		defer up.Close()
		p, _ := newConvertedCodexTestProxy(t, credential.TypeCodexOAuth,
			map[int64]*domain.AccountExt{10: codexOAuthExt(10, "at-10", "rt-10")},
			up.URL, implicit, []domain.ProtocolConvert{domain.ProtocolConvertChatToResp}, &captureLogStore{})

		rec := postChatConv(t, p, `{"model":"gpt-4o","messages":[{"role":"user","content":"hi"}]}`, nil)
		require.Equal(t, http.StatusOK, rec.Code, "body=%s", rec.Body.String())
		var out map[string]any
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &out))
		require.Equal(t, "gpt-4o", out["model"], "客户端响应 model = 请求模型（回填）")
		require.Equal(t, "gpt-5.6", gjson.GetBytes(upc.body(0), "model").String(), "上游 wire model = 映射目标")
	})
}

// TestConvertedCodexMessToRespStreaming spec §5.4：mess_to_resp + codex → 客户端
// 收 anthropic messages；流式以 message_stop 收尾且流内无 data: [DONE]。
func TestConvertedCodexMessToRespStreaming(t *testing.T) {
	up, upc := newCodexHTTPUpstream(t, codexHTTPStep{status: 200, events: []string{
		convCodexRespCreated, convCodexRespDelta, convCodexRespItemEv, convCodexRespDone,
	}})
	defer up.Close()
	p, _ := newConvertedCodexTestProxy(t, credential.TypeCodexOAuth,
		map[int64]*domain.AccountExt{10: codexOAuthExt(10, "at-10", "rt-10")},
		up.URL, nil, []domain.ProtocolConvert{domain.ProtocolConvertMessToResp}, &captureLogStore{})

	rec := postAnthropicConv(t, p, `{"model":"gpt-4o","messages":[{"role":"user","content":"hi"}],"max_tokens":100,"stream":true}`, nil)
	require.Equal(t, http.StatusOK, rec.Code, "body=%s", rec.Body.String())
	got := rec.Body.String()

	require.Contains(t, got, `event: message_start`, "客户端收 anthropic messages 流")
	require.Contains(t, got, `"delta":{"text":"Hello","type":"text_delta"}`, "resp delta → anthropic content_block_delta")
	require.Contains(t, got, `event: message_delta`)
	require.Contains(t, got, `event: message_stop`, "以 message_stop 收尾")
	require.NotContains(t, got, "[DONE]", "anthropic 流内无 data: [DONE]")

	require.Equal(t, 1, upc.callsN())
	require.Equal(t, codexOfficialRespPath, upc.path(0))
}

// TestConvertedCodexMessToRespNonStreaming spec §5.4：mess_to_resp + codex 非流式
// → 客户端收 anthropic message JSON（content[].text）。
func TestConvertedCodexMessToRespNonStreaming(t *testing.T) {
	up, _ := newCodexHTTPUpstream(t, codexHTTPStep{status: 200, events: []string{
		convCodexRespCreated, convCodexRespDelta, convCodexRespItemEv, convCodexRespDone,
	}})
	defer up.Close()
	p, _ := newConvertedCodexTestProxy(t, credential.TypeCodexOAuth,
		map[int64]*domain.AccountExt{10: codexOAuthExt(10, "at-10", "rt-10")},
		up.URL, nil, []domain.ProtocolConvert{domain.ProtocolConvertMessToResp}, &captureLogStore{})

	rec := postAnthropicConv(t, p, `{"model":"gpt-4o","messages":[{"role":"user","content":"hi"}],"max_tokens":100}`, nil)
	require.Equal(t, http.StatusOK, rec.Code, "body=%s", rec.Body.String())
	var out map[string]any
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &out))
	require.Equal(t, "message", out["type"])
	content := out["content"].([]any)
	require.Equal(t, "Hello", content[0].(map[string]any)["text"])
}

// TestConvertedCodexAdapterMissing501 spec §5.8：适配层未装配 → 501 显式拒绝
// （与直连一致，绝不触达上游 / 不误走凭据缺失 502）。
func TestConvertedCodexAdapterMissing501(t *testing.T) {
	up, upc := newCodexHTTPUpstream(t, codexHTTPStep{status: 200, events: []string{
		convCodexRespCreated, convCodexRespDelta, convCodexRespItemEv, convCodexRespDone,
	}})
	defer up.Close()
	p, _ := newConvertedCodexTestProxy(t, credential.TypeCodexOAuth,
		map[int64]*domain.AccountExt{10: codexOAuthExt(10, "at-10", "rt-10")},
		up.URL, nil, []domain.ProtocolConvert{domain.ProtocolConvertChatToResp}, &captureLogStore{})
	p.codex = nil // 适配层未装配模拟（main 未 SetCodex）

	rec := postChatConv(t, p, `{"model":"gpt-4o","messages":[{"role":"user","content":"hi"}]}`, nil)
	require.Equal(t, http.StatusNotImplemented, rec.Code, "body=%s", rec.Body.String())
	require.Contains(t, rec.Body.String(), "adapter not wired")
	require.Equal(t, 0, upc.callsN(), "未装配不触达上游")
}

// TestConvertedCodexExtMissing spec §5.8：codex 账号缺 ext 快照 → 连接级错误转移
// （耗尽 502 + 不触达上游），与直连 errCodexExtMissing 同语义。
func TestConvertedCodexExtMissing(t *testing.T) {
	up, upc := newCodexHTTPUpstream(t, codexHTTPStep{status: 200, events: []string{
		convCodexRespCreated, convCodexRespDelta, convCodexRespItemEv, convCodexRespDone,
	}})
	defer up.Close()
	p, _ := newConvertedCodexTestProxy(t, credential.TypeCodexOAuth,
		map[int64]*domain.AccountExt{10: nil}, // ext 快照缺失（配置损坏）
		up.URL, nil, []domain.ProtocolConvert{domain.ProtocolConvertChatToResp}, &captureLogStore{})

	rec := postChatConv(t, p, `{"model":"gpt-4o","messages":[{"role":"user","content":"hi"}]}`, nil)
	require.Equal(t, http.StatusBadGateway, rec.Code, "连接级错误耗尽 → 502，body=%s", rec.Body.String())
	require.Equal(t, 0, upc.callsN(), "配置错误不触达上游")
}

// TestConvertedCodexSlotTurnStateNeverSent 转换路径与直连同一条 ts 策略——
// 槽位路径既不发送也不捕获：上游签发、客户端自带的 ts 都不进上游请求。
func TestConvertedCodexSlotTurnStateNeverSent(t *testing.T) {
	up, upc := newCodexHTTPUpstream(t,
		codexHTTPStep{status: 200, events: []string{t6RespCreated, t6RespItemEv, t6RespDone}, turnState: "ts-9"},
		codexHTTPStep{status: 200, events: []string{t6RespCreated, t6RespItemEv, t6RespDone}})
	defer up.Close()
	// 单槽（K=1）：两次请求落同一会话，第二次若重放就会带上 ts-9。
	p, _ := newConvertedCodexTestProxy(t, credential.TypeCodexOAuth,
		map[int64]*domain.AccountExt{10: codexOAuthExt(10, "at-10", "rt-10")},
		up.URL, nil, []domain.ProtocolConvert{domain.ProtocolConvertChatToResp}, &captureLogStore{},
		withCodexIdentitySlots(1))
	for range 2 {
		rec := postChatConv(t, p, `{"model":"gpt-4o","messages":[{"role":"user","content":"hi"}]}`,
			map[string]string{"x-codex-turn-state": "client-ts"})
		require.Equal(t, http.StatusOK, rec.Code, "body=%s", rec.Body.String())
	}
	require.Equal(t, 2, upc.callsN())
	require.Equal(t, "", upc.turnState(0), "客户端自带也不发")
	require.Equal(t, "", upc.turnState(1), "上游签发值不捕获、不重放")
}

// TestConvertedCodexStepIdentityDrivesWindow spec §5.9：转换路径每次成功取到
// usage 都调用 sel.StepIdentity（与直连同一调用点）→ 单槽（MaxConcurrency=1）
// 上连续完成轮数驱动 window_id 递增。断言上游 client_metadata.x-codex-window-id
// 出现 ≥2 个不同值——若未推进身份，window 恒为 ":0"。
func TestConvertedCodexStepIdentityDrivesWindow(t *testing.T) {
	up, upc := newCodexHTTPUpstream(t, codexHTTPStep{status: 200, events: []string{
		convCodexRespCreated, convCodexRespDelta, convCodexRespItemEv, convCodexRespDone,
	}})
	defer up.Close()
	tpl := &domain.Template{
		ID: 1, Name: "t", BaseURL: "",
		CredentialType:   credential.TypeCodexOAuth,
		SupportedFormats: []domain.RequestFormat{domain.FormatOpenAIResponses},
		Models:           []string{"gpt-4o"},
	}
	accs := map[int64][]*domain.Account{10: {{
		ID: 10, TemplateID: tpl.ID, Template: tpl, UpstreamKey: "",
		Enabled: true, LifecycleRevision: 1, IdentityRevision: 1, FailureEpoch: 1, MaxConcurrency: 1, // 单槽
		Ext: codexOAuthExt(10, "at-10", "rt-10"),
	}}}
	key := activeKey(1, 1, 10)
	key.ProtocolConverts = []domain.ProtocolConvert{domain.ProtocolConvertChatToResp}
	p := newConvertedCodexTestProxyAccs(t, accs, key, up.URL)

	// windowSpan ∈ [48,96]（codexsdk/windowSpan），100 次成功推进必跨至少一窗。
	const n = 100
	for i := range n {
		// **非流式**请求（BASE 原形，P7 评审 #1）：本用例钉的是非流式 codex 聚合
		// 路径上的身份/退休推进（codex_responses_http.go 的 StepIdentity 调用点），
		// 而 A9 的流式面另有 `TestConvertedCodexIncompleteStepsIdentity` 覆盖
		// ——改成流式会让这条既有覆盖归零。
		rec := postChatConv(t, p, `{"model":"gpt-4o","messages":[{"role":"user","content":"hi"}]}`, nil)
		require.Equal(t, http.StatusOK, rec.Code, "第 %d 次请求 body=%s", i, rec.Body.String())
	}
	require.Equal(t, n, upc.callsN())
	seen := map[string]struct{}{}
	for i := 0; i < upc.callsN(); i++ {
		seen[gjson.GetBytes(upc.body(i), "client_metadata").Get("x-codex-window-id").String()] = struct{}{}
	}
	require.GreaterOrEqual(t, len(seen), 2, "成功轮推进 → window_id 递增（未推进则恒为同一值）")
}

// TestConvertedCodexIncompleteStepsIdentity spec gemini-to-resp §6.3 的**连带面**
// （P5 B#5，显式裁决 + 钉住）：`StepIdentity` 的门是 `err == nil && usageTaken`，
// 而 `usageTaken` 现在也会被 `response.incomplete` 置位 ⇒ **流式截断轮同样推进
// 身份/轮次**（此前视为"没拿到用量"⇒ 不推进）。
//
// 语义上这是对的：§3.3 的顺序契约要求的是「relay 读到**终态**」，不是「读到成功
// 终态」；incomplete 是上游明确宣告的终态（带这一轮唯一的 usage），与把「上游断流
// 无终态」当失败收口（那条仍不推进，见同文件 `terminalCloseOut` 之前的截断判定）
// 是两件事。若未来把门收回 `Completed` 单条，本用例会红（window 恒为初始值）。
func TestConvertedCodexIncompleteStepsIdentity(t *testing.T) {
	for _, tc := range []struct {
		name, stream, terminal string
		step                   bool
	}{
		{"stream", "true", convCodexRespIncomplete, true},
		{"aggregate", "false", convCodexRespIncomplete, true},
		{"aggregate_no_usage", "false", strings.Replace(convCodexRespIncomplete, convCodexRespUsage, "null", 1), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			up, calls := newCodexHTTPUpstream(t, codexHTTPStep{status: 200, events: []string{
				convCodexRespCreated, convCodexRespDelta, tc.terminal,
			}})
			p, _ := newConvertedCodexTestProxy(t, credential.TypeCodexOAuth,
				map[int64]*domain.AccountExt{10: codexOAuthExt(10, "at-10", "rt-10")},
				up.URL, nil, []domain.ProtocolConvert{domain.ProtocolConvertChatToResp}, &captureLogStore{}, withCodexIdentitySlots(1))
			const n = 100 // windowSpan ∈ [48,96]：单槽 100 轮有 usage 必跨至少一窗
			seen := map[string]struct{}{}
			for i := range n {
				rec := postChatConv(t, p, `{"model":"gpt-4o","messages":[{"role":"user","content":"hi"}],"stream":`+tc.stream+`}`, nil)
				require.Equal(t, http.StatusOK, rec.Code, "第 %d 次请求 body=%s", i, rec.Body.String())
				id := gjson.GetBytes(calls.body(i), "client_metadata.x-codex-window-id").Str
				require.NotEmpty(t, id)
				seen[id] = struct{}{}
			}
			require.Equal(t, n, calls.callsN())
			require.Equal(t, tc.step, len(seen) > 1)
		})
	}
}

// newConvertedCodexTestProxyAccs 单槽/自定义并发变体（成功轮推进用例用）：
// 直接注入账号集 + KeyMeta，其余装配同 newConvertedCodexTestProxy。
func newConvertedCodexTestProxyAccs(t *testing.T, accs map[int64][]*domain.Account, key domain.KeyMeta, upstream string) *Proxy {
	t.Helper()
	rec := usage.New(usage.UsageConfig{BatchSize: 100, FlushInterval: time.Hour, QuotaFlushInterval: time.Hour}, noopLogStore{}, nil)
	cfg := Config{MaxBodySize: 1 << 20, FailoverAttempts: 2, UpstreamTimeout: 5 * time.Second, UpstreamStreamTimeout: 30 * time.Second, UsageCapture: true}
	re := rule.New(rule.Config{}, &fakeRuleStore{rules: map[int64]domain.Rule{}, next: 1}, nil, testHealthSink, nil)
	require.NoError(t, re.Reload(context.Background()))
	// 出口池：调度器快照与 codex 适配层用**同一个**（M3 起 codex 客户端的 transport
	// 取自 sel.Egress.HTTP().Transport，两者不同源就等于没接线）。
	egPool := testEgressPool(newProxyOfficialRewriteTransportWithAssert(t, upstream))
	// 线程退役与配置批次（活跃集 + 账号删除）出口与生产同形：先构造共享表，再交给调度器与适配层。
	codexClients := sdkbridge.NewClientTable()
	schedCfg := scheduler.Config{SyncInterval: time.Hour, Egress: egPool}
	schedCfg.RetireThread = codexClients.RetireThread
	schedCfg.ClientResources = codexClients
	sched := scheduler.New(schedCfg, noopLoader{accs: accs}, re, nil, nil, nil, nil)
	require.NoError(t, sched.InvalidateAllSync())
	publishTestRoutes(t, sched)
	auth := NewAuth(noopKeyLoader{keys: map[string]domain.KeyMeta{"ck-1": key}}, noopUserLoader{}, nil, nil, true)
	require.NoError(t, auth.Reload(context.Background()))
	hc := &http.Client{Transport: http.DefaultTransport}
	clients := aiclient.NewFactory(hc, aiclient.Config{UpstreamTimeout: 5 * time.Second, UpstreamStreamTimeout: 30 * time.Second})
	store := &fakeFailureStore{}
	failure := sdkbridge.NewFailureHandler(sdkbridge.FailureDeps{Store: store, Failer: sched, Log: nil})
	codex := sdkbridge.NewCodex(failure, egPool, codexClients, sdkbridge.RotationDeps{})
	return New(cfg, sched, rec, clients, auth, nil, nil, nil, Deps{Codex: codex})
}

// convCodexRespIncomplete 终态为 response.incomplete 的 codex 事件（流式截断：
// 上游把 usage 挂在这个终态事件上，之后不再有 completed）。
const convCodexRespIncomplete = `{"type":"response.incomplete","response":{"id":"resp_cc","object":"response","status":"incomplete","model":"gpt-5.6","incomplete_details":{"reason":"max_output_tokens"},"usage":` + convCodexRespUsage + `}}`

const siwcPartial = `{"type":"response.incomplete","response":{"id":"resp_t6","status":"incomplete","incomplete_details":{"reason":"max_output_tokens"},"output":[` + t6RespItem + `],"usage":{"input_tokens":29,"output_tokens":16,"total_tokens":45}}}`

func TestSIWCResponsesTerminal(t *testing.T) {
	const completed = `{"type":"response.completed","response":{"id":"resp_t6","status":"completed","usage":{"input_tokens":29,"output_tokens":51,"total_tokens":80}}}`
	const filtered = `{"type":"response.incomplete","response":{"id":"resp_t6","status":"incomplete","incomplete_details":{"reason":"content_filter"},"metadata":{"token":"private-marker"}}}`
	const details = `"input_tokens_details":{"cached_tokens":2,"cache_write_tokens":4}`
	withDetails := func(fields string) string {
		return strings.Replace(siwcPartial, `"total_tokens"`, fields+`,"total_tokens"`, 1)
	}
	for _, tc := range []struct {
		name, limit, terminal, status, reason string
		in, out, total, cost, read, write     int64
	}{
		{"limit", "16", siwcPartial, "incomplete", "max_output_tokens", 29, 16, 45, 610, 0, 0},
		{"escaped_input", "16", strings.Replace(siwcPartial, `"input_tokens"`, `"inpu\u0074_tokens"`, 1), "incomplete", "max_output_tokens", 29, 16, 45, 610, 0, 0},
		{"escaped_output", "16", strings.Replace(siwcPartial, `"output_tokens"`, `"outpu\u0074_tokens"`, 1), "incomplete", "max_output_tokens", 29, 16, 45, 610, 0, 0},
		{"cache", "16", withDetails(details), "incomplete", "max_output_tokens", 23, 16, 45, 568, 2, 4},
		{"escaped_cache", "16", withDetails(strings.ReplaceAll(details, "_tokens", `_\u0074okens`)), "incomplete", "max_output_tokens", 23, 16, 45, 568, 2, 4},
		{"stream", "16", siwcPartial, "incomplete", "max_output_tokens", 29, 16, 45, 610, 0, 0},
		{"control", "512", completed, "completed", "", 29, 51, 80, 1310, 0, 0},
		{"filter_no_usage", "16", filtered, "incomplete", "content_filter", 0, 0, 0, 0, 0, 0},
		{"disconnect", "16", "", "", "", 0, 0, 0, 0, 0, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			frames := []string{t6RespCreated, t6RespDelta, t6RespItemEv}
			if tc.terminal != "" {
				frames = append(frames, tc.terminal)
			}
			up, ws := newCodexWSScriptUpstream(t, frames...)
			f := newReplayFixture(t, newFirstFrameGuardTransport(t, up.URL))
			f.useSIWC(t)
			f.bill = riskHooks(t) // 10 per input token, 20 per output token
			quota := enableKeyQuota(t, f.Proxy, domain.MoneyUnitsPerUSD)
			body := `{"model":"gpt-4o","input":"hi","max_output_tokens":` + tc.limit
			if tc.name == "stream" {
				body += `,"stream":true`
			}
			w := f.serve(contResponsesReq(body + `}`))
			creates := ws.framesSnapshot()
			require.Len(t, creates, 1)
			require.Equal(t, "response.create", gjson.Get(creates[0], "type").Str)
			require.Equal(t, tc.limit, gjson.Get(creates[0], "max_output_tokens").Raw)
			require.NotContains(t, w.Body.String(), "private-marker")
			require.NotContains(t, w.Body.String(), "Bearer ")
			if tc.terminal == "" {
				require.Equal(t, 502, w.Code)
				require.NotContains(t, w.Body.String(), "ws close")
				require.Zero(t, quota.consumed())
				f.replayFailure(t, ws, 0, CommitNotSent)
				return
			}
			require.Equal(t, 200, w.Code, w.Body.String())
			if tc.name == "stream" {
				require.Equal(t, 1, countType(sseTopLevelTypes(w.Body.String()), "response.incomplete"))
				require.Contains(t, w.Body.String(), tc.terminal)
			} else {
				resp := gjson.ParseBytes(w.Body.Bytes())
				require.Equal(t, "resp_t6", resp.Get("id").Str)
				require.Equal(t, "response", resp.Get("object").Str)
				require.Equal(t, tc.status, resp.Get("status").Str)
				require.Equal(t, tc.reason, resp.Get("incomplete_details.reason").Str)
				require.JSONEq(t, `[`+t6RespItem+`]`, resp.Get("output").Raw)
				require.Equal(t, tc.total != 0, resp.Get("usage").Exists())
				require.Equal(t, tc.total, resp.Get("usage.total_tokens").Int())
			}
			row := f.drain(t, 0, 200)
			require.Equal(t, tc.cost, quota.consumed(), "in=%d out=%d total=%d cost=%d", row.InputTokens, row.OutputTokens, row.TotalTokens, row.Cost)
			require.Equal(t, tc.in, row.InputTokens)
			require.Equal(t, tc.out, row.OutputTokens)
			require.Equal(t, tc.read, row.CacheReadTokens)
			require.Equal(t, tc.write, row.CacheCreationTokens)
			require.Equal(t, tc.total, row.TotalTokens)
			require.Equal(t, tc.cost, row.Cost)
			require.False(t, row.Billed)
		})
	}
}

func TestSIWCAggregateToolDelivery(t *testing.T) {
	const search = `{"type":"web_search_call","id":"ws_1","status":"completed"}`
	const output = `[` + t6RespItem + `,` + search + `,` +
		`{"type":"function_call","call_id":"cut","name":"lookup","arguments":"{\"q\":"},` +
		`{"type":"function_call","call_id":"v","name":"valid","arguments":"{\"q\": 1}"},` +
		`{"type":"function_call","call_id":"e","name":"empty","arguments":"{}"}]`
	partial := strings.Replace(siwcPartial, `[`+t6RespItem+`]`, output, 1)
	for _, lane := range rejectionLanes(false) {
		t.Run(strings.TrimPrefix(lane.path, "/"), func(t *testing.T) {
			up, ws := newCodexWSScriptUpstream(t, t6RespCreated, `{"type":"response.output_item.done","item":`+search+`}`, partial)
			f := newReplayFixture(t, newFirstFrameGuardTransport(t, up.URL))
			f.useSIWC(t)
			f.cfg.BillingCapture = true
			f.bill = &BillingHooks{Resolver: &fakePriceLookup{entries: toolBillingPrices(t)}, Balances: reloadBalances(t, map[int64]int64{1: domain.MoneyUnitsPerUSD})}
			w := lane.serve(f)
			require.Equal(t, 200, w.Code, w.Body.String())
			require.Len(t, ws.framesSnapshot(), 1)
			row := f.drain(t, 0, 200)
			require.EqualValues(t, 45, row.TotalTokens)
			require.EqualValues(t, 1, row.CallCount)
			require.Equal(t, domain.DefaultWebSearchToolCallPriceMillis+610, row.Cost)
			resp := gjson.ParseBytes(w.Body.Bytes())
			switch lane.dir {
			case "":
				require.JSONEq(t, output, resp.Get("output").Raw)
			case domain.ProtocolConvertChatToResp:
				require.Equal(t, "length", resp.Get("choices.0.finish_reason").Str)
				require.Equal(t, "Hello", resp.Get("choices.0.message.content").Str)
				require.JSONEq(t, `["{\"q\":","{\"q\": 1}","{}"]`, resp.Get("choices.0.message.tool_calls.#.function.arguments").Raw)
				require.EqualValues(t, 45, resp.Get("usage.total_tokens").Int())
			case domain.ProtocolConvertMessToResp:
				require.Equal(t, "max_tokens", resp.Get("stop_reason").Str)
				require.Equal(t, "Hello", resp.Get("content.0.text").Str)
				require.JSONEq(t, `[{"q":1},{}]`, resp.Get("content.#.input").Raw)
				require.EqualValues(t, 16, resp.Get("usage.output_tokens").Int())
			case domain.ProtocolConvertGeminiToResp:
				require.Equal(t, "MAX_TOKENS", resp.Get("candidates.0.finishReason").Str)
				require.Equal(t, "Hello", resp.Get("candidates.0.content.parts.0.text").Str)
				require.JSONEq(t, `[{"q":1},{}]`, resp.Get("candidates.0.content.parts.#.functionCall.args").Raw)
				require.EqualValues(t, 45, resp.Get("usageMetadata.totalTokenCount").Int())
			}
		})
	}
}

// TestConvertedCodexIncompleteUsageRecorded spec gemini-to-resp §6.3（A9 第二车道）：
// `response.incomplete` 是终态，它的 usage 是这一轮**唯一**的用量——codex HTTP 车道
// 的 it/ot 必须非零（修复前 `info.Completed` 单条判据会把它整条漏掉，等于计 0）。
func TestConvertedCodexIncompleteUsageRecorded(t *testing.T) {
	up, upc := newCodexHTTPUpstream(t, codexHTTPStep{status: 200, events: []string{
		convCodexRespCreated, convCodexRespDelta, convCodexRespIncomplete,
	}})
	defer up.Close()
	store := &captureLogStore{}
	p, _ := newConvertedCodexTestProxy(t, credential.TypeCodexOAuth,
		map[int64]*domain.AccountExt{10: codexOAuthExt(10, "at-10", "rt-10")},
		up.URL, nil, []domain.ProtocolConvert{domain.ProtocolConvertChatToResp}, store)

	rec := postChatConv(t, p, `{"model":"gpt-4o","messages":[{"role":"user","content":"hi"}],"stream":true}`, nil)
	require.Equal(t, http.StatusOK, rec.Code, "body=%s", rec.Body.String())
	require.Equal(t, 1, upc.callsN())

	require.NoError(t, p.rec.Close(context.Background()))
	store.mu.Lock()
	defer store.mu.Unlock()
	require.Len(t, store.logs, 1, "用量必须落账")
	// 记账口径：InputTokens 是**净额**（10 - cached 2 - cache_write 4），输出原样。
	require.EqualValues(t, 4, store.logs[0].InputTokens, "incomplete 的 input 必须落账（净额）")
	require.EqualValues(t, 2, store.logs[0].CacheReadTokens)
	require.EqualValues(t, 4, store.logs[0].CacheCreationTokens)
	require.EqualValues(t, 20, store.logs[0].OutputTokens, "incomplete 的 output 必须落账")
}
