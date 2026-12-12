// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package proxy

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"

	"github.com/is7qin/c3api/internal/api"
	"github.com/is7qin/c3api/internal/credential"
	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/internal/usage"
)

// `:countTokens` 的 failover（spec backlog-cleanup-2 §4 S1，验收 A1–A5）。
//
// 与 gemini_count_tokens_test.go 的分工：那边钉「直通面与 fail-closed 面」（单账号、
// 现状行为逐字节）；本文件钉**骨架语义**——重试到下一账号、不可重试即终止、耗尽
// 面形状、调用次数上界、以及「能力边界跳」的双向行为（救回 200 / 耗尽只计一次）。
//
// 计数键是**进程级**原子量（无标签）：两个用例都要断言「+0/+1」，所以断言一律用
// `before := GeminiCountTokensUnsupported()` 的相对值，且不并发（全仓无 t.Parallel）。

// geminiCountTokensUpstream 脚本化的 CountTokens 上游桩：按调用序返回 `steps` 里的
// 状态码（用尽后重复最后一个），200 回 `{"totalTokens":42}`、其余回 google 错误
// 信封；同时记录调用次数与每次到达的 `x-goog-api-key`。
//
// 为什么用「调用序脚本」而不是「账号 → 上游」的两支桩：同组账号的首跳由
// 质量/探索表决定（`ExploreTable` 是加权随机），用调用序表达「首跳 429、重试 200」
// 才是与选号实现无关的确定性断言；「是否换号」由**凭据序列**回答。
type geminiCountTokensUpstream struct {
	steps []int
	mu    sync.Mutex
	calls int
	keys  []string
	// tenants 每次到达的 `X-Client-Tenant`（入站头透传不变量：default-allow +
	// 唯一 `relayDeny`）。`r.Header` 意外传 nil 时这里是空串（A/B 阻塞 3 的判别点）。
	tenants []string
}

func (u *geminiCountTokensUpstream) srv(t *testing.T) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		u.mu.Lock()
		n := u.calls
		u.calls++
		u.keys = append(u.keys, r.Header.Get("X-Goog-Api-Key"))
		u.tenants = append(u.tenants, r.Header.Get("X-Client-Tenant"))
		status := u.steps[min(n, len(u.steps)-1)]
		u.mu.Unlock()

		w.Header().Set("Content-Type", "application/json")
		if status == http.StatusOK {
			_, _ = w.Write([]byte(geminiCountTokensReply))
			return
		}
		w.WriteHeader(status)
		_, _ = w.Write([]byte(geminiCountTokensErrBody(status)))
	}))
	t.Cleanup(srv.Close)
	return srv
}

// count 调用次数；seenKeys 到达的凭据序列（副本）。
func (u *geminiCountTokensUpstream) count() int {
	u.mu.Lock()
	defer u.mu.Unlock()
	return u.calls
}

func (u *geminiCountTokensUpstream) seenKeys() []string {
	u.mu.Lock()
	defer u.mu.Unlock()
	return append([]string(nil), u.keys...)
}

func (u *geminiCountTokensUpstream) seenTenants() []string {
	u.mu.Lock()
	defer u.mu.Unlock()
	return append([]string(nil), u.tenants...)
}

// geminiCountTokensErrBody 上游错误的 google 信封（真实形状：code/message/status）。
func geminiCountTokensErrBody(status int) string {
	word := "INTERNAL"
	switch status {
	case http.StatusTooManyRequests:
		word = "RESOURCE_EXHAUSTED"
	case http.StatusBadRequest:
		word = "INVALID_ARGUMENT"
	}
	return `{"error":{"code":` + strconv.Itoa(status) + `,"message":"upstream says ` + word +
		`","status":"` + word + `"}}`
}

// geminiCountTokensTpl 一个 gemini 模板（原生直通车道；`actionPath` 非空时是 custom
// 模板，用来构造「模板展开不出 {action}」的能力边界跳）。
func geminiCountTokensTpl(id int64, baseURL, actionPath string) *domain.Template {
	tpl := &domain.Template{
		ID: id, Name: "tpl", BaseURL: baseURL,
		CredentialType:   credential.TypeAPIKey,
		SupportedFormats: []domain.RequestFormat{domain.FormatGemini},
		Models:           []string{"gemini-2.5-pro"},
	}
	if actionPath != "" {
		tpl.CredentialType = credential.TypeCustom
		tpl.Upstream = domain.NewTemplateUpstream(map[string]string{"gemini": actionPath}, nil)
	}
	return tpl
}

// geminiCountTokensAcc 一个账号（模板 + 上游 key）。key 是「这一跳打的是哪个账号」
// 的唯一证据（出站凭据随账号走），与选号顺序无关。
func geminiCountTokensAcc(id, tplID int64, tpl *domain.Template, key string) *domain.Account {
	return &domain.Account{
		ID: id, TemplateID: tplID, Template: tpl, UpstreamKey: key,
		Enabled: true, LifecycleRevision: 1, IdentityRevision: 1, MaxConcurrency: 4,
	}
}

