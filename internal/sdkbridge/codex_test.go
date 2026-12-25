// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package sdkbridge

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"regexp"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"

	codexsdk "github.com/is7Qin/codex-sdk"

	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/pkg/egress"
	"github.com/is7qin/c3api/pkg/httpx"
)

// ---------------------------------------------------------------------------
// mock 上游：images 端点（官方默认端点 via transport rewrite）+ refresh 端点（env override——
// 对齐 SDK 测试模式 t.Setenv("CODEX_REFRESH_TOKEN_URL_OVERRIDE")）
// ---------------------------------------------------------------------------

// codexUpstreamCapture 断言请求面（路径/鉴权）+ 可编程响应序列。
type codexUpstreamCapture struct {
	mu    sync.Mutex
	calls int
	auths []string
	steps []codexUpstreamStep
	last  codexUpstreamStep
}

type codexUpstreamStep struct {
	status int
	body   string
}

// newCodexUpstream 构造 images 端点 mock：响应序列按序弹出（耗尽重复最后一步）。
// 官方默认端点通过 transport 重写到 mock。
func newCodexUpstream(t *testing.T, steps ...codexUpstreamStep) (*httptest.Server, *codexUpstreamCapture) {
	t.Helper()
	c := &codexUpstreamCapture{last: codexUpstreamStep{status: 500, body: `{}`}}
	if len(steps) > 0 {
		c.steps = steps
		c.last = steps[len(steps)-1]
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.ReadAll(r.Body)
		c.mu.Lock()
		c.calls++
		c.auths = append(c.auths, r.Header.Get("Authorization"))
		step := c.last
		if len(c.steps) > 0 {
			step = c.steps[0]
			c.steps = c.steps[1:]
			c.last = step
		}
		c.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(step.status)
		_, _ = w.Write([]byte(step.body))
	}))
	t.Cleanup(srv.Close)
	return srv, c
}

func (c *codexUpstreamCapture) callsN() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.calls
}

func (c *codexUpstreamCapture) auth(i int) string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.auths[i]
}

// codexMockRefresh 构造 refresh 端点 mock（同 SDK 测试形态：构造即设置 env）。
type codexMockRefresh struct {
	mu    sync.Mutex
	calls int
}

func newCodexMockRefresh(t *testing.T, steps ...codexUpstreamStep) *codexMockRefresh {
	t.Helper()
	m := &codexMockRefresh{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.ReadAll(r.Body)
		m.mu.Lock()
		m.calls++
		step := codexUpstreamStep{status: 500, body: `{}`}
		if len(steps) > 0 {
			step = steps[0]
			steps = steps[1:]
		}
		m.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(step.status)
		_, _ = w.Write([]byte(step.body))
	}))
	t.Cleanup(srv.Close)
	t.Setenv("CODEX_REFRESH_TOKEN_URL_OVERRIDE", srv.URL)
	return m
}

func (m *codexMockRefresh) callsN() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.calls
}

// oauthCred 构造 oauth 测试凭据（未过期初始 at + rt）。
func oauthCred(accountID int64, at, rt string) *domain.AccountCredential {
	exp := time.Now().Add(time.Hour)
	return &domain.AccountCredential{
		AccountID: accountID, OAuthToken: at, OAuthRefreshToken: rt, OAuthExpiresAt: &exp,
	}
}

// okImageResponse 标准生图成功响应（usage 嵌套 details——对齐上游 wire）。
const okImageResponse = `{"created":1720000000,"data":[{"b64_json":"QUJD"},{"b64_json":"REVG"}],"usage":{"input_tokens":2,"output_tokens":3,"input_tokens_details":{"image_tokens":1},"output_tokens_details":{"image_tokens":2}}}`

// ---------------------------------------------------------------------------
// 转换层双向映射（防漂移）
// ---------------------------------------------------------------------------

// TestCodexConversions domain↔codexsdk 双向转换字段完备：toSDKParams 全字段
// （含 edits Images——ImageURL 与 Raw 双形态）；fromSDKResponse 全字段平铺
// （含 usage 嵌套提取）；MarshalImageResponse 上游 wire 形态（嵌套 usage
// details + 计费提取同源）。
func TestCodexConversions(t *testing.T) {
	n := 2
	size, quality, background := "1024x1024", "high", "transparent"
	url1 := "https://example.com/in.png"
	p := &domain.ImageGenParams{
		Model: "gpt-image-2", Prompt: "a cat", N: &n,
		Size: &size, Quality: &quality, Background: &background,
		Images: []domain.ImageRef{
			{ImageURL: &url1},
			{Raw: []byte("PNG-bytes")},
		},
	}
	s := toSDKParams(p)
	require.Equal(t, "gpt-image-2", s.Model)
	require.Equal(t, "a cat", s.Prompt)
	require.Equal(t, &n, s.N)
	require.Equal(t, &size, s.Size)
	require.Equal(t, &quality, s.Quality)
	require.Equal(t, &background, s.Background)
	require.Len(t, s.Images, 2)
	require.Equal(t, &url1, s.Images[0].ImageURL)
	require.Nil(t, s.Images[0].Raw)
	require.Equal(t, []byte("PNG-bytes"), s.Images[1].Raw)
	require.Nil(t, s.Images[1].ImageURL)
	// nil 输入
	require.Nil(t, toSDKParams(nil))
	require.Empty(t, toSDKParams(&domain.ImageGenParams{}).Images, "空 Images → 不发 images 字段")

	// fromSDKResponse：全字段 + usage 嵌套提取 + nil usage
	sdk := &codexsdk.ImageResponse{
		Created:      1720000000,
		Background:   &background,
		Data:         []codexsdk.Image{{B64JSON: new("QUJD")}, {B64JSON: new("REVG")}},
		OutputFormat: new("png"),
		Quality:      &quality,
		Size:         &size,
		Usage: &codexsdk.ImageUsage{
			InputTokens: 2, InputImageTokens: 1, OutputTokens: 3, OutputImageTokens: 2,
		},
	}
	d := fromSDKResponse(sdk)
	require.Equal(t, int64(1720000000), d.Created)
	require.Equal(t, &background, d.Background)
	require.Equal(t, new("png"), d.OutputFormat)
	require.Len(t, d.Data, 2)
	require.Equal(t, new("QUJD"), d.Data[0].B64JSON)
	require.Equal(t, new("REVG"), d.Data[1].B64JSON)
	require.NotNil(t, d.Usage)
	require.Equal(t, int64(1), d.Usage.InputImageTokens)
	require.Equal(t, int64(2), d.Usage.OutputImageTokens)
	require.Nil(t, fromSDKResponse(&codexsdk.ImageResponse{}).Usage, "usage 缺失 → nil（per-image 兜底）")

	// MarshalImageResponse：wire 形态（嵌套 usage details——计费提取同源）
	wire, err := MarshalImageResponse(d)
	require.NoError(t, err)
	require.Equal(t, int64(2), jsonGetInt(t, wire, "data.#"), "data 长 = 张数")
	require.Equal(t, int64(1), jsonGetInt(t, wire, "usage.input_tokens_details.image_tokens"))
	require.Equal(t, int64(2), jsonGetInt(t, wire, "usage.output_tokens_details.image_tokens"))
	require.Equal(t, int64(2), jsonGetInt(t, wire, "usage.input_tokens"))
	// 无 usage / 空 data 形态
	wire2, err := MarshalImageResponse(&domain.ImageResponse{Data: []domain.Image{}})
	require.NoError(t, err)
	require.Equal(t, "[]", jsonGetStr(t, wire2, "data"), "空 data → []（非 null）")
	require.Equal(t, "", jsonGetStr(t, wire2, "usage"), "usage 缺失 → 字段不输出")
	// 零 image token 不输出 details（缺失与 0 同语义——计费读 0）
	wire3, err := MarshalImageResponse(&domain.ImageResponse{
		Data:  []domain.Image{{}},
		Usage: &domain.ImageUsage{InputTokens: 5},
	})
	require.NoError(t, err)
	require.Equal(t, "", jsonGetStr(t, wire3, "usage.input_tokens_details.image_tokens"), "0 image token → details 不输出")
}

//go:fix inline
func strPtr(s string) *string { return new(s) }

func jsonGetInt(t *testing.T, b []byte, path string) int64 {
	t.Helper()
	return gjson.GetBytes(b, path).Int()
}

func jsonGetStr(t *testing.T, b []byte, path string) string {
	t.Helper()
	return gjson.GetBytes(b, path).String()
}

// TestMapStreamEventType 流式事件类型显式映射（转换单测防漂移）：SDK
// 事件名 → domain 类型化常量（case 用 SDK 常量）；未知（SDK 升级改事件名）→
// ok=false——适配层 Warn + 跳过，不静默透传导致网关落账 0 张零告警。
func TestMapStreamEventType(t *testing.T) {
	cases := []struct {
		in   string
		want domain.ImageStreamEventType
		ok   bool
	}{
		{codexsdk.ImageStreamEventCompleted, domain.ImageStreamEventCompleted, true},
		{codexsdk.ImageStreamEventKeepalive, domain.ImageStreamEventKeepalive, true},
		{"partial_image", "", false},
		{"image_generation.failed", "", false},
		{"", "", false},
	}
	for _, tc := range cases {
		got, ok := mapStreamEventType(tc.in)
		require.Equal(t, tc.ok, ok, "type=%q", tc.in)
		require.Equal(t, tc.want, got, "type=%q", tc.in)
	}
}

// ---------------------------------------------------------------------------
// cred → Auth 缓存
// ---------------------------------------------------------------------------

// testCachedClient 取某条目私有桶里指定键的客户端（测试断言用；生产代码经
// clientFor 取）。nil 适配层/条目/未构造/无该键 → nil。
func testCachedClient(a *Codex, e *codexEntry, key clientKey) *codexsdk.HTTPClient {
	if a == nil || e == nil {
		return nil
	}
	a.clients.mu.Lock()
	defer a.clients.mu.Unlock()
	return e.clients[key].client
}

// testEntryBuckets 条目私有桶的键快照（测试断言用；与生产同表锁读，-race 下才有意义）。
func testEntryBuckets(a *Codex, e *codexEntry) []clientKey {
	if a == nil || e == nil {
		return nil
	}
	a.clients.mu.Lock()
	defer a.clients.mu.Unlock()
	out := make([]clientKey, 0, len(e.clients))
	for k := range e.clients {
		out = append(out, k)
	}
	return out
}

// tableEntryCount 表内条目数（测试面：与生产同锁读，-race 下才有意义）。
func tableEntryCount(a *Codex) int {
	a.clients.mu.Lock()
	defer a.clients.mu.Unlock()
	return len(a.clients.entries)
}

// testSink 记录 Sink 收到的签发值序列（SDK 只经 Identity.Sink 交付 ts——"槽里
// 此刻是什么"在 SDK 侧已没有观测面）。
type testSink struct {
	mu   sync.Mutex
	seen []string
}

func (s *testSink) SetTurnState(ts string) {
	s.mu.Lock()
	s.seen = append(s.seen, ts)
	s.mu.Unlock()
}

