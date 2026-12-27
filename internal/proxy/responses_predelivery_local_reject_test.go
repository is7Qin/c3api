// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package proxy

// 已提交 wire 的两条 Responses 车道「本地拒绝面」（spec sse-predelivery-failover
// §13 B1 / A14 + N6-1）：
//   - BPS 未装配（p.bps == nil）、BPS Prepare 失败（p.bps 存在但 Prepare 报错）、
//     BPS 本地拒绝（isBPSLocalReject → bpsHTTPError）；
//   - codex 本地拒绝（isCodexInvalidBody → streamCodexResponsesCore）。
//
// 共性剧本：混合类型组 2 候选（账号 10 = api_key 先出网，账号 20 = BPS/codex
// 第二跳本地拒绝；候选序由 pinPreDeliveryRoute 钉死，见 classifyRouteCandidates
// 的 AccountID 升序 + 测试钉序）。第 1 跳脚本 = 注释帧（网关心跳 ⇒ wire 提交）
// + 前导帧 + 未知码 in-band 错误载荷 ⇒ 零业务帧交接；第 2 跳命中本地拒绝。
// 已提交 ⇒ 不得再 WriteHeader/写 JSON，只写一组 Responses 错误帧；未提交对照组
// 仍写既有 JSON。
//
// 断言面：客户端状态/body（恰一组 error + response.failed、无 gateway_error /
// invalid_request_error JSON）、上游命中次数与凭据（换号面）、落库行、以及
// net/http server 的 ErrorLog（N6-5：`superfluous response.WriteHeader` 只在真实
// server 写状态路径触发，httptest.NewRecorder 不触发）。

import (
	"bytes"
	"context"
	"encoding/base64"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/credential"
	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/internal/rule"
	"github.com/is7qin/c3api/internal/scheduler"
	"github.com/is7qin/c3api/internal/sdkbridge"
	"github.com/is7qin/c3api/internal/usage"
	"github.com/is7qin/c3api/pkg/aiclient"
)

// --- fixtures ---

// preDeliveryBPSProfileJSON 一份通过 bps-sdk DeviceProfile.Validate 的完整 profile
// （与 sdkbridge/bps_test.go 的 validBPSProfile 同 seed 生成，测试字面量——proxy
// 测试不得 import bps-sdk，边界门禁）。
const preDeliveryBPSProfileJSON = `{"schema_version":1,"profile_id":"dp_eb23e61c-25e8-4634-a267-794b80bc85e9","bps_device_id":"ba7137ad-4e24-4dd6-9496-ba3aa2e2cb56","statsig_stable_id":"bps-906cb98a-afca-405c-9545-910c84ba1066","browser":{"name":"edge","major":157,"user_agent":"Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/157.0.0.0 Safari/537.36 Edg/157.0.4341.46","ua_brands":"Not(A:Brand,Chromium,Microsoft Edge","sec_ch_ua":"\"Not(A:Brand\";v=\"99\", \"Chromium\";v=\"157\", \"Microsoft Edge\";v=\"157\""},"office":{"host":"Excel","platform":"PC","version":"16.0.20527.20196"},"locale":"en-US","accept_language":"en-US,en;q=0.9","timezone":"America/New_York","persona":"us-en","sanitized":true,"generated_at":"2026-12-14T11:22:17.423868511Z"}`

// preDeliveryBPSJWT 合成 bps-sdk 可解析的 JWT（只需 payload 的 chatgpt_account_id
// 与远未来 exp；SDK 的 NewTokenAuth 会校验 claim 与 account id 一致）。
func preDeliveryBPSJWT(accountID string) string {
	enc := base64.RawURLEncoding.EncodeToString
	return enc([]byte(`{"alg":"none","typ":"JWT"}`)) + "." +
		enc([]byte(`{"chatgpt_account_id":"`+accountID+`","exp":4102444800}`)) + ".sig"
}

