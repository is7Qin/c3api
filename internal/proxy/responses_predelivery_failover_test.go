// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package proxy

// 前置交接（spec sse-predelivery-failover §5.2 分支 3 / §8 A2–A13）：Responses 流在
// 首个语义输出帧之前失败时换号，客户端看不到失败尝试的任何数据帧；一旦已交付语义
// 输出则维持既有终态、不换号。
//
// 断言面全部真实读回（禁 sleep/墙钟）：
//   - 假上游 `attempts()` / `authSet()`：换没换号、换到了谁；
//   - 客户端体：只见成功尝试的数据帧 + 网关心跳注释 / 已提交面恰一组 SSE 错误帧；
//   - `attempt_logs`（注入 sink）与 `err_logs`/`usage_logs`（captureLogStore 双轨）
//     的真实取值：§5.3 表逐列（error_type / status / commit_state / usage 行数）。
//
// 提交手段（A3/A12）一律**确定性**：脚本首段是上游**注释帧** ⇒ sserelay 的 hold
// 分支调 `Output.Heartbeat()` ⇒ `Committed()==true`，与 StreamKeepaliveInterval 无关
// （禁用「小 interval + 延迟」的墙钟写法）。

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/credential"
	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/internal/rule"
	"github.com/is7qin/c3api/internal/scheduler"
)

// --- fixtures ---

// preDeliveryOverloadFrame 未知码 in-band 错误载荷（`server_is_overloaded` 不在 SDK
// 码表 ⇒ status 0，spec §5.3 表的 in-band 载荷形态）：客户端看不到它的任何字节。
const preDeliveryOverloadFrame = `event: error` + "\n" +
	`data: {"type":"error","error":{"code":"server_is_overloaded","message":"` + inbandOverloadMsg + `"}}` + "\n\n"

// preDeliveryPreludeFrames 失败尝试的非语义前导帧（全部 `Content=false` ⇒ hold 期
// 暂存、不写客户端）：created / in_progress / response.metadata。
// 注：`response.metadata` 是**已知**的结构帧（Lifecycle）；未知字符串 type（如
// `codex.rate_limits`）算内容、会提前释放暂存（A13 的判别点）。
const preDeliveryPreludeFrames = "" +
	`data: {"type":"response.created","response":{"id":"resp_pre","object":"response","status":"in_progress","model":"gpt-4o"}}` + "\n\n" +
	`data: {"type":"response.in_progress","response":{"id":"resp_pre","object":"response","status":"in_progress","model":"gpt-4o"}}` + "\n\n" +
	`data: {"type":"response.metadata","metadata":{"tag":"prelude-marker"}}` + "\n\n"

// preDeliveryPingFrame 上游注释帧（`event`/`data` 双双缺省 ⇒ hold 期转网关心跳）。
// 文本故意与网关心跳（`: keepalive`）不同：客户端见到 `: keepalive` 即证明走的是
// `Output.Heartbeat()`（也就证明了 wire 已提交）。
const preDeliveryPingFrame = ": upstream-ping\n\n"

// preDeliveryPreludeScript 失败尝试剧本（注释帧 + 前导帧 + 未知码错误载荷）。
const preDeliveryPreludeScript = preDeliveryPingFrame + preDeliveryPreludeFrames + preDeliveryOverloadFrame

// preDeliveryNoCommitScript 未提交形态（无注释帧）：wire 从未提交，走既有
// streamExitUncommitted 分支。
const preDeliveryNoCommitScript = preDeliveryPreludeFrames + preDeliveryOverloadFrame

// preDeliveryOKScript 成功尝试剧本：created + 内容 delta + completed（带 usage）。
// hold 在 delta 到达时按序释放前导帧。
const preDeliveryOKScript = "" +
	`data: {"type":"response.created","response":{"id":"resp_ok","object":"response","status":"in_progress","model":"gpt-4o"}}` + "\n\n" +
	`data: {"type":"response.output_text.delta","item_id":"msg_ok","output_index":0,"content_index":0,"delta":"second-attempt-ok"}` + "\n\n" +
	`data: {"type":"response.completed","response":{"id":"resp_ok","object":"response","status":"completed","usage":{"input_tokens":4,"output_tokens":6,"total_tokens":10}}}` + "\n\n"

// preDeliveryReply 一次上游应答：status==200 → body 是原始 SSE 字节（客户端协议），
// 否则 → body 是 JSON 错误体（A7 的第二跳 HTTP 4xx）。
type preDeliveryReply struct {
	status int
	body   string
}

// preDeliveryUpstream 按尝试序号回放应答的假上游（越界复用最后一段，同
// codexScriptUpstream）：记录命中数与每次的 Authorization（换号断言面）。
type preDeliveryUpstream struct {
	mu    sync.Mutex
	hits  int
	auths []string
}

func (u *preDeliveryUpstream) attempts() int {
	u.mu.Lock()
	defer u.mu.Unlock()
	return u.hits
}

func (u *preDeliveryUpstream) authList() []string {
	u.mu.Lock()
	defer u.mu.Unlock()
	return append([]string(nil), u.auths...)
}

func (u *preDeliveryUpstream) authSet() map[string]bool {
	u.mu.Lock()
	defer u.mu.Unlock()
	out := make(map[string]bool, len(u.auths))
	for _, a := range u.auths {
		out[a] = true
	}
	return out
}

func newPreDeliveryUpstream(t *testing.T, path string, replies ...preDeliveryReply) (*httptest.Server, *preDeliveryUpstream) {
	t.Helper()
	require.NotEmpty(t, replies, "至少一段应答")
	u := &preDeliveryUpstream{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != path {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		u.mu.Lock()
		u.hits++
		idx := u.hits - 1
		u.auths = append(u.auths, r.Header.Get("Authorization"))
		u.mu.Unlock()
		if idx >= len(replies) {
			idx = len(replies) - 1
		}
		_, _ = io.Copy(io.Discard, r.Body)
		rep := replies[idx]
		if rep.status != http.StatusOK {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(rep.status)
			_, _ = io.WriteString(w, rep.body)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		fl := w.(http.Flusher)
		_, _ = io.WriteString(w, rep.body)
		fl.Flush()
	}))
	t.Cleanup(srv.Close)
	return srv, u
}

// --- 代理夹具 ---

// preDeliveryCodexProxy 2 候选 codex PAT 代理（组 10；凭据 pat-10/pat-20 是换号
// 判别面），注入 attempt_logs 捕获 sink。
func preDeliveryCodexProxy(t *testing.T, upstream string, logs *captureLogStore) (*Proxy, *captureAttemptSink) {
	t.Helper()
	p, _ := newTestCodexRespProxy(t, credential.TypeCodexPAT,
		map[int64]*domain.AccountExt{10: codexPATExt(10, "pat-10"), 20: codexPATExt(20, "pat-20")},
		upstream, nil, nil, logs)
	sink := &captureAttemptSink{}
	p.SetAttemptLogs(sink)
	return p, sink
}

// preDeliveryNativeProxy 2 候选**原生** Responses 代理（api_key 模板，凭据
// sk-10/sk-20 回写在 Authorization 上是换号判别面）。tplFor 可给每个账号定制模板
// （A7 的 402 预检子用例用各账号不同的 ModelMapping 造「一跳有价、一跳无价」）。
func preDeliveryNativeProxy(t *testing.T, upstream string, logs *captureLogStore, tplFor func(id int64) *domain.Template) (*Proxy, *captureAttemptSink) {
	t.Helper()
	accs := make([]*domain.Account, 0, 2)
	for _, id := range []int64{10, 20} {
		tpl := tplFor(id)
		accs = append(accs, &domain.Account{
			ID: id, TemplateID: tpl.ID, Template: tpl, UpstreamKey: "sk-" + strconv.FormatInt(id, 10),
			Enabled: true, LifecycleRevision: 1, IdentityRevision: 1, FailureEpoch: 1, MaxConcurrency: 4,
		})
	}
	p := newTestProxyTplAccountsRec(t, map[int64][]*domain.Account{10: accs}, true, 30*time.Second,
		usageRecorder(logs), nil, errLogStoreFrom(logs))
	sink := &captureAttemptSink{}
	p.SetAttemptLogs(sink)
	return p, sink
}

// preDeliveryNativeTemplate 原生 Responses 模板（组 10，模型 gpt-4o）。
func preDeliveryNativeTemplate(upstream string, id int64) *domain.Template {
	return &domain.Template{
		ID: id, Name: "t", BaseURL: upstream,
		CredentialType:   credential.TypeAPIKey,
		SupportedFormats: []domain.RequestFormat{domain.FormatOpenAIResponses}, Models: []string{"gpt-4o"},
	}
}

// pinPreDeliveryRoute 钉住 (组 10, openai-responses, gpt-4o) 的候选顺序（顺序否则
// 由快照决定；需要「第一跳固定是某账号」的用例——402 预检：一跳有价一跳无价——
// 必须钉住）。
func pinPreDeliveryRoute(p *Proxy, ids ...int64) {
	compiled := make([]scheduler.CompiledCandidate, 0, len(ids))
	for _, id := range ids {
		compiled = append(compiled, scheduler.CompiledCandidate{AccountID: id})
	}
	p.sched.PublishDecisionForTest(
		scheduler.RouteRefFor(10, string(domain.FormatOpenAIResponses), "gpt-4o"),
		&scheduler.RouteDecision{Primary: compiled})
}

// postPreDelivery 发一次流式 /v1/responses 请求，读完整响应体。
func postPreDelivery(t *testing.T, p *Proxy, body string) (*http.Response, string) {
	t.Helper()
	srv := httptest.NewServer(AIRouter(p))
	t.Cleanup(srv.Close)
	resp := postResponses(t, srv, body)
	b, err := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	require.NoError(t, err)
	return resp, string(b)
}

// preDeliveryCodexRows 排空 codex 夹具的双轨并返回落袋行。usage 走 Recorder 同步
// flush；err_logs 由夹具 **Start 过**的 errlog worker 按 20ms 周期落袋（它只在
// cleanup 的 wcancel 之后才退出 loop——这里不能 Close，那会空等 loopDone），故用
// waitStoreLogs 轮询到 want 行（禁 sleep/墙钟竞速）。
func preDeliveryCodexRows(t *testing.T, p *Proxy, store *captureLogStore, want int) []*domain.UsageLog {
	t.Helper()
	require.NoError(t, p.rec.Close(context.Background()), "Recorder 手动 flush（同步）")
	waitStoreLogs(t, store, want)
	return storeRows(store)
}

