// SPDX-License-Identifier: AGPL-3.0-or-later
package repository_test

// pg_failure_epoch_test.go 是失效判决代际 E（failure_epoch）的验收面
// （spec 2026-11-28-failure-epoch-fence §6：V1a/V1b/V2/V3/V4/V5/V6/V7/V8/V9/V10/V11/V12）。
//
// 全部真 PG（走 testsupport/pgtest 的唯一开关），**不用 fakestore**：假存储会把围栏判据实现第二遍，
// 而本单修的就是"围栏判据本身不成立"，替身只会把同一处错误再写一遍然后全绿（V6 的注释
// 已经把这条代价写明）。
//
// 断言纪律：
//   - 每个用例自己建账号（`newPGRepos` 按测试 clone），不共享状态；
//   - 不做 `time.Sleep`、不用 `Eventually`：本组的每一步都是**确定性交错**（顺序调用
//     即可复现），轮询只会掩盖违序；
//   - 数值断言用**绝对值**（`== +1`、`== 1`），不写"变大了"——1→2 与 1→1 必须可分；
//   - 涉及来源的用例**显式指定** `domain.FailureSourceSDK` / `domain.FailureSourceRule`，
//     不依赖默认值（否则 source 维在变异下没有证据）。

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/internal/repository"
)

// epochAccount 建一个干净账号并返回它的初始代际三元组（C, K, E）。
//
// 用 `seedPGTemplate` + `CreateAccount` 走**生产创建面**，故初值来自真实默认
// （C=1 / K=1 / E=1 列默认），而不是测试自己钉的常数。
func epochAccount(t *testing.T, name string) (*repository.Repository, *domain.Account) {
	t.Helper()
	repos := newPGRepos(t)
	tpl := seedPGTemplate(t, repos)
	acc, err := repos.Accounts.CreateAccount(context.Background(), &domain.Account{
		Name: name, TemplateID: tpl.ID, UpstreamKey: "sk-epoch", MaxConcurrency: 8, Enabled: true,
	})
	require.NoError(t, err)
	return repos, acc
}

// reread 读回账号行（失败即终止：后续断言都以它为事实来源）。
func reread(t *testing.T, repos *repository.Repository, id int64) *domain.Account {
	t.Helper()
	got, err := repos.Accounts.GetAccount(context.Background(), id)
	require.NoError(t, err)
	return got
}

var epochT0 = time.Date(2026, 11, 28, 0, 0, 0, 0, time.UTC)

// ---------------------------------------------------------------------------
// V1a / V1b：本单修的 bug —— recover 之后到达的旧判决
// ---------------------------------------------------------------------------

