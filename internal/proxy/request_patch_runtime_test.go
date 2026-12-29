// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package proxy

// request_patch 运行期语义（spec custom-request-patch §7.4/§8/§9 P3）：
//   - failover 每 attempt 用当次 cred 重算闭包（{api_key} 换号换值，禁止一次改写）；
//   - 流式分支同样在既有变换之后、出网之前接装饰器；
//   - sjson 残余失败：裸透传 + 固定文案限频 WARN（不含 path/value/body）；
//   - err_logs / attempt_logs 的上游回显 key 脱敏（客户端的 4xx 原文面不脱敏）；
//   - 无配置 helper 零分配。

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"

	"github.com/is7qin/c3api/internal/api"
	"github.com/is7qin/c3api/internal/credential"
	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/pkg/aiclient"
	"github.com/is7qin/c3api/pkg/logx"
	"github.com/is7qin/c3api/pkg/sserelay"
)

// sequenceUpstream 按顺序回放 status/body 的上游（failover 用例）。
type sequenceUpstream struct {
	mu       sync.Mutex
	hit      int
	statuses []int
	bodies   []string
	headers  []http.Header
}

func newSequenceUpstream(t *testing.T, statuses []int, bodies []string) (*httptest.Server, *sequenceUpstream) {
	t.Helper()
	seq := &sequenceUpstream{statuses: statuses, bodies: bodies}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seq.mu.Lock()
		i := seq.hit
		seq.hit++
		seq.headers = append(seq.headers, r.Header.Clone())
		seq.mu.Unlock()
		status := http.StatusOK
		body := "{}"
		if i < len(seq.statuses) {
			status = seq.statuses[i]
		}
		if i < len(seq.bodies) {
			body = seq.bodies[i]
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(srv.Close)
	return srv, seq
}

func (s *sequenceUpstream) snapshot() (int, []http.Header) {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]http.Header, len(s.headers))
	copy(out, s.headers)
	return s.hit, out
}

// TestRequestPatchStreamingChat 流式分支接线：既有 setStreamAndModel 之后、出网
// 之前应用 patch；上游收到 patched 头/体，客户端拿到 SSE 200。
func TestRequestPatchStreamingChat(t *testing.T) {
	sse := "data: " + `{"id":"c1","choices":[{"delta":{"content":"hi"}}],"usage":null}` + "\n\ndata: [DONE]\n\n"
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Stream-Patched") != "1" {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		raw, _ := io.ReadAll(r.Body)
		if gjson.GetBytes(raw, "streamed_patch").String() != "yes" {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(sse))
	}))
	t.Cleanup(up.Close)

	tpl := customPatchTpl(t, 1, up.URL, []domain.RequestFormat{domain.FormatOpenAIChat},
		`{"formats":{"openai-chat":{"headers":{"X-Stream-Patched":"1"},"set":{"streamed_patch":"yes"}}}}`)
	p := newPatchProxy(t, tpl, nil, nil, &captureLogStore{}, "", nil)
	rec := postViaRouter(p, "/v1/chat/completions", map[string]string{"Authorization": "Bearer ck-1"},
		[]byte(`{"model":"gpt-4o","stream":true,"messages":[]}`))
	require.Equal(t, http.StatusOK, rec.Code, "body=%s", rec.Body.String())
	require.Contains(t, rec.Body.String(), "[DONE]")
}

// TestRequestPatchFailoverRecomputesAPIKey failover 每 attempt 按当次 cred 重算
// 闭包：两次上游调用看到不同 key（禁止从 auth 反解、禁止 pipeline 一次改写）。
func TestRequestPatchFailoverRecomputesAPIKey(t *testing.T) {
	up, seq := newSequenceUpstream(t,
		[]int{http.StatusTooManyRequests, http.StatusOK},
		[]string{`{"error":{"message":"rate limited"}}`, `{"id":"c1"}`})
	tpl := customPatchTpl(t, 1, up.URL, []domain.RequestFormat{domain.FormatOpenAIChat},
		`{"headers":{"Authorization":"Bearer {api_key}","X-Vendor-Key":"{api_key}"}}`)
	accs := map[int64][]*domain.Account{10: {
		{ID: 1, TemplateID: tpl.ID, Template: tpl, UpstreamKey: "sk-first", Enabled: true, LifecycleRevision: 1, IdentityRevision: 1, FailureEpoch: 1, MaxConcurrency: 8},
		{ID: 2, TemplateID: tpl.ID, Template: tpl, UpstreamKey: "sk-second", Enabled: true, LifecycleRevision: 1, IdentityRevision: 1, FailureEpoch: 1, MaxConcurrency: 8},
	}}
	p := newPatchProxy(t, tpl, accs, nil, &captureLogStore{}, "", nil)
	rec := postViaRouter(p, "/v1/chat/completions", map[string]string{"Authorization": "Bearer ck-1"},
		[]byte(`{"model":"gpt-4o","messages":[]}`))
	require.Equal(t, http.StatusOK, rec.Code, "body=%s", rec.Body.String())

	hits, headers := seq.snapshot()
	require.Equal(t, 2, hits, "429 → 换号重试（两次上游调用）")
	require.Equal(t, "Bearer sk-first", headers[0].Get("Authorization"), "第一 attempt 用账号1 原始 cred")
	require.Equal(t, "sk-first", headers[0].Get("X-Vendor-Key"))
	require.Equal(t, "Bearer sk-second", headers[1].Get("Authorization"), "第二 attempt 必须用账号2 原始 cred（每 attempt 重算）")
	require.Equal(t, "sk-second", headers[1].Get("X-Vendor-Key"))
}

