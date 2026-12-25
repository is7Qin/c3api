// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package repository_test

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/internal/repository"
)

// createOf / fieldsOf / updateOf 是本文件（及同包的 group_repo_proxy_test.go）的
// **测试专用**投影：写面只认可写列（repository.ProxyCreate / ProxyUpdate），而用例的
// 惯用写法是「给一个完整条目、或读回来改几个字段再写回」。
//
// 为什么不是生产 API：生产侧的投影只有一处——service.normalizeProxyInput（校验 + 归一）
// 与 service.UpdateProxy（补 id 与凭据三态）。把同样的投影搬进 repository 就等于把刚
// 删掉的"完整对象当补丁"放回来。
//
// 归属/探测四列/时间戳**不在**投影里：它们在 DTO 里根本不存在，故这些用例仍能证明
// 「写面碰不到它们」——只是从"运行时忽略"变成了"表达不出来"。
func createOf(p domain.Proxy) repository.ProxyCreate {
	return repository.ProxyCreate{
		ProxyFields: fieldsOf(p),
		Username:    p.Username,
		Password:    p.Password,
	}
}

func fieldsOf(p domain.Proxy) repository.ProxyFields {
	return repository.ProxyFields{
		Name: p.Name, Scheme: p.Scheme, Host: p.Host, Port: p.Port,
		Enabled: p.Enabled, Remark: p.Remark,
	}
}

func updateOf(p domain.Proxy, c repository.ProxyCredential) repository.ProxyUpdate {
	return repository.ProxyUpdate{ID: p.ID, ProxyFields: fieldsOf(p), Credential: c}
}

// seedPGProxyNamed 建一个启用的代理条目并返回其 id（名字唯一 ⇒ 每个子用例用自己的
// 名字）。代理表无外键依赖，可在任何种子之前创建。
func seedPGProxyNamed(t *testing.T, repos *repository.Repository, name string) int64 {
	t.Helper()
	id, err := repos.Proxies.CreateProxy(context.Background(), createOf(domain.Proxy{
		Name: name, Scheme: domain.ProxySchemeSOCKS5, Host: "127.0.0.1", Port: 1080,
		Enabled: true,
	}))
	require.NoError(t, err)
	require.NotZero(t, id)
	return id
}

// 只在本用例私库观察实际锁等待，独立连接避免同一事务缓存 pg_stat_activity。
func waitProxyLock(t *testing.T) {
	t.Helper()
	monitor := pgSharedConn(t)
	ctx, cancel := context.WithTimeout(t.Context(), 4*time.Second)
	defer cancel()
	for {
		var blocked bool
		require.NoError(t, monitor.QueryRow(ctx, `SELECT EXISTS(SELECT FROM pg_stat_activity WHERE datname=current_database() AND cardinality(pg_blocking_pids(pid))>0)`).Scan(&blocked))
		if blocked {
			return
		}
	}
}

func TestPGProxyDeleteRace(t *testing.T) {
	r := newPGReposShared(t)
	ctx := t.Context()
	tpl := seedPGTemplateNamed(t, r, "tpl")
	a := seedPGProxyNamed(t, r, "first")
	b, err := r.Proxies.CreateProxy(ctx, createOf(domain.Proxy{Name: "second", Scheme: domain.ProxySchemeHTTP, Host: "second.example", Port: 3128, Enabled: true}))
	require.NoError(t, err)
	single := seedPGAccount(t, r, tpl.ID, "single")
	bindProxy(t, r, single.ID, a)
	var multi int64
	done := make(chan error, 1)
	// 新账号尚未提交：删除的首次扫描看不到尾项引用。代理锁释放后必须重新读引用。
	err = r.WithTx(ctx, func(tx repository.TxStore) error {
		acc, err := tx.CreateAccount(ctx, &domain.Account{Name: "multi", TemplateID: tpl.ID, MaxConcurrency: 8, Enabled: true, ProxyID: &a, AdditionalProxyIDs: []int64{b}})
		if err != nil {
			return err
		}
		multi = acc.ID
		go func() { done <- r.DeleteProxy(ctx, b) }()
		waitProxyLock(t)
		return nil
	})
	require.NoError(t, err)
	require.ErrorIs(t, <-done, repository.ErrConflict)
	require.ErrorIs(t, r.DeleteProxy(ctx, a), repository.ErrConflict)
	for _, pid := range []int64{a, b} {
		_, err := r.GetProxy(ctx, pid)
		require.NoError(t, err)
	}
	got, err := r.GetAccount(ctx, multi)
	require.NoError(t, err)
	require.Equal(t, []int64{a, b}, got.ProxyIDs())
	got, err = r.GetAccount(ctx, single.ID)
	require.NoError(t, err)
	require.Equal(t, []int64{a}, got.ProxyIDs())
	require.Equal(t, int64(2), got.IdentityRevision)
	// 反向交错：删除已持锁，绑定必须等其提交再判 404，不能把被删条目写回尾部。
	c := seedPGProxyNamed(t, r, "deleted")
	tx, err := pgSharedConn(t).Begin(ctx)
	require.NoError(t, err)
	defer tx.Rollback(ctx)
	_, err = tx.Exec(ctx, `UPDATE proxies SET deleted_at=now() WHERE id=$1`, c)
	require.NoError(t, err)
	go func() {
		_, err := r.UpdateAccountsBatch(ctx, []int64{multi}, repository.AccountPatch{ProxyIDs: &[]int64{b, c}})
		done <- err
	}()
	waitProxyLock(t)
	require.NoError(t, tx.Commit(ctx))
	require.ErrorIs(t, <-done, repository.ErrNotFound)
	got, err = r.GetAccount(ctx, multi)
	require.NoError(t, err)
	require.Equal(t, []int64{a, b}, got.ProxyIDs())
	_, err = r.UpdateAccountsBatch(ctx, []int64{multi}, repository.AccountPatch{ProxyIDs: &[]int64{b}})
	require.NoError(t, err)
	require.NoError(t, r.DeleteProxy(ctx, a))
	got, err = r.GetAccount(ctx, single.ID)
	require.NoError(t, err)
	require.Nil(t, got.ProxyID)
	require.Equal(t, int64(3), got.IdentityRevision)
	require.Equal(t, int64(3), got.LifecycleRevision)

	// 引用集合增长且仍为单出口：删除应重试，不能把锁集合变化直接当成多出口冲突。
	d := seedPGProxyNamed(t, r, "new-single")
	var added int64
	err = r.WithTx(ctx, func(tx repository.TxStore) error {
		acc, err := tx.CreateAccount(ctx, &domain.Account{Name: "new-single", TemplateID: tpl.ID, MaxConcurrency: 8, Enabled: true, ProxyID: &d})
		if err != nil {
			return err
		}
		added = acc.ID
		go func() { done <- r.DeleteProxy(ctx, d) }()
		waitProxyLock(t)
		return nil
	})
	require.NoError(t, err)
	require.NoError(t, <-done)
	got, err = r.GetAccount(ctx, added)
	require.NoError(t, err)
	require.Nil(t, got.ProxyID)
	require.Equal(t, int64(2), got.IdentityRevision)
}

