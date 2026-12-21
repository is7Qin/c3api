// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package proxy

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"

	"github.com/is7qin/c3api/internal/api"
	"github.com/is7qin/c3api/internal/credential"
	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/internal/quality"
	"github.com/is7qin/c3api/internal/scheduler"
	"github.com/is7qin/c3api/internal/usage"
)

// `:countTokens` 的 failover（spec backlog-cleanup-2 §4 S1，验收 A1–A5）。
//
// 与 gemini_count_tokens_test.go 的分工：那边钉「直通面与 fail-closed 面」（单账号、
// 现状行为逐字节）；本文件钉**骨架语义**——重试到下一账号、不可重试即终止、耗尽
// 面形状、调用次数上界、以及预留前的动作资格（不占尝试预算 / 全不支持只计一次）。
//
// 计数键是**进程级**原子量（无标签）：多个用例都要断言「+0/+1」，所以断言一律用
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
// 模板，可按需指定是否支持展开 {action}）。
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
	accFixed := geminiCountTokensAcc(3, 3, geminiCountTokensTpl(3, srv.URL, "models/fixed:generateContent"), "sk-fixed")
	p, sink, usageStore, errStore := geminiCountTokensFailoverProxy(t, []*domain.Account{accA, accFixed, accB}, 2)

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

	for _, id := range []int64{accA.ID, accB.ID} {
		ri, ok := p.sched.Runtime(id)
		require.True(t, ok)
		require.Zero(t, ri.Concurrency, "重试成功后两个账号的槽都应释放")
	}
	usageRows, errRows := drainCountTokensSurface(t, p, usageStore, errStore)
	require.Empty(t, errRows, "已恢复的上游失败只记 attempt_logs")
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

// 混装组的首个候选写死了动作。预算只有一次，必须留给真正支持计数的账号。
func TestGeminiCountTokensStaticFirstKeepsAttemptBudget(t *testing.T) {
	up := &geminiCountTokensUpstream{steps: []int{http.StatusOK}}
	srv := up.srv(t)
	accStatic := geminiCountTokensAcc(1, 1, geminiCountTokensTpl(1, srv.URL, "v1beta/models/{model}:generateContent"), "sk-a")
	accOK := geminiCountTokensAcc(2, 2, geminiCountTokensTpl(2, srv.URL, ""), "sk-b")
	p, sink, usageStore, errStore := geminiCountTokensFailoverProxy(t, []*domain.Account{accStatic, accOK}, 1)
	obs, _ := wireObserverHarness(t, p)
	readLog := captureGeminiLog(t, p)
	before := GeminiCountTokensUnsupported()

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
	require.Empty(t, sink.snapshot())
	require.Equal(t, before, GeminiCountTokensUnsupported())
	require.Zero(t, obs.GlobalInflight(), "不能泄漏 AttemptContext")
	static, ok := p.sched.Runtime(1)
	require.True(t, ok)
	require.Nil(t, static.LastUsedAt, "不能先占静态账号的槽再退回")
	require.Zero(t, static.Concurrency)
	dynamic, ok := p.sched.Runtime(2)
	require.True(t, ok)
	require.NotNil(t, dynamic.LastUsedAt)
	require.Zero(t, dynamic.Concurrency)
	require.Zero(t, countLogMsg(readLog(), geminiCountTokensHopLogMsg), "未派发的候选不是一次尝试")
	require.Zero(t, countLogMsg(readLog(), geminiCountTokensDropLogMsg))
	usageRows, errRows := drainCountTokensSurface(t, p, usageStore, errStore)
	require.Empty(t, usageRows)
	require.Empty(t, errRows)
}