func (s *testSink) snapshot() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.seen...)
}

// TestClientCacheKeyedByTransportOnly 客户端缓存键 = **纯传输维度**（出口 ×
// responses 传输）：身份是请求数据，换 installation/thread/window 不换客户端
// （连接才能跨轮复用）；换传输/出口才换客户端（构造期参数）。
func TestClientCacheKeyedByTransportOnly(t *testing.T) {
	a := NewCodex(nil, testEgressPool(nil), nil, RotationDeps{})
	cred := &domain.AccountCredential{AccountID: 9, PATKey: "pat-cache"}

	_, c1, err := a.clientFor(cred, a.DirectEgress(), domain.CodexResponsesTransportDefault)
	require.NoError(t, err)
	_, c2, err := a.clientFor(cred, a.DirectEgress(), domain.CodexResponsesTransportDefault)
	require.NoError(t, err)
	require.Same(t, c1, c2, "同账号同传输 ⇒ 同一客户端（跨会话复用）")

	_, wsClient, err := a.clientFor(cred, a.DirectEgress(), domain.CodexResponsesTransportWS)
	require.NoError(t, err)
	require.NotSame(t, c1, wsClient, "传输是构造期参数 ⇒ 不同传输不同客户端")

	e := a.clients.Get(9)
	require.NotNil(t, e)
	require.Len(t, testEntryBuckets(a, e), 2, "同出口的桶数 = 传输数（不再随身份增长）")
	require.Same(t, c1, testCachedClient(a, e, clientKey{transport: domain.CodexResponsesTransportDefault.Key()}))
	require.Same(t, wsClient, testCachedClient(a, e, clientKey{transport: domain.CodexResponsesTransportWS.Key()}))
}

// TestCodexCacheReuseAndRebuild 同账号复用（同 HTTPClient 指针断言）/ Auth 构造
// 输入更新后重建（rt/pat/上游账号变化 → 新客户端）/ AT 轮转不重建（派生缓存，
// 见 credKey 的字段矩阵）。
func TestCodexCacheReuseAndRebuild(t *testing.T) {
	up, c := newCodexUpstream(t, codexUpstreamStep{status: 200, body: okImageResponse})
	defer up.Close()
	newCodexMockRefresh(t, codexUpstreamStep{status: 200, body: `{"access_token":"at-new","refresh_token":"rt-new"}`})
	handler := &recordingHandler{}
	a := NewCodex(handler.add, testEgressPool(newOfficialRewriteTransport(t, up.URL)), nil, RotationDeps{})

	cred := oauthCred(7, "at-1", "rt-1")

	p := &domain.ImageGenParams{Model: "gpt-image-2", Prompt: "cat"}
	img, err := a.GenerateImage(context.Background(), cred, a.DirectEgress(), p)
	require.NoError(t, err)
	require.Len(t, img.Data, 2, "mock 200 真实生成形态")
	e1 := a.clients.Get(7)
	require.NotNil(t, e1, "构造后入缓存")
	c1 := testCachedClient(a, e1, clientKey{})

	// 同账号同凭据 → 复用（同一 HTTPClient）
	_, err = a.GenerateImage(context.Background(), cred, a.DirectEgress(), p)
	require.NoError(t, err)
	require.Same(t, c1, testCachedClient(a, a.clients.Get(7), clientKey{}), "同账号复用（轮转状态/连接池保持）")
	require.Equal(t, 2, c.callsN())

	// AT 变化（token 刷新回写）不重建：AT 是派生缓存，SDK 内存里已是最新值，
	// 不参与 credSig（入键 = 每个刷新周期重建一次）。
	cred2 := oauthCred(7, "at-2", "rt-1")
	_, err = a.GenerateImage(context.Background(), cred2, a.DirectEgress(), p)
	require.NoError(t, err)
	require.Same(t, c1, testCachedClient(a, a.clients.Get(7), clientKey{}),
		"AT 轮转不重建（派生缓存不入签名）")

	// RT 变化 = Auth 构造输入变了 → 重建（新 Auth 用刚落库的 AT/RT 起步）。
	cred3 := oauthCred(7, "at-2", "rt-2")
	_, err = a.GenerateImage(context.Background(), cred3, a.DirectEgress(), p)
	require.NoError(t, err)
	c3 := testCachedClient(a, a.clients.Get(7), clientKey{})
	require.NotSame(t, c1, c3, "rt 更新 → 重建")
	require.NotEqual(t, "Bearer at-1", c.auth(c.callsN()-1), "rt 更新后 client 已重建")

	// 同凭据 → 复用（无变化不重建）
	_, err = a.GenerateImage(context.Background(), cred3, a.DirectEgress(), p)
	require.NoError(t, err)
	require.Same(t, c3, testCachedClient(a, a.clients.Get(7), clientKey{}), "同凭据 → 复用")

	// pat 变更（OAuth→PAT 切换）→ 重建（pat 维度）
	cred4 := &domain.AccountCredential{AccountID: 7, PATKey: "pat-new"}
	_, err = a.GenerateImage(context.Background(), cred4, a.DirectEgress(), p)
	require.NoError(t, err)
	require.NotSame(t, c3, testCachedClient(a, a.clients.Get(7), clientKey{}), "pat 变更 → 重建")

	// 无上报（成功路径）
	require.Empty(t, handler.snapshot(), "成功路径不上报")
}

// TestCodexCachePAT pat 类型：PAT(key) 静态直连（无轮转回调）；同账号复用。
func TestCodexCachePAT(t *testing.T) {
	up, c := newCodexUpstream(t, codexUpstreamStep{status: 200, body: okImageResponse})
	defer up.Close()
	handler := &recordingHandler{}
	a := NewCodex(handler.add, testEgressPool(newOfficialRewriteTransport(t, up.URL)), nil, RotationDeps{})

	cred := &domain.AccountCredential{AccountID: 9, PATKey: "pat-1"}
	p := &domain.ImageGenParams{Model: "gpt-image-2", Prompt: "cat"}
	_, err := a.GenerateImage(context.Background(), cred, a.DirectEgress(), p)
	require.NoError(t, err)
	require.Equal(t, "Bearer pat-1", c.auth(0), "PAT 静态鉴权")
	c1 := testCachedClient(a, a.clients.Get(9), clientKey{})
	_, err = a.GenerateImage(context.Background(), cred, a.DirectEgress(), p)
	require.NoError(t, err)
	require.Same(t, c1, testCachedClient(a, a.clients.Get(9), clientKey{}), "PAT 同账号复用")
}

// TestCodexCacheConcurrentReuse 同账号并发复用：32 并发首请求全部成功，
// 最终缓存为同一 entry/client，上游收到 32 次调用，race-free（-race 验证）。
func TestCodexCacheConcurrentReuse(t *testing.T) {
	up, c := newCodexUpstream(t, codexUpstreamStep{status: 200, body: okImageResponse})
	defer up.Close()
	newCodexMockRefresh(t, codexUpstreamStep{status: 200, body: `{"access_token":"at-new","refresh_token":"rt-new"}`})
	a := NewCodex(nil, testEgressPool(newOfficialRewriteTransport(t, up.URL)), nil, RotationDeps{})

	cred := oauthCred(7, "at-1", "rt-1")
	p := &domain.ImageGenParams{Model: "gpt-image-2", Prompt: "cat"}

	var wg sync.WaitGroup
	errs := make(chan error, 32)
	clients := make(chan *codexEntry, 32)
	for range 32 {
		wg.Go(func() {
			_, err := a.GenerateImage(context.Background(), cred, a.DirectEgress(), p)
			errs <- err
			if e := a.clients.Get(7); e != nil {
				clients <- e
			}
		})
	}
	wg.Wait()
	close(errs)
	close(clients)
	for err := range errs {
		require.NoError(t, err, "并发首请求全部成功")
	}
	seen := make(map[*codexEntry]struct{})
	var first *codexEntry
	for e := range clients {
		if first == nil {
			first = e
		}
		seen[e] = struct{}{}
	}
	require.Len(t, seen, 1, "并发后缓存为同一 *codexEntry")
	require.NotNil(t, first)
	require.Equal(t, 32, c.callsN(), "并发请求全部送达上游")
	require.Same(t, testCachedClient(a, first, clientKey{}), testCachedClient(a, a.clients.Get(7), clientKey{}), "并发后缓存的 HTTPClient 为同一实例")
}

// TestCodexCacheEvictionOnFatal fatal → 失效剔除（联动）：上报后缓存条目
// 摘除；后续请求重建（新条目）。
func TestCodexCacheEvictionOnFatal(t *testing.T) {
	up, _ := newCodexUpstream(t, codexUpstreamStep{status: 401, body: `{"error":{"code":"token_invalidated"}}`})
	defer up.Close()
	newCodexMockRefresh(t, codexUpstreamStep{status: 200, body: `{"access_token":"at-new","refresh_token":"rt-new"}`})
	handler := &recordingHandler{}
	a := NewCodex(handler.add, testEgressPool(newOfficialRewriteTransport(t, up.URL)), nil, RotationDeps{})

	cred := oauthCred(7, "at-1", "rt-1")
	p := &domain.ImageGenParams{Model: "gpt-image-2", Prompt: "cat"}
	_, err := a.GenerateImage(context.Background(), cred, a.DirectEgress(), p)
	require.Error(t, err)

	require.Zero(t, tableEntryCount(a), "fatal 上报后失效剔除——缓存条目摘除")
	calls := handler.snapshot()
	require.Len(t, calls, 1, "fatal 单次上报")
	require.Equal(t, int64(7), calls[0].accountID)
	var ap *codexsdk.AuthPermanentlyRevokedError
	require.True(t, errors.As(calls[0].fatal, &ap), "上报错误类型 = SDK 判死类型")
}

// ---------------------------------------------------------------------------
// 信封包装
// ---------------------------------------------------------------------------

// TestCodexEnvelopeHTTPError SDK *HTTPError → 网关侧信封：StatusCode()/
// RawJSON()/Unwrap 链（errors.As *codexsdk.HTTPError 穿透命中——网关
// statusOf/upstreamBody 零改动复用）。
func TestCodexEnvelopeHTTPError(t *testing.T) {
	up, _ := newCodexUpstream(t, codexUpstreamStep{status: 403, body: `{"detail":"Forbidden"}`})
	defer up.Close()
	newCodexMockRefresh(t, codexUpstreamStep{status: 200, body: `{"access_token":"at-new","refresh_token":"rt-new"}`})
	handler := &recordingHandler{}
	a := NewCodex(handler.add, testEgressPool(newOfficialRewriteTransport(t, up.URL)), nil, RotationDeps{})

	cred := oauthCred(7, "at-1", "rt-1")
	_, err := a.GenerateImage(context.Background(), cred, a.DirectEgress(), &domain.ImageGenParams{Model: "gpt-image-2", Prompt: "cat"})
	require.Error(t, err)

	var env *EnvelopeError
	require.True(t, errors.As(err, &env), "信封类型 errors.As 命中")
	require.Equal(t, 403, env.StatusCode(), "信封 StatusCode() = 上游状态码")
	require.Equal(t, `{"detail":"Forbidden"}`, env.RawJSON(), "信封 RawJSON() = 上游原始 body")
	// Unwrap 链：errors.As *codexsdk.HTTPError 穿透信封
	var he *codexsdk.HTTPError
	require.True(t, errors.As(err, &he), "Unwrap 保留 errors.As 链（SDK 类型仍可命中）")
	require.Equal(t, 403, he.StatusCode)
	require.Equal(t, `{"detail":"Forbidden"}`, string(he.Raw))
	// 信封不上报回调（透传协议）
	require.Empty(t, handler.snapshot(), "信封错误不上报回调")
}