// TestPGProxyCRUD 覆盖代理条目的基本读写语义：创建落全字段、列表按 id 稳定序、
// GET 回读、全量更新（含可空列清空）、软删后列表不含且 GET 视同不存在（重复删除
// 也返回 NotFound，不静默成功）。
func TestPGProxyCRUD(t *testing.T) {
	repos := newPGReposShared(t)
	ctx := context.Background()

	id, err := repos.Proxies.CreateProxy(ctx, createOf(domain.Proxy{
		Name: "crud-1", Scheme: domain.ProxySchemeHTTPS, Host: "10.0.0.7", Port: 3128,
		Username: "u1", Password: "p1", Enabled: true, Remark: "primary",
	}))
	require.NoError(t, err)
	otherID, err := repos.Proxies.CreateProxy(ctx, createOf(domain.Proxy{
		Name: "crud-2", Scheme: domain.ProxySchemeSOCKS5H, Host: "10.0.0.8", Port: 1080,
		Enabled: false,
	}))
	require.NoError(t, err)
	require.Greater(t, otherID, id, "id 递增（列表 ORDER BY id 的稳定性前提）")

	got, err := repos.Proxies.GetProxy(ctx, id)
	require.NoError(t, err)
	require.Equal(t, id, got.ID)
	require.Equal(t, "crud-1", got.Name)
	require.Equal(t, domain.ProxySchemeHTTPS, got.Scheme)
	require.Equal(t, "10.0.0.7", got.Host)
	require.Equal(t, 3128, got.Port)
	require.Equal(t, "u1", got.Username)
	require.Equal(t, "p1", got.Password, "密码是明文列（§3.3），仓库层原样读回")
	require.True(t, got.Enabled)
	require.Equal(t, "primary", got.Remark)
	require.Nil(t, got.LastProbeAt, "从未探测 = nil")
	require.False(t, got.LastProbeOK)
	require.Empty(t, got.LastProbeError)

	list, total, err := repos.Proxies.ListProxies(ctx, nil)
	require.NoError(t, err)
	require.Equal(t, int64(2), total)
	require.Len(t, list, 2)
	require.Equal(t, id, list[0].ID)
	require.Equal(t, otherID, list[1].ID)
	require.False(t, list[1].Enabled)
	require.Empty(t, list[1].Username, "无认证条目：可空列落 NULL → 零值")

	// 全量更新：改名 + 禁用 + 清空认证与备注（空串归一 NULL）。
	got.Name = "crud-1-renamed"
	got.Scheme = domain.ProxySchemeHTTP
	got.Host = "proxy.example.com"
	got.Port = 8080
	got.Remark = ""
	got.Enabled = false
	// 凭据三态：两列各给 &"" 才清空（本轮要清掉 u1/p1 的认证）。凭据只经
	// ProxyUpdate.Credential 表达（可写列里没有凭据字段，故"两处都能设凭据"不存在）。
	require.NoError(t, repos.Proxies.UpdateProxy(ctx, updateOf(got, repository.ProxyCredential{
		Username: new(""), Password: new(""),
	})))

	updated, err := repos.Proxies.GetProxy(ctx, id)
	require.NoError(t, err)
	require.Equal(t, "crud-1-renamed", updated.Name)
	require.Equal(t, domain.ProxySchemeHTTP, updated.Scheme)
	require.Equal(t, "proxy.example.com", updated.Host)
	require.Equal(t, 8080, updated.Port)
	require.False(t, updated.Enabled)
	require.Empty(t, updated.Username)
	require.Empty(t, updated.Password)
	require.Empty(t, updated.Remark)

	// 更新幂等：同值再写一遍不报错、结果不变（password=nil = 不变）。
	require.NoError(t, repos.Proxies.UpdateProxy(ctx, updateOf(updated, repository.ProxyCredential{})))
	again, err := repos.Proxies.GetProxy(ctx, id)
	require.NoError(t, err)
	require.Equal(t, updated.Name, again.Name)
	require.Equal(t, updated.Port, again.Port)

	// 软删：列表不含、GET 不存在、重复删除也 NotFound。
	require.NoError(t, repos.Proxies.DeleteProxy(ctx, id))
	list, total, err = repos.Proxies.ListProxies(ctx, nil)
	require.NoError(t, err)
	require.Equal(t, int64(1), total)
	require.Len(t, list, 1)
	require.Equal(t, otherID, list[0].ID)
	_, err = repos.Proxies.GetProxy(ctx, id)
	require.ErrorIs(t, err, repository.ErrNotFound)
	require.ErrorIs(t, repos.Proxies.DeleteProxy(ctx, id), repository.ErrNotFound)
	// 软删行不可更新。
	require.ErrorIs(t, repos.Proxies.UpdateProxy(ctx, updateOf(updated, repository.ProxyCredential{})), repository.ErrNotFound)
}