// TestRequestPatchResidualFailureWarnOnce sjson 残余失败（脏库路径）：
//   - 请求不中止、body 裸透传（上游收到 = 既有变换后的原文）；
//   - 固定文案限频 WARN 恰好一次（按 template_id+format），且不含 path/value/body。
func TestRequestPatchResidualFailureWarnOnce(t *testing.T) {
	t.Cleanup(bodyPatchWarnGate.Clear)
	dir, err := os.MkdirTemp("", "c3api-patch-residual-*")
	require.NoError(t, err)
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	logOut := filepath.Join(dir, "warn.log")

	up, capture := newPatchUpstream(t, http.StatusOK, `{"id":"c1"}`)
	tpl := customPatchTpl(t, 990001, up.URL, []domain.RequestFormat{domain.FormatOpenAIChat}, "")
	tpl.Upstream = domain.NewTemplateUpstream(nil, dirtyChatPatch())
	p := newPatchProxy(t, tpl, nil, nil, &captureLogStore{}, logOut, nil)

	body := []byte(`{"model":"gpt-4o","messages":[],"temperature":0.2}`)
	for i := 0; i < 2; i++ {
		rec := postViaRouter(p, "/v1/chat/completions", map[string]string{"Authorization": "Bearer ck-1"}, body)
		require.Equal(t, http.StatusOK, rec.Code, "残余失败不得中止请求（第 %d 次）：%s", i, rec.Body.String())
	}
	reqs := capture.snapshot()
	require.Len(t, reqs, 2)
	for _, req := range reqs {
		require.Equal(t, "applied", req.Header.Get("X-Patch-Header"), "头装饰与 body 失败相互独立")
		require.JSONEq(t, string(body), string(req.Body), "body 残余失败 ⇒ 裸透传（不改写、不中止）")
	}

	data, err := os.ReadFile(logOut)
	require.NoError(t, err)
	logText := string(data)
	require.Equal(t, 1, strings.Count(logText, wantPatchWarnMessage),
		"限频 WARN：同一 template+format 一分钟内只一条")
	require.Contains(t, logText, wantPatchWarnMessage, "固定文案逐字（日志面契约）")
	for _, leak := range []string{"999999999", "must-not-leak", "secret_marker", string(body)} {
		require.NotContains(t, logText, leak, "WARN 不得打印 path/value/body")
	}
}

// dirtyChatPatch 手工构造保存期本应拒绝、只可能来自手工改库的 chat 格式层
// patch：x.999999999 超出 sjson 数组 padding 上限 ⇒ 运行期 splice 必然失败。
func dirtyChatPatch() *domain.RequestPatch {
	return &domain.RequestPatch{
		Headers: map[string]string{"X-Patch-Header": "applied"},
		Formats: map[domain.UpstreamPathKey]domain.FormatPatch{
			domain.UpstreamPathChat: {
				Set: map[string]json.RawMessage{
					"x.999999999":   json.RawMessage("1"),
					"secret_marker": json.RawMessage("\"must-not-leak\""),
				},
			},
		},
	}
}

// newPatchWarnLogger 返回写 warn 级 JSON 行的临时文件 logger；Close 由 t.Cleanup
// 保证（Windows 上打开的文件句柄会让临时目录删不掉）。
func newPatchWarnLogger(t *testing.T) (*logx.Logger, string) {
	t.Helper()
	out := filepath.Join(t.TempDir(), "warn.log")
	logger, err := logx.New("warn", out)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, logger.Close()) })
	return logger, out
}

// warnLogRecords 读取日志文件并按 JSON 行解析（日志行键集/字段契约断言用）。
func warnLogRecords(t *testing.T, path string) []map[string]any {
	t.Helper()
	raw, err := os.ReadFile(path)
	require.NoError(t, err)
	var recs []map[string]any
	for _, ln := range strings.Split(string(raw), "\n") {
		if ln == "" {
			continue
		}
		var rec map[string]any
		require.NoError(t, json.Unmarshal([]byte(ln), &rec), "每行必须是完整 JSON：%s", ln)
		recs = append(recs, rec)
	}
	return recs
}

// wantPatchWarnMessage 是日志面固定文案的**字面量**断言源：故意不从生产常量
// bodyPatchWarnMessage 取（否则改生产文案时测试会跟着绿——断言不能拿被测常量自证）。
const wantPatchWarnMessage = "request patch body apply failed; forwarding unmodified body"

// TestPatchWarnFuncFixedMessageAndRateLimit 是 sjson 残余失败 WARN 门的**唯一实现**
// 单测（proxy HTTP/WS 面与 probe 注入回调共用 PatchWarnFunc/emitBodyPatchWarn/
// bodyPatchWarnGate）：
//   - 固定文案逐字断言、日志行键集精确（只有 template_id + format，绝无 path/value/body）；
//   - 限频键 = template_id+format：同键 1 分钟内只 1 条，不同 template/format 各自计数；
//   - nil logger ⇒ nil 回调（probe 侧 nil = 不告警）。
func TestPatchWarnFuncFixedMessageAndRateLimit(t *testing.T) {
	t.Cleanup(bodyPatchWarnGate.Clear)
	logger, out := newPatchWarnLogger(t)
	warn := PatchWarnFunc(logger)
	require.NotNil(t, warn, "非 nil logger 必须返回可调用回调")
	require.Nil(t, PatchWarnFunc(nil), "nil logger ⇒ nil 回调（调用点 nil = 不告警）")

	// 独立 template/formats 隔离进程内限频表（同包其他用例可能写过同键）。
	warn(990201, domain.UpstreamPathChat)
	warn(990201, domain.UpstreamPathChat)      // 同 template+format：1 分钟内抑制
	warn(990201, domain.UpstreamPathResponses) // 不同 format：各自计数
	warn(990202, domain.UpstreamPathChat)      // 不同 template：各自计数
	require.NoError(t, logger.Sync())

	recs := warnLogRecords(t, out)
	require.Len(t, recs, 3, "限频键 = template_id+format：同键 1 条、不同 template/format 各自 1 条")
	for _, rec := range recs {
		require.Equal(t, wantPatchWarnMessage, rec["msg"], "固定文案是日志面契约（逐字断言）")
		require.Equal(t, "warn", rec["level"])
		require.Len(t, rec, 6, "日志行键集 = caller/format/level/msg/template_id/ts")
		for _, key := range []string{"caller", "format", "level", "msg", "template_id", "ts"} {
			require.Contains(t, rec, key, "日志行必须且只能有固定字段")
		}
	}
	raw, err := os.ReadFile(out)
	require.NoError(t, err)
	text := string(raw)
	require.Equal(t, 2, strings.Count(text, `"template_id":990201`))
	require.Equal(t, 1, strings.Count(text, `"template_id":990202`))
	require.Equal(t, 2, strings.Count(text, `"format":"openai-chat"`))
	require.Equal(t, 1, strings.Count(text, `"format":"openai-responses"`))
	for _, leak := range []string{"999999999", "must-not-leak", "secret_marker", `"path"`, `"value"`} {
		require.NotContains(t, text, leak, "WARN 不得打印 path/value/body")
	}
}

