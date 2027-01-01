// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package repository

import (
	"context"
	"errors"
	"fmt"
	"time"

	"entgo.io/ent/dialect"
	entsql "entgo.io/ent/dialect/sql"

	"github.com/is7qin/c3api/internal/credential"
	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/internal/ent"
	"github.com/is7qin/c3api/internal/ent/account"
	"github.com/is7qin/c3api/internal/ent/accountext"
	"github.com/is7qin/c3api/internal/ent/group"
	"github.com/is7qin/c3api/internal/ent/predicate"
	"github.com/is7qin/c3api/internal/ent/proxy"
	"github.com/is7qin/c3api/internal/ent/templateext"
	"github.com/is7qin/c3api/internal/storeerr"
)

type AccountRepo struct {
	client *ent.Client
	driver dialect.Driver
}

// accountOwnerPred 供应商面归属作用域谓词（spec 2026-10-09 §2.5）：作用域**显式入参**
// （调用方从 ctx 提取一次），管理面/用户面缺省（Set=false）⇒ 空谓词（全量，行为不变）。
// 必须 AND 进每一处账号 WHERE——禁止「先按 id 取行、再应用层比归属」（TOCTOU）。显式
// 入参使新增查询的作者无法忽略「这是带作用域的数据入口」，作用域仍进入 SQL 而非读出后过滤。
func accountOwnerPred(scope domain.AccountScope) []predicate.Account {
	if scope.Set {
		return []predicate.Account{account.SupplierUserID(scope.OwnerUID)}
	}
	return nil
}

// FindMissingOwnedAccountID 报告 ids 中**不被当前作用域拥有**的第一个 id（按输入顺序），
// 全部在作用域内 ⇒ (0, false)。作用域未注入（管理面全量）⇒ 恒 (0, false)——管理面
// 语义不因此收窄。查询把 owner 谓词 AND 进同一条 SQL（§2.5：禁止先取行再应用层比
// 归属），故「越域」与「不存在」不可区分，调用方一律按 404 处理（不泄漏存在性）。
//
// 批量聚合面（usage）用它做**整批前置校验**：任一越域 ⇒ 整批 404、不补零。
func (r *AccountRepo) FindMissingOwnedAccountID(ctx context.Context, ids []int64) (int64, bool, error) {
	scope := domain.AccountScopeFrom(ctx)
	if !scope.Set || len(ids) == 0 {
		return 0, false, nil
	}
	uniq := sortedUniqueIDs(ids)
	owned, err := r.client.Account.Query().
		Where(account.IDIn(uniq...)).
		Where(accountOwnerPred(domain.AccountScopeFrom(ctx))...).
		IDs(ctx)
	if err != nil {
		return 0, false, err
	}
	seen := make(map[int64]struct{}, len(owned))
	for _, id := range owned {
		seen[id] = struct{}{}
	}
	for _, id := range uniq {
		if _, ok := seen[id]; !ok {
			return id, true, nil
		}
	}
	return 0, false, nil
}