// TestPGProxyNameUnique 钉住 name 唯一的**每归属**语义（spec-proxy-pool §2.5）：
// 平台池（`owner_uid IS NULL`）内互不同名；私池同一供应商内互不同名，**不同供应商
// 可以同名**（否则 B 建不了 A 已用的名字，且一次尝试就构成「猜别人有没有这条代理」
// 的探测面）。软删语义不变：两个部分唯一索引的谓词都不含 deleted_at ⇒ 删条目不释放
// 名字（与 template 同语义）。
func TestPGProxyNameUnique(t *testing.T) {
	repos := newPGReposShared(t)
	ctx := context.Background()
	// 两个供应商的作用域 ctx（同一 uid = 同租户；不同 uid = 跨租户）。
	ownerA := domain.WithAccountScope(ctx, domain.SupplierAccountScope(9001))
	ownerB := domain.WithAccountScope(ctx, domain.SupplierAccountScope(9002))

	// ---- 平台池（无 scope ⇒ owner_uid IS NULL）：彼此仍唯一 ----
	id, err := repos.Proxies.CreateProxy(ctx, createOf(domain.Proxy{
		Name: "dup", Scheme: domain.ProxySchemeSOCKS5, Host: "h1", Port: 1080, Enabled: true,
	}))
	require.NoError(t, err)

	_, err = repos.Proxies.CreateProxy(ctx, createOf(domain.Proxy{
		Name: "dup", Scheme: domain.ProxySchemeHTTP, Host: "h2", Port: 8080, Enabled: true,
	}))
	require.ErrorIs(t, err, repository.ErrConflict, "平台池内重复 name → ErrConflict（service 映射 409）")
	require.Contains(t, err.Error(), `name="dup"`, "冲突详情含 name")

	// ---- 跨归属同名：允许（本阶段的核心改动）----
	_, err = repos.Proxies.CreateProxy(ownerA, createOf(domain.Proxy{
		Name: "dup", Scheme: domain.ProxySchemeSOCKS5, Host: "a1", Port: 1080, Enabled: true,
	}))
	require.NoError(t, err, "供应商 A 可以用平台池已占用的名字（唯一域是每归属）")
	_, err = repos.Proxies.CreateProxy(ownerB, createOf(domain.Proxy{
		Name: "dup", Scheme: domain.ProxySchemeSOCKS5, Host: "b1", Port: 1080, Enabled: true,
	}))
	require.NoError(t, err, "供应商 B 也能用同一个名字：既非跨租户命名冲突，也不构成存在性探测面")

	// ---- 同一供应商内重名：冲突 ----
	_, err = repos.Proxies.CreateProxy(ownerA, createOf(domain.Proxy{
		Name: "dup", Scheme: domain.ProxySchemeHTTP, Host: "a2", Port: 8080, Enabled: true,
	}))
	require.ErrorIs(t, err, repository.ErrConflict, "同一供应商内重复 name → ErrConflict")
	require.Contains(t, err.Error(), `name="dup"`, "冲突详情含 name")

	// ---- 改名撞**同一归属**内的已有 name：冲突 ----
	secondID, err := repos.Proxies.CreateProxy(ownerA, createOf(domain.Proxy{
		Name: "dup-2", Scheme: domain.ProxySchemeHTTP, Host: "a3", Port: 8080, Enabled: true,
	}))
	require.NoError(t, err)
	second, err := repos.Proxies.GetProxy(ownerA, secondID)
	require.NoError(t, err)
	second.Name = "dup"
	require.ErrorIs(t, repos.Proxies.UpdateProxy(ownerA, updateOf(second, repository.ProxyCredential{})), repository.ErrConflict)

	// ---- 软删后同一归属内同名仍不可用（唯一索引与 deleted_at 无关）----
	require.NoError(t, repos.Proxies.DeleteProxy(ctx, id))
	_, err = repos.Proxies.CreateProxy(ctx, createOf(domain.Proxy{
		Name: "dup", Scheme: domain.ProxySchemeHTTP, Host: "h4", Port: 8080, Enabled: true,
	}))
	require.ErrorIs(t, err, repository.ErrConflict,
		"软删不释放 name：唯一索引不含 deleted_at（与 template 同语义）")
	// 平台池软删掉的那条不影响别的归属用新名字（作用域隔离）。
	_, err = repos.Proxies.CreateProxy(ownerA, createOf(domain.Proxy{
		Name: "dup-fresh", Scheme: domain.ProxySchemeHTTP, Host: "a4", Port: 8080, Enabled: true,
	}))
	require.NoError(t, err)
}