// TestPatchWarnFuncSharedGateWithProxyFace 证明「单一实现 + 单一限频表」：probe 侧
// 注入的回调先命中 (template_id, format) 键后，HTTP 面同一键的残余失败必须被
// **同一张** bodyPatchWarnGate 抑制——否则就是两份实现/两张表。
func TestPatchWarnFuncSharedGateWithProxyFace(t *testing.T) {
	t.Cleanup(bodyPatchWarnGate.Clear)
	const templateID = 990203
	up, _ := newPatchUpstream(t, http.StatusOK, `{"id":"c1"}`)
	tpl := customPatchTpl(t, templateID, up.URL, []domain.RequestFormat{domain.FormatOpenAIChat}, "")
	tpl.Upstream = domain.NewTemplateUpstream(nil, dirtyChatPatch())
	logOut := filepath.Join(t.TempDir(), "warn.log")
	p := newPatchProxy(t, tpl, nil, nil, &captureLogStore{}, logOut, nil)
	require.NotNil(t, p.log, "夹具：proxy logger 必须存在（nil 则本用例空转）")
	// Close 先于 t.TempDir 的清理注册（LIFO）：Windows 上打开的文件句柄会让
	// 临时目录删除失败。
	t.Cleanup(func() { require.NoError(t, p.log.Close()) })

	warn := PatchWarnFunc(p.log)
	require.NotNil(t, warn)
	warn(templateID, domain.UpstreamPathChat) // probe 面先残余失败一次：写限频表 + 1 条

	rec := postViaRouter(p, "/v1/chat/completions", map[string]string{"Authorization": "Bearer ck-1"},
		[]byte(`{"model":"gpt-4o","messages":[]}`))
	require.Equal(t, http.StatusOK, rec.Code, "残余失败不得中止请求：%s", rec.Body.String())

	require.NoError(t, p.log.Sync())
	raw, err := os.ReadFile(logOut)
	require.NoError(t, err)
	require.Equal(t, 1, strings.Count(string(raw), wantPatchWarnMessage),
		"probe 注入回调与 HTTP 面共用同一张 (template,format) 限频表：1 分钟内只 1 条")
	require.Equal(t, 1, strings.Count(string(raw), fmt.Sprintf(`"template_id":%d`, templateID)))
}

// TestRequestPatchErrLogsRedactKey 上游回显防泄漏（只保日志面）：
//   - 上游在 4xx body 里回显收到的账号 key；
//   - err_logs / attempt_logs 落库前精确替换为 [redacted]；
//   - 返回客户端的 4xx 原文面保持既有契约（不脱敏，spec §8 明示裁决）。
func TestRequestPatchErrLogsRedactKey(t *testing.T) {
	const key = "sk-upstream"
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// 上游把收到的自定义头原样回显（典型「key invalid」错误体）。
		echo := r.Header.Get("X-Vendor-Key")
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		_, _ = fmt.Fprintf(w, `{"error":{"message":"invalid key %s"}}`, echo)
	}))
	t.Cleanup(up.Close)

	tpl := customPatchTpl(t, 1, up.URL, []domain.RequestFormat{domain.FormatOpenAIChat},
		`{"headers":{"Authorization":"Bearer {api_key}","X-Vendor-Key":"{api_key}"}}`)
	store := &captureLogStore{}
	attemptSink := &captureAttemptSink{}
	p := newPatchProxy(t, tpl, nil, nil, store, "", nil)
	p.SetAttemptLogs(attemptSink)

	rec := postViaRouter(p, "/v1/chat/completions", map[string]string{"Authorization": "Bearer ck-1"},
		[]byte(`{"model":"gpt-4o","messages":[]}`))
	require.Equal(t, http.StatusBadRequest, rec.Code, "body=%s", rec.Body.String())
	require.Contains(t, rec.Body.String(), key, "客户端 4xx 原文面不脱敏（既有响应契约）")

	require.NoError(t, p.rec.Close(context.Background()))
	require.NoError(t, p.errlog.Close(context.Background()))

	store.mu.Lock()
	rows := append([]*domain.UsageLog(nil), store.logs...)
	store.mu.Unlock()
	var errRow *domain.UsageLog
	for _, row := range rows {
		if row.ErrorMessage != nil && row.ErrorType == domain.Err4xx {
			errRow = row
		}
	}
	require.NotNil(t, errRow, "4xx 必须落一条 err_logs")
	require.NotContains(t, *errRow.ErrorMessage, key, "err_logs.error_message 不得出现账号 key")
	require.Contains(t, *errRow.ErrorMessage, "[redacted]", "脱敏替换为固定文本")

	attemptRows := attemptSink.snapshot()
	require.NotEmpty(t, attemptRows, "4xx dispatch 应落 attempt_logs 行")
	require.NotNil(t, attemptRows[len(attemptRows)-1].ErrorMessage)
	require.NotContains(t, *attemptRows[len(attemptRows)-1].ErrorMessage, key, "attempt_logs.error_message 同步脱敏")
}

const staticFirstKey, staticNextKey = "SYNTHETIC-LOG-MARKER-XYZ", "SYNTHETIC-SECOND-MARKER"

func newStaticFailureFixture(t *testing.T, replies ...preDeliveryReply) (*retryFixture, *preDeliveryUpstream) {
	t.Helper()
	up, script := newPreDeliveryUpstream(t, "/v1/responses", replies...)
	rt := up.Client().Transport
	f := newRetryFixture(t, rt, domain.CodexResponsesTransportHTTP, 2, true)
	f.staticSecond(t, rt)
	tpl := f.accounts[1].Template
	f.accounts[0] = contAcc(1, tpl, staticFirstKey, up.URL)
	f.accounts[1] = contAcc(2, tpl, staticNextKey, up.URL)
	f.reload(t)
	pinPreDeliveryRoute(f.Proxy, 1, 2)
	return f, script
}