// 普通生成仍可预留写死生成动作的模板；只占住有能力的账号时，计数应返回可重试的 429。
func TestGeminiCountTokensTemporarilyUnavailable(t *testing.T) {
	for _, status := range []int{http.StatusTooManyRequests, http.StatusServiceUnavailable} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			up := &geminiCountTokensUpstream{steps: []int{http.StatusOK}}
			srv := up.srv(t)
			a := geminiCountTokensAcc(1, 1, geminiCountTokensTpl(1, srv.URL, "v1beta/models/{model}:generateContent"), "sk-a")
			b := geminiCountTokensAcc(2, 2, geminiCountTokensTpl(2, srv.URL, "v1beta/models/{model}:{action}"), "sk-b")
			a.MaxConcurrency, b.MaxConcurrency = 1, 1
			p, sink, usageStore, errStore := geminiCountTokensFailoverProxy(t, []*domain.Account{a, b}, 1)
			if status == http.StatusTooManyRequests {
				reserve := func(id string) *api.Selection {
					sel, _, _, err := p.selectWithPlan(10, domain.FormatGemini, "gemini-2.5-pro", api.AttemptPlanIdentity{RequestID: id, UserID: 1}, scheduler.Execution{ApplyModelMapping: true})
					require.NoError(t, err)
					return sel
				}
				first, second := reserve("gen-a"), reserve("gen-b")
				require.Equal(t, a.ID, first.AccountID)
				require.Equal(t, b.ID, second.AccountID)
				first.HandleOrDetached().Release()
				defer second.HandleOrDetached().Release()
			} else {
				p.sched = newTestSchedulerForPlan(t) // 只有组快照，尚未发布决策
			}
			before := GeminiCountTokensUnsupported()
			rec := httptest.NewRecorder()
			AIRouter(p).ServeHTTP(rec, geminiCountTokensRequest(t, "bearer", "", geminiCountTokensBody))
			usageRows, errRows := drainCountTokensSurface(t, p, usageStore, errStore)
			require.Equal(t, status, rec.Code, rec.Body.String())
			require.Equal(t, "1", rec.Header().Get("Retry-After"))
			require.Equal(t, before, GeminiCountTokensUnsupported())
			require.Zero(t, up.count())
			require.Empty(t, sink.snapshot())
			require.Empty(t, usageRows)
			require.Empty(t, errRows)
		})
	}
}

// 所有候选均不支持 {action}：一次 404，未预留、无派发、无失败记录。
func TestGeminiCountTokensAllStaticCountOnce(t *testing.T) {
	up := &geminiCountTokensUpstream{steps: []int{http.StatusOK}}
	srv := up.srv(t)
	accA := geminiCountTokensAcc(1, 1, geminiCountTokensTpl(1, srv.URL, "v1beta/models/{model}:generateContent"), "sk-a")
	accB := geminiCountTokensAcc(2, 2, geminiCountTokensTpl(2, srv.URL, "models/fixed:generateContent"), "sk-b")
	p, sink, usageStore, errStore := geminiCountTokensFailoverProxy(t, []*domain.Account{accA, accB}, 1)
	obs, flow := wireObserverHarness(t, p)
	readLog := captureGeminiLog(t, p)
	before := GeminiCountTokensUnsupported()

	rec2 := httptest.NewRecorder()
	AIRouter(p).ServeHTTP(rec2, geminiCountTokensRequest(t, "bearer", "", geminiCountTokensBody))

	require.Equal(t, http.StatusNotFound, rec2.Code, rec2.Body.String())
	body := rec2.Body.String()
	require.Equal(t, 404, int(gjson.Get(body, "error.code").Int()), body)
	require.Equal(t, "NOT_FOUND", gjson.Get(body, "error.status").String(), body)
	require.Equal(t, geminiCountTokensUnsupportedMsg, gjson.Get(body, "error.message").String(), body)
	require.Zero(t, up.count())
	require.Equal(t, before+1, GeminiCountTokensUnsupported())
	require.Equal(t, 1, countLogMsg(readLog(), geminiCountTokensDropLogMsg), "fail-closed 日志恰一行")
	require.Zero(t, countLogMsg(readLog(), geminiCountTokensHopLogMsg))
	for _, acc := range []*domain.Account{accA, accB} {
		ri, ok := p.sched.Runtime(acc.ID)
		require.True(t, ok)
		require.Nil(t, ri.LastUsedAt)
		require.Zero(t, ri.Concurrency)
	}
	require.Zero(t, obs.GlobalInflight())
	require.Zero(t, snapshotQualityAttempts(obs))
	require.Empty(t, flow.snapshot())
	require.Empty(t, sink.snapshot())
	usageRows, errRows := drainCountTokensSurface(t, p, usageStore, errStore)
	require.Empty(t, usageRows)
	require.Empty(t, errRows, "fail-closed 不落 err_logs")
}