// TestPGFailureEpochStaleAfterRecover 是 V1a + V1b 的**同一个交错**的两次判决。
//
// 交错（spec §1.1 的确定性复现）：
//
//	t0 事件在 Prepare 时冻结 (K=1, E=1)
//	t1 FailAccountCAS(K=1, E=1) 成功 → failed_at 置位、C+1、E 1→2
//	t2 RecoverAccountCAS(C=2) 成功 → failed_at 清空、C+1、E 2→3   ← 接口 200
//	t3 另一条在途判决（仍带 t0 的 K=1, E=1）到达 FailAccountCAS
//
// t3 的判决必须被判 **stale**、且 failed_at 保持 NULL。旧实现只用 (K, failed_at IS NULL)
// 两个条件：recover 不倒推 K、又清空了 failed_at ⇒ 两个条件都成立 ⇒ 旧判决**被接受**，
// recover 被静默撤销（V1a 的"错误行为存在"）。
//
// V1a 在 BASE 上的取证不走本文件（它要在"只加参数不改 guard"的版本上跑）：本用例断言的是
// V1b 的正向行为，同时把 V1a 的错误行为**逐字段写死**为"不得发生"——两处一起保证
// "红的是行为、不是编译"。
func TestPGFailureEpochStaleAfterRecover(t *testing.T) {
	repos, acc := epochAccount(t, "epoch-v1")
	ctx := context.Background()
	require.Equal(t, int64(1), acc.FailureEpoch, "V5 初值：failure_epoch 必须 == 1")

	// t0：事件冻结的判决身份 = (K, E)
	frozenK, frozenE := acc.IdentityRevision, acc.FailureEpoch

	// t1：第一次判决落地
	require.NoError(t, repos.Accounts.FailAccountCAS(ctx, acc.ID, frozenK, frozenE,
		domain.FailureSourceSDK, epochT0, "token revoked"))
	failed := reread(t, repos, acc.ID)
	require.NotNil(t, failed.FailedAt, "t1：判决必须落库")
	require.Equal(t, frozenE+1, failed.FailureEpoch, "t1：E 绝对差必须 == +1")

	// t2：管理员恢复成功（C 是它的 CAS 令牌）
	require.NoError(t, repos.Accounts.RecoverAccountCAS(ctx, acc.ID, failed.LifecycleRevision))
	recovered := reread(t, repos, acc.ID)
	require.Nil(t, recovered.FailedAt, "t2：recover 必须清空 failed_at")
	require.Equal(t, failed.FailureEpoch+1, recovered.FailureEpoch, "t2：recover 必须推进 E")
	require.Equal(t, frozenK, recovered.IdentityRevision, "recover 不改 K（这正是旧围栏失效的原因）")
	cAfterRecover := recovered.LifecycleRevision

	// t3：t0 的在途判决到达——必须 stale
	err := repos.Accounts.FailAccountCAS(ctx, acc.ID, frozenK, frozenE,
		domain.FailureSourceSDK, epochT0.Add(time.Minute), "token revoked")
	require.ErrorIs(t, err, repository.ErrStaleIdentityRevision,
		"recover 之后到达的旧判决必须判 stale（V1b）；被接受 = recover 被静默撤销（V1a 的 bug）")

	final := reread(t, repos, acc.ID)
	require.Nil(t, final.FailedAt, "V1b：stale 判决不得写回 failed_at")
	require.Nil(t, final.FailureSource, "stale 判决不得写 failure_source")
	require.Equal(t, recovered.FailureEpoch, final.FailureEpoch, "V8：stale 是纯 no-op，E 不得回退")
	require.Equal(t, cAfterRecover, final.LifecycleRevision, "stale 判决不得推进 C")
}

// ---------------------------------------------------------------------------
// V2 / V12：幂等 —— 同 K 同 E 的重复上报
// ---------------------------------------------------------------------------

// TestPGFailureEpochIdempotentSameSource 是 V2 + V12：**同 K 同 E 同来源**的重复上报判
// **幂等**（nil，不是 stale），且不改写任何字段。
//
// 两次都显式用 `domain.FailureSourceSDK`：source 是幂等判据的第四维，不显式指定就让
// 这一维在变异下失去证据（V10 是同一维度的反方向：换来源必须 staled）。
func TestPGFailureEpochIdempotentSameSource(t *testing.T) {
	repos, acc := epochAccount(t, "epoch-v2")
	ctx := context.Background()

	first := epochT0
	require.NoError(t, repos.Accounts.FailAccountCAS(ctx, acc.ID, acc.IdentityRevision, acc.FailureEpoch,
		domain.FailureSourceSDK, first, "first reason"))
	got := reread(t, repos, acc.ID)
	require.NotNil(t, got.FailedAt)
	cAfterFirst, eAfterFirst := got.LifecycleRevision, got.FailureEpoch

	// 第二次：同 (K, E, source) —— 冻结的是**同一条判决的两个载体**，故 E 仍是首写前那一格。
	second := first.Add(time.Hour)
	require.NoError(t, repos.Accounts.FailAccountCAS(ctx, acc.ID, acc.IdentityRevision, acc.FailureEpoch,
		domain.FailureSourceSDK, second, "second reason"),
		"V12：同 K 同 E 同来源的重复上报必须判幂等（nil），不是 stale")

	got2 := reread(t, repos, acc.ID)
	require.True(t, got2.FailedAt.Equal(first), "V2：failed_at 保持首次（幂等不改写）")
	require.Equal(t, cAfterFirst, got2.LifecycleRevision, "V2：幂等 no-op 不推 C")
	require.Equal(t, eAfterFirst, got2.FailureEpoch, "V2：幂等 no-op 不推 E")
	require.Equal(t, "first reason", *got2.LastError, "V2：last_error 保持首次")
	require.Equal(t, domain.FailureSourceSDK, *got2.FailureSource)
}

// ---------------------------------------------------------------------------
// V3：配置写入推进 C 而 E 不动 ⇒ 在途判决仍然有效
// ---------------------------------------------------------------------------

