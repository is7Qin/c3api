// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package proxy

// `response.incomplete` 的**计费与收尾**门禁（spec backlog-behavior-fixes S2 /
// A3 + A4）。
//
// 事实：`response.incomplete`（max_output_tokens / content_filter 截断）是客户端
// 侧**合法的一轮**，它带的 `response.usage` 是那一轮**唯一**的用量。修复前：
//   - 记账侧（REST `caller_responses` 只看 `Completed`；WS 轮只把 `completed` 当
//     轮终态）⇒ 截断轮要么 token 计 0、要么整轮落 RoundAborted 失败行；
//   - 转换侧（chat / mess 客户端的两份字面量 switch）⇒ 截断轮拿不到任何终止帧。
//
// 本文件按车道各钉一条，并明确**反向**边界：`response.failed` 虽然也带
// `response.usage`，但**不**按正常用量计费（失败轮走错误行）。

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/billing"
	"github.com/is7qin/c3api/internal/credential"
	"github.com/is7qin/c3api/internal/domain"
)

// respTermIncompleteUsage / respTermFailedUsage 带 usage 的两个终态帧（截断轮 =
// 正常用量；失败轮的 usage 是**不该计费**的那份）。
const (
	respTermIncompleteUsage = `{"type":"response.incomplete","response":{"id":"resp_t","object":"response","status":"incomplete","incomplete_details":{"reason":"max_output_tokens"},"usage":{"input_tokens":7,"output_tokens":3,"total_tokens":10}}}`
	respTermFailedUsage     = `{"type":"response.failed","response":{"id":"resp_t","object":"response","status":"failed","error":{"code":"server_error","message":"boom"},"usage":{"input_tokens":7,"output_tokens":3,"total_tokens":10}}}`
)

// roundWireIncomplete 一轮的**截断**终态帧（与 roundWireCompleted 同形，只是
// type/status/incomplete_details 换掉——usage 分量口径完全一致）。
func roundWireIncomplete(id string, it, ot int64) []byte {
	return []byte(`{"type":"response.incomplete","response":{"id":"` + id +
		`","status":"incomplete","incomplete_details":{"reason":"max_output_tokens"},` +
		`"usage":{"input_tokens":` + itoa(it) + `,"output_tokens":` + itoa(ot) +
		`,"total_tokens":` + itoa(it+ot) + `}}}`)
}

// roundWireFailedWithUsage 失败终态帧：**带** usage（上游把失败前的产出照抄进去），
// 但它不是可计费用量。
func roundWireFailedWithUsage(id string, it, ot int64) []byte {
	return []byte(`{"type":"response.failed","response":{"id":"` + id +
		`","status":"failed","error":{"code":"server_error","message":"boom"},` +
		`"usage":{"input_tokens":` + itoa(it) + `,"output_tokens":` + itoa(ot) +
		`,"total_tokens":` + itoa(it+ot) + `}}}`)
}

// itoa 小整数直转（避免为本文件的固定夹具引 strconv 噪音）。
func itoa(v int64) string {
	if v == 0 {
		return "0"
	}
	var b [20]byte
	i := len(b)
	for v > 0 {
		i--
		b[i] = byte('0' + v%10)
		v /= 10
	}
	return string(b[i:])
}

// newResponsesBillingProxy 计费全开的 `/v1/responses`（API key 账号 → 原生透传
// 车道）代理：A3-REST 的观测面是 usage 行的 token 与 cost。
func newResponsesBillingProxy(t *testing.T, upstream string, logs *captureLogStore) *Proxy {
	t.Helper()
	tpl := &domain.Template{
		ID: 1, Name: "t", BaseURL: upstream,
		CredentialType:   credential.TypeAPIKey,
		SupportedFormats: []domain.RequestFormat{domain.FormatOpenAIResponses}, Models: []string{"gpt-4o"},
	}
	return newTestProxyTplTimeoutLogs(t, tpl, 1, true, 30*time.Second, logs, &BillingHooks{
		Resolver: &fakePriceLookup{
			entries:  map[string]*domain.PriceEntry{"gpt-4o": proxyPricingEntry()},
			variants: map[string][]*domain.PriceVariant{"gpt-4o": proxyPricingVariants()},
		},
		Balances: billing.NewBalances(fakeBalanceLoader{m: map[int64]int64{}}, nil),
	})
}