func TestStaticFailureProjection(t *testing.T) {
	for _, n := range []int{12, 490} {
		prefix := strings.Repeat("X", n)
		failure := func(message string) string {
			return sseData("error", `{"type":"error","error":{"type":"server_error","message":"`+message+`"}}`)
		}
		check := func(t *testing.T, text string) {
			t.Helper()
			require.NotContains(t, text, "SYNTHETIC-")
			require.Equal(t, prefix+"[redacted]", text)
		}
		t.Run(fmt.Sprintf("before_delivery/%d", n), func(t *testing.T) {
			f, up := newStaticFailureFixture(t, preDeliveryReply{200, failure(prefix + staticFirstKey)}, preDeliveryReply{200, failure(prefix + staticNextKey)})
			warn := newRejectWarnFixture(t)
			warn.attach(f.Proxy)
			w := f.serve(contResponsesReq(retryRequest))
			row := f.drain(t, 2, 0)
			require.Equal(t, 502, w.Code)
			require.NotContains(t, w.Body.String(), "SYNTHETIC-")
			require.Equal(t, []string{"Bearer " + staticFirstKey, "Bearer " + staticNextKey}, up.authList())
			f.sched.FlushRules()
			events := f.health.throttles()
			require.Len(t, events, 2)
			records := warn.records(t)
			require.Len(t, records, 2)
			for _, rec := range records {
				require.Equal(t, "upstream connection failure", rec["msg"])
				require.NotContains(t, fmt.Sprint(rec), "SYNTHETIC-")
				require.Equal(t, prefix+"[redacted]", rec["error"])
			}
			for _, e := range events {
				check(t, e.message)
			}
			for _, a := range f.attempts.snapshot() {
				require.NotNil(t, a.ErrorMessage)
				check(t, *a.ErrorMessage)
			}
			require.NotNil(t, row.ErrorMessage)
			check(t, *row.ErrorMessage)
		})
		t.Run(fmt.Sprintf("after_delta/%d", n), func(t *testing.T) {
			pad := prefix[1:]
			payload := failure(pad + `\u0000` + staticFirstKey)
			f, up := newStaticFailureFixture(t, preDeliveryReply{200, sseData("response.output_text.delta", retryDelta) + payload})
			warn := newRejectWarnFixture(t)
			warn.attach(f.Proxy)
			w := f.serve(contResponsesReq(retryRequest))
			us, es := drainSurface(t, f.Proxy, &f.logs, &f.errs)
			require.Equal(t, 200, w.Code)
			require.Equal(t, 1, up.attempts())
			require.Empty(t, f.attempts.snapshot())
			require.Len(t, us, 1)
			require.Len(t, es, 1)
			requireCommitState(t, us[0], CommitSentAmbiguous)
			f.sched.FlushRules()
			events := f.health.throttles()
			require.Len(t, events, 1)
			frames := sseFrames(t, w.Body.String())
			require.Len(t, frames, 3)
			require.Equal(t, retryDelta, frames[0].Raw)
			require.Equal(t, "server_error", frames[1].Get("error.type").Str)
			require.Equal(t, "response.failed", frames[2].Get("type").Str)
			require.Equal(t, frames[1].Get("error.message").Str, frames[2].Get("response.error.message").Str)
			require.Equal(t, pad+"\x00[redacted]", frames[1].Get("error.message").Str)
			require.NotContains(t, w.Body.String(), "SYNTHETIC-")
			records := warn.records(t)
			require.NotEmpty(t, records)
			require.NotContains(t, fmt.Sprint(records), "SYNTHETIC-")
			if n == 490 {
				t.Run("PG", func(t *testing.T) {
					require.NoError(t, modelsPGTestDB(t).ErrLogs.InsertBatch(t.Context(), es))
				})
			}
			want := pad + "�[redacted]"
			require.Equal(t, want, events[0].message)
			for _, row := range []*domain.UsageLog{us[0], es[0]} {
				require.NotNil(t, row.ErrorMessage)
				require.Equal(t, want, *row.ErrorMessage)
			}
		})
	}

	t.Run("transport_WARN", func(t *testing.T) {
		url := malformedEchoURL(t, "")
		for _, tc := range []struct {
			format          domain.RequestFormat
			path, body, msg string
		}{
			{domain.FormatOpenAIChat, "/v1/chat/completions", `{"model":"gpt-4o","stream":true,"messages":[]}`, "upstream connection failure"},
			{domain.FormatOpenAISearch, "/v1/alpha/search", `{"model":"gpt-4o","input":"q"}`, "upstream search connection failure"},
		} {
			t.Run(string(tc.format), func(t *testing.T) {
				logs := &captureLogStore{}
				tpl := customPatchTpl(t, 1, url, []domain.RequestFormat{tc.format}, "")
				p := newPatchProxy(t, tpl, nil, nil, logs, "", nil)
				warn := newRejectWarnFixture(t)
				warn.attach(p)
				w := postViaRouter(p, tc.path, map[string]string{"Authorization": "Bearer ck-1"}, []byte(tc.body))
				require.Equal(t, 502, w.Code)
				drainLogs(t, p, logs)
				records := warn.records(t)
				require.Len(t, records, 1)
				require.Equal(t, tc.msg, records[0]["msg"])
				require.NotContains(t, fmt.Sprint(records), "sk-upstream")
				require.Contains(t, records[0]["error"], "transport-Bearer-[redacted]-")
				require.Contains(t, records[0]["error"], "-end")
			})
		}
	})

	t.Run("HTTP_diagnostics", func(t *testing.T) {
		pad := strings.Repeat("界", 487)
		f, up := newStaticFailureFixture(t,
			preDeliveryReply{429, `{"error":{"message":"限流\u0000` + pad + staticFirstKey + `"}}`},
			preDeliveryReply{503, `{"error":{"message":"故障\u0000` + pad + staticNextKey + `"}}`})
		w := f.serve(contResponsesReq(retryRequest))
		row := f.drain(t, 2, 503)
		require.Equal(t, 502, w.Code)
		require.Equal(t, []string{"Bearer " + staticFirstKey, "Bearer " + staticNextKey}, up.authList())
		f.sched.FlushRules()
		for i, label := range []string{"限流", "故障"} {
			events := f.health.eventsFor(int64(i + 1))
			require.Len(t, events, 1)
			require.NotContains(t, events[0].message, "SYNTHETIC-")
			require.Equal(t, label+"�"+pad+"[redacted]", events[0].message)
			a := f.attempts.snapshot()[i]
			require.NotNil(t, a.ErrorMessage)
			require.Equal(t, events[0].message, *a.ErrorMessage)
		}
		require.NotNil(t, row.ErrorMessage)
		require.Equal(t, "故障�"+pad+"[redacted]", *row.ErrorMessage)
	})

	t.Run("WS_handshake", func(t *testing.T) {
		f, up := newStaticFailureFixture(t, preDeliveryReply{400, `{"error":{"message":"diagnostic ` + staticFirstKey + `"}}`})
		wire := f.nativeFailure(t, wsRoundCreate)
		row := f.drain(t, 1, 400)
		require.Equal(t, []string{"Bearer " + staticFirstKey}, up.authList())
		require.NotContains(t, string(wire), "SYNTHETIC-")
		require.Equal(t, "diagnostic [redacted]", gjson.GetBytes(wire, "error.message").Str)
		require.NotNil(t, row.ErrorMessage)
		require.Equal(t, "diagnostic [redacted]", *row.ErrorMessage)
	})
}

