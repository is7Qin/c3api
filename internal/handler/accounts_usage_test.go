// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package handler

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/codexproto"
	"github.com/is7qin/c3api/internal/credential"
	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/internal/service"
)

// hUsageSnap 逐账号可编程快照数据源（handler 装配矩阵注入面——handler
// CodexUsageProber 接口，经 OpsOptions.UsageSnap 构造注入）。calls 记录每账号
// 实收拨号次数（冻结断言：失效账号零调用）。
type hUsageSnap struct {
	snaps map[int64]*domain.CodexUsageSnapshot
	errs  map[int64]error
	mu    sync.Mutex
	calls map[int64]int
}

func (s *hUsageSnap) GetUsageSnapshot(ctx context.Context, cred *domain.AccountCredential) (*domain.CodexUsageSnapshot, error) {
	if s.calls != nil {
		s.mu.Lock()
		s.calls[cred.AccountID]++
		s.mu.Unlock()
	}
	return s.snaps[cred.AccountID], s.errs[cred.AccountID]
}

// newUsageTestHandler /api/admin/accounts/usage 专用测试装配（h.now 注入 + 可编程
// 快照数据源）。请求时区经 `timezone` 查询参数注入（request-tz：无装配级时区）。
func newUsageTestHandler(t *testing.T, now time.Time, snap CodexUsageProber) (*AdminAPI, *fakeStore) {
	t.Helper()
	store := newFakeStore()
	svc := service.New(service.Deps{Store: store, Scheduler: fakeSched{}, Invalidate: service.NopInvalidator{}, Publisher: nil, RuleReload: nil, Auth: &fakeKeys{}, Log: nil, EmailCodeStore: store})
	h := New(svc, OpsOptions{UsageSnap: snap})
	h.now = func() time.Time { return now }
	return h, store
}

// seedCodexAccounts 给 ext 夹具补上父账号行（生产不变量：ext 行必属某个账号，
// `identity_revision` 落在父行——额度面凭据的来源 K 从那里取）。
func seedCodexAccounts(store *fakeStore, ids ...int64) {
	for _, id := range ids {
		if _, ok := store.accs[id]; ok {
			continue
		}
		store.accs[id] = &domain.Account{ID: id, Enabled: true, IdentityRevision: 1}
	}
}

// getUsage 发 GET /api/admin/accounts/usage 请求。
func getUsage(h *AdminAPI, query string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodGet, "/api/admin/accounts/usage?"+query, nil)
	rec := httptest.NewRecorder()
	h.Router().ServeHTTP(rec, req)
	return rec
}

// TestGetAccountsUsageValidation 参数校验矩阵：>100（去重后计）→ 400、空 ids →
// 400、非数字 → 400、重复去重唯一、非法时间格式 → 400、from>to → 400。
//
// P3 追加：窗口**恰择一**（两态都给 / 只给一端 / 都不给 → 400 window_ambiguous）+
// 只收时长（`window=7d` → 400 window_invalid）。**"缺省 = 当天"已删除**——它正是
// "两态都不给"的第三种形态，按裁决删除而非兼容（无缺省即无双路径）。
func TestGetAccountsUsageValidation(t *testing.T) {
	h, _ := newUsageTestHandler(t, time.Date(2026, 8, 18, 15, 30, 0, 0, time.UTC), &hUsageSnap{})

	ids101 := make([]string, 101)
	for i := range ids101 {
		ids101[i] = strconv.Itoa(i + 1)
	}
	dup101 := append(append([]string{}, ids101[:100]...), "1") // 100 唯一 + 1 重复 = 101 原始

	cases := []struct {
		name  string
		query string
		want  int
	}{
		{"缺 account_ids", "", 400},
		{"空串", "account_ids=", 400},
		{"非数字", "account_ids=abc", 400},
		{"混入非数字", "account_ids=1,2,x", 400},
		{"101 唯一 → 400", "account_ids=" + strings.Join(ids101, ","), 400},
		{"101 原始含重复 → 400（normalizeIDs 惯例：原始长度检查在前）", "account_ids=" + strings.Join(dup101, ","), 400},
		{"非法 from 格式", "account_ids=1&to=2026-08-18T00:00:00Z&from=not-a-time", 400},
		{"非法 to 格式", "account_ids=1&from=2026-08-18T00:00:00Z&to=2026-13-99T00:00:00Z", 400},
		{"from > to", "account_ids=1&from=2026-08-18T12:00:00Z&to=2026-08-18T11:00:00Z", 400},
		{"from == to", "account_ids=1&from=2026-08-18T11:00:00Z&to=2026-08-18T11:00:00Z", 400},
		{"两态都不给 → window_ambiguous", "account_ids=1", 400},
		{"只给 from → window_ambiguous", "account_ids=1&from=2026-08-18T11:00:00Z", 400},
		{"只给 to → window_ambiguous", "account_ids=1&to=2026-08-18T11:00:00Z", 400},
		{"window + from/to → window_ambiguous", "account_ids=1&window=24h&from=2026-08-18T11:00:00Z&to=2026-08-18T12:00:00Z", 400},
		{"日历天窗口 7d → window_invalid（只收时长）", "account_ids=1&window=7d", 400},
		{"相对窗口单独给出 → 200", "account_ids=1&window=24h", 200},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rec := getUsage(h, tc.query)
			require.Equal(t, tc.want, rec.Code, "body: %s", rec.Body.String())
		})
	}
}