// preDeliveryNativeRows 排空原生夹具的双轨：它的 errlog worker **未** Start（小时级
// FlushInterval），Close 同步排空两条队列（零等待）。
func preDeliveryNativeRows(t *testing.T, p *Proxy, store *captureLogStore) []*domain.UsageLog {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	require.NoError(t, p.rec.Close(ctx), "Recorder 手动 flush")
	require.NoError(t, p.errlog.Close(ctx), "errlog 手动 flush")
	return storeRows(store)
}

// preDeliveryAttemptRow 取唯一一条 attempt_logs 行并断言 §5.3 的三列口径
// （error_type / status 0 / commit_state not_sent）。
func requireAttemptRow(t *testing.T, rows []*domain.AttemptLog, wantET domain.ErrorType, wantAccount int64) {
	t.Helper()
	require.Len(t, rows, 1, "失败的那一跳恰落一行 attempt_logs；rows=%+v", rows)
	row := rows[0]
	require.Equal(t, string(wantET), row.ErrorType, "attempt 行 error_type（§5.3 表）")
	require.Zero(t, row.StatusCode, "attempt 行 status=0：没拿到 HTTP 状态")
	require.Equal(t, "network", row.Outcome, "attempt 行 outcome 恒 network（status 0）")
	require.NotNil(t, row.CommitState)
	require.Equal(t, CommitNotSent.String(), *row.CommitState, "attempt 行 commit_state=not_sent")
	require.Equal(t, wantAccount, row.AccountID, "attempt 行归属实际被尝试的账号")
	require.Equal(t, string(domain.FormatOpenAIResponses), row.Format)
}

// --- A2：抓包序列换号（attempt1 前导帧 + in-band 错误；attempt2 成功） ---

func TestResponsesPreDeliveryFailover(t *testing.T) {
	t.Run("注释帧+前导帧+in-band 错误 ⇒ 换号成功且客户端零失败尝试字节", func(t *testing.T) {
		testHealthSink.reset()
		up, u := newPreDeliveryUpstream(t, "/backend-api/codex/responses",
			preDeliveryReply{status: 200, body: preDeliveryPreludeScript},
			preDeliveryReply{status: 200, body: preDeliveryOKScript})
		store := &captureLogStore{}
		p, sink := preDeliveryCodexProxy(t, up.URL, store)
		resp, body := postPreDelivery(t, p, `{"model":"gpt-4o","input":"hi","stream":true}`)

		// 换号：两跳落在不同账号。
		require.Equal(t, 2, u.attempts(), "前导帧期失败 ⇒ 换号（一次尝试不够）")
		auths := u.authSet()
		require.Len(t, auths, 2, "两次尝试必须落在不同账号；auths=%v", auths)
		require.True(t, auths["Bearer pat-10"] && auths["Bearer pat-20"], "auths=%v", auths)

		// 客户端体：只有成功尝试的数据帧 + 网关心跳注释。
		require.Equal(t, http.StatusOK, resp.StatusCode, "body=%s", body)
		require.Contains(t, body, "second-attempt-ok", "成功尝试的数据帧必须下行；body=%q", body)
		require.Contains(t, body, ": keepalive", "hold 期的上游注释帧转成网关心跳；body=%q", body)
		require.NotContains(t, body, "upstream-ping", "上游注释原文不逐字转发；body=%q", body)
		require.NotContains(t, body, "resp_pre", "失败尝试的 created 前导帧不得下行；body=%q", body)
		require.NotContains(t, body, "prelude-marker", "失败尝试的 metadata 前导帧不得下行；body=%q", body)
		require.NotContains(t, body, "response.in_progress", "失败尝试的 in_progress 前导帧不得下行；body=%q", body)
		require.NotContains(t, body, "overloaded", "失败尝试的 in-band 错误载荷不得下行；body=%q", body)
		require.NotContains(t, body, "event: error", "成功换号后不得补错误帧；body=%q", body)

		// 落库：只有成功那一跳的 usage_logs，失败跳零 err_logs（不是「重复 err_logs」）。
		rows := preDeliveryCodexRows(t, p, store, 1)
		require.Equal(t, logTracks{usage: 1, errs: 0, abort: 0}, inbandTracks(rows),
			"换号成功：usage 1 行（成功跳）+ 零 err_logs；rows=%+v", rows)

		// attempt_logs：失败跳恰一行 network/0/not_sent（§5.3 表 in-band 载荷形态）。
		al := sink.snapshot()
		require.Len(t, al, 1, "失败的那一跳恰落一行 attempt_logs")
		tried := int64(10)
		if strings.Contains(u.authList()[0], "pat-20") {
			tried = 20
		}
		requireAttemptRow(t, al, domain.ErrNetwork, tried)
	})

	t.Run("无注释帧（未提交）⇒ 同样换号", func(t *testing.T) {
		testHealthSink.reset()
		up, u := newPreDeliveryUpstream(t, "/backend-api/codex/responses",
			preDeliveryReply{status: 200, body: preDeliveryNoCommitScript},
			preDeliveryReply{status: 200, body: preDeliveryOKScript})
		store := &captureLogStore{}
		p, _ := preDeliveryCodexProxy(t, up.URL, store)
		_, body := postPreDelivery(t, p, `{"model":"gpt-4o","input":"hi","stream":true}`)

		require.Equal(t, 2, u.attempts(), "未提交的零业务帧失败同样换号（既有 streamExitUncommitted 分支）")
		require.Contains(t, body, "second-attempt-ok", "body=%q", body)
		require.NotContains(t, body, ": keepalive", "无注释帧 ⇒ 零心跳；body=%q", body)
		require.NotContains(t, body, "resp_pre", "前导帧不得下行；body=%q", body)
		rows := preDeliveryCodexRows(t, p, store, 1)
		require.Equal(t, logTracks{usage: 1, errs: 0, abort: 0}, inbandTracks(rows), "rows=%+v", rows)
	})
}

// --- A3：已提交（网关心跳）后失败仍换号（确定性提交） ---

func TestResponsesPreDeliveryFailoverAfterCommit(t *testing.T) {
	testHealthSink.reset()
	// 首段只有**上游注释帧** + in-band 错误：注释帧 ⇒ hold 分支 Output.Heartbeat()
	// ⇒ Committed()==true（无 StreamKeepaliveInterval、无延迟，完全确定性）。
	const commitOnlyScript = preDeliveryPingFrame + preDeliveryOverloadFrame
	up, u := newPreDeliveryUpstream(t, "/backend-api/codex/responses",
		preDeliveryReply{status: 200, body: commitOnlyScript},
		preDeliveryReply{status: 200, body: preDeliveryOKScript})
	store := &captureLogStore{}
	p, sink := preDeliveryCodexProxy(t, up.URL, store)
	resp, body := postPreDelivery(t, p, `{"model":"gpt-4o","input":"hi","stream":true}`)

	require.Equal(t, 2, u.attempts(), "已提交（心跳）的零业务帧失败仍换号")
	require.Len(t, u.authSet(), 2, "auths=%v", u.authList())
	require.Equal(t, http.StatusOK, resp.StatusCode, "body=%s", body)
	// 提交事实的判别面：上游注释原文不出现、网关心跳出现（Comment→Heartbeat 转换）。
	require.Contains(t, body, ": keepalive", "注释帧必须转成网关心跳（提交手段）；body=%q", body)
	require.NotContains(t, body, "upstream-ping", "上游注释原文不逐字转发；body=%q", body)
	require.Contains(t, body, "second-attempt-ok", "成功尝试的数据帧必须下行；body=%q", body)
	require.NotContains(t, body, "overloaded", "失败尝试的载荷不得下行；body=%q", body)

	rows := preDeliveryCodexRows(t, p, store, 1)
	require.Equal(t, logTracks{usage: 1, errs: 0, abort: 0}, inbandTracks(rows), "rows=%+v", rows)
	al := sink.snapshot()
	require.Len(t, al, 1)
	require.Equal(t, string(domain.ErrNetwork), al[0].ErrorType)
	require.Equal(t, CommitNotSent.String(), *al[0].CommitState, "attempt 行仍 not_sent（没收到 HTTP 状态）")
}

// --- A4：已交付语义内容后错误不换号（2 候选 + 四条判别性断言） ---

func TestResponsesSemanticDeliveredNoFailover(t *testing.T) {
	testHealthSink.reset()
	// 剧本（N5-2）：先交付一帧内容，再投递**未知码**的 in-band 错误载荷 —— 与
	// inband_input_code_test.go 的 inbandCommittedScript 同款。
	const script = `data: {"type":"response.output_text.delta","item_id":"msg_1","output_index":0,"content_index":0,"delta":"Your "}` + "\n\n" +
		`event: error` + "\n" + `data: {"type":"error","error":{"type":"server_error","message":"` + inbandServerErrMsg + `"}}` + "\n\n"
	up, u := newPreDeliveryUpstream(t, "/backend-api/codex/responses",
		preDeliveryReply{status: 200, body: script})
	store := &captureLogStore{}
	p, _ := preDeliveryCodexProxy(t, up.URL, store)
	resp, body := postPreDelivery(t, p, `{"model":"gpt-4o","input":"hi","stream":true}`)

	// 四条都只有「不换号」世界能满足（错误世界会换号 ⇒ attempts=2 / authSet=2 /
	// err_logs 落 network|upstream_responded / 客户端只见归一文案）。
	require.Equal(t, 1, u.attempts(), "已交付语义内容 ⇒ 不换号：上游恰一次尝试")
	require.Len(t, u.authSet(), 1, "只有首跳被尝试；auths=%v", u.authList())
	require.Equal(t, http.StatusOK, resp.StatusCode, "已提交 ⇒ 200；body=%q", body)
	require.Contains(t, body, inbandServerErrMsg,
		"客户端错误帧文案 = 上游 message（已交付分支走 streamErrMessage）；body=%q", body)
	require.NotContains(t, body, "Upstream request failed", "不得退化成归一文案；body=%q", body)
	require.Contains(t, body, `event: response.failed`, "已交付失败补 response.failed 终态；body=%q", body)

	rows := preDeliveryCodexRows(t, p, store, 2)
	require.Equal(t, logTracks{usage: 1, errs: 1, abort: 0}, inbandTracks(rows),
		"已交付失败 = 双轨（可计费）；rows=%+v", rows)
	row := inbandErrRowDedup(t, rows)
	require.Equal(t, domain.Err5xx, row.ErrorType, "未知码载荷 ⇒ 5xx 归因（§5.3 表已交付分支）")
	require.Zero(t, row.StatusCode, "不合成状态码")
	requireCommitState(t, row, CommitSentAmbiguous)
	require.True(t, commitStateBillable(row.CommitState), "已交付语义内容 ⇒ 可计费")
}

