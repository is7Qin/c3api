// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package proxy

// 宿主工具调用按车道接线（spec 2026-11-29 hosted-tool-call-billing §6.1
// #32–#55）：真实 HTTP/WS 车道 → usage_logs 行上的 CallCount/Cost/快照。

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/api"
	"github.com/is7qin/c3api/internal/billing"
	"github.com/is7qin/c3api/internal/credential"
	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/internal/rule"
	"github.com/is7qin/c3api/internal/scheduler"
	"github.com/is7qin/c3api/internal/usage"
	"github.com/is7qin/c3api/pkg/aiclient"
	"github.com/is7qin/c3api/pkg/logx"
)

// --- 假上游 ---

// fakeSSEResponses 假上游 /v1/responses：流式按 chunks **原样**写出（chunk 自带
// framing，可构造截断末帧）；非流式返回 body。blockAfterChunks=true 时写完后挂起
// 直到客户端断开（确定性客户端切断，无需 sleep）。
func fakeSSEResponses(t *testing.T, chunks []string, body string, blockAfterChunks bool) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/responses" {
			w.WriteHeader(404)
			return
		}
		if r.Header.Get("Authorization") != "Bearer sk-upstream" {
			w.WriteHeader(401)
			return
		}
		var req map[string]any
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			w.WriteHeader(400)
			return
		}
		if stream, _ := req["stream"].(bool); stream {
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			fl := w.(http.Flusher)
			for _, c := range chunks {
				if _, err := io.WriteString(w, c); err != nil {
					return
				}
				fl.Flush()
			}
			if blockAfterChunks {
				<-r.Context().Done()
			}
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, body)
	}))
	t.Cleanup(srv.Close)
	return srv
}

// sseChunk 组一个 data-only 完整 SSE 帧（含结尾空行）。缺 event: 行时事件名由
// data 顶层 type 推断（InferEventName）——与真实上游形态等价，让 usage 提取与
// 字节谓词都按真实事件名工作。
func sseChunk(data string) string {
	return "data: " + data + "\n\n"
}

// fakeAnthropicTool 假上游 /v1/messages：流式 message_start（usage + web_search
// 请求数）→ message_delta（output_tokens + web_fetch 请求数）→ message_stop；
// 非流式顶层 usage 同时带两键。
func fakeAnthropicTool(t *testing.T, web, fetch int64) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/messages" {
			w.WriteHeader(404)
			return
		}
		if r.Header.Get("x-api-key") != "sk-upstream" {
			w.WriteHeader(401)
			return
		}
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			w.WriteHeader(400)
			return
		}
		if stream, _ := body["stream"].(bool); stream {
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			fl := w.(http.Flusher)
			start := `{"type":"message_start","message":{"id":"msg_1","type":"message","role":"assistant","model":"gpt-4o","content":[],"usage":{"input_tokens":3,"output_tokens":0,"server_tool_use":{"web_search_requests":` +
				strconv.FormatInt(web, 10) + `}}}}`
			delta := `{"type":"message_delta","delta":{"stop_reason":"end_turn","stop_sequence":null},"usage":{"output_tokens":5,"server_tool_use":{"web_fetch_requests":` +
				strconv.FormatInt(fetch, 10) + `}}}`
			for _, f := range []string{start, `{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"hi"}}`, delta, `{"type":"message_stop"}`} {
				fmt.Fprintf(w, "event: %s\ndata: %s\n\n", gjsonType(f), f)
				fl.Flush()
			}
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id": "msg_1", "type": "message", "role": "assistant", "model": body["model"],
			"content":     []any{map[string]any{"type": "text", "text": "hi"}},
			"stop_reason": "end_turn", "stop_sequence": nil,
			"usage": map[string]any{
				"input_tokens": 3, "output_tokens": 5,
				"server_tool_use": map[string]any{
					"web_search_requests": web, "web_fetch_requests": fetch,
				},
			},
		})
	}))
	t.Cleanup(srv.Close)
	return srv
}

// gjsonType 从帧体取顶层 type（夹具已知形态，仅用于 event: 行）。
func gjsonType(frame string) string {
	const p = `{"type":"`
	i := strings.Index(frame, p)
	if i < 0 {
		return ""
	}
	rest := frame[i+len(p):]
	if j := strings.IndexByte(rest, '"'); j >= 0 {
		return rest[:j]
	}
	return ""
}

// --- 代理构造 ---

// toolLaneProxy 单模板 HTTP 车道代理（计费全开：模型 token 价 + 三个按次价行）。
func toolLaneProxy(t *testing.T, upstream string, format domain.RequestFormat, strip bool, store *captureLogStore, extra map[string]*domain.PriceEntry) *Proxy {
	t.Helper()
	entries := toolBillingPrices(t)
	for k, v := range extra {
		entries[k] = v
	}
	tpl := &domain.Template{
		ID: 1, Name: "t", BaseURL: upstream,
		CredentialType:   credential.TypeAPIKey,
		SupportedFormats: []domain.RequestFormat{format},
		Models:           []string{"gpt-4o"},
		StripImageTools:  strip,
	}
	bal := billing.NewBalances(fakeBalanceLoader{m: map[int64]int64{}}, nil)
	require.NoError(t, bal.Reload(context.Background()))
	return newTestProxyTplTimeoutLogs(t, tpl, 1, true, 30*time.Second, store, &BillingHooks{
		Resolver: &fakePriceLookup{entries: entries},
		Balances: bal,
	})
}

// toolConvertedProxy 转换车道代理（chat/… 客户端 → 模板协议），计费全开。
func toolConvertedProxy(t *testing.T, upstream string, tplFormats []domain.RequestFormat, pcs []domain.ProtocolConvert, store *captureLogStore, extra map[string]*domain.PriceEntry) *Proxy {
	t.Helper()
	entries := toolBillingPrices(t)
	for k, v := range extra {
		entries[k] = v
	}
	tpl := &domain.Template{
		ID: 1, Name: "t", BaseURL: upstream,
		CredentialType:   credential.TypeAPIKey,
		SupportedFormats: tplFormats,
	}
	accs := map[int64][]*domain.Account{10: {{
		ID: 1, TemplateID: 1, Template: tpl, UpstreamKey: "sk-upstream",
		Enabled: true, LifecycleRevision: 1, IdentityRevision: 1, FailureEpoch: 1, MaxConcurrency: 4,
	}}}
	cfg := Config{
		MaxBodySize: 1 << 20, FailoverAttempts: 2,
		UpstreamTimeout:       5 * time.Second,
		UpstreamStreamTimeout: 30 * time.Second,
		UsageCapture:          true,
	}
	re := rule.New(rule.Config{}, &fakeRuleStore{rules: map[int64]domain.Rule{}, next: 1}, nil, testHealthSink, nil)
	require.NoError(t, re.Reload(context.Background()))
	sched := scheduler.New(scheduler.Config{SyncInterval: time.Hour}, noopLoader{accs: accs}, re, nil, nil, nil, nil)
	require.NoError(t, sched.InvalidateAllSync())
	publishTestRoutes(t, sched)
	rec := usage.New(usage.UsageConfig{BatchSize: 100, FlushInterval: time.Hour, QuotaFlushInterval: time.Hour}, store, nil)
	key := activeKey(1, 1, 10)
	key.ProtocolConverts = pcs
	auth := NewAuth(noopKeyLoader{keys: map[string]domain.KeyMeta{"ck-1": key}}, noopUserLoader{}, nil, nil, true)
	require.NoError(t, auth.Reload(context.Background()))
	clients := aiclient.NewFactory(&http.Client{Transport: http.DefaultTransport}, aiclient.Config{
		UpstreamTimeout: 5 * time.Second, UpstreamStreamTimeout: 30 * time.Second,
	})
	bal := billing.NewBalances(fakeBalanceLoader{m: map[int64]int64{}}, nil)
	require.NoError(t, bal.Reload(context.Background()))
	errlogW := usage.NewErrLogWorker(usage.ErrLogConfig{QueueSize: 4096, FlushInterval: time.Hour}, store, nil)
	return New(cfg, sched, rec, clients, auth, nil, &BillingHooks{
		Resolver: &fakePriceLookup{entries: entries},
		Balances: bal,
	}, errlogW, Deps{})
}

