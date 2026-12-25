// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package proxy

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/internal/rule"
	"github.com/is7qin/c3api/internal/scheduler"
	"github.com/is7qin/c3api/internal/sdkbridge"
)

// --- HTTP 入口 + codex WS 上游：流内账号级终止必须上报失效链（spec
// upstream-error-attribution 切片 A / §9 V1–V5） ---
//
// 生产现场（spec §0）：模板 15（siwc，codex 通道）客户端入站是 HTTP
// `openai-responses`、出站 transport = WS。SDK 的 WS→SSE 适配层把**流内** error
// 帧翻成 `*AccountDisabledError`（无 status 的 `subscription_sharing_user_not_eligible`
// 就是 `Kind: Ineligible`），但那个错误只经 Body 读出、**不**经过
// `StreamBodyPrepared` 的 translateError，SDK 的 Auth 回调也不覆盖 `sseView` 读
// 路径 ⇒ 判决静默丢失：`SetAccountFailed` 恒 0，账号被反复选中。
//
// 判据面 = 失效链上报次数（fakeFailureStore）+ err_logs 归因 + 健康事件。所有用例都
// 走**真 Proxy 入口**（AIRouter → HandleResponses）+ fake WS 上游，不 mock relay。

// codexWSIneligibleFrame 无 status 的资格类判死帧（形状 #5）：SDK 的 sseView 在
// load 期就把它翻成 `*AccountDisabledError{Kind: Ineligible}` 并结束 Body（零字节）。
const codexWSIneligibleFrame = `{"type":"error","error":{"type":"invalid_request_error",` +
	`"code":"subscription_sharing_user_not_eligible",` +
	`"message":"The ChatGPT user is not eligible for subscription sharing."}}`

// codexWSIneligible403Frame 带数字 status 的同码帧（形状 #14）：走
// businessHTTPError ⇒ 判死码命中 ⇒ 同样是 `*AccountDisabledError{StatusCode:403}`，
// 但 `statusOf` 反射读得到 StatusCode（err_logs 落 4xx，既有口径）。
const codexWSIneligible403Frame = `{"type":"error","status":403,` +
	`"error":{"type":"invalid_request_error",` +
	`"code":"subscription_sharing_user_not_eligible",` +
	`"message":"The ChatGPT user is not eligible for subscription sharing."}}`

// codexWSQuotaNoStatusFrame 无 status 的配额耗尽帧（形状 #1/#6）：配额族**不判死**
// （不进 SDK 的判死码表）⇒ 帧照原样成为 `event: error` SSE 字节，由 sserelay 的
// 流内载荷判定收成 `*sserelay.PayloadError` ⇒ 429 + 10m 下限。
const codexWSQuotaNoStatusFrame = `{"type":"error","error":{"type":"invalid_request_error",` +
	`"code":"subscription_sharing_usage_limit_exceeded","message":"` + inbandQuotaMsg + `"}}`

// codexWSContentDeltaFrame 真实业务内容帧（形状 #10 的「内容之后」前提：直连车道
// 的 holdPrelude 在首个 content 帧处放行已暂存的 created）。
const codexWSContentDeltaFrame = `{"type":"response.output_text.delta","delta":"hi"}`

// wsFatalProxy 构造 HTTP 入站 + codex WS 上游的测试代理并钉住单候选路由（fatal 不
// 换号，故只给一个账号：第二跳必然无候选）。
func wsFatalProxy(t *testing.T, upstream string, logs *captureLogStore) (*Proxy, *fakeFailureStore, *httptest.Server) {
	t.Helper()
	p, failures := newWSErrProxy(t, upstream, map[int64]*domain.AccountExt{10: codexPATExt(10, "pat-10")}, logs)
	pinWSRoute(p, 10)
	srv := httptest.NewServer(AIRouter(p))
	t.Cleanup(srv.Close)
	return p, failures, srv
}

// postStreamResponses 发一次流式 /v1/responses 并读完 body。
func postStreamResponses(t *testing.T, srv *httptest.Server) (*http.Response, []byte) {
	t.Helper()
	resp := postResponses(t, srv, `{"model":"gpt-4o","input":"hi","stream":true}`)
	body, err := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	require.NoError(t, err)
	return resp, body
}

