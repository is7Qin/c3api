// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package repository_test

// probe_rule_fixture_test.go 是探测规则测试的**夹具写面**。
//
// 为什么不复用账号业务动词（PatchAccount / UpdateAccountsBatch）改 supplier_user_id
// 与 identity_revision：那两个字段的写入各有围栏（K 只在身份**值**变化时推进、
// supplier_user_id 根本不在 patch 面里），为了造一个测试前提去满足它们的业务规则，
// 会让测试失败时的原因变得含混。夹具用裸 SQL 直写这几列，被测面（DueAndMissing 的
// owner / K 谓词）因此是唯一变量。

import (
	"context"
	"testing"

	entsql "entgo.io/ent/dialect/sql"
	"entgo.io/ent/dialect"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/repository"
	"github.com/is7qin/c3api/internal/testsupport/pgtest"
)

// probeRuleFixturePool 打开一条直连池写夹具（与被测仓库是否带池无关；pgtest.Clone
// 按测试幂等，因此它和 newPGRepos 指向同一个库）。
func probeRuleFixturePool(t *testing.T) *pgxpool.Pool {
	t.Helper()
	return pgtest.OpenPool(t, pgtest.Clone(t))
}

// hardDeleteAccount 硬删账号（模拟数据清理），让 ON DELETE CASCADE 生效。
//
// 软删（deleted_at）不触发外键，因此不能用它验证级联。account_exts 对 accounts 是
// NO ACTION（会挡住硬删），先删它——生产里账号删除走软删，这里只是为了让 CASCADE
// 的用例能落地。
func hardDeleteAccount(t *testing.T, accountID int64) {
	t.Helper()
	pool := probeRuleFixturePool(t)
	ctx := context.Background()
	_, err := pool.Exec(ctx, `DELETE FROM public.account_exts WHERE account_id = $1`, accountID)
	require.NoError(t, err)
	_, err = pool.Exec(ctx, `DELETE FROM public.accounts WHERE id = $1`, accountID)
	require.NoError(t, err)
}

// setAccountSupplier 直写 accounts.supplier_user_id（owner 谓词的夹具）。
func setAccountSupplier(t *testing.T, accountID, supplierUID int64) {
	t.Helper()
	pool := probeRuleFixturePool(t)
	_, err := pool.Exec(context.Background(),
		`UPDATE public.accounts SET supplier_user_id = $2 WHERE id = $1`, accountID, supplierUID)
	require.NoError(t, err)
}

// setAccountIdentityRevision 直写 accounts.identity_revision（K 的夹具）。
func setAccountIdentityRevision(t *testing.T, accountID, revision int64) {
	t.Helper()
	pool := probeRuleFixturePool(t)
	_, err := pool.Exec(context.Background(),
		`UPDATE public.accounts SET identity_revision = $2 WHERE id = $1`, accountID, revision)
	require.NoError(t, err)
}

// newProbeStateRepoOn 在一个**独立的**池上构造 ProbeRuleStateRepo（模拟另一个实例）。
//
// 必须是独立池：pg_try_advisory_lock 是**会话级**的，同一池内的第二次 Acquire 可能
// 拿到同一会话（池复用）从而「自己和自己不互斥」，那会让 C4 的门禁假绿。
func newProbeStateRepoOn(t *testing.T, dsn string) *repository.ProbeRuleStateRepo {
	t.Helper()
	pool := pgtest.OpenPool(t, dsn)
	db := stdlib.OpenDBFromPool(pool)
	t.Cleanup(func() { _ = db.Close() })
	repos, err := repository.NewWithPG(context.Background(), entsql.OpenDB(dialect.Postgres, db), false, pool)
	require.NoError(t, err)
	return repos.ProbeRuleStates
}