// geminiCountTokensFailoverProxy 组 10 上的 n 账号代理（多模板），带 attempt_logs
// 捕获与独立的 usage/err 落库 store（逐表比对行数）。
//
// `attempts` 直接写进 Config.FailoverAttempts（放大面的上界断言要用它）。
func geminiCountTokensFailoverProxy(t *testing.T, accs []*domain.Account, attempts int) (*Proxy, *captureAttemptSink, *captureLogStore, *captureLogStore) {
	t.Helper()
	usageStore, errStore := &captureLogStore{}, &captureLogStore{}
	rec := usage.New(usage.UsageConfig{BatchSize: 100, FlushInterval: time.Hour, QuotaFlushInterval: time.Hour}, usageStore, nil)
	p := newTestProxyTplAccountsRec(t, map[int64][]*domain.Account{10: accs}, true, 30*time.Second, rec, nil, errStore)
	p.cfg.FailoverAttempts = attempts
	sink := &captureAttemptSink{}
	p.SetAttemptLogs(sink)
	return p, sink, usageStore, errStore
}

// drainCountTokensSurface 排空两条落库通道（无轮询、无 sleep：关 worker 即同步排空）。
func drainCountTokensSurface(t *testing.T, p *Proxy, usageStore, errStore *captureLogStore) (usageRows, errRows []*domain.UsageLog) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	require.NoError(t, p.errlog.Close(ctx))
	require.NoError(t, p.rec.Close(ctx))
	usageStore.mu.Lock()
	usageRows = append(usageRows, usageStore.logs...)
	usageStore.mu.Unlock()
	errStore.mu.Lock()
	errRows = append(errRows, errStore.logs...)
	errStore.mu.Unlock()
	return usageRows, errRows
}

// TestGeminiCountTokensFailoverRetriesNextAccount A1（spec §4 S1.1）：首跳 429 ⇒
// **换号重试**并成功；客户端拿到的是重试那一跳的上游体；`usage_logs` 仍零行
// （计数端点不计费，与成功路径同一不变量）。
//
// 确定性来自「调用序脚本」：上游第 1 次回 429、第 2 次回 200。换号证据 = 两次到达
// 的凭据不同（同账号重试会带同一个 key）——不依赖首跳选中哪个账号（探索表是加权
// 随机，钉顺序等于给选号实现加一个假约束）。
func TestGeminiCountTokensFailoverRetriesNextAccount(t *testing.T) {
	up := &geminiCountTokensUpstream{steps: []int{http.StatusTooManyRequests, http.StatusOK}}
	srv := up.srv(t)
	accA := geminiCountTokensAcc(1, 1, geminiCountTokensTpl(1, srv.URL, ""), "sk-a")
	accB := geminiCountTokensAcc(2, 2, geminiCountTokensTpl(2, srv.URL, ""), "sk-b")
	p, sink, usageStore, _ := geminiCountTokensFailoverProxy(t, []*domain.Account{accA, accB}, 3)

	rec := httptest.NewRecorder()
	AIRouter(p).ServeHTTP(rec, geminiCountTokensRequest(t, "goog", "", geminiCountTokensBody))

	require.Equal(t, http.StatusOK, rec.Code, "429 可重试 ⇒ 必须救回：%s", rec.Body.String())
	require.Equal(t, geminiCountTokensReply, rec.Body.String(), "客户端拿到的是重试那一跳的上游体（字节原样）")
	require.Equal(t, 2, up.count(), "首跳 429 + 一次重试 = 两次上游调用")
	keys := up.seenKeys()
	require.Len(t, keys, 2)
	require.NotEqual(t, keys[0], keys[1], "重试必须换号（凭据随账号变）：%v", keys)
	require.ElementsMatch(t, []string{"sk-a", "sk-b"}, keys, "两个账号各一次，互不重复")

	rows := sink.snapshot()
	require.Len(t, rows, 1, "只有失败的那一跳落 attempt_logs（成功跳不落）")
	require.Equal(t, http.StatusTooManyRequests, rows[0].StatusCode)
	require.Equal(t, string(domain.FormatGemini), rows[0].Format,
		"attempt_logs.format = 客户端协议（与 usage_logs 同词表）")
	require.Equal(t, string(domain.Err429), rows[0].ErrorType, "429 的分类与其它格式同源")
	require.Equal(t, "429", rows[0].Outcome, "429 在 flow 词表里是独立 token（可重试、非终态）")

	usageRows, _ := drainCountTokensSurface(t, p, usageStore, &captureLogStore{})
	require.Empty(t, usageRows, "countTokens 零用量：重试成功也不得产生 usage 行")
	require.Zero(t, p.rec.Pending())
}