// drainRows 排空 capture store 并返回行。
func drainRows(t *testing.T, p *Proxy, store *captureLogStore) []*domain.UsageLog {
	t.Helper()
	require.NoError(t, p.rec.Close(context.Background()))
	store.mu.Lock()
	defer store.mu.Unlock()
	return append([]*domain.UsageLog(nil), store.logs...)
}

// postResponsesProxy 发一次 /v1/responses 请求并断言 200。
func postResponsesProxy(t *testing.T, p *Proxy, body string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer ck-1")
	rec := httptest.NewRecorder()
	p.HandleResponses(rec, req)
	require.Equal(t, http.StatusOK, rec.Code, "body=%s", rec.Body.String())
	return rec
}

// readSSEFrames 从响应体读 n 个完整 SSE 帧（帧 = 到空行为止的行）。
func readSSEFrames(t *testing.T, r io.Reader, n int) []string {
	t.Helper()
	br := bufio.NewReader(r)
	var frames []string
	var cur strings.Builder
	for len(frames) < n {
		line, err := br.ReadString('\n')
		require.NoError(t, err, "读第 %d 帧时 EOF（frames=%v）", len(frames)+1, frames)
		if line == "\n" || line == "\r\n" {
			frames = append(frames, cur.String())
			cur.Reset()
			continue
		}
		cur.WriteString(line)
	}
	return frames
}

// --- #32 流式 done + completed：取代而非相加 ---

// TestProxyResponsesToolCallsCompletedReplacesDone 用例名对齐所测行为（quality
// M-9）：done(1) + completed（同一 item）⇒ 1，测的是 **completed 整体取代 done**；
// 真正的单帧同 id 去重由 TestImageSingleFrameIDDedup 覆盖。
func TestProxyResponsesToolCallsCompletedReplacesDone(t *testing.T) {
	web := `{"type":"web_search_call","id":"ws_1","status":"completed"}`
	completed := `{"type":"response.completed","response":{"id":"rsp_1","status":"completed","output":[` + web + `],` +
		`"usage":{"input_tokens":3,"output_tokens":5,"total_tokens":8}}}`
	up := fakeSSEResponses(t, []string{
		sseChunk(`{"type":"response.created","response":{"id":"rsp_1","model":"gpt-4o"}}`),
		sseChunk(`{"type":"response.output_item.done","output_index":0,"item":` + web + `}`),
		sseChunk(completed),
	}, "", false)
	store := &captureLogStore{}
	p := toolLaneProxy(t, up.URL, domain.FormatOpenAIResponses, false, store, nil)
	rec := postResponsesProxy(t, p, `{"model":"gpt-4o","input":"hi","stream":true}`)
	require.Contains(t, rec.Body.String(), "response.completed")

	rows := drainRows(t, p, store)
	require.Len(t, rows, 1)
	require.Equal(t, int64(1), rows[0].CallCount, "done(1) + completed 同一 item → 1（取代）")
	require.Equal(t, int64(10_000_130), rows[0].Cost, "130 token + 1×1e7（web_search 内置价）")
	require.NotNil(t, rows[0].PricePerCallMillis)
	require.Equal(t, int64(10_000_000), *rows[0].PricePerCallMillis, "纯工具单类 → 该行价格指针")
}

// --- #33 客户端在 completed 之前切断：done 计数保留 ---

func TestProxyResponsesToolCallsStreamCutBeforeCompleted(t *testing.T) {
	web := `{"type":"web_search_call","id":"ws_1","status":"completed"}`
	up := fakeSSEResponses(t, []string{
		sseChunk(`{"type":"response.created","response":{"id":"rsp_1","model":"gpt-4o"}}`),
		sseChunk(`{"type":"response.output_item.done","output_index":0,"item":` + web + `}`),
	}, "", true)
	store := &captureLogStore{}
	p := toolLaneProxy(t, up.URL, domain.FormatOpenAIResponses, false, store, nil)
	done := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer close(done)
		p.HandleResponses(w, r)
	}))
	defer srv.Close()

	req, err := http.NewRequest(http.MethodPost, srv.URL+"/v1/responses",
		strings.NewReader(`{"model":"gpt-4o","input":"hi","stream":true}`))
	require.NoError(t, err)
	req.Header.Set("Authorization", "Bearer ck-1")
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, resp.StatusCode)
	// 读到 created + done 两帧（done 帧写出前已计数——OnEvent 在写出之前）。
	frames := readSSEFrames(t, resp.Body, 2)
	require.Contains(t, frames[1], "output_item.done")
	_ = resp.Body.Close() // 客户端切断
	<-done                // handler 收尾屏障：行写入发生在返回之前

	rows := drainRows(t, p, store)
	require.Len(t, rows, 1, "已交付 attempt 的中止行必须落账")
	require.Equal(t, int64(1), rows[0].CallCount, "断流保留已观测的 done 计数")
	require.Equal(t, int64(10_000_000), rows[0].Cost, "无 completed → 无 token，只有工具分量")
	require.Equal(t, domain.ErrAbort, rows[0].ErrorType)
}

// --- #34 图片断流同样保留计数 ---

func TestProxyResponsesImageStreamCutBeforeCompleted(t *testing.T) {
	img := `{"type":"image_generation_call","id":"igc_1","status":"generating","result":"aGk="}`
	up := fakeSSEResponses(t, []string{
		sseChunk(`{"type":"response.created","response":{"id":"rsp_1","model":"gpt-4o"}}`),
		sseChunk(`{"type":"response.output_item.done","output_index":0,"item":` + img + `}`),
	}, "", true)
	store := &captureLogStore{}
	perImage := int64(5400)
	p := toolLaneProxy(t, up.URL, domain.FormatOpenAIResponses, false, store,
		map[string]*domain.PriceEntry{"gpt-4o": func() *domain.PriceEntry {
			e := proxyPricingEntry()
			e.PricePerImage = &perImage
			return e
		}()})
	done := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer close(done)
		p.HandleResponses(w, r)
	}))
	defer srv.Close()
	req, err := http.NewRequest(http.MethodPost, srv.URL+"/v1/responses",
		strings.NewReader(`{"model":"gpt-4o","input":"hi","stream":true}`))
	require.NoError(t, err)
	req.Header.Set("Authorization", "Bearer ck-1")
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	_ = readSSEFrames(t, resp.Body, 2)
	_ = resp.Body.Close()
	<-done

	rows := drainRows(t, p, store)
	require.Len(t, rows, 1)
	require.Equal(t, int64(1), rows[0].CallCount, "断流保留已观测的图片计数")
	require.Equal(t, int64(5400), rows[0].Cost)
	require.Equal(t, domain.ErrAbort, rows[0].ErrorType)
}

// --- #35 截断的 completed 末帧：token 计 / calls 不计 ---

