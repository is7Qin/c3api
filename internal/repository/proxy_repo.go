// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package repository

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"entgo.io/ent/dialect"
	entsql "entgo.io/ent/dialect/sql"
	"entgo.io/ent/dialect/sql/sqlgraph"

	"github.com/is7qin/c3api/internal/credential"
	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/internal/ent"
	"github.com/is7qin/c3api/internal/ent/account"
	"github.com/is7qin/c3api/internal/ent/predicate"
	"github.com/is7qin/c3api/internal/ent/proxy"
)

// ProxyRepo 出口代理条目的持久面（spec-proxy-pool §3.1/§6.1）。表是扁平的：没有
// edge、没有外键，绑定关系在 accounts 的首项和有序尾项，删除全是软删——故 DB 级联
// 永不触发，解绑由 DeleteProxy 在**同一事务**内显式完成。
type ProxyRepo struct {
	client *ent.Client
	driver dialect.Driver
}

// proxyOwnerPred 归属作用域谓词（spec-proxy-pool §3.6，D7 = C 模式）：供应商面
// （scope.Set）只看得见**自己的**条目（`owner_uid = scope.OwnerUID`）；管理面缺省
// （Set=false）⇒ 空谓词（全量，行为不变）。与账号面的 accountOwnerPred 同形态：作用域
// **显式入参**、调用方从 ctx 提取一次，AND 进 SQL——而不是「先按 id 取行、再应用层比
// 归属」（§2.5 禁的 TOCTOU）。
//
// NULL 语义正好是 spec 要的：`owner_uid = X` 对 NULL 恒 unknown ⇒ 平台代理在任何
// Set 作用域下都**不匹配**（平台池不是公共池：供应商既看不到也绑不上），不需要额外
// 写 IS NULL 分支。
func proxyOwnerPred(scope domain.AccountScope) []predicate.Proxy {
	if scope.Set {
		return []predicate.Proxy{proxy.OwnerUID(scope.OwnerUID)}
	}
	return nil
}

// ProxyFields 代理条目的**可写列**（创建与更新共用）：不含探测四列（at/ok/error/ip）、
// 不含归属、不含时间戳与 id。那四项各有唯一的产生方式——探测四列只由 WriteProxyProbe
// 写、归属只由调用方的 scope 钉、时间戳由列默认、id 自增。
//
// 为什么要有这个类型：此前创建/更新都拿完整的 `domain.Proxy` 当入参，"哪些字段真的
// 会被写"只能靠注释宣布（"p.Username 在更新面被忽略"）——调用方看不出边界，看漏了也
// 没有报错。把边界写进类型之后，越界的写是**编译错误**，而不是静默忽略。
type ProxyFields struct {
	Name    string
	Scheme  domain.ProxyScheme
	Host    string
	Port    int
	Enabled bool
	Remark  string // 空 ⇒ 落 NULL
}

// ProxyCreate 创建入参：凭据是**值**（空串即无认证，落 NULL）。
//
// 归属不在入参里（§3.6）：供应商面（scope.Set）恒落 `owner_uid = scope.OwnerUID`，
// 管理面（无 scope）恒落 NULL = 平台代理。即「谁能创建，谁就拥有」这唯一事实——
// forge 一个 owner 把私池写成别人的、或把私池写成平台代理，在这个类型下无法表达。
type ProxyCreate struct {
	ProxyFields
	Username string
	Password string
}

// ProxyUpdate 更新入参：**id + 可写列 + 凭据三态**。凭据是唯一需要三态的列对
// （nil = 该列不进 SET）——理由见 ProxyCredential。
type ProxyUpdate struct {
	ID int64
	ProxyFields
	Credential ProxyCredential
}