// TestGetAccountsUsageWindowFormAndOrdering 相对窗口形态（P3）：`window=24h` 由
// 服务端自持注入时钟算出**双界整点**的绝对窗口，另加 items 顺序 = 去重后
// account_ids 顺序 + 聚合与全量补零。
func TestGetAccountsUsageWindowFormAndOrdering(t *testing.T) {
	now := time.Date(2026, 8, 18, 15, 30, 0, 0, time.UTC)
	h, store := newUsageTestHandler(t, now, &hUsageSnap{})
	base := time.Date(2026, 8, 18, 9, 0, 0, 0, time.UTC) // 窗内
	store.logs = []*domain.UsageLog{
		{RequestID: "d1", AccountID: 3, Format: domain.FormatOpenAIChat, ErrorType: domain.ErrNone, TotalTokens: 10, Cost: 1_000_000, RawCost: 2_000_000, CreatedAt: base},
		{RequestID: "d2", AccountID: 1, Format: domain.FormatOpenAIChat, ErrorType: domain.ErrNone, TotalTokens: 100, Cost: 10_000_000, RawCost: 30_000_000, CreatedAt: base},
		{RequestID: "d3", AccountID: 1, Format: domain.FormatOpenAIChat, ErrorType: domain.ErrNone, TotalTokens: 50, Cost: 5_000_000, RawCost: 15_000_000, CreatedAt: base.Add(2 * time.Hour)},
	}

	// 重复 id（3,1,2,1）→ 去重后 [3,1,2]（顺序保持首次出现序）
	rec := getUsage(h, "account_ids=3,1,2,1&window=24h")
	require.Equal(t, 200, rec.Code, "body: %s", rec.Body.String())

	var resp AccountsUsageResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
	require.Len(t, resp.Items, 3, "items 恒 = 去重后 ids 全量")
	require.Equal(t, []int64{3, 1, 2}, []int64{resp.Items[0].AccountId, resp.Items[1].AccountId, resp.Items[2].AccountId}, "items 顺序 = 去重后 account_ids 顺序")

	// 相对窗口注入断言（fake 收参 = handler 由注入时钟算出的值）：
	// to = ceilHour(now) = 16:00Z，from = to − 24h = 前一日 16:00Z，双界整点。
	require.Equal(t, []int64{3, 1, 2}, store.aggIDs, "去重后 ids 传入 repo")
	require.True(t, store.aggTo.Equal(time.Date(2026, 8, 18, 16, 0, 0, 0, time.UTC)),
		"to = ceilHour(now)（%v）", store.aggTo)
	require.True(t, store.aggFrom.Equal(time.Date(2026, 8, 17, 16, 0, 0, 0, time.UTC)),
		"from = to − 24h（%v）", store.aggFrom)
	require.Zero(t, store.aggFrom.Nanosecond())
	require.Equal(t, 0, store.aggFrom.Minute())

	// 聚合 + 补零：a3（1 行）、a1（2 行）、a2（无记录全 0）
	g3 := resp.Items[0].Gateway
	require.Equal(t, int64(1), g3.Requests)
	require.Equal(t, float64(0.001), g3.CostUsd, "1e6 单位 /1e9 = 0.001 USD")
	require.Equal(t, float64(0.002), g3.RawCostUsd, "2e6 单位 /1e9 = 0.002 USD")
	require.Equal(t, int64(10), g3.TotalTokens)
	g1 := resp.Items[1].Gateway
	require.Equal(t, int64(2), g1.Requests)
	require.Equal(t, float64(0.015), g1.CostUsd)
	require.Equal(t, float64(0.045), g1.RawCostUsd)
	require.Equal(t, int64(150), g1.TotalTokens)
	require.Equal(t, int64(0), resp.Items[2].Gateway.Requests, "无记录账号 gateway 全 0（前端免补零）")
	require.Equal(t, float64(0), resp.Items[2].Gateway.CostUsd)
	require.Equal(t, float64(0), resp.Items[2].Gateway.RawCostUsd)
	require.Equal(t, int64(0), resp.Items[2].Gateway.TotalTokens)
}