// TestGeminiCountTokensNotRetriedOn400 A2（spec §4 S1.1 + A2）：4xx 是**确定性
// 拒绝**——不换号、只打一次、体原样透传，且这一跳落一行 attempt_logs（今日零记录
// 的新写点）而 `usage_logs` 仍为空。
//
// 两支账号都指向同一个 400 桩：首跳是谁都无所谓，「只有一次上游调用」本身就是
// 「没有重试」的证明。
func TestGeminiCountTokensNotRetriedOn400(t *testing.T) {
	up := &geminiCountTokensUpstream{steps: []int{http.StatusBadRequest}}
	srv := up.srv(t)
	accA := geminiCountTokensAcc(1, 1, geminiCountTokensTpl(1, srv.URL, ""), "sk-a")
	accB := geminiCountTokensAcc(2, 2, geminiCountTokensTpl(2, srv.URL, ""), "sk-b")
	p, sink, usageStore, errStore := geminiCountTokensFailoverProxy(t, []*domain.Account{accA, accB}, 3)

	rec := httptest.NewRecorder()
	AIRouter(p).ServeHTTP(rec, geminiCountTokensRequest(t, "bearer", "", geminiCountTokensBody))

	require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
	require.Equal(t, geminiCountTokensErrBody(http.StatusBadRequest), rec.Body.String(),
		"4xx 透传**上游原文**（不套信封、不重写 message）——countTokens 专属 sink 的唯一覆盖点")
	require.Equal(t, 1, up.count(), "400 不可重试：恰一次上游调用（不换号重做同一个确定性拒绝）")

	rows := sink.snapshot()
	require.Len(t, rows, 1, "终止跳仍落 attempt_logs（新写点：今日 countTokens 失败零记录）")
	require.Equal(t, http.StatusBadRequest, rows[0].StatusCode)
	require.Equal(t, string(domain.Err4xx), rows[0].ErrorType, "错误分类与其它格式同源（4xx）")
	require.Equal(t, "4xx", rows[0].Outcome, "outcome 复用 flow 词表（与 attempt_logs 其它格式同源）")

	usageRows, errRows := drainCountTokensSurface(t, p, usageStore, errStore)
	require.Empty(t, usageRows, "4xx 不入 usage_logs")
	require.NotEmpty(t, errRows, "4xx 终止跳落一条 err_logs（分表设计：错误审计归 err_logs）")
}

// TestGeminiCountTokensExhaustedIsGoogleEnvelope A3（spec §4 S1.4）：全部尝试 5xx
// ⇒ 耗尽面是 **google 信封**（不是 chat 形状、不是 §7 的硬编码兜底文本），且恰好
// 一条 err_logs、零 usage。
//
// 状态码口径（实现报告「偏差」节）：这里断言的是 `passthroughStatus(then, lastCode)`
// 的结果，也就是**规则表**的结果——seed-5xx（`rule/engine.go:408-410`）把 5xx 归一
// 成 502 + "Upstream request failed"，与 chat/resp 面完全同一套规则。因此「上游状态
// 码原样」在本用例里不可见；它在 **429 耗尽** 用例（seed-429 的 ResponseCode 为
// nil ⇒ 码透传）里被证明，见下一条用例。
func TestGeminiCountTokensExhaustedIsGoogleEnvelope(t *testing.T) {
	up := &geminiCountTokensUpstream{steps: []int{http.StatusInternalServerError}}
	srv := up.srv(t)
	accA := geminiCountTokensAcc(1, 1, geminiCountTokensTpl(1, srv.URL, ""), "sk-a")
	accB := geminiCountTokensAcc(2, 2, geminiCountTokensTpl(2, srv.URL, ""), "sk-b")
	p, sink, usageStore, errStore := geminiCountTokensFailoverProxy(t, []*domain.Account{accA, accB}, 2)

	rec := httptest.NewRecorder()
	AIRouter(p).ServeHTTP(rec, geminiCountTokensRequest(t, "bearer", "", geminiCountTokensBody))

	body := rec.Body.String()
	require.Equal(t, http.StatusBadGateway, rec.Code,
		"耗尽面按规则表归一（seed-5xx → 502，与 chat 同源）：%s", body)
	require.Equal(t, 502, int(gjson.Get(body, "error.code").Int()), "google 信封 code：%s", body)
	require.Equal(t, "UNAVAILABLE", gjson.Get(body, "error.status").String(), body)
	require.Equal(t, "Upstream request failed", gjson.Get(body, "error.message").String(),
		"规则自定义文案经 sink 的 writeUpstreamMessage 落进信封（不是兜底 all upstream attempts failed）")
	require.False(t, gjson.Get(body, "error.type").Exists(),
		"gemini 面不得回 chat 形状（`st.format` 必须一路带到 sink）：%s", body)
	require.Equal(t, 2, up.count(), "两跳各一次（attempts=2）")
	require.Len(t, sink.snapshot(), 2, "每一跳失败各落一行 attempt_logs")

	usageRows, errRows := drainCountTokensSurface(t, p, usageStore, errStore)
	require.Empty(t, usageRows, "耗尽不计费")
	require.Len(t, errRows, 1, "耗尽面恰一条 err_logs（不按跳重复记）")
	require.Equal(t, http.StatusInternalServerError, errRows[0].StatusCode,
		"err_logs 留**上游**状态码（502 只是客户端信封按规则表的归一）")
	require.Equal(t, domain.FormatGemini, errRows[0].Format)
}