// preDeliveryBPSAccount 构造 BPS 第二跳账号（模板 + 账号）；ext 决定路由可见性
// （候选过滤要求 BPSProfile 摘要非空）与 Prepare 走向。
func preDeliveryBPSAccount(id int64, ext *domain.AccountExt) (*domain.Template, *domain.Account) {
	tpl := &domain.Template{
		ID: id, Name: "bps", CredentialType: credential.TypeBPS,
		SupportedFormats: []domain.RequestFormat{domain.FormatOpenAIResponses},
		Models:           []string{"gpt-4o"},
	}
	acc := &domain.Account{
		ID: id, TemplateID: tpl.ID, Template: tpl,
		Enabled: true, LifecycleRevision: 1, IdentityRevision: 1, FailureEpoch: 1, MaxConcurrency: 4,
		Ext: ext,
	}
	return tpl, acc
}

// preDeliveryCodexAccount 构造 codex 第二跳账号（PAT 凭据；本地拒绝由请求体
// `input: 42` 触发 SDK 整形拒绝，与 TestCodexInvalidBodyIsClientError 同剧本）。
func preDeliveryCodexAccount(id int64) (*domain.Template, *domain.Account) {
	tpl := &domain.Template{
		ID: id, Name: "codex", CredentialType: credential.TypeCodexPAT,
		SupportedFormats: []domain.RequestFormat{domain.FormatOpenAIResponses},
		Models:           []string{"gpt-4o"},
	}
	acc := &domain.Account{
		ID: id, TemplateID: tpl.ID, Template: tpl,
		Enabled: true, LifecycleRevision: 1, IdentityRevision: 1, FailureEpoch: 1, MaxConcurrency: 4,
		Ext: codexPATExt(id, "pat-20"),
	}
	return tpl, acc
}

// preDeliveryMixedProxy 混合类型组（组 10）2 候选：账号 10 = api_key（BaseURL =
// upstream，出网即假上游）+ 账号 20 = 调用方给的第二模板/账号。
//
// 与 newTestProxyTplAccountsRec 的差别只在调度器注入了**非零 Transport 的 Egress
// 池**：unwired 直连出口的 http.DefaultClient.Transport 是 nil，而 BPS Prepare
// 要求 `source.Egress.HTTP().Transport != nil`（否则回 ErrBPSEgressRequired）——
// 生产池的 client 恒由 pkg/egress 派生、Transport 非 nil。errlog worker 未 Start，
// preDeliveryNativeRows 同步排空两条队列（零等待）。
func preDeliveryMixedProxy(t *testing.T, upstream string, secondTpl *domain.Template, secondAcc *domain.Account, logs *captureLogStore) (*Proxy, *captureAttemptSink, *sdkbridge.BPSClientTable) {
	t.Helper()
	apiTpl := preDeliveryNativeTemplate(upstream, 1)
	accs := map[int64][]*domain.Account{10: {
		{
			ID: 10, TemplateID: apiTpl.ID, Template: apiTpl, UpstreamKey: "sk-10",
			Enabled: true, LifecycleRevision: 1, IdentityRevision: 1, FailureEpoch: 1, MaxConcurrency: 4,
		},
		secondAcc,
	}}
	require.NotNil(t, secondTpl)
	require.Equal(t, secondTpl.ID, secondAcc.TemplateID, "账号模板与模板 ID 一致")
	cfg := Config{
		MaxBodySize: 1 << 20, FailoverAttempts: 2,
		UpstreamTimeout:       5 * time.Second,
		UpstreamStreamTimeout: 30 * time.Second,
		UsageCapture:          true,
	}
	re := rule.New(rule.Config{}, &fakeRuleStore{rules: map[int64]domain.Rule{}, next: 1}, nil, testHealthSink, nil)
	require.NoError(t, re.Reload(context.Background()))
	// 两条车道都只准访问本地替身，即使 SDK 意外放行第二跳。
	pool := testEgressPool(newProxyOfficialRewriteTransport(upstream))
	table := sdkbridge.NewBPSClientTable(pool)
	sched := scheduler.New(scheduler.Config{
		SyncInterval: time.Hour, Egress: pool, ClientResources: table,
	}, noopLoader{accs: accs}, re, nil, nil, nil, nil)
	require.NoError(t, sched.InvalidateAllSync())
	publishTestRoutes(t, sched)
	auth := NewAuth(noopKeyLoader{keys: map[string]domain.KeyMeta{
		"ck-1": activeKey(1, 1, 10),
	}}, noopUserLoader{}, nil, nil, true)
	require.NoError(t, auth.Reload(context.Background()))
	hc := &http.Client{Transport: http.DefaultTransport}
	clients := aiclient.NewFactory(hc, aiclient.Config{
		UpstreamTimeout:       5 * time.Second,
		UpstreamStreamTimeout: 30 * time.Second,
	})
	rec := usageRecorder(logs)
	errlogW := usage.NewErrLogWorker(usage.ErrLogConfig{QueueSize: 4096, BatchSize: 100, FlushInterval: time.Hour}, errLogStoreFrom(logs), nil)
	p := New(cfg, sched, rec, clients, auth, nil, nil, errlogW, Deps{})
	sink := &captureAttemptSink{}
	p.SetAttemptLogs(sink)
	return p, sink, table
}