// runResponsesStream 走真实 `/v1/responses` HTTP 面（流式），排空两个异步落库面
// 后返回响应记录器与（按行指针去重的）usage 行。
func runResponsesStream(t *testing.T, upstream string) (*httptest.ResponseRecorder, []*domain.UsageLog) {
	t.Helper()
	store := &captureLogStore{}
	p := newResponsesBillingProxy(t, upstream, store)
	req := httptest.NewRequest(http.MethodPost, "/v1/responses",
		strings.NewReader(`{"model":"gpt-4o","input":"hi","stream":true}`))
	req.Header.Set("Authorization", "Bearer ck-1")
	rec := httptest.NewRecorder()
	p.HandleResponses(rec, req)
	require.NoError(t, p.rec.Close(t.Context()))
	require.NoError(t, p.errlog.Close(t.Context()))
	return rec, uniqueRows(t, logRows(store))
}

// A3-REST：`response.incomplete` 帧的 usage 必须落账（token 与 cost 都非零）。
func TestResponsesRESTIncompleteFrameIsBilled(t *testing.T) {
	up := fakeResponsesRawStream(t, http.StatusOK,
		sseData("response.created", respTermCreated)+
			sseData("response.output_text.delta", respTermDelta)+
			sseData("response.incomplete", respTermIncompleteUsage))
	rec, rows := runResponsesStream(t, up.URL)

	require.Equal(t, http.StatusOK, rec.Code)
	require.Contains(t, rec.Body.String(), `"type":"response.incomplete"`, "终态帧照常透传")
	require.Len(t, rows, 1, "一轮一行；rows=%+v", rows)
	row := rows[0]
	require.Equal(t, domain.ErrNone, row.ErrorType, "截断轮是正常轮（不是失败轮）")
	require.Equal(t, int64(7), row.InputTokens, "截断帧 usage 的输入照记")
	require.Equal(t, int64(3), row.OutputTokens)
	require.Equal(t, int64(10), row.TotalTokens)
	require.Positive(t, row.Cost, "截断轮必须计费（修复前 usage gate 只认 completed ⇒ 计 0）")
}

// A3-REST 反向：`response.failed` 也带 `response.usage`，但**不**按正常用量计费。
// 帧照常透传、轮次归属不变（交付语义冻结），差别只在 token/cost 全 0。
func TestResponsesRESTFailedFrameUsageIsNotBilled(t *testing.T) {
	up := fakeResponsesRawStream(t, http.StatusOK,
		sseData("response.created", respTermCreated)+
			sseData("response.failed", respTermFailedUsage))
	rec, rows := runResponsesStream(t, up.URL)

	require.Equal(t, http.StatusOK, rec.Code)
	require.Contains(t, rec.Body.String(), `"type":"response.failed"`)
	require.Len(t, rows, 1)
	require.Zero(t, rows[0].InputTokens, "failed 帧的 usage 不得按正常用量计费")
	require.Zero(t, rows[0].OutputTokens)
	require.Zero(t, rows[0].TotalTokens)
	require.Zero(t, rows[0].Cost)
}

// A3-WS：`response.incomplete` 是**轮终态** ⇒ 当场结算该轮（含 token），
// 连接收尾不再补一条 RoundAborted 失败行。
func TestRoundIncompleteFrameSettlesWithUsage(t *testing.T) {
	ft := &fakeTransport{readQueue: []fakeRead{
		roundText(roundWireCreated("rsp_1")),
		roundText(roundWireIncomplete("rsp_1", 7, 3)),
		roundCloseNormal(),
	}}
	env, c, _ := newRoundBillingEnv(t, ft, []byte(`{"type":"response.create","model":"gpt-4o","input":"hi"}`), "")
	_ = readResponsesWSFrame(t, c)
	_ = readResponsesWSFrame(t, c)
	readResponsesWSClose(t, c, websocket.StatusNormalClosure)
	require.True(t, (<-env.out).handled)
	usageRows, errRows := env.drain(t)

	require.Len(t, usageRows, 1, "终态轮恰一行（修复前：RoundAborted 失败行 + token 全丢）；rows=%+v",
		roundRequestIDs(usageRows))
	require.Empty(t, errRows, "截断轮不是错误行")
	row := usageRows[0]
	require.Equal(t, domain.ErrNone, row.ErrorType)
	require.Equal(t, int64(7), row.InputTokens)
	require.Equal(t, int64(3), row.OutputTokens)
	require.Equal(t, int64(10), row.TotalTokens)
	require.Positive(t, row.Cost, "截断轮必须计费")
	require.Positive(t, roundQuotaSum(env.quota), "有成本就有额度回写")
}

