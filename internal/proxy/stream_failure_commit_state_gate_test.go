// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package proxy

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/credential"
	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/pkg/sserelay"
)

// --- 交付事实门禁 H1–H7（fix-brief r1 §5） ---
//
// 唯一真值表（commitStateFor）：
//
//	framesSent=true,  writeFailed=true             ⇒ sent_ambiguous
//	framesSent=true,  writeFailed=false, cancel    ⇒ response_started
//	framesSent=true,  writeFailed=false, !cancel   ⇒ sent_ambiguous
//	framesSent=false, clientCancel                 ⇒ not_sent
//	framesSent=false, !clientCancel                ⇒ upstream_responded
//
// 读回协议：异步一律先 p.rec.Close / p.errlog.Close（或 errlog worker 的
// waitStoreLogs）再断言；禁 time.Sleep；只用 require；不并行执行（并行调用计数保持 0）。

// h6CodexErrorEvent codex HTTP 上游的流内错误事件（type 精确匹配 sserelay 判据）。
const h6CodexErrorEvent = `{"type":"error","error":{"type":"server_error","message":"` + inbandOverloadMsg + `"}}`

// requireCommitState 断言行落盘交付态并返回该值。
func requireCommitState(t *testing.T, l *domain.UsageLog, want CommitState) {
	t.Helper()
	require.NotNil(t, l.CommitState, "交付态必须落盘（nil = 未知，不能用于计费）")
	require.Equal(t, want.String(), *l.CommitState)
}

// H1：入站 WS 上游错误帧、零业务帧 ⇒ 持久化 upstream_responded；
// usage_logs 0 行、err_logs 1 行（用户裁定：零业务帧不可计费）。
func TestStreamFailureH1InboundWSUpstreamErrorZeroFramesIsUpstreamResponded(t *testing.T) {
	testHealthSink.reset()
	up, _ := fakeResponsesWSScript(t, `{"type":"error","error":{"type":"server_error","message":"`+inbandOverloadMsg+`"}}`)
	store := &captureLogStore{}
	p, srv := wsHealthProxy(t, up.URL, store)

	c := wsDialInbound(t, srv)
	defer c.CloseNow()
	_ = wsReadFrames(t, c, 1)
	readResponsesWSClose(t, c, websocket.StatusNormalClosure)

	raw := drainLogs(t, p, store)
	require.Equal(t, logTracks{usage: 0, errs: 1, abort: 0}, inbandTracks(raw), "rows=%+v", raw)
	row := failureRow(t, raw)
	require.Equal(t, domain.Err5xx, row.ErrorType, "序 1：上游已表态 ⇒ 5xx")
	requireCommitState(t, row, CommitUpstreamResponded)
	require.False(t, commitStateBillable(row.CommitState), "upstream_responded 不可计费")
}

// H2：入站 WS 上游错误帧、已下发 1 帧业务帧 ⇒ sent_ambiguous；双轨（usage+err
// 各 1 行）。错误帧本身不计业务交付。
func TestStreamFailureH2InboundWSUpstreamErrorAfterOneFrameIsSentAmbiguous(t *testing.T) {
	testHealthSink.reset()
	up, _ := fakeResponsesWSScript(t,
		`{"type":"response.output_text.delta","delta":"hi"}`,
		`{"type":"error","error":{"type":"server_error","message":"`+inbandOverloadMsg+`"}}`)
	store := &captureLogStore{}
	p, srv := wsHealthProxy(t, up.URL, store)

	c := wsDialInbound(t, srv)
	defer c.CloseNow()
	_ = wsReadFrames(t, c, 2)
	readResponsesWSClose(t, c, websocket.StatusNormalClosure)

	raw := drainLogs(t, p, store)
	require.Equal(t, logTracks{usage: 1, errs: 1, abort: 0}, inbandTracks(raw), "rows=%+v", raw)
	row := failureRow(t, raw)
	require.Equal(t, domain.Err5xx, row.ErrorType)
	requireCommitState(t, row, CommitSentAmbiguous)
	require.True(t, commitStateBillable(row.CommitState), "已写业务帧 ⇒ 可计费")
}

// H3：客户端取消、零业务帧 ⇒ not_sent；usage_logs 0 行。
func TestStreamFailureH3ClientCancelZeroFramesIsNotSent(t *testing.T) {
	testHealthSink.reset()
	started := make(chan struct{})
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body) // 排空请求体：服务端才能感知客户端断开
		close(started)                     // 请求已到上游、尚未写任何帧
		<-r.Context().Done()
	}))
	defer up.Close()
	store := &captureLogStore{}
	p := newInbandChatProxy(t, up.URL, 0, store)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(
		`{"model":"gpt-4o","stream":true,"messages":[{"role":"user","content":"hi"}]}`)).WithContext(ctx)
	req.Header.Set("Authorization", "Bearer ck-1")
	rec := httptest.NewRecorder()
	done := make(chan struct{})
	go func() {
		defer close(done)
		p.HandleChat(rec, req)
	}()
	<-started
	cancel()
	<-done

	raw := drainLogs(t, p, store)
	require.Equal(t, logTracks{usage: 0, errs: 1, abort: 1}, inbandTracks(raw), "rows=%+v", raw)
	row := failureRow(t, raw)
	require.Equal(t, domain.ErrAbort, row.ErrorType, "客户端侧结束 ⇒ abort")
	requireCommitState(t, row, CommitNotSent)
	require.False(t, commitStateBillable(row.CommitState), "零业务帧不可计费")
}