// preDeliveryLogBuffer 线程安全日志缓冲（net/http server ErrorLog 的写入在其
// 自身 goroutine；读取在测试 goroutine）。
type preDeliveryLogBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *preDeliveryLogBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *preDeliveryLogBuffer) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

// newPreDeliveryObservedServer 真实 net/http server + ErrorLog 捕获（N6-5）：
// 只有经由 server 的写状态路径才会记 `superfluous response.WriteHeader`。
func newPreDeliveryObservedServer(t *testing.T, p *Proxy) (*httptest.Server, *preDeliveryLogBuffer) {
	t.Helper()
	srv := httptest.NewUnstartedServer(AIRouter(p))
	logs := &preDeliveryLogBuffer{}
	srv.Config.ErrorLog = log.New(logs, "", 0)
	srv.Start()
	t.Cleanup(srv.Close)
	return srv, logs
}

// postPreDeliveryServer 向给定 server 发 /v1/responses 流式请求并读完整 body。
func postPreDeliveryServer(t *testing.T, srv *httptest.Server, body string) (*http.Response, string) {
	t.Helper()
	resp := postResponses(t, srv, body)
	b, err := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	require.NoError(t, err)
	return resp, string(b)
}

// requireCommittedErrorGroup 已提交错误面的四条公共断言（A14）：status 200、
// 恰一组 event: error + response.failed、不含 JSON 混写、server 无二次 WriteHeader。
func requireCommittedErrorGroup(t *testing.T, resp *http.Response, body string, serverLogs *preDeliveryLogBuffer, wantMsg string) {
	t.Helper()
	require.Equal(t, http.StatusOK, resp.StatusCode,
		"wire 已提交 ⇒ 第二跳不得 WriteHeader 二次提交；body=%q", body)
	require.Equal(t, 1, strings.Count(body, "event: error"), "恰一组错误帧；body=%q", body)
	require.Equal(t, 1, countType(sseTopLevelTypes(body), "response.failed"),
		"Responses 错误组含 response.failed；body=%q", body)
	require.NotContains(t, body, `"type":"gateway_error"`, "不得把网关 JSON 混写进已提交流；body=%q", body)
	require.NotContains(t, body, `"type":"invalid_request_error"`, "不得混写 JSON 错误信封；body=%q", body)
	require.Contains(t, body, wantMsg, "已提交错误组携带该路径既有固定文案；body=%q", body)
	require.Contains(t, body, ": keepalive", "第 1 跳注释帧转网关心跳（提交手段）；body=%q", body)
	require.NotContains(t, body, "prelude-marker", "失败尝试的前导帧不得下行；body=%q", body)
	require.NotContains(t, body, "overloaded", "失败尝试的上游载荷不得注入已提交错误组；body=%q", body)
	require.NotContains(t, serverLogs.String(), "superfluous response.WriteHeader",
		"已提交面不得触发 net/http 二次 WriteHeader；server log=%q", serverLogs.String())
}