// --- A5：耗尽且未提交（零业务帧、无心跳）⇒ 既有 502 JSON 口径 ---

func TestResponsesExhaustedUncommitted(t *testing.T) {
	testHealthSink.reset()
	up, u := newPreDeliveryUpstream(t, "/backend-api/codex/responses",
		preDeliveryReply{status: 200, body: preDeliveryNoCommitScript})
	store := &captureLogStore{}
	p, sink := preDeliveryCodexProxy(t, up.URL, store)
	resp, body := postPreDelivery(t, p, `{"model":"gpt-4o","input":"hi","stream":true}`)

	require.Equal(t, 2, u.attempts(), "两跳都失败（无第三候选）")
	require.Len(t, u.authSet(), 2, "auths=%v", u.authList())
	require.Equal(t, http.StatusBadGateway, resp.StatusCode, "未提交耗尽 ⇒ 既有 502 JSON；body=%q", body)
	require.Equal(t, "Upstream request failed", gjsonString([]byte(body), "error.message"),
		"未提交面文案与 BASE 一致；body=%q", body)
	require.Contains(t, body, `"type":"upstream_error"`, "HTTP 信封形状；body=%q", body)
	require.NotContains(t, body, "event: error", "未提交 ⇒ 不写 SSE 错误帧；body=%q", body)

	rows := preDeliveryCodexRows(t, p, store, 1)
	require.Equal(t, logTracks{usage: 0, errs: 1, abort: 0}, inbandTracks(rows),
		"零业务帧失败 ⇒ usage_logs 零行 + err_logs 一行；rows=%+v", rows)
	row := inbandErrRow(t, rows)
	require.Equal(t, domain.ErrNetwork, row.ErrorType, "零状态载荷形态 ⇒ network")
	require.Zero(t, row.StatusCode)
	requireCommitState(t, row, CommitNotSent)
	require.False(t, commitStateBillable(row.CommitState), "未提交 ⇒ 不可计费")

	al := sink.snapshot()
	require.Len(t, al, 2, "两跳各一行 attempt_logs")
	for _, r := range al {
		require.Equal(t, string(domain.ErrNetwork), r.ErrorType)
		require.Zero(t, r.StatusCode)
		require.Equal(t, "network", r.Outcome)
		require.Equal(t, CommitNotSent.String(), *r.CommitState)
	}
}

// --- A6：耗尽且已提交（attempt1 注释帧提交；attempt2 也失败） ---

func TestResponsesExhaustedCommitted(t *testing.T) {
	testHealthSink.reset()
	up, u := newPreDeliveryUpstream(t, "/backend-api/codex/responses",
		// 第一跳：注释帧（提交）+ 前导帧 + 错误；第二跳：无注释（未提交）+ 错误。
		preDeliveryReply{status: 200, body: preDeliveryPreludeScript},
		preDeliveryReply{status: 200, body: preDeliveryNoCommitScript})
	store := &captureLogStore{}
	p, sink := preDeliveryCodexProxy(t, up.URL, store)
	resp, body := postPreDelivery(t, p, `{"model":"gpt-4o","input":"hi","stream":true}`)

	require.Equal(t, 2, u.attempts(), "两跳都失败")
	require.Equal(t, http.StatusOK, resp.StatusCode, "wire 已被心跳提交 ⇒ 状态不可再改；body=%q", body)

	// 客户端：恰一组 Responses 错误帧（event: error + event: response.failed），
	// 无 JSON/状态混写。
	require.Equal(t, 1, strings.Count(body, "event: error"), "恰一组错误帧；body=%q", body)
	types := sseTopLevelTypes(body)
	require.Equal(t, 1, countType(types, "response.failed"), "恰一条 response.failed；body=%q", body)
	require.NotContains(t, body, `"type":"upstream_error"`, "不得混写 HTTP JSON 信封；body=%q", body)
	require.NotContains(t, body, `"type":"gateway_error"`, "不得混写 gateway 信封；body=%q", body)
	require.NotContains(t, body, "overloaded", "不把上游原文注入已提交错误帧；body=%q", body)
	require.Contains(t, body, "Upstream request failed", "已提交错误帧文案 = 该路径归一文案；body=%q", body)

	// 落库：usage_logs 零行（零业务交付）+ err_logs 一行（已提交 ⇒ upstream_responded）。
	rows := preDeliveryCodexRows(t, p, store, 1)
	require.Equal(t, logTracks{usage: 0, errs: 1, abort: 0}, inbandTracks(rows),
		"已提交零业务帧失败 ⇒ usage 零行；rows=%+v", rows)
	row := inbandErrRow(t, rows)
	require.Nil(t, row.TTFTMS, "末跳也观察到前导帧，但零语义交付的耗尽行不记 TTFT")
	require.Equal(t, domain.ErrNetwork, row.ErrorType, "末跳是 in-band 未知码载荷 ⇒ network")
	require.Zero(t, row.StatusCode)
	requireCommitState(t, row, CommitUpstreamResponded)
	require.False(t, commitStateBillable(row.CommitState))

	al := sink.snapshot()
	require.Len(t, al, 2, "两跳各一行 attempt_logs")
	for _, r := range al {
		require.Equal(t, string(domain.ErrNetwork), r.ErrorType)
		require.Zero(t, r.StatusCode)
		require.Equal(t, "network", r.Outcome)
		require.Equal(t, CommitNotSent.String(), *r.CommitState, "attempt 行语义是「没收到 HTTP 状态」")
	}
}

func TestStaticFailureProjectionAfterHeartbeat(t *testing.T) {
	prefix := "overload: " + strings.Repeat("界", 480)
	for _, tc := range []struct {
		name, code string
		status     int
	}{
		{"input", "Context_Length_Exceeded", 400},
		{"ordinary", "other", 400},
		{"exhausted", "other", 503},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body := `{"error":{"code":"` + tc.code + `","message":"` + prefix + staticNextKey + `"}}`
			f, up := newStaticFailureFixture(t, preDeliveryReply{200, preDeliveryPreludeScript}, preDeliveryReply{tc.status, body})
			w := f.serve(contResponsesReq(retryRequest))
			f.drain(t, 2, tc.status)
			require.Equal(t, []string{"Bearer " + staticFirstKey, "Bearer " + staticNextKey}, up.authList())
			require.Equal(t, 200, w.Code)
			wire := w.Body.String()
			require.Contains(t, wire, ": keepalive")
			require.NotContains(t, wire, "SYNTHETIC-")
			frames := sseFrames(t, wire)
			require.Len(t, frames, 2)
			require.Equal(t, prefix+"[redacted]", frames[0].Get("error.message").Str)
			require.Equal(t, prefix+"[redacted]", frames[1].Get("response.error.message").Str)
			if tc.code == "Context_Length_Exceeded" {
				requireInputErrorFrames(t, wire, "context_length_exceeded", prefix+"[redacted]")
			}
		})
	}
}

// --- A7：第二跳 HTTP 4xx（attempt1 已提交） / 402 预检 ---