// A3-WS：同一轮第二个终态帧（含第二个 incomplete）⇒ 只结算一次 + 恰好一次 Warn，
// 文案已从 "completed" 改为 "terminal"（口径含 incomplete）。
func TestRoundDuplicateIncompleteSettlesOnceWithOneWarn(t *testing.T) {
	logOut := filepath.Join(t.TempDir(), "warn.log")
	incomplete := roundWireIncomplete("rsp_1", 1, 1)
	ft := &fakeTransport{readQueue: []fakeRead{
		roundText(roundWireCreated("rsp_1")),
		roundText(incomplete),
		roundText(incomplete),
		roundCloseNormal(),
	}}
	env, c, _ := newRoundBillingEnv(t, ft, []byte(`{"type":"response.create","model":"gpt-4o","input":"hi"}`), logOut)
	for range 3 {
		_ = readResponsesWSFrame(t, c) // 三帧全部照常透传（fidelity 不因记账改变）
	}
	readResponsesWSClose(t, c, websocket.StatusNormalClosure)
	require.True(t, (<-env.out).handled)
	usageRows, errRows := env.drain(t)

	require.Len(t, usageRows, 1, "同一轮只结算一次；rows=%+v", roundRequestIDs(usageRows))
	require.Empty(t, errRows)
	require.Equal(t, int64(1), usageRows[0].InputTokens)
	logBytes, rerr := os.ReadFile(logOut)
	require.NoError(t, rerr)
	logData := string(logBytes)
	require.Equal(t, 1, strings.Count(logData, "responses round duplicate terminal frame"),
		"重复终态帧投递一次 Warn（warn=%s）", logData)
}

// A3-WS 反向：`response.failed` 不是轮终态 ⇒ 保持 RoundAborted（语义未变），
// 且帧里的 usage **不**入账。
func TestRoundFailedFrameUsageIsNotBilled(t *testing.T) {
	ft := &fakeTransport{readQueue: []fakeRead{
		roundText(roundWireCreated("rsp_1")),
		roundText(roundWireFailedWithUsage("rsp_1", 7, 3)),
		roundCloseNormal(),
	}}
	env, c, _ := newRoundBillingEnv(t, ft, []byte(`{"type":"response.create","model":"gpt-4o","input":"hi"}`), "")
	_ = readResponsesWSFrame(t, c)
	_ = readResponsesWSFrame(t, c)
	readResponsesWSClose(t, c, websocket.StatusNormalClosure)
	require.True(t, (<-env.out).handled)
	usageRows, errRows := env.drain(t)

	require.Len(t, usageRows, 1, "本轮照旧收尾（RoundAborted 语义未变）；rows=%+v",
		roundRequestIDs(usageRows))
	row := usageRows[0]
	// 判据只钉**计费**这一半：failed 不是 usage 口径的终态 ⇒ 帧里的 usage 不入账。
	// 行本身的 error_type/err_logs 归因是**连接级**既有事实（S2 不动它：
	// `RoundAborted` 的 status/error_type 来自连接收尾分类，与本切片的 usage 门无关）。
	require.Zero(t, row.InputTokens, "failed 帧的 usage 不得按正常用量计费")
	require.Zero(t, row.OutputTokens)
	require.Zero(t, row.TotalTokens)
	require.Zero(t, row.Cost)
	require.Zero(t, row.CallCount)
	_ = errRows
}