// fakeResponsesWSHoldOpen 入站 WS 假上游：读到首个客户端帧后按脚本下发，随后
// 保持连接（读到网关关闭帧为止）。与 fakeResponsesWSScript 的差别只在“不主动
// 1000 关闭”——H4 要由测试客户端触发客户端侧结束。返回的 done 在上游 handler
// 退出时关闭（网关的关闭传播发生在 reportWSOutcome 之后，可作读回同步点）。
func fakeResponsesWSHoldOpen(t *testing.T, frames ...string) (*httptest.Server, <-chan struct{}) {
	t.Helper()
	done := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer close(done)
		if r.URL.Path != "/v1/responses" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		c, err := websocket.Accept(w, r, &websocket.AcceptOptions{
			CompressionMode: websocket.CompressionContextTakeover,
		})
		if err != nil {
			return
		}
		defer c.CloseNow()
		typ, _, err := c.Read(context.Background())
		if err != nil {
			return
		}
		for _, f := range frames {
			if err := c.Write(context.Background(), typ, []byte(f)); err != nil {
				return
			}
		}
		_, _, _ = c.Read(context.Background()) // 等网关关闭帧
	}))
	t.Cleanup(srv.Close)
	return srv, done
}

// H4（§3 归因表第一行，旧断言已按新语义纠正）：上游已下发**终态帧**且客户端
// 已收到 ⇒ 本轮完成（error_type=none，单轨），交付态 response_started 可计费，
// 已采 usage 不丢。
//
// 旧断言是 usage+err_logs 双轨 + abort——正是 §1 的现场（「客户端读完即断被记已
// 中止」）。abort + response_started（终态帧之前断）由 G2 覆盖。
func TestStreamFailureH4CompletedRoundThenClientEndIsNone(t *testing.T) {
	testHealthSink.reset()
	up, done := fakeResponsesWSHoldOpen(t, responsesWSCompletedFrame)
	store := &captureLogStore{}
	p, srv := wsHealthProxy(t, up.URL, store)

	c := wsDialInbound(t, srv)
	got := wsReadFrames(t, c, 1)
	require.Contains(t, got[0], `"type":"response.completed"`, "业务帧确已送达客户端")
	c.CloseNow() // 客户端侧结束
	<-done       // 上游连接已被网关取消（coder/websocket 在 ctx 取消时直拆）
	// 收尾在服务端 goroutine：等可计费行真正入队后再排空（done 不是记录完成的信号）。
	require.Eventually(t, func() bool { return p.rec.Pending() >= 1 }, 3*time.Second, time.Millisecond,
		"收尾必须把 response_started 行入队")

	raw := drainLogs(t, p, store)
	rows := uniqueRows(t, raw)
	require.Equal(t, logTracks{usage: 1, errs: 0, abort: 0}, inbandTracks(raw),
		"已读到终态帧 ⇒ none：只有 usage_logs 一行，err_logs 无该行；rows=%+v", raw)
	require.Len(t, rows, 1)
	row := rows[0]
	require.Equal(t, domain.ErrNone, row.ErrorType, "本轮已终态完成 ⇒ none（不是 abort）")
	requireCommitState(t, row, CommitResponseStarted)
	require.True(t, commitStateBillable(row.CommitState))
	require.Equal(t, http.StatusOK, row.StatusCode)
	require.Equal(t, int64(2), row.InputTokens, "已采 usage 不丢（6 gross − cached 1 − cache_write 3）")
	require.Equal(t, int64(5), row.OutputTokens)
}

// H5：下游写失败 + 已下发过业务帧 ⇒ sent_ambiguous；双轨。
// 复现：codex HTTP 在 [DONE] 帧写出时失败（此前已写 response.created 等业务帧）。
func TestStreamFailureH5DownstreamWriteFailureAfterFramesIsSentAmbiguous(t *testing.T) {
	testHealthSink.reset()
	up, _ := newCodexHTTPUpstream(t, codexHTTPStep{status: 200, events: []string{t6RespCreated, t6RespItemEv, t6RespDone}})
	defer up.Close()
	store := &captureLogStore{}
	p, _ := newTestCodexRespProxy(t, credential.TypeCodexPAT,
		map[int64]*domain.AccountExt{10: codexPATExt(10, "pat-1")}, up.URL, nil, nil, store)
	sel := selectCodexAccount(t, p, 10)
	req := httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
	w := &frameFailWriter{header: make(http.Header), failContains: []byte("[DONE]")}

	code, _, handled, err := p.callCodexResponses(req.Context(), w, req, "req-1", 10, time.Now(), sel,
		[]byte(`{"model":"gpt-4o","stream":true}`), true, responseDelivery{})
	require.NoError(t, err)
	require.True(t, handled)
	require.Equal(t, 0, code)
	require.NotContains(t, w.body.String(), "[DONE]", "[DONE] 未送达（写失败）")

	require.NoError(t, p.rec.Close(context.Background()))
	waitStoreLogs(t, store, 2)
	raw := storeRows(store)
	require.Equal(t, logTracks{usage: 1, errs: 1, abort: 1}, inbandTracks(raw), "rows=%+v", raw)
	row := failureRow(t, raw)
	require.NotNil(t, row.TTFTMS, "尾帧写失败的中止行保留首帧时间")
	require.Equal(t, domain.ErrAbort, row.ErrorType, "序 0c：客户端侧结束")
	requireCommitState(t, row, CommitSentAmbiguous)
	require.True(t, commitStateBillable(row.CommitState), "写过业务帧 ⇒ 可计费")
}