// CreateProxy 新建条目，返回新 id。name 唯一冲突映射为 ErrConflict（与 template/
// group 同款：先读既有做法——不新造错误类型，service 侧映射 409）。
//
// 归属（§3.6）由**作用域钉死**，见 ProxyCreate 注释。
func (r *ProxyRepo) CreateProxy(ctx context.Context, in ProxyCreate) (int64, error) {
	b := r.client.Proxy.Create().
		SetName(in.Name).
		SetScheme(string(in.Scheme)).
		SetHost(in.Host).
		SetPort(in.Port).
		SetEnabled(in.Enabled)
	if scope := domain.AccountScopeFrom(ctx); scope.Set {
		b = b.SetOwnerUID(scope.OwnerUID)
	}
	// 认证与备注：空 = 无（落 NULL）。
	if in.Username != "" {
		b = b.SetUsername(in.Username)
	}
	if in.Password != "" {
		b = b.SetPassword(in.Password)
	}
	if in.Remark != "" {
		b = b.SetRemark(in.Remark)
	}
	row, err := b.Save(ctx)
	if err != nil {
		if sqlgraph.IsUniqueConstraintError(err) {
			return 0, fmt.Errorf("%w: name=%q", ErrConflict, in.Name)
		}
		return 0, err
	}
	return row.ID, nil
}

// ListProxies 在同一归属和搜索谓词上计数、分页。nil 保留启动检查和无参数 API 的全量升序读。
func (r *ProxyRepo) ListProxies(ctx context.Context, q *ListQuery) ([]domain.Proxy, int64, error) {
	pred := r.client.Proxy.Query().
		Where(proxy.DeletedAtIsNil()).
		Where(proxyOwnerPred(domain.AccountScopeFrom(ctx))...)
	var total int
	if q == nil {
		pred.Order(ent.Asc(proxy.FieldID))
	} else {
		if term := strings.TrimSpace(q.Name); term != "" {
			pred.Where(proxy.Or(proxy.NameContainsFold(term), proxy.HostContainsFold(term)))
		}
		var err error
		total, err = pred.Count(ctx)
		if err != nil {
			return nil, 0, err
		}
		pred.Order(ent.Desc(proxy.FieldID)).Offset(q.Offset).Limit(q.Limit)
	}
	rows, err := pred.All(ctx)
	if err != nil {
		return nil, 0, err
	}
	if q == nil {
		total = len(rows)
	}
	out := make([]domain.Proxy, 0, len(rows))
	for _, row := range rows {
		out = append(out, toDomainProxy(row))
	}
	return out, int64(total), nil
}

// GetProxy 取单个条目：**已软删视同不存在**（ErrNotFound）——与列表同谓词，
// 避免「列表看不到、GET 拿得到」的错位。作用域同样 AND 进 WHERE：越域与不存在
// **不可区分**，一律 ErrNotFound（404 不泄露「别人有这条代理」）。
func (r *ProxyRepo) GetProxy(ctx context.Context, id int64) (domain.Proxy, error) {
	row, err := r.client.Proxy.Query().
		Where(proxy.IDEQ(id), proxy.DeletedAtIsNil()).
		Where(proxyOwnerPred(domain.AccountScopeFrom(ctx))...).
		Only(ctx)
	if err != nil {
		return domain.Proxy{}, errMissingID(err, id)
	}
	return toDomainProxy(row), nil
}

// ProxyCredential 代理条目的**凭据列**写面：两列都是三态（nil = 不变；&"" = 清空；
// &v = 落值）。
//
// 为什么两列一起三态而不是只给 password：它们是**同一对**凭据，"不变"必须同样原子。
// 只给 password 三态、让 username 走"先读旧值再整体写回"，就把 read-modify-write
// 窗口留给了 username——并发的另一次改凭据会被这次用读到的旧值静默回滚，而调用方
// 以为自己只是改了个备注。两个同类型指针并排也容易写反，故用命名结构体。
type ProxyCredential struct {
	Username *string
	Password *string
}

// applyProxySecret 把凭据三态落到 UPDATE 的 SET 列表：非 nil 的列才出现，
// nil 的列根本不进语句 ⇒ 数据库层面"不变"，与并发写不冲突。
func applyProxySecret(u *ent.ProxyUpdate, c ProxyCredential) {
	if c.Username != nil {
		if *c.Username == "" {
			u.ClearUsername()
		} else {
			u.SetUsername(*c.Username)
		}
	}
	if c.Password != nil {
		if *c.Password == "" {
			u.ClearPassword()
		} else {
			u.SetPassword(*c.Password)
		}
	}
}