// TestPGFailureEpochSurvivesConfigWrite 是 V3：**证伪"用 C 作判决围栏"**。
//
// C（lifecycle_revision）每次成功写入都无条件 +1，管理员改个倍率就推进它；若拿 C 当
// 新鲜度判据，这条在途判决会被误判陈旧 ⇒ **该失效却没失效**（坏凭据继续被调度，比误判
// 更危险）。本用例因此**显式插一次 PATCH**（改 `UpstreamCostMultiplierBp`）推进 C，
// 断言 C 确实变了、E 没变，然后同一条判决仍然落库成功。
func TestPGFailureEpochSurvivesConfigWrite(t *testing.T) {
	repos, acc := epochAccount(t, "epoch-v3")
	ctx := context.Background()

	// 在途判决在配置写入**之前**冻结 (K, E)。
	frozenK, frozenE := acc.IdentityRevision, acc.FailureEpoch
	cBefore := acc.LifecycleRevision

	// 显式 PATCH：非身份类配置字段 ⇒ 无条件推进 C，不动 K、不动 E。
	bp := 25000
	_, err := repos.Accounts.UpdateAccountsBatch(ctx, []int64{acc.ID}, repository.AccountPatch{UpstreamCostMultiplierBp: &bp})
	require.NoError(t, err)
	patched := reread(t, repos, acc.ID)
	require.Equal(t, cBefore+1, patched.LifecycleRevision, "V3 前提：配置写入必须推进 C")
	require.Equal(t, frozenK, patched.IdentityRevision, "V3 前提：配置写入不动 K")
	require.Equal(t, frozenE, patched.FailureEpoch, "V3 前提：配置写入不动 E")

	// 在途判决仍然有效：C 变了不是它的事。
	require.NoError(t, repos.Accounts.FailAccountCAS(ctx, acc.ID, frozenK, frozenE,
		domain.FailureSourceSDK, epochT0, "still valid after a config write"),
		"V3：配置写入推进 C 不得作废在途判决（用 C 作围栏会误判陈旧 ⇒ 该失效没失效）")

	got := reread(t, repos, acc.ID)
	require.NotNil(t, got.FailedAt, "V3：判决必须落库")
	require.Equal(t, frozenE+1, got.FailureEpoch, "V3：E 绝对差 == +1")
}

// ---------------------------------------------------------------------------
// V4：K 推进后旧判决 stale（既有语义不变）
// ---------------------------------------------------------------------------

// TestPGFailureEpochStaleIdentityStillFences 是 V4：K 维围栏原样保留。
//
// **必须直调 `FailAccountCAS`**，不经 `HandleFailure`：后者的 `acct.IdentityRevision !=
// expectedRev` 预检（failure.go:230）会先把陈旧判决吞掉，那样测到的是预检而不是 CAS 的
// guard。
func TestPGFailureEpochStaleIdentityStillFences(t *testing.T) {
	repos, acc := epochAccount(t, "epoch-v4")
	ctx := context.Background()
	frozenK, frozenE := acc.IdentityRevision, acc.FailureEpoch

	// 身份写入（upstream_key 是身份类字段）⇒ K+1，C 无条件 +1，E 不动。
	newKey := "sk-rotated"
	_, err := repos.Accounts.UpdateAccountsBatch(ctx, []int64{acc.ID}, repository.AccountPatch{UpstreamKey: &newKey})
	require.NoError(t, err)
	rotated := reread(t, repos, acc.ID)
	require.Equal(t, frozenK+1, rotated.IdentityRevision, "V4 前提：身份写入推进 K")
	require.Equal(t, frozenE, rotated.FailureEpoch, "V4 前提：身份写入不动 E")

	err = repos.Accounts.FailAccountCAS(ctx, acc.ID, frozenK, frozenE, domain.FailureSourceRule, epochT0, "old verdict")
	require.ErrorIs(t, err, repository.ErrStaleIdentityRevision, "V4：K 推进后旧判决 stale（既有语义不变）")

	got := reread(t, repos, acc.ID)
	require.Nil(t, got.FailedAt, "stale 判决不得落库")
	require.Equal(t, frozenE, got.FailureEpoch, "stale 是纯 no-op")
}