// H6：跨出口一致性——同一事实（已下发 1 帧 + 上游错误）经 codex HTTP / chat /
// images / 入站 WS 必须落**同一个** commit_state（sent_ambiguous），error_type
// 可以是 5xx/network 但不得是 abort。
func TestStreamFailureH6CrossExitDeliveryFactsAgree(t *testing.T) {
	t.Run("codex HTTP", func(t *testing.T) {
		testHealthSink.reset()
		// 首帧必须是**内容帧**（t6RespDelta）：spec sse-predelivery-failover 之后
		// 非语义前导帧（response.created）在首个语义帧前被暂存、失败时整段丢弃 ⇒
		// 它不再能把 wire 提交，「已下发 1 帧 + 上游错误」只能用真实内容帧建立。
		up, _ := newCodexHTTPUpstream(t, codexHTTPStep{status: 200, events: []string{t6RespDelta, h6CodexErrorEvent}})
		defer up.Close()
		store := &captureLogStore{}
		p, _ := newTestCodexRespProxy(t, credential.TypeCodexPAT,
			map[int64]*domain.AccountExt{10: codexPATExt(10, "pat-1")}, up.URL, nil, nil, store)
		sel := selectCodexAccount(t, p, 10)
		req := httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
		rec := httptest.NewRecorder()
		code, _, handled, err := p.callCodexResponses(req.Context(), rec, req, "req-1", 10, time.Now(), sel,
			[]byte(`{"model":"gpt-4o","stream":true}`), true, responseDelivery{})
		require.NoError(t, err)
		require.True(t, handled)
		require.Equal(t, 0, code)
		require.NoError(t, p.rec.Close(context.Background()))
		waitStoreLogs(t, store, 2)
		requireH6Row(t, storeRows(store))
	})

	t.Run("chat", func(t *testing.T) {
		testHealthSink.reset()
		up, _ := newInbandSSEUpstream(t, "/v1/chat/completions", "Authorization", "Bearer sk-upstream",
			chatNormalFrame, chatErrFrame)
		store := &captureLogStore{}
		p := newInbandChatProxy(t, up.URL, 0, store)
		rec := postChatStream(t, p)
		require.Equal(t, http.StatusOK, rec.Code)
		requireH6Row(t, drainLogs(t, p, store))
	})

	t.Run("images", func(t *testing.T) {
		testHealthSink.reset()
		p, store := newImageStreamTestProxy(t, nil)
		r, rec := streamImageReq(t, nil)
		b64a := "aGVsbG8="
		events := []domain.ImageStreamEvent{
			{Type: domain.ImageStreamEventKeepalive},
			{Type: domain.ImageStreamEventCompleted, B64JSON: &b64a},
		}
		envErr := &fakeEnvelope{status: http.StatusInternalServerError, body: `{"error":{"message":"upstream exploded"}}`}
		code, _, handled, err := p.streamImageGeneration(context.Background(), rec, r, "req-1", 10, time.Now(),
			streamImageSel(), "gpt-image-2", streamImageCred(), streamImageParams(),
			fakeStreamGen(events, envErr, nil))
		require.NoError(t, err)
		require.Equal(t, 0, code)
		require.True(t, handled)
		requireH6Row(t, drainLogs(t, p, store))
	})

	t.Run("inbound WS", func(t *testing.T) {
		testHealthSink.reset()
		up, _ := fakeResponsesWSScript(t,
			`{"type":"response.output_text.delta","delta":"hi"}`,
			`{"type":"error","error":{"type":"server_error","message":"`+inbandOverloadMsg+`"}}`)
		store := &captureLogStore{}
		p, srv := wsHealthProxy(t, up.URL, store)
		c := wsDialInbound(t, srv)
		defer c.CloseNow()
		_ = wsReadFrames(t, c, 2)
		readResponsesWSClose(t, c, websocket.StatusNormalClosure)
		requireH6Row(t, drainLogs(t, p, store))
	})
}

// requireH6Row 跨出口判据：唯一失败行的交付态必须是 sent_ambiguous，且不得把
// 上游失败误标成 abort。
func requireH6Row(t *testing.T, raw []*domain.UsageLog) {
	t.Helper()
	require.Equal(t, logTracks{usage: 1, errs: 1, abort: 0}, inbandTracks(raw), "rows=%+v", raw)
	row := failureRow(t, raw)
	require.NotEqual(t, domain.ErrAbort, row.ErrorType, "上游失败不是客户端侧结束")
	requireCommitState(t, row, CommitSentAmbiguous)
	require.True(t, commitStateBillable(row.CommitState))
}