func TestProxyResponsesTruncatedCompletedFrameTokenOnly(t *testing.T) {
	web := `{"type":"web_search_call","id":"ws_1","status":"completed"}`
	// 末帧**没有**结尾空行（EOF 残帧）：type/usage 已完整，calls 必须不计。
	truncated := `event: response.completed` + "\n" +
		`data: {"type":"response.completed","response":{"id":"rsp_1","status":"completed","output":[` + web + `],` +
		`"usage":{"input_tokens":3,"output_tokens":5,"total_tokens":8}}}`
	// 首个**内容帧**（delta）建立交付面：spec sse-predelivery-failover 之后
	// created 之类的非语义前导帧会被暂存到首个语义帧才释放；本用例要验证的是
	// 「截断的 completed 末帧 token 照计」，必须有已交付内容（零交付流的失败
	// 交回骨架、不计费也不落 usage）。
	up := fakeSSEResponses(t, []string{
		sseChunk(`{"type":"response.created","response":{"id":"rsp_1","model":"gpt-4o"}}`),
		sseChunk(`{"type":"response.output_text.delta","item_id":"msg_1","output_index":0,"content_index":0,"delta":"Hi"}`),
		truncated,
	}, "", false)
	store := &captureLogStore{}
	p := toolLaneProxy(t, up.URL, domain.FormatOpenAIResponses, false, store, nil)
	_ = postResponsesProxy(t, p, `{"model":"gpt-4o","input":"hi","stream":true}`)

	rows := drainRows(t, p, store)
	require.Len(t, rows, 1)
	require.Zero(t, rows[0].CallCount, "截断末帧不计 calls（R7.3）")
	require.Equal(t, int64(130), rows[0].Cost, "token 路径不加空行门 → token 照计")
	require.Nil(t, rows[0].PricePerCallMillis, "无按单元分量 → NULL")
	require.NotNil(t, rows[0].CommitState)
	require.Equal(t, CommitSentAmbiguous.String(), *rows[0].CommitState)
}

// --- #36 file_search_call 按 250 计价 ---

func TestProxyResponsesFileSearchCall(t *testing.T) {
	fs := `{"type":"file_search_call","id":"fs_1","status":"completed","queries":["x"]}`
	body := `{"id":"rsp_1","object":"response","status":"completed","model":"gpt-4o","output":[` + fs + `],` +
		`"usage":{"input_tokens":3,"output_tokens":5,"total_tokens":8}}`
	up := fakeSSEResponses(t, nil, body, false)
	store := &captureLogStore{}
	p := toolLaneProxy(t, up.URL, domain.FormatOpenAIResponses, false, store, nil)
	_ = postResponsesProxy(t, p, `{"model":"gpt-4o","input":"hi"}`)

	rows := drainRows(t, p, store)
	require.Len(t, rows, 1)
	require.Equal(t, int64(1), rows[0].CallCount)
	require.Equal(t, int64(2_500_130), rows[0].Cost, "130 + 2.5e6（file_search 内置价）")
	require.NotNil(t, rows[0].PricePerCallMillis)
	require.Equal(t, int64(2_500_000), *rows[0].PricePerCallMillis)
}

// --- #37 工具计数不受 strip_image_tools 影响（流式 + 非流式） ---

func TestToolCountsNotGatedByStripImageTools(t *testing.T) {
	web := `{"type":"web_search_call","id":"ws_1","status":"completed"}`
	img := `{"type":"image_generation_call","id":"igc_1","status":"generating","result":"aGk="}`
	output := `[` + web + `,` + img + `]`

	t.Run("non-stream", func(t *testing.T) {
		body := `{"id":"rsp_1","object":"response","status":"completed","model":"gpt-4o","output":` + output + `,` +
			`"usage":{"input_tokens":3,"output_tokens":5,"total_tokens":8}}`
		up := fakeSSEResponses(t, nil, body, false)
		store := &captureLogStore{}
		perImage := int64(5400)
		p := toolLaneProxy(t, up.URL, domain.FormatOpenAIResponses, true /* strip 开：图片门关 */, store,
			map[string]*domain.PriceEntry{"gpt-4o": func() *domain.PriceEntry {
				e := proxyPricingEntry()
				e.PricePerImage = &perImage
				return e
			}()})
		_ = postResponsesProxy(t, p, `{"model":"gpt-4o","input":"hi"}`)
		rows := drainRows(t, p, store)
		require.Len(t, rows, 1)
		require.Equal(t, int64(1), rows[0].CallCount, "图片不数，工具照数（R2.6）")
		require.Equal(t, int64(10_000_130), rows[0].Cost, "130 + 1e7（无图分量）")
	})

	t.Run("stream", func(t *testing.T) {
		completed := `{"type":"response.completed","response":{"id":"rsp_1","status":"completed","output":` + output + `,` +
			`"usage":{"input_tokens":3,"output_tokens":5,"total_tokens":8}}}`
		up := fakeSSEResponses(t, []string{
			sseChunk(`{"type":"response.created","response":{"id":"rsp_1","model":"gpt-4o"}}`),
			sseChunk(completed),
		}, "", false)
		store := &captureLogStore{}
		p := toolLaneProxy(t, up.URL, domain.FormatOpenAIResponses, true, store, nil)
		_ = postResponsesProxy(t, p, `{"model":"gpt-4o","input":"hi","stream":true}`)
		rows := drainRows(t, p, store)
		require.Len(t, rows, 1)
		require.Equal(t, int64(1), rows[0].CallCount)
		require.Equal(t, int64(10_000_130), rows[0].Cost)
	})
}

// --- #38/#39 Anthropic server_tool_use（流式 / 非流式） ---

func TestProxyAnthropicServerToolUseStream(t *testing.T) {
	up := fakeAnthropicTool(t, 2, 1)
	store := &captureLogStore{}
	p := toolLaneProxy(t, up.URL, domain.FormatAnthropic, false, store, nil)
	req := httptest.NewRequest(http.MethodPost, "/v1/messages",
		strings.NewReader(`{"model":"gpt-4o","max_tokens":16,"messages":[{"role":"user","content":"hi"}],"stream":true}`))
	req.Header.Set("Authorization", "Bearer ck-1")
	rec := httptest.NewRecorder()
	p.HandleAnthropic(rec, req)
	require.Equal(t, http.StatusOK, rec.Code, "body=%s", rec.Body.String())

	rows := drainRows(t, p, store)
	require.Len(t, rows, 1)
	require.Equal(t, int64(3), rows[0].CallCount, "web 2 + fetch 1")
	require.Equal(t, int64(20_000_130), rows[0].Cost, "130 + 2×1e7 + 1×0")
	require.NotNil(t, rows[0].PricePerCallMillis)
	require.Equal(t, int64(6_666_667), *rows[0].PricePerCallMillis, "多类均价 (2e7 + 3/2) / 3")
}

func TestProxyAnthropicServerToolUseNonStream(t *testing.T) {
	up := fakeAnthropicTool(t, 1, 1)
	store := &captureLogStore{}
	p := toolLaneProxy(t, up.URL, domain.FormatAnthropic, false, store, nil)
	req := httptest.NewRequest(http.MethodPost, "/v1/messages",
		strings.NewReader(`{"model":"gpt-4o","max_tokens":16,"messages":[{"role":"user","content":"hi"}]}`))
	req.Header.Set("Authorization", "Bearer ck-1")
	rec := httptest.NewRecorder()
	p.HandleAnthropic(rec, req)
	require.Equal(t, http.StatusOK, rec.Code, "body=%s", rec.Body.String())

	rows := drainRows(t, p, store)
	require.Len(t, rows, 1)
	require.Equal(t, int64(2), rows[0].CallCount)
	require.Equal(t, int64(10_000_130), rows[0].Cost, "130 + 1e7 + 0")
	require.Equal(t, int64(5_000_000), *rows[0].PricePerCallMillis, "(1e7 + 2/2) / 2")
}