// CreateAccount 按值逐字写入 enabled：domain.Account.Enabled 是普通 bool，
// 仓库层无法区分"未提供"与"显式 false"，故零值即落库为禁用，不补默认。
// 直接构造 domain.Account 的仓库层调用方必须显式给出 Enabled（可用账号
// 写 true）；创建默认（enabled=true、倍率 ×1、默认并发、代际 C=1/K=1）
// 由 service.CreateAccount 收口统一施加。
// 读契约（spec-proxy-pool §3.6，C2 之后由本层独占）：返回体的 `Proxy` 已按**调用方 scope**
// 展开（`expandProxies`）；调用方看不见的代理不会出现，故 `ProxyID != nil` 而 `Proxy == nil`
// 即「绑定缺失/不可见」。上层（handler）只投影这两个字段，不再重判可见性。
func (r *AccountRepo) CreateAccount(ctx context.Context, a *domain.Account) (*domain.Account, error) {
	var created *domain.Account
	err := withWriteTx(ctx, r.driver, func(client *ent.Client, driver dialect.Driver) error {
		if err := lockCreationOwner(ctx, driver, a.SupplierUserID); err != nil {
			return err
		}
		if err := lockTemplateWrites(ctx, driver, []int64{a.TemplateID}); err != nil {
			return err
		}
		templates, err := loadTemplates(ctx, client, []int64{a.TemplateID})
		if err != nil {
			return err
		}
		tpl := templates[a.TemplateID]
		if tpl.CredentialType.IsBPS() {
			if _, inTx := r.driver.(*txDriver); !inTx {
				return ErrProviderNotWired
			}
			if a.UpstreamKey != "" {
				return fmt.Errorf("%w: BPS accounts cannot use an upstream key", ErrInvalidInput)
			}
		}
		tr := AccountRepo{client: client, driver: driver}
		created, err = tr.createAccountLocked(ctx, a, tpl)
		return err
	})
	if err != nil {
		return nil, err
	}
	return created, nil
}

func lockCreationOwner(ctx context.Context, driver dialect.Driver, uid int64) error {
	scope := domain.AccountScopeFrom(ctx)
	if !scope.MatchesOwner(uid) || (scope.Set && scope.OwnerUID <= 0) || uid < 0 {
		return ErrInvalidInput
	}
	if uid > 0 {
		return validateOwnershipTarget(ctx, driver, uid)
	}
	return nil
}

// The caller has already acquired the owner and template locks in this transaction.
func (r *AccountRepo) createAccountLocked(ctx context.Context, a *domain.Account, tpl *domain.Template) (*domain.Account, error) {
	scope := domain.AccountScopeFrom(ctx)
	ids := a.ProxyIDs()
	if _, err := domain.RequestedProxyIDs(nil, &ids); err != nil {
		return nil, ErrInvalidInput
	}
	if err := validateCodexAccountBaseURL(tpl, a.BaseURL); err != nil {
		return nil, err
	}
	proxies, err := lockBindingProxies(ctx, r.client, ids)
	if err != nil {
		return nil, err
	}
	if _, err := resolveProxyWrite(scope, a.SupplierUserID, nil, ids, false, proxies); err != nil {
		return nil, err
	}
	b := r.client.Account.Create().
		SetName(a.Name).SetTemplateID(a.TemplateID).
		SetNillableBaseURL(a.BaseURL).
		SetUpstreamKey(a.UpstreamKey).
		SetMaxConcurrency(a.MaxConcurrency).
		SetEnabled(a.Enabled)
	if a.FailureSource != nil {
		b = b.SetFailureSource(*a.FailureSource)
	}
	if a.CacheDomain != nil {
		b = b.SetCacheDomain(*a.CacheDomain)
	}
	// nil = 未显式提供 → 不写该列（落存储默认 ×1）；非 nil 精确落值——含 0（免费）。
	if a.UpstreamCostMultiplierBp != nil {
		b = b.SetUpstreamCostMultiplierBp(*a.UpstreamCostMultiplierBp)
	}
	if a.LifecycleRevision != 0 {
		b = b.SetLifecycleRevision(a.LifecycleRevision)
	}
	// 归属（供应商面）：服务端钉死 JWT 本人（>0）；0/缺省 = 不写该列（落 NULL =
	// 平台自有）。供应商面无法改写归属——字段不在 AccountConfigPatch 写面内。
	if a.SupplierUserID > 0 {
		b = b.SetSupplierUserID(a.SupplierUserID)
	}
	if len(ids) > 0 {
		b.SetProxyID(ids[0]).SetAdditionalProxyIds(ids[1:])
	}
	// 身份纪元（K）按存在性写：缺省（0）= 不写 → 落 DB 默认 1（与
	// LifecycleRevision 同款语义；§3.2 的创建默认由 service 收口显式给 1）。
	if a.IdentityRevision != 0 {
		b = b.SetIdentityRevision(a.IdentityRevision)
	}
	// 判决代际（E）**显式落 1**（不用存在性写）：新行初值恒 1 是本单的语义
	// 前提（"从未判决"），靠列默认只是巧合——默认值一改、或某次迁移把
	// DEFAULT 写成别的数，V5/V11 就会静默漂移而没有任何门禁红。
	// 0 值入参（绝大多数调用方）同样落 1：E 是**系统生成**的只读事实，不是
	// 可写声明表里的字段（domain.AccountFieldSpecs 没有它），调用方无权指定。
	epoch := a.FailureEpoch
	if epoch == 0 {
		epoch = 1
	}
	b = b.SetFailureEpoch(epoch)
	// Explicit enabled 落库：创建收口恒给出显式值（默认 true、显式 false
	// 生效），零值不再静默转默认。
	row, err := b.Save(ctx)
	if err != nil {
		return nil, err
	}
	created := toDomainAccount(row)
	if err := r.expandProxies(ctx, []*domain.Account{created}); err != nil {
		return nil, err
	}
	return created, nil
}