// 空地址使账号不可预留，但不影响当前模板是否能展开 {action}。
func TestGeminiCountTokensEmptyOrigin(t *testing.T) {
	const fixed = "v1beta/models/{model}:generateContent"
	for _, tc := range []struct {
		name, path string
		status     int
		delta      int64
	}{
		{"fixed", fixed, http.StatusNotFound, 1},
		{"capable", "v1beta/models/{model}:{action}", http.StatusTooManyRequests, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			up := &geminiCountTokensUpstream{steps: []int{http.StatusOK}}
			accs := []*domain.Account{
				geminiCountTokensAcc(1, 1, geminiCountTokensTpl(1, up.srv(t).URL, fixed), "sk-a"),
				geminiCountTokensAcc(2, 2, geminiCountTokensTpl(2, "", tc.path), "sk-b"),
			}
			p, sink, usageStore, errStore := geminiCountTokensFailoverProxy(t, accs, 1)
			obs, flow := wireObserverHarness(t, p)
			before := GeminiCountTokensUnsupported()
			rec := httptest.NewRecorder()
			AIRouter(p).ServeHTTP(rec, geminiCountTokensRequest(t, "bearer", "", geminiCountTokensBody))
			usageRows, errRows := drainCountTokensSurface(t, p, usageStore, errStore)

			require.Equal(t, tc.status, rec.Code, rec.Body.String())
			require.Equal(t, tc.delta, GeminiCountTokensUnsupported()-before)
			for _, a := range accs {
				ri, ok := p.sched.Runtime(a.ID)
				require.True(t, ok)
				require.Nil(t, ri.LastUsedAt)
				require.Zero(t, ri.Concurrency)
			}
			require.Zero(t, up.count())
			require.Zero(t, obs.GlobalInflight())
			require.Zero(t, snapshotQualityAttempts(obs))
			require.Empty(t, flow.snapshot())
			require.Empty(t, sink.snapshot())
			require.Empty(t, usageRows)
			require.Empty(t, errRows)
		})
	}
}

