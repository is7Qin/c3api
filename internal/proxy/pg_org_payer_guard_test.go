// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package proxy

// pg_org_payer_guard_test.go guardPipeline 的组织拒付/免费放行**接线**真库验收
// （spec §13-P3 明写；P3 对抗复验缺测 §十-3）。
//
// 用**真库快照**（repository → billing.Balances 两域装载）+ **真 guardPipeline**：
//   - kill switch：org disabled + 成员已开组织余额 + fallback_personal=false + 有个人余额
//     ⇒ 402 "organization balance unavailable"，**不写 usage 行、个人余额不动**；
//   - 免费优先：同一组织不可用 + 有效倍率 0 ⇒ 200 放行，在途调价后仍按免费落账。
//
// 两格都是「资金语义在 HTTP 面上的唯一可观测点」，纯函数矩阵无法替代。

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"entgo.io/ent/dialect"
	entsql "entgo.io/ent/dialect/sql"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/api"
	"github.com/is7qin/c3api/internal/billing"
	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/internal/repository"
	"github.com/is7qin/c3api/internal/testsupport/pgtest"
	"github.com/is7qin/c3api/internal/usage"
)

// orgGuardFixture 组织拒付接线夹具：真库 + 真 Balances + 真 Auth + 真门禁。
type orgGuardFixture struct {
	p      *Proxy
	pool   *pgxpool.Pool
	repos  *repository.Repository
	userID int64
	orgID  int64
	group  *domain.Group
}

// newOrgGuardFixture 建「用户 = 组织 owner/member，组织已 disabled，成员已开组织余额
// 但 fallback_personal=false」的真库现场；group 用于控制有效倍率（免费格）。
func newOrgGuardFixture(t *testing.T, freeMultiplier bool) orgGuardFixture {
	t.Helper()
	dsn := pgtest.Clone(t)
	ctx := context.Background()
	pool := pgtest.OpenPool(t, dsn)
	db := stdlib.OpenDBFromPool(pool)
	t.Cleanup(func() { _ = db.Close() })
	repos, err := repository.New(entsql.OpenDB(dialect.Postgres, db), false)
	require.NoError(t, err)

	user, err := repos.CreateUser(ctx, &domain.User{
		Email: "guard-org@example.com", PasswordHash: "x",
		Role: domain.RoleUser, Status: domain.UserStatusActive, Balance: 5000,
	})
	require.NoError(t, err)
	org, err := repos.CreateOrganization(ctx, "guard-org", user.ID)
	require.NoError(t, err)
	_, err = repos.ReplaceOrgMembers(ctx, org.ID, user.ID, []int64{user.ID})
	require.NoError(t, err)

	// 成员资金事实：已选择组织付款、**不**回落个人（资金域装载源）。
	use, noFallback := true, false
	require.NoError(t, repos.WithTx(ctx, func(tx repository.TxStore) error {
		if err := tx.LockOrganization(ctx, org.ID); err != nil {
			return err
		}
		_, err := tx.UpdateOrgMemberFunds(ctx, &domain.OrgMemberFundPatch{
			OrgID: org.ID, UserID: user.ID,
			UseOrgBalance: &use, FallbackPersonal: &noFallback,
		})
		return err
	}))
	// kill switch：组织置 disabled（政策域单一产出方）。
	disabled := domain.OrgStatusDisabled
	_, err = repos.Orgs.PatchOrganization(ctx, org.ID, nil, &disabled)
	require.NoError(t, err)

	// 分组基座：freeMultiplier=false ⇒ 该组默认倍率 ×1（非免费格：402 必须生效）；
	// true ⇒ 该用户在该组的 assignment 倍率 0（免费格：K3 放行）。
	g, err := repos.Groups.CreateGroup(ctx, &domain.Group{
		Name: "guard-org", Visibility: domain.GroupVisibilityPublic, PriceMultiplier: 10000,
	})
	require.NoError(t, err)
	require.NoError(t, repos.GrantGroup(ctx, g.ID, user.ID))
	if freeMultiplier {
		require.NoError(t, repos.SetAssignmentMultiplier(ctx, g.ID, user.ID, new(0)))
	}

	// 真库两域装载（政策域 = orgActive；资金域 = 开关/钱包）。
	bal := billing.NewBalances(repos, nil)
	require.NoError(t, bal.Reload(ctx))
	require.NoError(t, bal.ReloadMultipliers(ctx), "政策域（含 OrgActive）")
	require.NoError(t, bal.ReloadOrgFunds(ctx), "资金域（开关/额度/钱包）")

	// 预检自证：真快照上的决议必须是「必须组织但不可用」。
	payerID, payerOK := bal.ResolvePayer(user.ID)
	require.Zero(t, payerID)
	require.False(t, payerOK, "disabled + fallback=false ⇒ (0,false)：guardPipeline 必须据此 402")

	meta := activeKey(1, user.ID, g.ID)
	meta.UserMaxConc = 10
	auth := NewAuth(noopKeyLoader{keys: map[string]domain.KeyMeta{"ck-1": meta}}, noopUserLoader{}, nil, nil, true)
	require.NoError(t, auth.Reload(ctx))
	rec := usage.New(usage.UsageConfig{
		BatchSize: 100, FlushInterval: time.Hour, QuotaFlushInterval: time.Hour,
	}, repos.Usages, nil)
	cfg := Config{
		MaxBodySize: 1 << 20, FailoverAttempts: 2,
		UpstreamTimeout: 5 * time.Second, UpstreamStreamTimeout: 30 * time.Second,
		BillingCapture: true, UsageCapture: true,
	}
	p := New(cfg, nil, rec, nil, auth, nil, &BillingHooks{Balances: bal}, nil, Deps{})
	return orgGuardFixture{p: p, pool: pool, repos: repos, userID: user.ID, orgID: org.ID, group: g}
}