// TestGeminiCountTokensExhaustedKeepsUpstreamStatus A3 的第二半：`seed-429` 的
// `Then.ResponseCode` 为 nil（码透文不透）⇒ 耗尽面把**上游状态码 429** 透给客户端，
// 信封仍是 google 形状。这一条才是「sink 用骨架传进来的 status、不硬编码 502」的
// 证据（`pipeline.go` 的 `passthroughStatus(then, lastCode)`）。
func TestGeminiCountTokensExhaustedKeepsUpstreamStatus(t *testing.T) {
	up := &geminiCountTokensUpstream{steps: []int{http.StatusTooManyRequests}}
	srv := up.srv(t)
	accA := geminiCountTokensAcc(1, 1, geminiCountTokensTpl(1, srv.URL, ""), "sk-a")
	accB := geminiCountTokensAcc(2, 2, geminiCountTokensTpl(2, srv.URL, ""), "sk-b")
	p, _, usageStore, errStore := geminiCountTokensFailoverProxy(t, []*domain.Account{accA, accB}, 2)

	rec := httptest.NewRecorder()
	AIRouter(p).ServeHTTP(rec, geminiCountTokensRequest(t, "bearer", "", geminiCountTokensBody))

	body := rec.Body.String()
	require.Equal(t, http.StatusTooManyRequests, rec.Code,
		"上游 429 透传（不是统一 502）：%s", body)
	require.Equal(t, 429, int(gjson.Get(body, "error.code").Int()), body)
	require.Equal(t, "RESOURCE_EXHAUSTED", gjson.Get(body, "error.status").String(), body)
	require.Equal(t, "rate limited", gjson.Get(body, "error.message").String(),
		"seed-429 的自定义文案（码透文不透）")
	require.False(t, gjson.Get(body, "error.type").Exists(), body)
	require.Equal(t, 2, up.count(), "429 可重试 ⇒ 两跳各一次")

	usageRows, errRows := drainCountTokensSurface(t, p, usageStore, errStore)
	require.Empty(t, usageRows)
	require.Len(t, errRows, 1, "耗尽面仍只记一条")
	require.Equal(t, 429, errRows[0].StatusCode)
}

// TestGeminiCountTokensAttemptsCappedByConfig A4（spec §4 S1.3）：放大面 = 配置的
// attempts；`attempts=3` 且三账号全部 500 ⇒ 上游**恰好** 3 次（不是每账号无限、
// 也不是只打一次），且三跳打在三个不同账号上（凭据互不相同）。
func TestGeminiCountTokensAttemptsCappedByConfig(t *testing.T) {
	up := &geminiCountTokensUpstream{steps: []int{http.StatusInternalServerError}}
	srv := up.srv(t)
	accs := []*domain.Account{
		geminiCountTokensAcc(1, 1, geminiCountTokensTpl(1, srv.URL, ""), "sk-a"),
		geminiCountTokensAcc(2, 2, geminiCountTokensTpl(2, srv.URL, ""), "sk-b"),
		geminiCountTokensAcc(3, 3, geminiCountTokensTpl(3, srv.URL, ""), "sk-c"),
	}
	p, _, _, _ := geminiCountTokensFailoverProxy(t, accs, 3)

	rec := httptest.NewRecorder()
	AIRouter(p).ServeHTTP(rec, geminiCountTokensRequest(t, "bearer", "", geminiCountTokensBody))

	require.Equal(t, http.StatusBadGateway, rec.Code, rec.Body.String())
	require.Equal(t, 3, up.count(), "attempts=3 ⇒ 上游恰 3 次（上界与次数都钉死）")
	keys := up.seenKeys()
	require.Len(t, keys, 3)
	require.ElementsMatch(t, []string{"sk-a", "sk-b", "sk-c"}, keys, "三个账号各一次：%v", keys)
}