// 静态候选在真实失败之前、之后、两次失败之间都不占 ordinal，不覆盖最后一次失败的归因。
func TestGeminiCountTokensMixedKeepsUpstreamFailure(t *testing.T) {
	for _, tc := range []struct {
		name                                  string
		steps                                 []int
		staticID                              int64
		wantCode                              int
		wantStatus, wantMessage, wantUpstream string
	}{
		{"static last", []int{500}, 2, 502, "UNAVAILABLE", "Upstream request failed", "upstream says INTERNAL"},
		{"static first", []int{500}, 1, 502, "UNAVAILABLE", "Upstream request failed", "upstream says INTERNAL"},
		{"static before 429", []int{429}, 1, 429, "RESOURCE_EXHAUSTED", "rate limited", "upstream says RESOURCE_EXHAUSTED"},
		{"429 then 503", []int{429, 503}, 2, 502, "UNAVAILABLE", "Upstream request failed", "upstream says INTERNAL"},
		{"503 then 429", []int{503, 429}, 2, 429, "RESOURCE_EXHAUSTED", "rate limited", "upstream says RESOURCE_EXHAUSTED"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			up := &geminiCountTokensUpstream{steps: tc.steps}
			srv := up.srv(t)
			var accs, capable []*domain.Account
			for i := range len(tc.steps) + 1 {
				id := int64(i + 1)
				path := "v1beta/models/{model}:{action}"
				if id == tc.staticID {
					path = "v1beta/models/{model}:generateContent"
				}
				a := geminiCountTokensAcc(id, id, geminiCountTokensTpl(id, srv.URL, path), "sk-"+strconv.Itoa(i))
				accs = append(accs, a)
				if id != tc.staticID {
					capable = append(capable, a)
				}
			}
			p, sink, usageStore, errStore := geminiCountTokensFailoverProxy(t, accs, 2)
			obs, flow := wireObserverHarness(t, p)
			readLog := captureGeminiLog(t, p)
			before := GeminiCountTokensUnsupported()
			rec := httptest.NewRecorder()
			AIRouter(p).ServeHTTP(rec, geminiCountTokensRequest(t, "bearer", "", geminiCountTokensBody))
			usageRows, errRows := drainCountTokensSurface(t, p, usageStore, errStore)

			body := rec.Body.String()
			require.Equal(t, tc.wantCode, rec.Code, body)
			require.Equal(t, tc.wantStatus, gjson.Get(body, "error.status").String(), body)
			require.Equal(t, tc.wantMessage, gjson.Get(body, "error.message").String(), body)
			require.Equal(t, before, GeminiCountTokensUnsupported())
			require.Zero(t, countLogMsg(readLog(), geminiCountTokensDropLogMsg))
			require.Zero(t, obs.GlobalInflight())
			require.Empty(t, usageRows)
			n := len(tc.steps)
			require.Equal(t, n, up.count())
			require.Len(t, errRows, 1)
			last := errRows[0]
			require.Equal(t, tc.steps[n-1], last.StatusCode)
			require.Equal(t, capable[n-1].ID, last.AccountID)
			require.NotNil(t, last.AttemptOrdinal)
			require.Equal(t, int16(n), *last.AttemptOrdinal)
			require.NotNil(t, last.ErrorMessage)
			require.Equal(t, tc.wantUpstream, *last.ErrorMessage)

			rows, outcomes, keys := sink.snapshot(), flow.snapshot(), up.seenKeys()
			require.Len(t, rows, n)
			require.Len(t, outcomes, n)
			require.Len(t, keys, n)
			for i, status := range tc.steps {
				require.Equal(t, capable[i].UpstreamKey, keys[i])
				require.Equal(t, status, rows[i].StatusCode)
				require.Equal(t, capable[i].ID, rows[i].AccountID)
				require.Equal(t, int16(i+1), rows[i].Ordinal)
				require.EqualValues(t, i+1, outcomes[i].Ordinal)
				require.EqualValues(t, capable[i].ID, outcomes[i].AccountID)
				if i == 0 {
					require.Nil(t, outcomes[i].PreviousAttemptID)
				} else {
					require.NotNil(t, outcomes[i].PreviousAttemptID)
					require.Equal(t, outcomes[i-1].ID, *outcomes[i].PreviousAttemptID)
				}
			}
			ri, ok := p.sched.Runtime(tc.staticID)
			require.True(t, ok)
			require.Nil(t, ri.LastUsedAt)
			require.Zero(t, countLogMsg(readLog(), geminiCountTokensHopLogMsg))
		})
	}
}

