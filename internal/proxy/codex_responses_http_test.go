// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package proxy

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"

	"github.com/is7qin/c3api/internal/api"
	"github.com/is7qin/c3api/internal/credential"
	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/internal/identitypool"
	"github.com/is7qin/c3api/internal/rule"
	"github.com/is7qin/c3api/internal/scheduler"
	"github.com/is7qin/c3api/internal/sdkbridge"
	"github.com/is7qin/c3api/internal/usage"
	"github.com/is7qin/c3api/pkg/aiclient"
	"github.com/is7qin/c3api/pkg/logx"
)

// testProxyLog 测试期注入的代理 logger（上游拒绝观测 / 判死 WARN 断言用）：
// nil = 生产形态之外的最小装配（不记日志）。与 testRuleSink / testEgressRoundTripper
// 同款包级钩子——本仓测试全串行（t.Parallel=0），用例成对设置/复位。
var testProxyLog *logx.Logger

// --- codex 类型 resp HTTP 路径本地 mock 上游测试 ---
// 真实上游不可控面（401 轮转 / 信封 / 帧规格）用本地可编程 mock 覆盖；真实凭据
// e2e（happy path / 计费落库）在 pg_codex_responses_http_test.go。

// 事件 fixture（对齐当前 Responses：created / output_item.done / completed；
// usage 在 response.usage，五计数含 cache 明细）。SDK 聚合器从
// response.output_item.done 提取 item（合成体 output 只含 item）。
const (
	t6RespCreated = `{"type":"response.created","response":{"id":"resp_t6","object":"response","status":"in_progress","model":"gpt-5.6"}}`
	// t6RespDelta 真实内容帧（delta）：车道 sawContent 的唯一判据面，也是
	// sserelay 前导帧暂存（spec sse-predelivery-failover）的释放点——「已交付」
	// 语义的用例必须先过这一帧，否则前导帧会被暂存后整体丢弃。
	t6RespDelta  = `{"type":"response.output_text.delta","item_id":"msg_1","output_index":0,"content_index":0,"delta":"Hello"}`
	t6RespItem   = `{"id":"msg_1","status":"completed","type":"message","role":"assistant","content":[{"type":"output_text","text":"Hello"}]}`
	t6RespItemEv = `{"type":"response.output_item.done","item":` + t6RespItem + `}`
	t6RespUsage  = `{"input_tokens":10,"output_tokens":20,"total_tokens":30,"input_tokens_details":{"cached_tokens":2,"cache_write_tokens":4}}`
	t6RespDone   = `{"type":"response.completed","response":{"id":"resp_t6","object":"response","status":"completed","usage":` + t6RespUsage + `}}`
)

// codexHTTPUpstream codex 类型 resp HTTP 路径 mock 上游（/v1/responses 端点）：
// 记录鉴权头/请求体/turn-state 请求头；步骤按序弹出（耗尽重复最后一步）——
// 200 步 → 逐 events 发 SSE data: 行 + [DONE]；非 200 → JSON 错误体；步骤
// turnState 非空 → 200 响应头签发 x-codex-turn-state（断言面）。
type codexHTTPUpstream struct {
	mu         sync.Mutex
	calls      int
	paths      []string // 每次请求的 r.URL.Path（上游端点断言）
	auths      []string
	bodies     [][]byte
	turnStates []string // 每次请求的 x-codex-turn-state 请求头
	steps      []codexHTTPStep
	last       codexHTTPStep
}

type codexHTTPStep struct {
	status int
	events []string // SSE data 载荷（status==200 时逐行下发 + [DONE]）
	// raw 逐字下发的 SSE 片段（写在 events 之前；用于注释帧等无法用 data: 载荷
	// 表达的形态——例如 spec sse-predelivery-failover 里「上游注释帧 ⇒ 网关心跳」
	// 的确定性提交手段）。
	raw  []string
	body string // 非 200 错误体
	// turnState 响应头签发值（非空 → 200 响应携带 x-codex-turn-state——
	// mock 上游签发面）。
	turnState string
}

func newCodexHTTPUpstream(t *testing.T, steps ...codexHTTPStep) (*httptest.Server, *codexHTTPUpstream) {
	t.Helper()
	c := &codexHTTPUpstream{last: codexHTTPStep{status: 500, body: `{}`}}
	if len(steps) > 0 {
		c.steps = steps
		c.last = steps[len(steps)-1]
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b := readFakeUpstreamBody(r)
		c.mu.Lock()
		c.calls++
		c.paths = append(c.paths, r.URL.Path)
		c.auths = append(c.auths, r.Header.Get("Authorization"))
		c.bodies = append(c.bodies, b)
		c.turnStates = append(c.turnStates, r.Header.Get("x-codex-turn-state"))
		step := c.last
		if len(c.steps) > 0 {
			step = c.steps[0]
			c.steps = c.steps[1:]
			c.last = step
		}
		c.mu.Unlock()
		if step.status != http.StatusOK {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(step.status)
			_, _ = w.Write([]byte(step.body))
			return
		}
		if step.turnState != "" {
			w.Header().Set("x-codex-turn-state", step.turnState)
		}
		w.Header().Set("Content-Type", "text/event-stream")
		f := w.(http.Flusher)
		for _, raw := range step.raw {
			_, _ = io.WriteString(w, raw)
			f.Flush()
		}
		for _, ev := range step.events {
			_, _ = io.WriteString(w, "data: "+ev+"\n\n")
			f.Flush()
		}
		_, _ = io.WriteString(w, "data: [DONE]\n\n")
		f.Flush()
	}))
	t.Cleanup(srv.Close)
	return srv, c
}

func (c *codexHTTPUpstream) callsN() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.calls
}

func (c *codexHTTPUpstream) path(i int) string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.paths[i]
}

func (c *codexHTTPUpstream) auth(i int) string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.auths[i]
}

func (c *codexHTTPUpstream) body(i int) []byte {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.bodies[i]
}

func (c *codexHTTPUpstream) turnState(i int) string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.turnStates[i]
}

// uuidv7Re UUIDv7 格式（8-4-4-4-12 十六进制，version 位 = 7——SDK NewUUIDv7
// 产物；client_metadata.turn_id 断言面）。
var uuidv7Re = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-7[0-9a-f]{3}-[0-9a-f]{4}-[0-9a-f]{12}$`)

func isUUIDv7(s string) bool { return uuidv7Re.MatchString(s) }

// codexPATExt 构造 codex-pat 账号扩展（PAT 静态凭据——无 oauth 列）。
func codexPATExt(accountID int64, pat string) *domain.AccountExt {
	return &domain.AccountExt{
		AccountID: accountID, CredentialType: credential.TypeCodexPAT, CodexPATKey: &pat,
	}
}

// codexRespProxyOption 模板/账号/调度器配置微调面（变参——既有调用点零改动）。
// 第三个参数是本次 fixture 的调度器配置快照：轮换策略（如 G6 的 wmax=1）是
// 构造期参数，不能在调度器建好之后回写。
type codexRespProxyOption func(tpl *domain.Template, acc *domain.Account, schedCfg *scheduler.Config)

// withCodexResponsesTransport 在模板上设置出站传输开关（快照原值透传面）。
func withCodexResponsesTransport(tr domain.CodexResponsesTransport) codexRespProxyOption {
	return func(tpl *domain.Template, _ *domain.Account, _ *scheduler.Config) { tpl.CodexResponsesTransport = tr }
}

// withCodexIdentitySlots 设定账号 MaxConcurrency（= codex 伪装身份槽位池容量 K）。
//
// turn-state 是**会话级**的（sdkbridge G3，键 = installation|session|thread，其中
// session/thread 取自本次请求认领的槽），而槽位池的 claim 是 round-robin：K>1 时
// 相邻两次请求会落到不同 thread ⇒ 那是**不同会话**，本就不该继承上一个 ts。
// 需要"同轮续传"语义的用例必须把 K 钉成 1（一条槽 = 一个会话）。
func withCodexIdentitySlots(n int) codexRespProxyOption {
	return func(_ *domain.Template, acc *domain.Account, _ *scheduler.Config) { acc.MaxConcurrency = n }
}

// withCodexRotatePolicy 注入调度器的 codex 轮换策略（会话池建会话时采样）。
//
// 用途（G6 “取消不推进”的行为观测）：策略 WMax=1 时，**任何**推进都会在一个
// 窗口内（48–96 轮）把线程退掉；所以“大量取消之后线程与 window 不变”就是
// “取消不推进”的可观测形式，不需要读会话私有计数器。
func withCodexRotatePolicy(p identitypool.Policy) codexRespProxyOption {
	return func(_ *domain.Template, _ *domain.Account, schedCfg *scheduler.Config) { schedCfg.RotatePolicy = p }
}

// newTestCodexRespProxy 构造 codex 类型 resp HTTP 测试代理：模板（credType 类
// 型 + openai-responses 格式 + gpt-4o；mapping = 模板 ModelMapping——nil = 无
// 映射）+ 携带 Ext 的账号（同组 10，可多账号）+ 装配适配层（统一失效回调走
// 真实处理链——fakeFailureStore 落库替身 + 真实调度器 FailAccount 摘除）。
// Codex 端点归 SDK 官方默认（transport seam 重写到 mock 上游）。
// bill 为计费钩子（nil = 计费全关）；opts 为模板微调（如出站传输开关）。
func newTestCodexRespProxy(t *testing.T, credType credential.Type, accounts map[int64]*domain.AccountExt, upstream string, mapping map[string]domain.ModelMappingEntry, bill *BillingHooks, logs *captureLogStore, opts ...codexRespProxyOption) (*Proxy, *fakeFailureStore) {
	t.Helper()
	p, store, _ := newTestCodexRespProxyAccs(t, credType, accounts, upstream, mapping, bill, logs, opts...)
	return p, store
}

// 健康读回钩子（仅测试，默认 nil = 生产形态不变）：testRuleSink 替换规则 sink
// （用来接生产同款 LatchSink），testRuntimeHealth 交给调度器（取用准入门）。
// 本仓测试全串行（t.Parallel=0），包级钩子与 testHealthSink 同款前提；用例
// 必须自行 t.Cleanup 复位。
var (
	testRuleSink      rule.HealthSink
	testRuntimeHealth *scheduler.RuntimeHealth
	// testEgressRoundTripper 替换 fixture 的出网 transport（默认 nil = 官方 codex
	// 端点白名单改写版）。存在的理由只有一条：siwc 打**平台面**
	// （`https://api.openai.com/v1/responses`），而官方改写版的白名单只收 codex
	// 后端面 URL——把平台面 URL 加进那个白名单会放宽整包的出网纪律面，所以改由用例
	// 自带 transport 并自行钉住它允许哪些 URL。本仓测试全串行（t.Parallel=0），
	// 与 testRuleSink 同款前提：用例必须自行 t.Cleanup 复位。
	testEgressRoundTripper http.RoundTripper
	// testConversations 替换 fixture 的会话簿（默认 nil = 未装配，生产形态不变）。
	// 存在的理由只有一条：验证「siwc 选中 ⇒ 会话簿零参与」需要一个**已装配**的会话簿
	// 作对照——没有它，`bookRequest` 的 false 只能证明"没装簿"，证明不了"有能力位拦着"。
	// 与 testEgressRoundTripper 同款前提：用例必须自行 t.Cleanup 复位。
	testConversations *sdkbridge.Book
	// testCodexWarnGate 仅用来在 Allow 取时钟时观察收尾顺序。
	testCodexWarnGate *sdkbridge.WarnGate
)