// codexFatalRows 排空计费队列并等到 ≥n 条明细落袋。
//
// 为什么不用 `drainLogs`：codex fixture 的 errlog worker 是**已启动**的（20ms tick），
// 而 `ErrLogWorker.Close` 会等 loop 退出、loop 只认它自己的 ctx（这里由 t.Cleanup
// 取消）——在那个 ctx 还活着时 Close 会一直阻塞。既有 codex 用例（
// `TestCodexWSErrorFrameStreamIs429` / `TestStreamFailureExhaustionFace`）用的也是
// 「rec.Close + waitStoreLogs」这条路径。
func codexFatalRows(t *testing.T, p *Proxy, logs *captureLogStore, n int) []*domain.UsageLog {
	t.Helper()
	require.NoError(t, p.rec.Close(context.Background()), "Recorder 手动 flush")
	waitStoreLogs(t, logs, n)
	return storeRows(logs)
}

// TestStreamFatalIneligibleZeroContent（V1）：无 status 的资格类判死帧、**零内容**
// ⇒ 失效链恰一次（fatal 在 `sseView.load` 即结束 Body，close 码不参与形状前提）。
func TestStreamFatalIneligibleZeroContent(t *testing.T) {
	testHealthSink.reset()
	up, mock := newCodexWSScriptUpstream(t, codexWSIneligibleFrame)
	logs := &captureLogStore{}
	_, failures, srv := wsFatalProxy(t, up.URL, logs)

	resp, body := postStreamResponses(t, srv)
	require.Equal(t, http.StatusBadGateway, resp.StatusCode,
		"零内容判死 ⇒ 未提交流失败，客户端拿归一 502（不泄漏上游原文）；body=%q", body)
	require.NotContains(t, string(body), "subscription_sharing_user_not_eligible",
		"上游判死码不得进客户端 body（反模式 #7）；body=%q", body)

	calls, accountID, reason := failures.snapshot()
	require.Equal(t, 1, calls, "流内账号级终止必须上报失效链**恰一次**；reason=%q", reason)
	require.Equal(t, int64(10), accountID)
	require.Contains(t, reason, "subscription_sharing_user_not_eligible",
		"失效原因必须带上游判死码（AccountDisabledError.Detail）；reason=%q", reason)
	require.Equal(t, 1, mock.upgradesN(), "fatal 不换号：单候选只拨一次")
}

// TestStreamFatalIneligibleAfterContent（V2）：**内容之后**到达的资格类判死帧
// （形状 #10）⇒ 失效链恰一次（共享夹具无 Latch ⇒ 降级路径，不断言 FailAccountCAS）。
func TestStreamFatalIneligibleAfterContent(t *testing.T) {
	testHealthSink.reset()
	up, _ := newCodexWSScriptUpstream(t,
		`{"type":"response.created","response":{"id":"rsp_fatal_1","model":"gpt-4o"}}`,
		codexWSContentDeltaFrame,
		codexWSIneligibleFrame,
	)
	logs := &captureLogStore{}
	_, failures, srv := wsFatalProxy(t, up.URL, logs)

	resp, body := postStreamResponses(t, srv)
	require.Equal(t, http.StatusOK, resp.StatusCode, "已提交（内容已交付）⇒ 客户端 200；body=%q", body)
	require.Contains(t, string(body), `"delta":"hi"`, "真实内容必须已交付；body=%q", body)

	calls, accountID, reason := failures.snapshot()
	require.Equal(t, 1, calls, "内容之后的判死帧同样上报**恰一次**；reason=%q", reason)
	require.Equal(t, int64(10), accountID)
	require.Contains(t, reason, "subscription_sharing_user_not_eligible", "reason=%q", reason)
}

func TestStreamRejectFatal403AfterContent(t *testing.T) {
	resetUpstreamRejectGate()
	fx := newRejectWarnFixture(t)
	up, mock := newCodexWSScriptUpstream(t, codexWSContentDeltaFrame, codexWSIneligible403Frame)
	logs := &captureLogStore{}
	p, failures, srv := wsFatalProxy(t, up.URL, logs)
	fx.attach(p)
	resp, body := postStreamResponses(t, srv)
	require.Equal(t, http.StatusOK, resp.StatusCode)
	require.Contains(t, string(body), codexWSContentDeltaFrame)
	require.Len(t, mock.framesSnapshot(), 1)
	require.Equal(t, 1, recorderCalls(failures))
	row := inbandErrRowDedup(t, codexFatalRows(t, p, logs, 2))
	require.Equal(t, 403, row.StatusCode)
	require.Empty(t, fx.rejects(t))
}