// 质量与 flow 记录每次真实派发；不支持计数的中间候选不成边，成功也不产计费行。
func TestGeminiCountTokensDispatchFlow(t *testing.T) {
	const requested, mapped = "gemini-2.5-pro", "gemini-upstream"
	routeID, err := domain.RouteClassID(10, domain.FormatGemini, requested, domain.OpGeminiGenerate)
	require.NoError(t, err)
	qualityID, err := domain.QualityClassID(domain.CallerConverted, domain.FormatGemini, mapped, domain.OpGeminiGenerate)
	require.NoError(t, err)
	for _, tc := range []struct {
		name         string
		steps        []int
		budget, wire int
		want         []string
	}{
		{"success", []int{200}, 2, 200, []string{"success"}},
		{"429 then success", []int{429, 200}, 2, 200, []string{"429", "success"}},
		{"503 then success", []int{503, 200}, 2, 200, []string{"5xx", "success"}},
		{"503 then 429", []int{503, 429}, 2, 429, []string{"5xx", "429"}},
		{"429 then 503", []int{429, 503}, 2, 502, []string{"429", "5xx"}},
		{"503 then 400", []int{503, 400}, 2, 400, []string{"5xx", "4xx"}},
		{"503 exhausted", []int{503}, 1, 502, []string{"5xx"}},
		{"501 permanent", []int{501}, 2, 502, []string{"5xx"}},
		{"400 rejected", []int{400}, 2, 400, []string{"4xx"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			quality.ResetFlowChainCountersForTest()
			up := &geminiCountTokensUpstream{steps: tc.steps}
			srv := up.srv(t)
			accs := []*domain.Account{
				geminiCountTokensAcc(1, 11, geminiCountTokensTpl(11, srv.URL, ""), "sk-a"),
				geminiCountTokensAcc(2, 12, geminiCountTokensTpl(12, srv.URL, "models/{model}:generateContent"), "sk-static"),
				geminiCountTokensAcc(3, 13, geminiCountTokensTpl(13, srv.URL, ""), "sk-b"),
			}
			for _, a := range accs {
				a.Template.ModelMapping = map[string]domain.ModelMappingEntry{requested: {MappedModel: mapped, Mode: domain.ModelMappingModeExplicit}}
			}
			p, sink, usageStore, errStore := geminiCountTokensFailoverProxy(t, accs, tc.budget)
			rec, flow := wireObserverHarness(t, p)
			w := httptest.NewRecorder()
			AIRouter(p).ServeHTTP(w, geminiCountTokensRequest(t, "bearer", "", geminiCountTokensBody))
			usageRows, errRows := drainCountTokensSurface(t, p, usageStore, errStore)

			n := len(tc.steps)
			require.Equal(t, tc.wire, w.Code, w.Body.String())
			require.Equal(t, n, up.count())
			require.Empty(t, usageRows)
			logs := sink.snapshot()
			if tc.wire == http.StatusOK {
				require.Equal(t, geminiCountTokensReply, w.Body.String())
				require.Empty(t, errRows)
				require.Len(t, logs, n-1)
			} else {
				require.Len(t, errRows, 1)
				require.Len(t, logs, n)
			}
			require.Zero(t, rec.GlobalInflight())
			require.Zero(t, p.observationRejected.Load())
			outcomes, edges := flow.snapshot(), collectFlowRows(rec)
			require.Len(t, edges, n)
			require.Len(t, outcomes, n)
			require.Zero(t, quality.FlowChainIncompleteObserved())
			require.EqualValues(t, n, snapshotQualityAttempts(rec))
			keys := up.seenKeys()
			reqID := strings.TrimSuffix(string(outcomes[0].ID), ":1")
			require.NotEmpty(t, reqID)
			for i, o := range outcomes {
				require.Equal(t, reqID+":"+strconv.Itoa(i+1), string(o.ID))
				require.EqualValues(t, i+1, o.Ordinal)
				require.Equal(t, requested, o.RequestedModel)
				require.Equal(t, mapped, o.MappedModel)
				require.Equal(t, CallerConverted, o.CallerCategory)
				require.EqualValues(t, domain.OpGeminiGenerate, o.OperationTag)
				require.EqualValues(t, routeID, pipelineID(string(o.RouteClassID)))
				require.EqualValues(t, qualityID, pipelineID(string(o.QualityClassID)))
				require.Contains(t, []int64{1, 3}, o.AccountID)
				require.Equal(t, accs[o.AccountID-1].UpstreamKey, keys[i])
				require.Equal(t, accs[o.AccountID-1].TemplateID, o.TemplateID)
				require.EqualValues(t, tc.steps[i], o.HTTPStatus)
				require.Zero(t, o.Usage)
				require.Nil(t, o.Timing.TTFTMS)
				// 可重试状态在观测时不封口，耗尽由 foldOwner 只封最后一跳。
				require.Equal(t, tc.steps[i] != 429 && tc.steps[i] != 503, o.Terminal)
				if i < len(logs) {
					require.Equal(t, reqID, logs[i].RequestID)
					require.Equal(t, o.AccountID, logs[i].AccountID)
					require.EqualValues(t, o.Ordinal, logs[i].Ordinal)
					require.Equal(t, tc.steps[i], logs[i].StatusCode)
				}
				e := edges[i]
				require.EqualValues(t, o.Ordinal, e.Ordinal)
				require.Equal(t, o.AccountID, e.AccountID)
				require.Equal(t, tc.want[i], e.Outcome)
				require.Equal(t, i == n-1, e.IsTerminal)
				if i == 0 {
					require.Nil(t, o.PreviousAttemptID)
					require.Nil(t, e.PreviousAccountID)
				} else {
					require.Equal(t, &outcomes[i-1].ID, o.PreviousAttemptID)
					require.Equal(t, &edges[i-1].AccountID, e.PreviousAccountID)
					require.Equal(t, tc.want[i-1], e.PreviousOutcome)
				}
			}
		})
	}
}