// --- #40 转换车道：上游 Responses 的 item 计数 ---

func TestProxyConvertedCountsUpstreamTools(t *testing.T) {
	web := `{"type":"web_search_call","id":"ws_1","status":"completed"}`
	completed := `{"type":"response.completed","response":{"id":"rsp_1","status":"completed","output":[` + web + `],` +
		`"usage":{"input_tokens":3,"output_tokens":5,"total_tokens":8}}}`
	up := fakeSSEResponses(t, []string{
		sseChunk(`{"type":"response.created","response":{"id":"rsp_1","model":"gpt-4o"}}`),
		sseChunk(`{"type":"response.output_item.done","output_index":0,"item":` + web + `}`),
		sseChunk(completed),
		sseChunk(`[DONE]`),
	}, "", false)
	store := &captureLogStore{}
	p := toolConvertedProxy(t, up.URL, []domain.RequestFormat{domain.FormatOpenAIResponses},
		[]domain.ProtocolConvert{domain.ProtocolConvertChatToResp}, store, nil)

	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions",
		strings.NewReader(`{"model":"gpt-4o","messages":[{"role":"user","content":"hi"}],"stream":true}`))
	req.Header.Set("Authorization", "Bearer ck-1")
	rec := httptest.NewRecorder()
	p.HandleChat(rec, req)
	require.Equal(t, http.StatusOK, rec.Code, "body=%s", rec.Body.String())

	rows := drainRows(t, p, store)
	require.Len(t, rows, 1)
	require.Equal(t, int64(1), rows[0].CallCount, "转换车道同样计上游宿主工具")
	require.Equal(t, int64(10_000_130), rows[0].Cost)
}

// --- #41 转换车道：Anthropic server_tool_use ---

// TestProxyConvertedCountsUpstreamServerToolUse 用例名对齐 spec §6.1 #41
// （quality/spec Minor-1：旧名 TestProxyConvertedServerToolUse 少一个词）。
func TestProxyConvertedCountsUpstreamServerToolUse(t *testing.T) {
	up := fakeAnthropicTool(t, 2, 0)
	store := &captureLogStore{}
	p := toolConvertedProxy(t, up.URL, []domain.RequestFormat{domain.FormatAnthropic},
		[]domain.ProtocolConvert{domain.ProtocolConvertChatToMess}, store, nil)
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions",
		strings.NewReader(`{"model":"gpt-4o","messages":[{"role":"user","content":"hi"}],"stream":true}`))
	req.Header.Set("Authorization", "Bearer ck-1")
	rec := httptest.NewRecorder()
	p.HandleChat(rec, req)
	require.Equal(t, http.StatusOK, rec.Code, "body=%s", rec.Body.String())

	rows := drainRows(t, p, store)
	require.Len(t, rows, 1)
	require.Equal(t, int64(2), rows[0].CallCount, "转换车道同样读 server_tool_use")
	require.Equal(t, int64(20_000_130), rows[0].Cost, "130 + 2×1e7")
}

// --- #42 codex 直连流式计数 ---

func TestCodexDirectToolCallsStream(t *testing.T) {
	web := `{"type":"web_search_call","id":"ws_1","status":"completed"}`
	raw := "event: response.created\ndata: " + t6RespCreated + "\n\n" +
		"event: response.output_item.done\ndata: " + `{"type":"response.output_item.done","output_index":0,"item":` + web + `}` + "\n\n" +
		"event: response.completed\ndata: " + `{"type":"response.completed","response":{"id":"resp_t6","status":"completed","usage":{"input_tokens":10,"output_tokens":20,"total_tokens":30}}}` + "\n\n" +
		"data: [DONE]\n\n"
	up, _ := newCodexRawSSEUpstream(t, raw)
	store := &captureLogStore{}
	bal := billing.NewBalances(fakeBalanceLoader{m: map[int64]int64{}}, nil)
	require.NoError(t, bal.Reload(context.Background()))
	p, _ := newTestCodexRespProxy(t, credential.TypeCodexPAT,
		map[int64]*domain.AccountExt{10: codexPATExt(10, "pat-1")},
		up.URL, nil, &BillingHooks{Resolver: &fakePriceLookup{entries: toolBillingPrices(t)}, Balances: bal}, store)
	srv := httptest.NewServer(AIRouter(p))
	defer srv.Close()

	resp := postResponses(t, srv, `{"model":"gpt-4o","stream":true,"input":"hi"}`)
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	require.Equal(t, http.StatusOK, resp.StatusCode, "body=%s", string(body))

	rows := drainRows(t, p, store)
	require.Len(t, rows, 1)
	require.Equal(t, int64(1), rows[0].CallCount, "codex 直连流式同样计 done 帧")
	require.Equal(t, int64(10_000_500), rows[0].Cost, "500（10/20 token）+ 1e7")
}

// --- #43 codex 转换车道：completed 之前截断只保留 done 计数 ---

func TestCodexConvertedToolCallsStreamCutBeforeCompleted(t *testing.T) {
	web := `{"type":"web_search_call","id":"ws_1","status":"completed"}`
	// 上游在 completed 之前**截断**（末帧无空行）：done 计数保留，completed 不计。
	raw := "event: response.created\ndata: " + t6RespCreated + "\n\n" +
		"event: response.output_item.done\ndata: " + `{"type":"response.output_item.done","output_index":0,"item":` + web + `}` + "\n\n" +
		"event: response.completed\ndata: " + `{"type":"response.completed","response":{"id":"resp_t6","status":"completed","usage":{"input_tokens":10,"output_tokens":20}}}`
	up, _ := newCodexRawSSEUpstream(t, raw)
	store := &captureLogStore{}
	p, _ := newConvertedCodexTestProxy(t, credential.TypeCodexPAT,
		map[int64]*domain.AccountExt{10: codexPATExt(10, "pat-1")},
		up.URL, nil, []domain.ProtocolConvert{domain.ProtocolConvertChatToResp}, store)
	bal := billing.NewBalances(fakeBalanceLoader{m: map[int64]int64{}}, nil)
	require.NoError(t, bal.Reload(context.Background()))
	p.bill = &BillingHooks{Resolver: &fakePriceLookup{entries: toolBillingPrices(t)}, Balances: bal}

	rec := postChatConv(t, p, `{"model":"gpt-4o","messages":[{"role":"user","content":"hi"}],"stream":true}`, nil)
	require.Equal(t, http.StatusOK, rec.Code, "body=%s", rec.Body.String())

	rows := drainRows(t, p, store)
	require.Len(t, rows, 1)
	require.Equal(t, int64(1), rows[0].CallCount, "截断 completed 不计 calls，done 的 1 保留")
	require.Equal(t, int64(10_000_500), rows[0].Cost, "token（残帧照计）+ 工具")
}

// --- WS 轮车道 env（工具价版 roundBillingProxy） ---

type toolWSServer struct {
	p        *Proxy
	usage    *captureLogStore
	sel      *api.Selection
	out      chan roundRelayOutcome
	quotaKey domain.KeyMeta
}

// toolWSDispatch 连接级 outcome 的观测面：dispatch ctx + observer，收尾
// outcome 落 ch（flow tap）——AttemptUsage 的读口不经日志行。
type toolWSDispatch struct {
	ch  chan AttemptOutcome
	ctx context.Context
}