func TestResponsesCommitted4xx(t *testing.T) {
	const errorObject = `"error":{"type":"invalid_request_error","code":"Context_Length_Exceeded","message":"input too long","param":"input"}}`
	const raw400 = `{` + errorObject
	const typed400 = `{"type":"error",` + errorObject
	const status400 = `{"type":"error","status":400,` + errorObject
	for _, lane := range preDeliveryLanes() {
		for _, tc := range []struct{ name, raw string }{{"plain", raw400}, {"typed", typed400}, {"status", status400}} {
			t.Run("HTTP400/"+lane.name+"/"+tc.name, func(t *testing.T) {
				up, _ := newPreDeliveryUpstream(t, lane.path, preDeliveryReply{status: 400, body: tc.raw})
				p, _ := lane.newProxy(t, up.URL, &captureLogStore{})
				resp, body := postPreDelivery(t, p, siwcGuardPayload)
				require.Equal(t, http.StatusBadRequest, resp.StatusCode)
				require.Equal(t, tc.raw, body, "真实 HTTP 400 未提交时原样透传，即使形似 WS 错误帧")
			})
		}
	}
	for _, tc := range []struct {
		name   string
		second preDeliveryReply
	}{
		{"HTTP 400", preDeliveryReply{status: 400, body: raw400}},
		{"HTTP 400 typed", preDeliveryReply{status: 400, body: status400}},
		{"HTTP 400 unrelated type", preDeliveryReply{status: 400, body: `{"type":"response.failed","response":{"error":{"code":"bio_policy","message":"ignore"}},` + errorObject}},
		{"流内错误", preDeliveryReply{status: 200, body: sseData("error", inputReject)}},
	} {
		t.Run("前跳心跳已提交 + 第二跳"+tc.name, func(t *testing.T) {
			up, u := newPreDeliveryUpstream(t, "/backend-api/codex/responses",
				preDeliveryReply{status: 200, body: preDeliveryPreludeScript}, tc.second)
			p, _ := preDeliveryCodexProxy(t, up.URL, &captureLogStore{})
			resp, body := postPreDelivery(t, p, siwcGuardPayload)
			require.Equal(t, 2, u.attempts())
			require.Equal(t, http.StatusOK, resp.StatusCode)
			require.Contains(t, resp.Header.Get("Content-Type"), "text/event-stream")
			require.Contains(t, body, ": keepalive")
			requireInputErrorFrames(t, body, "context_length_exceeded", "input too long")
		})
	}

	t.Run("第二跳 HTTP 4xx ⇒ 只写一组 SSE 错误帧", func(t *testing.T) {
		testHealthSink.reset()
		const upstreamReject = `{"error":{"message":"model not available on this account","type":"invalid_request_error"}}`
		up, u := newPreDeliveryUpstream(t, "/backend-api/codex/responses",
			preDeliveryReply{status: 200, body: preDeliveryPreludeScript},
			preDeliveryReply{status: http.StatusBadRequest, body: upstreamReject})
		store := &captureLogStore{}
		p, sink := preDeliveryCodexProxy(t, up.URL, store)
		resp, body := postPreDelivery(t, p, `{"model":"gpt-4o","input":"hi","stream":true}`)

		require.Equal(t, 2, u.attempts(), "第一跳前导期失败 ⇒ 换到第二跳")
		require.Equal(t, http.StatusOK, resp.StatusCode,
			"wire 已提交 ⇒ 第二跳的 4xx 不得 WriteHeader 二次提交；body=%q", body)
		require.Equal(t, 1, strings.Count(body, "event: error"), "恰一组错误帧；body=%q", body)
		require.Equal(t, 1, countType(sseTopLevelTypes(body), "response.failed"),
			"Responses 错误组含 response.failed；body=%q", body)
		require.NotContains(t, body, `"type":"invalid_request_error"`,
			"不得把上游 4xx 的原始 JSON 混写进已提交流；body=%q", body)
		require.NotContains(t, body, `"type":"upstream_error"`, "不得混写 HTTP JSON 信封；body=%q", body)
		require.Contains(t, body, "model not available on this account",
			"已提交错误组携带 4xx 的 message 文本；body=%q", body)

		rows := preDeliveryCodexRows(t, p, store, 1)
		require.Equal(t, logTracks{usage: 0, errs: 1, abort: 0}, inbandTracks(rows), "rows=%+v", rows)
		row := inbandErrRow(t, rows)
		require.Equal(t, domain.Err4xx, row.ErrorType, "4xx 确定性拒绝（不换号、耗尽面）")
		require.Equal(t, http.StatusBadRequest, row.StatusCode)
		require.Nil(t, row.CommitState, "4xx 分支既有口径：不写 commit_state（NULL），本切片不改")

		// attempt_logs：两跳各一行（写点在 terminate 之前）——第一跳是交接的
		// network/0/not_sent，第二跳是 4xx 终止跳。
		al := sink.snapshot()
		require.Len(t, al, 2, "两跳各一行 attempt_logs；rows=%+v", al)
		require.Equal(t, string(domain.ErrNetwork), al[0].ErrorType)
		require.Equal(t, CommitNotSent.String(), *al[0].CommitState)
		require.Equal(t, string(domain.Err4xx), al[1].ErrorType)
		require.Equal(t, http.StatusBadRequest, al[1].StatusCode)
		require.Equal(t, "4xx", al[1].Outcome)
		require.Equal(t, CommitUpstreamResponded.String(), *al[1].CommitState)
	})

	// W4（spec §14）：已提交 + 第二跳 HTTP 5xx 耗尽 ⇒ 耗尽面落 writeExhaustedBody
	// 的**已提交分支**（唯一可达条件：第二跳 body message 含小写 `overload` ⇒
	// seed-5xx-503-overload（p16，Then{} 无 CustomMessage）先于 seed-5xx（p20，
	// CustomMessage "Upstream request failed"）命中 ⇒ UnifiedMessage 非 custom ⇒
	// len(lastBody)>0 走 writeExhaustedBody）。覆盖该分支的已提交错误面：只写一组
	// SSE 错误帧、不写 JSON、文案取第二跳 body message。
	t.Run("已提交 + 第二跳 HTTP 5xx（body message 含 overload）⇒ 耗尽落 writeExhaustedBody 已提交分支", func(t *testing.T) {
		testHealthSink.reset()
		const upstreamOverload = `{"error":{"message":"upstream overloaded"}}`
		up, u := newPreDeliveryUpstream(t, "/backend-api/codex/responses",
			preDeliveryReply{status: 200, body: preDeliveryPreludeScript},
			preDeliveryReply{status: http.StatusServiceUnavailable, body: upstreamOverload})
		store := &captureLogStore{}
		p, sink := preDeliveryCodexProxy(t, up.URL, store)
		_, flow := wireObserverHarness(t, p)
		resp, body := postPreDelivery(t, p, `{"model":"gpt-4o","input":"hi","stream":true}`)

		require.Equal(t, 2, u.attempts(), "第一跳前导期失败 ⇒ 换到第二跳；第二跳 5xx 耗尽（无第三候选）")
		require.Equal(t, http.StatusOK, resp.StatusCode,
			"wire 已被心跳提交 ⇒ 第二跳 5xx 不得 WriteHeader/写 JSON；body=%q", body)
		require.Contains(t, resp.Header.Get("Content-Type"), "text/event-stream",
			"已提交面仍是 SSE；body=%q", body)
		require.Equal(t, 1, strings.Count(body, "event: error"), "恰一组错误帧；body=%q", body)
		require.Equal(t, 1, countType(sseTopLevelTypes(body), "response.failed"),
			"Responses 错误组含 response.failed；body=%q", body)
		require.Contains(t, body, "upstream overloaded",
			"writeExhaustedBody 已提交分支文案 = 第二跳 body message（seed-5xx-503-overload 先命中）；body=%q", body)
		require.NotContains(t, body, "Upstream request failed",
			"不得落 seed-5xx 的归一文案（那意味着没走到 writeExhaustedBody）；body=%q", body)
		require.NotContains(t, body, `{"error":{"message":"upstream overloaded"}}`,
			"不得把第二跳原始 JSON 注入已提交流；body=%q", body)
		require.NotContains(t, body, `"type":"gateway_error"`, "不得混写 HTTP JSON 信封；body=%q", body)
		require.NotContains(t, body, `"type":"upstream_error"`, "不得混写 HTTP JSON 信封；body=%q", body)
		require.NotContains(t, body, inbandOverloadMsg, "第一跳的未知码载荷不得下行；body=%q", body)

		rows := preDeliveryCodexRows(t, p, store, 1)
		require.Equal(t, logTracks{usage: 0, errs: 1, abort: 0}, inbandTracks(rows),
			"零语义交付耗尽 ⇒ usage 0 行；rows=%+v", rows)
		row := inbandErrRow(t, rows)
		attempts := flow.snapshot()
		require.Len(t, attempts, 2)
		require.NotNil(t, attempts[0].Timing.TTFTMS, "已丢弃的前导帧仍计入首跳派发观测")
		require.Nil(t, attempts[1].Timing.TTFTMS, "末跳 HTTP 503 没有首帧")
		require.Nil(t, row.TTFTMS, "耗尽行不得继承首跳 TTFT")
		require.Equal(t, domain.Err5xx, row.ErrorType, "末跳 HTTP 503 ⇒ 5xx")
		require.Equal(t, http.StatusServiceUnavailable, row.StatusCode)
		requireCommitState(t, row, CommitUpstreamResponded)
		require.False(t, commitStateBillable(row.CommitState), "零语义交付不可计费")
		require.NotNil(t, row.ErrorMessage)
		require.Contains(t, *row.ErrorMessage, "upstream overloaded")

		// attempt_logs：两跳各一行（第一跳交接 network/0/not_sent；第二跳 HTTP 5xx）。
		al := sink.snapshot()
		require.Len(t, al, 2, "两跳各一行 attempt_logs；rows=%+v", al)
		require.Equal(t, string(domain.ErrNetwork), al[0].ErrorType)
		require.Equal(t, CommitNotSent.String(), *al[0].CommitState)
		require.Equal(t, string(domain.Err5xx), al[1].ErrorType)
		require.Equal(t, http.StatusServiceUnavailable, al[1].StatusCode)
		require.Equal(t, "5xx", al[1].Outcome)
		require.Equal(t, CommitUpstreamResponded.String(), *al[1].CommitState)
	})

	t.Run("402 预检（attempt1 已提交）⇒ 只写一组 SSE 错误帧", func(t *testing.T) {
		testHealthSink.reset()
		// 定价面：账号 10 的模板把 gpt-4o 映射成 paid-x（有价），账号 20 不映射
		// （PriceModel = gpt-4o，无价）⇒ 第一跳过预检并提交、第二跳 402 缺价。
		// 候选顺序用 PublishDecisionForTest 钉死（否则顺序由快照决定）。
		up, u := newPreDeliveryUpstream(t, "/v1/responses",
			preDeliveryReply{status: 200, body: preDeliveryPreludeScript})
		store := &captureLogStore{}
		p, sink := preDeliveryNativeProxy(t, up.URL, store, func(id int64) *domain.Template {
			tpl := preDeliveryNativeTemplate(up.URL, id)
			if id == 10 {
				tpl.ModelMapping = map[string]domain.ModelMappingEntry{
					"gpt-4o": {MappedModel: "paid-x", Mode: domain.ModelMappingModeExplicit},
				}
			}
			return tpl
		})
		prices := &fakePriceLookup{entries: map[string]*domain.PriceEntry{"paid-x": proxyPricingEntry()}}
		p.bill = &BillingHooks{Resolver: prices}
		pinPreDeliveryRoute(p, 10, 20)

		resp, body := postPreDelivery(t, p, `{"model":"gpt-4o","input":"hi","stream":true}`)

		require.Equal(t, 1, u.attempts(), "第一跳提交后失败；第二跳在预检被 402 拦下（零上游调用）")
		require.Equal(t, []string{"Bearer sk-10"}, u.authList(), "钉死的候选顺序：只有账号 10 出网")
		require.Equal(t, http.StatusOK, resp.StatusCode,
			"wire 已提交 ⇒ 402 不得 WriteHeader；body=%q", body)
		require.Equal(t, 1, strings.Count(body, "event: error"), "恰一组错误帧；body=%q", body)
		require.Equal(t, 1, countType(sseTopLevelTypes(body), "response.failed"), "body=%q", body)
		require.NotContains(t, body, `"type":"gateway_error"`,
			"不得混写 402 的 gateway_error JSON；body=%q", body)
		require.Contains(t, body, errNoPrice.msg, "已提交错误组用 402 预检文案；body=%q", body)

		rows := preDeliveryNativeRows(t, p, store)
		// 402 预检拒绝走 recordRejected（err_logs 一行，零 usage）；第一跳只有
		// attempt_logs（handled=false 的分类不落 err_logs）。
		require.Equal(t, logTracks{usage: 0, errs: 1, abort: 0}, inbandTracks(rows),
			"402 缺价拒绝一行；rows=%+v", rows)
		row := inbandErrRow(t, rows)
		require.Equal(t, domain.ErrBilling, row.ErrorType, "缺价预检 ⇒ billing")
		require.Equal(t, http.StatusPaymentRequired, row.StatusCode)
		al := sink.snapshot()
		require.Len(t, al, 1, "只有第一跳落 attempt_logs；rows=%+v", al)
		require.Equal(t, string(domain.ErrNetwork), al[0].ErrorType)
	})

	t.Run("402 预检已提交面（直接驱动 sink，确定性）", func(t *testing.T) {
		// 客户端面契约本身（不 WriteHeader、不写 JSON、只写一组错误帧）在 sink 层
		// 也钉一次：端到端用例依赖定价与候选顺序，sink 面是同一事实的最小单元。
		rec := httptest.NewRecorder()
		st := attemptState{format: domain.FormatOpenAIResponses, delivery: &streamDelivery{committed: true}}
		(&httpSink{}).writePrecheckRejected(rec, st)

		require.Equal(t, http.StatusOK, rec.Code, "已提交面不得 WriteHeader（零值记录器即未显式写状态）")
		require.NotContains(t, rec.Body.String(), `"type":"gateway_error"`, "不得写 JSON 信封")
		require.Equal(t, 1, strings.Count(rec.Body.String(), "event: error"), "body=%q", rec.Body.String())
		require.Equal(t, 1, countType(sseTopLevelTypes(rec.Body.String()), "response.failed"))
		require.Contains(t, rec.Body.String(), errNoPrice.msg, "402 预检文案；body=%q", rec.Body.String())
	})
}