// TestStreamFatalIneligibleWithStatus403（V3）：带 `status:403` 的资格类判死帧
// （形状 #14）⇒ 失效链恰一次 + err_logs 仍落 4xx（`statusOf` 反射读 StatusCode，
// 现状口径，本切片不改归因）。
//
// 两臂：① SDK 形状前提（`errors.As` 成立），② 真入口上报。① 走同一个 fake WS
// 上游的等二跳脚本（脚本不按次序消耗，两次升级都回同一帧）；它**只读 Body**、
// 不上报（证明形状来自 SDK、与 A1 无关）。
func TestStreamFatalIneligibleWithStatus403(t *testing.T) {
	testHealthSink.reset()
	up, mock := newCodexWSScriptUpstream(t, codexWSIneligible403Frame)
	logs := &captureLogStore{}
	p, failures, srv := wsFatalProxy(t, up.URL, logs)

	// ① SDK 形状前提：同一帧必须是 *AccountDisabledError{StatusCode:403, Kind:Ineligible}
	// （`errors.As` 断言在 `codex_responses_ws_test.go` 的
	// `requireCodexAccountIneligible403`——那是 proxy 侧允许 import codex-sdk 的白名单
	// 文件，sdkbridge 的边界门 TestSDKImportsOnlyInBridge 逐文件钉住）。
	readErr := codexStreamBodyReadError(t, p, codexPATExt(10, "pat-10"),
		[]byte(`{"model":"gpt-4o","input":"hi","stream":true}`))
	require.NotNil(t, readErr, "帧内判死在 Body 读期以错误结束（零字节）")
	requireCodexAccountIneligible403(t, readErr)
	require.True(t, sdkbridge.IsFatal(readErr), "A1 的判据（IsFatal = errors.As 四类 fatal）必须命中")
	require.Equal(t, 0, recorderCalls(failures), "① 只读 Body、不经过 A1 ⇒ 零上报（形状与上报互为独立事实）")

	// ② 真入口：同一上游形态经 HandleResponses ⇒ 恰一次上报 + err_logs 4xx。
	resp, body := postStreamResponses(t, srv)
	require.NotEqual(t, http.StatusOK, resp.StatusCode, "零内容判死 ⇒ 客户端必须看到失败；body=%q", body)
	require.Equal(t, 2, mock.upgradesN(), "① 一跳 + ② 一跳（fatal 不重试同一账号）")

	calls, accountID, reason := failures.snapshot()
	require.Equal(t, 1, calls, "带 status 的流内判死必须上报**恰一次**；reason=%q", reason)
	require.Equal(t, int64(10), accountID)
	require.Contains(t, reason, "subscription_sharing_user_not_eligible", "reason=%q", reason)

	rows := codexFatalRows(t, p, logs, 1)
	// 两行都是本次 attempt 的同一事实（fatal 分支的 attempt 行 + 耗尽行，
	// `writeFailoverExhausted` 的注释：「fatal/BPS 账号级的 4xx 会不重试直接走到
	// 耗尽」，两处必须给出同一个 error_type，否则同一 attempt 在 attempt_logs 与
	// err_logs 里自相矛盾）。断言**每一行**都是 4xx|403，而不是"恰一行"。
	var errs []*domain.UsageLog
	for _, r := range rows {
		if r.ErrorType != domain.ErrNone {
			errs = append(errs, r)
		}
	}
	require.NotEmpty(t, errs, "err_logs 必须有本次失败的明细行；rows=%+v", rows)
	for _, row := range errs {
		require.Equal(t, domain.Err4xx, row.ErrorType,
			"err_logs 仍落 4xx（statusOf 反射读 StatusCode=403，A1 只做上报不重排归因）")
		require.Equal(t, http.StatusForbidden, row.StatusCode)
	}
}