// Let net/http report the echoed fixture key in a malformed status line or trailer.
func malformedEchoURL(t *testing.T, prefix string) string {
	t.Helper()
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		conn, _, err := w.(http.Hijacker).Hijack()
		if err != nil {
			t.Error(err)
			return
		}
		defer conn.Close()
		auth := strings.ReplaceAll(r.Header.Get("Authorization"), " ", "-")
		_, _ = fmt.Fprintf(conn, "%stransport-%s-%s-end\r\n\r\n", prefix, auth, strings.Repeat("x", 501))
	}))
	t.Cleanup(up.Close)
	return up.URL
}

func TestStaticFailureProjectionTrailer(t *testing.T) {
	testHealthSink.reset()
	delta := sseData("response.output_text.delta", retryDelta)
	prefix := fmt.Sprintf("HTTP/1.1 200 OK\r\nContent-Type: text/event-stream\r\nTransfer-Encoding: chunked\r\n\r\n%x\r\n%s\r\n0\r\n", len(delta), delta)
	logs := &captureLogStore{}
	p := newTestProxyFormatLogs(t, malformedEchoURL(t, prefix), domain.FormatOpenAIResponses, logs)
	w := postResponsesStream(t, p)
	require.Equal(t, 200, w.Code)
	require.Contains(t, w.Body.String(), retryDelta)
	require.NotContains(t, w.Body.String(), "sk-upstream")
	rows := drainLogs(t, p, logs)
	require.Len(t, rows, 2)
	p.sched.FlushRules()
	events := testHealthSink.throttles()
	require.Len(t, events, 1)
	require.Contains(t, events[0].message, "transport-Bearer-[redacted]-")
	require.Len(t, events[0].message, 500)
	for _, row := range rows {
		require.NotNil(t, row.ErrorMessage)
		require.Equal(t, events[0].message, *row.ErrorMessage)
	}
}

func TestStaticFailureProjectionDiagnosticOnce(t *testing.T) {
	// The key is a substring of the replacement. Its closing bracket may be clipped at 500.
	const key = "redacted"
	for _, n := range []int{490, 491} {
		t.Run(fmt.Sprint(n), func(t *testing.T) {
			testHealthSink.reset()
			pad := strings.Repeat("X", n)
			raw := `{"error":{"message":"` + pad + key + `"}}`
			payload := sseData("error", raw)
			up, script := newPreDeliveryUpstream(t, "/v1/responses", preDeliveryReply{503, raw},
				preDeliveryReply{200, payload}, preDeliveryReply{200, sseData("response.output_text.delta", retryDelta) + payload})
			tpl := preDeliveryNativeTemplate(up.URL, 1)
			acc := contAcc(1, tpl, key, up.URL)
			logs, attempts := &captureLogStore{}, &captureAttemptSink{}
			p := newPatchProxy(t, tpl, map[int64][]*domain.Account{10: {acc}}, nil, logs, "", nil)
			p.SetAttemptLogs(attempts)
			warn := newRejectWarnFixture(t)
			warn.attach(p)
			for _, status := range []int{502, 502, 200} {
				require.Equal(t, status, postResponsesStream(t, p).Code)
			}
			require.Equal(t, []string{"Bearer redacted", "Bearer redacted", "Bearer redacted"}, script.authList())
			rows := drainLogs(t, p, logs)
			p.sched.FlushRules()
			events := testHealthSink.throttles()
			require.Len(t, events, 3)
			require.Len(t, rows, 4)
			hops := attempts.snapshot()
			require.Len(t, hops, 2)
			full := pad + "[redacted]"
			want := full[:500]
			for _, event := range events {
				require.Equal(t, want, event.message)
			}
			for _, row := range rows {
				require.NotNil(t, row.ErrorMessage)
				require.Equal(t, want, *row.ErrorMessage)
			}
			for _, row := range hops {
				require.NotNil(t, row.ErrorMessage)
				require.Equal(t, want, *row.ErrorMessage)
			}
			records := warn.records(t)
			require.NotEmpty(t, records)
			require.Equal(t, "upstream connection failure", records[0]["msg"])
			require.Equal(t, full, records[0]["error"])
		})
	}
}

// The 37-rune note leaves nine characters after a 454-rune prefix. Keep the
// marker whole or omit it; never redact matching text in the generated note.
func TestStaticFailureProjectionDiagnosticEgress(t *testing.T) {
	const note = " (proxy_id=7 socks5://127.0.0.1:1080)"
	for _, tc := range []struct{ name, key, pad, beforeKey, wantTail string }{
		{"fits", "redacted", strings.Repeat("X", 453), "", "[redacted]"},
		{"overlap", "redacted", strings.Repeat("X", 454), "", ""},
		{"short", "red", strings.Repeat("X", 455), "", ""},
		{"multibyte", staticFirstKey, strings.Repeat("界", 454), "", ""},
		{"literal", staticFirstKey, strings.Repeat("X", 454), "[redacted text", "[redacted"},
		{"note_label", "proxy", strings.Repeat("X", 453), "", "[redacted]"},
		{"note_scheme", "socks5", strings.Repeat("X", 454), "", ""},
		{"note_port", "1080", strings.Repeat("X", 455), "", ""},
		{"key_only", "127.0.0.1", "", "", "[redacted]"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			payload := sseData("error", `{"type":"error","error":{"message":"`+tc.pad+tc.beforeKey+tc.key+`"}}`)
			up, script := newPreDeliveryUpstream(t, "/v1/responses", preDeliveryReply{200, payload})
			px := &domain.Proxy{ID: 7, Scheme: domain.ProxySchemeSOCKS5, Host: "127.0.0.1", Port: 1080, Enabled: true}
			f := newRetryFixtureWithProxy(t, up.Client().Transport, domain.CodexResponsesTransportHTTP, 1, px)
			f.clients = aiclient.NewFactory(up.Client(), aiclient.Config{UpstreamTimeout: f.cfg.UpstreamTimeout, UpstreamStreamTimeout: f.cfg.UpstreamStreamTimeout})
			acc := contAcc(1, preDeliveryNativeTemplate(up.URL, 1), tc.key, up.URL)
			acc.ProxyID, acc.Proxy = &px.ID, px
			f.accounts[0] = acc
			f.reload(t)
			pinPreDeliveryRoute(f.Proxy, 1)

			w := f.serve(contResponsesReq(retryRequest))
			row := f.drain(t, 1, 0)
			require.Equal(t, []string{"Bearer " + tc.key}, script.authList())
			require.Equal(t, 502, w.Code)
			require.JSONEq(t, `{"error":{"type":"upstream_error","message":"Upstream request failed"}}`, w.Body.String())
			f.sched.FlushRules()
			events := f.health.throttles()
			require.Len(t, events, 1)
			attempt := f.attempts.snapshot()[0]
			require.NotNil(t, attempt.ErrorMessage)
			require.NotNil(t, row.ErrorMessage)
			for _, message := range []string{events[0].message, *attempt.ErrorMessage, *row.ErrorMessage} {
				require.LessOrEqual(t, len([]rune(message)), 500)
				require.True(t, strings.HasSuffix(message, note), "incomplete egress note: %q", strings.TrimPrefix(message, tc.pad))
				require.Equal(t, events[0].message, message)
			}
			require.Equal(t, tc.pad+tc.wantTail+note, events[0].message)
		})
	}
}