// ---------------------------------------------------------------------------
// V5：E 的推进是**绝对差 +1**（三个写面各自闭环）
// ---------------------------------------------------------------------------

// TestPGFailureEpochAdvancesByExactlyOne 是 V5：初值 == 1；`FailAccountCAS` 成功后
// **绝对差 == +1**；`RecoverAccountCAS` 成功后同样 **== +1**。
//
// 为什么必须断言绝对值：`1 → 2` 与 `1 → 1`（漏推进）以及 `1 → 3`（重复推进/写入路径
// 被调两次）在"变大了"这个判据下都绿。E 是判决序号，多一格就会让幂等判据（回读
// `E == expectedEpoch+1`）把"落在我后面那一格的判决"误认成自己。
func TestPGFailureEpochAdvancesByExactlyOne(t *testing.T) {
	repos, acc := epochAccount(t, "epoch-v5")
	ctx := context.Background()
	require.Equal(t, int64(1), acc.FailureEpoch, "V5：初值必须 == 1（列默认）")

	e0 := acc.FailureEpoch
	require.NoError(t, repos.Accounts.FailAccountCAS(ctx, acc.ID, acc.IdentityRevision, e0,
		domain.FailureSourceSDK, epochT0, "boom"))
	e1 := reread(t, repos, acc.ID).FailureEpoch
	require.Equal(t, e0+1, e1, "V5：FailAccountCAS 成功后 E 绝对差必须 == +1")

	cur := reread(t, repos, acc.ID)
	require.NoError(t, repos.Accounts.RecoverAccountCAS(ctx, acc.ID, cur.LifecycleRevision))
	e2 := reread(t, repos, acc.ID).FailureEpoch
	require.Equal(t, e1+1, e2, "V5：RecoverAccountCAS 成功后 E 绝对差必须 == +1")
}

// ---------------------------------------------------------------------------
// V6：端到端（recover → 旧事件 → 账号仍可选）
// ---------------------------------------------------------------------------

// TestPGFailureEpochEndToEndRecoverThenOldEvent 是 V6：真实交错走**真实仓储**
// （`repository_test` 直测 CAS，不经 proxy），断言最终状态是"账号可用"。
//
// 不用 fakestore：替身会把围栏判据实现第二遍，bug 会在替身里被"正确地"复现不了。
// "账号可选"在本层的事实 = `failed_at IS NULL`（调度器按它置运行时 disabled，见
// `runtimeStatusFor`），故断言它而非内存状态。
func TestPGFailureEpochEndToEndRecoverThenOldEvent(t *testing.T) {
	repos, acc := epochAccount(t, "epoch-v6")
	ctx := context.Background()

	frozenK, frozenE := acc.IdentityRevision, acc.FailureEpoch

	// 1) 判决落地
	require.NoError(t, repos.Accounts.FailAccountCAS(ctx, acc.ID, frozenK, frozenE,
		domain.FailureSourceSDK, epochT0, "revoked"))
	require.NotNil(t, reread(t, repos, acc.ID).FailedAt)

	// 2) 管理员恢复（接口 200 的那一步）
	mid := reread(t, repos, acc.ID)
	require.NoError(t, repos.Accounts.RecoverAccountCAS(ctx, acc.ID, mid.LifecycleRevision))
	require.Nil(t, reread(t, repos, acc.ID).FailedAt)

	// 3) 旧事件到达：必须不生效
	err := repos.Accounts.FailAccountCAS(ctx, acc.ID, frozenK, frozenE,
		domain.FailureSourceSDK, epochT0.Add(time.Second), "revoked")
	require.ErrorIs(t, err, repository.ErrStaleIdentityRevision)

	// 4) 终态：账号可选
	final := reread(t, repos, acc.ID)
	require.Nil(t, final.FailedAt, "V6：recover 之后旧事件不得把账号重新摘除")
	require.Nil(t, final.FailureSource)
	require.True(t, final.Enabled, "V6：账号必须仍可选（enabled 未被触碰）")
}

// ---------------------------------------------------------------------------
// V8：stale 是**纯 no-op** —— 不写任何字段
// ---------------------------------------------------------------------------