// TestGeminiCountTokensUnsupportedHopIsZeroCost A5①（spec §4 S1.5）：组里混装
// 「模板展开不出 `{action}`」的账号时，请求**照旧成功**且那一跳**零上游、零记录、
// 不计数**——能力边界不是一次上游失败。
//
// 断言与选号顺序无关（探索表是加权随机）：静态模板的账号**永不出网**，所以「恰好
// 一次上游调用 + 凭据恒为 sk-b + 计数 +0 + 三条记录面全空」在任何顺序下都成立；
// 「静态账号确实会产出哨兵」由下面的直接单跳断言提供（这才是确定性证据）。
//
// A/B 双裁补丁钉住三件事：
//  1. **dispatch 观察不泄漏**（阻塞 1）：哨兵跳必须 `dispatch.abandon()`——
//     `rec.GlobalInflight()==0`，否则每救回一次泄漏一个 AttemptContext，累积到
//     EffectiveMaxInflight 后 `Begin` 对所有请求回零 ctx（quality/flow 全哑、
//     停机排空永远超时）；
//  2. **并发槽不泄漏**（阻塞 2）：成功出口必须 `Release()`——两个账号的
//     `Runtime().Concurrency` 都回 0（首跳靠 leaseGuard，第 ≥2 跳靠 attempt 自己）；
//  3. **入站头照旧透传**（阻塞 3）：`rawJSON` 的 header 实参必须是 `r.Header`，
//     `X-Client-Tenant` 在 `:countTokens` 也得到上游（default-allow + 唯一
//     `relayDeny` 的不变量）。
func TestGeminiCountTokensUnsupportedHopIsZeroCost(t *testing.T) {
	up := &geminiCountTokensUpstream{steps: []int{http.StatusOK}}
	srv := up.srv(t)
	staticTpl := geminiCountTokensTpl(1, srv.URL, "v1beta/models/{model}:generateContent")
	okTpl := geminiCountTokensTpl(2, srv.URL, "")
	accStatic := geminiCountTokensAcc(1, 1, staticTpl, "sk-a")
	accOK := geminiCountTokensAcc(2, 2, okTpl, "sk-b")
	p, sink, usageStore, errStore := geminiCountTokensFailoverProxy(t, []*domain.Account{accStatic, accOK}, 3)
	obs, _ := wireObserverHarness(t, p)
	readLog := captureGeminiLog(t, p)
	before := GeminiCountTokensUnsupported()

	// 确定性一半：静态模板的那一跳必须回哨兵（code=0、未 handled、零上游调用），
	// 且入站 request 是**真 request**（header 实参要能读到它）。
	{
		hopRec := httptest.NewRecorder()
		hopReq := geminiCountTokensRequest(t, "bearer", "", geminiCountTokensBody)
		hopReq.Header.Set("X-Client-Tenant", "tenant-hop")
		sel := &api.Selection{AccountID: 1, TemplateID: 1, UpstreamKey: "sk-a",
			BaseURL: srv.URL, CredentialType: credential.TypeCustom, Upstream: staticTpl.Upstream}
		code, body, hdr, handled, err := (&geminiCountTokensAttempt{p: p}).call(
			context.Background(), hopRec, hopReq, "req", 10, time.Now(), sel, "gemini-2.5-pro",
			[]byte(geminiCountTokensBody), attemptState{format: domain.FormatGemini})
		require.True(t, errors.Is(err, errCountTokensUnsupported),
			"模板展开不出 {action} ⇒ 能力边界哨兵（不是 network 错误）")
		require.Zero(t, code, "哨兵跳不带上游状态码")
		require.Nil(t, body)
		require.Nil(t, hdr)
		require.False(t, handled, "哨兵跳不得是终态（必须可重试到下一跳）")
		require.Zero(t, hopRec.Body.Len(), "哨兵跳不写客户端响应")
		require.Zero(t, up.count(), "哨兵跳零上游调用（不许发成写死的动作）")
	}
	// 逐跳日志：上面那一次直接调用已经写了**一行**（日志按跳、计数按请求）。
	require.Equal(t, 1, countLogMsg(readLog(), geminiCountTokensHopLogMsg),
		"哨兵跳逐跳留痕：单跳 = 一行")

	// 端到端一半：混装组照旧成功，且能力边界跳不留痕（记录面），但**留一行日志**。
	e2eReq := geminiCountTokensRequest(t, "bearer", "", geminiCountTokensBody)
	e2eReq.Header.Set("X-Client-Tenant", "tenant-e2e")
	rec := httptest.NewRecorder()
	AIRouter(p).ServeHTTP(rec, e2eReq)

	require.Equal(t, http.StatusOK, rec.Code, "混装组必须救回 200：%s", rec.Body.String())
	require.Equal(t, geminiCountTokensReply, rec.Body.String())
	require.Equal(t, 1, up.count(), "静态模板的账号永不出网：恰一次上游调用")
	require.Equal(t, []string{"sk-b"}, up.seenKeys(), "唯一出网的那一跳用的是健康账号凭据")
	require.Equal(t, []string{"tenant-e2e"}, up.seenTenants(),
		"入站头照旧透传（`rawJSON` 的 header 实参必须是 r.Header，传 nil 会静默丢全部客户端头）")
	require.Empty(t, sink.snapshot(), "能力边界跳不落 attempt_logs（没有上游参与）")
	require.Equal(t, before, GeminiCountTokensUnsupported(),
		"救回的场景不得计数（否则运维面看到的是一次「不支持」事故）")
	require.Zero(t, obs.GlobalInflight(),
		"哨兵跳必须 dispatch.abandon()：泄漏的 AttemptContext 会一路累积到 EffectiveMaxInflight")
	concurrencyOf := func(id int64) int64 {
		ri, ok := p.sched.Runtime(id)
		require.True(t, ok, "账号 %d 的运行时必须在快照里", id)
		return ri.Concurrency
	}
	require.Zero(t, concurrencyOf(1), "静态模板账号：哨兵跳零上游 ⇒ 并发槽必须回 0")
	require.Zero(t, concurrencyOf(2),
		"救回的那一跳是第 2 跳：成功出口必须自己 Release（否则每救回一次永久吃一个槽）")
	require.Equal(t, 2, countLogMsg(readLog(), geminiCountTokensHopLogMsg),
		"端到端又添一行：救回场景里被跳过的那个账号必须留痕"+
			"（否则「某模板扛不住这个动作、每请求白烧一跳」运维面不可见）")
	require.Zero(t, countLogMsg(readLog(), geminiCountTokensDropLogMsg),
		"救回场景不写 fail-closed 日志（没有 404）")
	usageRows, errRows := drainCountTokensSurface(t, p, usageStore, errStore)
	require.Empty(t, usageRows)
	require.Empty(t, errRows, "能力边界跳不落 err_logs（端点能力边界不是上游故障）")
}