// H7：每个已提交失败出口产出的 AttemptOutcome 必须能通过 Validate()
// （零帧失败的「类型层占位编码」不得再制造非法 outcome 被 pipeline_observer 丢弃）。
func TestStreamFailureH7DispatchedFailureOutcomesValidate(t *testing.T) {
	t.Run("chat", func(t *testing.T) {
		testHealthSink.reset()
		up, _ := newInbandSSEUpstream(t, "/v1/chat/completions", "Authorization", "Bearer sk-upstream",
			chatNormalFrame, chatErrFrame)
		store := &captureLogStore{}
		p := newInbandChatProxy(t, up.URL, 0, store)
		_, fc := wireObserverHarness(t, p)
		_ = postChatStream(t, p)
		outcomes := fc.snapshot()
		requireValidOutcomes(t, outcomes)
		require.Len(t, outcomes, 1)
		require.NotNil(t, outcomes[0].Timing.TTFTMS)
		require.Same(t, outcomes[0].Timing.TTFTMS, failureRow(t, drainLogs(t, p, store)).TTFTMS)
	})

	t.Run("codex HTTP 零帧写失败（网关超时）", func(t *testing.T) {
		// 回归点：codex_responses_http.go 曾把 out.BusinessFrameSent() 直接写进
		// outcome，零帧时 sent_ambiguous+false 过不了 Validate 并被静默丢弃。
		// 现场（序 0b：网关超时、零业务帧）：**首帧写**把网关预算推到到期，出口
		// 走已提交失败面；上游首帧到达时刻（= 延迟）与断言无关（spec §5.2.6）。
		for _, delay := range h7UpstreamDelays {
			t.Run("上游延迟="+delay.String(), func(t *testing.T) {
				h := newH7CodexZeroFrameBudget(t, delay)
				h.run(t)
				h.flush(t) // 零业务帧 ⇒ 只有 err_logs 一行（先落袋，红时诊断才有行可读）
				o := requireH7ZeroFrameOutcome(t, h)
				require.True(t, o.BusinessFrameSent, "类型层占位编码：Validate 要求 sent_ambiguous 带 BusinessFrameSent")
				require.Equal(t, CommitSentAmbiguous, o.Commit)

				row := failureRow(t, storeRows(h.store))
				require.Nil(t, o.Timing.TTFTMS, "仅心跳写失败，尚未收到真实载荷")
				require.Nil(t, row.TTFTMS)
				require.Equal(t, domain.ErrTimeout, row.ErrorType, "序 0b：网关预算到期（sentinel）⇒ timeout")
				requireCommitState(t, row, CommitUpstreamResponded)
			})
		}
	})

	t.Run("inbound WS upstream error", func(t *testing.T) {
		testHealthSink.reset()
		up, _ := fakeResponsesWSScript(t, `{"type":"error","error":{"type":"server_error","message":"`+inbandOverloadMsg+`"}}`)
		store := &captureLogStore{}
		p, srv := wsHealthProxy(t, up.URL, store)
		_, fc := wireObserverHarness(t, p)
		c := wsDialInbound(t, srv)
		defer c.CloseNow()
		_ = wsReadFrames(t, c, 1)
		readResponsesWSClose(t, c, websocket.StatusNormalClosure)
		requireValidOutcomes(t, fc.snapshot())
	})

	t.Run("images placeholder encodings", func(t *testing.T) {
		// images 出口的两种类型层编码（与 caller_images_stream.go 一致）：零帧失败
		// = sent_ambiguous+BusinessFrameSent（占位）；上游 5xx 前零帧 = upstream_responded。
		for _, tc := range []struct {
			name     string
			status   AttemptStatus
			commit   CommitState
			business bool
		}{
			{"零帧失败占位", 0, CommitSentAmbiguous, true},
			{"上游 5xx 零帧", 500, CommitUpstreamResponded, false},
		} {
			o := mergeDispatchBase(context.Background(), imagesStreamOutcome("req-1", streamImageSel(), "gpt-image-2",
				OperationTag(domain.OpImagesGenerations), AttemptTiming{}, AttemptUsage{}, ResultFailed, tc.status, tc.commit, tc.business, true, false))
			require.NoError(t, o.Validate(), tc.name)
		}
	})
}

// TestStreamFailureH7ReverseCodexZeroFrameFailureOutcomeValidates 是 H7 的**反向
// 变异留档**（oracle 要求可执行化）：codex 已提交失败出口在「零业务帧」时的
// outcome 必须合法，且必须**恰好**是 typeLayerTerminalFailure() 的编码。
//
// 变异检验（把注释里的口头约定变成红绿灯）：
//   - 若有人把占位退回 `o.BusinessFrameSent = framesSent`（零帧 ⇒ false），
//     Validate 拒收 → emitCodexOutcome 丢弃 → flow 捕获为空 → 本用例红
//     （已用 `-overlay` 实测：三条延迟子例全红）；
//   - 若有人让**这个出口**自拼常量（与 helper 不一致），下面的 want* 比对直接红；
//     WS 出口的同一契约由 ws_report_test.go:78 的同款比对钉住。
//   - 别当同义反复读：want* 取自 helper 本身，所以「改 helper 的返回值」不会让
//     这两处红——helper 的唯一性靠 ws_report.go 的注释与评审，不靠这条比对。
//
// 场景说明：codex HTTP 的「零业务帧 + 已提交失败」只能由**上游失败在下行首帧
// 暴露**（序 0b：网关 UpstreamStreamTimeout 到期，归因 timeout）建立——纯流内
// 错误载荷在零帧时 Committed()=false，走 streamExitUncommitted 交 pipeline
// （stream_exit.go 的未提交分支），根本不进本出口、也不产出 AttemptOutcome。
// 故这里用 h7DeadlineWriter 精确复现该出口（与 §5 H7 同一现场、同一份 helper）。
func TestStreamFailureH7ReverseCodexZeroFrameFailureOutcomeValidates(t *testing.T) {
	// 上游首帧延迟三档都必须 PASS（spec §5.2.6）：预算由**首帧写**事件触发，
	// 因此轮不到「墙钟先到期 ⇒ 从未尝试写首帧 ⇒ 不进已提交出口」的旧形态。
	for _, delay := range h7UpstreamDelays {
		t.Run("上游延迟="+delay.String(), func(t *testing.T) {
			h := newH7CodexZeroFrameBudget(t, delay)
			h.run(t)
			h.flush(t)
			o := requireH7ZeroFrameOutcome(t, h)
			wantCommit, wantSent := typeLayerTerminalFailure()
			require.Equal(t, wantCommit, o.Commit, "codex 已提交失败出口必须用类型层唯一编码")
			require.Equal(t, wantSent, o.BusinessFrameSent)
			require.Equal(t, ResultFailed, o.Result)
			require.Equal(t, AttemptStatus(0), o.HTTPStatus)
			require.True(t, o.Terminal)

			// 反向变异（可执行版）：同一 outcome 若按真实交付事实（零帧）写
			// BusinessFrameSent=false，必须过不了 Validate —— 证明「退回 framesSent」
			// 不会静默通过。落到生产出口时它的痕迹有两处可查证据：① **落库行**
			// （err_logs 的 commit_state=upstream_responded，交付事实不经过 outcome）；
			// ② **observationRejected 计数**（+ 同一条 Warn，与 Complete 拒收共用
			// noteObservationRejected）——红时的 diagnostics() 直接把这两个数打出来。
			mutated := o
			mutated.BusinessFrameSent = false
			require.Error(t, mutated.Validate(), "零帧 sent_ambiguous+false 必须被 Validate 拒绝（占位不可退回真实计数）")

			// 交付事实不经过 outcome：零业务帧 ⇒ 持久化 upstream_responded（不可计费）。
			row := failureRow(t, storeRows(h.store))
			require.Equal(t, domain.ErrTimeout, row.ErrorType, "序 0b：网关预算到期（sentinel）⇒ timeout")
			requireCommitState(t, row, CommitUpstreamResponded)
		})
	}
}