// TestPGDeleteProxyUnbindsAccounts 钉住删除连坐（spec §6.1）：软删代理的**同一
// 事务**内把指向它的账号 proxy_id 置 NULL（回落直连）；绑别的代理的账号与本就直连
// 的账号不受影响。
func TestPGDeleteProxyUnbindsAccounts(t *testing.T) {
	repos := newPGReposShared(t)
	ctx := context.Background()
	tpl := seedPGTemplateNamed(t, repos, "tpl-proxy-unbind")

	proxyA := seedPGProxyNamed(t, repos, "unbind-a")
	proxyB := seedPGProxyNamed(t, repos, "unbind-b")

	newAccount := func(name string) int64 {
		acc, err := repos.Accounts.CreateAccount(ctx, &domain.Account{
			Name: name, TemplateID: tpl.ID, UpstreamKey: "sk-" + name,
			MaxConcurrency: 8, Enabled: true,
		})
		require.NoError(t, err)
		return acc.ID
	}
	boundA := newAccount("bound-a")
	boundB := newAccount("bound-b")
	direct := newAccount("direct")

	_, err := repos.Accounts.UpdateAccountsBatch(ctx, []int64{boundA}, repository.AccountPatch{ProxyID: &proxyA})
	require.NoError(t, err)
	_, err = repos.Accounts.UpdateAccountsBatch(ctx, []int64{boundB}, repository.AccountPatch{ProxyID: &proxyB})
	require.NoError(t, err)

	before, err := repos.Accounts.GetAccount(ctx, boundA)
	require.NoError(t, err)
	require.NotNil(t, before.ProxyID)
	require.Equal(t, proxyA, *before.ProxyID)

	require.NoError(t, repos.Proxies.DeleteProxy(ctx, proxyA))

	afterA, err := repos.Accounts.GetAccount(ctx, boundA)
	require.NoError(t, err)
	require.Nil(t, afterA.ProxyID, "删除代理 ⇒ 同事务解绑（proxy_id 落 NULL = 直连）")

	afterB, err := repos.Accounts.GetAccount(ctx, boundB)
	require.NoError(t, err)
	require.NotNil(t, afterB.ProxyID)
	require.Equal(t, proxyB, *afterB.ProxyID, "绑别的代理的账号不受影响")

	afterDirect, err := repos.Accounts.GetAccount(ctx, direct)
	require.NoError(t, err)
	require.Nil(t, afterDirect.ProxyID, "本就直连的账号保持 NULL")

	// 代理 B 仍在、代理 A 已软删。
	_, err = repos.Proxies.GetProxy(ctx, proxyA)
	require.ErrorIs(t, err, repository.ErrNotFound)
	_, err = repos.Proxies.GetProxy(ctx, proxyB)
	require.NoError(t, err)
}

// TestPGWriteProxyProbe 钉住探测写回：last_probe_at / ok / error / ip 四列整批落值
// （注入固定时间，不依赖 time.Now 的毫秒差）。
//
// 三态矩阵（§3.3）在仓库侧的可观测形态，一条子链一个态：
//   - 两段全过 ⇒ ok=true、error 为空串、ip = 本次取到的出口 IP；
//   - 第二段失败 ⇒ ok **仍是 true**、error=第二段文本、ip 必须被清空（整行覆盖写）；
//   - 第一段失败 ⇒ ok=false、ip 为空串。
func TestPGWriteProxyProbe(t *testing.T) {
	repos := newPGReposShared(t)
	ctx := context.Background()
	id := seedPGProxyNamed(t, repos, "probe-1")

	okAt := time.Date(2026, 8, 1, 12, 0, 0, 0, time.UTC)
	require.NoError(t, repos.Proxies.WriteProxyProbe(ctx, id, okAt, true, "", "203.0.113.7"))

	got, err := repos.Proxies.GetProxy(ctx, id)
	require.NoError(t, err)
	require.NotNil(t, got.LastProbeAt)
	require.True(t, got.LastProbeAt.Equal(okAt), "探测时刻落库并读回（want %v, got %v）", okAt, got.LastProbeAt)
	require.True(t, got.LastProbeOK)
	require.Empty(t, got.LastProbeError)
	require.Equal(t, "203.0.113.7", got.LastProbeIP, "出口 IP 落库并读回")

	// 第二段失败（TCP 通、取出口 IP 失败）：ok 语义不变，错误文本落同一列，**旧 IP 必须
	// 被清空**——否则列表会把上一次的 IP 当成本次结论展示（§3.3 末条）。
	egressFailAt := time.Date(2026, 8, 2, 3, 4, 5, 0, time.UTC)
	egressErr := "取出口 IP 失败: dial tcp api.ip.sb:443: connection refused"
	require.NoError(t, repos.Proxies.WriteProxyProbe(ctx, id, egressFailAt, true, egressErr, ""))
	got, err = repos.Proxies.GetProxy(ctx, id)
	require.NoError(t, err)
	require.NotNil(t, got.LastProbeAt)
	require.True(t, got.LastProbeAt.Equal(egressFailAt))
	require.True(t, got.LastProbeOK, "取 IP 失败不改 TCP 结论（ok 仍是 true）")
	require.Equal(t, egressErr, got.LastProbeError)
	require.Empty(t, got.LastProbeIP, "第二段失败必须清空上一次的 IP（整行覆盖写）")

	// 第一段失败：ok=false、错误文本落库、IP 为空；探测结果不改条目可用性
	// （§6.3：enabled 是唯一开关）。
	failAt := time.Date(2026, 8, 2, 4, 5, 6, 0, time.UTC)
	require.NoError(t, repos.Proxies.WriteProxyProbe(ctx, id, failAt, false, "dial tcp 10.0.0.9:1080: connection refused", ""))
	got, err = repos.Proxies.GetProxy(ctx, id)
	require.NoError(t, err)
	require.NotNil(t, got.LastProbeAt)
	require.True(t, got.LastProbeAt.Equal(failAt))
	require.False(t, got.LastProbeOK)
	require.Contains(t, got.LastProbeError, "connection refused")
	require.Empty(t, got.LastProbeIP, "第一段失败 ⇒ 第二段未尝试，IP 必为空")
	require.True(t, got.Enabled, "探测失败不改变 enabled（不影响 Routable）")

	// 已软删条目：探测写回视同不存在。
	require.NoError(t, repos.Proxies.DeleteProxy(ctx, id))
	require.ErrorIs(t, repos.Proxies.WriteProxyProbe(ctx, id, failAt, true, "", "203.0.113.9"), repository.ErrNotFound)
}