// newToolWSDispatch 造一个带 dispatch observation 的 ctx（planBase 提供合法
// attempt 身份；appendFlow 即 flow tap）。WS 车道自带 format——不复用
// planBase（那只覆盖 chat 格式）。
func newToolWSDispatch(t *testing.T, p *Proxy) *toolWSDispatch {
	t.Helper()
	_, _, attempt, err := p.selectWithPlan(10, domain.FormatOpenAIResponsesWS, "gpt-4o",
		scheduler.AttemptPlanIdentity{RequestID: "req-tool-ws", UserID: 1}, scheduler.Execution{})
	require.NoError(t, err)
	ch := make(chan AttemptOutcome, 8)
	obs := NewAttemptObserver(nil, nil, func(o AttemptOutcome) { ch <- o }, nil)
	d := &dispatchObservation{observer: obs, base: pipelineBase(attempt)}
	return &toolWSDispatch{ch: ch, ctx: context.WithValue(context.Background(), ctxKeyDispatch{}, d)}
}

// last 读最近一次 outcome（无则失败）。
func (d *toolWSDispatch) last(t *testing.T) AttemptOutcome {
	t.Helper()
	var got AttemptOutcome
	ok := false
	for {
		select {
		case got = <-d.ch:
			ok = true
			continue
		default:
		}
		break
	}
	require.True(t, ok, "flow tap 必须收到连接收尾唯一 outcome")
	return got
}

// newToolWSProxy 造一条 WS 轮车道的代理与观测面（真实 Select + 计费全开 +
// 工具价表 + 图片按张价）。拨号在 dialToolWS（dispatch tap 需要先有 p）。
func newToolWSProxy(t *testing.T) *toolWSServer {
	t.Helper()
	usageRows := &captureLogStore{}
	qw := &captureQuotaWriter{}
	tpl := &domain.Template{
		ID: 1, Name: "t", BaseURL: "http://127.0.0.1:1",
		CredentialType:   credential.TypeAPIKey,
		SupportedFormats: []domain.RequestFormat{domain.FormatOpenAIResponsesWS},
		Models:           []string{"gpt-4o"},
	}
	accs := map[int64][]*domain.Account{10: {{
		ID: 1, TemplateID: 1, Template: tpl, UpstreamKey: "sk-upstream",
		Enabled: true, LifecycleRevision: 1, IdentityRevision: 1, FailureEpoch: 1, MaxConcurrency: 4,
	}}}
	cfg := Config{
		MaxBodySize: 1 << 20, FailoverAttempts: 2,
		UpstreamTimeout:       5 * time.Second,
		UpstreamStreamTimeout: 30 * time.Second,
		UsageCapture:          true, BillingCapture: true,
	}
	re := rule.New(rule.Config{}, &fakeRuleStore{rules: map[int64]domain.Rule{}, next: 1}, nil, testHealthSink, nil)
	require.NoError(t, re.Reload(context.Background()))
	sched := scheduler.New(scheduler.Config{SyncInterval: time.Hour}, noopLoader{accs: accs}, re, nil, nil, nil, nil)
	require.NoError(t, sched.InvalidateAllSync())
	publishTestRoutes(t, sched)
	rec := usage.New(usage.UsageConfig{
		BatchSize: 100, FlushInterval: time.Hour, QuotaFlushInterval: time.Hour, QuotaWriter: qw,
	}, usageRows, nil)
	quotaKey := activeKey(1, 1, 10)
	quotaKey.HasQuota = true
	quotaKey.Quota = 1 << 40
	auth := NewAuth(noopKeyLoader{keys: map[string]domain.KeyMeta{"ck-1": quotaKey}}, noopUserLoader{}, nil, nil, true)
	require.NoError(t, auth.Reload(context.Background()))
	bal := billing.NewBalances(fakeBalanceLoader{m: map[int64]int64{1: 50000}}, nil)
	require.NoError(t, bal.Reload(context.Background()))
	clients := aiclient.NewFactory(&http.Client{Transport: http.DefaultTransport}, aiclient.Config{
		UpstreamTimeout: 5 * time.Second, UpstreamStreamTimeout: 30 * time.Second,
	})
	var logger *logx.Logger
	wsEntries := toolBillingPrices(t)
	perImage := int64(5400)
	gpt := proxyPricingEntry()
	gpt.PricePerImage = &perImage
	wsEntries["gpt-4o"] = gpt
	p := New(cfg, sched, rec, clients, auth, logger, &BillingHooks{
		Resolver: &fakePriceLookup{entries: wsEntries},
		Balances: bal,
	}, nil, Deps{})

	sel, err := sched.Select(10, domain.FormatOpenAIResponsesWS, "gpt-4o")
	require.NoError(t, err)
	return &toolWSServer{p: p, usage: usageRows, sel: sel, out: make(chan roundRelayOutcome, 1), quotaKey: quotaKey}
}

// dialToolWS 起 relayWS 会话并拨号；tap 非 nil 时把 dispatch ctx（flow tap）
// 绑到请求上下文，连接收尾的 AttemptUsage 由此可观测。
func dialToolWS(t *testing.T, env *toolWSServer, ft wsRelayTransport, first []byte, tap *toolWSDispatch) *websocket.Conn {
	t.Helper()
	reqID := newReqID()
	start := time.Now()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rm := &reqMeta{meta: projectKey(env.quotaKey)}
		ctx := context.WithValue(r.Context(), ctxKeyReqMeta{}, rm)
		if tap != nil {
			ctx = context.WithValue(ctx, ctxKeyDispatch{}, dispatchFromContext(tap.ctx))
		}
		r = r.WithContext(ctx)
		client, aerr := websocket.Accept(w, r, &websocket.AcceptOptions{
			CompressionMode: websocket.CompressionContextTakeover,
		})
		if aerr != nil {
			env.out <- roundRelayOutcome{}
			return
		}
		defer client.CloseNow()
		defer leaseGuard(env.sel)
		handled, fwErr := env.p.relayWS(client, ft, nil, nil, r, reqID, 10, start, env.sel, "gpt-4o", websocket.MessageText, first)
		env.out <- roundRelayOutcome{handled: handled, fwMsg: relayErrText(fwErr)}
	}))
	t.Cleanup(srv.Close)
	c := dialResponsesWS(t, srv)
	t.Cleanup(func() { c.CloseNow() })
	return c
}

// newToolRoundServer 无 tap 的便捷形态（多数用例只需要日志行）。
func newToolRoundServer(t *testing.T, ft wsRelayTransport, first []byte) (*toolWSServer, *websocket.Conn) {
	t.Helper()
	env := newToolWSProxy(t)
	return env, dialToolWS(t, env, ft, first, nil)
}

// drainToolWS 排空 usage 落库面。
func (e *toolWSServer) drain(t *testing.T) []*domain.UsageLog {
	t.Helper()
	require.NoError(t, e.p.rec.Close(context.Background()))
	e.usage.mu.Lock()
	defer e.usage.mu.Unlock()
	return append([]*domain.UsageLog(nil), e.usage.logs...)
}

// wsItemDone 宿主工具 item 的 done 帧。
func wsItemDone(item string) []byte {
	return []byte(`{"type":"response.output_item.done","output_index":0,"item":` + item + `}`)
}

// wsCompletedWithOutput completed 帧（带 output 与给定 usage）。
func wsCompletedWithOutput(id, output string, it, ot int64) []byte {
	return []byte(`{"type":"response.completed","response":{"id":"` + id + `","status":"completed","output":` + output +
		`,"usage":{"input_tokens":` + strconv.FormatInt(it, 10) + `,"output_tokens":` + strconv.FormatInt(ot, 10) +
		`,"total_tokens":` + strconv.FormatInt(it+ot, 10) + `}}}`)
}