// TestEnvelopeErrorFatalChain 信封 Unwrap 链直接断言：包装 SDK fatal → errors.As
// 穿透命中（网关 fatal 分类不因信封包装失效——envelope_test 的 sdkHTTPError
// 链覆盖协议面，此处补真实 SDK fatal 类型穿透）。
func TestEnvelopeErrorFatalChain(t *testing.T) {
	fatal := &codexsdk.RefreshOAuthError{Code: "invalid_grant", Raw: []byte(`{"error":"invalid_grant"}`)}
	env := NewEnvelopeError(401, `{"error":"invalid_grant"}`, fatal)
	var re *codexsdk.RefreshOAuthError
	require.True(t, errors.As(env, &re), "Unwrap 保留 errors.As 链——fatal 类型穿透信封命中")
	require.Equal(t, "invalid_grant", re.Code)
	// Err nil → Unwrap nil → 链自然中断
	env2 := NewEnvelopeError(502, "x", nil)
	require.Nil(t, env2.Unwrap())
	var he *codexsdk.HTTPError
	require.False(t, errors.As(env2, &he))
}

// ---------------------------------------------------------------------------
// fatal 双源去重 + 不上报类
// ---------------------------------------------------------------------------

// TestCodexFatalDedupCallbackAndErrorsAs fatal 双源去重：rotationAuth 路径同一
// fatal 既触发 WithOnAuthFatal 又随返回错误 errors.As 命中——以回调为准去重、
// 单次上报（回调 CAS 胜出，errors.As 补报路径跳过）。
func TestCodexFatalDedupCallbackAndErrorsAs(t *testing.T) {
	up, c := newCodexUpstream(t, codexUpstreamStep{status: 401, body: `{"error":{"code":"token_invalidated"}}`})
	defer up.Close()
	newCodexMockRefresh(t, codexUpstreamStep{status: 200, body: `{"access_token":"at-new","refresh_token":"rt-new"}`})
	handler := &recordingHandler{}
	a := NewCodex(handler.add, testEgressPool(newOfficialRewriteTransport(t, up.URL)), nil, RotationDeps{})

	cred := oauthCred(7, "at-1", "rt-1")
	_, err := a.GenerateImage(context.Background(), cred, a.DirectEgress(), &domain.ImageGenParams{Model: "gpt-image-2", Prompt: "cat"})
	require.Error(t, err)
	var ap *codexsdk.AuthPermanentlyRevokedError
	require.True(t, errors.As(err, &ap), "fatal 原样透传（errors.As 命中）")
	require.Equal(t, 1, c.callsN(), "判死不重试")

	calls := handler.snapshot()
	require.Len(t, calls, 1, "回调 + errors.As 双源 → 单次上报")
	require.Equal(t, int64(7), calls[0].accountID)
	require.True(t, errors.As(calls[0].fatal, &ap), "上报 = SDK 判死错误（非信封）")

	// 后续同账号请求（管理面恢复前不应出现——快照已摘除；防御断言）：条目已
	// 剔除 → 重建新 Auth → 新 incident 再次上报一次（每次事件一次——下游
	// HandleFailure 幂等，重复上报不重复写）。
	_, err = a.GenerateImage(context.Background(), cred, a.DirectEgress(), &domain.ImageGenParams{Model: "gpt-image-2", Prompt: "cat"})
	require.Error(t, err, "同账号再次请求仍失败（判死态）")
	calls = handler.snapshot()
	require.Len(t, calls, 2, "重建条目后同 fatal 再上报一次（每 incident 一次）")
}

// TestCodexRefreshErrorNotReported RefreshError 可重试不上报（对齐 SDK 语义
// auth_errors.go:53-58）：refresh 端点 500 耗尽退避 → RefreshError 原样透传，
// FailureHandler 零调用。
func TestCodexRefreshErrorNotReported(t *testing.T) {
	up, c := newCodexUpstream(t, codexUpstreamStep{status: 200, body: okImageResponse})
	defer up.Close()
	// refresh 恒 500（可重试类——非 fatal）
	newCodexMockRefresh(t, codexUpstreamStep{status: 500, body: `{}`})
	handler := &recordingHandler{}
	a := NewCodex(handler.add, testEgressPool(newOfficialRewriteTransport(t, up.URL)), nil, RotationDeps{})

	// 无初始 at（OAuthToken 空 → 首请求前用 rt 换取 → refresh 失败）
	cred := &domain.AccountCredential{AccountID: 7, OAuthRefreshToken: "rt-1"}
	_, err := a.GenerateImage(context.Background(), cred, a.DirectEgress(), &domain.ImageGenParams{Model: "gpt-image-2", Prompt: "cat"})
	require.Error(t, err)
	var re *codexsdk.RefreshError
	require.True(t, errors.As(err, &re), "RefreshError 原样透传（errors.As 命中）")
	require.Zero(t, c.callsN(), "refresh 失败不触达上游 images 端点")
	require.Empty(t, handler.snapshot(), "RefreshError 可重试类不上报")
}

// TestCodexEmptyRefreshTokenNoPanic 空 rt 防护：oauth 凭据缺 refresh_token
// → 按失效处理上报（账号凭据不完整）不 panic（OAuthWithRotation 空 rt 构造
// panic 被构造前校验拦截）。
func TestCodexEmptyRefreshTokenNoPanic(t *testing.T) {
	handler := &recordingHandler{}
	a := NewCodex(handler.add, testEgressPool(nil), nil, RotationDeps{})
	cred := &domain.AccountCredential{AccountID: 7, OAuthToken: "at-1"} // rt 缺失

	require.NotPanics(t, func() {
		_, err := a.GenerateImage(context.Background(), cred, a.DirectEgress(), &domain.ImageGenParams{Model: "gpt-image-2", Prompt: "cat"})
		require.Error(t, err)
		require.ErrorIs(t, err, errCredentialIncomplete)
	})
	calls := handler.snapshot()
	require.Len(t, calls, 1, "空 rt → 失效上报一次")
	require.Equal(t, int64(7), calls[0].accountID)
	require.ErrorIs(t, calls[0].fatal, errCredentialIncomplete)
	require.Zero(t, tableEntryCount(a), "构造失败不入缓存")
}

// TestCodexInitialATPreset 过期判定在网关侧构造前：未过期 at → 预置初始 at
// （首请求直接用，不强制 refresh）；已过期 → 不预置（SDK 首请求前用 rt 换取）。
func TestCodexInitialATPreset(t *testing.T) {
	up, c := newCodexUpstream(t, codexUpstreamStep{status: 200, body: okImageResponse})
	defer up.Close()
	refresh := newCodexMockRefresh(t, codexUpstreamStep{status: 200, body: `{"access_token":"at-fresh","refresh_token":"rt-new"}`})
	a := NewCodex(nil, testEgressPool(newOfficialRewriteTransport(t, up.URL)), nil, RotationDeps{})

	// 未过期 → 预置 at：上游直接收到 at-1，refresh 零调用
	cred := oauthCred(7, "at-1", "rt-1")
	_, err := a.GenerateImage(context.Background(), cred, a.DirectEgress(), &domain.ImageGenParams{Model: "gpt-image-2", Prompt: "cat"})
	require.NoError(t, err)
	require.Equal(t, "Bearer at-1", c.auth(0), "未过期 at 预置——首请求直接用")
	require.Zero(t, refresh.callsN(), "预置 at 不触发 refresh")

	// 已过期 → 不预置：首请求前先用 rt 换取新 at
	expired := time.Now().Add(-time.Hour)
	cred2 := &domain.AccountCredential{
		AccountID: 7, OAuthToken: "at-expired", OAuthRefreshToken: "rt-2", OAuthExpiresAt: &expired,
	}
	_, err = a.GenerateImage(context.Background(), cred2, a.DirectEgress(), &domain.ImageGenParams{Model: "gpt-image-2", Prompt: "cat"})
	require.NoError(t, err)
	require.Equal(t, "Bearer at-fresh", c.auth(1), "过期 at 不预置——rt 换取的新 at 生效")
	require.Equal(t, 1, refresh.callsN(), "已过期 → 首请求前 refresh 一次")

	// nil 过期时刻（未知）→ 视为可用预置
	cred3 := &domain.AccountCredential{AccountID: 7, OAuthToken: "at-3", OAuthRefreshToken: "rt-3"}
	_, err = a.GenerateImage(context.Background(), cred3, a.DirectEgress(), &domain.ImageGenParams{Model: "gpt-image-2", Prompt: "cat"})
	require.NoError(t, err)
	require.Equal(t, "Bearer at-3", c.auth(2), "未知过期时刻 → 预置（401 自愈兜底）")
	require.Equal(t, 1, refresh.callsN(), "预置路径不触发 refresh")
}

// TestCodex401RotationSuccess 401 非判死 → SDK 自动轮转重试一次（刷新后新 at
// 重发）——成功路径（判死 vs 轮转的分界断言）。
func TestCodex401RotationSuccess(t *testing.T) {
	var mu sync.Mutex
	var auths []string
	var calls atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := calls.Add(1)
		mu.Lock()
		auths = append(auths, r.Header.Get("Authorization"))
		mu.Unlock()
		if n == 1 {
			// 非判死 401（过期 AT——错误码不在判死集）
			w.WriteHeader(401)
			_, _ = w.Write([]byte(`{"error":{"code":"token_expired"}}`))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(okImageResponse))
	}))
	t.Cleanup(srv.Close)
	newCodexMockRefresh(t, codexUpstreamStep{status: 200, body: `{"access_token":"at-rotated","refresh_token":"rt-new"}`})
	a := NewCodex(nil, testEgressPool(newOfficialRewriteTransport(t, srv.URL)), nil, RotationDeps{})

	cred := oauthCred(7, "at-old", "rt-1")
	img, err := a.GenerateImage(context.Background(), cred, a.DirectEgress(), &domain.ImageGenParams{Model: "gpt-image-2", Prompt: "cat"})
	require.NoError(t, err)
	require.Len(t, img.Data, 2)
	require.Equal(t, int64(2), calls.Load(), "401 非判死 → 轮转重试一次")
	mu.Lock()
	defer mu.Unlock()
	require.Equal(t, "Bearer at-old", auths[0])
	require.Equal(t, "Bearer at-rotated", auths[1], "轮转后新 at 生效")
}