// UpdateProxy 全量更新可写列 + **凭据三态**（见 ProxyCredential）。三态在
// **同一条 UPDATE** 语句里表达（非 nil 的列才进 SET），故不需要「先读旧值再整体
// 写回」——后者有 read-modify-write 窗口：并发的另一次改凭据会被这次写回用读到的
// 旧值覆盖（静默回滚），而 spec §6.1 的 PUT 语义要求三态原子。
//
// 入参是 ProxyUpdate：可写列由类型给出，**探测四列根本不在里面**——于是"PUT 不能把
// 上一次探测结论静默抹成从未探测"不再是一条要靠注释维持的纪律（探测结论是运维唯一
// 的现场证据，不能因为改个备注而丢；出口 IP 同理）。
//
// 其余可写列按入参整体覆盖（幂等、不依赖旧值）。软删行视同不存在；name 撞其它
// 存活/已软删条目一律 ErrConflict（唯一索引不含 deleted_at——与 template 同语义）。
// UpdatedAt 由列默认/更新默认处理，不在入参里。
func (r *ProxyRepo) UpdateProxy(ctx context.Context, in ProxyUpdate) error {
	u := r.client.Proxy.Update().
		Where(proxy.IDEQ(in.ID), proxy.DeletedAtIsNil()).
		Where(proxyOwnerPred(domain.AccountScopeFrom(ctx))...).
		SetName(in.Name).
		SetScheme(string(in.Scheme)).
		SetHost(in.Host).
		SetPort(in.Port).
		SetEnabled(in.Enabled)
	// 凭据两列的三态在同一语句里落值（nil 的列不进 SET ⇒ 不变）。
	applyProxySecret(u, in.Credential)
	if in.Remark != "" {
		u = u.SetRemark(in.Remark)
	} else {
		u = u.ClearRemark()
	}
	n, err := u.Save(ctx)
	if err != nil {
		if sqlgraph.IsUniqueConstraintError(err) {
			return fmt.Errorf("%w: name=%q", ErrConflict, in.Name)
		}
		return err
	}
	if n == 0 {
		return fmt.Errorf("%w: id=%d missing", ErrNotFound, in.ID)
	}
	return nil
}

type deletedProxyBinding struct {
	owner int64
	ids   []int64
}

type proxyReferences struct {
	accounts, templates []int64
	liveMulti           bool
	deleted             []deletedProxyBinding
}

// 包含软删账号和任一位置的引用。第二次扫描只需复核 ID 集合，不能持代理锁补锁账号。
func readProxyReferences(ctx context.Context, driver dialect.Driver, id int64, lock bool) (proxyReferences, error) {
	const from = ` FROM accounts WHERE proxy_id = $1 OR additional_proxy_ids @> jsonb_build_array($1::bigint) ORDER BY id`
	query := `SELECT id` + from
	if lock {
		query = `SELECT id, template_id, deleted_at IS NULL AND jsonb_array_length(additional_proxy_ids) > 0,
			COALESCE(supplier_user_id,0), CASE WHEN deleted_at IS NOT NULL THEN jsonb_build_array(proxy_id) || additional_proxy_ids END` + from + ` FOR UPDATE`
	}
	var refs proxyReferences
	rows := &entsql.Rows{}
	if err := driver.Query(ctx, query, []any{id}, rows); err != nil {
		return refs, err
	}
	defer rows.Close()
	for rows.Next() {
		var aid, tid, owner int64
		var multi bool
		var old []byte
		if !lock {
			if err := rows.Scan(&aid); err != nil {
				return refs, err
			}
			refs.accounts = append(refs.accounts, aid)
			continue
		}
		if err := rows.Scan(&aid, &tid, &multi, &owner, &old); err != nil {
			return refs, err
		}
		refs.accounts = append(refs.accounts, aid)
		refs.templates = append(refs.templates, tid)
		refs.liveMulti = refs.liveMulti || multi
		if old != nil {
			var ids []int64
			if err := json.Unmarshal(old, &ids); err != nil {
				return refs, ErrConflict
			}
			if _, err := domain.RequestedProxyIDs(nil, &ids); err != nil {
				return refs, ErrConflict
			}
			refs.deleted = append(refs.deleted, deletedProxyBinding{owner: owner, ids: ids})
		}
	}
	return refs, rows.Err()
}