func TestStaticFailureProjectionQuota(t *testing.T) {
	const rejection = `{"error":{"code":"rate_limit_exceeded","type":"vendor-sk-upstream","message":"busy"}}`
	pass := domain.Rule{Name: "pass-429", Enabled: true, Priority: 1, When: domain.RuleWhen{Kind: new("429")}}
	for _, tc := range []struct {
		name  string
		reply preDeliveryReply
	}{
		{"SSE", preDeliveryReply{200, sseData("error", rejection)}},
		{"HTTP", preDeliveryReply{429, rejection}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			up, script := newPreDeliveryUpstream(t, "/v1/responses", tc.reply)
			p := newTestProxyRules(t, up.URL, domain.FormatOpenAIResponses, pass)
			w := postResponsesStream(t, p)
			require.Equal(t, []string{"Bearer sk-upstream"}, script.authList())
			require.Equal(t, 429, w.Code)
			require.Equal(t, "1", w.Header().Get("Retry-After"))
			if tc.reply.status == 429 {
				require.Equal(t, rejection, w.Body.String(), "真实 HTTP 拒绝原样透传")
			} else {
				require.JSONEq(t, `{"error":{"type":"vendor-[redacted]","message":"busy"}}`, w.Body.String())
			}
		})
	}

	t.Run("type_only_status", func(t *testing.T) {
		// The type doubles as the fixture key. Redacting the cause before classification would lose its status.
		testHealthSink.reset()
		up, _ := newPreDeliveryUpstream(t, "/v1/responses", preDeliveryReply{200, typOnlyExhaustionFrame})
		tpl := preDeliveryNativeTemplate(up.URL, 1)
		acc := contAcc(1, tpl, "usage_limit_reached", up.URL)
		p := newPatchProxy(t, tpl, map[int64][]*domain.Account{10: {acc}}, nil, nil, "", nil)
		require.Equal(t, 429, postResponsesStream(t, p).Code)
		p.sched.FlushRules()
		events := testHealthSink.throttles()
		require.Len(t, events, 1)
		require.Equal(t, 429, *events[0].status)
	})
}

func TestStaticFailureProjectionPayloadIdentity(t *testing.T) {
	pe := &sserelay.PayloadError{Type: "usage_limit_reached", Code: "busy", Message: "busy " + staticFirstKey}
	wrapped := fmt.Errorf("reader: %w", pe)
	require.Same(t, wrapped, redactStreamPayload(wrapped, staticFirstKey))
	require.Same(t, pe, redactStreamPayload(pe, ""))
	require.Same(t, pe, redactStreamPayload(pe, staticNextKey))
	projected := redactStreamPayload(pe, staticFirstKey)
	require.Equal(t, "busy "+staticFirstKey, pe.Message)
	require.Equal(t, &sserelay.PayloadError{Type: "usage_limit_reached", Code: "busy", Message: "busy [redacted]"}, projected)
}

func TestStaticFailureProjectionOtherStreams(t *testing.T) {
	for _, tc := range []struct {
		format            domain.RequestFormat
		path, body, frame string
	}{
		{domain.FormatOpenAIChat, "/v1/chat/completions", `{"model":"gpt-4o","messages":[],"stream":true}`, chatNormalFrame},
		{domain.FormatAnthropic, "/v1/messages", `{"model":"gpt-4o","messages":[],"stream":true,"max_tokens":16}`, sseData("message_start", `{"type":"message_start"}`)},
		{domain.FormatGemini, "/v1beta/models/gpt-4o:streamGenerateContent", geminiBody, sseData("", geminiNativeFrames[0])},
	} {
		t.Run(string(tc.format), func(t *testing.T) {
			testHealthSink.reset()
			failure := sseData("error", `{"type":"error","error":{"message":"rejected sk-upstream"}}`)
			up, script := newPreDeliveryUpstream(t, tc.path, preDeliveryReply{200, tc.frame + failure})
			logs := &captureLogStore{}
			p := newTestProxyFormatLogs(t, up.URL, tc.format, logs)
			w := postViaRouter(p, tc.path, map[string]string{"Authorization": "Bearer ck-1"}, []byte(tc.body))
			rows := drainLogs(t, p, logs)
			require.Equal(t, 1, script.attempts())
			require.Equal(t, 200, w.Code)
			require.NotContains(t, w.Body.String(), "sk-upstream")
			require.Contains(t, w.Body.String(), "rejected [redacted]")
			p.sched.FlushRules()
			events := testHealthSink.throttles()
			require.Len(t, events, 1)
			require.Equal(t, "rejected [redacted]", events[0].message)
			require.Len(t, rows, 2)
			for _, row := range rows {
				require.NotNil(t, row.ErrorMessage)
				require.Equal(t, events[0].message, *row.ErrorMessage)
			}
		})
	}
}

// TestRequestPatchHelpersNoConfigZeroAllocs 无配置零成本（spec A5/§7.1）：
// headerDecorator 返回 nil、bodyPatch 返回原切片，全部 0 分配；有配置时每 attempt
// 至多 1 枚闭包（bodyPatch 无 patch 键时也不分配）。
func TestRequestPatchHelpersNoConfigZeroAllocs(t *testing.T) {
	plain := selectionForPatchTest()
	body := []byte(`{"model":"gpt-4o","messages":[]}`)
	allocs := testing.AllocsPerRun(100, func() {
		if dec := headerDecorator(plain, patchKeyChat, "sk-x"); dec != nil {
			t.Fatalf("无配置 headerDecorator 必须返回 nil")
		}
		got := (&Proxy{}).bodyPatch(plain, patchKeyChat, body)
		if &got[0] != &body[0] {
			t.Fatalf("无配置 bodyPatch 必须返回原 slice")
		}
	})
	require.Zero(t, allocs, "无配置热路径必须零分配（闭包/切片/解析都不许有）")

	configured := selectionForPatchTest()
	configured.Upstream = &domain.TemplateUpstream{Patch: &domain.RequestPatch{
		Headers: map[string]string{"X-A": "1"},
		Formats: map[domain.UpstreamPathKey]domain.FormatPatch{
			domain.UpstreamPathChat: {Headers: map[string]string{"X-B": "2"}},
		},
	}}
	// 只量**我们自己的**构造开销（闭包）：apply 阶段的 Header.Set 分配属
	// net/http/textproto 既有语义（任何写头都会分配新值 slice），不计入本预算。
	var sinkDec func(*http.Request)
	allocs = testing.AllocsPerRun(100, func() {
		sinkDec = headerDecorator(configured, patchKeyChat, "sk-x")
		if sinkDec == nil {
			t.Fatalf("有配置必须返回非 nil 闭包")
		}
	})
	require.LessOrEqual(t, allocs, 1.0, "有配置但无占位符：每 attempt ≤1 个闭包分配")
	require.NotNil(t, sinkDec)

	// bodyPatch 在配置存在但该格式层为空时同样零分配（只做一次 map 查）。
	configured.Upstream.Patch.Formats = nil
	allocs = testing.AllocsPerRun(100, func() {
		got := (&Proxy{}).bodyPatch(configured, patchKeyChat, body)
		if &got[0] != &body[0] {
			t.Fatalf("该格式无 patch 键 ⇒ 原 slice")
		}
	})
	require.Zero(t, allocs, "配置存在但本格式无 body patch ⇒ 零分配")
}