// --- A9：原生 Responses 车道等价（含零业务帧失败落 usage_logs 零行） ---

func TestNativeResponsesPreDeliveryFailover(t *testing.T) {
	t.Run("前导帧期失败 ⇒ 换号成功", func(t *testing.T) {
		testHealthSink.reset()
		up, u := newPreDeliveryUpstream(t, "/v1/responses",
			preDeliveryReply{status: 200, body: preDeliveryPreludeScript},
			preDeliveryReply{status: 200, body: preDeliveryOKScript})
		store := &captureLogStore{}
		p, sink := preDeliveryNativeProxy(t, up.URL, store, func(id int64) *domain.Template {
			return preDeliveryNativeTemplate(up.URL, id)
		})
		resp, body := postPreDelivery(t, p, `{"model":"gpt-4o","input":"hi","stream":true}`)

		require.Equal(t, 2, u.attempts(), "原生车道：前导帧期失败同样换号")
		auths := u.authSet()
		require.Len(t, auths, 2, "两次尝试落在不同账号；auths=%v", u.authList())
		require.True(t, auths["Bearer sk-10"] && auths["Bearer sk-20"], "auths=%v", u.authList())
		require.Equal(t, http.StatusOK, resp.StatusCode, "body=%q", body)
		require.Contains(t, body, "second-attempt-ok", "body=%q", body)
		require.Contains(t, body, ": keepalive", "网关心跳；body=%q", body)
		require.NotContains(t, body, "resp_pre", "失败尝试的前导帧不得下行；body=%q", body)
		require.NotContains(t, body, "prelude-marker", "body=%q", body)
		require.NotContains(t, body, "overloaded", "失败尝试的载荷不得下行；body=%q", body)

		rows := preDeliveryNativeRows(t, p, store)
		require.Equal(t, logTracks{usage: 1, errs: 0, abort: 0}, inbandTracks(rows),
			"失败跳零 usage 行、成功跳一行；rows=%+v", rows)
		al := sink.snapshot()
		require.Len(t, al, 1)
		tried := int64(10)
		if strings.Contains(u.authList()[0], "sk-20") {
			tried = 20
		}
		requireAttemptRow(t, al, domain.ErrNetwork, tried)
	})

	t.Run("零业务帧耗尽 ⇒ usage_logs 零行", func(t *testing.T) {
		testHealthSink.reset()
		up, u := newPreDeliveryUpstream(t, "/v1/responses",
			preDeliveryReply{status: 200, body: preDeliveryPreludeScript},
			preDeliveryReply{status: 200, body: preDeliveryNoCommitScript})
		store := &captureLogStore{}
		p, sink := preDeliveryNativeProxy(t, up.URL, store, func(id int64) *domain.Template {
			return preDeliveryNativeTemplate(up.URL, id)
		})
		resp, body := postPreDelivery(t, p, `{"model":"gpt-4o","input":"hi","stream":true}`)

		require.Equal(t, 2, u.attempts(), "两跳都失败")
		require.Equal(t, http.StatusOK, resp.StatusCode, "被心跳提交；body=%q", body)
		require.Equal(t, 1, strings.Count(body, "event: error"), "恰一组错误帧；body=%q", body)
		require.Equal(t, 1, countType(sseTopLevelTypes(body), "response.failed"), "body=%q", body)

		rows := preDeliveryNativeRows(t, p, store)
		require.Equal(t, logTracks{usage: 0, errs: 1, abort: 0}, inbandTracks(rows),
			"零业务帧失败 ⇒ usage_logs 零行；rows=%+v", rows)
		row := inbandErrRow(t, rows)
		require.Equal(t, domain.ErrNetwork, row.ErrorType)
		requireCommitState(t, row, CommitUpstreamResponded)
		require.False(t, commitStateBillable(row.CommitState))
		require.Len(t, sink.snapshot(), 2, "两跳各一行 attempt_logs")
	})
}

// --- A12：干净 EOF 无终态 + 心跳已提交 ⇒ 仍换号；归因/commit_state 与今日同值 ---

func TestResponsesPreludeEOFNoTerminalFailover(t *testing.T) {
	testHealthSink.reset()
	// 两跳都是：注释帧（提交）+ created/in_progress + **干净 EOF（无终态帧）**。
	// 上游没有终端事件 ⇒ 车道按截断收口（*streamTruncated，零内容）。
	const eofScript = preDeliveryPingFrame + preDeliveryPreludeFrames
	up, u := newPreDeliveryUpstream(t, "/backend-api/codex/responses",
		preDeliveryReply{status: 200, body: eofScript})
	store := &captureLogStore{}
	p, sink := preDeliveryCodexProxy(t, up.URL, store)
	resp, body := postPreDelivery(t, p, `{"model":"gpt-4o","input":"hi","stream":true}`)

	require.Equal(t, 2, u.attempts(), "干净 EOF 无终态 + 心跳已提交 ⇒ 仍换号")
	require.Len(t, u.authSet(), 2, "auths=%v", u.authList())
	require.Equal(t, http.StatusOK, resp.StatusCode, "wire 已被心跳提交；body=%q", body)
	require.Equal(t, 1, strings.Count(body, "event: error"), "恰一组错误帧；body=%q", body)
	require.Equal(t, 1, countType(sseTopLevelTypes(body), "response.failed"), "body=%q", body)
	require.Contains(t, body, ": keepalive", "网关心跳；body=%q", body)
	require.NotContains(t, body, "resp_pre", "前导帧不得下行；body=%q", body)

	// attempt_logs：两跳均 5xx / 0 / not_sent（零内容截断形态）。
	al := sink.snapshot()
	require.Len(t, al, 2, "两跳各一行 attempt_logs")
	for _, r := range al {
		require.Equal(t, string(domain.Err5xx), r.ErrorType, "截断零内容 ⇒ 5xx（不读 .content 的单一归因）")
		require.Zero(t, r.StatusCode)
		require.Equal(t, "network", r.Outcome)
		require.Equal(t, CommitNotSent.String(), *r.CommitState)
	}

	// err_logs：5xx / upstream_responded；usage_logs 零行。
	rows := preDeliveryCodexRows(t, p, store, 1)
	require.Equal(t, logTracks{usage: 0, errs: 1, abort: 0}, inbandTracks(rows),
		"零业务帧失败 ⇒ usage_logs 零行；rows=%+v", rows)
	row := inbandErrRow(t, rows)
	require.Equal(t, domain.Err5xx, row.ErrorType, "零内容截断 ⇒ 5xx（与今日同值）")
	require.Zero(t, row.StatusCode, "不合成状态码")
	requireCommitState(t, row, CommitUpstreamResponded)
	require.False(t, commitStateBillable(row.CommitState))

	// 冷却与今日完全一致：零内容截断落 seed-5xx（10m），不是 seed-network（5s）。
	p.sched.FlushRules() // MarkResult 异步投递 → 排空后再读 sink
	throttles := testHealthSink.throttles()
	require.Len(t, throttles, 2, "两跳各一次 health 投递；throttles=%+v", throttles)
	for _, th := range throttles {
		require.Equal(t, rule.Kind5xx, th.kind, "零内容截断的 kind 仍是 5xx")
		require.NotNil(t, th.action.DurationMs)
		require.Equal(t, int64(600000), *th.action.DurationMs, "seed-5xx 10 分钟")
	}
}

// --- A13：未知 type（codex.rate_limits）前导帧 ⇒ 提前释放暂存、放弃换号 ---