// TestPGProxyUpdateKeepsProbeOwnership 钉住**列的写者归属**：探测四列只由
// WriteProxyProbe 写，管理面全量更新（UpdateProxy）不得顺带抹掉探测结论。
// 反例：改个 remark 就把 last_probe_* 清成「从未探测」——运维唯一的现场证据丢了，
// 而 PUT 的入参里根本没有这四列，调用方无从察觉。
//
// C4/S10 之后这条形状**表达不出来**（ProxyUpdate 里没有探测列），断言因此只守
// 仓库的 SET 列表这一侧：若有人手滑把 SetLastProbeX 加回 UpdateProxy，这里就红。
func TestPGProxyUpdateKeepsProbeOwnership(t *testing.T) {
	repos := newPGReposShared(t)
	ctx := context.Background()
	id := seedPGProxyNamed(t, repos, "probe-owner")

	probedAt := time.Date(2026, 8, 3, 9, 30, 0, 0, time.UTC)
	require.NoError(t, repos.Proxies.WriteProxyProbe(ctx, id, probedAt, true, "", "198.51.100.4"))

	// 全量更新：只改 remark。探测四列与归属**不在更新 DTO 里**，故这里连"故意填
	// 零值试试"都写不出来——剩下的断言仍钉住它们没被清掉。
	cur, err := repos.Proxies.GetProxy(ctx, id)
	require.NoError(t, err)
	cur.Remark = "edited"
	require.NoError(t, repos.Proxies.UpdateProxy(ctx, updateOf(cur, repository.ProxyCredential{})))

	after, err := repos.Proxies.GetProxy(ctx, id)
	require.NoError(t, err)
	require.Equal(t, "edited", after.Remark)
	require.NotNil(t, after.LastProbeAt, "全量更新不得清掉探测时刻（WriteProxyProbe 独占写）")
	require.True(t, after.LastProbeAt.Equal(probedAt), "探测时刻原样保留")
	require.True(t, after.LastProbeOK, "探测结论原样保留")
	require.Empty(t, after.LastProbeError)
	require.Equal(t, "198.51.100.4", after.LastProbeIP, "全量更新不得清掉出口 IP（WriteProxyProbe 独占写）")
}