// TestGetAccountsUsageExplicitRange 显式 from/to 透传（绝对窗口形态，零改写）。
func TestGetAccountsUsageExplicitRange(t *testing.T) {
	h, store := newUsageTestHandler(t, time.Date(2026, 8, 18, 15, 30, 0, 0, time.UTC), &hUsageSnap{})
	from := "2026-08-17T00:00:00Z"
	to := "2026-08-17T23:59:59Z"
	rec := getUsage(h, "account_ids=1&from="+from+"&to="+to)
	require.Equal(t, 200, rec.Code, "body: %s", rec.Body.String())
	wantFrom, _ := time.Parse(time.RFC3339, from)
	wantTo, _ := time.Parse(time.RFC3339, to)
	require.True(t, store.aggFrom.Equal(wantFrom), "显式 from 透传（%v）", store.aggFrom)
	require.True(t, store.aggTo.Equal(wantTo), "显式 to 透传（%v）", store.aggTo)
}

// TestGetAccountsUsageUpstreamAssembly 响应面 upstream 装配：
// api-key → upstream:null + upstream_error:null 显式输出；codex 成功 → 快照；
// codex fatal → auth_expired；上游失败 → upstream_unavailable；单账号失败其余
// 正常（整响应 200）。
//
// 另有两个**无上游额度面**的子用例（spec-siwc-quota-error-semantics D4）：
// siwc 未冻结 ⇒ upstream:null + upstream_error:unsupported（不再误报
// upstream_unavailable）；siwc 已冻结 ⇒ 仍是 auth_expired（分支优先级：冻结在前）。
func TestGetAccountsUsageUpstreamAssembly(t *testing.T) {
	now := time.Date(2026, 8, 18, 15, 30, 0, 0, time.UTC)
	h, store := newUsageTestHandler(t, now, &hUsageSnap{
		snaps: map[int64]*domain.CodexUsageSnapshot{2: {
			PlanType:  "chatgpt-plus",
			Credits:   &domain.CodexCredits{Balance: new("12.50")},
			RateLimit: &domain.CodexRateLimit{UsedPercent: 42}, // ResetAt nil（零值守卫）
		}},
		// 分类错误一律用**中立类型**（codexproto.Error）构造——与生产口径一致：
		// 实现方（sdkbridge）产出的就是这个类型，测试不该再以该包的哨兵变量为输入。
		errs: map[int64]error{
			3: fmt.Errorf("%w", &codexproto.Error{Kind: codexproto.ErrKindAuthExpired, Err: errors.New("fatal")}),
			4: fmt.Errorf("%w", &codexproto.Error{Kind: codexproto.ErrKindUpstream, Err: errors.New("500")}),
		},
	})
	// ext 行必有父账号行（生产不变量）：额度面凭据的来源 K 从父行取。
	seedCodexAccounts(store, 1, 2, 3, 4)
	store.accExts[2] = &domain.AccountExt{AccountID: 2, CredentialType: credential.TypeCodexPAT, CodexPATKey: new("pat-ok")}
	store.accExts[3] = &domain.AccountExt{AccountID: 3, CredentialType: credential.TypeCodexPAT, CodexPATKey: new("pat-bad")}
	store.accExts[4] = &domain.AccountExt{AccountID: 4, CredentialType: credential.TypeCodexPAT, CodexPATKey: new("pat-net")}

	rec := getUsage(h, "account_ids=1,2,3,4&window=24h")
	require.Equal(t, 200, rec.Code, "单账号快照失败不整批失败: %s", rec.Body.String())
	var resp AccountsUsageResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
	require.Len(t, resp.Items, 4)

	// a1 api-key：upstream/upstream_error 显式 null（非缺席）
	require.Nil(t, resp.Items[0].Upstream)
	require.Nil(t, resp.Items[0].UpstreamError)
	require.Contains(t, rec.Body.String(), `"upstream":null`, "api-key upstream 显式 null")
	require.Contains(t, rec.Body.String(), `"upstream_error":null`, "api-key upstream_error 显式 null")

	// a2 codex 成功：快照直透（plan_type/credits.balance）+ error null
	require.NotNil(t, resp.Items[1].Upstream)
	require.NotNil(t, resp.Items[1].Upstream.PlanType)
	require.Equal(t, "chatgpt-plus", *resp.Items[1].Upstream.PlanType)
	require.NotNil(t, resp.Items[1].Upstream.Credits)
	require.NotNil(t, resp.Items[1].Upstream.Credits.Balance)
	require.Equal(t, "12.50", *resp.Items[1].Upstream.Credits.Balance)
	require.Nil(t, resp.Items[1].UpstreamError)
	// ResetAt nil → 契约层显式 null（非虚假 0001-01-01——零值泄漏端到端修复）
	require.Contains(t, rec.Body.String(), `"reset_at":null`, "nil ResetAt → reset_at null")
	require.NotContains(t, rec.Body.String(), "0001-01-01", "零值时间戳不外泄")

	// a3 fatal → auth_expired
	require.Nil(t, resp.Items[2].Upstream)
	require.NotNil(t, resp.Items[2].UpstreamError)
	require.Equal(t, AccountUsageItemUpstreamError("auth_expired"), *resp.Items[2].UpstreamError)

	// a4 上游失败 → upstream_unavailable
	require.Nil(t, resp.Items[3].Upstream)
	require.NotNil(t, resp.Items[3].UpstreamError)
	require.Equal(t, AccountUsageItemUpstreamError("upstream_unavailable"), *resp.Items[3].UpstreamError)

	// 无上游额度面（D4）：siwc 是 codex 通道但打**平台面**，而额度端点
	// `wham/usage` 只存在于 Codex 后端面 ⇒ 该类型没有额度可查。旧行为是照常拨号、
	// 恒 401 ⇒ 标 upstream_unavailable，控制台把"这个类型本来就没有额度面"显示成
	// 红色的"上游不可用"（spec F4 的生产症状）。现在改为不发请求 + unsupported。
	t.Run("siwc 未冻结 ⇒ upstream=null + upstream_error=unsupported", func(t *testing.T) {
		snap := &hUsageSnap{snaps: map[int64]*domain.CodexUsageSnapshot{}, calls: map[int64]int{}}
		h, store := newUsageTestHandler(t, now, snap)
		seedCodexAccounts(store, 5)
		store.accExts[5] = &domain.AccountExt{AccountID: 5, CredentialType: credential.TypeSIWC, CodexOAuthToken: new("at-siwc")}

		rec := getUsage(h, "account_ids=5&window=24h")
		require.Equal(t, 200, rec.Code, "body: %s", rec.Body.String())
		var resp AccountsUsageResponse
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
		require.Len(t, resp.Items, 1)

		require.Nil(t, resp.Items[0].Upstream, "无额度面 ⇒ null 快照")
		require.NotNil(t, resp.Items[0].UpstreamError)
		require.Equal(t, AccountUsageItemUpstreamError("unsupported"), *resp.Items[0].UpstreamError,
			"无额度面 ⇒ unsupported（不是 upstream_unavailable）")
		require.Contains(t, rec.Body.String(), `"upstream_error":"unsupported"`, "契约原值")
		require.Equal(t, 0, snap.calls[5], "无额度面 ⇒ 不得打上游额度端点")
	})

	// 可达集的另一半：`bps` 的 ext 行也带 oauth 三列（`Type.UsesOAuthColumns()` 对
	// bps 为 true），因此 `AccountUsageCredential` 会返回非 nil 凭据 ⇒ 同样走到无额度面
	// 分支。这与静态面不同：`api_key` / custom / responses-special 没有 ext 行 ⇒
	// `AccountUsageCredential` 返回 `(nil,nil)` ⇒ 更早的 `cred == nil` 分支给双 null，
	// **不会**变成 unsupported（那层因果曾被文档写成"静态面也报 unsupported"，是错的）。
	t.Run("bps 未冻结 ⇒ upstream=null + upstream_error=unsupported", func(t *testing.T) {
		snap := &hUsageSnap{snaps: map[int64]*domain.CodexUsageSnapshot{}, calls: map[int64]int{}}
		h, store := newUsageTestHandler(t, now, snap)
		seedCodexAccounts(store, 7)
		store.accExts[7] = &domain.AccountExt{AccountID: 7, CredentialType: credential.TypeBPS, CodexOAuthToken: new("at-bps")}

		rec := getUsage(h, "account_ids=7&window=24h")
		require.Equal(t, 200, rec.Code, "body: %s", rec.Body.String())
		var resp AccountsUsageResponse
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
		require.Len(t, resp.Items, 1)

		require.Nil(t, resp.Items[0].Upstream)
		require.NotNil(t, resp.Items[0].UpstreamError)
		require.Equal(t, AccountUsageItemUpstreamError("unsupported"), *resp.Items[0].UpstreamError,
			"同一通道的 bps 面也没有额度端点")
		require.Equal(t, 0, snap.calls[7], "无额度面 ⇒ 不得打上游额度端点")
	})

	// 两条「面无额度端点但拿不到凭据」的对照组。它们**分别**钉住两个不同的早退点，
	// 故意不复用同一个夹具：将来 `AccountUsageCredential` 改了语义，红灯必须落在
	// 出错的那一条上，而不是两条一起红、看不出是哪层判据变了。
	//
	// ① 没有 ext 行：凭据组装在 repo 层就 ErrNotFound ⇒ `(nil,nil)` ⇒ 更早的
	//    `cred == nil` 分支给双 null（这条与 `HasUsageFace()` 无关，静态面永远走这里）。
	t.Run("无 ext 行 ⇒ 双 null（cred==nil，不是 unsupported）", func(t *testing.T) {
		snap := &hUsageSnap{snaps: map[int64]*domain.CodexUsageSnapshot{}, calls: map[int64]int{}}
		h, store := newUsageTestHandler(t, now, snap)
		seedCodexAccounts(store, 8) // 只种父账号行，**不种** accExts[8]

		rec := getUsage(h, "account_ids=8&window=24h")
		require.Equal(t, 200, rec.Code, "body: %s", rec.Body.String())
		var resp AccountsUsageResponse
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
		require.Len(t, resp.Items, 1)

		require.Nil(t, resp.Items[0].Upstream)
		require.Nil(t, resp.Items[0].UpstreamError, "无 ext 行 ⇒ cred==nil ⇒ 双 null")
		require.Equal(t, 0, snap.calls[8])
	})

	// ② 有 ext 行但 oauth 三列 / PAT 全空：repo 能查出条目，是
	//    `service.AccountUsageCredential` 的 `OAuthToken=="" && OAuthRefreshToken=="" &&
	//    PATKey==""` 提前返回 `(nil,nil)` ⇒ 同样是双 null。这一条**不能**写成"api-key
	//    类型所以没有额度面"——真起作用的判据是「没有任何可用凭据列」，与类型无关。
	t.Run("有 ext 行但凭据列全空 ⇒ 双 null（凭据组装提前返回）", func(t *testing.T) {
		snap := &hUsageSnap{snaps: map[int64]*domain.CodexUsageSnapshot{}, calls: map[int64]int{}}
		h, store := newUsageTestHandler(t, now, snap)
		seedCodexAccounts(store, 9)
		store.accExts[9] = &domain.AccountExt{AccountID: 9, CredentialType: credential.TypeSIWC}

		rec := getUsage(h, "account_ids=9&window=24h")
		require.Equal(t, 200, rec.Code, "body: %s", rec.Body.String())
		var resp AccountsUsageResponse
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
		require.Len(t, resp.Items, 1)

		require.Nil(t, resp.Items[0].Upstream)
		require.Nil(t, resp.Items[0].UpstreamError,
			"无可用凭据列 ⇒ 双 null（连 siwc 也走不到 unsupported：凭据组装先返回 nil）")
		require.Equal(t, 0, snap.calls[9])
	})

	// 优先级（D4 的反向排他）：**冻结分支先于**无额度面分支。已判死（failed_at 且来源
	// 是 SDK）的 siwc 账号展示的仍是"凭据失效"——那是运维要修的那件事，不能被
	// "它的类型没有额度面"覆盖（既有 Q2 映射不变）。
	t.Run("siwc 冻结 ⇒ 仍是 auth_expired", func(t *testing.T) {
		snap := &hUsageSnap{snaps: map[int64]*domain.CodexUsageSnapshot{}, calls: map[int64]int{}}
		h, store := newUsageTestHandler(t, now, snap)
		failedAt := now.Add(-time.Hour)
		sdkSrc := domain.FailureSourceSDK
		store.accs[6] = &domain.Account{ID: 6, Enabled: true, IdentityRevision: 1,
			FailedAt: &failedAt, FailureSource: &sdkSrc}
		store.accExts[6] = &domain.AccountExt{AccountID: 6, CredentialType: credential.TypeSIWC, CodexOAuthToken: new("at-siwc")}

		rec := getUsage(h, "account_ids=6&window=24h")
		require.Equal(t, 200, rec.Code, "body: %s", rec.Body.String())
		var resp AccountsUsageResponse
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
		require.Len(t, resp.Items, 1)

		require.Nil(t, resp.Items[0].Upstream, "冻结 ⇒ null 快照")
		require.NotNil(t, resp.Items[0].UpstreamError)
		require.Equal(t, AccountUsageItemUpstreamError("auth_expired"), *resp.Items[0].UpstreamError,
			"冻结分支优先：已判死的凭据仍报凭据失效")
		require.Equal(t, 0, snap.calls[6], "冻结 ⇒ 不得打上游额度端点")
	})

	// 同一支的另一半：冻结**且**来源是规则引擎（`failure_source=rule`）⇒ 双 null。
	// 契约把这句写进了 6 处（判定序第 ② 条：冻结按 source 分叉，rule/空 ⇒ 不标），
	// 但只有 sdk ⇒ auth_expired 那一叉有断言；`rule` 这一叉若没有直接用例，将来短路
	// 挪位（比如把 unsupported 提到冻结分支之前）会红在"siwc 冻结 ⇒ auth_expired"，
	// 那条的失败信息指向错的原因。夹具用 SIWC：同时证明"无额度面"不出现在这一支。
	t.Run("siwc 冻结 + failure_source=rule ⇒ 双 null（不标）", func(t *testing.T) {
		snap := &hUsageSnap{snaps: map[int64]*domain.CodexUsageSnapshot{}, calls: map[int64]int{}}
		h, store := newUsageTestHandler(t, now, snap)
		failedAt := now.Add(-time.Hour)
		ruleSrc := domain.FailureSourceRule
		store.accs[10] = &domain.Account{ID: 10, Enabled: true, IdentityRevision: 1,
			FailedAt: &failedAt, FailureSource: &ruleSrc}
		store.accExts[10] = &domain.AccountExt{AccountID: 10, CredentialType: credential.TypeSIWC, CodexOAuthToken: new("at-siwc-rule")}

		rec := getUsage(h, "account_ids=10&window=24h")
		require.Equal(t, 200, rec.Code, "body: %s", rec.Body.String())
		var resp AccountsUsageResponse
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
		require.Len(t, resp.Items, 1)

		require.Nil(t, resp.Items[0].Upstream, "冻结 ⇒ null 快照")
		require.Nil(t, resp.Items[0].UpstreamError,
			"规则判死（凭据未必失效）⇒ 不标：既不是 auth_expired 也不是 unsupported")
		require.Contains(t, rec.Body.String(), `"upstream_error":null`, "契约原值（显式 null，不是缺席）")
		require.Equal(t, 0, snap.calls[10], "冻结 ⇒ 不得打上游额度端点")
	})

	// 冻结分支的第三叉：来源是**资格类终止**（`failure_source=ineligible`）⇒
	// `account_ineligible`。这一叉存在的理由纯粹是"运维动作相反"：凭据失效要重登/
	// 换 key，而账号不满足订阅共享资格重登也不会恢复（换号、调计划或人工 `/recover`）。
	// 若它与 sdk 合并，控制台会把一个"重登也没用"的账号持续标成"凭据过期"。
	t.Run("siwc 冻结 + failure_source=ineligible ⇒ account_ineligible", func(t *testing.T) {
		snap := &hUsageSnap{snaps: map[int64]*domain.CodexUsageSnapshot{}, calls: map[int64]int{}}
		h, store := newUsageTestHandler(t, now, snap)
		failedAt := now.Add(-time.Hour)
		ineligibleSrc := domain.FailureSourceIneligible
		store.accs[11] = &domain.Account{ID: 11, Enabled: true, IdentityRevision: 1,
			FailedAt: &failedAt, FailureSource: &ineligibleSrc}
		store.accExts[11] = &domain.AccountExt{AccountID: 11, CredentialType: credential.TypeSIWC, CodexOAuthToken: new("at-siwc-ineligible")}

		rec := getUsage(h, "account_ids=11&window=24h")
		require.Equal(t, 200, rec.Code, "body: %s", rec.Body.String())
		var resp AccountsUsageResponse
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
		require.Len(t, resp.Items, 1)

		require.Nil(t, resp.Items[0].Upstream, "冻结 ⇒ null 快照")
		require.NotNil(t, resp.Items[0].UpstreamError)
		require.Equal(t, AccountUsageItemUpstreamError("account_ineligible"), *resp.Items[0].UpstreamError,
			"资格类终止 ⇒ account_ineligible，不得报成 auth_expired（两者的运维动作相反）")
		require.Contains(t, rec.Body.String(), `"upstream_error":"account_ineligible"`, "契约原值")
		require.Equal(t, 0, snap.calls[11], "冻结 ⇒ 不得打上游额度端点")
	})

	// 对照：同一夹具换 `sdk` 来源 ⇒ 仍是 auth_expired（新分支不得吃掉既有映射）。
	// 与上面的 ineligible 用例共用账号形态，红灯能直接指向"分流写反了"。
	t.Run("同一形态换 sdk 来源 ⇒ auth_expired（新分支不吃掉既有映射）", func(t *testing.T) {
		snap := &hUsageSnap{snaps: map[int64]*domain.CodexUsageSnapshot{}, calls: map[int64]int{}}
		h, store := newUsageTestHandler(t, now, snap)
		failedAt := now.Add(-time.Hour)
		sdkSrc := domain.FailureSourceSDK
		store.accs[12] = &domain.Account{ID: 12, Enabled: true, IdentityRevision: 1,
			FailedAt: &failedAt, FailureSource: &sdkSrc}
		store.accExts[12] = &domain.AccountExt{AccountID: 12, CredentialType: credential.TypeSIWC, CodexOAuthToken: new("at-siwc-sdk")}

		rec := getUsage(h, "account_ids=12&window=24h")
		require.Equal(t, 200, rec.Code, "body: %s", rec.Body.String())
		var resp AccountsUsageResponse
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
		require.Len(t, resp.Items, 1)

		require.NotNil(t, resp.Items[0].UpstreamError)
		require.Equal(t, AccountUsageItemUpstreamError("auth_expired"), *resp.Items[0].UpstreamError)
	})
}