// --- A14 / N6-1：已提交 wire 后的车道本地拒绝面 ---

func TestResponsesCommittedLocalReject(t *testing.T) {
	const streamBody = `{"model":"gpt-4o","input":"hi","stream":true}`

	t.Run("BPS 未装配（已提交）⇒ 只写一组 SSE 错误帧", func(t *testing.T) {
		testHealthSink.reset()
		up, u := newPreDeliveryUpstream(t, "/v1/responses",
			preDeliveryReply{status: 200, body: preDeliveryPreludeScript})
		store := &captureLogStore{}
		tpl, acc := preDeliveryBPSAccount(20, &domain.AccountExt{
			AccountID: 20, CredentialType: credential.TypeBPS,
			BPSProfile: []byte(`{"profile_id":"p","device_id":"d"}`),
		})
		p, sink, _ := preDeliveryMixedProxy(t, up.URL, tpl, acc, store)
		pinPreDeliveryRoute(p, 10, 20) // 账号 10（api_key）先出网，账号 20（BPS）第二跳
		require.Nil(t, p.bps, "本子用例钉 p.bps == nil（未装配面）")
		srv, serverLogs := newPreDeliveryObservedServer(t, p)

		resp, body := postPreDeliveryServer(t, srv, streamBody)
		require.Equal(t, 1, u.attempts(), "第一跳 api_key 出网失败交接；第二跳 BPS 未装配本地拒绝不出网")
		require.Equal(t, []string{"Bearer sk-10"}, u.authList(), "钉死的候选顺序：只有账号 10 出网")
		requireCommittedErrorGroup(t, resp, body, serverLogs, errBPSResponsesNotIntegrated.msg)

		rows := preDeliveryNativeRows(t, p, store)
		require.Equal(t, logTracks{usage: 0, errs: 1, abort: 0}, inbandTracks(rows),
			"本地拒绝仍记一行 err_logs（记录面不变）；rows=%+v", rows)
		al := sink.snapshot()
		require.Len(t, al, 1, "只有失败的第一跳落 attempt_logs（交接形态）")
		require.Equal(t, string(domain.ErrNetwork), al[0].ErrorType)
	})

	t.Run("BPS Prepare 失败（已提交）⇒ 只写一组 SSE 错误帧", func(t *testing.T) {
		testHealthSink.reset()
		up, u := newPreDeliveryUpstream(t, "/v1/responses",
			preDeliveryReply{status: 200, body: preDeliveryPreludeScript})
		store := &captureLogStore{}
		tpl, acc := preDeliveryBPSAccount(20, &domain.AccountExt{
			AccountID: 20, CredentialType: credential.TypeBPS,
			BPSProfile: []byte(`{"profile_id":"p","device_id":"d"}`),
		})
		p, _, table := preDeliveryMixedProxy(t, up.URL, tpl, acc, store)
		// NewBPSWithTable(nil, ...) ⇒ storeErr 非空 ⇒ Prepare 恒回 ErrBPSStoreUnavailable（零 I/O）。
		p.bps = sdkbridge.NewBPSWithTable(nil, table, nil)
		require.NotNil(t, p.bps, "本子用例走 Prepare 失败面（adapter 已装配但不可用）")
		pinPreDeliveryRoute(p, 10, 20)
		srv, serverLogs := newPreDeliveryObservedServer(t, p)

		resp, body := postPreDeliveryServer(t, srv, streamBody)
		require.Equal(t, 1, u.attempts(), "第二跳在 Prepare 阶段本地拒绝，不出网")
		require.Equal(t, []string{"Bearer sk-10"}, u.authList())
		requireCommittedErrorGroup(t, resp, body, serverLogs, errBPSResponsesNotIntegrated.msg)

		rows := preDeliveryNativeRows(t, p, store)
		require.Equal(t, logTracks{usage: 0, errs: 1, abort: 0}, inbandTracks(rows), "rows=%+v", rows)
	})

	t.Run("BPS 本地拒绝（已提交）⇒ 只写一组 SSE 错误帧", func(t *testing.T) {
		testHealthSink.reset()
		up, u := newPreDeliveryUpstream(t, "/v1/responses",
			preDeliveryReply{status: 200, body: preDeliveryPreludeScript})
		store := &captureLogStore{}
		token := preDeliveryBPSJWT("upstream-bps")
		refresh := "rt-bps"
		upstreamAccount := "upstream-bps"
		tpl, acc := preDeliveryBPSAccount(20, &domain.AccountExt{
			AccountID: 20, CredentialType: credential.TypeBPS,
			CodexAccountID: &upstreamAccount, CodexOAuthToken: &token, CodexOAuthRefreshToken: &refresh,
			BPSProfile: []byte(preDeliveryBPSProfileJSON),
		})
		p, _, table := preDeliveryMixedProxy(t, up.URL, tpl, acc, store)
		mr := miniredis.RunT(t)
		rdb := redis.NewClient(&redis.Options{Addr: mr.Addr(), ContextTimeoutEnabled: true})
		t.Cleanup(func() { _ = rdb.Close() })
		adapter := sdkbridge.NewBPSWithTable(rdb, table, nil)
		t.Cleanup(func() { _ = adapter.Close() })
		p.bps = adapter
		pinPreDeliveryRoute(p, 10, 20)
		srv, serverLogs := newPreDeliveryObservedServer(t, p)

		// input:[42]：api_key 第一跳原样转发（假上游不解析体）；BPS 第二跳 SDK
		// 规范化本地拒绝（ErrUnsupportedInput ⇒ isBPSLocalReject ⇒ bpsHTTPError），
		// 零出网、零 catalog/Redis I/O。
		resp, body := postPreDeliveryServer(t, srv, `{"model":"gpt-4o","input":[42],"stream":true}`)
		require.Equal(t, 1, u.attempts(), "第二跳 BPS 本地拒绝不出网")
		require.Equal(t, []string{"Bearer sk-10"}, u.authList())
		requireCommittedErrorGroup(t, resp, body, serverLogs, "invalid request body")

		rows := preDeliveryNativeRows(t, p, store)
		require.Equal(t, logTracks{usage: 0, errs: 1, abort: 0}, inbandTracks(rows),
			"finishBPSLocalReject 记录面不变；rows=%+v", rows)
		row := inbandErrRow(t, rows)
		require.Equal(t, domain.Err4xx, row.ErrorType)
		require.Equal(t, http.StatusBadRequest, row.StatusCode)
		requireCommitState(t, row, CommitNotSent)
	})

	for _, tc := range []struct {
		name, fields, diagnostic string
		siwc                     bool
	}{
		{"codex 本地拒绝（已提交）⇒ 只写一组 SSE 错误帧", `"input":42`, "invalid request body", false},
		{"SIWC 工具冲突（已提交）⇒ 只写一组 SSE 错误帧", siwcBadChoice, "invalid request body: siwc_choice_conflict", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			testHealthSink.reset()
			up, u := newPreDeliveryUpstream(t, "/v1/responses",
				preDeliveryReply{status: 200, body: preDeliveryPreludeScript})
			store := &captureLogStore{}
			tpl, acc := preDeliveryCodexAccount(20)
			if tc.siwc {
				tpl.CredentialType, acc.Ext = credential.TypeSIWC, siwcGuardExt(20, "at", "rt")
			}
			p, sink, _ := preDeliveryMixedProxy(t, up.URL, tpl, acc, store)
			p.codex = sdkbridge.NewCodex(nil, testEgressPool(nil), sdkbridge.NewClientTable(), sdkbridge.RotationDeps{})
			pinPreDeliveryRoute(p, 10, 20)
			srv, serverLogs := newPreDeliveryObservedServer(t, p)

			before := ConvLocalRejects()
			resp, body := postPreDeliveryServer(t, srv, `{"model":"gpt-4o","stream":true,`+tc.fields+`}`)
			require.Equal(t, before+1, ConvLocalRejects())
			require.Equal(t, 1, u.attempts(), "第二跳 codex 本地拒绝不出网（SDK 整形拒绝在拨号前）")
			require.Equal(t, []string{"Bearer sk-10"}, u.authList())
			requireCommittedErrorGroup(t, resp, body, serverLogs, "invalid request body")
			frames := sseFrames(t, body)
			require.Len(t, frames, 2)
			require.JSONEq(t, `{"error":{"message":"invalid request body","type":"server_error"}}`, frames[0].Raw)
			require.JSONEq(t, `{"code":"upstream_error","message":"invalid request body"}`, frames[1].Get("response.error").Raw)

			rows := preDeliveryNativeRows(t, p, store)
			require.Equal(t, logTracks{errs: 1}, inbandTracks(rows))
			row := inbandErrRow(t, rows)
			require.Equal(t, int64(20), row.AccountID)
			require.Equal(t, domain.Err4xx, row.ErrorType)
			require.Equal(t, http.StatusBadRequest, row.StatusCode)
			requireCommitState(t, row, CommitNotSent)
			require.NotNil(t, row.ErrorMessage)
			require.Equal(t, tc.diagnostic, *row.ErrorMessage)
			requireAttemptRow(t, sink.snapshot(), domain.ErrNetwork, 10)
		})
	}

	t.Run("codex 未装配（已提交）⇒ 只写一组 SSE 错误帧", func(t *testing.T) {
		testHealthSink.reset()
		up, u := newPreDeliveryUpstream(t, "/v1/responses",
			preDeliveryReply{status: 200, body: preDeliveryPreludeScript})
		store := &captureLogStore{}
		tpl, acc := preDeliveryCodexAccount(20)
		p, sink, _ := preDeliveryMixedProxy(t, up.URL, tpl, acc, store)
		require.Nil(t, p.codex, "本子用例钉 p.codex == nil（codex 未装配面，501）")
		pinPreDeliveryRoute(p, 10, 20)
		srv, serverLogs := newPreDeliveryObservedServer(t, p)

		resp, body := postPreDeliveryServer(t, srv, streamBody)
		require.Equal(t, 1, u.attempts(), "第二跳 codex 未装配本地拒绝，不出网")
		require.Equal(t, []string{"Bearer sk-10"}, u.authList())
		requireCommittedErrorGroup(t, resp, body, serverLogs, errCodexResponsesNotIntegrated.msg)

		rows := preDeliveryNativeRows(t, p, store)
		require.Equal(t, logTracks{usage: 0, errs: 1, abort: 0}, inbandTracks(rows),
			"codex 未装配 501 仍记一行 err_logs（记录面不变）；rows=%+v", rows)
		row := inbandErrRow(t, rows)
		require.Equal(t, domain.ErrBilling, row.ErrorType)
		require.Equal(t, http.StatusNotImplemented, row.StatusCode)
		al := sink.snapshot()
		require.Len(t, al, 1, "只有失败的第一跳落 attempt_logs（交接形态）")
	})

	t.Run("对照组：未提交时 BPS 未装配仍写 503 JSON", func(t *testing.T) {
		testHealthSink.reset()
		up, u := newPreDeliveryUpstream(t, "/v1/responses",
			preDeliveryReply{status: 200, body: preDeliveryNoCommitScript})
		store := &captureLogStore{}
		tpl, acc := preDeliveryBPSAccount(20, &domain.AccountExt{
			AccountID: 20, CredentialType: credential.TypeBPS,
			BPSProfile: []byte(`{"profile_id":"p","device_id":"d"}`),
		})
		p, _, _ := preDeliveryMixedProxy(t, up.URL, tpl, acc, store)
		pinPreDeliveryRoute(p, 10, 20)
		srv, serverLogs := newPreDeliveryObservedServer(t, p)

		resp, body := postPreDeliveryServer(t, srv, streamBody)
		require.Equal(t, 1, u.attempts(), "第一跳无心跳 ⇒ 未提交交接；第二跳本地拒绝不出网")
		require.Equal(t, http.StatusServiceUnavailable, resp.StatusCode,
			"未提交 ⇒ 逐字保持既有 503 JSON；body=%q", body)
		require.Contains(t, body, errBPSResponsesNotIntegrated.msg, "body=%q", body)
		require.Contains(t, body, `"type":"gateway_error"`, "未提交 HTTP 信封形状不变；body=%q", body)
		require.NotContains(t, body, "event: error", "未提交 ⇒ 不写 SSE 错误帧；body=%q", body)
		require.NotContains(t, serverLogs.String(), "superfluous response.WriteHeader")
	})

	t.Run("对照组：未提交时 BPS 本地拒绝仍写 400 JSON", func(t *testing.T) {
		testHealthSink.reset()
		up, u := newPreDeliveryUpstream(t, "/v1/responses",
			preDeliveryReply{status: 200, body: preDeliveryNoCommitScript})
		store := &captureLogStore{}
		token := preDeliveryBPSJWT("upstream-bps")
		refresh := "rt-bps"
		upstreamAccount := "upstream-bps"
		tpl, acc := preDeliveryBPSAccount(20, &domain.AccountExt{
			AccountID: 20, CredentialType: credential.TypeBPS,
			CodexAccountID: &upstreamAccount, CodexOAuthToken: &token, CodexOAuthRefreshToken: &refresh,
			BPSProfile: []byte(preDeliveryBPSProfileJSON),
		})
		p, _, table := preDeliveryMixedProxy(t, up.URL, tpl, acc, store)
		mr := miniredis.RunT(t)
		rdb := redis.NewClient(&redis.Options{Addr: mr.Addr(), ContextTimeoutEnabled: true})
		t.Cleanup(func() { _ = rdb.Close() })
		p.bps = sdkbridge.NewBPSWithTable(rdb, table, nil)
		t.Cleanup(func() { _ = p.bps.Close() })
		pinPreDeliveryRoute(p, 10, 20)
		srv, serverLogs := newPreDeliveryObservedServer(t, p)

		resp, body := postPreDeliveryServer(t, srv, `{"model":"gpt-4o","input":[42],"stream":true}`)
		require.Equal(t, 1, u.attempts())
		require.Equal(t, http.StatusBadRequest, resp.StatusCode,
			"未提交 ⇒ 逐字保持既有 400 JSON；body=%q", body)
		require.Contains(t, body, "invalid request body", "body=%q", body)
		require.Contains(t, body, `"type":"gateway_error"`, "body=%q", body)
		require.NotContains(t, body, "event: error", "未提交 ⇒ 不写 SSE 错误帧；body=%q", body)
		require.NotContains(t, serverLogs.String(), "superfluous response.WriteHeader")
	})

	t.Run("对照组：未提交时 codex 本地拒绝仍写 400 JSON", func(t *testing.T) {
		testHealthSink.reset()
		up, u := newPreDeliveryUpstream(t, "/v1/responses",
			preDeliveryReply{status: 200, body: preDeliveryNoCommitScript})
		store := &captureLogStore{}
		tpl, acc := preDeliveryCodexAccount(20)
		p, _, _ := preDeliveryMixedProxy(t, up.URL, tpl, acc, store)
		p.codex = sdkbridge.NewCodex(nil, testEgressPool(nil), sdkbridge.NewClientTable(), sdkbridge.RotationDeps{})
		pinPreDeliveryRoute(p, 10, 20)
		srv, serverLogs := newPreDeliveryObservedServer(t, p)

		resp, body := postPreDeliveryServer(t, srv, `{"model":"gpt-4o","input":42,"stream":true}`)
		require.Equal(t, 1, u.attempts())
		require.Equal(t, http.StatusBadRequest, resp.StatusCode,
			"未提交 ⇒ 逐字保持既有 400 JSON；body=%q", body)
		require.JSONEq(t, codexInvalidBodyWant, body, "未提交 codex 本地拒绝体逐字不变")
		require.Equal(t, "application/json", resp.Header.Get("Content-Type"))
		require.NotContains(t, serverLogs.String(), "superfluous response.WriteHeader")
	})
}