// --- #44 只发 completed（含 2 工具）→ 计 2 ---

func TestProxyWSCompletedFrameOnlyCountsTools(t *testing.T) {
	output := `[{"type":"web_search_call","id":"w1","status":"completed"},{"type":"file_search_call","id":"f1","status":"completed"}]`
	ft := &fakeTransport{readQueue: []fakeRead{
		roundText(roundWireCreated("rsp_1")),
		roundText(wsCompletedWithOutput("rsp_1", output, 1, 1)),
		roundCloseNormal(),
	}}
	env, c := newToolRoundServer(t, ft, []byte(`{"type":"response.create","model":"gpt-4o","input":"hi"}`))
	for range 2 {
		_ = readResponsesWSFrame(t, c)
	}
	readResponsesWSClose(t, c, websocket.StatusNormalClosure)
	require.True(t, (<-env.out).handled)

	rows := env.drain(t)
	require.Len(t, rows, 1)
	require.Equal(t, int64(2), rows[0].CallCount, "无 done 帧，completed 的 output 直接计 2（N1）")
	require.Equal(t, int64(12_500_030), rows[0].Cost, "token（1×10 + 1×20 = 30）+ 1e7 + 2.5e6")
}

// --- #45 done 帧后 RoundAborted：2 工具 + 1 图 → 3 ---

func TestProxyWSRoundCountsDoneFrames(t *testing.T) {
	ft := &fakeTransport{readQueue: []fakeRead{
		roundText(roundWireCreated("rsp_1")),
		roundText(wsItemDone(`{"type":"web_search_call","id":"w1","status":"completed"}`)),
		roundText(wsItemDone(`{"type":"web_search_call","id":"w2","status":"completed"}`)),
		roundText(wsItemDone(`{"type":"image_generation_call","id":"i1","status":"generating","result":"aGk="}`)),
		roundCloseNormal(), // 无 completed → RoundAborted
	}}
	env, c := newToolRoundServer(t, ft, []byte(`{"type":"response.create","model":"gpt-4o","input":"hi"}`))
	for range 4 {
		_ = readResponsesWSFrame(t, c)
	}
	readResponsesWSClose(t, c, websocket.StatusNormalClosure)
	require.True(t, (<-env.out).handled)

	rows := env.drain(t)
	require.Len(t, rows, 1)
	require.Equal(t, int64(3), rows[0].CallCount, "2 工具 + 1 图（图片门默认开）")
	require.Equal(t, int64(20_005_400), rows[0].Cost, "2×1e7 + 5400（无 token）")
	// 用例名声称的「done 后 RoundAborted」必须有**直接断言**，不能只靠 Cost 反推
	// （quality M-5）。注意：RoundAborted 是**轮状态机**（rd.state，无终态帧），
	// 不是 error_type——上游以正常关闭码（1000）收尾时 relayClassify 判
	// relayEndUpstreamClosed，落盘行为成功行（error_type=none / 200 /
	// commit_state=response_started）。这里钉的是该归因（若日后误记成 abort/
	// network 会红），而非 reviewer 推测的 ErrAbort（实际不可达，见报告偏差）。
	require.Equal(t, domain.ErrNone, rows[0].ErrorType, "上游正常关闭 → 成功行归因")
	require.Equal(t, 200, rows[0].StatusCode)
	require.NotNil(t, rows[0].CommitState)
	require.Equal(t, CommitResponseStarted.String(), *rows[0].CommitState)
}

// --- #46 completed 无 usage：仍计图片（done 保留） ---

func TestProxyWSRoundCompletedNoUsageCountsTools(t *testing.T) {
	ft := &fakeTransport{readQueue: []fakeRead{
		roundText(roundWireCreated("rsp_1")),
		roundText(wsItemDone(`{"type":"image_generation_call","id":"i1","status":"generating","result":"aGk="}`)),
		roundText(roundWireCompletedNoUsage("rsp_1")),
		roundCloseNormal(),
	}}
	env, c := newToolRoundServer(t, ft, []byte(`{"type":"response.create","model":"gpt-4o","input":"hi"}`))
	for range 3 {
		_ = readResponsesWSFrame(t, c)
	}
	readResponsesWSClose(t, c, websocket.StatusNormalClosure)
	require.True(t, (<-env.out).handled)

	rows := env.drain(t)
	require.Len(t, rows, 1)
	require.Equal(t, int64(1), rows[0].CallCount, "completed 无 output → 保留 done 的 1 张图")
	require.Zero(t, rows[0].InputTokens)
	require.Equal(t, int64(5400), rows[0].Cost)
}

// --- #47 两轮各 1 图：两行各 1 + 连接收尾 outcome 的 CallCount=1 ---

func TestProxyWSImageCountTwoRounds(t *testing.T) {
	ft := &fakeTransport{readQueue: []fakeRead{
		roundText(roundWireCreated("rsp_1")),
		roundText(wsItemDone(`{"type":"image_generation_call","id":"i1","status":"generating","result":"aGk="}`)),
		roundText(roundWireCompletedNoUsage("rsp_1")),
		roundText(roundWireCreated("rsp_2")),
		roundText(wsItemDone(`{"type":"image_generation_call","id":"i2","status":"generating","result":"aGk="}`)),
		roundText(roundWireCompletedNoUsage("rsp_2")),
		roundCloseNormal(),
	}}
	env := newToolWSProxy(t)
	tap := newToolWSDispatch(t, env.p)
	c := dialToolWS(t, env, ft, []byte(`{"type":"response.create","model":"gpt-4o","input":"hi"}`), tap)
	for range 6 {
		_ = readResponsesWSFrame(t, c)
	}
	readResponsesWSClose(t, c, websocket.StatusNormalClosure)
	require.True(t, (<-env.out).handled)

	rows := env.drain(t)
	require.Len(t, rows, 2, "每轮一行：%v", roundRequestIDs(rows))
	require.Equal(t, int64(1), roundRowOf(t, rows, 1).CallCount, "轮 1 一张图")
	require.Equal(t, int64(1), roundRowOf(t, rows, 2).CallCount, "轮 2 一张图（不继承）")
	require.Equal(t, int64(5400), roundRowOf(t, rows, 2).Cost)

	// 连接收尾唯一 outcome：AttemptUsage.CallCount 保持图片口径（R6.2）。
	got := tap.last(t)
	require.Equal(t, int64(1), got.Usage.CallCount,
		"AttemptUsage 只取最后一轮的图片张数（经 usageSnapshot）")
}

// --- #48 abort 出口的 AttemptUsage.CallCount ---

func TestProxyWSAbortedAttemptUsageCount(t *testing.T) {
	ft := &fakeTransport{readQueue: []fakeRead{
		roundText(roundWireCreated("rsp_1")),
		roundText(wsItemDone(`{"type":"image_generation_call","id":"i1","status":"generating","result":"aGk="}`)),
		{typ: 0, err: context.DeadlineExceeded}, // 上游停滞
	}}
	env := newToolWSProxy(t)
	tap := newToolWSDispatch(t, env.p)
	c := dialToolWS(t, env, ft, []byte(`{"type":"response.create","model":"gpt-4o","input":"hi"}`), tap)
	for range 2 {
		_ = readResponsesWSFrame(t, c)
	}
	readResponsesWSClose(t, c, websocket.StatusInternalError)
	require.True(t, (<-env.out).handled)

	rows := env.drain(t)
	require.Len(t, rows, 1)
	require.Equal(t, int64(1), rows[0].CallCount, "abort 行计数来自 done 帧")
	require.Equal(t, int64(5400), rows[0].Cost)
	got := tap.last(t)
	require.Equal(t, int64(1), got.Usage.CallCount,
		"abort 出口的 AttemptUsage 同样经 usageSnapshot（R6.2）")
}