// h7UpstreamDelays 是「延迟无关性」验收的三档上游首帧延迟（spec §5.2.6）：预算
// 由首帧写事件触发 ⇒ 三档都必须 PASS；旧写法（请求 ctx 自带 80ms 墙钟）在
// 延迟 ≥ 预算时必红（那次根本没尝试写首帧，flow 捕获为空）。
var h7UpstreamDelays = []time.Duration{0, 20 * time.Millisecond, 150 * time.Millisecond}

// h7CodexZeroFrame 是两条 H7 codex 零帧用例的共享现场（spec §5.2.4）：一次构造
// 出「延迟假上游 + codex PAT Proxy + 观测 harness + 事件触发的预算 ctx + 首帧写
// 失败 writer」。两条用例只经本类型取现场，h7DeadlineWriter 也只此一份定义。
type h7CodexZeroFrame struct {
	p      *Proxy
	store  *captureLogStore
	fc     *flowCapture
	writer *h7DeadlineWriter
	// watchdogFired 记录「5s 看门狗被用到」这个事实。它是**失败信号**，不是
	// 余量：看门狗只兜上游永不响应（用例快速红而非挂死），正常形态必须由首帧
	// Write 的 trigger() 让预算到期（spec §5.2.3）。
	watchdogFired atomic.Bool
}

// newH7CodexZeroFrameBudget 建立现场。delay = 假上游首个 SSE 帧的到达延迟：
// 在允许文件内用 up.Config.Handler 包一层（不改 harness 文件），客户端先取消
// （r.Context().Done）时不再发帧。
func newH7CodexZeroFrameBudget(t *testing.T, delay time.Duration) *h7CodexZeroFrame {
	t.Helper()
	testHealthSink.reset()
	// 首段必须是**上游注释帧**（`: keepalive\n\n`）：spec sse-predelivery-failover
	// 之后非语义前导帧（response.created）在首个语义帧前被暂存、不写客户端 ⇒
	// 「零业务帧 + 首帧写」这一现场只能由 hold 期的网关心跳建立（Output.Heartbeat
	// 是唯一零业务字节的写点）。写入仍由 h7DeadlineWriter.Write 触发预算到期。
	up, _ := newCodexHTTPUpstream(t, codexHTTPStep{
		status: 200,
		raw:    []string{": keepalive\n\n"},
		events: []string{t6RespCreated},
	})
	inner := up.Config.Handler
	up.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if delay > 0 {
			select {
			case <-time.After(delay):
			case <-r.Context().Done():
				return
			}
		}
		inner.ServeHTTP(w, r)
	})
	store := &captureLogStore{}
	p, _ := newTestCodexRespProxy(t, credential.TypeCodexPAT,
		map[int64]*domain.AccountExt{10: codexPATExt(10, "pat-1")}, up.URL, nil, nil, store)
	_, fc := wireObserverHarness(t, p)
	// 预算 ctx 由出口自己那层建（seam 收口）：内层 WithCancelCause 保证 dispatch
	// 观测可达、context.Cause 读到网关哨兵；到期只由 trigger 事件决定。
	slot := &atomic.Pointer[h7BudgetCtx]{}
	p.streamBudget = func(parent context.Context) (context.Context, context.CancelFunc) {
		b := newH7BudgetCtx(parent)
		slot.Store(b)
		return b, b.trigger
	}
	// 看门狗只兜「上游永不响应」（该情形由 TestTimeoutHealthSSEZeroFrameKeepsKind
	// 覆盖未提交面）：到点触发 ⇒ 用例快速红而不是挂死，不是给竞速加余量。
	// 触发的事实记在 watchdogFired 上：用例必须证明「到期由首帧写触发」而不是
	// 「谁兜住了都算过」——否则把首帧 Write 里的 trigger() 删掉，用例只是慢 5s/子例
	// 然后照旧全绿（M1 断言缺口的等价形态）。
	h := &h7CodexZeroFrame{
		p:     p,
		store: store,
		fc:    fc,
		writer: &h7DeadlineWriter{
			header: make(http.Header),
			first:  make(chan struct{}),
			slot:   slot,
		},
	}
	watchdog := time.AfterFunc(5*time.Second, func() {
		h.watchdogFired.Store(true)
		if b := slot.Load(); b != nil {
			b.trigger()
		}
	})
	t.Cleanup(func() { watchdog.Stop() })
	return h
}