func TestResponsesUnknownMetadataDisarmsHold(t *testing.T) {
	// 主用例：前导含 `codex.rate_limits`（未知字符串 type ⇒ Content=true，分类器
	// fail-safe）⇒ 暂存在该帧释放并写出 ⇒ 已交付、不再换号。
	const rateLimitsFrame = `data: {"type":"codex.rate_limits","rate_limits":{"primary":{"used_percent":1}}}` + "\n\n"
	disarmed := preDeliveryPingFrame + preDeliveryPreludeFrames + rateLimitsFrame + preDeliveryOverloadFrame

	t.Run("含 codex.rate_limits ⇒ 单跳、客户端见失败尝试的 SSE 错误组", func(t *testing.T) {
		testHealthSink.reset()
		up, u := newPreDeliveryUpstream(t, "/backend-api/codex/responses",
			preDeliveryReply{status: 200, body: disarmed})
		store := &captureLogStore{}
		p, _ := preDeliveryCodexProxy(t, up.URL, store)
		resp, body := postPreDelivery(t, p, `{"model":"gpt-4o","input":"hi","stream":true}`)

		require.Equal(t, 1, u.attempts(), "未知 type 前导帧提前释放暂存 ⇒ 放弃换号（2 候选下也恰一次）")
		require.Len(t, u.authSet(), 1, "只有首跳被尝试；auths=%v", u.authList())
		require.Equal(t, http.StatusOK, resp.StatusCode, "已提交 ⇒ 200；body=%q", body)
		require.Contains(t, body, "codex.rate_limits", "失败尝试的帧已下行；body=%q", body)
		require.Equal(t, 1, strings.Count(body, "event: error"), "已交付分支补一组错误帧；body=%q", body)
		require.Contains(t, body, inbandOverloadMsg,
			"已提交流错误帧文案 = 上游 message（RawJSON 口径）；body=%q", body)
		require.NotContains(t, body, "Upstream request failed", "不得退化成归一文案；body=%q", body)

		rows := preDeliveryCodexRows(t, p, store, 2)
		require.Equal(t, logTracks{usage: 1, errs: 1, abort: 0}, inbandTracks(rows),
			"已交付失败 = 双轨；rows=%+v", rows)
		row := inbandErrRowDedup(t, rows)
		require.Equal(t, domain.Err5xx, row.ErrorType, "未知码载荷 ⇒ 5xx")
		requireCommitState(t, row, CommitSentAmbiguous)
	})

	t.Run("对照：去掉该帧 ⇒ 换号（两跳）", func(t *testing.T) {
		testHealthSink.reset()
		up, u := newPreDeliveryUpstream(t, "/backend-api/codex/responses",
			preDeliveryReply{status: 200, body: preDeliveryPreludeScript},
			preDeliveryReply{status: 200, body: preDeliveryOKScript})
		store := &captureLogStore{}
		p, _ := preDeliveryCodexProxy(t, up.URL, store)
		_, body := postPreDelivery(t, p, `{"model":"gpt-4o","input":"hi","stream":true}`)

		require.Equal(t, 2, u.attempts(), "对照：没有未知 type 前导帧 ⇒ 换号")
		require.Len(t, u.authSet(), 2, "auths=%v", u.authList())
		require.Contains(t, body, "second-attempt-ok", "body=%q", body)
	})
}

// --- A15：超限降级后 BusinessFrameSent 守卫（B 裁 B2；P-5 变异钉住） ---
//
// 假上游先发 holdMaxFrames+2 个**非注释**前导帧（response.metadata；holdMaxFrames=64
// 未导出，故写死 66 并在计数处注明），再发未知码 in-band 错误载荷：
//   - 第 65 帧到达时 hold.stage 超限 ⇒ 按序写出已暂存的 64 帧 + 第 65/66 帧（永久
//     停用暂存）⇒ BusinessFrameSent()==true，而 sawContent/terminalSeen 仍为 false；
//   - 随后的未知码错误载荷走 `exit == streamExitCommitted`，新分支必须被
//     `!out.BusinessFrameSent()` 挡下（已交付前导帧、不能再换号）⇒ 单跳 + 恰一组
//     错误帧；删掉该守卫的变异会让 2 候选下的第 2 跳被尝试（attempts()==2）且
//     客户端出现第二跳帧 ⇒ 本用例变红。
func TestResponsesPreludeHoldLimitStopsFailover(t *testing.T) {
	testHealthSink.reset()
	const preludeFrames = 66 // = holdMaxFrames(64) + 2（pkg/sserelay 常量未导出）
	var script strings.Builder
	for i := range preludeFrames {
		script.WriteString(`data: {"type":"response.metadata","metadata":{"tag":"limit-prelude","seq":`)
		script.WriteString(strconv.Itoa(i))
		script.WriteString(`}}` + "\n\n")
	}
	script.WriteString(preDeliveryOverloadFrame)
	up, u := newPreDeliveryUpstream(t, "/backend-api/codex/responses",
		preDeliveryReply{status: 200, body: script.String()},
		preDeliveryReply{status: 200, body: preDeliveryOKScript})
	store := &captureLogStore{}
	p, _ := preDeliveryCodexProxy(t, up.URL, store)
	resp, body := postPreDelivery(t, p, `{"model":"gpt-4o","input":"hi","stream":true}`)

	require.Equal(t, 1, u.attempts(),
		"超限降级已写出前导帧（BusinessFrameSent）⇒ 不得换号；2 候选下仍须恰一次尝试")
	require.Len(t, u.authSet(), 1, "只有首跳被尝试；auths=%v", u.authList())
	require.Equal(t, http.StatusOK, resp.StatusCode, "body=%q", body)
	require.Contains(t, body, `"tag":"limit-prelude"`, "已释放的第 1 跳前导帧必须已下行；body=%q", body)
	require.Contains(t, body, `"seq":0`, "前导帧按到达顺序释放（首帧）；body=%q", body)
	require.Contains(t, body, `"seq":65`, "超限后第 66 帧直接写出；body=%q", body)
	require.NotContains(t, body, "second-attempt-ok", "不得出现第 2 跳帧；body=%q", body)
	require.Equal(t, 1, strings.Count(body, "event: error"), "已交付失败补恰一组错误帧；body=%q", body)
	require.Equal(t, 1, countType(sseTopLevelTypes(body), "response.failed"), "body=%q", body)
	require.Contains(t, body, inbandOverloadMsg,
		"已交付分支错误帧文案 = 上游 message（与 A13 同口径）；body=%q", body)

	rows := preDeliveryCodexRows(t, p, store, 2)
	require.Equal(t, logTracks{usage: 1, errs: 1, abort: 0}, inbandTracks(rows),
		"已交付失败 = 双轨；rows=%+v", rows)
	row := inbandErrRowDedup(t, rows)
	require.Equal(t, domain.Err5xx, row.ErrorType, "未知码载荷 ⇒ 5xx")
	requireCommitState(t, row, CommitSentAmbiguous)
}

// --- A16：已知码 in-band 载荷 + 仅前导帧（spec §14 F1/F2 用户裁决） ---
//
// 两车道同构（codex HTTP 直连 / 原生 api_key 透传）、2 候选。仅前导帧（无注释帧
// ⇒ 未被心跳提交）时已知码**不进入**交接分支，落既有 `streamExitUncommitted` 面：
//   - 输入内容族 4xx（context_length_exceeded）⇒ HTTP 400 JSON（规范 code + 上游 message）、
//     不换号（attempts==1）、err 行 `4xx/400/commit NULL`、零 usage；
//   - 配额/限流族 429（rate_limit_exceeded）⇒ HTTP 429 JSON（规则归一文案
//     "rate limited"）、换号（attempts==2）、err 行 `429/429/upstream_responded`、
//     上游 message 只进 err_logs.error_message、零 usage；
//   - 对照（前导前加一条上游注释帧 ⇒ 网关心跳提交）⇒ 已知码走已提交终态：200 +
//     恰一组 SSE 错误帧、不换号（attempts==1）、err 行 commit_state=upstream_responded；
//   - created + `data: [DONE]` + 干净 EOF（M5）⇒ 零语义截断换号、502 JSON、err 行
//     `5xx` / status 0 / `not_sent`、零 usage。
// 原生车道同时钉 F2：429 行 error_message 非空（修复前恒 NULL——pipeline 429 分支
// 无 callErr 兜底，未提交出口返回 nil body）；4xx 客户端 body 带规范 code，err
// error_message 仍为不含 code 的 RawJSON。
// 提交手段一律上游注释帧 ⇒ `Output.Heartbeat()`（无墙钟/无 sleep）。

// preDeliveryRateLimitMsg 配额/限流族未提交面的上游 message（只进 err_logs）。
const preDeliveryRateLimitMsg = "rate limit reached for this account on the upstream"

// preDeliveryRateLimitFrame 配额族已知码帧（`rate_limit_exceeded` ∈ SDK 配额族 ⇒ 429）。
const preDeliveryRateLimitFrame = `data: {"type":"error","error":{"code":"rate_limit_exceeded","message":"` + preDeliveryRateLimitMsg + `"}}` + "\n\n"

// preDeliveryDoneScript created + `data: [DONE]` + 干净 EOF（M5 零语义截断形态）。
const preDeliveryDoneScript = `data: {"type":"response.created","response":{"id":"resp_pre","object":"response","status":"in_progress","model":"gpt-4o"}}` + "\n\n" + "data: [DONE]\n\n"

// preDeliveryLane A16 两条 Responses 流式车道的夹具投影（codex HTTP 直连 /
// 原生 api_key 透传）：只在「造代理 / 排空落库 / 凭据前缀」上有差别。
type preDeliveryLane struct {
	name     string
	path     string
	authKey  func(id int64) string
	newProxy func(t *testing.T, upstream string, store *captureLogStore) (*Proxy, *captureAttemptSink)
	rows     func(t *testing.T, p *Proxy, store *captureLogStore, want int) []*domain.UsageLog
}

func preDeliveryLanes() []preDeliveryLane {
	return []preDeliveryLane{
		{
			name:    "codex",
			path:    "/backend-api/codex/responses",
			authKey: func(id int64) string { return "Bearer pat-" + strconv.FormatInt(id, 10) },
			newProxy: func(t *testing.T, upstream string, store *captureLogStore) (*Proxy, *captureAttemptSink) {
				return preDeliveryCodexProxy(t, upstream, store)
			},
			rows: func(t *testing.T, p *Proxy, store *captureLogStore, want int) []*domain.UsageLog {
				return preDeliveryCodexRows(t, p, store, want)
			},
		},
		{
			name:    "native",
			path:    "/v1/responses",
			authKey: func(id int64) string { return "Bearer sk-" + strconv.FormatInt(id, 10) },
			newProxy: func(t *testing.T, upstream string, store *captureLogStore) (*Proxy, *captureAttemptSink) {
				return preDeliveryNativeProxy(t, upstream, store, func(id int64) *domain.Template {
					return preDeliveryNativeTemplate(upstream, id)
				})
			},
			// 原生夹具的 errlog worker 未 Start（小时级 FlushInterval）：Close 同步
			// 排空两条队列（零等待、确定性）；want 由调用方以 tracks 断言。
			rows: func(t *testing.T, p *Proxy, store *captureLogStore, _ int) []*domain.UsageLog {
				return preDeliveryNativeRows(t, p, store)
			},
		},
	}
}