// selectionForPatchTest 无上游配置的 Selection（零值 + 类型，供 helper 判定用）。
func selectionForPatchTest() *api.Selection {
	return &api.Selection{CredentialType: credential.TypeCustom, UpstreamKey: "sk-x"}
}

// forcedEscapeDecorator 是 forced-escape sink：赋给包级变量 ⇒ 闭包必然逃逸到堆，
// 与「装饰器交给 aiclient 出站调用」的真实形态同口径（P5 评审 oracle M1）。
var forcedEscapeDecorator func(*http.Request)

// TestRequestPatchForcedEscapeOneAlloc 是 spec §7.1/§11.17 分配验收的**生产口径**
// 门禁：原始 BenchmarkRequestPatchConfiguredHeader 的 +1 alloc/+48B 是「闭包构造
// 从 proxy（内联进微基准循环 ⇒ 栈分配）搬进 domain 跨包函数（超内联预算 ⇒ 逃逸）」
// 的内联边界 artifact，不是生产回归。生产形态下闭包交给出站调用必然逃逸，BASE 与
// P5 都恰好 1 alloc、无配置都 0 alloc。把口径钉成硬断言，未来 bench 数值漂移不会
// 被误判为回归（也不许有人为复现 bench 把构造复制回 proxy——那破坏单一实现）。
func TestRequestPatchForcedEscapeOneAlloc(t *testing.T) {
	configured := benchPatchSelection(true)
	allocs := testing.AllocsPerRun(100, func() {
		forcedEscapeDecorator = headerDecorator(configured, patchKeyChat, "sk-bench")
	})
	require.LessOrEqual(t, allocs, 1.0, "有配置 forced-escape（生产形态）：每 attempt ≤1 枚闭包")
	require.NotNil(t, forcedEscapeDecorator)

	plain := benchPatchSelection(false)
	allocs = testing.AllocsPerRun(100, func() {
		forcedEscapeDecorator = headerDecorator(plain, patchKeyChat, "sk-bench")
	})
	require.Zero(t, allocs, "无配置 forced-escape：0 分配（aiclient 快路径）")
	require.Nil(t, forcedEscapeDecorator)
}

type interruptWriter struct{ frameFailWriter }

func (*interruptWriter) Write([]byte) (int, error) {
	return 0, &sserelay.PayloadError{Type: "server_error", Message: "invalid key sk-upstream"}
}

func TestRequestPatchStreamAbortWarnRedacted(t *testing.T) {
	for _, mode := range []string{"write", "cancel"} {
		t.Run(mode, func(t *testing.T) {
			delta := sseData("", retryDelta)
			f, sends := boundaryHTTP(t, "codex", delta)
			warn := newRejectWarnFixture(t)
			warn.attach(f.Proxy)
			r := contResponsesReq(retryRequest)
			var w http.ResponseWriter = &interruptWriter{frameFailWriter{header: http.Header{}}}
			if mode == "cancel" {
				ctx, cancel := context.WithCancel(r.Context())
				defer cancel()
				r = r.WithContext(ctx)
				w = &deliveryCutWriter{frameFailWriter: frameFailWriter{header: http.Header{}}, cut: -1, cancel: cancel}
			}
			AIRouter(f.Proxy).ServeHTTP(w, r)
			us, es := drainSurface(t, f.Proxy, &f.logs, &f.errs)
			f.requireReleased(t)
			require.Equal(t, 1, sends.attempts())
			require.Len(t, es, 1)
			require.Equal(t, domain.ErrAbort, es[0].ErrorType)
			records := warn.records(t)
			if mode == "cancel" {
				require.Empty(t, records)
				require.Len(t, us, 1)
				requireStreamObservation(t, es[0], 1, len(delta), new(false))
				return
			}
			require.Empty(t, us)
			require.Len(t, records, 1)
			rec := records[0]
			require.Equal(t, "stream interrupted", rec["msg"])
			require.Equal(t, "warn", rec["level"])
			require.Len(t, rec, 6, "logger metadata, request ID and signals only")
			require.Equal(t, es[0].RequestID, rec["request_id"])
			require.Equal(t, []any{"downstream_io_error"}, rec["signals"])
			require.NotContains(t, fmt.Sprint(rec), "sk-upstream")
			require.NotContains(t, fmt.Sprint(rec), "invalid key")
			requireStreamObservation(t, es[0], 4, 0, new(false))
		})
	}
}