// A4-wire（chat 客户端）：转换车道上游发 `response.incomplete` ⇒ 客户端收到
// **恰好一份**终止序列（finish_reason → usage-only → [DONE]）；其后的干净 EOF
// 不再补第二份（S1 的 FinishOnce 幂等门 + S2 的终态识别互锁）。
func TestConvertedRespIncompleteClosesChatClientOnce(t *testing.T) {
	srv := rawSSEUpstream(t,
		"event: response.created\ndata: "+respCreatedFrameForConvert+"\n\n",
		"event: response.output_text.delta\ndata: {\"type\":\"response.output_text.delta\",\"output_index\":0,\"content_index\":0,\"delta\":\"he\"}\n\n",
		"event: response.incomplete\ndata: "+respIncompleteConvertFrame+"\n\n",
	)
	store := &captureLogStore{}
	p := newConvertedTestProxyLogs(t, srv.URL, []domain.RequestFormat{domain.FormatOpenAIResponses},
		[]domain.ProtocolConvert{domain.ProtocolConvertChatToResp}, store, 30*time.Second)

	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(
		`{"model":"gpt-4o","messages":[{"role":"user","content":"hi"}],"stream":true}`))
	req.Header.Set("Authorization", "Bearer ck-1")
	rec := httptest.NewRecorder()
	p.HandleChat(rec, req)

	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	out := rec.Body.String()
	require.Contains(t, out, `"content":"he"`)
	require.Equal(t, 1, strings.Count(out, `"finish_reason":"length"`), "截断停因恰好一次：%q", out)
	require.Equal(t, 1, strings.Count(out, `"choices":[]`), "usage-only 帧恰好一次：%q", out)
	require.Contains(t, out, `"prompt_tokens":4`, "截断轮的 usage 必须给出：%q", out)
	require.Equal(t, 1, strings.Count(out, "data: [DONE]"), "EOF 不得补第二份终态：%q", out)
	require.True(t, strings.HasSuffix(out, "data: [DONE]\n\n"), "收尾就是 [DONE]：%q", out)
}

// A4-wire（mess 客户端）：同一条收尾路径 ⇒ message_delta（截断停因 + usage）+
// message_stop 各恰好一次，干净 EOF 不再补。
func TestConvertedRespIncompleteClosesMessClientOnce(t *testing.T) {
	srv := rawSSEUpstream(t,
		"event: response.created\ndata: "+respCreatedFrameForConvert+"\n\n",
		"event: response.output_text.delta\ndata: {\"type\":\"response.output_text.delta\",\"output_index\":0,\"content_index\":0,\"delta\":\"he\"}\n\n",
		"event: response.incomplete\ndata: "+respIncompleteConvertFrame+"\n\n",
	)
	store := &captureLogStore{}
	p := newConvertedTestProxyLogs(t, srv.URL, []domain.RequestFormat{domain.FormatOpenAIResponses},
		[]domain.ProtocolConvert{domain.ProtocolConvertMessToResp}, store, 30*time.Second)

	req := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(
		`{"model":"claude-sonnet-4-5","max_tokens":64,"messages":[{"role":"user","content":"hi"}],"stream":true}`))
	req.Header.Set("Authorization", "Bearer ck-1")
	rec := httptest.NewRecorder()
	p.HandleAnthropic(rec, req)

	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	out := rec.Body.String()
	require.Contains(t, out, `"text":"he"`)
	require.Equal(t, 1, strings.Count(out, "event: message_delta"), "message_delta 恰好一次：%q", out)
	require.Contains(t, out, `"stop_reason":"max_tokens"`, "截断停因走 Anthropic 词表：%q", out)
	require.Contains(t, out, `"input_tokens":4`, "截断轮的 usage 必须给出：%q", out)
	require.Equal(t, 1, strings.Count(out, "event: message_stop"), "message_stop 恰好一次：%q", out)
	require.True(t, strings.HasSuffix(out, `{"type":"message_stop"}`+"\n\n"), "收尾就是 message_stop：%q", out)
}

// 转换车道的两个 fixture（模型名要能被 wrap 改写，故带 model 字段）。
const (
	respCreatedFrameForConvert = `{"type":"response.created","response":{"id":"resp_c","status":"in_progress","model":"gpt-4o","created_at":1}}`
	// respIncompleteConvertFrame 无 cache 分量的截断帧（token 断言保持整数直读）。
	respIncompleteConvertFrame = `{"type":"response.incomplete","response":{"id":"resp_c","status":"incomplete","incomplete_details":{"reason":"max_output_tokens"},"usage":{"input_tokens":4,"output_tokens":2,"total_tokens":6}}}`
)