// 读契约（spec-proxy-pool §3.6，C2 之后由本层独占）：返回体的 `Proxy` 已按**调用方 scope**
// 展开（`expandProxies`）；调用方看不见的代理不会出现，故 `ProxyID != nil` 而 `Proxy == nil`
// 即「绑定缺失/不可见」。上层（handler）只投影这两个字段，不再重判可见性。
func (r *AccountRepo) GetAccount(ctx context.Context, id int64) (*domain.Account, error) {
	// 作用域 AND 进 WHERE（供应商面越域 id ⇒ 0 行 ⇒ ErrNotFound/404，不泄漏存在性）。
	row, err := r.client.Account.Query().
		Where(account.IDEQ(id)).
		Where(accountOwnerPred(domain.AccountScopeFrom(ctx))...).
		Only(ctx)
	if err != nil {
		return nil, errMissingID(err, id)
	}
	return r.accountWithProxy(ctx, toDomainAccount(row))
}

// GetAccountWithTemplate 沿用 GetAccount 的出口展示契约。已删账号只返回历史和模板，
// 不展开出口，不投影凭据。
func (r *AccountRepo) GetAccountWithTemplate(ctx context.Context, id int64) (*domain.Account, error) {
	owner := accountOwnerPred(domain.AccountScopeFrom(ctx))
	// eager-load 是独立语句，取材料时再次核对存活与归属。
	live := append(owner, account.DeletedAtIsNil())
	row, err := r.client.Account.Query().Where(account.IDEQ(id)).Where(owner...).
		WithTemplate(func(q *ent.TemplateQuery) {
			q.WithExt(func(ext *ent.TemplateExtQuery) { ext.Select(templateext.FieldStripImageTools) })
		}).WithExt(func(q *ent.AccountExtQuery) { q.Where(accountext.HasAccountWith(live...)) }).Only(ctx)
	if err != nil {
		return nil, errMissingID(err, id)
	}
	d := toDomainAccount(row)
	// 账号侧 ext 边的唯一 eager-load 调用点（WithExt 只在本函数）：投影搬到这里，
	// mapper 不再碰 Ext（spec 修正 1）。读契约仍带 ext——不许删 .WithExt()。
	ext, err := projectAccountExtEdge(d, row)
	if err != nil {
		return nil, err
	}
	d.Ext = ext
	return r.accountWithProxy(ctx, d)
}