// guard 单次真 guardPipeline（Authorization: Bearer ck-1）。
func (f orgGuardFixture) guard(t *testing.T, format domain.RequestFormat) (int, string, *reqMeta, context.Context, bool) {
	t.Helper()
	w := httptest.NewRecorder()
	path := "/v1/chat/completions"
	if format == domain.FormatOpenAISearch {
		path = "/v1/alpha/search"
	}
	req := httptest.NewRequest(http.MethodPost, path, nil)
	req.Header.Set("Authorization", "Bearer ck-1")
	ctx, rm, level, ok := f.p.guardPipeline(w, req, format, "r", time.Now(), format != domain.FormatOpenAISearch)
	if ok {
		t.Cleanup(func() {
			f.p.auth.Release(rm.meta, level)
			f.p.inflight.Add(-1)
		})
	}
	return w.Code, w.Body.String(), rm, ctx, ok
}

// TestPGGuardPipelineOrgPayer402 组织拒付 ⇒ 402（不静默走个人付款）。
func TestPGGuardPipelineOrgPayer402(t *testing.T) {
	f := newOrgGuardFixture(t, false)
	ctx := context.Background()

	code, body, _, _, ok := f.guard(t, domain.FormatOpenAIChat)
	require.False(t, ok, "组织不可用必须拒绝（M21 变异：payerOK && … 会让这里 ok=true）")
	require.Equal(t, http.StatusPaymentRequired, code, "body=%s", body)
	require.Contains(t, body, "organization balance unavailable",
		"拒绝文案必须是组织不可用（不是余额不足/其他 402）")

	// 不得静默扣个人 / 不得写 usage 行：个人余额（5000）快照与库内行都不动、零 usage 行。
	balance, haveBal := f.p.bill.Balances.BalanceOf(f.userID)
	require.True(t, haveBal, "快照里该用户余额存在（真库装载了 users.balance）")
	require.Equal(t, int64(5000), balance, "组织拒付不得触碰个人余额快照")
	u, err := f.repos.GetUser(ctx, f.userID)
	require.NoError(t, err)
	require.Equal(t, int64(5000), u.Balance, "组织拒付不得扣个人余额（S-N2 事故形态）")
	require.NoError(t, f.p.rec.Close(ctx))
	var usageRows int
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT COUNT(*) FROM usage_logs`).Scan(&usageRows))
	require.Zero(t, usageRows, "组织拒付的 402 不得产生 usage 行（没有任何扣费面动作）")
}

// TestPGGuardPipelineOrgPayerFreeMultiplier200 免费优先（K3）：
// 组织不可用 + 该用户在该组有效倍率 0 ⇒ 200 放行（payer 照常按组织不可用盖章）。
func TestPGGuardPipelineOrgPayerFreeMultiplier200(t *testing.T) {
	for _, c := range []struct {
		format domain.RequestFormat
		model  string
		usage  usageTuple
	}{
		{domain.FormatOpenAIChat, "gpt-4o", usageTuple{it: 123}},
		{domain.FormatOpenAISearch, domain.CodexSearchModel, usageTuple{calls: 1}},
	} {
		t.Run(string(c.format), func(t *testing.T) {
			f := newOrgGuardFixture(t, true)
			// 先自证夹具：该用户在该组的有效倍率就是 0（免费）。
			require.Zero(t, f.p.bill.Balances.EffectiveMultiplier(f.userID, f.group.ID),
				"夹具：该用户在该组的有效倍率必须是 0（免费）")

			code, body, rm, ingress, ok := f.guard(t, c.format)
			require.True(t, ok, "倍率 0 ⇒ 免费放行（K3：无视组织拒付；code=%d body=%s）", code, body)
			require.Equal(t, http.StatusOK, code, "未写出错误 ⇒ 默认 200（body=%s）", body)
			require.NotNil(t, rm)
			require.Zero(t, rm.payerID, "组织不可用 ⇒ payerID=0（免费行不归属不可用的组织）")

			// 准入后倍率变为 ×1：收尾仍记实际消耗，但不能把组织拒付变成个人付款。
			ctx, p := t.Context(), f.p
			_, allowed := p.bill.Balances.ResolvePayer(f.userID)
			require.False(t, allowed)
			require.NoError(t, f.repos.SetAssignmentMultiplier(ctx, f.group.ID, f.userID, new(10000)))
			require.NoError(t, p.bill.Balances.ReloadMultipliers(ctx))
			require.Equal(t, 10000, p.bill.Balances.EffectiveMultiplier(f.userID, f.group.ID))
			p.bill.Resolver = fixedToolPrices{
				"gpt-4o":                {Mode: domain.PriceModeToken, InputPerM: new(int64(1_000_000))},
				domain.CodexSearchModel: {Mode: domain.PriceModeCall, PricePerCall: new(int64(123))},
			}
			row := logWithCtx(ingress, p.buildLog("r", f.group.ID, 0, c.model, "", c.format,
				http.StatusOK, domain.ErrNone, c.usage, time.Now()))
			p.recordAttemptLog(ingress, time.Time{}, &api.Selection{}, row)
			require.NoError(t, p.rec.Close(ctx))
			_, err := f.repos.SettleBalanceBatch(ctx, 100, 1, 0)
			require.NoError(t, err)
			u, err := f.repos.GetUser(ctx, f.userID)
			require.NoError(t, err)
			require.Equal(t, int64(123), row.RawCost)
			require.Zero(t, row.Cost, "个人余额=%d", u.Balance)
			require.Equal(t, int64(5000), u.Balance)
			var raw, cost int64
			require.NoError(t, f.pool.QueryRow(ctx, `SELECT raw_cost, cost FROM usage_logs WHERE request_id=$1`, row.RequestID).Scan(&raw, &cost))
			require.Equal(t, row.RawCost, raw)
			require.Equal(t, row.Cost, cost)
		})
	}
}