// requirePreDeliveryTriedAccount 断言恰一个账号被尝试并返回其 AccountID（候选快照
// 顺序不确定，不能写死 10/20）。
func requirePreDeliveryTriedAccount(t *testing.T, u *preDeliveryUpstream, key func(int64) string) int64 {
	t.Helper()
	auths := u.authSet()
	require.Len(t, auths, 1, "恰一跳被尝试；auths=%v", u.authList())
	switch {
	case auths[key(10)]:
		return 10
	case auths[key(20)]:
		return 20
	}
	require.Failf(t, "上游收到未知凭据", "auths=%v", u.authList())
	return 0
}

func TestResponsesProtocolPreludeFailover(t *testing.T) {
	for _, lane := range preDeliveryLanes() {
		for _, frame := range []string{protocolMetadataFrame, protocolTimingFrame} {
			name := gjsonString([]byte(frame), "type")
			for _, tc := range []struct {
				name, last string
				status     int
			}{
				{"429", preDeliveryRateLimitFrame, 429},
				{"EOF", "", 502},
			} {
				t.Run(lane.name+"/"+name+"/"+tc.name, func(t *testing.T) {
					testHealthSink.reset()
					up, u := newPreDeliveryUpstream(t, lane.path, preDeliveryReply{200, sseData("", frame) + tc.last})
					store := &captureLogStore{}
					p, sink := lane.newProxy(t, up.URL, store)
					_, flow := wireObserverHarness(t, p)
					resp, body := postPreDelivery(t, p, `{"model":"gpt-4o","input":"hi","stream":true}`)
					require.Equal(t, 2, u.attempts())
					require.Len(t, u.authSet(), 2)
					require.Len(t, sink.snapshot(), 2)
					require.Equal(t, tc.status, resp.StatusCode)
					require.NotContains(t, body, name)
					require.Equal(t, logTracks{errs: 1}, inbandTracks(lane.rows(t, p, store, 1)))
					outcomes := flow.snapshot()
					require.Len(t, outcomes, 2)
					for _, o := range outcomes {
						require.Nil(t, o.Timing.TTFTMS)
					}
				})
			}
		}
	}
}

func TestResponsesProtocolPreludeDelivery(t *testing.T) {
	metadata := sseData("", protocolMetadataFrame)
	prefix := metadata + sseData("", protocolTimingFrame)
	for _, lane := range preDeliveryLanes() {
		for _, tc := range []struct {
			name, script string
			status       int
			tracks       logTracks
		}{
			{"400", prefix + inbandCtxLenFrame, 400, logTracks{errs: 1}},
			{"success", prefix + preDeliveryOKScript, 200, logTracks{usage: 1}},
			{"heartbeat", prefix + preDeliveryPingFrame + preDeliveryRateLimitFrame, 200, logTracks{errs: 1}},
			{"overflow", strings.Repeat(metadata, 65) + preDeliveryOverloadFrame, 200, logTracks{errs: 1, usage: 1}},
		} {
			t.Run(lane.name+"/"+tc.name, func(t *testing.T) {
				testHealthSink.reset()
				up, u := newPreDeliveryUpstream(t, lane.path, preDeliveryReply{200, tc.script})
				store := &captureLogStore{}
				p, _ := lane.newProxy(t, up.URL, store)
				resp, body := postPreDelivery(t, p, `{"model":"gpt-4o","input":"hi","stream":true}`)
				require.Equal(t, 1, u.attempts())
				require.Equal(t, tc.status, resp.StatusCode)
				rows := lane.rows(t, p, store, tc.tracks.usage+tc.tracks.errs)
				require.Equal(t, tc.tracks, inbandTracks(rows))
				switch tc.name {
				case "success":
					require.Equal(t, tc.script, body)
				case "overflow":
					require.Equal(t, 65, strings.Count(body, metadata))
					require.Equal(t, 1, strings.Count(body, "event: error"))
				case "heartbeat":
					require.Contains(t, body, ": keepalive")
					require.Equal(t, 1, strings.Count(body, "event: error"))
					fallthrough
				case "400":
					require.NotContains(t, body, "codex.response.metadata")
					require.NotContains(t, body, "responsesapi.websocket_timing")
				}
			})
		}
	}
}