// projectAccountExtEdge 把账号侧 ext 边投影成 domain.AccountExt。模板是 Responses
// provider 时先断言 BPS 位一致：不一致是**唯一**允许上抛的投影错误
// （ErrCredentialTypeMismatch）；其余投影错误（坏 installation_id / validateBPSExt
// 失败）沿用旧 mapper 的语义——Ext = nil、不报错，让 rule_persist 之类的判决照常
// 落库（spec 修正 4：错误面不许扩大）。
func projectAccountExtEdge(d *domain.Account, row *ent.Account) (*domain.AccountExt, error) {
	if row == nil || row.DeletedAt != nil || len(row.Edges.Ext) == 0 {
		return nil, nil
	}
	e := row.Edges.Ext[0]
	ext := accountExtColumns(e)
	var tplType *credential.Type
	if d != nil && d.Template != nil {
		tplType = &d.Template.CredentialType
	}
	if err := projectExtIdentity(ext, e.CodexIdentity, tplType); err != nil {
		if errors.Is(err, ErrCredentialTypeMismatch) {
			return nil, err
		}
		return nil, nil
	}
	return ext, nil
}

// 读契约（spec-proxy-pool §3.6，C2 之后由本层独占）：返回体的 `Proxy` 已按**调用方 scope**
// 展开（`expandProxies`）；调用方看不见的代理不会出现，故 `ProxyID != nil` 而 `Proxy == nil`
// 即「绑定缺失/不可见」。上层（handler）只投影这两个字段，不再重判可见性。
func (r *AccountRepo) ListAccounts(ctx context.Context, q ListQuery) ([]*domain.Account, int64, error) {
	// 软删除：列表默认过滤已删（count 同谓词——pred 复用）；GET 单个不过滤。
	pred := r.client.Account.Query().Where(account.DeletedAtIsNil()).Where(accountOwnerPred(domain.AccountScopeFrom(ctx))...)
	if q.Name != "" {
		pred = pred.Where(account.NameContainsFold(q.Name))
	}
	if q.TemplateID > 0 {
		pred = pred.Where(account.TemplateIDEQ(q.TemplateID))
	}
	if q.Enabled != nil {
		pred = pred.Where(account.EnabledEQ(*q.Enabled))
	}
	// 分组三态（spec 2026-11-17 §1.2，唯一判据点）：nil = 不过滤；&0 = 未分组
	// （没有任何分组）；&n>0 = 命中该分组。谓词只认「account_groups 里有行」：
	// 「软删分组 + 活跃账号」的正常路径**不可达**（删分组前过 checkGroupEmpty，
	// internal/service/group.go:121,172——组内还有未软删账号即 409；本查询又恒带
	// DeletedAtIsNil()）。若历史数据真有这种悬挂行，同样按「有行即算有组」处理，
	// 不为它加特例。
	if q.AccountGroupID != nil {
		if *q.AccountGroupID == 0 {
			pred = pred.Where(account.Not(account.HasGroups()))
		} else {
			pred = pred.Where(account.HasGroupsWith(group.IDEQ(*q.AccountGroupID)))
		}
	}
	total, err := pred.Count(ctx)
	if err != nil {
		return nil, 0, err
	}
	order, err := sortOrder(q, accountSortFields)
	if err != nil {
		return nil, 0, err
	}
	if q.Limit <= 0 {
		q.Limit = 20
	}
	if q.Offset < 0 {
		q.Offset = 0
	}
	rows, err := pred.WithTemplate().Order(order).Offset(q.Offset).Limit(q.Limit).All(ctx)
	if err != nil {
		return nil, 0, err
	}
	out := make([]*domain.Account, 0, len(rows))
	for _, row := range rows {
		out = append(out, toDomainAccount(row))
	}
	if err := r.expandProxies(ctx, out); err != nil {
		return nil, 0, err
	}
	return out, int64(total), nil
}

// AccountResource is a page-local proof, never an account or credential projection.
type AccountResource struct {
	TemplateID     int64
	CredentialType credential.Type
	BindingID      int64 `json:"-"` // zero for ordinary capacity, including legacy static extensions
}