// TestPGProxyUpdatePasswordTriState 钉住密码三态（spec §6.1 PUT 语义）：nil = 不变、
// &"" = 清空、&"v" = 落值；三态**不牵动**非密字段的「全量覆盖」语义，也不写探测
// 四列（探测列仍由 WriteProxyProbe 独占）。
//
// 为什么仓库层必须原子表达「不变」：若 service 用「先读旧密码再整体写回」，并发
// 的另一次改密码会被这次写回用读到的旧值静默覆盖（read-modify-write 窗口）。
func TestPGProxyUpdatePasswordTriState(t *testing.T) {
	repos := newPGReposShared(t)
	ctx := context.Background()
	id, err := repos.Proxies.CreateProxy(ctx, createOf(domain.Proxy{
		Name: "tri-1", Scheme: domain.ProxySchemeSOCKS5, Host: "10.1.1.1", Port: 1080,
		Username: "user1", Password: "pass1", Enabled: true,
	}))
	require.NoError(t, err)

	probedAt := time.Date(2026, 8, 4, 7, 8, 9, 0, time.UTC)
	require.NoError(t, repos.Proxies.WriteProxyProbe(ctx, id, probedAt, true, "", "192.0.2.10"))

	// 1) password = nil：旧密码原样保留，非密字段照改。
	cur, err := repos.Proxies.GetProxy(ctx, id)
	require.NoError(t, err)
	cur.Host = "10.2.2.2"
	cur.Port = 1081
	cur.Remark = "edited"
	require.NoError(t, repos.Proxies.UpdateProxy(ctx, updateOf(cur, repository.ProxyCredential{})))

	got, err := repos.Proxies.GetProxy(ctx, id)
	require.NoError(t, err)
	require.Equal(t, "10.2.2.2", got.Host, "非密字段照改")
	require.Equal(t, 1081, got.Port)
	require.Equal(t, "edited", got.Remark)
	require.Equal(t, "pass1", got.Password, "password=nil ⇒ 不变（旧密码原样保留）")
	require.Equal(t, "user1", got.Username)
	require.NotNil(t, got.LastProbeAt, "全量更新不写探测四列")
	require.True(t, got.LastProbeOK)
	require.Equal(t, "192.0.2.10", got.LastProbeIP, "全量更新不写出口 IP")

	// 2) password = &""：清空（落 NULL → 读回空串）。
	require.NoError(t, repos.Proxies.UpdateProxy(ctx, updateOf(got, repository.ProxyCredential{Password: new("")})))
	got, err = repos.Proxies.GetProxy(ctx, id)
	require.NoError(t, err)
	require.Empty(t, got.Password, "password 指向空串 ⇒ 清空")
	require.Equal(t, "user1", got.Username, "清密码不动 username")

	// 3) password = &"pass2"：落值。
	require.NoError(t, repos.Proxies.UpdateProxy(ctx, updateOf(got, repository.ProxyCredential{Password: new("pass2")})))
	got, err = repos.Proxies.GetProxy(ctx, id)
	require.NoError(t, err)
	require.Equal(t, "pass2", got.Password)
	require.NotNil(t, got.LastProbeAt, "三态任一分支都不得写探测列")
	require.True(t, got.LastProbeOK)
	require.Equal(t, "192.0.2.10", got.LastProbeIP, "三态任一分支都不得写出口 IP")

	// 4) username 也是三态（与 password 同一对凭据，规矩必须一样）：
	//    nil ⇒ 不动它；只改 password 不影响 username。
	require.NoError(t, repos.Proxies.UpdateProxy(ctx, updateOf(got, repository.ProxyCredential{Password: new("pass3")})))
	got, err = repos.Proxies.GetProxy(ctx, id)
	require.NoError(t, err)
	require.Equal(t, "user1", got.Username, "credential.Username = nil ⇒ username 不进 SET")
	require.Equal(t, "pass3", got.Password)

	// 5) username = &""：清空 username，password 同批落值（两列可在一次 UPDATE 里各自三态）。
	require.NoError(t, repos.Proxies.UpdateProxy(ctx, updateOf(got, repository.ProxyCredential{
		Username: new(""), Password: new("pass4"),
	})))
	got, err = repos.Proxies.GetProxy(ctx, id)
	require.NoError(t, err)
	require.Empty(t, got.Username, "username 指向空串 ⇒ 清空")
	require.Equal(t, "pass4", got.Password)
	require.NotNil(t, got.LastProbeAt, "清 username 同样不得写探测列")
}

// --- 归属与 scope（spec-proxy-pool §3.6，M1d） ---

// seedPGProxyOwned 在**供应商作用域**下建条目：归属由 scope 钉死（请求体给不出 owner，
// 与真实写面同路径——不是直接写列）。
func seedPGProxyOwned(t *testing.T, repos *repository.Repository, uid int64, name string) int64 {
	t.Helper()
	id, err := repos.Proxies.CreateProxy(scopeCtx(uid), createOf(domain.Proxy{
		Name: name, Scheme: domain.ProxySchemeHTTP, Host: "proxy.example.com", Port: 3128, Enabled: true,
	}))
	require.NoError(t, err)
	require.NotZero(t, id)
	return id
}