// TestPGFailureEpochStaleIsPureNoop 是 V8（由评审反例逼出）：先让 B 判决落地，再送
// 一条陈旧 A 事件，断言 B 的 failed_at / last_error / failure_source / E 原样。
//
// 判 stale 时"顺手写点什么"（哪怕只是推进 E）会让幂等判据的序号语义崩掉：下一条同格
// 判决的回读 `E == expectedEpoch+1` 会失配 ⇒ 真正落过的那条被当成 stale。
func TestPGFailureEpochStaleIsPureNoop(t *testing.T) {
	repos, acc := epochAccount(t, "epoch-v8")
	ctx := context.Background()

	// A 冻结在 (K, E)，但**不落库**（模拟在途）。
	frozenK, frozenE := acc.IdentityRevision, acc.FailureEpoch

	// B 先落：同 K、同 E、不同来源 ⇒ B 赢得 guard。
	bAt := epochT0.Add(time.Minute)
	require.NoError(t, repos.Accounts.FailAccountCAS(ctx, acc.ID, frozenK, frozenE,
		domain.FailureSourceSDK, bAt, "B reason"))
	winner := reread(t, repos, acc.ID)
	require.NotNil(t, winner.FailedAt)

	// A 后到（同一格 E）：E 已被 B 推过 ⇒ A must be stale...
	err := repos.Accounts.FailAccountCAS(ctx, acc.ID, frozenK, frozenE,
		domain.FailureSourceRule, epochT0, "A reason")
	require.ErrorIs(t, err, repository.ErrStaleIdentityRevision, "V8：同一格已被 B 落过，A 必须 stale")

	// ...且 A 什么都不能改。
	final := reread(t, repos, acc.ID)
	require.True(t, final.FailedAt.Equal(bAt), "V8：failed_at 必须仍是 B 的")
	require.Equal(t, "B reason", *final.LastError, "V8：last_error 必须仍是 B 的")
	require.Equal(t, domain.FailureSourceSDK, *final.FailureSource, "V8：failure_source 必须仍是 B 的")
	require.Equal(t, winner.FailureEpoch, final.FailureEpoch, "V8：E 不得被 stale 判决推进/回退")
	require.Equal(t, winner.LifecycleRevision, final.LifecycleRevision, "V8：C 不得被推进")
}

// ---------------------------------------------------------------------------
// V10：评审 R2 交错 —— 跨来源不得互相顶替
// ---------------------------------------------------------------------------

// TestPGFailureEpochCrossSourceNotIdempotent 是 V10（评审 R2 的交错）：
//
//	t0 判决冻结 （K, E）
//	t1 B(source=SDK) 先落 → E+1
//	t2 A(source=RULE) 后到，**同一 expectedEpoch** ⇒ 必须 **stale**，
//	   且 failed_at / failure_source 仍是 B 的
//
// 不带 source 的判据会把 A 误判成幂等（回读 `failed_at != nil && K 同 && E == expected+1`
// 三条都成立）⇒ 返回 nil，"rule 判决成功了"是假事实。source 是判决身份的一部分
// （判决身份 = (账号, K, E)，来源区分同格的两条不同判决）。
func TestPGFailureEpochCrossSourceNotIdempotent(t *testing.T) {
	repos, acc := epochAccount(t, "epoch-v10")
	ctx := context.Background()

	frozenK, frozenE := acc.IdentityRevision, acc.FailureEpoch

	// B：SDK 来源先落（显式指定）。
	bAt := epochT0.Add(time.Minute)
	require.NoError(t, repos.Accounts.FailAccountCAS(ctx, acc.ID, frozenK, frozenE,
		domain.FailureSourceSDK, bAt, "sdk verdict"))
	winner := reread(t, repos, acc.ID)
	require.Equal(t, domain.FailureSourceSDK, *winner.FailureSource)

	// A：RULE 来源后到（显式指定），同一格 E。
	err := repos.Accounts.FailAccountCAS(ctx, acc.ID, frozenK, frozenE,
		domain.FailureSourceRule, epochT0, "rule verdict")
	require.ErrorIs(t, err, repository.ErrStaleIdentityRevision,
		"V10：跨来源不得互相顶替——不带 source 的判据会把 A 误判成幂等")

	final := reread(t, repos, acc.ID)
	require.True(t, final.FailedAt.Equal(bAt), "V10：failed_at 仍是 B 的")
	require.Equal(t, domain.FailureSourceSDK, *final.FailureSource, "V10：failure_source 仍是 B 的")
	require.Equal(t, "sdk verdict", *final.LastError, "V10：last_error 仍是 B 的")
	require.Equal(t, winner.FailureEpoch, final.FailureEpoch, "V10：E 不变")
}