// TestGeminiCountTokensUnsupportedAllHopsCountOnce A5②（spec §4 S1.5 + A5）：全部
// 跳都是能力边界 ⇒ **一次** 404 google 信封 + 计数**恰 +1**（不是每跳一次），
// 且 attempt_logs/err_logs 零新增、上游零调用。
//
// A/B 补充：两跳的 dispatch 都必须收尾（`GlobalInflight()==0`），且两跳**各留一行**
// 逐跳日志（计数仍只 +1 —— 日志按跳、计数按请求，这是有意的不对称）。
func TestGeminiCountTokensUnsupportedAllHopsCountOnce(t *testing.T) {
	up := &geminiCountTokensUpstream{steps: []int{http.StatusOK}}
	srv := up.srv(t)
	accA := geminiCountTokensAcc(1, 1, geminiCountTokensTpl(1, srv.URL, "v1beta/models/{model}:generateContent"), "sk-a")
	accB := geminiCountTokensAcc(2, 2, geminiCountTokensTpl(2, srv.URL, "models/fixed:generateContent"), "sk-b")
	p, sink, usageStore, errStore := geminiCountTokensFailoverProxy(t, []*domain.Account{accA, accB}, 3)
	obs, _ := wireObserverHarness(t, p)
	readLog := captureGeminiLog(t, p)
	before := GeminiCountTokensUnsupported()

	rec2 := httptest.NewRecorder()
	AIRouter(p).ServeHTTP(rec2, geminiCountTokensRequest(t, "bearer", "", geminiCountTokensBody))

	require.Equal(t, http.StatusNotFound, rec2.Code, rec2.Body.String())
	body := rec2.Body.String()
	require.Equal(t, 404, int(gjson.Get(body, "error.code").Int()), body)
	require.Equal(t, "NOT_FOUND", gjson.Get(body, "error.status").String(), body)
	require.Equal(t, geminiCountTokensUnsupportedMsg, gjson.Get(body, "error.message").String(), body)
	require.Zero(t, up.count(), "能力边界跳零上游调用（哪怕两跳都不支持）")
	require.Equal(t, before+1, GeminiCountTokensUnsupported(),
		"每次客户端请求**恰 +1**（不是每跳 +1：两跳都失败也只记一次）")
	require.Equal(t, 1, countLogMsg(readLog(), geminiCountTokensDropLogMsg), "fail-closed 日志恰一行")
	require.Equal(t, 2, countLogMsg(readLog(), geminiCountTokensHopLogMsg),
		"逐跳日志按跳计：两跳各一行（与计数的「每请求 +1」是两个口径）")
	require.Zero(t, obs.GlobalInflight(),
		"两层循环里每个哨兵跳都 abandon：两跳都不许留悬挂 AttemptContext")
	require.Empty(t, sink.snapshot(), "能力边界跳不落 attempt_logs")
	usageRows, errRows := drainCountTokensSurface(t, p, usageStore, errStore)
	require.Empty(t, usageRows)
	require.Empty(t, errRows, "fail-closed 不落 err_logs")
}