// newTestCodexRespProxyAccs 同上，额外返回账号快照集合（用例要改 ext 后 reload）。
func newTestCodexRespProxyAccs(t *testing.T, credType credential.Type, accounts map[int64]*domain.AccountExt, upstream string, mapping map[string]domain.ModelMappingEntry, bill *BillingHooks, logs *captureLogStore, opts ...codexRespProxyOption) (*Proxy, *fakeFailureStore, map[int64][]*domain.Account) {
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
	// 规则 sink / 健康状态机注入点（仅测试，默认 nil = 生产形态不变）：默认 sink 是
	// testHealthSink（只记录投递），调度器不装配 RuntimeHealth。需要读回**真实**健康
	// 状态（StateRetryAfter / EffectiveState）的用例成对设置这两个钩子——本仓测试
	// 全串行（t.Parallel=0），包级钩子与 testHealthSink 同款前提。
	ruleSink := rule.HealthSink(testHealthSink)
	if testRuleSink != nil {
		ruleSink = testRuleSink
	}
	re := rule.New(rule.Config{}, &fakeRuleStore{rules: map[int64]domain.Rule{}, next: 1}, nil, ruleSink, nil)
	require.NoError(t, re.Reload(context.Background()))
	// 出口池：调度器快照与 codex 适配层用**同一个**（M3 起 codex 客户端的
	// transport 取自 sel.Egress.HTTP().Transport，两者不同源就等于没接线——
	// 请求会绕过测试替身直接打真实 codex 端点）。
	rt := testEgressRoundTripper
	if rt == nil {
		rt = newProxyOfficialRewriteTransportWithAssert(t, upstream)
	}
	egPool := testEgressPool(rt)
	// 线程退役与配置批次（活跃集 + 账号删除）出口与生产同形：**先构造共享的传输
	// 资源表**，同一实例分别交给调度器与适配层——不做晚绑定回填（AGENTS.md）。
	codexClients := sdkbridge.NewClientTable()
	schedCfg.Egress = egPool
	schedCfg.RetireThread = codexClients.RetireThread
	schedCfg.ClientResources = codexClients
	sched := scheduler.New(schedCfg, noopLoader{accs: accs}, re, testRuntimeHealth, nil, nil, nil)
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
	store := &fakeFailureStore{}
	failure := sdkbridge.NewFailureHandler(sdkbridge.FailureDeps{Store: store, Failer: sched, Log: nil})
	// 错误明细 worker（4xx/fatal/network 失败行走 err_logs 分表——routeLog
	// 语义：失败行不入 usage_logs；短 FlushInterval 快速落袋供断言）。
	errlogW := usage.NewErrLogWorker(usage.ErrLogConfig{
		QueueSize: 4096, BatchSize: 100,
		FlushInterval: 20 * time.Millisecond,
	}, logs, nil)
	wctx, wcancel := context.WithCancel(context.Background())
	require.NoError(t, errlogW.Start(wctx))
	t.Cleanup(func() { wcancel(); _ = errlogW.Close(context.Background()) })
	codexAdapter := sdkbridge.NewCodex(failure, egPool, codexClients, sdkbridge.RotationDeps{Log: testProxyLog}, sdkbridge.Options{InstanceSrc: "fixture", WarnGate: testCodexWarnGate})
	p := New(cfg, sched, rec, clients, auth, testProxyLog, bill, errlogW, Deps{Codex: codexAdapter, Conversations: testConversations})
	return p, store, accs
}

// postResponses 向网关发 /v1/responses 请求（Bearer ck-1），返回响应。
func postResponses(t *testing.T, srv *httptest.Server, body string) *http.Response {
	t.Helper()
	req, err := http.NewRequest(http.MethodPost, srv.URL+"/v1/responses", strings.NewReader(body))
	require.NoError(t, err)
	req.Header.Set("Authorization", "Bearer ck-1")
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	return resp
}

// postResponsesWithHeaders 同 postResponses，额外带一组入口头（平台面/亲和用例要
// 带 `Thread-Id` 之类的对话类头；`Authorization` 与 `Content-Type` 由本函数写死）。
func postResponsesWithHeaders(t *testing.T, srv *httptest.Server, body string, hdr map[string]string) *http.Response {
	t.Helper()
	req, err := http.NewRequest(http.MethodPost, srv.URL+"/v1/responses", strings.NewReader(body))
	require.NoError(t, err)
	req.Header.Set("Authorization", "Bearer ck-1")
	req.Header.Set("Content-Type", "application/json")
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	return resp
}

// TestCodexResponsesSlotIdentitySequentialAcquireDistinctThread 端到端：同账号
// 两个在途请求重叠（上游阻塞至两槽均被占用）→ 上游见**不同**
// session/thread/window（槽位池一请求一槽）。
//
// 预留**串行**申请（先占稳 A、再发 B——B 预留时 A 只持有槽位、无并发写者，
// concurrency CAS 恒成功）：同账号真并发预留会撞 concurrency CAS 的保守拒绝
// （既有行为，非本特性引入；消除它需产线改动，超出本测试范围）。故断言覆盖的
// 语义是"A 持槽期间 B 必得不同槽"，**非**"并发预留竞争"。
func TestCodexResponsesSlotIdentitySequentialAcquireDistinctThread(t *testing.T) {
	const n = 2
	var (
		mu       sync.Mutex
		sessions []string
		windows  []string
		ready    = make(chan struct{}, n)
		release  = make(chan struct{})
	)
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b := readFakeUpstreamBody(r)
		cm := gjson.GetBytes(b, "client_metadata")
		mu.Lock()
		sessions = append(sessions, cm.Get("session_id").String())
		windows = append(windows, cm.Get("x-codex-window-id").String())
		mu.Unlock()
		// 阻塞至释放：制造两请求同时占用两槽。
		ready <- struct{}{}
		<-release
		w.Header().Set("Content-Type", "text/event-stream")
		f := w.(http.Flusher)
		for _, ev := range []string{t6RespCreated, t6RespItemEv, t6RespDone} {
			_, _ = io.WriteString(w, "data: "+ev+"\n\n")
			f.Flush()
		}
		_, _ = io.WriteString(w, "data: [DONE]\n\n")
		f.Flush()
	}))
	var releaseOnce sync.Once
	fire := func() { releaseOnce.Do(func() { close(release) }) }
	defer func() {
		fire() // 释放任何仍在阻塞的 handler，避免 Close 挂起
		up.Close()
	}()
	p, _ := newTestCodexRespProxy(t, credential.TypeCodexPAT,
		map[int64]*domain.AccountExt{10: codexPATExt(10, "pat-1")}, up.URL, nil, nil, &captureLogStore{})
	srv := httptest.NewServer(AIRouter(p))
	defer srv.Close()

	var wg sync.WaitGroup
	start := func() {
		wg.Go(func() {
			resp := postResponses(t, srv, `{"model":"gpt-4o","input":"hi"}`)
			_, _ = io.Copy(io.Discard, resp.Body)
			resp.Body.Close()
		})
	}
	start()
	waitCodexSlotReady(t, ready)
	start()
	waitCodexSlotReady(t, ready)
	fire()
	wg.Wait()

	mu.Lock()
	defer mu.Unlock()
	require.Len(t, sessions, n)
	require.Len(t, windows, n)
	require.Len(t, uniqueStrings(sessions), n, "同账号重叠请求 → 上游见不同 session/thread")
	require.Len(t, uniqueStrings(windows), n, "window 随 thread 各不相同")
	for _, s := range sessions {
		require.True(t, isUUIDv7(s), "槽身份为 UUIDv7：%s", s)
	}
}

func waitCodexSlotReady(t *testing.T, ch <-chan struct{}) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(5 * time.Second):
		t.Fatal("上游未在期限内收到请求（槽未占稳）")
	}
}

func uniqueStrings(in []string) map[string]struct{} {
	out := make(map[string]struct{}, len(in))
	for _, s := range in {
		out[s] = struct{}{}
	}
	return out
}

// TestCodexResponsesMockNonstreamComposite 非流式主流程（oauth + ModelMapping）：
// SDK 合成体透传（网关侧断言）+ setModel 改写落位（wire model = 映射模型）+
// stream:true 注入 + 合成体顶层 usage 五计数（非流式路径）+ cred 传递（Bearer
// at-10）。
func TestCodexResponsesMockNonstreamComposite(t *testing.T) {
	up, upc := newCodexHTTPUpstream(t, codexHTTPStep{status: 200, events: []string{t6RespCreated, t6RespItemEv, t6RespDone}})
	defer up.Close()
	store := &captureLogStore{}
	p, _ := newTestCodexRespProxy(t, credential.TypeCodexOAuth,
		map[int64]*domain.AccountExt{10: codexOAuthExt(10, "at-10", "rt-10")},
		up.URL, map[string]domain.ModelMappingEntry{"gpt-4o": {MappedModel: "gpt-5.6", Mode: domain.ModelMappingModeExplicit}}, nil, store)

	srv := httptest.NewServer(AIRouter(p))
	defer srv.Close()
	resp := postResponses(t, srv, `{"model":"gpt-4o","input":"hi"}`)
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	require.Equal(t, http.StatusOK, resp.StatusCode)
	require.Equal(t, "application/json", resp.Header.Get("Content-Type"))
	want := `{"id":"resp_t6","object":"response","status":"completed","output":[` + t6RespItem + `],"usage":` + t6RespUsage + `}`
	require.Equal(t, want, string(b), "合成体透传（id/output 流序/usage 原样）")

	// wire 断言：setModel 改写（映射 gpt-4o → gpt-5.6 落位）+ stream:true
	// 注入（SDK 无条件覆盖）+ input 规范化 + 凭据传递
	upc.mu.Lock()
	defer upc.mu.Unlock()
	require.Equal(t, 1, upc.calls)
	require.Equal(t, "Bearer at-10", upc.auths[0], "cred 传递断言（oauth 初始 at）")
	require.Equal(t, "gpt-5.6", gjson.GetBytes(upc.bodies[0], "model").String(), "setModel 改写生效（ModelMapping 对 codex 账号不静默失效）")
	if !gjson.GetBytes(upc.bodies[0], "stream").Bool() {
		t.Fatalf("非流式 wire 必须 stream:true（SDK 注入）, body = %s", upc.bodies[0])
	}
	require.JSONEq(t, `[{"type":"message","role":"user","content":[{"type":"input_text","text":"hi"}]}]`,
		gjson.GetBytes(upc.bodies[0], "input").Raw, "字符串 input 规范成一条 user 消息（SDK 整形）")

	// 伪装身份注入：installation_id（account_ext 账号级稳定项）+ session/thread/
	// window（运行时槽身份——UUIDv7；session 是**持久**会话、thread 是当前线程，
	// window={thread}:0）+ turn_id 自动 UUIDv7（SDK 恒带面）。
	cm := gjson.GetBytes(upc.bodies[0], "client_metadata")
	require.Equal(t, "inst-"+strings.Repeat("0", 32), cm.Get("x-codex-installation-id").String(), "installation_id（ext 账号级）注入")
	require.True(t, isUUIDv7(cm.Get("turn_id").String()), "turn_id UUIDv7 格式（SDK 自动）")
	sessID := cm.Get("session_id").String()
	threadID := cm.Get("thread_id").String()
	require.True(t, isUUIDv7(sessID), "session_id = 槽位**持久**会话（UUIDv7）")
	require.True(t, isUUIDv7(threadID), "thread_id = 当前线程（UUIDv7）")
	require.NotEqual(t, sessID, threadID, "session 与 thread 是两个身份（槽位路径不再有 session==thread 的根线程语义）")
	require.Equal(t, threadID+":0", cm.Get("x-codex-window-id").String(), "window={thread}:{n}")

	// usage 断言（非流式：合成体 Raw 顶层解析）
	require.NoError(t, p.rec.Close(context.Background()))
	store.mu.Lock()
	defer store.mu.Unlock()
	require.Len(t, store.logs, 1)
	lg := store.logs[0]
	require.Equal(t, domain.ErrNone, lg.ErrorType)
	require.Equal(t, http.StatusOK, lg.StatusCode)
	require.Equal(t, int64(4), lg.InputTokens, "可计费输入 = 线上 input 10 − cached 2 − cache_write 4（P0-2 归一）")
	require.Equal(t, int64(20), lg.OutputTokens)
	require.Equal(t, int64(30), lg.TotalTokens)
	require.Equal(t, int64(2), lg.CacheReadTokens)
	require.Equal(t, int64(4), lg.CacheCreationTokens)
	require.Equal(t, domain.FormatOpenAIResponses, lg.Format)
	require.Equal(t, "gpt-4o", lg.Model)
	require.Equal(t, "gpt-5.6", lg.MappedModel, "映射后模型落 MappedModel")
	ri, ok := p.sched.Runtime(10)
	require.True(t, ok)
	require.Zero(t, ri.Concurrency, "成功路径必须释放并发槽")
}