// --- #49 第 2 轮 abort 不继承第 1 轮计数 ---

func TestProxyWSRound2AbortedDoesNotInheritRound1Counts(t *testing.T) {
	ft := &fakeTransport{readQueue: []fakeRead{
		roundText(roundWireCreated("rsp_1")),
		roundText(wsItemDone(`{"type":"image_generation_call","id":"i1","status":"generating","result":"aGk="}`)),
		roundText(roundWireCompletedNoUsage("rsp_1")),
		roundText(roundWireCreated("rsp_2")), // 第 2 轮只 created
		{typ: 0, err: websocket.CloseError{Code: websocket.StatusInternalError}},
	}}
	env, c := newToolRoundServer(t, ft, []byte(`{"type":"response.create","model":"gpt-4o","input":"hi"}`))
	for range 4 {
		_ = readResponsesWSFrame(t, c)
	}
	readResponsesWSClose(t, c, websocket.StatusInternalError)
	require.True(t, (<-env.out).handled)

	rows := env.drain(t)
	require.Len(t, rows, 2, "ids=%v", roundRequestIDs(rows))
	require.Equal(t, int64(1), roundRowOf(t, rows, 1).CallCount, "轮 1 一张图")
	row2 := roundRowOf(t, rows, 2)
	require.Zero(t, row2.CallCount, "轮 2 计数清零后没有新观测（不继承轮 1）")
	require.NotNil(t, row2.CommitState)
	require.Equal(t, CommitSentAmbiguous.String(), *row2.CommitState)
}

// --- #50 首跳零帧后第二跳计数 ---

func TestProxyFailoverFirstHopNoFramesSecondHopCounts(t *testing.T) {
	web := `{"type":"web_search_call","id":"ws_1","status":"completed"}`
	body := `{"id":"rsp_2","object":"response","status":"completed","model":"gpt-4o","output":[` + web + `],` +
		`"usage":{"input_tokens":3,"output_tokens":5,"total_tokens":8}}`
	up2 := fakeSSEResponses(t, nil, body, false)
	up1 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError) // 零帧失败 → failover
	}))
	defer up1.Close()

	newTpl := func(id int64, base string) *domain.Template {
		return &domain.Template{
			ID: id, Name: "t" + strconv.FormatInt(id, 10), BaseURL: base,
			CredentialType:   credential.TypeAPIKey,
			SupportedFormats: []domain.RequestFormat{domain.FormatOpenAIResponses},
			Models:           []string{"gpt-4o"},
		}
	}
	tpl1, tpl2 := newTpl(1, up1.URL), newTpl(2, up2.URL)
	accs := map[int64][]*domain.Account{10: {
		{ID: 1, TemplateID: 1, Template: tpl1, UpstreamKey: "sk-upstream", Enabled: true,
			LifecycleRevision: 1, IdentityRevision: 1, FailureEpoch: 1, MaxConcurrency: 4},
		{ID: 2, TemplateID: 2, Template: tpl2, UpstreamKey: "sk-upstream", Enabled: true,
			LifecycleRevision: 1, IdentityRevision: 1, FailureEpoch: 1, MaxConcurrency: 4},
	}}
	store := &captureLogStore{}
	rec := usage.New(usage.UsageConfig{BatchSize: 100, FlushInterval: time.Hour, QuotaFlushInterval: time.Hour}, store, nil)
	bal := billing.NewBalances(fakeBalanceLoader{m: map[int64]int64{}}, nil)
	require.NoError(t, bal.Reload(context.Background()))
	p := newTestProxyTplAccountsRec(t, accs, true, 30*time.Second, rec, &BillingHooks{
		Resolver: &fakePriceLookup{entries: toolBillingPrices(t)},
		Balances: bal,
	}, errLogStoreFrom(store))
	_ = postResponsesProxy(t, p, `{"model":"gpt-4o","input":"hi"}`)

	rows := drainRows(t, p, store)
	require.Len(t, rows, 1, "零帧失败不写行，只有第二跳的计费行")
	require.Equal(t, int64(1), rows[0].CallCount)
	require.Equal(t, int64(10_000_130), rows[0].Cost)
}

// --- #51 /v1/alpha/search 与 /v1/images/* 口径不变 ---

// TestProxySearchEndpointUnchanged search 端点仍走 applyFunctionBilling：恒 1 次、
// 单价来自 codex-search（内置兜底 1000），**不读** ToolCalls（按次端点不是宿主
// 工具计费的对象）。行经 buildLog 构造（生产唯一落值点）⇒ ToolCalls 恒 0。
func TestProxySearchEndpointUnchanged(t *testing.T) {
	bal := billing.NewBalances(fakeBalanceLoader{m: map[int64]int64{}}, nil)
	require.NoError(t, bal.Reload(context.Background()))
	p := &Proxy{bill: &BillingHooks{
		Resolver: &fakePriceLookup{entries: map[string]*domain.PriceEntry{
			domain.CodexSearchModel: toolPriceRow(domain.CodexSearchModel, domain.DefaultCodexSearchPricePerCall),
		}},
		Balances: bal,
	}}
	// search 车道的生产构造：buildLog(..., usageTuple{calls: 1})，无 tools 分量。
	l := p.buildLog("r1", 0, 0, "gpt-4o", "", domain.FormatOpenAISearch, 200, domain.ErrNone,
		usageTuple{calls: 1}, time.Now())
	require.Equal(t, int64(1), l.CallCount, "按次端点本义：1 次")
	require.Zero(t, l.ToolCalls.Total(), "search 行 ToolCalls 恒 0（无工具车道）")
	require.Equal(t, int64(1), l.ImageCalls, "buildLog 唯一落值：ImageCalls = usageTuple.calls")
	p.applyBilling(t.Context(), l, 0, nil)
	require.Equal(t, int64(10_000_000), l.Cost, "search 恒 1 次 × 1e7")
	require.NotNil(t, l.PricePerCallMillis)
	require.Equal(t, int64(10_000_000), *l.PricePerCallMillis)
}