// ---------------------------------------------------------------------------
// V11：CreateAccount 后 failure_epoch == 1
// ---------------------------------------------------------------------------

// TestPGCreateAccountFailureEpochDefaultsToOne 是 V11：新行的 E 初值由**列默认**给出
// （`CreateAccount` 只在入参非 0 时显式 Set），必须钉住——否则"初值 == 1"只是巧合。
func TestPGCreateAccountFailureEpochDefaultsToOne(t *testing.T) {
	repos, acc := epochAccount(t, "epoch-v11")
	require.Equal(t, int64(1), acc.FailureEpoch, "V11：CreateAccount 返回体 E == 1")
	require.Equal(t, int64(1), reread(t, repos, acc.ID).FailureEpoch, "V11：读回 E == 1（列默认生效）")
}

// ---------------------------------------------------------------------------
// 闭环不变量：凡能让 failed_at 变化的写面都推进 E
// ---------------------------------------------------------------------------

// TestPGSetAccountFailedAdvancesEpoch 钉住 §4.1 表的第三行：`SetAccountFailed`（降级
// 装配的唯一持久化出口）**推进 E、不加 guard**。
//
// 不加 guard 是它的语义（无围栏能力）；**必须推进**是闭环不变量——漏掉它会让
// failed_at 与 E 失配，下一次判据的回读 `E == expectedEpoch+1` 就指向错误的一格。
func TestPGSetAccountFailedAdvancesEpoch(t *testing.T) {
	repos, acc := epochAccount(t, "epoch-setfailed")
	ctx := context.Background()
	e0 := acc.FailureEpoch

	require.NoError(t, repos.Accounts.SetAccountFailed(ctx, acc.ID, epochT0, "degraded path"))
	got := reread(t, repos, acc.ID)
	require.NotNil(t, got.FailedAt)
	require.Equal(t, e0+1, got.FailureEpoch, "SetAccountFailed 成功后 E 绝对差必须 == +1")

	// 幂等：已失效的行不重复推进 E（failed_at IS NULL 守卫）。
	require.NoError(t, repos.Accounts.SetAccountFailed(ctx, acc.ID, epochT0.Add(time.Hour), "again"))
	require.Equal(t, e0+1, reread(t, repos, acc.ID).FailureEpoch, "重复调用不推 E（0 行守卫）")
}

// TestPGFailMissingAccountIsStale 是边界：缺行时回读不到 ⇒ 保守按 stale 处理（E 判据
// 不把"读不到"当成"幂等"）。
func TestPGFailMissingAccountIsStale(t *testing.T) {
	repos, _ := epochAccount(t, "epoch-missing")
	err := repos.Accounts.FailAccountCAS(context.Background(), 999999, 1, 1,
		domain.FailureSourceSDK, epochT0, "no such account")
	require.Error(t, err)
	require.True(t, errors.Is(err, repository.ErrStaleIdentityRevision), "缺行必须 stale，不得误判幂等")
}