// TestGeminiCountTokensMixedSentinelKeepsUpstreamFailure A/B 次要 1：**前跳真上游
// 故障 + 末跳哨兵** ⇒ 耗尽面必须是上游故障（502 google 信封 + err_logs 一条），
// 不是 404。判据从「末跳是哨兵」收紧成「**全跳**都是哨兵」——否则一次真实的 5xx
// 会被静默改写成「配置不支持」，客户端拿 404、`err_logs` 零条，排障面整段消失。
//
// 上游调用次数与顺序无关（静态模板的账号永不出网 ⇒ 恰 1 次）；但**跳序**不无关：
// 候选按 AccountID 升序，故账号编号让 5xx 在前、哨兵在后——这正是旧实现（末跳哨兵
// ⇒ 404）的可触发序，也是本用例的钉点。
func TestGeminiCountTokensMixedSentinelKeepsUpstreamFailure(t *testing.T) {
	up := &geminiCountTokensUpstream{steps: []int{http.StatusInternalServerError}}
	srv := up.srv(t)
	// 账号编号刻意让**哨兵跳在后**（候选按 AccountID 升序，见 `classifyRouteCandidates`）：
	// 「前跳真 5xx + 末跳哨兵」正是旧实现把上游故障改写成 404 的那条路径，顺序反过来
	// （哨兵在前、5xx 在后）旧实现也能过 ⇒ 钉不住。
	okTpl := geminiCountTokensTpl(1, srv.URL, "")
	staticTpl := geminiCountTokensTpl(2, srv.URL, "v1beta/models/{model}:generateContent")
	accOK := geminiCountTokensAcc(1, 1, okTpl, "sk-a")
	accStatic := geminiCountTokensAcc(2, 2, staticTpl, "sk-b")
	p, _, usageStore, errStore := geminiCountTokensFailoverProxy(t, []*domain.Account{accOK, accStatic}, 3)
	obs, _ := wireObserverHarness(t, p)
	readLog := captureGeminiLog(t, p)
	before := GeminiCountTokensUnsupported()

	rec2 := httptest.NewRecorder()
	AIRouter(p).ServeHTTP(rec2, geminiCountTokensRequest(t, "bearer", "", geminiCountTokensBody))

	body := rec2.Body.String()
	require.Equal(t, http.StatusBadGateway, rec2.Code,
		"真实上游 5xx 必须照旧走耗尽面（seed-5xx 归一 502），不得变成 404：%s", body)
	require.Equal(t, "UNAVAILABLE", gjson.Get(body, "error.status").String(), body)
	require.Equal(t, "Upstream request failed", gjson.Get(body, "error.message").String(), body)
	require.NotEqual(t, geminiCountTokensUnsupportedMsg, gjson.Get(body, "error.message").String(),
		"断言的另一半：不是 fail-closed 的固定文案")
	require.Equal(t, 1, up.count(), "只有真模板那一跳出网")
	require.Equal(t, before, GeminiCountTokensUnsupported(),
		"不是「全跳哨兵」⇒ 不得计 fail-closed（否则 404 与计数会一起说谎）")
	require.Zero(t, countLogMsg(readLog(), geminiCountTokensDropLogMsg), "不写 fail-closed 日志")
	require.Equal(t, 1, countLogMsg(readLog(), geminiCountTokensHopLogMsg), "哨兵那一跳仍留一行")
	require.Zero(t, obs.GlobalInflight(), "混合耗尽：两跳的 dispatch 都必须收尾")

	usageRows, errRows := drainCountTokensSurface(t, p, usageStore, errStore)
	require.Empty(t, usageRows)
	require.Len(t, errRows, 1, "真实上游故障必须落一条 err_logs（这正是旧实现静默丢掉的那条）")
	require.Equal(t, http.StatusInternalServerError, errRows[0].StatusCode,
		"err_logs 记的是上游 500（不是 404/502）")
	require.Equal(t, int64(1), errRows[0].AccountID,
		"归因必须是**真失败**的账号（1），不是末跳那个模板写死的账号（2）——"+
			"哨兵跳零上游、没有账号级事实，顶掉归因等于把故障记到无辜账号名下")
	require.NotNil(t, errRows[0].AttemptOrdinal, "耗尽面的 err_logs 必须带尝试序号（S3 去重锚）")
	require.Equal(t, int16(1), *errRows[0].AttemptOrdinal,
		"尝试序号也取真失败那一跳（5xx 账号 1 是第 1 跳），不是哨兵跳的序号（第 2 跳）")
	// 文案面（A/B 三裁阻塞 1）：`lastErrMsg` 与 lastCode/lastErr 同族——哨兵跳的
	// `classifyFailoverAttempt` 返回值是**哨兵自己的 err.Error()**，不许顶掉上游
	// 事实。它会同时污染两处：`writeFailoverExhausted` 的 `error_message_contains`
	// 规则匹配，以及落库的 `err_logs.error_message`。
	require.NotNil(t, errRows[0].ErrorMessage, "err_logs 必须带上游文案")
	require.Equal(t, "upstream says INTERNAL", *errRows[0].ErrorMessage,
		"落库文案必须是**上游那一跳**的（末跳哨兵的 \"count tokens unsupported …\" 不算）")
}