// TestPGProxyScopeIsolation 归属作用域矩阵（§3.6）：供应商面只看得到/改得动/删得掉
// **自己的**条目；平台代理（owner IS NULL）对供应商既不可见也不可写；管理面（无 scope）
// 看全部。越域与不存在**同码**（ErrNotFound，不泄露「别人有这条代理」）。
//
// 另钉两件事：CreateProxy 的归属来自 scope（请求体里填别人的 uid 无效），
// WriteProxyProbe 同样受作用域限制（供应商只能探测自己的出口）。
func TestPGProxyScopeIsolation(t *testing.T) {
	repos := newPGReposShared(t)
	adminCtx := context.Background()
	a := seedSupplierUser(t, repos, "scope-a@example.com")
	b := seedSupplierUser(t, repos, "scope-b@example.com")
	ctxA, ctxB := scopeCtx(a.ID), scopeCtx(b.ID)

	platformProxy := seedPGProxyNamed(t, repos, "scope-platform")
	proxyA := seedPGProxyOwned(t, repos, a.ID, "scope-a-proxy")
	proxyB := seedPGProxyOwned(t, repos, b.ID, "scope-b-proxy")

	// ① 归属不可由入参给出：CreateProxy 认 repository.ProxyCreate，而它**没有** owner
	// 字段——「在 A 的作用域里把 owner 填成 B」这种 forge 现在连写都写不出来（C4/S10
	// 之前它是运行期被静默忽略的）。这里钉住落库事实：归属恒等于作用域。
	supplierOwned, err := repos.Proxies.CreateProxy(ctxA, repository.ProxyCreate{
		ProxyFields: repository.ProxyFields{
			Name: "scope-supplier-owned", Scheme: domain.ProxySchemeSOCKS5,
			Host: "smuggle.example.com", Port: 1080, Enabled: true,
		},
	})
	require.NoError(t, err)
	got, err := repos.Proxies.GetProxy(adminCtx, supplierOwned)
	require.NoError(t, err)
	require.NotNil(t, got.OwnerUID)
	require.Equal(t, a.ID, *got.OwnerUID, "归属恒由作用域决定")

	// ② 列表：供应商只出自己的；管理面看全部（含平台代理）。
	listA, total, err := repos.Proxies.ListProxies(ctxA, nil)
	require.NoError(t, err)
	require.Equal(t, int64(2), total)
	require.Equal(t, []int64{proxyA, supplierOwned}, proxyIDsOf(listA), "A 只看得到自己的两条")
	listB, total, err := repos.Proxies.ListProxies(ctxB, nil)
	require.NoError(t, err)
	require.Equal(t, int64(1), total)
	require.Equal(t, []int64{proxyB}, proxyIDsOf(listB))
	all, total, err := repos.Proxies.ListProxies(adminCtx, nil)
	require.NoError(t, err)
	require.Equal(t, int64(4), total)
	require.ElementsMatch(t, []int64{platformProxy, proxyA, proxyB, supplierOwned}, proxyIDsOf(all))

	// ③ 单读：越域与平台代理 ⇒ 同码 404；管理面读得到，且 owner 回显正确。
	_, err = repos.Proxies.GetProxy(ctxA, proxyB)
	require.ErrorIs(t, err, repository.ErrNotFound, "别人的私池 ⇒ 越域 404")
	_, err = repos.Proxies.GetProxy(ctxA, platformProxy)
	require.ErrorIs(t, err, repository.ErrNotFound, "平台代理不是公共池：供应商看不见")
	adminPlatform, err := repos.Proxies.GetProxy(adminCtx, platformProxy)
	require.NoError(t, err)
	require.Nil(t, adminPlatform.OwnerUID, "平台代理 owner 为 NULL")

	// ④ 更新：越域 ⇒ 404（连"存在"都不承认）。
	foreign, err := repos.Proxies.GetProxy(adminCtx, proxyB)
	require.NoError(t, err)
	foreign.Name = "scope-b-renamed"
	require.ErrorIs(t, repos.Proxies.UpdateProxy(ctxA, updateOf(foreign, repository.ProxyCredential{})), repository.ErrNotFound)
	kept, err := repos.Proxies.GetProxy(adminCtx, proxyB)
	require.NoError(t, err)
	require.Equal(t, "scope-b-proxy", kept.Name, "越域更新不得落值")

	// ⑤ 探测写回同样带作用域。
	probeAt := time.Date(2026, 8, 2, 10, 0, 0, 0, time.UTC)
	require.ErrorIs(t, repos.Proxies.WriteProxyProbe(ctxA, proxyB, probeAt, true, "", "203.0.113.30"), repository.ErrNotFound)
	require.NoError(t, repos.Proxies.WriteProxyProbe(ctxA, proxyA, probeAt, true, "", "203.0.113.31"))
	probed, err := repos.Proxies.GetProxy(adminCtx, proxyA)
	require.NoError(t, err)
	require.True(t, probed.LastProbeOK)
	require.Equal(t, "203.0.113.31", probed.LastProbeIP, "自己的出口才写得进 IP")

	// ⑥ 删除：越域 ⇒ 404 且条目仍在。
	require.ErrorIs(t, repos.Proxies.DeleteProxy(ctxA, proxyB), repository.ErrNotFound)
	_, err = repos.Proxies.GetProxy(adminCtx, proxyB)
	require.NoError(t, err, "越域删除不得生效")
	require.NoError(t, repos.Proxies.DeleteProxy(ctxA, proxyA), "自己的删得掉")
	_, err = repos.Proxies.GetProxy(adminCtx, proxyA)
	require.ErrorIs(t, err, repository.ErrNotFound)
}

// proxyIDsOf 列表投影（断言只看 id 序）。
func proxyIDsOf(rows []domain.Proxy) []int64 {
	out := make([]int64, 0, len(rows))
	for _, row := range rows {
		out = append(out, row.ID)
	}
	return out
}