// TestGetAccountsUsageNilProber 未装配降级（UsageSnap nil = 旧 service
// nil-setter 语义）：codex 账号 → upstream/upstream_error 双 null（不 panic，
// 不整批失败）。生产组合根恒装配 codexAdapter，此路径生产不可达。
func TestGetAccountsUsageNilProber(t *testing.T) {
	now := time.Date(2026, 8, 18, 15, 30, 0, 0, time.UTC)
	h, store := newUsageTestHandler(t, now, nil)
	seedCodexAccounts(store, 1)
	store.accExts[1] = &domain.AccountExt{AccountID: 1, CredentialType: credential.TypeCodexPAT, CodexPATKey: new("pat-ok")}

	rec := getUsage(h, "account_ids=1&window=24h")
	require.Equal(t, 200, rec.Code, "body: %s", rec.Body.String())
	var resp AccountsUsageResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
	require.Len(t, resp.Items, 1)
	require.Nil(t, resp.Items[0].Upstream, "未装配 → codex 账号 null 快照")
	require.Nil(t, resp.Items[0].UpstreamError)
}

// TestAssembleUpstreamStoreErrorIsolated store 故障隔离（原 service 侧
// 用例搬迁）：GetAccountExt 非 ErrNotFound 错误 → 该账号 upstream null +
// upstream_error null（不误标上游问题）+ 批内其余账号正常。
func TestAssembleUpstreamStoreErrorIsolated(t *testing.T) {
	h, store := newUsageTestHandler(t, time.Date(2026, 8, 18, 15, 30, 0, 0, time.UTC), &hUsageSnap{
		snaps: map[int64]*domain.CodexUsageSnapshot{1: {PlanType: "chatgpt-plus"}},
	})
	seedCodexAccounts(store, 1)
	store.accExts[1] = &domain.AccountExt{AccountID: 1, CredentialType: credential.TypeCodexPAT, CodexPATKey: new("pat-ok")}
	store.accExtErr[2] = errors.New("store down") // 非 ErrNotFound store 故障

	items := []domain.AccountUsage{{AccountID: 1}, {AccountID: 2}}
	h.assembleUpstream(context.Background(), items)
	require.NotNil(t, items[0].Upstream, "其余账号正常")
	require.Nil(t, items[0].UpstreamError)
	require.Nil(t, items[1].Upstream, "store 故障账号 → null 快照")
	require.Nil(t, items[1].UpstreamError, "store 故障账号 → null 标记（不误标上游问题）")
}