// ListAccountResources rechecks the page's scope, liveness and template in
// the same statement as ownership of the extension. Missing rows stay absent.
func (r *Repository) ListAccountResources(ctx context.Context, ids []int64) (map[int64]AccountResource, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	if len(ids) > 200 { // one account page (httpface.ClampLimit)
		return nil, ErrInvalidInput
	}
	query := `SELECT a.id, a.template_id, t.credential_type, t.deleted_at IS NOT NULL, e.id, COALESCE(e.credential_type,'')
		FROM accounts a JOIN templates t ON t.id=a.template_id
		LEFT JOIN account_exts e ON e.account_id=a.id
		WHERE a.deleted_at IS NULL AND a.id=ANY($1::bigint[])`
	args := []any{ids}
	if scope := domain.AccountScopeFrom(ctx); scope.Set {
		query += ` AND a.supplier_user_id = $2`
		args = append(args, scope.OwnerUID)
	}
	rows := &entsql.Rows{}
	if err := r.driver.Query(ctx, query, args, rows); err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make(map[int64]AccountResource, len(ids))
	for rows.Next() {
		var id int64
		var resource AccountResource
		var templateDeleted bool
		var binding *int64
		var extType credential.Type
		if err := rows.Scan(&id, &resource.TemplateID, &resource.CredentialType, &templateDeleted, &binding, &extType); err != nil {
			return nil, err
		}
		if _, duplicate := out[id]; duplicate || templateDeleted || !resource.CredentialType.Valid() {
			return nil, ErrInvalidInput
		}
		if binding != nil && resource.CredentialType.ValidAccountExt() {
			if *binding <= 0 || assertExtCredentialType(resource.CredentialType, extType) != nil {
				return nil, ErrInvalidInput
			}
			resource.BindingID = *binding
		}
		out[id] = resource
	}
	return out, rows.Err()
}

// accountWithProxy 单读的出口展开包装（展开规则只有 expandProxies 一处）。
func (r *AccountRepo) accountWithProxy(ctx context.Context, a *domain.Account) (*domain.Account, error) {
	if a.DeletedAt != nil {
		// 保留历史及原归属、代际，升级前残留的运行配置不再有效。
		a.UpstreamKey = ""
		return a, a.SetProxyIDs(nil)
	}
	if err := r.expandProxies(ctx, []*domain.Account{a}); err != nil {
		return nil, err
	}
	return a, nil
}

// expandProxies 一页的首项与尾项一次查询；不可见、缺失的条目保留 nil 槽，
// 真实 ID 序列不压缩。handler 只回显已展开的成员。
//
// **可见性判定只在这里**（C2/S6）：handler 的投影只问"展开了吗"，不重判 owner。
//
// **展开必须 scope-aware**（本阶段最容易做错的一处）：可见性谓词复用 proxyOwnerPred
// ——无 scope（管理员）⇒ 指向的行存在就展开；供应商 scope ⇒ 只有
// `owner_uid = scope.OwnerUID` 的行才展开，平台代理（`owner_uid IS NULL`）即使被
// 管理员绑到该供应商的账号上，也**不展开**（Proxy 保持 nil）。「看不见就是看不见」：
// 绑定事实（proxy_id 列）不因此改写，只是不装配回显——与「绑定指向已软删/不存在行
// ⇒ nil」是同一个形状（调用方一律按「绑定缺失」处理）。
//
// 不在这里算可用性（§4.1：`routable` 是**快照事实**，唯一派生点是 scheduler 的
// `newSnapshotStatic`：enabled + 绑定可用性）；归属与可见性同样**不进任何键**。
func (r *AccountRepo) expandProxies(ctx context.Context, accs []*domain.Account) error {
	ids := make([]int64, 0, len(accs))
	seen := make(map[int64]struct{}, len(accs))
	for _, a := range accs {
		if a == nil {
			continue
		}
		for _, id := range a.ProxyIDs() {
			if _, dup := seen[id]; !dup {
				seen[id] = struct{}{}
				ids = append(ids, id)
			}
		}
	}
	if len(ids) == 0 {
		return nil
	}
	rows, err := r.client.Proxy.Query().
		Where(proxy.IDIn(ids...), proxy.DeletedAtIsNil()).
		Where(proxyOwnerPred(domain.AccountScopeFrom(ctx))...).
		All(ctx)
	if err != nil {
		return err
	}
	byID := make(map[int64]domain.Proxy, len(rows))
	for _, row := range rows {
		byID[row.ID] = toDomainProxy(row)
	}
	// 与只读快照不同，管理面每个账号各持一份，避免同页复用可变对象。
	lookup := func(id int64) *domain.Proxy {
		p, ok := byID[id]
		if !ok {
			return nil
		}
		return &p
	}
	for _, a := range accs {
		expandAccountProxy(a, lookup)
	}
	return nil
}