// TestCodexResponsesNonstreamTimeout 非流式超时：黑洞上游（接受请求
// 永不回体）→ UpstreamTimeout 包 ctx 超时触发 → 连接级错误转移 → 耗尽 502；
// 请求在超时窗口内完成（TCP 黑洞读停滞不无限挂起——并发槽/连接/goroutine 不
// 被占用，failover 可转移）。
func TestCodexResponsesNonstreamTimeout(t *testing.T) {
	// release 放行黑洞 handler 返回（服务端不可观测客户端断连——Go http 服务
	// 端 handler 阻塞期不处理 FIN，r.Context() 不触发；客户端侧连接已被 transport
	// 关闭，非泄漏）。
	release := make(chan struct{})
	defer close(release)
	blackhole := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-r.Context().Done():
		case <-release:
		}
	}))
	t.Cleanup(blackhole.Close)
	store := &captureLogStore{}
	p, _ := newTestCodexRespProxy(t, credential.TypeCodexPAT,
		map[int64]*domain.AccountExt{10: codexPATExt(10, "pat-10")},
		blackhole.URL, nil, nil, store)
	p.cfg.UpstreamTimeout = 200 * time.Millisecond // 缩短超时窗口（fixture 默认 5s）

	srv := httptest.NewServer(AIRouter(p))
	defer srv.Close()
	start := time.Now()
	resp := postResponses(t, srv, `{"model":"gpt-4o","input":"hi"}`)
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	require.Less(t, time.Since(start), 5*time.Second, "黑洞上游必须超时返回（不无限挂起）")
	require.Equal(t, http.StatusBadGateway, resp.StatusCode, "超时 → 连接级 → 耗尽 502")
	require.Contains(t, string(b), "Upstream request failed")
	waitStoreLogs(t, store, 1)
	store.mu.Lock()
	defer store.mu.Unlock()
	require.Equal(t, domain.ErrTimeout, store.logs[0].ErrorType,
		"非流式零帧网关预算到期 ⇒ timeout（旧实现记 network）")
	require.Zero(t, store.logs[0].StatusCode)
}

// codexRawUpstream codex 直连 verbatim mock 上游：把 raw 逐字节写出（可含
// event: 行 / 多行 data），记录鉴权头与请求体。
type codexRawUpstream struct {
	mu      sync.Mutex
	calls   int
	auths   []string
	bodies  [][]byte
	headers []http.Header // 出网头快照（平台面封闭头集断言用；按调用序）
}

func newCodexRawSSEUpstream(t *testing.T, raw string) (*httptest.Server, *codexRawUpstream) {
	t.Helper()
	c := &codexRawUpstream{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b := readFakeUpstreamBody(r)
		c.mu.Lock()
		c.calls++
		c.auths = append(c.auths, r.Header.Get("Authorization"))
		c.bodies = append(c.bodies, b)
		c.headers = append(c.headers, r.Header.Clone())
		c.mu.Unlock()
		w.Header().Set("Content-Type", "text/event-stream")
		f := w.(http.Flusher)
		_, _ = io.WriteString(w, raw)
		f.Flush()
	}))
	t.Cleanup(srv.Close)
	return srv, c
}

func (c *codexRawUpstream) callsN() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.calls
}

func (c *codexRawUpstream) auth(i int) string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.auths[i]
}

func (c *codexRawUpstream) body(i int) []byte {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.bodies[i]
}

// header 第 i 次出网请求的头快照（未规范化改写：`session_id` 与 `session-id` 在
// 这里仍是两个不同的键，正是平台面/codex 面判据要区分的东西）。
func (c *codexRawUpstream) header(i int) http.Header {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.headers[i]
}

// codexRawVerbatimSSE codex 直连 verbatim 上游原始 SSE：含 event: 行与**多行
// data**（output_item.done 的 data 分两行）——直连必须逐字节透传（不重帧、
// 不补 [DONE]，上游自带）。
var codexRawVerbatimSSE = "event: response.created\n" +
	"data: " + t6RespCreated + "\n" +
	"\n" +
	"event: response.output_item.done\n" +
	"data: {\"type\":\"response.output_item.done\",\n" +
	"data: \"item\":" + t6RespItem + "}\n" +
	"\n" +
	"event: response.completed\n" +
	"data: " + t6RespDone + "\n" +
	"\n" +
	"data: [DONE]\n" +
	"\n"

// TestCodexResponsesMockStreamPassthrough 流式主流程（PAT 静态直连）：直连
// **逐字节 verbatim**——上游原始 SSE（含 event: 行与多行 data）原样透传，网关
// 不重帧、不补 [DONE]（上游自带）；usage 顶层嗅探（completed 帧五计数）；
// stream:true 原样透传（wire 保持客户端值）；PAT cred 传递。
func TestCodexResponsesMockStreamPassthrough(t *testing.T) {
	up, upc := newCodexRawSSEUpstream(t, codexRawVerbatimSSE)
	defer up.Close()
	store := &captureLogStore{}
	p, _ := newTestCodexRespProxy(t, credential.TypeCodexPAT,
		map[int64]*domain.AccountExt{10: codexPATExt(10, "pat-10")},
		up.URL, nil, nil, store)

	srv := httptest.NewServer(AIRouter(p))
	defer srv.Close()
	resp := postResponses(t, srv, `{"model":"gpt-4o","stream":true,"input":"hi"}`)
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	require.Equal(t, http.StatusOK, resp.StatusCode)
	require.Equal(t, "text/event-stream", resp.Header.Get("Content-Type"))
	require.Equal(t, codexRawVerbatimSSE, string(b), "直连逐字节 verbatim（event: 行 + 多行 data + [DONE] 原样）")

	// wire 断言：stream:true 原样透传（客户端已带）+ PAT 凭据
	require.Equal(t, 1, upc.callsN())
	require.Equal(t, "Bearer pat-10", upc.auth(0), "PAT 静态直连（cred 传递断言）")
	if !gjson.GetBytes(upc.body(0), "stream").Bool() {
		t.Fatalf("客户端已带 stream:true 应原样透传, body = %s", upc.body(0))
	}
	require.Equal(t, "gpt-4o", gjson.GetBytes(upc.body(0), "model").String(), "未映射 → 模型不改写")
	// 未配置 identity（codexPATExt 无身份列）→ 仍恒带 turn_id（最小面）
	cm := gjson.GetBytes(upc.body(0), "client_metadata")
	require.True(t, isUUIDv7(cm.Get("turn_id").String()), "未配置 identity 仍注入自动 turn_id")
	require.False(t, cm.Get("x-codex-installation-id").Exists(), "未配置不注入静态键")

	// usage 断言（流式：fn 嗅探 response.completed 的 response.usage）
	require.NoError(t, p.rec.Close(context.Background()))
	store.mu.Lock()
	defer store.mu.Unlock()
	require.Len(t, store.logs, 1)
	lg := store.logs[0]
	require.Equal(t, domain.ErrNone, lg.ErrorType)
	require.Equal(t, http.StatusOK, lg.StatusCode)
	require.Equal(t, int64(4), lg.InputTokens, "可计费输入 = 10 − cached 2 − cache_write 4（P0-2 归一）")
	require.Equal(t, int64(20), lg.OutputTokens)
	require.Equal(t, int64(30), lg.TotalTokens)
	require.Equal(t, int64(2), lg.CacheReadTokens)
	require.Equal(t, int64(4), lg.CacheCreationTokens)
	require.Equal(t, domain.FormatOpenAIResponses, lg.Format)
	require.NotNil(t, lg.TTFTMS, "TTFT 在唯一写出前 seam 采样")
	ri, ok := p.sched.Runtime(10)
	require.True(t, ok)
	require.Zero(t, ri.Concurrency, "成功路径必须释放并发槽")
}

// t6RespCallEv 工具调用输出事件 fixture（轮边界判定面——item.type
// function_call → 轮继续信号）。
const t6RespCallEv = `{"type":"response.output_item.done","item":{"id":"call_1","status":"completed","type":"function_call","name":"shell","arguments":"{}","call_id":"call_1"}}`

// postResponsesTS 向网关发 /v1/responses 请求并携带 x-codex-turn-state 头
// （透传优先断言面；空 = 不带头）。
func postResponsesTS(t *testing.T, srv *httptest.Server, body, turnState string) *http.Response {
	t.Helper()
	req, err := http.NewRequest(http.MethodPost, srv.URL+"/v1/responses", strings.NewReader(body))
	require.NoError(t, err)
	req.Header.Set("Authorization", "Bearer ck-1")
	req.Header.Set("Content-Type", "application/json")
	if turnState != "" {
		req.Header.Set("x-codex-turn-state", turnState)
	}
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	return resp
}

// TestCodexResponsesSlotTurnStateNeverSent（G3b）：槽位路径既不发送也不捕获
// turn-state：上游连续签发 ts，网关任何请求都不带；身份头/连接复用照常。
func TestCodexResponsesSlotTurnStateNeverSent(t *testing.T) {
	up, upc := newCodexHTTPUpstream(t,
		codexHTTPStep{status: 200, events: []string{t6RespCreated, t6RespItemEv, t6RespDone}, turnState: "ts-1"},
		codexHTTPStep{status: 200, events: []string{t6RespCreated, t6RespItemEv, t6RespDone}, turnState: "ts-2"},
		codexHTTPStep{status: 200, events: []string{t6RespCreated, t6RespItemEv, t6RespDone}, turnState: "ts-3"})
	defer up.Close()
	p, _ := newTestCodexRespProxy(t, credential.TypeCodexPAT,
		map[int64]*domain.AccountExt{10: codexPATExt(10, "pat-10")},
		up.URL, nil, nil, &captureLogStore{}, withCodexIdentitySlots(1))

	// 客户端自带 ts 也不参与（身份来自会话，不是入站请求）：仍是 ""
	srv := httptest.NewServer(AIRouter(p))
	defer srv.Close()

	for range 3 {
		resp := postResponsesTS(t, srv, `{"model":"gpt-4o","input":"hi"}`, "client-ts")
		b, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		require.Equal(t, http.StatusOK, resp.StatusCode, string(b))
	}

	require.Equal(t, 3, upc.callsN())
	threads := map[string]bool{}
	for i := range 3 {
		require.Equal(t, "", upc.turnState(i), "槽位路径任何请求都不带 ts（含客户端自带）")
		cm := gjson.GetBytes(upc.body(i), "client_metadata")
		require.NotEmpty(t, cm.Get("thread_id").String(), "身份注入照常（只是不带 ts）")
		require.False(t, cm.Get("x-codex-turn-state").Exists(), "帧内也不出现 ts")
		threads[cm.Get("thread_id").String()] = true
	}
	require.Len(t, threads, 1, "单槽单会话：三次请求同一 thread")
}