// 账号级 403 终止的是本账号而非整个请求。即使下一跳也可重试，耗尽时也只封最后一条边。
func TestStreamFatal4xxFoldCompletion(t *testing.T) {
	const unavailable = `{"type":"error","status":503,"error":{"type":"server_error","code":"unavailable","message":"synthetic"}}`
	for _, tc := range []struct {
		name, second, last string
		wire               int
	}{
		{"single", "", "4xx", http.StatusBadGateway},
		{"success", responsesWSCompletedFrame, "success", http.StatusOK},
		{"rate limited", wsErrFrame429, "429", http.StatusTooManyRequests},
		{"unavailable", unavailable, "5xx", http.StatusBadGateway},
	} {
		t.Run(tc.name, func(t *testing.T) {
			testHealthSink.reset()
			first, _ := newCodexWSScriptUpstream(t, codexWSIneligible403Frame)
			second, _ := newCodexWSScriptUpstream(t, tc.second)
			var calls atomic.Int32
			up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if calls.Add(1) == 1 {
					first.Config.Handler.ServeHTTP(w, r)
				} else {
					second.Config.Handler.ServeHTTP(w, r)
				}
			}))
			defer up.Close()
			ids := []int64{10}
			accounts := map[int64]*domain.AccountExt{10: codexPATExt(10, "first")}
			if tc.second != "" {
				ids = append(ids, 20)
				accounts[20] = codexPATExt(20, "second")
			}
			p, failures := newWSErrProxy(t, up.URL, accounts, &captureLogStore{})
			pinWSRoute(p, ids...)
			rec, tap := wireObserverHarness(t, p)
			srv := httptest.NewServer(AIRouter(p))
			defer srv.Close()
			resp, _ := postStreamResponses(t, srv)
			require.NoError(t, p.rec.Close(t.Context()))
			require.Equal(t, tc.wire, resp.StatusCode)
			require.EqualValues(t, len(ids), calls.Load())
			require.Equal(t, 1, recorderCalls(failures))
			require.Zero(t, rec.GlobalInflight())
			require.Zero(t, rejectedOf(NewDispatchObserverStats(p)))
			rows, observed := collectFlowRows(rec), tap.snapshot()
			require.Len(t, rows, len(ids))
			require.Len(t, observed, len(ids))
			require.Equal(t, "4xx", rows[0].Outcome)
			require.Equal(t, tc.last, rows[len(ids)-1].Outcome)
			for i, row := range rows {
				require.EqualValues(t, i+1, row.Ordinal)
				require.Equal(t, i == len(ids)-1, row.IsTerminal)
				require.Equal(t, observed[i].AccountID, row.AccountID)
				require.NoError(t, observed[i].Validate())
			}
			require.EqualValues(t, http.StatusForbidden, observed[0].HTTPStatus)
			require.True(t, observed[0].AccountFatal)
			require.False(t, observed[0].Terminal, "耗尽只在 fold 时提升末边")
			if len(ids) == 2 {
				require.NotEqual(t, rows[0].AccountID, rows[1].AccountID)
				require.Equal(t, &rows[0].AccountID, rows[1].PreviousAccountID)
				require.Equal(t, "4xx", rows[1].PreviousOutcome)
				require.Equal(t, tc.wire == http.StatusOK, observed[1].Terminal)
			}
		})
	}
}

// TestStreamFatalQuotaFrameNotReported（V4）：**无 status** 的 429 配额枚举帧
// （形状 #1/#6）⇒ 无 fatal 上报，仍 429 + 10m 下限（既有正确行为，回归钉住）。
//
// 下限断言有两层：规则事件携带 `CooldownFloor`（10m，唯一生产者是耗尽族判据）与
// 健康面读回 `StateRetryAfter` 且 `ExpiresAt-now ≥ 10m-5s`（下限真正生效）。
func TestStreamFatalQuotaFrameNotReported(t *testing.T) {
	testHealthSink.reset()
	hr := newHealthReadback(t)
	up, mock := newCodexWSScriptUpstream(t, codexWSQuotaNoStatusFrame)
	logs := &captureLogStore{}
	p, failures, srv := wsFatalProxy(t, up.URL, logs)

	resp, body := postStreamResponses(t, srv)
	require.Equal(t, http.StatusTooManyRequests, resp.StatusCode,
		"配额枚举帧 ⇒ 客户端 429（不是 502）；body=%q", body)
	require.Equal(t, 1, mock.upgradesN(), "单候选：只拨一次")

	require.Equal(t, 0, recorderCalls(failures),
		"配额/限流族不是账号级终止 ⇒ 不得上报失效链（否则账号被误杀）")

	rows := codexFatalRows(t, p, logs, 1)
	row := inbandErrRow(t, rows)
	require.Equal(t, domain.Err429, row.ErrorType, "归因 429（序 1 载荷码表）")
	require.Equal(t, http.StatusTooManyRequests, row.StatusCode)
	require.NotNil(t, row.ErrorMessage)
	require.Contains(t, *row.ErrorMessage, inbandQuotaMsg, "err_logs 必须含上游原文")

	p.sched.FlushRules()
	events := testHealthSink.eventsFor(10)
	require.Len(t, events, 1, "失败账号恰一条规则事件；events=%+v", events)
	require.Equal(t, rule.Kind429, events[0].kind, "健康 kind 与归因一致（429）")
	require.Equal(t, 10*time.Minute, events[0].floor,
		"耗尽族必须带 10m 相对冷却下限（普通限流码不带 ⇒ 30s 兜底）")

	states := hr.statesFor(t, 10)
	require.Len(t, states, 1, "失败账号必须有一条 health 记录")
	for _, st := range states {
		require.Equal(t, scheduler.StateRetryAfter, st, "seed-429 ⇒ RetryAfter 档（use_reset 缺失回落相对 TTL）")
	}
	var until time.Duration
	for key, e := range hr.h.View() {
		if key.AccountID != 10 {
			continue
		}
		if d := time.UnixMilli(e.ExpiresAt).Sub(time.Now()); d > until {
			until = d
		}
	}
	require.GreaterOrEqualf(t, until, 10*time.Minute-5*time.Second,
		"下限必须真正延长冷却（实际 %s）", until)
	require.Lessf(t, until, 15*time.Minute, "下限是 10m 常量而不是被别的档位放大（实际 %s）", until)
}