// TestPGDeletePrivateProxyUnbindScope 删除连坐的**范围随归属**（§3.6）：删私池代理只解绑
// 该供应商的账号，别的供应商/平台账号的绑定原样保留；删平台代理仍解绑所有引用。
//
// 夹具里故意造出「B 的账号绑着 A 的代理」这种谓词禁止的状态：service 层拦住的是**新**
// 绑定，而解绑连坐必须对**历史遗留状态**也说清范围——它按列解绑，不按谓词过滤。
func TestPGDeletePrivateProxyUnbindScope(t *testing.T) {
	repos := newPGReposShared(t)
	ctx := context.Background()
	tpl := seedPGTemplateNamed(t, repos, "tpl-proxy-unbind-scope")
	a := seedSupplierUser(t, repos, "unbind-scope-a@example.com")
	b := seedSupplierUser(t, repos, "unbind-scope-b@example.com")
	ctxA := scopeCtx(a.ID)

	newAccount := func(name string, owner int64) int64 {
		acc, err := repos.Accounts.CreateAccount(ctx, &domain.Account{
			Name: name, TemplateID: tpl.ID, UpstreamKey: "sk-" + name,
			MaxConcurrency: 8, Enabled: true, SupplierUserID: owner,
		})
		require.NoError(t, err)
		return acc.ID
	}
	bind := func(accID, proxyID int64) {
		_, err := repos.Accounts.UpdateAccountsBatch(ctx, []int64{accID}, repository.AccountPatch{ProxyID: &proxyID})
		require.NoError(t, err)
	}
	proxyIDOf := func(accID int64) *int64 {
		acc, err := repos.Accounts.GetAccount(ctx, accID)
		require.NoError(t, err)
		return acc.ProxyID
	}

	ownedByA := newAccount("unbind-owned-a", a.ID)
	ownedByB := newAccount("unbind-owned-b", b.ID)
	platformAcc := newAccount("unbind-platform", 0)

	privateProxyA := seedPGProxyOwned(t, repos, a.ID, "unbind-private-a")
	bind(ownedByA, privateProxyA)
	// 新绑定由事务内谓词拒绝。直接造历史脏行验证删除仍不跨租户解绑。
	for _, id := range []int64{ownedByB, platformAcc} {
		_, err := repos.Accounts.UpdateAccountsBatch(ctx, []int64{id}, repository.AccountPatch{ProxyID: &privateProxyA})
		require.ErrorIs(t, err, repository.ErrNotFound)
		require.NoError(t, repos.Client.Account.UpdateOneID(id).SetProxyID(privateProxyA).Exec(ctx))
	}

	require.NoError(t, repos.Proxies.DeleteProxy(ctxA, privateProxyA), "供应商删自己的私池")
	require.Nil(t, proxyIDOf(ownedByA), "其主的账号解绑")
	require.NotNil(t, proxyIDOf(ownedByB), "别的供应商的绑定原样保留")
	require.Equal(t, privateProxyA, *proxyIDOf(ownedByB))
	require.NotNil(t, proxyIDOf(platformAcc), "平台账号的绑定同样原样保留")
	require.Equal(t, privateProxyA, *proxyIDOf(platformAcc))

	// 平台代理：既有行为——解绑所有引用（跨归属）。
	platformProxy := seedPGProxyNamed(t, repos, "unbind-platform-proxy")
	bind(ownedByA, platformProxy)
	bind(ownedByB, platformProxy)
	bind(platformAcc, platformProxy)
	require.NoError(t, repos.Proxies.DeleteProxy(ctx, platformProxy))
	require.Nil(t, proxyIDOf(ownedByA))
	require.Nil(t, proxyIDOf(ownedByB))
	require.Nil(t, proxyIDOf(platformAcc))
}

// TestPGLookupProxyForBinding 绑定谓词的事实读取（§3.6）：**跨 scope** 能读到别人的归属
// ——它判的是「能不能绑」而不是「能不能看」；软删 ⇒ ErrNotFound（与 GetProxy 同哨兵）。
func TestPGLookupProxyForBinding(t *testing.T) {
	repos := newPGReposShared(t)
	adminCtx := context.Background()
	a := seedSupplierUser(t, repos, "lookup-a@example.com")
	b := seedSupplierUser(t, repos, "lookup-b@example.com")

	privateProxyA := seedPGProxyOwned(t, repos, a.ID, "lookup-private-a")
	platformProxy := seedPGProxyNamed(t, repos, "lookup-platform")

	// ① 跨 scope：B 的作用域里读 A 的私池，读到的是 A 的归属。返回体只给归属这一个
	//    事实（「能不能绑」的全部输入），不含可用性/出口规格。
	info, err := repos.Proxies.LookupProxyForBinding(scopeCtx(b.ID), privateProxyA)
	require.NoError(t, err, "判据读取不受调用方作用域限制")
	require.NotNil(t, info.OwnerUID)
	require.Equal(t, a.ID, *info.OwnerUID)

	// ② 平台代理：OwnerUID 为 nil（谓词第一条分支的判据）。
	platformInfo, err := repos.Proxies.LookupProxyForBinding(scopeCtx(b.ID), platformProxy)
	require.NoError(t, err)
	require.Nil(t, platformInfo.OwnerUID, "平台代理 owner NULL ⇒ 只有管理员可分配")

	// ③ 停用条目仍可读：绑定校验只要求"存在且未软删"，停用不使它"假装不存在"
	//    （可用性由 Routable 在装载期派生，不是绑定判据的输入）。
	disabled := domain.Proxy{
		Name: "lookup-disabled", Scheme: domain.ProxySchemeHTTP, Host: "disabled.example.com", Port: 8080,
		Enabled: false,
	}
	disabledID, err := repos.Proxies.CreateProxy(adminCtx, createOf(disabled))
	require.NoError(t, err)
	disabledInfo, err := repos.Proxies.LookupProxyForBinding(adminCtx, disabledID)
	require.NoError(t, err, "停用条目的绑定校验仍读到行（存活即可判归属）")
	require.Nil(t, disabledInfo.OwnerUID, "管理面创建 ⇒ 平台代理")

	// ④ 软删 ⇒ 不存在。
	require.NoError(t, repos.Proxies.DeleteProxy(adminCtx, disabledID))
	_, err = repos.Proxies.LookupProxyForBinding(adminCtx, disabledID)
	require.ErrorIs(t, err, repository.ErrNotFound, "已软删视同不存在")
}