// run 发一次 codex HTTP 流式请求并确认首帧写**确实发生**（事件链完整）。
//
// 请求 ctx 不再自带墙钟 deadline：预算到期由首帧写事件触发（旧写法用 80ms 的
// 请求 ctx 与首帧竞速——延迟 ≫ 预算时预算先到期、代码从未尝试写首帧，flow 为空
// 而红，正是本切片消灭的 flake 形态）。
func (h *h7CodexZeroFrame) run(t *testing.T) {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/v1/responses",
		strings.NewReader(`{"model":"gpt-4o","stream":true}`)).WithContext(context.Background())
	req.Header.Set("Authorization", "Bearer ck-1")
	req.Header.Set("Content-Type", "application/json")
	h.p.HandleResponses(h.writer, req)
	select {
	case <-h.writer.first:
	default:
		t.Fatal("首帧写未发生——零帧写失败场景未建立")
	}
}

// flush 排空 recorder 并等第一行落袋（usage/errlog 双轨异步；禁 time.Sleep）。
// 放在 outcome 断言**之前**：红时诊断信息才有「已落库行」可读（spec §5.2.5）。
func (h *h7CodexZeroFrame) flush(t *testing.T) {
	t.Helper()
	require.NoError(t, h.p.rec.Close(context.Background()), "Recorder 手动 flush")
	waitStoreLogs(t, h.store, 1) // 零业务帧 ⇒ 只有 err_logs 一行
}

// diagnostics 汇总「flow 为空」时的判别信号（spec §5.2.5）：outcomes 条数、
// 观测面拒收计数、已落库行的 error_type/commit_state（无行标 no-row）。让
// 「走了 0a / 0c / 未提交 / Validate 拒收」四种可能下一次一眼可辨——
// `observationRejected>0` 是「Validate 早退」的**正向**信号（该出口与
// Complete 拒收共用 noteObservationRejected，计数器不再结构性恒 0）。
func (h *h7CodexZeroFrame) diagnostics() string {
	var b strings.Builder
	fmt.Fprintf(&b, "outcomes=%d observationRejected=%d",
		len(h.fc.snapshot()), h.p.observationRejected.Load())
	rows := storeRows(h.store)
	if len(rows) == 0 {
		b.WriteString(" 落库行=no-row")
		return b.String()
	}
	for _, row := range rows {
		commitState := "nil"
		if row.CommitState != nil {
			commitState = *row.CommitState
		}
		fmt.Fprintf(&b, " 落库行{error_type=%s commit_state=%s}", row.ErrorType, commitState)
	}
	return b.String()
}

// requireH7ZeroFrameOutcome 断言 0b 出口产出了一条合法 outcome，并把出口身份
// （观测面拒收）与「到期由谁触发」纳入断言：静默丢单不再只能靠「数字对不上」猜，
// 看门狗兜底过的绿色也不算过。
func requireH7ZeroFrameOutcome(t *testing.T, h *h7CodexZeroFrame) AttemptOutcome {
	t.Helper()
	// 先断「到期由首帧写触发」（M1）：把首帧 Write 里的 trigger() 删掉后，5s 看门狗
	// 仍会把预算推到到期、outcome 照旧合法 ⇒ 只靠下面的 NotEmpty/Zero 无法发现
	// 「用例其实没在验证事件触发」。这条断言把「走的是设计路径」变成硬判据。
	require.False(t, h.watchdogFired.Load(), "预算到期必须由首帧写触发；看门狗兜底不得被用到")
	outcomes := h.fc.snapshot()
	require.NotEmpty(t, outcomes, "已提交失败出口必须产生一条 dispatched outcome（%s）", h.diagnostics())
	require.Zero(t, h.p.observationRejected.Load(),
		"观测面拒收 outcome：beginDispatch/Complete/Validate 早退的静默丢单（%s）", h.diagnostics())
	requireValidOutcomes(t, outcomes)
	return outcomes[0]
}

// h7BudgetCtx 是「网关流预算」的测试实现：到期由**事件**触发，不建在墙钟上
// （spec h7-budget-determinism §5.2.2）。
//
// 硬前提：内层必须是 context.WithCancelCause(parent)——出口把 ctx 交给 sserelay，
// 写失败的恢复路径与 dispatch 观测都靠 ctx 的 Value 链（dispatchFromContext）；
// 且只有真 cancelCtx 才能让 context.Cause(ctx) 走快路径读回**我们注入的网关
// 哨兵**（否则 cause 取不到、归因退回 abort，红签名与 flake 一模一样）。
//
// 两条观测面**故意不一致，别"修"**：
//   - `Deadline()` 不模拟到期——它由内层 ctx 提供，返回父 ctx 的 deadline（本用例的
//     父是 Background ⇒ 无期限，ok=false）；
//   - `Err()` 在 trigger 之后返回 context.DeadlineExceeded，`Cause()` 返回
//     errGatewayUpstreamTimeout。
//
// 为什么安全：出口与 sserelay 消费这个预算 ctx 的唯一观测面是 `Done()`/`Err()`/
// `Cause()`（`streamFailureOf` 只读 Err/Cause，sserelay 只等 Done），**没有任何
// 代码读 `Deadline()`**（全包唯一的 `ctx.Deadline()` 读点在 internal/quality，且那条
// ctx 不是预算 ctx）。所以这里不需要、也**不要**为了"保真"去合成一个假 deadline：
// 合成 deadline 会改变子 ctx 的派生行为（任何 `context.WithDeadline(parent)`/
// `WithTimeout` 都会继承它并提前到期），把一个只在测试里成立的时间线泄漏进被测
// 出口。Done 用独立 channel 也是同一理由：到期时刻只由 trigger() 决定。
type h7BudgetCtx struct {
	context.Context // 内层 WithCancelCause(parent)：Value 透传；Deadline() 返回父值（无期限）
	done            chan struct{}
	cancel          context.CancelCauseFunc
	once            sync.Once
}