// gatedSnap 批内并行装配注入面：并发在途计数 + 闸门（第 2 个并发调用到达即
// close twoInFlight 信号——断言并行实际发生，channel 同步禁 sleep）。
type gatedSnap struct {
	mu          sync.Mutex
	inflight    int
	maxInFlight int
	signaled    bool
	twoInFlight chan struct{}
	release     chan struct{}
	snaps       map[int64]*domain.CodexUsageSnapshot
	errs        map[int64]error
}

func (g *gatedSnap) GetUsageSnapshot(ctx context.Context, cred *domain.AccountCredential) (*domain.CodexUsageSnapshot, error) {
	g.mu.Lock()
	g.inflight++
	if g.inflight > g.maxInFlight {
		g.maxInFlight = g.inflight
	}
	// 首达 2 即发信号（inflight 可因闸门放行后回落再回升——仅首次 close）
	if g.inflight == 2 && !g.signaled {
		g.signaled = true
		close(g.twoInFlight)
	}
	g.mu.Unlock()
	<-g.release
	g.mu.Lock()
	g.inflight--
	g.mu.Unlock()
	return g.snaps[cred.AccountID], g.errs[cred.AccountID]
}

func (g *gatedSnap) max() int {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.maxInFlight
}

// TestAssembleUpstreamParallel 批内并行装配（原 service 侧用例搬迁）：
// N 账号 errgroup 有界并发（8）——闸门证明 ≥2 账号快照并发在途（串行装配恒
// 1）；结果正确 + 顺序 = ids 顺序稳定 + 单账号失败不整批失败。
func TestAssembleUpstreamParallel(t *testing.T) {
	snap := &gatedSnap{
		twoInFlight: make(chan struct{}),
		release:     make(chan struct{}),
		snaps:       map[int64]*domain.CodexUsageSnapshot{},
		errs:        map[int64]error{4: fmt.Errorf("%w", &codexproto.Error{Kind: codexproto.ErrKindAuthExpired, Err: errors.New("fatal")})}, // 单账号失败
	}
	for i := int64(1); i <= 8; i++ {
		snap.snaps[i] = &domain.CodexUsageSnapshot{PlanType: "chatgpt-plus"}
	}
	h, store := newUsageTestHandler(t, time.Date(2026, 8, 18, 15, 30, 0, 0, time.UTC), snap)
	for i := int64(1); i <= 8; i++ {
		seedCodexAccounts(store, i)
		store.accExts[i] = &domain.AccountExt{AccountID: i, CredentialType: credential.TypeCodexPAT, CodexPATKey: new("pat-ok")}
	}
	items := make([]domain.AccountUsage, 0, 8)
	for i := int64(1); i <= 8; i++ {
		items = append(items, domain.AccountUsage{AccountID: i})
	}

	release := sync.OnceFunc(func() { close(snap.release) })
	t.Cleanup(release) // 失败路径防 goroutine 泄漏
	done := make(chan struct{})
	go func() {
		h.assembleUpstream(context.Background(), items)
		close(done)
	}()

	select {
	case <-snap.twoInFlight:
		// 并行实际发生
	case <-time.After(5 * time.Second):
		t.Fatal("批内装配未并行（5s 内无 ≥2 并发在途）")
	}
	release()
	<-done

	require.GreaterOrEqual(t, snap.max(), 2, "批内快照装配并行（errgroup 有界并发）")
	for i, it := range items {
		require.Equal(t, int64(i+1), it.AccountID, "items 顺序 = ids 顺序（并行装配保序）")
	}
	for i := range items {
		if items[i].AccountID == 4 {
			require.Nil(t, items[i].Upstream)
			require.NotNil(t, items[i].UpstreamError)
			require.Equal(t, domain.UpstreamErrorAuthExpired, *items[i].UpstreamError)
			continue
		}
		require.NotNil(t, items[i].Upstream, "账号 %d 快照正常", items[i].AccountID)
		require.Nil(t, items[i].UpstreamError)
	}
}