// TestPGFailureEpochCrossHopSameSourceIsStale 填补评审 M3 空洞：**同来源跨格**。
//
// 为什么需要它：其余用例里两条竞争判决都来自不同来源，回读判据的 `source` 一项
// 先兜住了它们；把 `FailureEpoch == expectedEpoch+1` 删掉（变异 M3）仍然全绿——
// E 这一维在**同来源跨格**场景之前没有独立证据。
//
// 构造（必须让 failed_at 最终**非空**，否则回读第一项就先挡住了）：
//
//	t0    A(sdk) 冻结 (K, E)
//	t1    B(sdk, 同来源) 落库   → E+1，failed_at 置位
//	t2    recover               → E+2，failed_at 清空
//	t3    C(sdk, 同来源) 落库   → E+3，failed_at 再次置位
//	t4    A 到达（expectedEpoch=E）
//
// t4 时 failed_at 非空、K 同、source 同 —— 唯一能拉开判据差别的就是 E：
// 带 E 判据 ⇒ E+3 != E+1 ⇒ stale（正确）；去掉 E 判据 ⇒ 三条全中 ⇒ 误判**幂等**，
// 把一次真实陈旧判决谎报成"已生效"。
func TestPGFailureEpochCrossHopSameSourceIsStale(t *testing.T) {
	repos, acc := epochAccount(t, "epoch-m3-gap")
	ctx := context.Background()
	frozenK, frozenE := acc.IdentityRevision, acc.FailureEpoch

	// t1: B 同来源落库 → E+1
	require.NoError(t, repos.Accounts.FailAccountCAS(ctx, acc.ID, frozenK, frozenE,
		domain.FailureSourceSDK, epochT0.Add(time.Minute), "B reason"))
	bVer := reread(t, repos, acc.ID)
	require.Equal(t, frozenE+1, bVer.FailureEpoch)

	// t2: recover → E+2，清空失效字段
	require.NoError(t, repos.Accounts.RecoverAccountCAS(ctx, acc.ID, bVer.LifecycleRevision))
	afterRecover := reread(t, repos, acc.ID)
	require.Nil(t, afterRecover.FailedAt)
	require.Equal(t, frozenE+2, afterRecover.FailureEpoch)

	// t3: C 同来源再次落库 → E+3，failed_at 重新置位
	require.NoError(t, repos.Accounts.FailAccountCAS(ctx, acc.ID, frozenK, afterRecover.FailureEpoch,
		domain.FailureSourceSDK, epochT0.Add(2*time.Minute), "C reason"))
	cVer := reread(t, repos, acc.ID)
	require.NotNil(t, cVer.FailedAt, "前提：t3 之后 failed_at 必须非空")
	require.Equal(t, frozenE+3, cVer.FailureEpoch, "前提：E 已跨越三格")

	// t4: A 的陈旧判决到达（同来源，expectedEpoch 仍是 frozenE）
	err := repos.Accounts.FailAccountCAS(ctx, acc.ID, frozenK, frozenE,
		domain.FailureSourceSDK, epochT0, "A reason")
	require.ErrorIs(t, err, repository.ErrStaleIdentityRevision,
		"同来源跨格必须 stale：去掉 E 判据会把 failed_at/K/source 三条都命中，"+
			"误判成功 no-op，把真实陈旧判决谎报成已生效")

	final := reread(t, repos, acc.ID)
	require.Equal(t, "C reason", *final.LastError, "陈旧判决不得改写 last_error")
	require.True(t, final.FailedAt.Equal(*cVer.FailedAt), "陈旧判决不得改写 failed_at")
	require.Equal(t, cVer.FailureEpoch, final.FailureEpoch, "陈旧判决不得推进 E")
}

// TestPGFailureEpochNotYetFailedIsStale 给回读判据里的 **`failed_at != nil`** 一项
// 独立证据（评审 R2 §二.1 / momus 第 1 条）。
//
// 为什么需要它：V13 只证明"E 是唯一区分项"——它让其余三项全都成立、只剩 E 能拉开
// 差别。于是 `failed_at != nil` 这一项**在 V13 里从未成为关键**，删掉它（变异 M8）
// V13 仍绿。本用例把关键项换成人：让 `failed_at` 成为**唯一**能拉开差别的那一项。
//
// 构造（关键是造出 `failure_source != nil` 而 `failed_at == nil` 的行）：
//
//	全仓库只有 CreateAccount 能落出这个形状——它 SetFailureSource 但**不** SetFailedAt。
//	其余两条写面都把两者绑在一起（FailAccountCAS 同时置、RecoverAccountCAS 同时清），
//	SetAccountFailed 只置 failed_at 不置 source。所以这是唯一可达的组合。
//
//	v0 CreateAccount(source=sdk, E=5)  → K=1, E=5, source=sdk, failed_at=NULL
//	v1 FailAccountCAS(K=1, E=4, source=sdk)  → guard E=4 ≠ 5 ⇒ 0 行
//
// v1 的回读四条件里：K ✓（1）、E ✓（4+1==5）、source ✓（sdk）——**只有 `failed_at`
// 不成立**（NULL）。带该条件 ⇒ stale（正确）；去掉（M8）⇒ 三条全中 ⇒ 误判**幂等**，
// 把一条从未落库的判决谎报成"已生效"，调用方于是认为该账号已判死而实际仍可选。
//
// E 用 5 而不是 0/1：expectedEpoch=0 会被 HandleFailure 的 fail-closed 拒绝（生产
// 不可达），而 5 是普通代际，"expected=4 而实际=5"正是最平常的陈旧事件形状。
func TestPGFailureEpochNotYetFailedIsStale(t *testing.T) {
	repos := newPGRepos(t)
	tpl := seedPGTemplate(t, repos)
	ctx := context.Background()

	src := domain.FailureSourceSDK
	created, err := repos.Accounts.CreateAccount(ctx, &domain.Account{
		Name: "epoch-v14", TemplateID: tpl.ID, UpstreamKey: "sk-epoch",
		MaxConcurrency: 8, Enabled: true,
		FailureSource: &src, FailureEpoch: 5,
	})
	require.NoError(t, err)
	require.Equal(t, int64(5), created.FailureEpoch, "前提：显式 E 必须落 5（不是列默认 1）")
	require.Nil(t, created.FailedAt, "前提：CreateAccount 只落 source，不落 failed_at")

	// v1：expectedEpoch = 4，实际 5 ⇒ guard 不成立 ⇒ 0 行。
	err = repos.Accounts.FailAccountCAS(ctx, created.ID, created.IdentityRevision, 4,
		domain.FailureSourceSDK, epochT0, "never landed")
	require.ErrorIs(t, err, repository.ErrStaleIdentityRevision,
		"未失效的账号收到陈旧判决必须 stale：回读四条件里 K/E/source 三项都成立，"+
			"唯一拦住它的是 failed_at != nil——去掉那一项会把它误判成幂等")

	// 纯 no-op：什么都没写。
	final := reread(t, repos, created.ID)
	require.Nil(t, final.FailedAt, "stale 判决不得写入 failed_at")
	require.Equal(t, int64(5), final.FailureEpoch, "stale 判决不得推进 E")
	require.Equal(t, created.IdentityRevision, final.IdentityRevision, "K 不变")
}