func (r *AccountRepo) DeleteAccount(ctx context.Context, id int64) error {
	return r.DeleteAccountsBatch(ctx, []int64{id})
}

// SetAccountGroups 替换账号的全部分组（替换语义：给定集合 = 账号全部分组；
// 空数组 = 清空）。M2M 操作不一定更新父行，必须显式锁住同一存活且有权的账号，
// 直至边变更提交。创建 / 导入经 txDriver 复用外层事务，不推进创建版本。
func (r *AccountRepo) SetAccountGroups(ctx context.Context, accountID int64, groupIDs []int64) error {
	return withWriteTx(ctx, r.driver, func(client *ent.Client, driver dialect.Driver) error {
		if err := lockLiveAccount(ctx, driver, accountID); err != nil {
			return err
		}
		if len(groupIDs) > 0 {
			if err := checkGroupExist(ctx, client.Group.Query, groupIDs); err != nil {
				return err
			}
		}
		return setAccountGroupsLocked(ctx, client, accountID, groupIDs)
	})
}

func setAccountGroupsLocked(ctx context.Context, client *ent.Client, accountID int64, groupIDs []int64) error {
	return client.Account.UpdateOneID(accountID).ClearGroups().AddGroupIDs(groupIDs...).Exec(ctx)
}

// GetAccountGroups 读取账号的全部分组 id（编辑回显专用端点数据源；
// 不 eager-load，GetAccount/ListAccounts 读路径不加 groups edge）。
// 账号是否存在由调用方（service.GetAccountGroups 先 GetAccount）负责——
// 本方法对不存在账号返回空集而非错误。
func (r *AccountRepo) GetAccountGroups(ctx context.Context, accountID int64) ([]int64, error) {
	ids, err := r.client.Account.Query().
		Where(account.ID(accountID), account.DeletedAtIsNil()).
		Where(accountOwnerPred(domain.AccountScopeFrom(ctx))...).
		QueryGroups().
		IDs(ctx)
	if err == nil && ids == nil {
		ids = []int64{}
	}
	return ids, err
}