// newH7BudgetCtx 建一个「未到期」的预算 ctx（到期只由 trigger 触发）。
func newH7BudgetCtx(parent context.Context) *h7BudgetCtx {
	inner, cancel := context.WithCancelCause(parent)
	return &h7BudgetCtx{Context: inner, done: make(chan struct{}), cancel: cancel}
}

// Done 返回独立 channel（不随父 ctx 关闭：本切片的到期是事件，不是父期限）。
func (b *h7BudgetCtx) Done() <-chan struct{} { return b.done }

// Err 只在 trigger 之后返回 DeadlineExceeded。
func (b *h7BudgetCtx) Err() error {
	select {
	case <-b.done:
		return context.DeadlineExceeded
	default:
		return nil
	}
}

// trigger 是幂等的「预算到期」事件：先写 cause（网关哨兵）再关 done，因此
// Err()=DeadlineExceeded 与 Cause()=errGatewayUpstreamTimeout 必然同时成立。
// sserelay 的写失败恢复路径会对 Output 的 cancel 再调一次（同一个 trigger）——
// no-op，不存在「谁先把 cause 改成 Canceled」的空间（spec §5.1 失败面 (ii)）。
func (b *h7BudgetCtx) trigger() {
	b.once.Do(func() {
		b.cancel(errGatewayUpstreamTimeout)
		close(b.done)
	})
}

// h7DeadlineWriter 把「首帧写」变成预算到期的触发器（spec §5.2.3）：首次 Write
// 依次 关闭 first（测试屏障：确认已进入写路径）→ trigger（预算到期）→ 阻塞到
// 预算 ctx 的 Done 关闭 → 返回 ctx.Err()（DeadlineExceeded）。之后 relay 侧的
// 再次写（补写 error 帧 / flush）同样立即失败——同一事实，不制造第二条时间线。
type h7DeadlineWriter struct {
	header http.Header
	first  chan struct{}
	once   sync.Once
	slot   *atomic.Pointer[h7BudgetCtx] // seam 建出的预算 ctx（闭包 Store / Write Load）
}

func (w *h7DeadlineWriter) Header() http.Header { return w.header }
func (w *h7DeadlineWriter) WriteHeader(int)     {}
func (w *h7DeadlineWriter) Flush()              {}

func (w *h7DeadlineWriter) Write([]byte) (int, error) {
	b := w.slot.Load()
	if b == nil {
		return 0, fmt.Errorf("h7DeadlineWriter: 预算 ctx 未建立（p.streamBudget 未被出口调用）")
	}
	w.once.Do(func() {
		close(w.first)
		b.trigger()
	})
	<-b.Done()
	return 0, b.Err()
}

// TestStreamBudgetCtxDefaultBranch 断言 streamBudgetCtx 的**默认分支**
// （p.streamBudget == nil）与生产今天的语义逐字等价：到期后 Err()==
// context.DeadlineExceeded 且 context.Cause 是网关哨兵（序 0b 归因的唯一判据）。
// 只断言到期后的两个事实，不与任何 goroutine 竞速。
//
// 残余缺口（spec §11 登记不阻断）：生产预算到期 + 已提交写失败 ⇒ 0b 出口仍无
// 确定性用例——本用例只覆盖 seam 默认分支的 ctx 语义。
func TestStreamBudgetCtxDefaultBranch(t *testing.T) {
	p := &Proxy{cfg: Config{UpstreamStreamTimeout: 5 * time.Millisecond}}
	ctx, cancel := p.streamBudgetCtx(context.Background())
	t.Cleanup(cancel)

	<-ctx.Done() // 5ms 预算到期（屏障即 Done 本身，无 sleep）
	require.Equal(t, context.DeadlineExceeded, ctx.Err())
	require.ErrorIs(t, context.Cause(ctx), errGatewayUpstreamTimeout,
		"预算到期的 cause 必须是 errGatewayUpstreamTimeout（序 0b 归因只认它）")
}

// requireValidOutcomes 断言捕获到的每个 dispatched outcome 都通过 Validate。
func requireValidOutcomes(t *testing.T, outcomes []AttemptOutcome) {
	t.Helper()
	require.NotEmpty(t, outcomes, "已提交失败出口必须产生一条 dispatched outcome")
	for i, o := range outcomes {
		require.NoError(t, o.Validate(), "outcome[%d] result=%v commit=%v business=%v", i, o.Result, o.Commit, o.BusinessFrameSent)
	}
}