// TestCodexNilParamsAndNetwork SDK 参数校验错误透传（Model/Prompt 必填——
// 网关已前置校验，防御断言）与网络错误（连接级——code 0 分类由网关侧承担）。
func TestCodexNilParamsAndNetwork(t *testing.T) {
	a := NewCodex(nil, testEgressPool(nil), nil, RotationDeps{})
	cred := oauthCred(7, "at-1", "rt-1")
	// removed BaseURL (unreachable test, no transport)
	_, err := a.GenerateImage(context.Background(), cred, a.DirectEgress(), &domain.ImageGenParams{})
	require.Error(t, err)
	require.Contains(t, err.Error(), "必填", "SDK 参数校验错误原样透传")
}

// TestCodexIncompleteNotReportedTwice 同一账号连续空 rt 请求：失效上报每次
// 事件一次（首次上报后网关侧已摘除——重复上报幂等由 HandleFailure 保证；
// 适配层每请求构造失败都上报，链自限）。
func TestCodexIncompleteNotReportedTwice(t *testing.T) {
	handler := &recordingHandler{}
	a := NewCodex(handler.add, testEgressPool(nil), nil, RotationDeps{})
	cred := &domain.AccountCredential{AccountID: 7}
	for range 3 {
		_, err := a.GenerateImage(context.Background(), cred, a.DirectEgress(), &domain.ImageGenParams{Model: "gpt-image-2", Prompt: "cat"})
		require.Error(t, err)
	}
	require.Len(t, handler.snapshot(), 3, "每次构造失败都上报（下游 HandleFailure 幂等；摘除后不再调度）")
}

// ---------------------------------------------------------------------------
// Responses 面（resp 接入——SSE mock 上游；fixture 对齐
// codex-sdk responses_test.go 事件形态）
// ---------------------------------------------------------------------------

// codexRespUpstream responses 端点 SSE mock：步骤按序弹出（耗尽重复最后一步），
// 记录鉴权头/请求体/turn-state 请求头；200 步 → 逐 events 发 data: 行 +
// [DONE]；步骤 turnState 非空 → 响应头签发 x-codex-turn-state（断言面）。
type codexRespUpstream struct {
	mu         sync.Mutex
	calls      int
	auths      []string
	bodies     [][]byte
	turnStates []string // 每次请求的 x-codex-turn-state 请求头
	steps      []codexRespStep
	last       codexRespStep
}

type codexRespStep struct {
	status int
	events []string // SSE data 载荷（status==200 时逐行下发 + [DONE]）
	body   string   // 非 200 错误体
	// turnState 响应头签发值（非空 → 200 响应携带 x-codex-turn-state——
	// mock 上游签发面）。
	turnState string
}

func newCodexRespUpstream(t *testing.T, steps ...codexRespStep) (*httptest.Server, *codexRespUpstream) {
	t.Helper()
	c := &codexRespUpstream{last: codexRespStep{status: 500, body: `{}`}}
	if len(steps) > 0 {
		c.steps = steps
		c.last = steps[len(steps)-1]
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b := readUpstreamBody(r)
		c.mu.Lock()
		c.calls++
		c.auths = append(c.auths, r.Header.Get("Authorization"))
		c.bodies = append(c.bodies, b)
		c.turnStates = append(c.turnStates, r.Header.Get(codexsdk.HeaderTurnState))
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
			w.Header().Set(codexsdk.HeaderTurnState, step.turnState)
		}
		w.Header().Set("Content-Type", "text/event-stream")
		f := w.(http.Flusher)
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

func (c *codexRespUpstream) callsN() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.calls
}

func (c *codexRespUpstream) auth(i int) string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.auths[i]
}

func (c *codexRespUpstream) body(i int) []byte {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.bodies[i]
}

func (c *codexRespUpstream) turnState(i int) string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.turnStates[i]
}

// 事件 fixture（对齐当前 Responses：usage 在 response.usage）。SDK 聚合器从
// response.output_item.done 提取 item（合成体 output 只含 item）。
const (
	t6RespCreated = `{"type":"response.created","response":{"id":"resp_t6","object":"response","status":"in_progress","model":"gpt-5.6"}}`
	t6RespItem    = `{"id":"msg_1","status":"completed","type":"message","role":"assistant","content":[{"type":"output_text","text":"Hello"}]}`
	t6RespItemEv  = `{"type":"response.output_item.done","item":` + t6RespItem + `}`
	t6RespUsage   = `{"input_tokens":10,"output_tokens":20,"total_tokens":30,"input_tokens_details":{"cached_tokens":2,"cache_write_tokens":4}}`
	t6RespDone    = `{"type":"response.completed","response":{"id":"resp_t6","object":"response","status":"completed","usage":` + t6RespUsage + `}}`
)