// TestGeminiCountTokensSentinelFirstKeepsUpstreamFailureAttribution A/B 三裁覆盖缺口：
// **哨兵在前、真失败在后**（`attempts` 用尽前 2 跳：哨兵 → 5xx）。
//
// 为什么必须补这一条：`exhaustSel` 的初值是**首跳的 sel**。上一个用例把真失败排在
// 首跳，于是「删掉 `exhaustSel = sel`」这个变异照样绿（初值恰好就是真失败账号）——
// 归因正确性没有被钉住。这里让真失败落在**第 2 跳**：只有那句赋值真的执行，
// `err_logs` 的 account/ordinal 才是 2；赋值被删 ⇒ 归因退回哨兵账号 1 ⇒ 红。
//
// 顺带把「末跳是哨兵」的反向序也覆盖掉：旧实现（判据只看末跳）在这一序下不退化成
// 404（末跳是真 5xx），所以它的红点是文案与归因，与上一个用例互补。
func TestGeminiCountTokensSentinelFirstKeepsUpstreamFailureAttribution(t *testing.T) {
	up := &geminiCountTokensUpstream{steps: []int{http.StatusInternalServerError}}
	srv := up.srv(t)
	// 账号编号让**哨兵在前**（候选按 AccountID 升序，见 `classifyRouteCandidates`）。
	staticTpl := geminiCountTokensTpl(1, srv.URL, "v1beta/models/{model}:generateContent")
	okTpl := geminiCountTokensTpl(2, srv.URL, "")
	accStatic := geminiCountTokensAcc(1, 1, staticTpl, "sk-a")
	accOK := geminiCountTokensAcc(2, 2, okTpl, "sk-b")
	p, _, usageStore, errStore := geminiCountTokensFailoverProxy(t, []*domain.Account{accStatic, accOK}, 3)
	obs, _ := wireObserverHarness(t, p)
	readLog := captureGeminiLog(t, p)
	before := GeminiCountTokensUnsupported()

	rec := httptest.NewRecorder()
	AIRouter(p).ServeHTTP(rec, geminiCountTokensRequest(t, "bearer", "", geminiCountTokensBody))

	body := rec.Body.String()
	require.Equal(t, http.StatusBadGateway, rec.Code,
		"前跳哨兵 + 后跳真 5xx ⇒ 照旧耗尽的 502 面：%s", body)
	require.Equal(t, "UNAVAILABLE", gjson.Get(body, "error.status").String(), body)
	require.Equal(t, "Upstream request failed", gjson.Get(body, "error.message").String(), body)
	require.Equal(t, 1, up.count(), "哨兵跳零上游：只有第 2 跳出网")
	require.Equal(t, before, GeminiCountTokensUnsupported(), "不是「全跳哨兵」⇒ 不计数")
	require.Equal(t, 1, countLogMsg(readLog(), geminiCountTokensHopLogMsg), "哨兵那一跳留一行")
	require.Zero(t, countLogMsg(readLog(), geminiCountTokensDropLogMsg), "不写 fail-closed 日志")
	require.Zero(t, obs.GlobalInflight(), "两跳的 dispatch 都必须收尾（哨兵那一跳靠 abandon）")

	usageRows, errRows := drainCountTokensSurface(t, p, usageStore, errStore)
	require.Empty(t, usageRows)
	require.Len(t, errRows, 1, "真实上游故障必须落一条 err_logs")
	require.Equal(t, http.StatusInternalServerError, errRows[0].StatusCode)
	require.Equal(t, int64(2), errRows[0].AccountID,
		"归因 = 第 2 跳那个**真失败**的账号；`exhaustSel = sel` 缺失时这里会退回哨兵账号 1")
	require.NotNil(t, errRows[0].AttemptOrdinal)
	require.Equal(t, int16(2), *errRows[0].AttemptOrdinal,
		"序号同样是 2：耗尽面的事实成组取自同一跳（account/ordinal/code/message）")
	require.NotNil(t, errRows[0].ErrorMessage)
	require.Equal(t, "upstream says INTERNAL", *errRows[0].ErrorMessage,
		"上游文案原样落库（前跳哨兵的文案不许冒名）")
}

// TestCountTokensAttemptAndSinkInterfaces S1 结构断言（spec §10.1）：attempt 只要
// 实现 `upstreamAttempt` 的 `call` 一个方法、sink 只要实现 `pipelineSink` 的五个
// 方法（内嵌 `httpSink` 拿到后四个，只覆盖 4xx 透传）——两条窄接口就是骨架与
// countTokens 之间的全部契约。
var (
	_ upstreamAttempt = (*geminiCountTokensAttempt)(nil)
	_ pipelineSink    = (*geminiCountTokensSink)(nil)
)