// TestCommitStateForTruthTable 唯一真值表逐行断言（spec §5.2/§5.3）：零帧两行的
// writeFailed 是「任意」——不得因补写/写失败把 not_sent / upstream_responded
// 改写成可计费态。
func TestCommitStateForTruthTable(t *testing.T) {
	for _, tc := range []struct {
		name                    string
		framesSent, writeFailed bool
		clientCancel            bool
		want                    CommitState
	}{
		{"已写帧+写失败+取消", true, true, true, CommitSentAmbiguous},
		{"已写帧+写失败+上游失败", true, true, false, CommitSentAmbiguous},
		{"已写帧+无写失败+取消", true, false, true, CommitResponseStarted},
		{"已写帧+无写失败+上游失败", true, false, false, CommitSentAmbiguous},
		{"零帧+无写失败+取消", false, false, true, CommitNotSent},
		{"零帧+写失败+取消（writeFailed 任意）", false, true, true, CommitNotSent},
		{"零帧+无写失败+上游失败", false, false, false, CommitUpstreamResponded},
		{"零帧+写失败+上游失败（writeFailed 任意）", false, true, false, CommitUpstreamResponded},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.want, commitStateFor(tc.framesSent, tc.writeFailed, tc.clientCancel))
		})
	}
}

// TestStreamFailureTruncationAfterContentMarksNothing A10（spec ws-close-truth §4）：
// 已提交路径的「已交付内容截断」归因 Kind 0 ⇒ 该账号**零** MarkResult（端到端）。
//
// 现场：codex ws 上游先下发一帧真实内容（delta），随后在终态前关闭（1000 也是
// 截断——终态前任意 close frame 都算）。客户端已拿到内容 ⇒ 连接级事实，不罚账号：
// 规则事件计数差值不变、健康 sink 空、日志行仍是 network/0/sent_ambiguous。
func TestStreamFailureTruncationAfterContentMarksNothing(t *testing.T) {
	testHealthSink.reset()
	up, _ := newCodexWSScriptUpstream(t, `{"type":"response.output_text.delta","delta":"hi"}`)
	store := &captureLogStore{}
	p, _ := newWSErrProxy(t, up.URL, map[int64]*domain.AccountExt{10: codexPATExt(10, "pat-10")}, store)
	pinWSRoute(p, 10)
	eventsBefore := p.sched.RuleEventsSubmitted()
	srv := httptest.NewServer(AIRouter(p))
	defer srv.Close()

	resp := postResponses(t, srv, `{"model":"gpt-4o","input":"hi","stream":true}`)
	body, err := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	require.NoError(t, err)
	text := string(body)

	require.Equal(t, http.StatusOK, resp.StatusCode, "内容帧已写出 ⇒ 头已提交；body=%q", text)
	require.Contains(t, text, `"type":"response.failed"`, "截断必须补终态。body=%q", text)
	require.Contains(t, text, "上游在终态前结束（ws close 1000；已交付内容）",
		"关闭码只进文案（1000 也是终态前结束）。body=%q", text)
	require.NotContains(t, text, "upstream connection error", "客户端文案不得退化。body=%q", text)

	require.NoError(t, p.rec.Close(context.Background()))
	waitStoreLogs(t, store, 2) // 已交付的失败是双轨行（usage_logs 可计费 + err_logs 明细）
	rows := uniqueRows(t, storeRows(store))
	require.Len(t, rows, 1, "rows=%+v", rows)
	row := rows[0]
	require.Equal(t, domain.ErrNetwork, row.ErrorType, "已交付内容 ⇒ 连接级归因")
	require.Equal(t, 0, row.StatusCode, "不合成状态码（I3）")
	requireCommitState(t, row, CommitSentAmbiguous)
	require.True(t, commitStateBillable(row.CommitState), "已写业务帧 ⇒ 可计费")

	// Kind 0 ⇒ 不投递健康：规则事件计数不变、健康 sink 空（两条独立证据）。
	p.sched.FlushRules()
	require.Equal(t, eventsBefore, p.sched.RuleEventsSubmitted(),
		"Kind 0 不得投递任何规则事件（0 == rule.KindOK，会被当成 ok 事件）")
	require.Empty(t, testHealthSink.eventsFor(10), "已交付内容的截断不冷却账号")
}

// TestStreamFailureH5bFactsSnapshotBeforeSupplementaryErrorFrame 补写 SSE error
// 帧也会失败时，交付事实必须取补写前快照：晚读 WriteFailed 会让同一次故障从
// response_started 漂移成 sent_ambiguous（两者都可计费，但取值不可复现）。
func TestStreamFailureH5bFactsSnapshotBeforeSupplementaryErrorFrame(t *testing.T) {
	w := &frameFailWriter{header: make(http.Header), failContains: []byte("event: error")}
	out := sserelay.NewOutput(w, 0, sserelay.OutputOptions{})
	defer out.Release()
	written, err := out.WriteFrame([]byte("data: {\"choices\":[{\"delta\":{\"content\":\"hi\"}}]}\n\n"))
	require.NoError(t, err)
	require.True(t, written)
	require.True(t, out.BusinessFrameSent())
	require.False(t, out.WriteFailed(), "补写前没有写失败")

	// 出口在补写 error 帧之前的快照（生产路径见 caller_*.go / codex_responses_http.go）。
	framesSent, writeFailed := out.BusinessFrameSent(), out.WriteFailed()

	// 客户端恰好也读不走：补写 error 帧失败 ⇒ WriteFailed 由 false 翻 true。
	_ = out.WriteError(buildErrorFrame(domain.FormatOpenAIChat, clientStreamError{message: "boom"}, false))
	require.True(t, out.WriteFailed(), "补写失败确实翻转 WriteFailed（漂移源）")

	require.Equal(t, CommitResponseStarted, commitStateFor(framesSent, writeFailed, true),
		"快照取值：已写帧 + 客户端结束 + 补写前未失败 ⇒ response_started")
	require.Equal(t, CommitSentAmbiguous, commitStateFor(out.BusinessFrameSent(), out.WriteFailed(), true),
		"晚读（错误示范）：同一事实会漂移成 sent_ambiguous")
}