type shortCountWriter struct{ *httptest.ResponseRecorder }

func (w shortCountWriter) Write(b []byte) (int, error) {
	return w.ResponseRecorder.Write(b[:len(b)/2])
}

func TestGeminiCountTokensWriteFailureIsNotSuccess(t *testing.T) {
	for name, w := range map[string]http.ResponseWriter{"error": failingResponseWriter{}, "short": shortCountWriter{httptest.NewRecorder()}} {
		t.Run(name, func(t *testing.T) {
			up := &geminiCountTokensUpstream{steps: []int{200}}
			a := geminiCountTokensAcc(1, 1, geminiCountTokensTpl(1, up.srv(t).URL, ""), "sk-a")
			p, sink, usageStore, errStore := geminiCountTokensFailoverProxy(t, []*domain.Account{a}, 2)
			rec, flow := wireObserverHarness(t, p)
			AIRouter(p).ServeHTTP(w, geminiCountTokensRequest(t, "bearer", "", geminiCountTokensBody))
			usageRows, errRows := drainCountTokensSurface(t, p, usageStore, errStore)
			require.Equal(t, 1, up.count())
			require.Empty(t, usageRows)
			require.Empty(t, errRows)
			require.Empty(t, sink.snapshot())
			require.Empty(t, flow.snapshot())
			require.Empty(t, collectFlowRows(rec))
			require.Zero(t, snapshotQualityAttempts(rec))
			require.Zero(t, rec.GlobalInflight())
			ri, ok := p.sched.Runtime(a.ID)
			require.True(t, ok)
			require.Zero(t, ri.Concurrency)
		})
	}
}

// TestCountTokensAttemptAndSinkInterfaces S1 结构断言（spec §10.1）：attempt 只要
// 实现 `upstreamAttempt` 的 `call` 一个方法、sink 只要实现 `pipelineSink` 的五个
// 方法（内嵌 `httpSink` 拿到后四个，只覆盖 4xx 透传）——两条窄接口就是骨架与
// countTokens 之间的全部契约。
var (
	_ upstreamAttempt = (*geminiCountTokensAttempt)(nil)
	_ pipelineSink    = (*geminiCountTokensSink)(nil)
)