// SetAccountFailed 幂等写账号失效（SDK 接入——统一失效回调处理链第一步）：
// failed_at + last_error（失效原因文本，复用既有 last_error
// 2026-08-13：两原因字段并存会漂移；失效后账号摘除不再被调度 → caller.go
// 的普通失败写点不会覆盖失效原因，复用安全）首写生效——failed_at 已置（首次
// 上报）→ 0 行不覆盖（保持首次失效时刻与原因；重复上报不重复写；恢复由
// 管理面清 failed_at + last_error）。**空 reason 不清旧值**（
// 空原因上报不触碰既有 last_error——保持"最近错误"审计语义）。failed_at
// 即摘除的持久化事实：调度器快照装载经 runtimeStatusFor 置运行时 disabled；
// 管理面手动禁用 = enabled=false（语义分离，两者可并存）。
// 账号不存在 → 0 行不报错（审计性写入，无对象可写；调度摘除亦会因快照外账号 no-op）。
//
// **推进判决代际 E（+1），但不加 E/K guard**（spec §4.1 表）：本方法是无围栏能力的
// 降级装配里的唯一持久化出口，加围栏会改变降级语义。但"凡能让 failed_at 变化的写面
// 都必须推进 E"是闭环不变量——漏掉它会让 failed_at 与 E 失配，围栏静默失效。
// 幂等由 failed_at IS NULL 守卫：0 行不推进 E（没落判决就没有新代际）。
//
// **owner 谓词与同文件的 FailAccountCAS / RecoverAccountCAS 一致**：本方法虽无
// K/E 围栏，但它是一个**写面**（写 failed_at/last_error/E）——作用域注入时越域 id
// 必须 0 行，否则供应商面能改写不属于自己的账号。缺这一条不是"少一层新鲜度检查"，
// 而是跨租户写漏洞（§2.5：禁止先取行再应用层比归属）。0 行仍不报错（与"账号不存在"
// 同款审计性语义），只是不落任何字段。
func (r *AccountRepo) SetAccountFailed(ctx context.Context, id int64, failedAt time.Time, reason string) error {
	u := r.client.Account.Update().
		Where(account.IDEQ(id), account.DeletedAtIsNil(), account.FailedAtIsNil()).
		Where(accountOwnerPred(domain.AccountScopeFrom(ctx))...).
		AddFailureEpoch(1).
		SetFailedAt(failedAt)
	if reason != "" {
		u = u.SetLastError(reason)
	}
	_, err := u.Save(ctx)
	return err
}

// ErrStaleRevision CAS 失效：期望 revision 已过期。
//
// canonical 在 internal/storeerr，本处只许同值别名（理由同 batch.go 的 ErrConflict）。
// 它与 ErrStaleIdentityRevision 是**不同**的 CAS 轴，errors.Is 分支靠文案后缀区分。
var ErrStaleRevision = storeerr.ErrStaleRevision

// ErrStaleIdentityRevision 失效路径 CAS 失效：期望 identity_revision（K）
// 已过期。失效事件携带它被计算时所见的 K；K 只由管理面身份写入推进，
// 故 stale 在此意味着"身份已授权变更，旧判决作废"——与 C 前置条件的
// ErrStaleRevision（"客户端令牌过期"）语义不同，不得混用（errors.Is
// 分支靠它区分 K 陈旧与 C 陈旧）。
var ErrStaleIdentityRevision = storeerr.ErrStaleIdentityRevision