//go:fix inline
func strPtr(s string) *string { return new(s) }

// TestGetAccountsUsageFrozenFailedAccountSkipsProbe 冻结：运行时失效
// （failed_at 置位）的 codex 账号不打上游额度端点（prober 零调用）；upstream_error
// 按失效来源映射（Q2）：SDK 判死 → auth_expired；规则判死 → 不标。未失效账号照常拉取。
func TestGetAccountsUsageFrozenFailedAccountSkipsProbe(t *testing.T) {
	now := time.Date(2026, 8, 18, 15, 30, 0, 0, time.UTC)
	snap := &hUsageSnap{
		snaps: map[int64]*domain.CodexUsageSnapshot{1: {PlanType: "chatgpt-plus"}},
		calls: map[int64]int{},
	}
	h, store := newUsageTestHandler(t, now, snap)
	failedAt := now.Add(-time.Hour)
	sdkSrc := domain.FailureSourceSDK
	ruleSrc := domain.FailureSourceRule
	store.accs[1] = &domain.Account{ID: 1, Enabled: true, IdentityRevision: 1}
	store.accs[2] = &domain.Account{ID: 2, Enabled: true, IdentityRevision: 1, FailedAt: &failedAt, FailureSource: &sdkSrc}
	store.accs[3] = &domain.Account{ID: 3, Enabled: true, IdentityRevision: 1, FailedAt: &failedAt, FailureSource: &ruleSrc}
	for id := int64(1); id <= 3; id++ {
		store.accExts[id] = &domain.AccountExt{AccountID: id, CredentialType: credential.TypeCodexPAT, CodexPATKey: new("pat-" + strconv.FormatInt(id, 10))}
	}

	rec := getUsage(h, "account_ids=1,2,3&window=24h")
	require.Equal(t, 200, rec.Code, "body: %s", rec.Body.String())
	var resp AccountsUsageResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
	require.Len(t, resp.Items, 3)

	// a1 未失效 codex → 正常拉取
	require.NotNil(t, resp.Items[0].Upstream, "未失效账号照常返回快照")
	require.Equal(t, 1, snap.calls[1], "未失效账号照常拨号")

	// a2 SDK 判死 → 冻结：零上游拨号 + auth_expired（token 吊销场景展示不变）
	require.Nil(t, resp.Items[1].Upstream, "失效账号 → null 快照")
	require.NotNil(t, resp.Items[1].UpstreamError)
	require.Equal(t, AuthExpired, *resp.Items[1].UpstreamError, "SDK 判死 → auth_expired")
	require.Equal(t, 0, snap.calls[2], "失效账号不得打上游额度端点")

	// a3 规则判死 → 冻结：零上游拨号且**不标** upstream_error（避免误标凭据失效）
	require.Nil(t, resp.Items[2].Upstream, "失效账号 → null 快照")
	require.Nil(t, resp.Items[2].UpstreamError, "规则判死 → 不标 upstream_error")
	require.Equal(t, 0, snap.calls[3], "失效账号不得打上游额度端点")
}