// TestStreamFatalNoReportOnClose1011Only（V5）：**只有 1011 关闭、无任何错误帧**
// （形状 #4/#9）⇒ 无 fatal 上报，截断语义逐字不变：
//   - 零内容（#4）⇒ 5xx + 10m 冷却（seed-5xx，StateOPEN）；
//   - 内容之后（#9）⇒ network + 无健康事件（`classifyTruncation(content=true)`
//     给 Kind 0，`streamFailureHealth` 返 nil —— 「已交付内容不罚账号」既有策略）。
func TestStreamFatalNoReportOnClose1011Only(t *testing.T) {
	t.Run("零内容 ⇒ 5xx + 10m（形状 #4）", func(t *testing.T) {
		testHealthSink.reset()
		hr := newHealthReadback(t)
		up, mock := newCodexWSCloseUpstream(t, 1011)
		logs := &captureLogStore{}
		p, failures, srv := wsFatalProxy(t, up.URL, logs)

		resp, body := postStreamResponses(t, srv)
		require.NotEqual(t, http.StatusOK, resp.StatusCode, "零内容截断 ⇒ 失败；body=%q", body)
		require.Equal(t, 1, mock.upgradesN(), "单候选：只拨一次")
		require.Equal(t, 0, recorderCalls(failures), "关闭码不是账号级终止 ⇒ 不上报失效链")

		rows := codexFatalRows(t, p, logs, 1)
		row := inbandErrRow(t, rows)
		require.Equal(t, domain.Err5xx, row.ErrorType, "未提交截断恒 5xx（零内容只有一档）")
		require.NotNil(t, row.ErrorMessage)
		require.Contains(t, *row.ErrorMessage, "ws close 1011",
			"关闭码只进文案（status ws-close-truth §3 D3）；got=%q", *row.ErrorMessage)

		p.sched.FlushRules()
		events := testHealthSink.eventsFor(10)
		require.Len(t, events, 1, "零内容截断必须冷却；events=%+v", events)
		require.Equal(t, rule.Kind5xx, events[0].kind, "健康 kind = 5xx（seed-5xx）")
		states := hr.statesFor(t, 10)
		require.Len(t, states, 1)
		for _, st := range states {
			require.Equal(t, scheduler.StateOPEN, st, "seed-5xx ⇒ open 10m")
		}
	})

	t.Run("内容之后 ⇒ network + 无健康事件（形状 #9）", func(t *testing.T) {
		testHealthSink.reset()
		hr := newHealthReadback(t)
		up, _ := newCodexWSCloseUpstream(t, 1011,
			`{"type":"response.created","response":{"id":"rsp_close_1","model":"gpt-4o"}}`,
			codexWSContentDeltaFrame,
		)
		logs := &captureLogStore{}
		p, failures, srv := wsFatalProxy(t, up.URL, logs)

		resp, body := postStreamResponses(t, srv)
		require.Equal(t, http.StatusOK, resp.StatusCode, "已交付内容 ⇒ 客户端 200；body=%q", body)
		require.Contains(t, string(body), `"delta":"hi"`, "内容必须已交付；body=%q", body)
		require.Equal(t, 0, recorderCalls(failures), "关闭码不是账号级终止 ⇒ 不上报失效链")

		rows := codexFatalRows(t, p, logs, 2)
		row := failureRow(t, rows)
		require.Equal(t, domain.ErrNetwork, row.ErrorType, "已交付内容的截断归连接级（network）")
		require.NotNil(t, row.ErrorMessage)
		require.Contains(t, *row.ErrorMessage, "ws close 1011", "关闭码只进文案；got=%q", *row.ErrorMessage)

		p.sched.FlushRules()
		require.Empty(t, testHealthSink.eventsFor(10),
			"已交付内容的截断不罚账号：Kind 0 ⇒ 不投递健康事件")
		require.Empty(t, hr.statesFor(t, 10), "不得写 health 记录、不得进入冷却")
	})
}