// DeleteProxy 与改绑同序锁账号、模板、代理。等待期间有新引用则回滚重算；
// 存活多出口拒删；旧账号必须能整组释放。纯改线推进 C/K，保留 BPS 持久代际。
func (r *ProxyRepo) DeleteProxy(ctx context.Context, id int64) error {
	scope := domain.AccountScopeFrom(ctx)
	visible := func(client *ent.Client) *ent.ProxyQuery {
		return client.Proxy.Query().Where(proxy.DeletedAtIsNil()).Where(proxyOwnerPred(scope)...)
	}
	if _, err := visible(r.client).Where(proxy.IDEQ(id)).OnlyID(ctx); err != nil {
		return errMissingID(err, id)
	}
	stale := errors.New("proxy references changed")
	for attempt := 0; ; attempt++ {
		err := withWriteTx(ctx, r.driver, func(client *ent.Client, driver dialect.Driver) error {
			locked, err := readProxyReferences(ctx, driver, id, true)
			if err != nil {
				return err
			}
			if err := lockTemplateWrites(ctx, driver, locked.templates); err != nil {
				return err
			}
			// 只锁可见项并只取归属；任一旧绑定有不可见或缺失项，整笔拒绝。
			ids := []int64{id}
			for _, binding := range locked.deleted {
				ids = append(ids, binding.ids...)
			}
			byID := make(map[int64]*ent.Proxy)
			for _, chunk := range chunkIDs(sortedUniqueIDs(ids), inChunkSize) {
				rows, err := visible(client).Where(proxy.IDIn(chunk...), func(s *entsql.Selector) { s.ForUpdate() }).
					Order(ent.Asc(proxy.FieldID)).Select(proxy.FieldID, proxy.FieldOwnerUID).All(ctx)
				if err != nil {
					return err
				}
				for _, p := range rows {
					byID[p.ID] = p
				}
			}
			row := byID[id]
			if row == nil {
				return fmt.Errorf("%w: id=%d missing", ErrNotFound, id)
			}
			refs, err := readProxyReferences(ctx, driver, id, false)
			if err != nil {
				return err
			}
			if !slices.Equal(locked.accounts, refs.accounts) {
				return stale
			}
			if locked.liveMulti {
				return fmt.Errorf("%w: remove this proxy from multi-proxy accounts before deletion", ErrConflict)
			}
			for _, binding := range locked.deleted {
				for _, pid := range binding.ids {
					if p := byID[pid]; p == nil || !scope.CanBindProxy(p.OwnerUID, binding.owner) {
						return fmt.Errorf("%w: proxy bindings cannot be released", ErrConflict)
					}
				}
			}
			now := time.Now()
			if err := client.Proxy.UpdateOneID(id).SetDeletedAt(now).Exec(ctx); err != nil {
				return errMissingID(err, id)
			}
			// 只更新第一轮已经锁定的账号；私池仍只解绑其主的账号。
			for _, chunk := range chunkIDs(locked.accounts, inChunkSize) {
				targets := entsql.Dialect(driver.Dialect()).Select().From(entsql.Table(account.Table))
				account.IDIn(chunk...)(targets)
				if row.OwnerUID != nil {
					account.SupplierUserID(*row.OwnerUID)(targets)
				}
				u := entsql.Update(account.Table).FromSelect(targets).
					SetNull(account.FieldProxyID).Set(account.FieldAdditionalProxyIds, "[]").Set(account.FieldUpdatedAt, now).
					Add(account.FieldLifecycleRevision, 1).Add(account.FieldIdentityRevision, 1).
					Set(account.FieldBpsAuthEpoch, entsql.ExprFunc(func(b *entsql.Builder) {
						b.WriteString("CASE WHEN template_id IN (SELECT id FROM templates WHERE credential_type = ").
							Arg(string(credential.TypeBPS)).WriteString(") THEN COALESCE(bps_auth_epoch, identity_revision) END")
					}))
				if _, err := execUpdate(ctx, driver, u); err != nil {
					return err
				}
			}
			return nil
		})
		if !errors.Is(err, stale) {
			return err
		}
		if attempt >= maxOwnershipLockRelocks {
			return fmt.Errorf("%w: proxy bindings changed repeatedly; retry", ErrConflict)
		}
	}
}