// TestPGSetAccountFailedIsOwnerScoped 是 R2 的安全回归：`SetAccountFailed` 是**写面**
// （写 failed_at / last_error / E），必须与同文件的 `FailAccountCAS`、
// `RecoverAccountCAS` 一样带 `accountOwnerPred`。
//
// 缺这一条时，注入供应商作用域的调用方只要知道 id 就能改写**别人**账号的失效状态
// ——那是跨租户写漏洞，而不是"少一层新鲜度检查"（本方法本来就不加 K/E guard，
// 那是它的降级语义；但作用域与围栏是两件事）。
//
// 判据用**回读**而不是返回值：本方法 0 行不报错（与"账号不存在"同款审计性语义），
// 所以"有没有被改写"只能看行。
func TestPGSetAccountFailedIsOwnerScoped(t *testing.T) {
	repos := newPGRepos(t)
	tpl := seedPGTemplate(t, repos)
	owner := seedSupplierUser(t, repos, "setfailed-owner@example.com")
	stranger := seedSupplierUser(t, repos, "setfailed-stranger@example.com")

	victim := seedOwnedAccount(t, repos, tpl.ID, owner.ID, "setfailed-victim")
	// 归属被钉在 owner 名下，且此刻未失效。
	require.Nil(t, victim.FailedAt)
	e0 := victim.FailureEpoch

	// 陌生供应商越域写：必须 0 行（不报错——审计性语义），且**不改任何字段**。
	require.NoError(t, repos.Accounts.SetAccountFailed(scopeCtx(stranger.ID), victim.ID, epochT0, "cross tenant"),
		"越域调用不报错（0 行 = 账号不存在 同款语义）")

	afterStranger := reread(t, repos, victim.ID)
	require.Nil(t, afterStranger.FailedAt, "越域写不得置 failed_at（跨租户写漏洞）")
	require.Equal(t, e0, afterStranger.FailureEpoch, "越域写不得推进 E")
	require.Nil(t, afterStranger.LastError, "越域写不得写 last_error")

	// 正向对照：属主自己写成功——证明上面 0 行是作用域挡的，不是方法坏了。
	require.NoError(t, repos.Accounts.SetAccountFailed(scopeCtx(owner.ID), victim.ID, epochT0, "owner write"))
	afterOwner := reread(t, repos, victim.ID)
	require.NotNil(t, afterOwner.FailedAt, "属主写必须生效")
	require.Equal(t, e0+1, afterOwner.FailureEpoch, "属主写推进 E（绝对差 == +1）")
}