// FailAccountCAS 判决 fenced 失效：guard 判决身份 (K, E) 并原子推进 C 与 E，
// 设置 failed_at/last_error/failure_source。
//
// 只在作用域内存活父行上执行（含幂等回读），另有三个条件：
//   - identity_revision = expectedIdentityRevision（K）：身份变了吗。只覆盖"换凭据"
//     这一种作废；
//   - failure_epoch = expectedFailureEpoch（E）：判决环境第几代。recover 成功会 +1，
//     故"recover 之后到达的旧事件"在这里被拒——这是本方法存在的**唯一**新鲜度围栏；
//   - failed_at IS NULL：**幂等**，不是新鲜度判据。已失效账号重复上报不再推进代际、
//     不二次改写失败字段（返回 nil no-op）。它单独成立时无法区分"从未失效"与
//     "失效过但被恢复了"——后者正是必须判 stale 的场景，所以不能只靠它。
//
// 非对称更新（必须 pin 住）：guard 的是 K/E，被推进的是 C/E。C 必须用相对自增
// AddLifecycleRevision(1)：guard 不钉住 C，SetLifecycleRevision(
// expectedRevision+1) 会把 expected（一个 K 值）写进 C——C 同时是客户端
// CAS 令牌与重编译水位，回退/错写会同时破坏两者。E 同款：AddFailureEpoch(1)。
//
// K 本身在此不推进：失效是运行时观测写入，不是管理面身份写入（§2.1）；
// 身份未变 ⇒ 在途工件的 (I,K) 身份延续，C/E+1 只提供"被改过"的水位信号。
//
// 0 行命中回读区分（一次 PK 读，冷面）：**四条件同时**成立才判幂等——已失效、
// K 仍是同一代、E 恰好是我这条落下的那一格（expectedEpoch+1）、来源相同。
// E 在每次成功时 +1，故"落库前的 E"就是这条判决的序号，回读 E == expectedEpoch+1
// 即在问"我这条是不是刚落的那一格"。缺任一条（K 陈旧 / E 已被 recover 或后来的
// 判决推过 / 跨来源顶替 / 缺行 / 回读故障——保守按 stale 处理）→ ErrStaleIdentityRevision。
func (r *AccountRepo) FailAccountCAS(ctx context.Context, id int64, expectedIdentityRevision, expectedFailureEpoch int64, source string, failedAt time.Time, reason string) error {
	u := r.client.Account.Update().
		Where(account.IDEQ(id), account.DeletedAtIsNil(), account.IdentityRevisionEQ(expectedIdentityRevision),
			account.FailureEpochEQ(expectedFailureEpoch), account.FailedAtIsNil()).
		Where(accountOwnerPred(domain.AccountScopeFrom(ctx))...).
		AddLifecycleRevision(1).
		AddFailureEpoch(1).
		SetFailedAt(failedAt).
		SetFailureSource(source)
	if reason != "" {
		u = u.SetLastError(reason)
	}
	n, err := u.Save(ctx)
	if err != nil {
		return err
	}
	if n == 0 {
		// 幂等守卫命中（同 K、同 E 落下的一格、同来源、已失效）→ 成功 no-op：
		// 不推 C/E、不改写。其余一律 stale。
		applied, err := r.client.Account.Query().
			Where(account.IDEQ(id), account.DeletedAtIsNil(), account.FailedAtNotNil(),
				account.IdentityRevisionEQ(expectedIdentityRevision), account.FailureEpochEQ(expectedFailureEpoch+1),
				account.FailureSourceEQ(source)).
			Where(accountOwnerPred(domain.AccountScopeFrom(ctx))...).Exist(ctx)
		if err == nil && applied {
			return nil
		}
		return fmt.Errorf("%w: id=%d expected identity revision %d failure epoch %d stale",
			ErrStaleIdentityRevision, id, expectedIdentityRevision, expectedFailureEpoch)
	}
	return nil
}

// RecoverAccountCAS 生命周期 fenced 恢复：CAS expectedRevision 并 +1，清除
// failed_at/last_error/failure_source，**并推进判决代际 E（+1）**——恢复的语义是
// "以前所有判决作废"，E+1 就是这句话的持久化表达：recover 之后到达的旧事件带着
// 恢复前的 E，FailAccountCAS 的 E guard 因此必然拒绝它。
//
// E 不进 guard：C 已是客户端 CAS 令牌（两个并发 recover 后者必然 stale）；E 是这里
// **被推进**的量，把被写的量放进 guard 只会让语义更难读，没有额外保护。
//
// 0 行：同一存活与作用域谓词下仍存在才是 revision 冲突。
func (r *AccountRepo) RecoverAccountCAS(ctx context.Context, id int64, expectedRevision int64) error {
	live := append(accountOwnerPred(domain.AccountScopeFrom(ctx)), account.IDEQ(id), account.DeletedAtIsNil())
	n, err := r.client.Account.Update().Where(live...).
		Where(account.LifecycleRevisionEQ(expectedRevision)).
		SetLifecycleRevision(expectedRevision + 1).
		AddFailureEpoch(1).
		ClearFailedAt().ClearLastError().ClearFailureSource().
		Save(ctx)
	if err != nil {
		return err
	}
	if n == 0 {
		present, err := r.client.Account.Query().Where(live...).Exist(ctx)
		if err != nil {
			return err
		}
		if !present {
			return fmt.Errorf("%w: id=%d missing", ErrNotFound, id)
		}
		return fmt.Errorf("%w: id=%d expected revision %d stale", ErrStaleRevision, id, expectedRevision)
	}
	return nil
}