// WriteProxyProbe 写回探测结论四元组（last_probe_at / ok / error / ip）——这四列
// 的**唯一**写点（全量 UpdateProxy 的入参里根本没有它们）。errText 由调用方脱敏
// （§5.2）；探测结果**不影响** Routable（§6.3：enabled 是唯一开关）。
//
// ip 与 errText 是**同一次**探测的结论，必须整行覆盖写：ip 传空即清空上一次的值
// （第二段失败不能留旧 IP 冒充本次结果）。不变量（§3.3 三态矩阵）：
//   - ok=false ⇒ errText 是 TCP 错误、ip 必为 "";
//   - ok=true && errText=="" ⇒ ip 是本次取到的出口 IP；
//   - ok=true && errText!="" ⇒ TCP 通但取出口 IP 失败（第二段），ip 必为 ""。
//
// 仓储只负责"把调用方给的四元组原样落库"，不推断第二段是否跑过。
func (r *ProxyRepo) WriteProxyProbe(ctx context.Context, id int64, at time.Time, ok bool, errText, ip string) error {
	n, err := r.client.Proxy.Update().
		Where(proxy.IDEQ(id), proxy.DeletedAtIsNil()).
		Where(proxyOwnerPred(domain.AccountScopeFrom(ctx))...).
		SetLastProbeAt(at).
		SetLastProbeOk(ok).
		SetLastProbeError(errText).
		SetLastProbeIP(ip).
		Save(ctx)
	if err != nil {
		return err
	}
	if n == 0 {
		return fmt.Errorf("%w: id=%d missing", ErrNotFound, id)
	}
	return nil
}

// ProxyBindingInfo 绑定校验所需的代理事实（spec-proxy-pool §3.6 的唯一绑定谓词）。
//
// 只有一个字段，因为绑定校验只认这一个事实：归属（决定「能不能绑」）。不返回凭据/地址：
// 绑定校验不需要出口规格，多给一个字段就多一处泄漏面。可用性开关（enabled）也不返回
// ——它**不参与谓词**（见 LookupProxyForBinding 注释），返回它就只是给调用方一次
// 「顺手用一下」的机会，而不是绑定判据的输入。
type ProxyBindingInfo struct {
	OwnerUID *int64 // nil = 平台代理（只有管理员可分配）
}

// LookupProxyForBinding 读存活行的归属；不存在/已软删 ⇒ ErrNotFound。**成功返回 = 行存活**，
// 字段只给归属：可用性（enabled）与出口规格都不在这里读——停用是运行期可用性，绑定是
// 权限事实，「先绑好、后启用」是正常运维顺序，可用性由 Routable 在装载期派生（§4.1）。
//
// **只 SELECT id + owner_uid**（字段投影）：窄 DTO 替代不了窄查询——取完整实体再只
// 用两个字段，凭据与地址照样被读进内存、进日志/panic 现场的引用面。存在性判定靠 id
// 被选中即可（`Only` 无行 ⇒ ErrNotFound）。
//
// **跨 scope 读取**（故意不带 proxyOwnerPred）：这里的语义是「能不能绑」，不是「能不能看」。
// 绑定校验必须能判断「这条代理是谁的」，判不了就会退化成静默的越权通路（管理员绑不了
// 私池、供应商绑得上别人的）。可见性由 ListProxies/GetProxy 的 scope 谓词负责——
// 注意 `proxyOwnerPred` 在**无 scope 时返回空谓词（看全部）**，所以"管理员只能看到平台
// 代理"不是这条读取要解决的问题，两个面各司其职。
func (r *ProxyRepo) LookupProxyForBinding(ctx context.Context, id int64) (ProxyBindingInfo, error) {
	row, err := r.client.Proxy.Query().
		Select(proxy.FieldID, proxy.FieldOwnerUID).
		Where(proxy.IDEQ(id), proxy.DeletedAtIsNil()).
		Only(ctx)
	if err != nil {
		return ProxyBindingInfo{}, errMissingID(err, id)
	}
	return ProxyBindingInfo{OwnerUID: row.OwnerUID}, nil
}