// TestProxyImagesFormatUnchanged /v1/images/* 仍走 applyImageBilling：只有图片
// 张数，工具分量不参与（N5）。
//
// 两段：① 生产形态（经 buildLog，ImageCalls = 张数、ToolCalls 恒 0）；
// ② 防御形态（手搓 CallCount 已扩义 = ImageCalls + ToolCalls.Total() 的行）——
// applyImageBilling 读**显式 ImageCalls**，不按扩义后的 CallCount 给工具计时
// （quality M-8 的 latent 陷阱；applyImageBilling 已改读 ImageCalls）。
func TestProxyImagesFormatUnchanged(t *testing.T) {
	bal := billing.NewBalances(fakeBalanceLoader{m: map[int64]int64{}}, nil)
	require.NoError(t, bal.Reload(context.Background()))
	v := int64(5400)
	entry := proxyPricingEntry()
	entry.PricePerImage = &v
	p := &Proxy{bill: &BillingHooks{Resolver: &fakePriceLookup{entries: map[string]*domain.PriceEntry{"gpt-4o": entry}}, Balances: bal}}

	l := p.buildLog("r1", 0, 0, "gpt-4o", "", domain.FormatOpenAIImages, 200, domain.ErrNone,
		usageTuple{calls: 2}, time.Now())
	require.Equal(t, int64(2), l.ImageCalls)
	require.Equal(t, int64(2), l.CallCount)
	require.Zero(t, l.ToolCalls.Total(), "images 行 ToolCalls 恒 0（无工具车道）")
	p.applyBilling(t.Context(), l, 0, nil)
	require.Equal(t, int64(10800), l.Cost, "2 张 × 5400（工具分量不参与）")
	require.Equal(t, int64(5400), *l.PricePerCallMillis)

	// ② CallCount 含工具（违反 buildLog 不变量的手搓行）：图片分量只认 ImageCalls。
	expanded := &domain.UsageLog{
		RequestID: "r2", Model: "gpt-4o", Format: domain.FormatOpenAIImages, StatusCode: 200,
		CallCount: 2 + 5, ImageCalls: 2, ToolCalls: domain.ToolCallCounts{WebSearch: 5},
	}
	p.applyBilling(t.Context(), expanded, 0, nil)
	require.Equal(t, int64(10800), expanded.Cost, "工具 5 次不得按图片单价计时")
	require.Equal(t, int64(5400), *expanded.PricePerCallMillis)
}

// --- #53 api_key 模板同样计数图片（非流式 / 流式 / WS） ---

func TestProxyResponsesAPIKeyCountsImage(t *testing.T) {
	img := `{"type":"image_generation_call","id":"igc_1","status":"generating","result":"aGk="}`
	perImage := int64(5400)
	imgPrice := map[string]*domain.PriceEntry{"gpt-4o": func() *domain.PriceEntry {
		e := proxyPricingEntry()
		e.PricePerImage = &perImage
		return e
	}()}

	t.Run("non-stream", func(t *testing.T) {
		body := `{"id":"rsp_1","object":"response","status":"completed","model":"gpt-4o","output":[` + img + `],` +
			`"usage":{"input_tokens":3,"output_tokens":5,"total_tokens":8}}`
		up := fakeSSEResponses(t, nil, body, false)
		store := &captureLogStore{}
		p := toolLaneProxy(t, up.URL, domain.FormatOpenAIResponses, false, store, imgPrice)
		_ = postResponsesProxy(t, p, `{"model":"gpt-4o","input":"hi"}`)
		rows := drainRows(t, p, store)
		require.Len(t, rows, 1)
		require.Equal(t, int64(1), rows[0].CallCount, "api_key 模板不再恒 0（R5.1）")
		require.Equal(t, int64(5530), rows[0].Cost)
	})

	t.Run("stream", func(t *testing.T) {
		completed := `{"type":"response.completed","response":{"id":"rsp_1","status":"completed","output":[` + img + `],` +
			`"usage":{"input_tokens":3,"output_tokens":5,"total_tokens":8}}}`
		up := fakeSSEResponses(t, []string{
			sseChunk(`{"type":"response.created","response":{"id":"rsp_1","model":"gpt-4o"}}`),
			sseChunk(completed),
		}, "", false)
		store := &captureLogStore{}
		p := toolLaneProxy(t, up.URL, domain.FormatOpenAIResponses, false, store, imgPrice)
		_ = postResponsesProxy(t, p, `{"model":"gpt-4o","input":"hi","stream":true}`)
		rows := drainRows(t, p, store)
		require.Len(t, rows, 1)
		require.Equal(t, int64(1), rows[0].CallCount)
		require.Equal(t, int64(5530), rows[0].Cost)
	})

	t.Run("ws", func(t *testing.T) {
		frame := `{"type":"response.completed","response":{"id":"rsp_1","status":"completed","output":[` + img + `],` +
			`"usage":{"input_tokens":3,"output_tokens":5,"total_tokens":8}}}`
		ft := &fakeTransport{readQueue: []fakeRead{
			roundText([]byte(frame)),
			roundCloseNormal(),
		}}
		env, c := newToolRoundServer(t, ft, []byte(`{"type":"response.create","model":"gpt-4o","input":"hi"}`))
		_ = readResponsesWSFrame(t, c)
		readResponsesWSClose(t, c, websocket.StatusNormalClosure)
		require.True(t, (<-env.out).handled)
		rows := env.drain(t)
		require.Len(t, rows, 1)
		require.Equal(t, int64(1), rows[0].CallCount, "WS 车道 api_key 同样计数")
		require.Equal(t, int64(5530), rows[0].Cost, "130 + 5400（WS 车道模板带按张价）")
	})
}

// --- #54 转换车道同样计图片 ---

func TestProxyConvertedCountsImages(t *testing.T) {
	img := `{"type":"image_generation_call","id":"igc_1","status":"generating","result":"aGk="}`
	completed := `{"type":"response.completed","response":{"id":"rsp_1","status":"completed","output":[` + img + `],` +
		`"usage":{"input_tokens":3,"output_tokens":5,"total_tokens":8}}}`
	up := fakeSSEResponses(t, []string{
		sseChunk(`{"type":"response.created","response":{"id":"rsp_1","model":"gpt-4o"}}`),
		sseChunk(completed),
		sseChunk(`[DONE]`),
	}, "", false)
	store := &captureLogStore{}
	p := toolConvertedProxy(t, up.URL, []domain.RequestFormat{domain.FormatOpenAIResponses},
		[]domain.ProtocolConvert{domain.ProtocolConvertChatToResp}, store, nil)
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions",
		strings.NewReader(`{"model":"gpt-4o","messages":[{"role":"user","content":"hi"}],"stream":true}`))
	req.Header.Set("Authorization", "Bearer ck-1")
	rec := httptest.NewRecorder()
	p.HandleChat(rec, req)
	require.Equal(t, http.StatusOK, rec.Code, "body=%s", rec.Body.String())

	rows := drainRows(t, p, store)
	require.Len(t, rows, 1)
	require.Equal(t, int64(1), rows[0].CallCount, "转换车道同样计图片（R5.3）")
	require.Equal(t, int64(130), rows[0].Cost, "模板无按张价 → 图分量 0")
}

// --- #55 done + completed 同一张图 → 1 ---

func TestProxyResponsesImageStreamDonePlusCompleted(t *testing.T) {
	img := `{"type":"image_generation_call","id":"igc_1","status":"generating","result":"aGk="}`
	completed := `{"type":"response.completed","response":{"id":"rsp_1","status":"completed","output":[` + img + `],` +
		`"usage":{"input_tokens":3,"output_tokens":5,"total_tokens":8}}}`
	up := fakeSSEResponses(t, []string{
		sseChunk(`{"type":"response.created","response":{"id":"rsp_1","model":"gpt-4o"}}`),
		sseChunk(`{"type":"response.output_item.done","output_index":0,"item":` + img + `}`),
		sseChunk(completed),
	}, "", false)
	store := &captureLogStore{}
	perImage := int64(5400)
	p := toolLaneProxy(t, up.URL, domain.FormatOpenAIResponses, false, store,
		map[string]*domain.PriceEntry{"gpt-4o": func() *domain.PriceEntry {
			e := proxyPricingEntry()
			e.PricePerImage = &perImage
			return e
		}()})
	_ = postResponsesProxy(t, p, `{"model":"gpt-4o","input":"hi","stream":true}`)

	rows := drainRows(t, p, store)
	require.Len(t, rows, 1)
	require.Equal(t, int64(1), rows[0].CallCount, "done 1 张 + completed 同 1 张 → 1（取代不累加）")
	require.Equal(t, int64(5530), rows[0].Cost, "130 + 5400")
}