func TestResponsesKnownCodePreludeUncommitted(t *testing.T) {
	for _, lane := range preDeliveryLanes() {
		t.Run(lane.name, func(t *testing.T) {
			t.Run("仅前导帧 + context_length_exceeded ⇒ 400 JSON 且不换号", func(t *testing.T) {
				testHealthSink.reset()
				up, u := newPreDeliveryUpstream(t, lane.path,
					preDeliveryReply{status: http.StatusOK, body: preDeliveryPreludeFrames + inbandCtxLenFrame})
				store := &captureLogStore{}
				p, sink := lane.newProxy(t, up.URL, store)
				resp, body := postPreDelivery(t, p, `{"model":"gpt-4o","input":"hi","stream":true}`)

				require.Equal(t, http.StatusBadRequest, resp.StatusCode,
					"仅前导帧 + 已知 4xx ⇒ streamExitUncommitted 面 HTTP 400；body=%q", body)
				require.Contains(t, resp.Header.Get("Content-Type"), "application/json",
					"HTTP JSON 面（不是 SSE）；body=%q", body)
				require.Equal(t, "context_length_exceeded", gjsonString([]byte(body), "error.code"), "body=%s", body)
				require.Equal(t, inbandCtxLenMsg, gjsonString([]byte(body), "error.message"))
				require.NotContains(t, body, "upstream rejected request",
					"上游 message 不得丢失（固定信封是 F2 前的原生行为）；body=%q", body)
				require.NotContains(t, body, "event: error", "未提交 ⇒ 不写 SSE 错误帧；body=%q", body)
				require.Equal(t, 1, u.attempts(), "已知码 4xx 不换号：上游恰一次尝试")
				tried := requirePreDeliveryTriedAccount(t, u, lane.authKey)
				require.Len(t, sink.snapshot(), 1, "失败跳恰一行 attempt_logs")

				rows := lane.rows(t, p, store, 1)
				require.Equal(t, logTracks{usage: 0, errs: 1, abort: 0}, inbandTracks(rows),
					"零语义交付 ⇒ usage 0 行 + err 1 行；rows=%+v", rows)
				row := inbandErrRow(t, rows)
				require.Equal(t, domain.Err4xx, row.ErrorType, "输入内容族已知码 ⇒ 4xx")
				require.Equal(t, http.StatusBadRequest, row.StatusCode, "归类 400")
				require.Nil(t, row.CommitState, "4xx 分支既有口径：不写 commit_state（NULL）")
				require.Equal(t, tried, row.AccountID)
				require.NotNil(t, row.ErrorMessage, "4xx 行 error_message 非空（整段 RawJSON）")
				require.JSONEq(t, `{"error":{"type":"error","message":"`+inbandCtxLenMsg+`"}}`, *row.ErrorMessage,
					"规则和日志只收到原始 RawJSON，不受客户端 code 投影影响")
			})

			t.Run("仅前导帧 + rate_limit_exceeded ⇒ 429 JSON 且换号", func(t *testing.T) {
				testHealthSink.reset()
				up, u := newPreDeliveryUpstream(t, lane.path,
					preDeliveryReply{status: http.StatusOK, body: preDeliveryPreludeFrames + preDeliveryRateLimitFrame})
				store := &captureLogStore{}
				p, sink := lane.newProxy(t, up.URL, store)
				resp, body := postPreDelivery(t, p, `{"model":"gpt-4o","input":"hi","stream":true}`)

				require.Equal(t, http.StatusTooManyRequests, resp.StatusCode,
					"仅前导帧 + 配额族已知码 ⇒ HTTP 429；body=%q", body)
				require.Contains(t, resp.Header.Get("Content-Type"), "application/json",
					"HTTP JSON 面（不是 SSE）；body=%q", body)
				require.Equal(t, "rate limited", gjsonString([]byte(body), "error.message"),
					"429 客户端文案 = 规则归一（seed-429 CustomMessage）；body=%q", body)
				require.NotContains(t, body, preDeliveryRateLimitMsg,
					"上游 message 只进 err_logs，不进客户端 body；body=%q", body)
				require.Equal(t, 2, u.attempts(), "配额 429 换号照旧：两跳都被尝试")
				auths := u.authSet()
				require.Len(t, auths, 2, "两次尝试落在不同账号；auths=%v", u.authList())
				require.True(t, auths[lane.authKey(10)] && auths[lane.authKey(20)], "auths=%v", u.authList())
				require.Len(t, sink.snapshot(), 2, "两跳各一行 attempt_logs")

				rows := lane.rows(t, p, store, 1)
				require.Equal(t, logTracks{usage: 0, errs: 1, abort: 0}, inbandTracks(rows),
					"零语义交付 ⇒ usage 0 行 + err 1 行；rows=%+v", rows)
				row := inbandErrRow(t, rows)
				require.Equal(t, domain.Err429, row.ErrorType, "配额族已知码 ⇒ 429")
				require.Equal(t, http.StatusTooManyRequests, row.StatusCode)
				requireCommitState(t, row, CommitUpstreamResponded)
				require.False(t, commitStateBillable(row.CommitState), "零语义交付不可计费")
				require.NotNil(t, row.ErrorMessage,
					"原生 F2：429 行 error_message 由 NULL 变为含上游 message（F2 前无 callErr 兜底）")
				require.Contains(t, *row.ErrorMessage, preDeliveryRateLimitMsg, "err_logs 必须含上游 message")
			})

			t.Run("对照：注释帧已提交 + context_length_exceeded ⇒ 200 + 一组 SSE 错误帧且不换号", func(t *testing.T) {
				testHealthSink.reset()
				up, u := newPreDeliveryUpstream(t, lane.path,
					preDeliveryReply{status: http.StatusOK, body: preDeliveryPingFrame + preDeliveryPreludeFrames + inbandCtxLenFrame})
				store := &captureLogStore{}
				p, _ := lane.newProxy(t, up.URL, store)
				resp, body := postPreDelivery(t, p, `{"model":"gpt-4o","input":"hi","stream":true}`)

				require.Equal(t, http.StatusOK, resp.StatusCode,
					"wire 已被网关心跳提交 ⇒ 200；body=%q", body)
				require.Equal(t, 1, u.attempts(), "已被心跳提交的已知码 4xx ⇒ 不换号")
				require.Len(t, u.authSet(), 1, "只有首跳被尝试；auths=%v", u.authList())
				require.Contains(t, body, ": keepalive", "注释帧转网关心跳（提交手段）；body=%q", body)
				require.Equal(t, 1, strings.Count(body, "event: error"), "恰一组错误帧；body=%q", body)
				require.Equal(t, 1, countType(sseTopLevelTypes(body), "response.failed"),
					"Responses 错误组含 response.failed；body=%q", body)
				require.NotContains(t, body, `"type":"gateway_error"`, "不得混写 HTTP JSON 信封；body=%q", body)
				requireInputErrorFrames(t, body, "context_length_exceeded", inbandCtxLenMsg)

				rows := lane.rows(t, p, store, 1)
				require.Equal(t, logTracks{usage: 0, errs: 1, abort: 0}, inbandTracks(rows),
					"已提交零语义失败 ⇒ usage 0 行；rows=%+v", rows)
				row := inbandErrRow(t, rows)
				require.Equal(t, domain.Err4xx, row.ErrorType)
				require.Equal(t, http.StatusBadRequest, row.StatusCode)
				requireCommitState(t, row, CommitUpstreamResponded)
				require.False(t, commitStateBillable(row.CommitState))
			})

			t.Run("对照：注释帧已提交 + rate_limit_exceeded ⇒ 200 + 一组 SSE 错误帧且不换号", func(t *testing.T) {
				testHealthSink.reset()
				up, u := newPreDeliveryUpstream(t, lane.path,
					preDeliveryReply{status: http.StatusOK, body: preDeliveryPingFrame + preDeliveryPreludeFrames + preDeliveryRateLimitFrame})
				store := &captureLogStore{}
				p, _ := lane.newProxy(t, up.URL, store)
				resp, body := postPreDelivery(t, p, `{"model":"gpt-4o","input":"hi","stream":true}`)

				require.Equal(t, http.StatusOK, resp.StatusCode,
					"wire 已被网关心跳提交 ⇒ 200；body=%q", body)
				require.Equal(t, 1, u.attempts(), "已被心跳提交的已知码配额 429 ⇒ 不换号")
				require.Len(t, u.authSet(), 1, "只有首跳被尝试；auths=%v", u.authList())
				require.Contains(t, body, ": keepalive", "注释帧转网关心跳（提交手段）；body=%q", body)
				require.Equal(t, 1, strings.Count(body, "event: error"), "恰一组错误帧；body=%q", body)
				require.Equal(t, 1, countType(sseTopLevelTypes(body), "response.failed"),
					"Responses 错误组含 response.failed；body=%q", body)
				require.NotContains(t, body, `"type":"gateway_error"`, "不得混写 HTTP JSON 信封；body=%q", body)
				require.Contains(t, body, preDeliveryRateLimitMsg, "已提交错误帧文案 = 上游 message；body=%q", body)

				rows := lane.rows(t, p, store, 1)
				require.Equal(t, logTracks{usage: 0, errs: 1, abort: 0}, inbandTracks(rows),
					"已提交零语义失败 ⇒ usage 0 行；rows=%+v", rows)
				row := inbandErrRow(t, rows)
				require.Equal(t, domain.Err429, row.ErrorType)
				require.Equal(t, http.StatusTooManyRequests, row.StatusCode)
				requireCommitState(t, row, CommitUpstreamResponded)
				require.False(t, commitStateBillable(row.CommitState))
			})

			t.Run("created + [DONE] + 干净 EOF ⇒ 502 JSON、换号、err 5xx/not_sent", func(t *testing.T) {
				testHealthSink.reset()
				up, u := newPreDeliveryUpstream(t, lane.path,
					preDeliveryReply{status: http.StatusOK, body: preDeliveryDoneScript})
				store := &captureLogStore{}
				p, _ := lane.newProxy(t, up.URL, store)
				_, flow := wireObserverHarness(t, p)
				resp, body := postPreDelivery(t, p, `{"model":"gpt-4o","input":"hi","stream":true}`)
				outcomes := flow.snapshot()
				require.Len(t, outcomes, 2)
				require.NotNil(t, outcomes[0].Timing.TTFTMS, "response.created still starts TTFT")

				require.Equal(t, 2, u.attempts(), "零语义截断 ⇒ 换号（[DONE] 无 type/无终态，暂存丢弃）")
				require.Len(t, u.authSet(), 2, "auths=%v", u.authList())
				require.Equal(t, http.StatusBadGateway, resp.StatusCode, "未提交耗尽 ⇒ 502 JSON；body=%q", body)
				require.Equal(t, "Upstream request failed", gjsonString([]byte(body), "error.message"),
					"规则归一文案（seed-5xx）；body=%q", body)
				require.NotContains(t, body, "event: error", "未提交 ⇒ 不写 SSE 错误帧；body=%q", body)
				require.NotContains(t, body, "resp_pre", "前导帧不得下行；body=%q", body)

				rows := lane.rows(t, p, store, 1)
				require.Equal(t, logTracks{usage: 0, errs: 1, abort: 0}, inbandTracks(rows),
					"零语义交付 ⇒ usage 0 行 + err 1 行；rows=%+v", rows)
				row := inbandErrRow(t, rows)
				require.Equal(t, domain.Err5xx, row.ErrorType, "零语义截断归因 5xx")
				require.Zero(t, row.StatusCode, "不合成状态码")
				requireCommitState(t, row, CommitNotSent)
				require.False(t, commitStateBillable(row.CommitState))
			})
		})
	}
}

// --- A17：原生车道超限降级后的 BusinessFrameSent 守卫（spec §14 M1/R1） ---
//
// 与 codex 侧 A15（TestResponsesPreludeHoldLimitStopsFailover）同形：假上游先发
// holdMaxFrames+2 个**非注释**前导帧（response.metadata；holdMaxFrames=64 未导出，
// 故写死 66 并在计数处注明），再发未知码 in-band 错误载荷；2 候选、AccountID 小者先
// （pinPreDeliveryRoute 钉死候选序）。
//   - 第 65 帧到达时 hold.stage 超限 ⇒ 按序写出已暂存的 64 帧 + 第 65/66 帧（永久
//     停用暂存）⇒ BusinessFrameSent()==true，而 sawContent/terminalSeen 仍为 false；
//   - 随后的未知码错误载荷走 exit==streamExitCommitted，原生车道交接条件必须被
//     `!out.BusinessFrameSent()` 挡下（caller_responses.go）⇒ 单跳 + 恰一组错误帧；
//     删掉该守卫的变异 ⇒ attempts()==2 且客户端出现第二跳帧 ⇒ 本用例变红。
func TestNativeResponsesPreludeHoldLimitStopsFailover(t *testing.T) {
	testHealthSink.reset()
	const preludeFrames = 66 // = holdMaxFrames(64) + 2（pkg/sserelay 常量未导出）
	var script strings.Builder
	for i := range preludeFrames {
		script.WriteString(`data: {"type":"response.metadata","metadata":{"tag":"limit-prelude","seq":`)
		script.WriteString(strconv.Itoa(i))
		script.WriteString(`}}` + "\n\n")
	}
	script.WriteString(preDeliveryOverloadFrame)
	up, u := newPreDeliveryUpstream(t, "/v1/responses",
		preDeliveryReply{status: 200, body: script.String()},
		preDeliveryReply{status: 200, body: preDeliveryOKScript})
	store := &captureLogStore{}
	p, _ := preDeliveryNativeProxy(t, up.URL, store, func(id int64) *domain.Template {
		return preDeliveryNativeTemplate(up.URL, id)
	})
	pinPreDeliveryRoute(p, 10, 20)
	resp, body := postPreDelivery(t, p, `{"model":"gpt-4o","input":"hi","stream":true}`)

	require.Equal(t, 1, u.attempts(),
		"超限降级已写出前导帧（BusinessFrameSent）⇒ 原生车道不得换号；2 候选下仍须恰一次尝试")
	require.Equal(t, []string{"Bearer sk-10"}, u.authList(),
		"AccountID 小者先（pin 钉死候选序）：只有账号 10 出网")
	require.Equal(t, http.StatusOK, resp.StatusCode, "body=%q", body)
	require.Contains(t, body, `"tag":"limit-prelude"`, "已释放的第 1 跳前导帧必须已下行；body=%q", body)
	require.Contains(t, body, `"seq":0`, "前导帧按到达顺序释放（首帧）；body=%q", body)
	require.Contains(t, body, `"seq":65`, "超限后第 66 帧直接写出；body=%q", body)
	require.NotContains(t, body, "second-attempt-ok", "不得出现第 2 跳帧；body=%q", body)
	require.Equal(t, 1, strings.Count(body, "event: error"), "已交付失败补恰一组错误帧；body=%q", body)
	require.Equal(t, 1, countType(sseTopLevelTypes(body), "response.failed"), "body=%q", body)
	require.Contains(t, body, inbandOverloadMsg,
		"已交付分支错误帧文案 = 上游 message；body=%q", body)

	rows := preDeliveryNativeRows(t, p, store)
	require.Equal(t, logTracks{usage: 1, errs: 1, abort: 0}, inbandTracks(rows),
		"已交付失败 = 双轨；rows=%+v", rows)
	row := inbandErrRowDedup(t, rows)
	require.Equal(t, domain.Err5xx, row.ErrorType, "未知码载荷 ⇒ 5xx")
	require.Zero(t, row.StatusCode)
	requireCommitState(t, row, CommitSentAmbiguous)
}
