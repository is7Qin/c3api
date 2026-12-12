// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package proxy

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/is7qin/c3api/internal/credential"
	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/internal/rule"
	"github.com/is7qin/c3api/internal/scheduler"
	"github.com/is7qin/c3api/internal/usage"
	"github.com/is7qin/c3api/pkg/aiclient"
)

// 转发热路径基准：完整 Proxy + fake 上游 + 固定 body，流式/非流式
// 各一。经 AIRouter 走生产分发路径（main 上 = HandleXxx，分支上 = handleFormat），
// 与 main 基线对比 alloc/op 零增长是硬标准。
// 基准文件随分支提交；main 基线用临时 worktree 跑同一文件（比 stash 安全）。

// benchUpstream 极简 chat 上游（与 proxy_test.fakeOpenAI 同构：stream 按 body 分支）。
func benchUpstream() *httptest.Server {
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/chat/completions" {
			w.WriteHeader(404)
			return
		}
		var body map[string]any
		if json.NewDecoder(r.Body).Decode(&body) != nil {
			w.WriteHeader(400)
			return
		}
		stream, _ := body["stream"].(bool)
		if stream {
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(200)
			fl := w.(http.Flusher)
			chunks := [2]string{
				`{"id":"c1","object":"chat.completion.chunk","choices":[{"delta":{"content":"hi"}}],"usage":null}`,
				`{"id":"c1","object":"chat.completion.chunk","choices":[],"usage":{"prompt_tokens":5,"completion_tokens":7,"total_tokens":12}}`,
			}
			for _, c := range chunks {
				fmt.Fprintf(w, "data: %s\n\n", c)
				fl.Flush()
			}
			fmt.Fprint(w, "data: [DONE]\n\n")
			fl.Flush()
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id": "c1", "object": "chat.completion", "model": body["model"],
			"usage": map[string]any{"prompt_tokens": 3, "completion_tokens": 5, "total_tokens": 8},
		})
	}))
}

// benchProxy 构造完整 Proxy（与 newTestProxyTplTimeoutLogs 同构；tb 供测试车道发布）。
func benchProxy(tb testing.TB, upstream string) *Proxy {
	return benchProxyFormats(tb, upstream, []domain.RequestFormat{domain.FormatOpenAIChat}, []string{"gpt-4o"})
}

// benchProxyFormats 同 benchProxy，但模板格式/模型可指定（gemini 原生直通车道的
// 基准用：组里只有 gemini 模板 ⇒ 选中直连计划，不经转换）。
func benchProxyFormats(tb testing.TB, upstream string, formats []domain.RequestFormat, models []string) *Proxy {
	tpl := &domain.Template{
		ID: 1, Name: "t", BaseURL: upstream,
		CredentialType:   credential.TypeAPIKey,
		SupportedFormats: formats, Models: models,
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
	re := rule.New(rule.Config{}, &fakeRuleStore{rules: map[int64]domain.Rule{}, next: 1}, nil, nil, nil)
	if err := re.Reload(context.Background()); err != nil {
		panic(err)
	}
	sched := scheduler.New(scheduler.Config{SyncInterval: time.Hour}, noopLoader{accs: accs}, re, nil, nil, nil, nil)
	if err := sched.InvalidateAllSync(); err != nil {
		panic(err)
	}
	publishTestRoutes(tb, sched)
	rec := usage.New(usage.UsageConfig{
		BatchSize: 100, FlushInterval: time.Hour,
		QuotaFlushInterval: time.Hour,
	}, noopLogStore{}, nil)
	auth := NewAuth(noopKeyLoader{keys: map[string]domain.KeyMeta{
		"ck-1": activeKey(1, 1, 10),
	}}, noopUserLoader{}, nil, nil, true)
	if err := auth.Reload(context.Background()); err != nil { // 构造不再自载——显式首刷（快照注册表单一入口）
		panic(err)
	}
	hc := &http.Client{Transport: http.DefaultTransport}
	clients := aiclient.NewFactory(hc, aiclient.Config{
		UpstreamTimeout: 5 * time.Second, UpstreamStreamTimeout: 30 * time.Second,
	})
	return New(cfg, sched, rec, clients, auth, nil, nil, nil, Deps{})
}

func benchForwardChat(b *testing.B, streaming bool) {
	up := benchUpstream()
	defer up.Close()
	p := benchProxy(b, up.URL)
	r := AIRouter(p)
	stream := "false"
	if streaming {
		stream = "true"
	}
	payload := []byte(`{"model":"gpt-4o","stream":` + stream + `,"messages":[{"role":"user","content":"hi"}]}`)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", bytes.NewReader(payload))
		req.Header.Set("Authorization", "Bearer ck-1")
		rec := httptest.NewRecorder()
		r.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			b.Fatalf("status %d: %s", rec.Code, rec.Body.String())
		}
	}
}

func BenchmarkForwardChatNonStreaming(b *testing.B) { benchForwardChat(b, false) }
func BenchmarkForwardChatStreaming(b *testing.B)    { benchForwardChat(b, true) }

// benchGeminiNativeUpstream gemini 原生上游（`v1beta/models/{model}:{action}`）。
// 流式恒被网关以 `?alt=sse` 请求 ⇒ 回 SSE 帧（末帧带累计 usageMetadata，与
// 真实 GenerateContentResponse 同形）；非流式回单 JSON 体。
func benchGeminiNativeUpstream() *httptest.Server {
	const frame = `{"candidates":[{"content":{"parts":[{"text":"hi"}],"role":"model"},"finishReason":"STOP","index":0}],"usageMetadata":{"promptTokenCount":5,"candidatesTokenCount":7,"totalTokenCount":12}}`
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("alt") != "sse" {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(frame))
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(200)
		fl := w.(http.Flusher)
		fmt.Fprintf(w, "data: %s\n\n", frame)
		fl.Flush()
	}))
}

// BenchmarkGeminiNativeStream gemini 原生直通**流式**车道的基准（B-M4，与上面
// `BenchmarkForwardChatStreaming` 同口径：完整 Proxy + fake 上游 + 固定 body，
// 经 AIRouter 走生产分发路径；alloc/op 是回归口径）。
//
// 覆盖的是**新车道**最贵的一段：读后（URL 模型注入）→ `stripGeminiEnvelope` →
// `p.clients.RawPost`（`alt=sse`）→ `sserelay.Relay` 逐帧 → `geminiFrameWriter`
// 重编码（客户端缺省 JSON 数组模式）→ 收尾 `]` → 记录出口。
func BenchmarkGeminiNativeStream(b *testing.B) {
	up := benchGeminiNativeUpstream()
	defer up.Close()
	p := benchProxyFormats(b, up.URL, []domain.RequestFormat{domain.FormatGemini}, []string{"gemini-2.5-pro"})
	r := AIRouter(p)
	payload := []byte(`{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}`)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		req := httptest.NewRequest(http.MethodPost, "/v1beta/models/gemini-2.5-pro:streamGenerateContent", bytes.NewReader(payload))
		req.Header.Set("Authorization", "Bearer ck-1")
		rec := httptest.NewRecorder()
		r.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			b.Fatalf("status %d: %s", rec.Code, rec.Body.String())
		}
	}
}