// TestCodexResponses401RotateFailover 401 非判死 → SDK 单飞 refresh → 自动重试
// 一次成功（oauth 轮转形态：新旧 at 序列断言）。
func TestCodexResponses401RotateFailover(t *testing.T) {
	var mu sync.Mutex
	var auths []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		auths = append(auths, r.Header.Get("Authorization"))
		mu.Unlock()
		if r.Header.Get("Authorization") == "Bearer at-10" {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"error":{"type":"invalid_request_error"}}`))
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		f := w.(http.Flusher)
		for _, ev := range []string{t6RespCreated, t6RespItemEv, t6RespDone} {
			_, _ = io.WriteString(w, "data: "+ev+"\n\n")
			f.Flush()
		}
		_, _ = io.WriteString(w, "data: [DONE]\n\n")
		f.Flush()
	}))
	t.Cleanup(srv.Close)
	rm := newCodexWSRefreshMock(t, codexUpStep{status: 200, body: `{"access_token":"at-new","refresh_token":"rt-new"}`})
	store := &captureLogStore{}
	p, _ := newTestCodexRespProxy(t, credential.TypeCodexOAuth,
		map[int64]*domain.AccountExt{10: codexOAuthExt(10, "at-10", "rt-10")},
		srv.URL, nil, nil, store)

	gw := httptest.NewServer(AIRouter(p))
	defer gw.Close()
	resp := postResponses(t, gw, `{"model":"gpt-4o","input":"hi"}`)
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	require.Equal(t, http.StatusOK, resp.StatusCode)
	require.Equal(t, `"resp_t6"`, gjson.GetBytes(b, "id").Raw, "轮转后成功聚合")
	require.Equal(t, 1, rm.callsN(), "refresh 恰一次（单飞）")
	mu.Lock()
	require.Equal(t, []string{"Bearer at-10", "Bearer at-new"}, auths, "请求序列 = 旧 at 401 → 新 at 重试")
	mu.Unlock()
	require.NoError(t, p.rec.Close(context.Background()))
	store.mu.Lock()
	require.Len(t, store.logs, 1)
	require.Equal(t, domain.ErrNone, store.logs[0].ErrorType, "轮转后成功路径")
	store.mu.Unlock()
}

// TestCodexResponsesEnvelope4xxPassthrough 信封 4xx（403）→ 确定性拒绝透传不
// 转移：网关 403 + 原始 body 原样；Err4xx 走 err_logs；上游恰一次接触。
func TestCodexResponsesEnvelope4xxPassthrough(t *testing.T) {
	up, upc := newCodexHTTPUpstream(t, codexHTTPStep{status: 403, body: `{"detail":"Forbidden"}`})
	defer up.Close()
	store := &captureLogStore{}
	p, _ := newTestCodexRespProxy(t, credential.TypeCodexPAT,
		map[int64]*domain.AccountExt{10: codexPATExt(10, "pat-1")},
		up.URL, nil, nil, store)

	srv := httptest.NewServer(AIRouter(p))
	defer srv.Close()
	resp := postResponses(t, srv, `{"model":"gpt-4o","input":"hi"}`)
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	require.Equal(t, http.StatusBadGateway, resp.StatusCode, "无 transmit 规则 4xx → 归一 502（泄漏修复）")
	require.Contains(t, string(b), `"upstream rejected request"`, "归一固定文案")
	require.NotContains(t, string(b), "Forbidden", "上游原始 body 不得透传")
	waitStoreLogs(t, store, 1)
	store.mu.Lock()
	defer store.mu.Unlock()
	require.Equal(t, domain.Err4xx, store.logs[0].ErrorType, "4xx 失败行走 err_logs 分表")
	require.Equal(t, http.StatusForbidden, store.logs[0].StatusCode)
	require.Equal(t, 1, upc.callsN(), "4xx 确定性拒绝不转移")
}

// TestCodexResponses429Failover 信封 429 → Kind429 转移：首账号 429 → 次账号
// 成功（failover 分类不变——statusOf/upstreamBody 复用面）。
func TestCodexResponses429Failover(t *testing.T) {
	up, upc := newCodexHTTPUpstream(t,
		codexHTTPStep{status: http.StatusTooManyRequests, body: `{"error":{"message":"rate limited"}}`},
		codexHTTPStep{status: 200, events: []string{t6RespCreated, t6RespItemEv, t6RespDone}})
	defer up.Close()
	store := &captureLogStore{}
	p, _ := newTestCodexRespProxy(t, credential.TypeCodexPAT,
		map[int64]*domain.AccountExt{10: codexPATExt(10, "pat-10"), 20: codexPATExt(20, "pat-20")},
		up.URL, nil, nil, store)

	srv := httptest.NewServer(AIRouter(p))
	defer srv.Close()
	resp := postResponses(t, srv, `{"model":"gpt-4o","input":"hi"}`)
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	require.Equal(t, http.StatusOK, resp.StatusCode)
	require.Equal(t, `"resp_t6"`, gjson.GetBytes(b, "id").Raw, "failover 后成功")
	require.Equal(t, 2, upc.callsN(), "429 → 转移其它账号（恰两次上游接触）")
	require.NoError(t, p.rec.Close(context.Background()))
	store.mu.Lock()
	defer store.mu.Unlock()
	require.Len(t, store.logs, 1)
	require.Equal(t, domain.ErrNone, store.logs[0].ErrorType, "failover 后成功路径")
}

// TestCodexResponsesFatalNoRetry 裸 fatal（401 判死 token_invalidated）→ 统一
// 回调上报（账号失效标记 + 快照摘除）+ 不重试同账号：耗尽 502 + ErrNetwork；
// 上游恰一次接触；失效上报恰一次（account 10）。
func TestCodexResponsesFatalNoRetry(t *testing.T) {
	up, upc := newCodexHTTPUpstream(t, codexHTTPStep{status: 401, body: `{"error":{"code":"token_invalidated"}}`})
	defer up.Close()
	store := &captureLogStore{}
	p, recorder := newTestCodexRespProxy(t, credential.TypeCodexOAuth,
		map[int64]*domain.AccountExt{10: codexOAuthExt(10, "at-10", "rt-10")},
		up.URL, nil, nil, store)

	srv := httptest.NewServer(AIRouter(p))
	defer srv.Close()
	resp := postResponses(t, srv, `{"model":"gpt-4o","input":"hi"}`)
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	require.Equal(t, http.StatusBadGateway, resp.StatusCode, "fatal 耗尽 → 502")
	require.Contains(t, string(b), "Upstream request failed")
	require.Equal(t, 1, upc.callsN(), "判死不重试——上游恰一次接触")
	require.Equal(t, 1, recorderCalls(recorder), "统一回调恰一次")
	_, acc, _ := recorder.snapshot()
	require.Equal(t, int64(10), acc)
	ri, ok := p.sched.Runtime(10)
	require.True(t, ok)
	require.Equal(t, domain.StatusDisabled, ri.Status, "fatal → 账号失效摘除（failover 不重试同账号）")
	waitStoreLogs(t, store, 1)
	store.mu.Lock()
	defer store.mu.Unlock()
	require.Equal(t, domain.ErrNetwork, store.logs[0].ErrorType, "fatal 收尾记 code 0 ErrNetwork")
	require.Equal(t, 0, store.logs[0].StatusCode)
}

// TestCodexResponsesExtMissing 配置损坏（codex 账号缺 ext 快照）→ 连接级错误
// 转移（耗尽 502 + ErrNetwork）；不上报失效（避免 account 0 无谓上报）。
func TestCodexResponsesExtMissing(t *testing.T) {
	up, upc := newCodexHTTPUpstream(t, codexHTTPStep{status: 200, events: []string{t6RespDone}})
	defer up.Close()
	store := &captureLogStore{}
	p, recorder := newTestCodexRespProxy(t, credential.TypeCodexOAuth,
		map[int64]*domain.AccountExt{10: nil}, // ext 快照缺失（配置损坏）
		up.URL, nil, nil, store)

	srv := httptest.NewServer(AIRouter(p))
	defer srv.Close()
	resp := postResponses(t, srv, `{"model":"gpt-4o","input":"hi"}`)
	defer resp.Body.Close()
	require.Equal(t, http.StatusBadGateway, resp.StatusCode, "连接级错误耗尽 → 502")
	require.Equal(t, 0, upc.callsN(), "配置错误不触达上游")
	require.Equal(t, 0, recorderCalls(recorder), "配置错误不上报失效（account 0 无谓上报防线）")
	waitStoreLogs(t, store, 1)
	store.mu.Lock()
	defer store.mu.Unlock()
	require.Equal(t, domain.ErrNetwork, store.logs[0].ErrorType)
	require.Equal(t, 0, store.logs[0].StatusCode)
}

// TestCodexResponsesAdapterMissing 适配层未装配（SetCodex nil）→ 501 语义显式
// 拒绝（防 nil 误走凭据缺失 502；err_logs ErrBilling；上游零接触）。
func TestCodexResponsesAdapterMissing(t *testing.T) {
	up, upc := newCodexHTTPUpstream(t, codexHTTPStep{status: 200, events: []string{t6RespDone}})
	defer up.Close()
	store := &captureLogStore{}
	p, _ := newTestCodexRespProxy(t, credential.TypeCodexPAT,
		map[int64]*domain.AccountExt{10: codexPATExt(10, "pat-1")},
		up.URL, nil, nil, store)
	p.codex = nil // 装配缺失模拟（main 未 SetCodex）

	srv := httptest.NewServer(AIRouter(p))
	defer srv.Close()
	resp := postResponses(t, srv, `{"model":"gpt-4o","input":"hi"}`)
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	require.Equal(t, http.StatusNotImplemented, resp.StatusCode)
	require.Contains(t, string(b), "adapter not wired")
	require.Equal(t, 0, upc.callsN(), "未装配不触达上游")
	waitStoreLogs(t, store, 1)
	store.mu.Lock()
	defer store.mu.Unlock()
	require.Equal(t, domain.ErrBilling, store.logs[0].ErrorType, "501 本地拒绝走 err_logs")
	require.Equal(t, http.StatusNotImplemented, store.logs[0].StatusCode)
}

// TestCodexResponsesStreamEnvelope403PreFrame 首帧前 4xx 信封（修复回归：
// 头延至首个 fn 调用）：流式上游 403 → 客户端 403 + 原文案（非 200 空流 + 裸
// 错误体）；无 [DONE] 无 SSE 帧；Err4xx 记录；不转移。
func TestCodexResponsesStreamEnvelope403PreFrame(t *testing.T) {
	up, upc := newCodexHTTPUpstream(t, codexHTTPStep{status: 403, body: `{"detail":"Forbidden"}`})
	defer up.Close()
	store := &captureLogStore{}
	p, _ := newTestCodexRespProxy(t, credential.TypeCodexPAT,
		map[int64]*domain.AccountExt{10: codexPATExt(10, "pat-1")},
		up.URL, nil, nil, store)

	srv := httptest.NewServer(AIRouter(p))
	defer srv.Close()
	resp := postResponses(t, srv, `{"model":"gpt-4o","stream":true,"input":"hi"}`)
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	require.Equal(t, http.StatusBadGateway, resp.StatusCode, "首帧前 4xx 信封 → 归一 502（非 200 空流）")
	require.Equal(t, "application/json", resp.Header.Get("Content-Type"), "归一走 JSON 信封（非 text/event-stream）")
	require.Contains(t, string(b), `"upstream rejected request"`, "归一固定文案")
	require.NotContains(t, string(b), "Forbidden", "上游原始 body 不得透传（泄漏修复）")
	require.NotContains(t, string(b), "[DONE]", "信封失败无 [DONE]")
	require.NotContains(t, string(b), "data:", "信封失败无 SSE 帧")
	waitStoreLogs(t, store, 1)
	store.mu.Lock()
	defer store.mu.Unlock()
	require.Equal(t, domain.Err4xx, store.logs[0].ErrorType, "4xx 走 err_logs 分表")
	require.Equal(t, http.StatusForbidden, store.logs[0].StatusCode)
	require.Equal(t, 1, upc.callsN(), "4xx 确定性拒绝不转移")
}

// TestCodexResponsesStreamFailoverExhausted 流式 failover 耗尽（修复回归）：
// 上游恒 5xx → 客户端 502 JSON 信封（writeErr——非裸写进 SSE 体）；无 [DONE]
// 无 SSE 帧；Err5xx 记录。
func TestCodexResponsesStreamFailoverExhausted(t *testing.T) {
	up, _ := newCodexHTTPUpstream(t, codexHTTPStep{status: 500, body: `{"error":{"message":"upstream exploded"}}`})
	defer up.Close()
	store := &captureLogStore{}
	p, _ := newTestCodexRespProxy(t, credential.TypeCodexPAT,
		map[int64]*domain.AccountExt{10: codexPATExt(10, "pat-1")},
		up.URL, nil, nil, store)

	srv := httptest.NewServer(AIRouter(p))
	defer srv.Close()
	resp := postResponses(t, srv, `{"model":"gpt-4o","stream":true,"input":"hi"}`)
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	require.Equal(t, http.StatusBadGateway, resp.StatusCode, "耗尽 → 502（非 200 SSE 空流）")
	require.Equal(t, "application/json", resp.Header.Get("Content-Type"), "502 走 JSON 信封（非 text/event-stream）")
	require.Contains(t, string(b), "Upstream request failed")
	require.NotContains(t, string(b), "data:", "502 不进 SSE 体")
	require.NotContains(t, string(b), "[DONE]", "耗尽无 [DONE]")
	waitStoreLogs(t, store, 1)
	store.mu.Lock()
	defer store.mu.Unlock()
	require.Equal(t, domain.Err5xx, store.logs[0].ErrorType, "耗尽记 Err5xx")
	require.Equal(t, http.StatusInternalServerError, store.logs[0].StatusCode, "耗尽记录 StatusCode = 最后一次尝试码（500——与既有耗尽路径语义一致；HTTP 面 502 由 writeErr 承担）")
}

// --- 流式收尾双分支（直接调用——编排级 failover 循环外的流中止语义） ---

// frameFailWriter 在首个内容命中 failContains 的 Write（或第 failFrom 次 Write）
// 起失败（首帧写成功、后续帧写失败的流中止路径测试替身；Flush 计数供 flush
// 断言）。Write 隐含 200（模拟 net/http：Write 触发 WriteHeader）——sserelay
// Output 不再显式 WriteHeader，提交由首帧 Write 隐式完成。
type frameFailWriter struct {
	header       http.Header
	status       int
	writes       int
	failFrom     int
	failContains []byte
	flushes      int
	body         bytes.Buffer
}

func (w *frameFailWriter) Header() http.Header { return w.header }
func (w *frameFailWriter) WriteHeader(code int) {
	w.status = code
}
func (w *frameFailWriter) Write(b []byte) (int, error) {
	w.writes++
	if (w.failFrom > 0 && w.writes >= w.failFrom) ||
		(len(w.failContains) > 0 && bytes.Contains(b, w.failContains)) {
		return 0, errors.New("client write failed")
	}
	if w.status == 0 {
		w.status = http.StatusOK // 模拟 net/http 隐式 200
	}
	return w.body.Write(b)
}
func (w *frameFailWriter) Flush() { w.flushes++ }

// selectCodexAccount 直接调用前置：按 codex 类型选号（占并发槽）。
func selectCodexAccount(t *testing.T, p *Proxy, accountID int64) *api.Selection {
	t.Helper()
	sel, err := p.sched.Select(10, domain.FormatOpenAIResponses, "gpt-4o")
	require.NoError(t, err)
	require.Equal(t, accountID, sel.AccountID)
	return sel
}

// TestCodexResponsesStream2xxNon200Normalized502 spec §4.4：SDK StreamBody
// 对所有非 200（含 201/204/206）返 *HTTPError；proxy 可达错误路径经
// streamUpstreamStatus 归一为 502（不是 201/204 原样当 4xx）→ 交 pipeline → 耗尽 502。
func TestCodexResponsesStream2xxNon200Normalized502(t *testing.T) {
	for _, code := range []int{http.StatusCreated, http.StatusNoContent, http.StatusPartialContent} {
		t.Run(http.StatusText(code), func(t *testing.T) {
			up, upc := newCodexHTTPUpstream(t, codexHTTPStep{status: code, body: `{"detail":"weird"}`})
			defer up.Close()
			store := &captureLogStore{}
			p, _ := newTestCodexRespProxy(t, credential.TypeCodexPAT,
				map[int64]*domain.AccountExt{10: codexPATExt(10, "pat-1")},
				up.URL, nil, nil, store)
			srv := httptest.NewServer(AIRouter(p))
			defer srv.Close()
			resp := postResponses(t, srv, `{"model":"gpt-4o","stream":true,"input":"hi"}`)
			b, _ := io.ReadAll(resp.Body)
			_ = resp.Body.Close()
			require.Equal(t, http.StatusBadGateway, resp.StatusCode, "上游 %d（2xx-非-200）归一 502；body=%s", code, b)
			require.Equal(t, "application/json", resp.Header.Get("Content-Type"), "归一走 JSON 信封")
			require.NotContains(t, string(b), "data:", "502 不进 SSE 体")
			require.GreaterOrEqual(t, upc.callsN(), 1, "上游被触达（非前置拒绝）")
			waitStoreLogs(t, store, 1)
			store.mu.Lock()
			defer store.mu.Unlock()
			require.Equal(t, domain.Err5xx, store.logs[0].ErrorType, "归一 502 → 5xx 失败行（非 4xx）")
		})
	}
}

// TestCodexResponsesStreamTTFTOnlyOnRealPayload spec §2.5：TTFT 仅对真实
// payload 计时——纯注释帧 + [DONE]（无真实 data）→ TTFT nil；含真实帧 → 非 nil。
// TestCodexResponsesStreamTTFTOnlyOnRealPayload TTFT 只在**真实 payload** 帧上
// 记（纯注释/控制帧、仅 [DONE] 不计）。
//
// 事实面（spec sse-predelivery-failover）：两条零语义帧流在 hold 下前导帧整体
// 丢弃 ⇒ 失败交回骨架，落库行是 err_logs（无 TTFT 列语义）；TTFT 的交付事实由
// `carryStreamUsage` 写进**派发观测**（flow outcome 的 Timing.TTFTMS），本用例
// 因此在观测面读它——判据仍是「有没有真实 payload 帧」。
func TestCodexResponsesStreamTTFTOnlyOnRealPayload(t *testing.T) {
	run := func(t *testing.T, raw string) []AttemptOutcome {
		t.Helper()
		up, _ := newCodexRawSSEUpstream(t, raw)
		defer up.Close()
		store := &captureLogStore{}
		p, _ := newTestCodexRespProxy(t, credential.TypeCodexPAT,
			map[int64]*domain.AccountExt{10: codexPATExt(10, "pat-1")},
			up.URL, nil, nil, store)
		_, fc := wireObserverHarness(t, p)
		srv := httptest.NewServer(AIRouter(p))
		defer srv.Close()
		resp := postResponses(t, srv, `{"model":"gpt-4o","stream":true,"input":"hi"}`)
		_, _ = io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		require.NoError(t, p.rec.Close(context.Background()))
		outcomes := fc.snapshot()
		require.NotEmpty(t, outcomes, "一次失败 dispatch 必须产出一条派发观测")
		return outcomes
	}

	t.Run("comment_and_done_only_nil", func(t *testing.T) {
		outcomes := run(t, ": ping\n\ndata: [DONE]\n\n")
		require.Nil(t, outcomes[0].Timing.TTFTMS, "仅注释/控制帧 + [DONE] → 不误记 TTFT")
	})
	t.Run("real_payload_non_nil", func(t *testing.T) {
		outcomes := run(t, "event: response.created\ndata: "+t6RespCreated+"\n\ndata: [DONE]\n\n")
		require.NotNil(t, outcomes[0].Timing.TTFTMS, "真实帧 → TTFT 非 nil")
	})
}

// TestCodexResponsesStreamMidstreamUpstreamError 已提交后**上游读中断**：上游单帧
// 后连接中断（hijack 手写 Content-Length 大于实际 → 读中途 EOF，非写失败）——
// classifyStreamExit = committed ⇒ 客户端协议 SSE error + recordStreamAbort +
// 连接级/5xx 分流；200 已写出，不补发 [DONE]。
//
// fixture 用**内容帧**（t6RespDelta）建立「已提交」：spec sse-predelivery-failover
// 之后，非语义前导帧（如 response.in_progress）在首个语义帧前被暂存且失败时整段
// 丢弃 ⇒ 它不再能把 wire 提交（那种形态走 §5.2 分支 3 交回骨架）。
func TestCodexResponsesStreamMidstreamUpstreamError(t *testing.T) {
	testHealthSink.reset()
	up, _ := newCodexAbortUpstream(t, t6RespDelta)
	defer up.Close()
	store := &captureLogStore{}
	p, _ := newTestCodexRespProxy(t, credential.TypeCodexPAT,
		map[int64]*domain.AccountExt{10: codexPATExt(10, "pat-1")},
		up.URL, nil, nil, store)
	sel := selectCodexAccount(t, p, 10)
	req := httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
	w := &frameFailWriter{header: make(http.Header)}

	code, respBody, handled, callErr := p.callCodexResponses(req.Context(), w, req, "req-1", 10, time.Now(), sel, []byte(`{"model":"gpt-4o","stream":true}`), true, nil)
	require.True(t, handled, "流中止已收尾（handled）")
	require.Equal(t, 0, code)
	require.Nil(t, respBody)
	require.NoError(t, callErr, "流中止按记录收尾，错误不返回到 failover 循环")
	require.Equal(t, http.StatusOK, w.status, "200 已写出（流已开始）")
	require.NotContains(t, w.body.String(), "[DONE]", "上游错误不补发 [DONE]")
	require.Contains(t, w.body.String(), `event: error`, "已提交 → 客户端协议 SSE error 帧")
	require.Contains(t, w.body.String(), `"type":"server_error"`, "error 帧 OpenAI 形态")

	p.sched.FlushRules() // MarkResult 异步投递：断言前排空
	ri, ok := p.sched.Runtime(10)
	require.True(t, ok)
	require.Len(t, testHealthSink.throttlesFor(10), 1, "上游流中止 → 连接级/5xx 分流惩罚")
	require.Zero(t, ri.Concurrency, "收尾释放并发槽")
	require.NoError(t, p.rec.Close(context.Background()))
	store.mu.Lock()
	defer store.mu.Unlock()
	require.Len(t, store.logs, 1)
	require.Equal(t, domain.ErrNetwork, store.logs[0].ErrorType,
		"上游流中断 ⇒ network（序 5）")
	require.Equal(t, 0, store.logs[0].StatusCode, "上游断流无状态码 ⇒ 0（不合成）")
	require.Zero(t, store.logs[0].TotalTokens, "completed 帧未送达（中止前未收 usage 帧）→ 0")
}

// TestCodexResponsesStreamDoneWriteAbort 流正常结束但上游原始 [DONE] 帧写出失败
// （客户端已断）：按 abort 收尾——usage 照记（completed 已在写出前 seam 采样——
// 保真「completed 已到但写失败仍保留用量」）+ 连接级健康观测 + [DONE] 未送达。
func TestCodexResponsesStreamDoneWriteAbort(t *testing.T) {
	testHealthSink.reset()
	up, _ := newCodexHTTPUpstream(t, codexHTTPStep{status: 200, events: []string{t6RespCreated, t6RespItemEv, t6RespDone}})
	defer up.Close()
	store := &captureLogStore{}
	p, _ := newTestCodexRespProxy(t, credential.TypeCodexPAT,
		map[int64]*domain.AccountExt{10: codexPATExt(10, "pat-1")},
		up.URL, nil, nil, store)
	sel := selectCodexAccount(t, p, 10)
	req := httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
	// 写 [DONE] 帧时失败（raw relay 逐帧转发；content-based 判据不受批 flush 影响）。
	w := &frameFailWriter{header: make(http.Header), failContains: []byte("[DONE]")}

	code, respBody, handled, callErr := p.callCodexResponses(req.Context(), w, req, "req-1", 10, time.Now(), sel, []byte(`{"model":"gpt-4o","stream":true}`), true, nil)
	require.True(t, handled)
	require.Equal(t, 0, code)
	require.Nil(t, respBody)
	require.NoError(t, callErr)
	require.Equal(t, http.StatusOK, w.status, "首帧已写出（200 提交）")
	require.NotContains(t, w.body.String(), "[DONE]", "[DONE] 未送达（写失败）")

	p.sched.FlushRules()
	ri, ok := p.sched.Runtime(10)
	require.True(t, ok)
	require.Empty(t, testHealthSink.throttlesFor(10),
		"已提交写失败是客户端侧结束（序 0c）⇒ 不投递健康事件、不冷却账号")
	require.Zero(t, ri.Concurrency, "收尾释放并发槽")
	require.NoError(t, p.rec.Close(context.Background()))
	store.mu.Lock()
	defer store.mu.Unlock()
	require.Len(t, store.logs, 1)
	require.Equal(t, domain.ErrAbort, store.logs[0].ErrorType)
	require.Equal(t, http.StatusOK, store.logs[0].StatusCode)
	require.Equal(t, int64(4), store.logs[0].InputTokens, "completed 帧 usage 已嗅探——abort 记录不丢用量（可计费输入 = 10 − cached 2 − cache_write 4）")
	require.Equal(t, int64(20), store.logs[0].OutputTokens)
	require.Equal(t, int64(30), store.logs[0].TotalTokens)
	require.Equal(t, int64(2), store.logs[0].CacheReadTokens)
	require.Equal(t, int64(4), store.logs[0].CacheCreationTokens)
}

// gateWriter 首个 Write 阻塞（模拟慢客户端）直到 release 关闭；放行后：
// ctx 未取消 → 正常写；ctx 已取消 → 返回 ctx.Err()（真实断连的写失败语义——
// 评审修法：断开路径确定走 abort 分支，消除"SDK 读循环赶在 ctx 生效前读完
// 已缓冲小 body → 成功分支"的时序 flake——0c304d8 既有，非引入）。
type gateWriter struct {
	header  http.Header
	status  int
	ctx     context.Context // 客户端请求 ctx（取消 → Write 失败，仿真实写失败）
	first   chan struct{}   // 首个 Write 已到达（通知测试）
	release chan struct{}   // 放行（关闭后 Write 正常）
	flushes int
	body    bytes.Buffer
}

func (w *gateWriter) Header() http.Header  { return w.header }
func (w *gateWriter) WriteHeader(code int) { w.status = code }
func (w *gateWriter) Write(b []byte) (int, error) {
	select {
	case <-w.first: // 已放行
	default:
		close(w.first)
		<-w.release // 阻塞直到测试放行（模拟客户端停滞窗口）
	}
	if w.ctx != nil && w.ctx.Err() != nil {
		return 0, w.ctx.Err() // 客户端已断——确定性走 abort 分支
	}
	if w.status == 0 {
		w.status = http.StatusOK // 模拟 net/http 隐式 200
	}
	return w.body.Write(b)
}
func (w *gateWriter) Flush() { w.flushes++ }

// TestCodexResponsesStreamClientDisconnect 客户端断开（r.Context() 取消）：
// 不 MarkResult + 200 ErrAbort 记录（上游已消费请求——成功请求丢日志防线）。
func TestCodexResponsesStreamClientDisconnect(t *testing.T) {
	up, _ := newCodexHTTPUpstream(t, codexHTTPStep{status: 200, events: []string{t6RespCreated, t6RespItemEv, t6RespDone}})
	defer up.Close()
	store := &captureLogStore{}
	p, _ := newTestCodexRespProxy(t, credential.TypeCodexPAT,
		map[int64]*domain.AccountExt{10: codexPATExt(10, "pat-1")},
		up.URL, nil, nil, store)
	sel := selectCodexAccount(t, p, 10)
	ctx, cancel := context.WithCancel(context.Background())
	req := httptest.NewRequest(http.MethodPost, "/v1/responses", nil).WithContext(ctx)
	w := &gateWriter{header: make(http.Header), ctx: ctx, first: make(chan struct{}), release: make(chan struct{})}

	done := make(chan struct{})
	var code int
	var handled bool
	go func() {
		defer close(done)
		code, _, handled, _ = p.callCodexResponses(ctx, w, req, "req-1", 10, time.Now(), sel, []byte(`{"model":"gpt-4o","stream":true}`), true, nil)
	}()
	<-w.first // 首帧写出中（阻塞）——模拟客户端停滞窗口
	cancel()  // 客户端断开
	close(w.release)
	<-done
	require.True(t, handled)
	require.Equal(t, 0, code)
	require.Equal(t, "text/event-stream", w.header.Get("Content-Type"), "SSE 头已设置（惰性）")
	require.Zero(t, w.status, "客户端取消：首帧写失败，头未提交")

	p.sched.FlushRules()
	ri, ok := p.sched.Runtime(10)
	require.True(t, ok)
	require.Equal(t, domain.StatusActive, ri.Status, "客户端断开不 MarkResult（上游无错）")
	require.Zero(t, ri.Concurrency, "abort 收尾释放并发槽")
	require.NoError(t, p.rec.Close(context.Background()))
	waitStoreLogs(t, store, 1) // 零 usage 行；errlog worker 20ms 周期落袋
	store.mu.Lock()
	defer store.mu.Unlock()
	require.Len(t, store.logs, 1, "零业务帧 ⇒ 只落 err_logs 一行")
	require.Equal(t, domain.ErrAbort, store.logs[0].ErrorType, "客户端断开 → 200 ErrAbort（记录不丢）")
	require.NotNil(t, store.logs[0].CommitState)
	require.Equal(t, "not_sent", *store.logs[0].CommitState, "首帧写失败、零业务帧 ⇒ not_sent")
	require.Equal(t, http.StatusOK, store.logs[0].StatusCode)
	require.Equal(t, domain.FormatOpenAIResponses, store.logs[0].Format)
}

// --- 首帧守卫只对 siwc 打开（spec §5.2 作用域硬约束 / V10） ---

// siwcPlatformResponsesURL 是 siwc（平台面）的响应端点（SDK 的 upstreamProfile
// 决定）；宿主开关不看 URL，列出来只为让 transport 白名单自解释。
const siwcPlatformResponsesURL = "https://api.openai.com/v1/responses"

// codexBackendResponsesURL 是 codex-oauth/codex-pat（后端面）的响应端点。
const codexBackendResponsesURL = "https://chatgpt.com/backend-api/codex/responses"

// newFirstFrameGuardTransport 把两条官方端点 URL 改写到 httptest 替身，其余一律
// 拒绝（与 official 版本同纪律：多一条出网路径都必须显式出现在白名单里）。比
// official 版多出的**唯一**一条是 siwc 平台面——守卫正是平台面上才有意义。
func newFirstFrameGuardTransport(t *testing.T, target string) http.RoundTripper {
	t.Helper()
	u, err := url.Parse(target)
	require.NoError(t, err)
	allowed := map[string]bool{siwcPlatformResponsesURL: true, codexBackendResponsesURL: true}
	return roundTripperFuncProxy(func(req *http.Request) (*http.Response, error) {
		if !allowed[req.URL.String()] {
			return nil, fmt.Errorf("首帧守卫用例不允许的出网 URL: %s", req.URL.String())
		}
		clone := req.Clone(req.Context())
		clone.URL.Scheme = u.Scheme
		clone.URL.Host = u.Host
		return http.DefaultTransport.RoundTrip(clone)
	})
}

// newCodexRawSSESequenceUpstream 按**调用序**回放多段原始 SSE 字节（耗尽重复最后
// 一段）：守卫用例要「第一次命中失败声明、换号后第二次正常」，单段脚本做不到。
func newCodexRawSSESequenceUpstream(t *testing.T, raws ...string) (*httptest.Server, *codexRawUpstream) {
	t.Helper()
	c := &codexRawUpstream{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b := readFakeUpstreamBody(r)
		c.mu.Lock()
		idx := c.calls
		c.calls++
		c.auths = append(c.auths, r.Header.Get("Authorization"))
		c.bodies = append(c.bodies, b)
		c.headers = append(c.headers, r.Header.Clone())
		c.mu.Unlock()
		raw := raws[len(raws)-1]
		if idx < len(raws) {
			raw = raws[idx]
		}
		w.Header().Set("Content-Type", "text/event-stream")
		f := w.(http.Flusher)
		_, _ = io.WriteString(w, raw)
		f.Flush()
	}))
	t.Cleanup(srv.Close)
	return srv, c
}

// siwcGuardExt 构造 siwc 账号扩展：oauth 三列 + `codex_identity.siwc` 子树（缺子树
// 或 RT ⇒ sdkbridge 判「凭据不完整」，请求根本出不去）。
//
// AT 到期放远（+24h）：SDK 只在 `now+margin >= expires_at` 时才预置 at 缓存、否则
// 先走 refresh —— 测试里那条 refresh 会打真实 token 端点。
func siwcGuardExt(accountID int64, at, rt string) *domain.AccountExt {
	expires := time.Now().Add(24 * time.Hour)
	return &domain.AccountExt{
		AccountID: accountID, CredentialType: credential.TypeSIWC,
		CodexOAuthToken: &at, CodexOAuthRefreshToken: &rt, CodexOAuthExpiresAt: &expires,
		SIWCProfile: []byte(`{"client_id":"oaiapp_test","device_id":"dev-1","scope":"openid profile"}`),
	}
}

// siwcGuardLeading 是「**前导帧之后再报错**」的脚本：先一帧 `response.created`
// （守卫判「还不是内容」，继续缓冲），再一帧配额族失败声明（`error.code` 是 SDK
// 首帧失败声明的扁平首次命中路径之一）。
//
// main 的 pre-delivery hold 契约（`codexDirectStreamPlan` 的 `holdPrelude=true`）落地后，
// 这一形状在两条车道上**同结论**、不再区分守卫开/关：
//   - siwc（守卫开）：SDK 在流读取阶段把失败声明折成 `*HTTPError{429}`（`Code` =
//     `usage_limit_reached`）⇒ 未提交 429 出口；
//   - 无守卫（codex-oauth / codex-pat）：`response.created` 被 hold 暂存、未写给客户端，
//     配额族已知码（`upstreamStatusOf != 0`）照 main 的 A16 契约落未提交 429 出口并换号。
//
// 保留它作为「未提交 429 + 换号」的对照锚；守卫作用域的可观察差异改由 `siwcGuardFailed`
// （`response.failed` 载荷）钉住。
const siwcGuardLeading = `event: response.created` + "\n" + `data: ` + t6RespCreated + "\n\n" +
	`event: error` + "\n" + `data: {"type":"error","error":{"code":"usage_limit_reached","message":"quota"}}` + "\n\n"

// siwcGuardFailed 是守卫作用域的**可观察差异**形状：`response.created` 之后紧跟一帧
// `response.failed` 载荷（顶层 `type=response.failed`，错误码在 `response.error.code`）。
//
// 守卫（siwc）在 SDK 读阶段把顶层 `type=response.failed` 当失败声明并折算成
// `*HTTPError{429}`（不需要 `event: error` 行）；无守卫车道里这帧既不是 `sserelay` 的
// 失败载荷（`FailOnErrorPayload` 只认 `event: error` / 顶层 `type=error` / 顶层 `error`
// 对象），又被 `classifyResponsesFrame` 判为终态帧 ⇒ hold 判据（`!sawContent && !terminalSeen`）
// 转假，前导帧随终态帧一起交付 ⇒ 200 已交付、不换号。这是新契约下唯一稳定的守卫开/关差异。
const siwcGuardFailed = `event: response.created` + "\n" + `data: ` + t6RespCreated + "\n\n" +
	`event: response.failed` + "\n" + `data: {"type":"response.failed","response":{"error":{"code":"usage_limit_reached","message":"quota"}}}` + "\n\n"

// siwcGuardNormal 一段正常内容流（前导帧 + 内容帧 + 收尾帧 + [DONE]）。
const siwcGuardNormal = `event: response.created` + "\n" + `data: ` + t6RespCreated + "\n\n" +
	`data: ` + t6RespItemEv + "\n\n" +
	`data: ` + t6RespDone + "\n\n" +
	`data: [DONE]` + "\n\n"

// siwcGuardPayload 守卫用例的请求体（SDK 会做 responses 面整形）。
const siwcGuardPayload = `{"model":"gpt-4o","stream":true,"input":"hi"}`

// TestSIWCFirstFrameGuardWiring 首帧守卫的**作用域**（spec §5.2）：只对 siwc 打开。
//
// 数据面证据（全部经真 `AIRouter` → 真 Pipeline → 真 `buildSIWCAuth`：
// 「开关被消费」只在这个面上能证明——宿主类型里没有别的地方能观察它）：
//   - siwc 命中（前导帧后 `event: error`）⇒ 客户端 **429**，且该次尝试被丢弃（看不到任何上游帧）；
//   - siwc 命中 + 第二个账号 ⇒ 客户端 **200**（换号后由第二账号接走，恰两次上游尝试）；
//   - codex-oauth / codex-pat 同形上游（无守卫车道 + main 的 pre-delivery hold）⇒
//     前导帧被 `holdPrelude` 暂存、配额族已知码 `usage_limit_reached` 落未提交 429 出口并
//     照旧换号 ⇒ 客户端 **200**、上游恰 **2 次**尝试。新契约下这一形状的客户端可见结果与
//     siwc 一致（守卫与 hold 两条路径同结论），**不再**作为守卫开/关的区分面；
//   - `response.failed` 载荷（`siwcGuardFailed`，无 `event: error` 行）⇒ siwc 守卫在 SDK
//     读阶段折成 `*HTTPError{429}` ⇒ 单账号客户端 **429**；codex-oauth 无守卫车道里它只是
//     流内终态帧（`sserelay` 失败载荷判据不认顶层 `type=response.failed`），前导帧随终态帧
//     交付 ⇒ **200 已交付**、不换号（恰一次尝试）。这是新契约下守卫开/关的稳定可观察差异。
//
// 守卫作用域仍由 `siwc_cred.go` 的唯一置位点（`e.firstFrameGuard = true`）+ `codex.go`
// 的唯一消费点（`clientOnEgress` 的 `EnableFirstFrameGuard()`）+ 本用例的 siwc 命中行为 +
// 上述 `response.failed` 差异 + 冷却下限用例 `TestSIWCFirstFrameGuardCooldownFloor`
// （守卫 `*HTTPError.Code`，V9b）共同钉住。
//
// 为什么 `usage_limit_reached` 脚本是「`response.created` 之后再报错」：它曾是唯一能区分
// 守卫开/关的形状；main 引入 pre-delivery hold（spec `sse-predelivery-failover`）后，前导帧
// 在无守卫车道也会被暂存、已知码失败照旧落未提交 429/换号，两条车道同结论——故这一形状
// 现在钉的是「未提交 429 + 换号」契约本身。
//
// **构造事实（必须读到的代码事实）**：routing.go 的 `stableCredentialDigest` 有
// `TypeSIWC` 分支、空 baseURL 豁免按**通道**判定，因此 siwc **模板**（生产形态：
// 模板 base_url 为空）能产出候选指纹并进入选号——前两条核心子用例与 `response.failed`
// 的 siwc 子用例模板类型就是 `credential.TypeSIWC`，走的是与生产同形的分配路径。
// face/鉴权只看**凭据**（`Ext`），`siwc` ext 打的仍是生产 siwc 平台面 /
// `buildSIWCAuth` / 守卫开关这三段真代码；对照子用例保持 codex-oauth / codex-pat
// 模板（后端面不装守卫）。
func TestSIWCFirstFrameGuardWiring(t *testing.T) {
	t.Run("数据面：siwc 命中 ⇒ 客户端 429", func(t *testing.T) {
		up, uc := newCodexRawSSESequenceUpstream(t, siwcGuardLeading)
		testEgressRoundTripper = newFirstFrameGuardTransport(t, up.URL)
		t.Cleanup(func() { testEgressRoundTripper = nil })

		logs := &captureLogStore{}
		p, _ := newTestCodexRespProxy(t, credential.TypeSIWC,
			map[int64]*domain.AccountExt{10: siwcGuardExt(10, "at-siwc", "rt-siwc")},
			up.URL, nil, nil, logs)
		srv := httptest.NewServer(AIRouter(p))
		defer srv.Close()

		resp := postResponses(t, srv, siwcGuardPayload)
		body, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		require.Equal(t, http.StatusTooManyRequests, resp.StatusCode,
			"前导帧之后的配额失败声明被守卫拉回未提交出口 ⇒ 真实 429；body=%q", string(body))
		require.NotContains(t, string(body), "resp_t6", "命中即丢弃该次尝试，客户端看不到任何上游帧")
		require.Equal(t, 1, uc.callsN(), "单账号 + 429 ⇒ 换号预算内无其他账号可换；上游只被打了一次")
	})

	t.Run("数据面：siwc 命中 ⇒ 换号后客户端 200", func(t *testing.T) {
		up, uc := newCodexRawSSESequenceUpstream(t, siwcGuardLeading, siwcGuardNormal)
		testEgressRoundTripper = newFirstFrameGuardTransport(t, up.URL)
		t.Cleanup(func() { testEgressRoundTripper = nil })

		logs := &captureLogStore{}
		p, _ := newTestCodexRespProxy(t, credential.TypeSIWC,
			map[int64]*domain.AccountExt{
				10: siwcGuardExt(10, "at-siwc-1", "rt-siwc-1"),
				11: siwcGuardExt(11, "at-siwc-2", "rt-siwc-2"),
			},
			up.URL, nil, nil, logs)
		srv := httptest.NewServer(AIRouter(p))
		defer srv.Close()

		resp := postResponses(t, srv, siwcGuardPayload)
		body, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		require.Equal(t, http.StatusOK, resp.StatusCode, "第二个账号接走 ⇒ 客户端 200；body=%q", string(body))
		require.Equal(t, 2, uc.callsN(), "第一次命中 429 ⇒ 换号重试（恰好两次上游尝试）")
		require.Contains(t, string(body), "Hello", "第二个账号的内容帧原样透传")
	})

	t.Run("数据面：codex-oauth 同形 ⇒ 未提交 429 换号后 200", func(t *testing.T) {
		up, uc := newCodexRawSSESequenceUpstream(t, siwcGuardLeading, siwcGuardNormal)
		testEgressRoundTripper = newFirstFrameGuardTransport(t, up.URL)
		t.Cleanup(func() { testEgressRoundTripper = nil })

		logs := &captureLogStore{}
		p, _ := newTestCodexRespProxy(t, credential.TypeCodexOAuth,
			map[int64]*domain.AccountExt{
				10: codexOAuthExt(10, "at-oauth-1", "rt-oauth-1"),
				11: codexOAuthExt(11, "at-oauth-2", "rt-oauth-2"),
			},
			up.URL, nil, nil, logs)
		srv := httptest.NewServer(AIRouter(p))
		defer srv.Close()

		resp := postResponses(t, srv, siwcGuardPayload)
		body, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		require.Equal(t, http.StatusOK, resp.StatusCode,
			"无守卫车道（codex-oauth）+ main 的 pre-delivery hold ⇒ 前导帧暂存、未提交 429 ⇒ 换号，第二账号接走 ⇒ 200；body=%q", string(body))
		require.Equal(t, 2, uc.callsN(),
			"无守卫车道 + main 的 pre-delivery hold ⇒ 前导帧暂存、未提交 429 ⇒ 换号（恰两次上游尝试）")
		require.Contains(t, string(body), "Hello", "第二账号的内容帧原样透传")
		require.NotContains(t, string(body), "usage_limit_reached",
			"首跳失败声明的错误帧不得泄漏进客户端体（换号后只见第二账号的流）；body=%q", string(body))
	})

	t.Run("数据面：codex-pat 同形 ⇒ 未提交 429 换号后 200", func(t *testing.T) {
		up, uc := newCodexRawSSESequenceUpstream(t, siwcGuardLeading, siwcGuardNormal)
		testEgressRoundTripper = newFirstFrameGuardTransport(t, up.URL)
		t.Cleanup(func() { testEgressRoundTripper = nil })

		logs := &captureLogStore{}
		p, _ := newTestCodexRespProxy(t, credential.TypeCodexPAT,
			map[int64]*domain.AccountExt{
				10: codexPATExt(10, "pat-1"),
				11: codexPATExt(11, "pat-2"),
			},
			up.URL, nil, nil, logs)
		srv := httptest.NewServer(AIRouter(p))
		defer srv.Close()

		resp := postResponses(t, srv, siwcGuardPayload)
		body, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		require.Equal(t, http.StatusOK, resp.StatusCode,
			"无守卫车道（codex-pat）+ main 的 pre-delivery hold ⇒ 前导帧暂存、未提交 429 ⇒ 换号，第二账号接走 ⇒ 200；body=%q", string(body))
		require.Equal(t, 2, uc.callsN(),
			"无守卫车道 + main 的 pre-delivery hold ⇒ 前导帧暂存、未提交 429 ⇒ 换号（恰两次上游尝试）")
		require.Contains(t, string(body), "Hello", "第二账号的内容帧原样透传")
		require.NotContains(t, string(body), "usage_limit_reached",
			"首跳失败声明的错误帧不得泄漏进客户端体（换号后只见第二账号的流）；body=%q", string(body))
	})

	t.Run("作用域：siwc 守卫把 response.failed 首帧折成 429", func(t *testing.T) {
		up, uc := newCodexRawSSESequenceUpstream(t, siwcGuardFailed)
		testEgressRoundTripper = newFirstFrameGuardTransport(t, up.URL)
		t.Cleanup(func() { testEgressRoundTripper = nil })

		logs := &captureLogStore{}
		p, _ := newTestCodexRespProxy(t, credential.TypeSIWC,
			map[int64]*domain.AccountExt{10: siwcGuardExt(10, "at-siwc", "rt-siwc")},
			up.URL, nil, nil, logs)
		srv := httptest.NewServer(AIRouter(p))
		defer srv.Close()

		resp := postResponses(t, srv, siwcGuardPayload)
		body, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		require.Equal(t, http.StatusTooManyRequests, resp.StatusCode,
			"siwc 守卫把 response.failed 首帧折成 *HTTPError{429}（response.error.code=usage_limit_reached）⇒ 未提交 429；body=%q", string(body))
		require.NotContains(t, string(body), "resp_t6", "命中即丢弃该次尝试，客户端看不到任何上游帧")
		require.Equal(t, 1, uc.callsN(), "单账号 + 429 ⇒ 无其他账号可换；上游只被打了一次")
	})

	t.Run("作用域对照：codex-oauth 的 response.failed 首帧无守卫 ⇒ 200 已交付、不换号", func(t *testing.T) {
		up, uc := newCodexRawSSESequenceUpstream(t, siwcGuardFailed, siwcGuardNormal)
		testEgressRoundTripper = newFirstFrameGuardTransport(t, up.URL)
		t.Cleanup(func() { testEgressRoundTripper = nil })

		logs := &captureLogStore{}
		p, _ := newTestCodexRespProxy(t, credential.TypeCodexOAuth,
			map[int64]*domain.AccountExt{
				10: codexOAuthExt(10, "at-oauth-1", "rt-oauth-1"),
				11: codexOAuthExt(11, "at-oauth-2", "rt-oauth-2"),
			},
			up.URL, nil, nil, logs)
		srv := httptest.NewServer(AIRouter(p))
		defer srv.Close()

		resp := postResponses(t, srv, siwcGuardPayload)
		body, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		require.Equal(t, http.StatusOK, resp.StatusCode,
			"无守卫车道：response.failed 不是 sserelay 的失败载荷（只认 event:error / type:error）⇒ 作为终态帧释放前导帧并交付 ⇒ 200；body=%q", string(body))
		require.Equal(t, 1, uc.callsN(), "已交付（终态帧已写出）⇒ 不换号（与 siwc 的 429 子用例对照）")
		require.Contains(t, string(body), `"response.failed"`,
			"客户端收到上游的终态帧原文（守卫关的特征）；body=%q", string(body))
	})
}

// ---- r8（spec platform-session-sticky-slots §2.4/§2.6）：siwc 不进会话簿 + 平台面
// 两个头 + 封闭头集。----

// rawHasHeader 大小写不敏感地检查**原始**头键名，不经 CanonicalHeaderKey。
//
// 为什么不能用 h.Get：`session_id` 与 `session-id` 规范化的结果不同，但两边都可能
// "看起来有值"——平台面必须出现在前者，codex 面必须**不**出现在前者（规格 §2.6 的
// 负向臂）。只有按原始键名判等（EqualFold 不把 `-` 与 `_` 视为相同）才分得开。
func rawHasHeader(h http.Header, name string) bool {
	for k := range h {
		if strings.EqualFold(k, name) {
			return true
		}
	}
	return false
}

// TestSIWCSelectedNeverBooks siwc 选中 ⇒ 会话簿零参与（r8 §2.4 的替代回归）。
//
// 适配层的 SIWC 豁免（`Prepared.IgnoresConversationBook`）已删除：现在唯一的判据是
// 选号侧的能力位（`credential.SupportsConversationBook` ⇒ `Selection.Conversation`）。
// 本用例钉住这条**新**判据的两半：
//   - 同一份 ctx/原料下，`Conversation=false` ⇒ `bookRequest` 返回 false（CallRequest.Book
//     因此为 nil）；
//   - 把位打开 ⇒ 同一份原料立刻返回 true —— 证明上面的 false 来自该位，而不是"簿没装"
//     或"对话标识没解析出来"（正控）。
//
// 端到端的对照在 `TestConversationSkipsSlotClaim`（codex 面 + 同款对话标识 ⇒ 会话簿
// Open 一次），两侧合起来就是"谁该进簿、谁不该"的完整真值表。
func TestSIWCSelectedNeverBooks(t *testing.T) {
	book := newMiniredisBook(t, miniredis.RunT(t))
	testConversations = book
	t.Cleanup(func() { testConversations = nil })

	ext := siwcGuardExt(10, "at-siwc", "rt-siwc")
	logs := &captureLogStore{}
	p, _ := newTestCodexRespProxy(t, credential.TypeSIWC,
		map[int64]*domain.AccountExt{10: ext}, "http://127.0.0.1:1", nil, nil, logs)

	cred := domain.CredentialFromExt(ext)
	prep, err := p.codex.Prepare(&cred)
	require.NoError(t, err)
	rm := parseEntry(t, siwcGuardPayload, map[string]string{"Session-Id": "conv-siwc"})
	require.True(t, rm.hasConv, "夹具前提：对话标识已解析")
	ctx := context.WithValue(context.Background(), ctxKeyReqMeta{}, rm)

	// 选号侧的收窄结果：siwc 的预留 Conversation=false。
	sel := &api.Selection{Conversation: false, CacheDomain: "private:10", InstallationID: "inst-siwc"}
	_, ok := p.bookRequest(ctx, sel, prep)
	require.False(t, ok, "siwc 预留（Conversation=false）永不进会话簿")

	// 正控：同一份 ctx/原料，把位打开就进——上面那条 false 只能归因于该位。
	sel.Conversation = true
	req, ok := p.bookRequest(ctx, sel, prep)
	require.True(t, ok, "同原料 + Conversation=true ⇒ 进会话簿（证明 false 来自能力位）")
	require.Equal(t, "conv-siwc", req.ConversationID)
	require.Equal(t, "private:10", req.CacheDomain)
	require.Equal(t, int64(0), book.Stats().ConvOpens,
		"bookRequest 只组装原料；Open 由 Book.Call 触发（本用例没有真实派发）")
}

// TestSIWCPlatformSessionHeaders 平台面两个头 + 封闭头集（spec §2.6 / V5）。
//
// siwc 走 OpenAI 平台面：`session_id` 与 `x-client-request-id` **同值**，都等于
// `Identity.Session.SessionID`（槽位持久会话）——所以"降级也必发两头"是结构性质
// （session 恒非空）。封闭头集里不得出现任何 codex 后端面的伪装头（thread-id /
// x-codex-window-id / installation-id / openai-beta / ChatGPT 账号头）。
//
// 第二次请求带同一个 `Thread-Id`（亲和键）⇒ 命中同一槽位 ⇒ 同一持久 session：两个头
// 因此跨请求稳定（这正是"同一对话粘同一槽位"的可观察结论）。
func TestSIWCPlatformSessionHeaders(t *testing.T) {
	up, uc := newCodexRawSSESequenceUpstream(t, siwcGuardNormal)
	testEgressRoundTripper = newFirstFrameGuardTransport(t, up.URL)
	t.Cleanup(func() { testEgressRoundTripper = nil })

	p, _ := newTestCodexRespProxy(t, credential.TypeSIWC,
		map[int64]*domain.AccountExt{10: siwcGuardExt(10, "at-siwc", "rt-siwc")},
		up.URL, nil, nil, &captureLogStore{})
	srv := httptest.NewServer(AIRouter(p))
	defer srv.Close()

	var sessions []string
	for range 2 {
		resp := postResponsesWithHeaders(t, srv, siwcGuardPayload, map[string]string{"Thread-Id": "conv-siwc-1"})
		body, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		require.Equal(t, http.StatusOK, resp.StatusCode, "平台面请求必须成功；body=%q", string(body))
	}
	require.Equal(t, 2, uc.callsN(), "两次请求各打一次上游")

	for i := range 2 {
		h := uc.header(i)
		session := h.Get("session_id")
		require.NotEmpty(t, session, "第 %d 次：平台面必发 session_id", i)
		require.True(t, isUUIDv7(session), "session_id = 槽位持久会话（UUIDv7）")
		require.Equal(t, session, h.Get("x-client-request-id"),
			"第 %d 次：session_id 与 x-client-request-id 必须同值（SDK 从同一个 SessionID 写两头）", i)
		require.False(t, rawHasHeader(h, "session-id"),
			"第 %d 次：平台面用下划线 session_id，不得同时出现连字符形态", i)
		require.False(t, rawHasHeader(h, "thread-id"), "第 %d 次：平台面封闭头集无 thread-id", i)
		require.False(t, rawHasHeader(h, "x-codex-window-id"), "第 %d 次：平台面封闭头集无 x-codex-window-id", i)
		require.False(t, rawHasHeader(h, "x-codex-installation-id"), "第 %d 次：平台面无安装号头", i)
		require.False(t, rawHasHeader(h, "openai-beta"), "第 %d 次：平台面无 codex beta 头", i)
		require.False(t, rawHasHeader(h, "chatgpt-account-id"), "第 %d 次：平台面无 ChatGPT 账号头", i)
		sessions = append(sessions, session)
	}
	require.Equal(t, sessions[0], sessions[1],
		"同一 Thread-Id（亲和键）⇒ 同一槽位 ⇒ 同一持久 session（跨请求稳定）")
}

// TestCodexFaceUsesHyphenSessionHeader codex 后端面的负向臂（spec §2.6）：那里用
// **连字符** `session-id`/`thread-id`，不得出现下划线 `session_id`——两种形态分属两个
// 上游面，混写会让"这是平台面还是后端面"在 wire 上不可辨认。
//
// 同时钉住 codex 面的两个头**不同值**：`session-id` = 持久会话，`x-client-request-id`
// 缺省取 thread-id（平台面才是两头同值）——这是两面身份语义的可见差异。
func TestCodexFaceUsesHyphenSessionHeader(t *testing.T) {
	up, u := newConvUpstream(t)
	p := newConvTestProxy(t, up.URL, convTestOpts{accs: []convTestAcc{{id: 10, maxConc: 4}}})
	code, body := postConv(t, p, "ck-1", convNewTurn1, nil)
	require.Equal(t, http.StatusOK, code, body)

	h := u.wire(t, 0).header
	require.True(t, rawHasHeader(h, "session-id"), "codex 面用连字符 session-id")
	require.False(t, rawHasHeader(h, "session_id"), "codex 面不得出现下划线 session_id")
	require.NotEmpty(t, h.Get("Session-Id"))
	require.NotEmpty(t, h.Get("Thread-Id"))
	require.NotEqual(t, h.Get("Session-Id"), h.Get("Thread-Id"), "session 与 thread 是两个身份")
	require.Equal(t, h.Get("Thread-Id"), h.Get("X-Client-Request-Id"),
		"codex 面 x-client-request-id 缺省 = thread-id")
}