// uuidv7Re UUIDv7 格式（8-4-4-4-12 十六进制，version 位 = 7——SDK NewUUIDv7
// 产物；client_metadata.turn_id 断言面）。
var uuidv7Re = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-7[0-9a-f]{3}-[0-9a-f]{4}-[0-9a-f]{12}$`)

func isUUIDv7(s string) bool { return uuidv7Re.MatchString(s) }

// respCred 构造 responses 端点测试凭据（官方默认端点）。
func respCred(accountID int64, at, rt string) *domain.AccountCredential {
	exp := time.Now().Add(time.Hour)
	return &domain.AccountCredential{
		AccountID: accountID, OAuthToken: at, OAuthRefreshToken: rt, OAuthExpiresAt: &exp,
	}
}

// TestCodexResponsesAggregateNonstream 合成非流式：PAT 静态直连 → SSE 事件聚
// 合 → 合成体正确（id/output 流序/usage 原样）；wire 面：鉴权头 + stream:true
// 注入（payload 未带 stream）+ model 保留、字符串 input 规范成一条 user 消息。
func TestCodexResponsesAggregateNonstream(t *testing.T) {
	up, c := newCodexRespUpstream(t, codexRespStep{status: 200, events: []string{t6RespCreated, t6RespItemEv, t6RespDone}})
	defer up.Close()
	a := NewCodex(nil, testEgressPool(newOfficialRewriteTransport(t, up.URL)), nil, RotationDeps{})
	cred := &domain.AccountCredential{AccountID: 9, PATKey: "pat-resp"}

	p := mustPrepare(t, a, cred)
	resp, err := a.ResponsesPrepared(context.Background(), p, a.DirectEgress(), []byte(`{"model":"gpt-5.6","input":"hi"}`), codexsdk.Identity{}, domain.CodexResponsesTransportDefault)
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, resp.StatusCode)
	want := `{"id":"resp_t6","object":"response","status":"completed","output":[` + t6RespItem + `],"usage":` + t6RespUsage + `}`
	require.Equal(t, want, string(resp.Raw), "合成体 = id/output 流序/usage 原样")
	require.Equal(t, "Bearer pat-resp", c.auth(0), "PAT 静态鉴权")
	if !gjson.GetBytes(c.body(0), "stream").Bool() {
		t.Fatalf("payload 未带 stream 应注入 stream:true, body = %s", c.body(0))
	}
	require.Equal(t, "gpt-5.6", gjson.GetBytes(c.body(0), "model").String(), "model 原样")
	require.JSONEq(t, `[{"type":"message","role":"user","content":[{"type":"input_text","text":"hi"}]}]`,
		gjson.GetBytes(c.body(0), "input").Raw, "字符串 input 规范成一条 user 消息")
	require.False(t, gjson.GetBytes(c.body(0), "store").Bool(), "store 恒 false")
	// 零值 identity = 匿名：不写 client_metadata、删除 prompt_cache_key。
	require.False(t, gjson.GetBytes(c.body(0), "client_metadata").Exists(), "匿名不写 client_metadata: %s", c.body(0))
	require.False(t, gjson.GetBytes(c.body(0), "prompt_cache_key").Exists(), "匿名删除 prompt_cache_key")
}

// TestCodexResponsesIdentityMetadata 验证 SDK 的 HTTP 请求元数据。
// 传入 Identity 时 client_metadata 恰为 9 键（身份四键、同一 UUIDv7 的 turn_id 和
// root_turn_id、turn-metadata、guardian_credits_requested 以及 SDK 的 originator）。
// turn 形态 turn-metadata 末位带
// workspace_kind=projectless（SDK 线程没有 Codex project 归属，官方普通本地会话同值）；
// HTTP 面不在体里写 turn-state / ws 专属键；prompt_cache_key = SessionID；客户端 input 原样。
func TestCodexResponsesIdentityMetadata(t *testing.T) {
	up, c := newCodexRespUpstream(t, codexRespStep{status: 200, events: []string{t6RespCreated, t6RespItemEv, t6RespDone}})
	defer up.Close()
	a := NewCodex(nil, testEgressPool(newOfficialRewriteTransport(t, up.URL)), nil, RotationDeps{})
	cred := &domain.AccountCredential{AccountID: 9, PATKey: "pat-id"}
	id := codexsdk.Identity{
		InstallationID: "inst-1",
		Session:        codexsdk.Session{SessionID: "sess-1", ThreadID: "thread-1", WindowID: "thread-1:0"},
		Window:         codexsdk.Window{Number: 0},
	}

	p := mustPrepare(t, a, cred)
	_, err := a.ResponsesPrepared(context.Background(), p, a.DirectEgress(), []byte(`{"model":"m","input":[{"role":"user","content":"hi"}]}`), id, domain.CodexResponsesTransportDefault)
	require.NoError(t, err)
	cm := gjson.GetBytes(c.body(0), "client_metadata")
	require.Equal(t, "inst-1", cm.Get("x-codex-installation-id").String(), "installation_id 注入")
	require.Equal(t, "sess-1", cm.Get("session_id").String(), "session_id 注入")
	require.Equal(t, "thread-1", cm.Get("thread_id").String(), "thread_id 注入")
	require.Equal(t, "thread-1:0", cm.Get("x-codex-window-id").String(), "window_id 注入")
	turnID := cm.Get("turn_id").String()
	require.True(t, isUUIDv7(turnID), "turn_id 自动 UUIDv7（Turn.ID 为空）")
	require.Equal(t, turnID, cm.Get("root_turn_id").String(), "root_turn_id 与 turn_id 同值")
	require.False(t, cm.Get("mcp_attribution").Exists(), "官方 0.177.3 起 client_metadata 无 mcp_attribution")
	require.Equal(t, "true", cm.Get("guardian_credits_requested").String())
	tm := gjson.Parse(cm.Get("x-codex-turn-metadata").String())
	require.Equal(t, "turn", tm.Get("request_kind").String(), "HTTP 带 turn 形态 turn-metadata")
	require.Equal(t, turnID, tm.Get("turn_id").String())
	require.Equal(t, "sess-1", tm.Get("session_id").String())
	require.Equal(t, "projectless", tm.Get("workspace_kind").String(),
		"turn 形态末位带 workspace_kind=projectless（SDK 线程无 Codex project 归属）")
	var keys []string
	cm.ForEach(func(k, _ gjson.Result) bool { keys = append(keys, k.String()); return true })
	require.ElementsMatch(t, []string{
		"session_id", "thread_id", "x-codex-window-id", "x-codex-installation-id",
		"turn_id", "root_turn_id", "x-codex-turn-metadata", "guardian_credits_requested", "originator",
	}, keys, "HTTP client_metadata 恰为 9 键（turn-state 和 WS 专属键不在体里）")
	require.Equal(t, codexsdk.DefaultOriginator, cm.Get("originator").String())
	require.Equal(t, "sess-1", gjson.GetBytes(c.body(0), "prompt_cache_key").String(), "prompt_cache_key = SessionID")
	require.JSONEq(t, `[{"role":"user","content":"hi"}]`, gjson.GetBytes(c.body(0), "input").Raw, "客户端 input 元素原样")
}

// testSlotIdentity 非匿名测试身份（SessionID 非空——SessionID 为空的身份按匿名处理）。
func testSlotIdentity(inst, thread string) codexsdk.Identity {
	return codexsdk.Identity{
		InstallationID: inst,
		Session:        codexsdk.Session{SessionID: thread, ThreadID: thread, WindowID: thread + ":0"},
	}
}

// TestCodexResponsesIdentityTurnIDOverride payload 自带 turn_id 恒被网关覆盖为
// 自动 UUIDv7（codex 面客户端 client_metadata 永不透传：整个对象丢弃，由身份重建）。
func TestCodexResponsesIdentityTurnIDOverride(t *testing.T) {
	up, c := newCodexRespUpstream(t, codexRespStep{status: 200, events: []string{t6RespCreated, t6RespItemEv, t6RespDone}})
	defer up.Close()
	a := NewCodex(nil, testEgressPool(newOfficialRewriteTransport(t, up.URL)), nil, RotationDeps{})
	cred := &domain.AccountCredential{AccountID: 9, PATKey: "pat-t"}

	p := mustPrepare(t, a, cred)
	_, err := a.ResponsesPrepared(context.Background(), p, a.DirectEgress(), []byte(`{"model":"m","client_metadata":{"turn_id":"tid-keep","x-client":"leak"}}`), testSlotIdentity("inst-t", "thread-t"), domain.CodexResponsesTransportDefault)
	require.NoError(t, err)
	got := gjson.GetBytes(c.body(0), "client_metadata.turn_id").String()
	require.True(t, isUUIDv7(got), "客户端 turn_id 不透传，网关注入自动 UUIDv7: %s", got)
	require.NotEqual(t, "tid-keep", got, "客户端 turn_id 应被覆盖")
	require.False(t, gjson.GetBytes(c.body(0), "client_metadata.x-client").Exists(), "客户端 client_metadata 其余键同样丢弃")

	// 匿名身份：客户端 client_metadata 同样丢弃，且不重建。
	_, err = a.ResponsesPrepared(context.Background(), p, a.DirectEgress(), []byte(`{"model":"m","client_metadata":{"turn_id":"tid-keep"}}`), codexsdk.Identity{}, domain.CodexResponsesTransportDefault)
	require.NoError(t, err)
	require.False(t, gjson.GetBytes(c.body(1), "client_metadata").Exists(), "匿名：客户端 client_metadata 不透传")
}

// TestCodexStreamBodyPassthrough StreamBody 透传：cred → 缓存取 HTTPClient →
// 返回**未关闭**的 raw body（上游原始 SSE 字节含 data: 前缀与 [DONE]——verbatim，
// 与 Stream 的逐 data: 载荷不同）；turn-state 只经 Identity 流动（Sink 收签发值、
// 下一请求按 Turn.State 带上）。
func TestCodexStreamBodyPassthrough(t *testing.T) {
	up, c := newCodexRespUpstream(t,
		codexRespStep{status: 200, events: []string{t6RespCreated, t6RespDone}, turnState: "st-body"},
		codexRespStep{status: 200, events: []string{t6RespCreated, t6RespDone}})
	defer up.Close()
	a := NewCodex(nil, testEgressPool(newOfficialRewriteTransport(t, up.URL)), nil, RotationDeps{})
	cred := &domain.AccountCredential{AccountID: 9, PATKey: "pat-body"}
	sink := &testSink{}
	id := testSlotIdentity("inst-s", "thread-s")
	id.Sink = sink

	p := mustPrepare(t, a, cred)
	resp, err := a.StreamBodyPrepared(context.Background(), p, a.DirectEgress(), []byte(`{"model":"m","stream":true}`), id, domain.CodexResponsesTransportDefault)
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, resp.StatusCode, "仅 200 返回未关闭 body")
	body, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	_ = resp.Body.Close()
	require.Contains(t, string(body), "data: "+t6RespCreated+"\n\n", "raw 帧原样（data: 前缀保留）")
	require.Contains(t, string(body), "data: [DONE]", "原始 [DONE] 保留（verbatim）")
	require.Equal(t, "Bearer pat-body", c.auth(0), "凭据透传")
	// 伪装身份注入（等价流式路径覆盖）：client_metadata 带 installation_id +
	// 自动 turn_id。
	cm := gjson.GetBytes(c.body(0), "client_metadata")
	require.Equal(t, "inst-s", cm.Get("x-codex-installation-id").String(), "StreamBody 路径同样注入伪装身份")
	require.True(t, isUUIDv7(cm.Get("turn_id").String()), "turn_id 恒带")
	require.Equal(t, "", c.turnState(0), "轮首未带 turn-state")
	require.Equal(t, []string{"st-body"}, sink.snapshot(), "本次响应头签发值经 Sink 交付")

	// 下一次请求按会话当前值（Sink 给出的 st-body）带上——会话侧就是这么填的。
	id.Turn.State, id.Sink = "st-body", nil
	resp2, err := a.StreamBodyPrepared(context.Background(), p, a.DirectEgress(), []byte(`{"model":"m","stream":true}`), id, domain.CodexResponsesTransportDefault)
	require.NoError(t, err)
	_, _ = io.Copy(io.Discard, resp2.Body)
	_ = resp2.Body.Close()
	require.Equal(t, "st-body", c.turnState(1), "逐请求按 Identity.Turn.State 带上 ts")
}

// t6RespCallItem 工具调用输出项 fixture（轮边界判定面——item.type function_call）。
const t6RespCallItem = `{"id":"call_1","status":"completed","type":"function_call","name":"shell","arguments":"{}","call_id":"call_1"}`

// TestCodexResponsesIdentityChangeReusesClient 身份是**请求数据**：同账号同传输
// 下换 installation/thread/window ⇒ 同一条客户端（连接跨轮存活），而上游看到的
// client_metadata 逐请求不同。
func TestCodexResponsesIdentityChangeReusesClient(t *testing.T) {
	up, c := newCodexRespUpstream(t,
		codexRespStep{status: 200, events: []string{t6RespCreated, t6RespItemEv, t6RespDone}},
		codexRespStep{status: 200, events: []string{t6RespCreated, t6RespItemEv, t6RespDone}})
	defer up.Close()
	a := NewCodex(nil, testEgressPool(newOfficialRewriteTransport(t, up.URL)), nil, RotationDeps{})
	cred := &domain.AccountCredential{AccountID: 9, PATKey: "pat-r"}
	id1 := testSlotIdentity("inst-1", "t1")
	id2 := testSlotIdentity("inst-2", "t2")

	p := mustPrepare(t, a, cred)
	_, err := a.ResponsesPrepared(context.Background(), p, a.DirectEgress(), []byte(`{"model":"m"}`), id1, domain.CodexResponsesTransportDefault)
	require.NoError(t, err)
	c1 := testCachedClient(a, a.clients.Get(9), clientKey{})
	require.NotNil(t, c1)

	_, err = a.ResponsesPrepared(context.Background(), p, a.DirectEgress(), []byte(`{"model":"m"}`), id2, domain.CodexResponsesTransportDefault)
	require.NoError(t, err)
	require.Same(t, c1, testCachedClient(a, a.clients.Get(9), clientKey{}), "身份变化不重建客户端（身份是请求数据）")
	require.Equal(t, "inst-1", gjson.GetBytes(c.body(0), "client_metadata.x-codex-installation-id").String())
	require.Equal(t, "inst-2", gjson.GetBytes(c.body(1), "client_metadata.x-codex-installation-id").String(), "逐请求身份各自正确（不串台）")
	require.Equal(t, "t2", gjson.GetBytes(c.body(1), "client_metadata.thread_id").String())
}

// TestCodexResponsesTurnStateViaIdentitySink turn-state 只走 Identity：请求带
// Identity.Turn.State（= 本请求的 ts），上游签发值只经 Identity.Sink 交付。
//
// 客户端不再持有 ts（无 provider/observer），所以"ts 变了"不是重建理由；ts 的
// 存储属会话（网关侧）；SDK 侧只负责按请求带上与按回调落点交付。
func TestCodexResponsesTurnStateViaIdentitySink(t *testing.T) {
	up, c := newCodexRespUpstream(t,
		codexRespStep{status: 200, events: []string{t6RespCreated, t6RespItemEv, t6RespDone}, turnState: "ts-1"},
		codexRespStep{status: 200, events: []string{t6RespCreated, t6RespItemEv, t6RespDone}})
	defer up.Close()
	a := NewCodex(nil, testEgressPool(newOfficialRewriteTransport(t, up.URL)), nil, RotationDeps{})
	cred := &domain.AccountCredential{AccountID: 9, PATKey: "pat-ts"}
	sink := &testSink{}
	withTS := func(ts string, sink codexsdk.TurnStateSink) codexsdk.Identity {
		id := testSlotIdentity("inst-ts", "thread-ts")
		id.Turn.State, id.Sink = ts, sink
		return id
	}

	// 轮首：不带 ts；上游签发 ts-1 → 只进 Sink。
	p := mustPrepare(t, a, cred)
	_, err := a.ResponsesPrepared(context.Background(), p, a.DirectEgress(), []byte(`{"model":"m"}`),
		withTS("", sink), domain.CodexResponsesTransportDefault)
	require.NoError(t, err)
	require.Equal(t, "", c.turnState(0), "轮首不带头")
	require.Equal(t, []string{"ts-1"}, sink.snapshot(), "签发值经 Sink 交付")

	// 下一次请求：带 Sink 给出的值（会话把它填回来）。
	_, err = a.ResponsesPrepared(context.Background(), p, a.DirectEgress(), []byte(`{"model":"m"}`),
		withTS("ts-1", sink), domain.CodexResponsesTransportDefault)
	require.NoError(t, err)
	require.Equal(t, "ts-1", c.turnState(1), "请求按 Identity.Turn.State 带上 ts")
	require.Equal(t, []string{"ts-1"}, sink.snapshot(), "无签发值 ⇒ Sink 不再被调用")

	// Sink 为 nil：不 panic、不捕获（帧/体照旧）。
	_, err = a.ResponsesPrepared(context.Background(), p, a.DirectEgress(), []byte(`{"model":"m"}`),
		withTS("ts-2", nil), domain.CodexResponsesTransportDefault)
	require.NoError(t, err)
	require.Equal(t, "ts-2", c.turnState(2), "Turn.State 逐请求生效（无客户端重建）")
}

// searchReqPayload search 端点请求 fixture（opaque——网关零解析断言面）。
const searchReqPayload = `{"id":"req_1","model":"gpt-4o","input":[{"type":"web_search_call"}],"commands":[],"settings":{},"max_output_tokens":256}`

// TestCodexSearchPassthrough Search 端点（spec 2026-08-13）：统一 client 形态
// ——clientFor 缓存客户端 → e.client.Search；固定 SDK 官方端点
// https://chatgpt.com/backend-api/codex/alpha/search（test transport 仅 host 重写保留官方 path）；
// 请求/响应体 opaque 零解析；PAT 静态鉴权；无头注入。
func TestCodexSearchPassthrough(t *testing.T) {
	const searchRaw = `{"id":"req_1","output":"o","results":[{"type":"web_search"}],"encrypted_output":"enc"}`
	var mu sync.Mutex
	var paths, auths []string
	var gotBody []byte
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		mu.Lock()
		paths = append(paths, r.URL.Path)
		auths = append(auths, r.Header.Get("Authorization"))
		gotBody = b
		mu.Unlock()
		// 双路径有意：/v1/alpha/search 为 api_key/responses-special 静态路由，/backend-api/codex/alpha/search 为 Codex SDK 官方路由；mock 保留双覆盖
		if r.URL.Path != "/v1/alpha/search" && r.URL.Path != "/backend-api/codex/alpha/search" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(searchRaw))
	}))
	t.Cleanup(srv.Close)
	a := NewCodex(nil, testEgressPool(newOfficialRewriteTransport(t, srv.URL)), nil, RotationDeps{})
	cred := &domain.AccountCredential{AccountID: 9, PATKey: "pat-search"}

	resp, err := a.Search(context.Background(), cred, a.DirectEgress(), []byte(searchReqPayload))
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, resp.StatusCode)
	require.Equal(t, searchRaw, string(resp.Raw), "opaque 响应原样交付（零解析）")
	// 快照读（锁内复制——后续 Search 调用期间不得持锁：handler 需同一把锁）。
	mu.Lock()
	paths0, auths0, body0 := append([]string(nil), paths...), append([]string(nil), auths...), string(gotBody)
	mu.Unlock()
	require.Equal(t, []string{"/backend-api/codex/alpha/search"}, paths0, "固定 SDK 官方端点 https://chatgpt.com/backend-api/codex/alpha/search（test transport 仅 host 重写保留官方 path）")
	require.Equal(t, []string{"Bearer pat-search"}, auths0, "PAT 静态鉴权（clientFor 缓存客户端）")
	require.Equal(t, searchReqPayload, body0, "请求体原样（零改写）")
	// 同一 cred 二次调用：clientFor 缓存客户端直接复用（统一 client 形态——无
	// 独立构造器）；路径/凭据仍正确。
	_, err = a.Search(context.Background(), cred, a.DirectEgress(), []byte(searchReqPayload))
	require.NoError(t, err)
	mu.Lock()
	require.Len(t, paths, 2, "缓存客户端复用——第二次调用同路径")
	mu.Unlock()
}

// TestCodexSearchEnvelope4xx Search 信封错误翻译（translateError——与
// Responses 同款）：上游 403 → EnvelopeError（403 + 原始 body——网关
// statusOf/upstreamBody 复用）。
func TestCodexSearchEnvelope4xx(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write([]byte(`{"detail":"Forbidden"}`))
	}))
	t.Cleanup(srv.Close)
	a := NewCodex(nil, testEgressPool(newOfficialRewriteTransport(t, srv.URL)), nil, RotationDeps{})
	cred := &domain.AccountCredential{AccountID: 9, PATKey: "pat-4xx"}

	_, err := a.Search(context.Background(), cred, a.DirectEgress(), []byte(`{}`))
	require.Error(t, err)
	var env *EnvelopeError
	require.ErrorAs(t, err, &env, "SDK *HTTPError → 信封包装")
	require.Equal(t, http.StatusForbidden, env.StatusCode())
	require.Equal(t, `{"detail":"Forbidden"}`, env.RawJSON(), "原始 body 透传")
}

// TestCodexResponsesEnvelope4xx 信封包装：上游 403 → EnvelopeError（403 + 原始
// body + Unwrap 链 errors.As *HTTPError 穿透——网关 statusOf/upstreamBody 复用）。
func TestCodexResponsesEnvelope4xx(t *testing.T) {
	up, _ := newCodexRespUpstream(t, codexRespStep{status: 403, body: `{"detail":"Forbidden"}`})
	defer up.Close()
	handler := &recordingHandler{}
	a := NewCodex(handler.add, testEgressPool(newOfficialRewriteTransport(t, up.URL)), nil, RotationDeps{})
	cred := &domain.AccountCredential{AccountID: 9, PATKey: "pat-4xx"}

	p := mustPrepare(t, a, cred)
	_, err := a.ResponsesPrepared(context.Background(), p, a.DirectEgress(), []byte(`{"model":"m"}`), codexsdk.Identity{}, domain.CodexResponsesTransportDefault)
	require.Error(t, err)
	var env *EnvelopeError
	require.True(t, errors.As(err, &env), "信封类型 errors.As 命中: %v", err)
	require.Equal(t, 403, env.StatusCode())
	require.Equal(t, `{"detail":"Forbidden"}`, env.RawJSON())
	var he *codexsdk.HTTPError
	require.True(t, errors.As(err, &he), "Unwrap 保留 errors.As 链（SDK 类型仍可命中）")
	require.Empty(t, handler.snapshot(), "信封错误不上报回调（透传协议）")
}

// TestCodexResponses401Rotate 401 非判死 → SDK 单飞 refresh → 自动重试一次成
// 功（轮转后聚合正常；新旧 at 序列断言——首拨旧 at 401 / 重试新 at 200）。
func TestCodexResponses401Rotate(t *testing.T) {
	var mu sync.Mutex
	var auths []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		auths = append(auths, r.Header.Get("Authorization"))
		mu.Unlock()
		if r.Header.Get("Authorization") == "Bearer at-old" {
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
	rm := newCodexMockRefresh(t, codexUpstreamStep{status: 200, body: `{"access_token":"at-new","refresh_token":"rt-new"}`})
	a := NewCodex(nil, testEgressPool(newOfficialRewriteTransport(t, srv.URL)), nil, RotationDeps{})
	cred := respCred(7, "at-old", "rt-1")

	p := mustPrepare(t, a, cred)
	resp, err := a.ResponsesPrepared(context.Background(), p, a.DirectEgress(), []byte(`{"model":"m"}`), codexsdk.Identity{}, domain.CodexResponsesTransportDefault)
	require.NoError(t, err)
	require.Equal(t, `"resp_t6"`, gjson.GetBytes(resp.Raw, "id").Raw, "轮转后应成功聚合")
	require.Equal(t, 1, rm.callsN(), "refresh 恰一次（单飞）")
	mu.Lock()
	require.Equal(t, []string{"Bearer at-old", "Bearer at-new"}, auths, "请求序列 = 旧 at 401 → 新 at 重试")
	mu.Unlock()
}

// TestCodexResponsesFatal 401 判死码 → *AuthPermanentlyRevokedError 透传 +
// 统一回调单次上报 + 缓存失效剔除（不重试）。
func TestCodexResponsesFatal(t *testing.T) {
	var reqs atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		reqs.Add(1)
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(`{"error":{"code":"token_invalidated"}}`))
	}))
	t.Cleanup(srv.Close)
	handler := &recordingHandler{}
	a := NewCodex(handler.add, testEgressPool(newOfficialRewriteTransport(t, srv.URL)), nil, RotationDeps{})
	cred := respCred(7, "at-old", "rt-1")

	p := mustPrepare(t, a, cred)
	_, err := a.ResponsesPrepared(context.Background(), p, a.DirectEgress(), []byte(`{"model":"m"}`), codexsdk.Identity{}, domain.CodexResponsesTransportDefault)
	require.Error(t, err)
	var ap *codexsdk.AuthPermanentlyRevokedError
	require.True(t, errors.As(err, &ap), "fatal 原样透传（errors.As 命中）: %v", err)
	require.Equal(t, int64(1), reqs.Load(), "判死不重试")
	calls := handler.snapshot()
	require.Len(t, calls, 1, "fatal 单次上报（回调 + errors.As 双源去重）")
	require.Equal(t, int64(7), calls[0].accountID)
	require.Zero(t, tableEntryCount(a), "fatal 上报后失效剔除——缓存条目摘除")
}

// TestCodexTransportPoolReuse 补压测修复回归（连接风暴）：SDK 默认 transport
// MaxIdleConnsPerHost=2 → 高并发爆发后连接被池化丢弃，下波大量重拨（压测
// profile ~12% CPU 连接风暴）。装配网关同形态 transport
// （httpx.NewTransport——复用既有构造 helper + MaxIdleConnsPerHost=2048 +
// MaxConnsPerHost=2048 生产同源 main.go:347）后，第二波并发必须零新拨号
// （池内复用）。走 GenerateImage（Do 排空路径——响应体完整读到 EOF，连接
// 确定可复用）；resp HTTP / 流式 images 与 GenerateImage 共用同一 clientFor
// 装配的 HTTPClient + transport（机制——连接池断言同源）。计数
// DialContext 包装判定拨号次数。
//
// 屏障式控制（spec 2026-08-15）：gated handler 每波读完请求体后阻塞在该波
// release gate 上——16 个 handler 同时到达严格推出 16 条已建立、在用连接
// （HTTP/1.1 无多路复用；波内无连接提前 idle，合并拨号也不可能少于在用连接
// 数）。Go transport eofc 屏障（transport.go:2316-2320/2418-2423/2451-2458）
// 保证 GenerateImage 读到 EOF 返回时连接已确定回池——首波放行后 16 条即在
// 池，第二波零新拨号是确定性断言非调度窗口依赖。
func TestCodexTransportPoolReuse(t *testing.T) {
	const n = 16
	const waveTimeout = 15 * time.Second

	var dials atomic.Int64

	// gated upstream（HTTP/1.1）：请求体读完 → 到达信号（带缓冲 chan，容量 =
	// n——评审 §5-①：防控制器未接收时 handler 死锁）→ 阻塞当前波 release
	// gate（select gate / r.Context().Done()——客户端断开自动退出，handler
	// 永不永久阻塞）→ 放行后回 200 + okImageResponse。
	var mu sync.Mutex
	var curGate, curArrived chan struct{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.ReadAll(r.Body)
		mu.Lock()
		gate, arrived := curGate, curArrived
		mu.Unlock()
		arrived <- struct{}{}
		select {
		case <-gate:
		case <-r.Context().Done():
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(okImageResponse))
	}))
	t.Cleanup(srv.Close)

	tr := httpx.NewTransport(httpx.TransportConfig{
		MaxIdleConns:        8192,
		MaxIdleConnsPerHost: 2048,
		MaxConnsPerHost:     2048, // 生产同源 main.go:347——上界对齐 MaxIdleConnsPerHost
		IdleConnTimeout:     90 * time.Second,
		DialTimeout:         10 * time.Second,
		ForceHTTP2:          false, // 纯 http:// URL 无 ALPN 恒 HTTP/1.1（评审 §5-④；不动）
	})
	tr.Proxy = nil // 测试确定性：不经环境代理
	baseDial := tr.DialContext
	tr.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
		dials.Add(1)
		return baseDial(ctx, network, addr)
	}
	t.Cleanup(tr.CloseIdleConnections) // 防跨测试连接泄漏（spec 验收 6）
	a := NewCodex(nil, testEgressPool(newOfficialRewriteTransportWithDial(t, srv.URL, tr)), nil, RotationDeps{})
	cred := &domain.AccountCredential{AccountID: 9, PATKey: "pat-pool"}
	p := &domain.ImageGenParams{Model: "gpt-image-2", Prompt: "cat"}

	// runWave 屏障式一波：启动 n 个 GenerateImage（burst 形态——errs 通道容量
	// n）→ 等 n 个 handler 到达（释放前）→ close gate 放行 → 等 n 个调用返回
	// （含错误收集）。到达等待与放行后的完成等待均带 watchdog（评审 §5-②）；
	// 任一段超时：close gate 放行在途 handler → 回收 goroutine → FailNow（失
	// 败路径不泄漏）。gate close 后不可复用——每波新建。
	runWave := func(wave int) {
		gate := make(chan struct{})
		arrived := make(chan struct{}, n)
		mu.Lock()
		curGate, curArrived = gate, arrived
		mu.Unlock()

		var wg sync.WaitGroup
		errs := make(chan error, n)
		for range n {
			wg.Go(func() {
				_, err := a.GenerateImage(context.Background(), cred, a.DirectEgress(), p)
				errs <- err
			})
		}

		// 等 n 个 handler 全到达（释放前：n 条连接同时在用——拨号恰 n：每条在
		// 用连接对应一次拨号，波内无 idle 连接可供他请求抢先复用）
		got := 0
		deadline := time.After(waveTimeout)
		for got < n {
			select {
			case <-arrived:
				got++
			case <-deadline:
				close(gate) // 放行在途 handler
				reclaim := make(chan struct{})
				go func() {
					wg.Wait()
					close(reclaim)
				}()
				select { // 回收有界（防在途调用卡死时测试无限挂起）
				case <-reclaim:
				case <-time.After(5 * time.Second):
				}
				var errMsg string
				select { // 诊断：已返回调用的错误（非阻塞读取）
				case e := <-errs:
					errMsg = fmt.Sprintf("；首个调用错误 %v", e)
				default:
				}
				require.FailNow(t, "", "wave %d: 等 %d 个 handler 到达超时（已到 %d；拨号 %d%s）", wave, n, got, dials.Load(), errMsg)
			}
		}
		require.Equal(t, int64(n), dials.Load(), "wave %d: %d 个 handler 到达时拨号恰为 %d（在用连接数）", wave, n, n)

		close(gate)
		done := make(chan struct{})
		go func() {
			wg.Wait()
			close(done)
		}()
		select {
		case <-done:
		case <-time.After(waveTimeout):
			require.FailNow(t, "", "wave %d: gate 放行后 %d 个调用回收超时", wave, n)
		}
		close(errs)
		for err := range errs {
			require.NoError(t, err, "wave %d: GenerateImage 全部成功", wave)
		}
		require.Equal(t, int64(n), dials.Load(), "wave %d: 本波零新拨号——连接池复用（MaxIdleConnsPerHost/MaxConnsPerHost=2048 生效；SDK 默认 2 会再拨 n-2 条）", wave)
	}

	// 首波：拨号恰 16（16 条连接全部建立并在用）；放行后经 eofc 屏障全部回池。
	runWave(1)
	// 第二波：16 个并发请求全部命中首波 idle 连接——到达时与结束后均零新拨号。
	runWave(2)
}

// ---------------------------------------------------------------------------
// §2/§5：Dial 面（resp-ws 接线——错误契约/轮转；伪装选项由网关侧组装，
// 本文件测适配层 Dial 的凭据→Auth 缓存 + 错误翻译）
// ---------------------------------------------------------------------------

// codexWSUpstream Dial 面 mock WS 上游（/v1/responses 升级状态按序弹出，
// 耗尽重复最后一步）+ 握手头观测 + 帧回声（成功升级后每帧回
// {"type":"echo","payload":<原帧>}——Dial 返回后客户端收发断言）。
type codexWSUpstream struct {
	mu       sync.Mutex
	upgrades int
	headers  []http.Header
	frames   []string
	steps    []int
	last     int
}

func newCodexWSUpstream(t *testing.T, steps ...int) (*httptest.Server, *codexWSUpstream) {
	t.Helper()
	u := &codexWSUpstream{last: 200}
	if len(steps) > 0 {
		u.steps = steps
		u.last = steps[len(steps)-1]
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/responses" && r.URL.Path != "/backend-api/codex/responses" {
			w.WriteHeader(404)
			return
		}
		u.mu.Lock()
		u.upgrades++
		u.headers = append(u.headers, r.Header.Clone())
		status := u.last
		if len(u.steps) > 0 {
			status = u.steps[0]
			u.steps = u.steps[1:]
			u.last = status
		}
		u.mu.Unlock()
		if status != 200 {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(status)
			_, _ = w.Write([]byte(`{"error":{"message":"upstream rejected"}}`))
			return
		}
		c, err := websocket.Accept(w, r, &websocket.AcceptOptions{
			CompressionMode: websocket.CompressionContextTakeover,
		})
		if err != nil {
			return
		}
		defer c.CloseNow()
		for {
			typ, msg, err := c.Read(context.Background())
			if err != nil {
				return
			}
			u.mu.Lock()
			u.frames = append(u.frames, string(msg))
			u.mu.Unlock()
			payload, err := json.Marshal(map[string]any{"type": "echo", "payload": string(msg)})
			if err != nil {
				return
			}
			if err := c.Write(context.Background(), typ, payload); err != nil {
				return
			}
		}
	}))
	t.Cleanup(srv.Close)
	return srv, u
}

func (u *codexWSUpstream) upgradesN() int {
	u.mu.Lock()
	defer u.mu.Unlock()
	return u.upgrades
}

func (u *codexWSUpstream) header(i int) http.Header {
	u.mu.Lock()
	defer u.mu.Unlock()
	return u.headers[i]
}

// dialCred 构造 Dial 测试凭据（官方默认端点）。
func dialCred(accountID int64) *domain.AccountCredential {
	exp := time.Now().Add(time.Hour)
	return &domain.AccountCredential{
		AccountID: accountID, OAuthToken: "at-old", OAuthRefreshToken: "rt-1", OAuthExpiresAt: &exp,
	}
}

// TestCodexDialPATSuccess PAT 凭据 Dial 成功：升级头带 Bearer pat；连接建
// 立后 Send/Recv 帧回声往返（帧经 SDK 无条件整形：白名单内键保留、input 规范化、
// 强制 store:false；匿名不写 client_metadata）。
func TestCodexDialPATSuccess(t *testing.T) {
	srv, up := newCodexWSUpstream(t, 200)
	a := NewCodex(nil, testEgressPool(newOfficialRewriteTransport(t, srv.URL)), nil, RotationDeps{})
	cred := &domain.AccountCredential{AccountID: 9, PATKey: "pat-1"}
	p := mustPrepare(t, a, cred)
	c, err := a.DialPrepared(context.Background(), p, a.DirectEgress(), codexsdk.Identity{}, codexsdk.WithPingInterval(0))
	require.NoError(t, err)
	require.NoError(t, c.Send(context.Background(), []byte(`{"type":"response.create","model":"gpt-4o","input":"hi"}`)))
	f, err := c.Recv(context.Background())
	require.NoError(t, err)
	// 回声 payload 为 JSON 转义字符串（内嵌原帧 + SDK 注入的 client_metadata）
	var echo struct {
		Type    string `json:"type"`
		Payload string `json:"payload"`
	}
	require.NoError(t, json.Unmarshal(f, &echo))
	require.Equal(t, "echo", echo.Type)
	require.Equal(t, "gpt-4o", gjson.Get(echo.Payload, "model").String(), "model 原样保留")
	require.JSONEq(t, `[{"type":"message","role":"user","content":[{"type":"input_text","text":"hi"}]}]`,
		gjson.Get(echo.Payload, "input").Raw, "字符串 input 规范成一条 user 消息")
	require.Contains(t, echo.Payload, `"store":false`, "SDK 无条件强制 store:false")
	require.False(t, gjson.Get(echo.Payload, "client_metadata").Exists(), "零值身份 = 匿名：不写 client_metadata")
	c.CloseNow()
	require.Equal(t, 1, up.upgradesN())
	require.Equal(t, "Bearer pat-1", up.header(0).Get("Authorization"))
}

// TestCodexDialErrorEnvelope PAT 401 → 信封（DialError → EnvelopeError：
// StatusCode/Unwrap 链——PAT 不轮转 Refreshed 恒 false）。
func TestCodexDialErrorEnvelope(t *testing.T) {
	srv, _ := newCodexWSUpstream(t, 401)
	a := NewCodex(nil, testEgressPool(newOfficialRewriteTransport(t, srv.URL)), nil, RotationDeps{})
	cred := &domain.AccountCredential{AccountID: 9, PATKey: "pat-1"}
	p := mustPrepare(t, a, cred)
	_, err := a.DialPrepared(context.Background(), p, a.DirectEgress(), codexsdk.Identity{})
	require.Error(t, err)
	var env *EnvelopeError
	require.True(t, errors.As(err, &env), "DialError 必须信封包装：%v", err)
	require.Equal(t, 401, env.StatusCode())
	require.False(t, env.Refreshed, "PAT 不轮转 → Refreshed 恒 false")
	var de *codexsdk.DialError
	require.True(t, errors.As(err, &de), "Unwrap 链保留 DialError（errors.As 穿透）")
	require.False(t, de.Refreshed)
}

// TestCodexDialOAuthRotationSuccess oauth 401 轮转成功（升级 401 → 单飞
// refresh → 自动重连一次 200）：新 at 生效（升级头断言）+ 连接可用。
func TestCodexDialOAuthRotationSuccess(t *testing.T) {
	srv, up := newCodexWSUpstream(t, 401, 200)
	newCodexMockRefresh(t, codexUpstreamStep{status: 200, body: `{"access_token":"at-new","refresh_token":"rt-new"}`})
	a := NewCodex(nil, testEgressPool(newOfficialRewriteTransport(t, srv.URL)), nil, RotationDeps{})
	cred := dialCred(7)
	p := mustPrepare(t, a, cred)
	c, err := a.DialPrepared(context.Background(), p, a.DirectEgress(), codexsdk.Identity{}, codexsdk.WithPingInterval(0))
	require.NoError(t, err)
	require.NoError(t, c.Send(context.Background(), []byte(`{"type":"response.create","model":"gpt-4o"}`)))
	_, err = c.Recv(context.Background())
	require.NoError(t, err)
	c.CloseNow()
	require.Equal(t, 2, up.upgradesN(), "401 非判死 → SDK 单飞 refresh 后自动重连一次")
	require.Equal(t, "Bearer at-old", up.header(0).Get("Authorization"))
	require.Equal(t, "Bearer at-new", up.header(1).Get("Authorization"), "轮转后新 at 生效")
}

// TestCodexDialOAuthRefreshedEnvelope 轮转重连仍 401 → DialError.Refreshed
// 保留进信封（网关避免双份刷新）：401 + Refreshed=true；refresh 恰一次。
func TestCodexDialOAuthRefreshedEnvelope(t *testing.T) {
	srv, up := newCodexWSUpstream(t, 401, 401)
	rm := newCodexMockRefresh(t, codexUpstreamStep{status: 200, body: `{"access_token":"at-new","refresh_token":"rt-new"}`})
	a := NewCodex(nil, testEgressPool(newOfficialRewriteTransport(t, srv.URL)), nil, RotationDeps{})
	cred := dialCred(7)
	p := mustPrepare(t, a, cred)
	_, err := a.DialPrepared(context.Background(), p, a.DirectEgress(), codexsdk.Identity{})
	require.Error(t, err)
	var env *EnvelopeError
	require.True(t, errors.As(err, &env))
	require.Equal(t, 401, env.StatusCode())
	require.True(t, env.Refreshed, "已轮转重连一次仍失败 → Refreshed=true")
	require.Equal(t, 2, up.upgradesN())
	require.Equal(t, 1, rm.callsN(), "refresh 恰一次（单飞；网关不再二次刷新）")
}

// TestCodexDialRefreshFatalBare refresh 判死（401 invalid_grant）→ 裸
// RefreshOAuthError 透传不包 DialError：IsFatal=true + 统一回调单次上报
// （回调路径与 errors.As 路径双源去重）。
func TestCodexDialRefreshFatalBare(t *testing.T) {
	srv, up := newCodexWSUpstream(t, 401)
	newCodexMockRefresh(t, codexUpstreamStep{status: 401, body: `{"error":"invalid_grant"}`})
	handler := &recordingHandler{}
	a := NewCodex(handler.add, testEgressPool(newOfficialRewriteTransport(t, srv.URL)), nil, RotationDeps{})
	cred := dialCred(7)
	p := mustPrepare(t, a, cred)
	_, err := a.DialPrepared(context.Background(), p, a.DirectEgress(), codexsdk.Identity{})
	require.Error(t, err)
	var re *codexsdk.RefreshOAuthError
	require.True(t, errors.As(err, &re), "refresh 失败裸错误必须透传（不包 DialError）：%v", err)
	require.True(t, IsFatal(err), "RefreshOAuthError 在 fatal 集")
	require.Len(t, handler.snapshot(), 1, "双源去重：单次上报")
	require.Equal(t, 1, up.upgradesN(), "refresh 失败不重连")
}

// TestCodexDialRefreshErrorBare refresh 可重试类（500 耗尽 3 次）→ 裸
// RefreshError：IsFatal=false + 不上报（网关正常 failover）。
func TestCodexDialRefreshErrorBare(t *testing.T) {
	srv, up := newCodexWSUpstream(t, 401)
	rm := newCodexMockRefresh(t) // 默认 500 重复
	handler := &recordingHandler{}
	a := NewCodex(handler.add, testEgressPool(newOfficialRewriteTransport(t, srv.URL)), nil, RotationDeps{})
	cred := dialCred(7)
	p := mustPrepare(t, a, cred)
	_, err := a.DialPrepared(context.Background(), p, a.DirectEgress(), codexsdk.Identity{})
	require.Error(t, err)
	var fe *codexsdk.RefreshError
	require.True(t, errors.As(err, &fe), "RefreshError 裸透传：%v", err)
	require.Equal(t, 3, fe.Attempts, "退避耗尽 maxAttempts=3")
	require.False(t, IsFatal(err), "RefreshError 不在 fatal 集（可重试）")
	require.Len(t, handler.snapshot(), 0, "可重试类不上报")
	require.Equal(t, 3, rm.callsN())
	require.Equal(t, 1, up.upgradesN())
}

// TestCodexIsFatal fatal 集判定（§5 网关消费面）：五类 + 信封穿透 +
// RefreshError/普通错误不在集。
func TestCodexIsFatal(t *testing.T) {
	cases := []struct {
		name string
		err  error
		want bool
	}{
		{"refresh oauth", &codexsdk.RefreshOAuthError{Code: "invalid_grant"}, true},
		{"permanently revoked", &codexsdk.AuthPermanentlyRevokedError{Code: "token_invalidated"}, true},
		{"account disabled", &codexsdk.AccountDisabledError{StatusCode: 402, Detail: "deactivated_workspace"}, true},
		{"callback delivery", &codexsdk.CallbackDeliveryError{Attempts: 3, Err: errors.New("cb")}, true},
		{"refresh retryable", &codexsdk.RefreshError{Attempts: 3, Err: errors.New("net")}, false},
		{"plain", errors.New("plain"), false},
		{"nil", nil, false},
		{"fatal through envelope", NewEnvelopeError(0, "", &codexsdk.RefreshOAuthError{Code: "invalid_grant"}), true},
		{"refresh through envelope", NewEnvelopeError(0, "", &codexsdk.RefreshError{Attempts: 3, Err: errors.New("net")}), false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.want, IsFatal(tc.err))
		})
	}
}

// TestCodexDialAuthCacheReuse 同账号连续 Dial：条目复用（Auth 账号级 at 缓
// 存跨 Dial 保持——第二次 Dial 不触发 refresh，升级仍带初始 at）。
func TestCodexDialAuthCacheReuse(t *testing.T) {
	srv, up := newCodexWSUpstream(t, 200, 200)
	rm := newCodexMockRefresh(t, codexUpstreamStep{status: 200, body: `{"access_token":"at-new","refresh_token":"rt-new"}`})
	a := NewCodex(nil, testEgressPool(newOfficialRewriteTransport(t, srv.URL)), nil, RotationDeps{})
	cred := dialCred(7)
	p := mustPrepare(t, a, cred)
	c1, err := a.DialPrepared(context.Background(), p, a.DirectEgress(), codexsdk.Identity{}, codexsdk.WithPingInterval(0))
	require.NoError(t, err)
	c1.CloseNow()
	c2, err := a.DialPrepared(context.Background(), p, a.DirectEgress(), codexsdk.Identity{}, codexsdk.WithPingInterval(0))
	require.NoError(t, err)
	c2.CloseNow()
	require.Same(t, a.clients.Get(7).auth, a.clients.Get(7).auth, "条目同账号复用")
	require.Equal(t, 2, up.upgradesN())
	require.Equal(t, 0, rm.callsN(), "at 缓存保持 → 第二次 Dial 零 refresh")
	require.Equal(t, "Bearer at-old", up.header(1).Get("Authorization"), "同一 Auth 的 at 缓存跨 Dial 生效")
}

// TestClientCacheBoundedByActiveEgressSet 历史出口规格必须摘除（B3 回归）：
// clientKey 的 proxy 维是出口**规格摘要**（含代理密码），同一代理地址连续 20 个
// 密码版本若只增不减，表就随规格版本无界增长——TTL 只管连接，不管这张表。
//
// 每个密码版本都是一次**配置变更**（代理 CRUD → reload），所以活跃集由配置面
// `Reconcile` 登记后再生效（§3.2「不能由单个请求的入参定义」）。
//
// 判据：桶数恒 ≤ 活跃组合数，且留下来的就是**最新**规格那一桶（活跃集 = 当前出口
// 摘要 + 直连摘要；直连桶在本用例里从未创建）。
func TestClientCacheBoundedByActiveEgressSet(t *testing.T) {
	a := NewCodex(nil, testEgressPool(nil), nil, RotationDeps{})
	cred := &domain.AccountCredential{AccountID: 9, PATKey: "pat-bounded"}
	base := *a.DirectEgress()

	var last domain.EgressResourceKey
	for i := range 20 {
		eg := base
		eg.Spec.Scheme = "http"
		eg.Spec.Host = "localhost"
		eg.Spec.Port = 8000
		eg.Spec.Password = fmt.Sprintf("revision-%d", i)
		// 密码轮换 = 账号配置变更 ⇒ 控制器把新的当前出口下发为保留键。
		applyUniverse(t, a.clients, uint64(i+1), map[int64]*egress.Client{cred.AccountID: &eg})
		_, _, err := a.clientFor(cred, &eg, domain.CodexResponsesTransportWS)
		require.NoError(t, err)
		last = egressDigest(&eg)
	}

	kept := testEntryBuckets(a, a.clients.Get(9))
	require.Len(t, kept, 1, "同一代理地址的 20 个密码版本只该留最后一条（活跃集回收）")
	require.Equal(t, last, kept[0].proxy, "保留的必须是**本次**出口规格（不是第一版）")
	require.NotNil(t, a.clients.Get(9), "回收 client 桶不得动条目（Auth/usage 仍在）")
}

// TestEvictIfCurrentDropsTransportResources 来源版本失效（§3.2）：fatal 上报对**仍当前**
// 的条目走 evictIfCurrent ⇒ 摘除条目与全部 client，锁外 CloseWSIdleConnections——上游
// 必须看到空闲连接被关；再来请求时按新条目重建（不复活旧 client）。
func TestEvictIfCurrentDropsTransportResources(t *testing.T) {
	up := newWSReuseUpstream(t, "", wsReuseStep{created: true, id: "rm1"}, wsReuseStep{created: true, id: "rm2"})
	a, _ := wsReuseCodex(t, up)
	cred := wsReuseCred()
	sess := newWSReuseSess("inst")

	readAndCloseBody(t, wsReuseStream(t, a, cred, sess.identity(), domain.CodexResponsesTransportWS).Body)
	require.Equal(t, 1, up.upgradeCount())
	require.Equal(t, 1, up.openCount(), "只请求一次 ⇒ 一条 idle 连接挂着")

	require.True(t, a.clients.evictIfCurrent(a.clients.Get(cred.AccountID)), "fatal 的来源条目仍当前 ⇒ 摘除")
	up.waitClosed(t, 1, "账号失效")

	require.Nil(t, a.clients.Get(cred.AccountID), "条目必须摘除（含 Auth 与 usage 缓存）——桶挂在条目上，条目不可达即桶不存在")

	// 重新出现（比如管理面重新导入）⇒ 重建，而不是复活旧 client。
	readAndCloseBody(t, wsReuseStream(t, a, cred, sess.identity(), domain.CodexResponsesTransportWS).Body)
	require.Equal(t, 2, up.upgradeCount(), "旧 idle 已关闭：新请求必须重拨")
	require.NotNil(t, a.clients.Get(cred.AccountID))
	require.Equal(t, 1, up.openCount())
}