// TestRequestPatchAcceptEncodingRuntimeSkipOwnGate 运行期跳过 Accept-Encoding 的
// **独立承重门**（P3 评审 momus Minor-1）：不经 aiclient 装饰之后的 Del，直接调用
// headerDecorator，断言装饰器自身不会把脏库的 AE 写进出站 Header。否则 M4 变异
// （删掉 case "Accept-Encoding" 的 continue）会被 Del 掩盖而假绿。
func TestRequestPatchAcceptEncodingRuntimeSkipOwnGate(t *testing.T) {
	newReq := func() *http.Request {
		return httptest.NewRequest(http.MethodPost, "http://upstream.example/v1/chat/completions", nil)
	}
	decFor := func(t *testing.T, patch *domain.RequestPatch) func(*http.Request) {
		t.Helper()
		sel := selectionForPatchTest()
		sel.Upstream = &domain.TemplateUpstream{Patch: patch}
		dec := headerDecorator(sel, patchKeyChat, "sk-x")
		require.NotNil(t, dec, "有头配置必须返回装饰器（nil 则本门空转）")
		return dec
	}

	t.Run("dirty_ae_never_applied", func(t *testing.T) {
		// 脏库值：保存期本应 400（非空 AE 硬拒），这里手工构造模拟手工改库。
		dec := decFor(t, &domain.RequestPatch{Headers: map[string]string{"Accept-Encoding": "gzip"}})
		req := newReq()
		dec(req)
		_, hasAE := req.Header["Accept-Encoding"]
		require.False(t, hasAE, "装饰器自身不得写 Accept-Encoding（不能靠 aiclient 装饰后的 Del 掩盖）")
		require.Empty(t, req.Header.Get("Accept-Encoding"))
		for name := range req.Header {
			require.NotEqual(t, "Accept-Encoding", http.CanonicalHeaderKey(name), "大小写变体同样不得出现")
		}
	})

	t.Run("legal_applied_ae_skipped", func(t *testing.T) {
		dec := decFor(t, &domain.RequestPatch{
			Headers: map[string]string{"Accept-Encoding": "gzip", "X-Global": "applied"},
			Formats: map[domain.UpstreamPathKey]domain.FormatPatch{
				domain.UpstreamPathChat: {Headers: map[string]string{"Accept-Encoding": "br", "X-Format": "applied"}},
			},
		})
		req := newReq()
		dec(req)
		require.Equal(t, "applied", req.Header.Get("X-Global"), "合法头正常应用（全局层）")
		require.Equal(t, "applied", req.Header.Get("X-Format"), "合法头正常应用（格式层）")
		_, hasAE := req.Header["Accept-Encoding"]
		require.False(t, hasAE, "合法头应用的同时 Accept-Encoding 仍被跳过")
	})
}

// TestRequestPatchDualKeyFailoverRedaction D1「一行只含本 attempt key」的最强反例
// （P3 评审 momus Minor-2）：failover 两个 attempt 分别回显**不同**账号 key
// （sk-first → 429 换号 → sk-second 400 终态）：
//   - err_logs 只落最终 attempt 的消息 ⇒ 不含任一 key、含 [redacted]；
//   - attempt_logs 每次尝试一行、各自只用本行 attempt key 脱敏 ⇒ 两行均无原 key，
//     且每行只含本行那次回显的脱敏结果（不混入另一 attempt 的 key）；
//   - 客户端 4xx 原文面不脱敏（spec §8 明示），含最后 attempt key。
func TestRequestPatchDualKeyFailoverRedaction(t *testing.T) {
	const firstKey, secondKey = "sk-first", "sk-second"
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		echo := r.Header.Get("X-Vendor-Key")
		w.Header().Set("Content-Type", "application/json")
		if echo == firstKey {
			w.WriteHeader(http.StatusTooManyRequests) // 可 failover：换号
		} else {
			w.WriteHeader(http.StatusBadRequest) // 确定性 4xx：终态（seed-4xx-400 全透）
		}
		_, _ = fmt.Fprintf(w, `{"error":{"message":"invalid key %s"}}`, echo)
	}))
	t.Cleanup(up.Close)

	tpl := customPatchTpl(t, 1, up.URL, []domain.RequestFormat{domain.FormatOpenAIChat},
		`{"headers":{"Authorization":"Bearer {api_key}","X-Vendor-Key":"{api_key}"}}`)
	accs := map[int64][]*domain.Account{10: {
		{ID: 1, TemplateID: tpl.ID, Template: tpl, UpstreamKey: firstKey, Enabled: true, LifecycleRevision: 1, IdentityRevision: 1, FailureEpoch: 1, MaxConcurrency: 8},
		{ID: 2, TemplateID: tpl.ID, Template: tpl, UpstreamKey: secondKey, Enabled: true, LifecycleRevision: 1, IdentityRevision: 1, FailureEpoch: 1, MaxConcurrency: 8},
	}}
	store := &captureLogStore{}
	sink := &captureAttemptSink{}
	p := newPatchProxy(t, tpl, accs, nil, store, "", nil)
	p.SetAttemptLogs(sink)

	rec := postViaRouter(p, "/v1/chat/completions", map[string]string{"Authorization": "Bearer ck-1"},
		[]byte(`{"model":"gpt-4o","messages":[]}`))
	require.Equal(t, http.StatusBadRequest, rec.Code, "第二次 attempt 的 400 是终态：%s", rec.Body.String())
	require.Contains(t, rec.Body.String(), secondKey, "客户端 4xx 原文面不脱敏（spec §8），且来自最后一次 attempt")
	require.NotContains(t, rec.Body.String(), firstKey, "客户端只看到最后一次 attempt 的上游原文")

	require.NoError(t, p.rec.Close(context.Background()))
	require.NoError(t, p.errlog.Close(context.Background()))

	var errRows []*domain.UsageLog
	for _, row := range logRows(store) {
		if row.ErrorType != domain.ErrNone {
			errRows = append(errRows, row)
		}
	}
	require.Len(t, errRows, 1, "err_logs 只落最终 attempt 一条（中间 429 不落库）")
	require.NotNil(t, errRows[0].ErrorMessage)
	require.NotContains(t, *errRows[0].ErrorMessage, firstKey, "err_logs 不得出现任一 attempt key")
	require.NotContains(t, *errRows[0].ErrorMessage, secondKey, "err_logs 不得出现任一 attempt key")
	require.Contains(t, *errRows[0].ErrorMessage, redactedPatchKey, "终态行脱敏为固定文本")

	attemptRows := sink.snapshot()
	require.Len(t, attemptRows, 2, "两次 failover attempt 各一行 attempt_logs")
	for i, row := range attemptRows {
		require.NotNil(t, row.ErrorMessage, "第 %d 行必须有上游回显文本", i)
		require.NotContains(t, *row.ErrorMessage, firstKey, "第 %d 行不得出现任一 attempt key", i)
		require.NotContains(t, *row.ErrorMessage, secondKey, "第 %d 行不得出现任一 attempt key", i)
		require.Contains(t, *row.ErrorMessage, redactedPatchKey, "第 %d 行必须含 [redacted]", i)
		require.Equal(t, 1, strings.Count(*row.ErrorMessage, redactedPatchKey), "第 %d 行只含本行 attempt key 的脱敏", i)
	}
	require.Equal(t, int16(1), attemptRows[0].Ordinal)
	require.Equal(t, int16(2), attemptRows[1].Ordinal)
	require.Equal(t, int64(1), attemptRows[0].AccountID)
	require.Equal(t, int64(2), attemptRows[1].AccountID)
}
