// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package service

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/is7qin/c3api/internal/credential"
	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/internal/inputmodel"
	"github.com/is7qin/c3api/internal/notify"
	"github.com/is7qin/c3api/internal/repository"
	"github.com/is7qin/c3api/internal/scheduler"
	"github.com/is7qin/c3api/internal/storeerr"
	"github.com/is7qin/c3api/pkg/logx"
)

// resolveCreationOwner 代理绑定与落库共用这个归属；不改变调用者的权限作用域。
// 供应商面只能用 JWT 本人，管理面缺席为平台自有。目标资格由创建事务锁定 users 行复核。
func (s *Service) resolveCreationOwner(ctx context.Context, requested, proxyID *int64, proxyIDs *[]int64) (int64, error) {
	var owner int64
	if scope := domain.AccountScopeFrom(ctx); scope.Set {
		if requested != nil || scope.OwnerUID <= 0 {
			return 0, ErrInvalidInput
		}
		owner = scope.OwnerUID
	} else if requested != nil {
		if *requested <= 0 {
			return 0, ErrInvalidInput
		}
		owner = *requested
	}
	return owner, s.resolveBindableProxies(ctx, proxyID, proxyIDs, owner)
}

func setCreationProxies(a *domain.Account, id *int64, ids *[]int64) error {
	requested, err := domain.RequestedProxyIDs(id, ids)
	if err != nil || a.SetProxyIDs(requested) != nil {
		return ErrInvalidInput
	}
	return nil
}

// CreateAccount 账号创建：与 PATCH 共用同一三态字段模型（inputmodel.AccountPatch），
// 创建侧额外要求 Name 与 TemplateID 必须显式提供。写时默认：Enabled=true、
// UpstreamCostMultiplierBp=10000（×1）、CacheDomain/BaseURL=nil、无分组、
// MaxConcurrency=注入的默认并发、LifecycleRevision=IdentityRevision=1。
// 未提供的字段落默认；base_url/cache_domain 的 &"" 即 NULL（与默认一致）；
// 显式 enabled:false 生效。
func (s *Service) CreateAccount(ctx context.Context, p inputmodel.AccountPatch) (*domain.Account, error) {
	if p.Name == nil || *p.Name == "" {
		return nil, ErrInvalidInput
	}
	if p.TemplateID == nil || *p.TemplateID <= 0 {
		return nil, ErrInvalidInput
	}
	if err := validateAccountPatch(p); err != nil {
		return nil, err
	}
	tpl, err := s.store.GetTemplate(ctx, *p.TemplateID)
	if err != nil {
		return nil, mapRepoErr(err) // 模板缺 id → 404
	}
	// upstream_key 必填性按 provider capability：Codex/BPS OAuth 凭据走
	// account_ext，可空；静态-key provider 才要求 upstream_key。
	key := ""
	if p.UpstreamKey != nil {
		key = *p.UpstreamKey
	}
	if key == "" && tpl.CredentialType.UsesStaticKey() {
		return nil, ErrInvalidInput
	}
	if tpl.CredentialType.LoginOnly() {
		// 登录专属类型（BPS 设备码 / SIWC）只能由各自登录流程创建：通用创建面
		// 建出的行没有任何可用凭据。判据读 credential 的能力位，**不写**
		// `t == TypeBPS || t == TypeSIWC` 的字面量分支（新增登录专属类型时这里
		// 不该再有第二处编辑点）。
		//
		// 文案按类型分流：BPS 那一句是既有契约（spec F18 逐字引用），SIWC 必须指向
		// 自己的登录入口——两类共用一句会把操作者指向错误的续期动作。表外/未来
		// 登录专属类型落到通用文案（仍然点名该类型的登录流程）。
		switch tpl.CredentialType {
		case credential.TypeBPS:
			return nil, fmt.Errorf("%w: use device login to create a BPS account", ErrInvalidInput)
		case credential.TypeSIWC:
			return nil, fmt.Errorf("%w: use siwc login to create a siwc account", ErrInvalidInput)
		default:
			return nil, fmt.Errorf("%w: use the %s login flow to create a %s account", ErrInvalidInput, tpl.CredentialType, tpl.CredentialType)
		}
	}
	if tpl.CredentialType.IsCodex() && p.BaseURL != nil && *p.BaseURL != "" {
		return nil, ErrInvalidInput
	}
	if p.GroupIDs != nil {
		if err := s.checkGroupsExist(ctx, *p.GroupIDs); err != nil {
			return nil, err // 组缺 id → 404
		}
	}
	targetSupplier, err := s.resolveCreationOwner(ctx, p.SupplierUserID, p.ProxyID, p.ProxyIDs)
	if err != nil {
		return nil, err
	}
	// 倍率：补丁未提供 → 显式落创建默认 ×1（10000）；提供 → 精确落值（含 0 = 免费）。
	multBp := 10000
	if p.UpstreamCostMultiplierBp != nil {
		multBp = *p.UpstreamCostMultiplierBp
	}
	a := &domain.Account{
		Name:                     *p.Name,
		TemplateID:               *p.TemplateID,
		UpstreamKey:              key,
		MaxConcurrency:           s.defaultMaxConcurrency,
		Enabled:                  true,
		UpstreamCostMultiplierBp: &multBp,
		LifecycleRevision:        1,
		IdentityRevision:         1,
	}
	if p.BaseURL != nil && *p.BaseURL != "" {
		v := *p.BaseURL
		a.BaseURL = &v
	}
	if p.CacheDomain != nil && *p.CacheDomain != "" {
		v := *p.CacheDomain
		a.CacheDomain = &v
	}
	if p.MaxConcurrency != nil {
		a.MaxConcurrency = *p.MaxConcurrency
	}
	if p.Enabled != nil {
		a.Enabled = *p.Enabled
	}
	if err := setCreationProxies(a, p.ProxyID, p.ProxyIDs); err != nil {
		return nil, err
	}
	// 与代理校验共用归属值。仓储在写事务内锁定 users 行并校验 owner 资格。
	a.SupplierUserID = targetSupplier
	gids := groupsOfPatch(p)
	// 无组也要包住 CreateAccount 的写后代理展开：回显失败必须连同账号一起回滚。
	var created *domain.Account
	err = s.store.WithTx(ctx, func(tx repository.TxStore) error {
		var err error
		created, err = tx.CreateAccount(ctx, a)
		if err != nil || len(gids) == 0 {
			return err
		}
		return tx.SetAccountGroups(ctx, created.ID, gids)
	})
	if err != nil {
		return nil, mapRepoErr(err)
	}
	s.publishAccountChange(ctx, notify.Change{Groups: gids, SupplierView: created.SupplierUserID > 0}, false)
	return created, nil
}

func (s *Service) GetAccount(ctx context.Context, id int64) (*domain.Account, error) {
	a, err := s.store.GetAccount(ctx, id)
	if err != nil {
		return nil, mapRepoErr(err)
	}
	return a, nil
}

func (s *Service) ListAccounts(ctx context.Context, q inputmodel.ListQuery) ([]*domain.Account, int64, error) {
	if err := validateListQuery(q, listSortFields["accounts"]); err != nil {
		return nil, 0, err
	}
	if err := validateAccountGroupFilter(q); err != nil {
		return nil, 0, err
	}
	return s.store.ListAccounts(ctx, q)
}

// validateAccountGroupFilter 账号列表分组筛选的三态校验（spec 2026-11-17 §1.3）：
// nil = 不过滤、&0 = 未分组、&n>0 = 该分组**全部合法**；只有负数被拒——
// 三态里没有负数的位置，落成「空列表」会把非法输入伪装成正常的空结果。
// 错误带字段级说明（ErrInvalidInput 的 400 body 直接取 err.Error()，与
// `rate_micro must be positive` 同款）。仓储只认三态，不重复校验。
func validateAccountGroupFilter(q inputmodel.ListQuery) error {
	if q.AccountGroupID != nil && *q.AccountGroupID < 0 {
		return fmt.Errorf("%w: group_id must be >= 0", ErrInvalidInput)
	}
	return nil
}

// liveAccount 是操作前置读。可见的历史行与不存在、越域同形；事务内仍须复核。
func (s *Service) liveAccount(ctx context.Context, id int64) (*domain.Account, error) {
	a, err := s.GetAccount(ctx, id)
	if err != nil {
		return nil, err
	}
	if a.DeletedAt != nil {
		return nil, fmt.Errorf("%w: id=%d missing", ErrNotFound, id)
	}
	return a, nil
}

// PatchAccount 账号配置的**唯一写点**：三态补丁一次落库，无条件推进配置代际 C
// （客户端 CAS 令牌）。身份字段（模板/base_url/upstream_key/有序出口）按值变更时另推进
// 身份代际 K（由 repository 层判定并落库）。事务提交后统一失效：组级定向重载
// + clients 失效（身份字段变更）+ NOTIFY——失效只在提交后执行，回滚路径不留
// 半套失效。
//
// 三态语义由 inputmodel.AccountPatch 承载：nil = 不变；base_url/cache_domain
// 空串 = 清空（落 NULL）；有值 = 落值；group_ids nil = 不变、非 nil（含空数组）
// = 替换。
//
// ifMatch 非 nil 时为前置条件（对当前 lifecycle_revision）：陈旧 →
// ErrPreconditionFailed（412）；nil = 不做前置条件检查。
//
// 失效字段（failed_at/last_error/failure_source）不在写面内：失效恢复的唯一入口
// 是 RecoverAccount。
func (s *Service) PatchAccount(ctx context.Context, id int64, p inputmodel.AccountPatch, ifMatch *int64) (*domain.Account, error) {
	if err := validateAccountPatch(p); err != nil {
		return nil, err
	}
	cur, err := s.liveAccount(ctx, id)
	if err != nil {
		return nil, err
	}
	if ifMatch != nil && *ifMatch != cur.LifecycleRevision {
		return nil, ErrPreconditionFailed
	}
	// upstream_key 必填性按**合并后**的模板类型判定（模板可随本补丁一起改）。
	tplID := cur.TemplateID
	if p.TemplateID != nil {
		tplID = *p.TemplateID
	}
	tpl, err := s.store.GetTemplate(ctx, tplID)
	if err != nil {
		return nil, mapRepoErr(err)
	}
	// 模板切换不得跨**上游面**：两个面的账号行结构不同（凭据列组/identity
	// envelope/端点归属），跨面切换会留下与模板矛盾的 account_ext 行。判据读
	// `SameUpstreamFace`——这是**唯一**消费形状，调用方不再比任何能力位：
	//   - 只比 BPS 位会让 `codex-oauth ↔ siwc` 从服务端漏过去；
	//   - 比 LoginOnly 位能挡住那一格，却把 `bps ↔ siwc` 放行——两者都是登录专属，
	//     却分属 BPS 自有端点与 SIWC 平台面。
	//
	// 同面内照旧放行：`codex-oauth ↔ codex-pat`（同 codex 后端面）、
	// `api_key ↔ custom ↔ responses-special`（同静态面）。
	//
	// 批量面在 repository 层用**同一条**判据拒绝（batch.go）；单条 PATCH 在同一处
	// 收口，不能只靠前端下拉过滤。
	//
	// **只在凭据类型真的换了时才问面**（模板没换、或两个模板同类型 ⇒ 不进入判定）：
	// `SameUpstreamFace` 对**非法**类型恒 false（spec：非法类型永远不可切换），
	// 无条件比较会把「同类型模板之间搬账号」也判成跨面。判据管的是**切换**。
	if p.TemplateID != nil && *p.TemplateID != cur.TemplateID {
		curTpl, cerr := s.store.GetTemplate(ctx, cur.TemplateID)
		if cerr != nil {
			return nil, mapRepoErr(cerr)
		}
		if curTpl.CredentialType != tpl.CredentialType && !curTpl.CredentialType.SameUpstreamFace(tpl.CredentialType) {
			return nil, fmt.Errorf("%w: cannot switch an account across upstream faces (%s)", ErrInvalidInput, credential.FaceBoundaryHint)
		}
	}
	key := cur.UpstreamKey
	if p.UpstreamKey != nil {
		key = *p.UpstreamKey
	}
	if key == "" && tpl.CredentialType.UsesStaticKey() {
		return nil, ErrInvalidInput
	}
	if tpl.CredentialType.IsBPS() && (key != "" || (p.BaseURL != nil && !domain.BPSBaseURLAllowed(*p.BaseURL))) {
		return nil, ErrInvalidInput
	}
	if p.GroupIDs != nil {
		if err := s.checkGroupsExist(ctx, *p.GroupIDs); err != nil {
			return nil, err // 组缺 id → 404
		}
	}
	if err := s.checkAccountProxies(ctx, cur, p); err != nil {
		return nil, err
	}
	// 失效判据来自 repository 回显的**真实变更集**（身份类字段按值变更），
	// 不在本层重写字段清单。
	oldGroups, gErr := s.store.GetAccountGroups(ctx, id)
	p.ExpectedLifecycleRevision = ifMatch // 预检之后仍可能有并发写入，仓储在账号锁下再次比较 C。
	results, err := s.store.UpdateAccountsBatch(ctx, []int64{id}, p)
	if ifMatch != nil && errors.Is(err, storeerr.ErrStaleRevision) {
		return nil, ErrPreconditionFailed
	}
	if err != nil {
		return nil, mapRepoErr(err)
	}
	gids := oldGroups
	if p.GroupIDs != nil {
		gids = append(gids, (*p.GroupIDs)...)
	}
	if gErr != nil {
		s.log.Warn("account groups query failed", logx.Int64("account_id", id), logx.Error(gErr))
	}
	s.publishAccountChange(ctx, accountPatchChange(gids, results, len(gids) == 0), p.Enabled != nil)
	return s.accountOrErr(ctx, id)
}

// accountPatchChange 只用事务回显的实际变更，幂等重写不失效客户端或归属视图。
func accountPatchChange(gids []int64, results []repository.AccountWriteResult, ungrouped bool) notify.Change {
	var fields domain.FieldSet
	for _, res := range results {
		fields |= res.ChangedFields
	}
	identity := fields.IdentityChanged()
	return notify.Change{Groups: gids, Clients: identity, Templates: ungrouped && identity, SupplierView: fields.Has(domain.FieldSupplierUserID)}
}

// GetAccountGroups 账号的分组 id 列表（编辑回显）。账号缺 id → 404。
func (s *Service) GetAccountGroups(ctx context.Context, id int64) ([]int64, error) {
	if _, err := s.store.GetAccount(ctx, id); err != nil {
		return nil, mapRepoErr(err)
	}
	return s.store.GetAccountGroups(ctx, id)
}

// checkGroupsExist 校验分组全部存在（缺失 → service.ErrNotFound 含 id）。
func (s *Service) checkGroupsExist(ctx context.Context, ids []int64) error {
	for _, id := range ids {
		if _, err := s.store.GetGroup(ctx, id); err != nil {
			return mapRepoErr(err)
		}
	}
	return nil
}

func (s *Service) DeleteAccount(ctx context.Context, id int64) error {
	return s.deleteAccounts(ctx, []int64{id})
}

func (s *Service) DeleteAccountsBatch(ctx context.Context, ids []int64) error {
	return s.deleteAccounts(ctx, ids)
}

// DeletionQuotaReader returns only identities positively verified as unblocked.
// A missing answer withholds automatic re-entry, never deletion itself.
type DeletionQuotaReader interface {
	UnblockedAtDeletion(ctx context.Context, keys []domain.DeletionQuotaKey) map[domain.DeletionQuotaKey]bool
}

func (s *Service) deleteAccounts(ctx context.Context, ids []int64) error {
	if err := validateIDs(ids); err != nil {
		return err
	}
	rows, err := s.store.ReadAccountTerminations(ctx, ids)
	if err != nil {
		return mapRepoErr(err)
	}
	// Read once before opening the transaction. TerminateAccounts rechecks the
	// same observations under lock, including the identity before detaching it.
	unblocked := s.deletionEvidence(ctx, rows)
	if err := ctx.Err(); err != nil {
		return err
	}
	err = s.store.WithAccountTx(ctx, func(tx repository.TxStore) error {
		return tx.TerminateAccounts(ctx, rows, unblocked)
	})
	var lost *repository.UnconfirmedAccountCommit
	if err == nil || errors.As(err, &lost) {
		s.publishAccountChange(ctx, notify.Change{Templates: true, SupplierView: true}, false)
	}
	return mapRepoErr(err)
}

func (s *Service) deletionEvidence(ctx context.Context, rows []repository.AccountTermination) map[domain.DeletionQuotaKey]bool {
	if s.deletionQuota == nil {
		return nil
	}
	var keys []domain.DeletionQuotaKey
	for i := range rows {
		key := rows[i].QuotaKey
		if key.Fingerprint == "" {
			continue
		}
		if keys == nil {
			keys = make([]domain.DeletionQuotaKey, 0, len(rows)-i)
		}
		keys = append(keys, key)
	}
	if len(keys) == 0 {
		return nil
	}
	read, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	result := s.deletionQuota.UnblockedAtDeletion(read, keys)
	if read.Err() != nil {
		return nil
	}
	return result
}

// 旧组并集非空也可能夹有未编组账号，不能让它的资源失效被其它行吞掉。
func (s *Service) accountBatchGroups(ctx context.Context, ids []int64) (gids []int64, ungrouped bool) {
	for _, id := range ids {
		gs, err := s.store.GetAccountGroups(ctx, id)
		if err != nil {
			s.log.Warn("account groups query failed", logx.Int64("account_id", id), logx.Error(err))
		}
		ungrouped = ungrouped || len(gs) == 0
		gids = append(gids, gs...)
	}
	return gids, ungrouped
}

// UpdateAccountsBatch 批量账号配置写入：单事务全成或全败，返回每账号的新配置
// 代际（客户端下一次读-改-写令牌）与真实变更集。
func (s *Service) UpdateAccountsBatch(ctx context.Context, ids []int64, p inputmodel.AccountPatch) ([]repository.AccountWriteResult, error) {
	if err := validateIDs(ids); err != nil {
		return nil, err
	}
	if err := validateAccountPatch(p); err != nil {
		return nil, err
	}
	// 同一补丁对各账号的实际出口、目标归属可能不同；逐行预检，写事务内以锁定行复核。
	if p.ProxyID != nil || p.ProxyIDs != nil || p.SupplierUserID != nil {
		for _, id := range ids {
			cur, err := s.liveAccount(ctx, id)
			if err != nil {
				return nil, err // 缺 id/越域/已删 → 404（整批不落）
			}
			if err := s.checkAccountProxies(ctx, cur, p); err != nil {
				return nil, err
			}
		}
	}
	// 变更前逐个查旧组 + 替换目标组并集（upstream_key 批量变更 →
	// clients 失效）。
	gids, ungrouped := s.accountBatchGroups(ctx, ids)
	if p.GroupIDs != nil {
		gids = append(gids, (*p.GroupIDs)...)
		ungrouped = ungrouped && len(*p.GroupIDs) == 0
	}
	p.ExpectedLifecycleRevision = nil // 批量没有单账号 If-Match 语义。
	results, err := s.store.UpdateAccountsBatch(ctx, ids, p)
	if err != nil {
		return nil, mapRepoErr(err)
	}
	// clients 失效判据来自 repository 回显的**真实变更集**：只有身份类字段真的
	// 变了才失效（幂等重写不再白白断连）。
	s.publishAccountChange(ctx, accountPatchChange(gids, results, ungrouped), p.Enabled != nil)
	return results, nil
}

// groupsOfPatch 补丁携带的分组 id 列表（nil = 未提供 → 空集）。
func groupsOfPatch(p inputmodel.AccountPatch) []int64 {
	if p.GroupIDs == nil {
		return nil
	}
	return *p.GroupIDs
}

// AccountView 合并持久化账号与调度器的 EWMA、健康信息；并发由 GetAccountInflight 按页投影集群观测。
//
// Health 是**冷却明细**（spec 2026-11-14 §3.2）：nil = 该账号无健康记录
// （与「READY 但记录存在」区分——后者 State="ready"）。
type AccountView struct {
	*domain.Account
	ErrRate     float64            `json:"err_rate"`
	ErrCount    int                `json:"err_count"`
	Health      *AccountHealthView `json:"health"`
	Concurrency *int64             `json:"concurrency,omitempty"`
}

// GetAccountInflight projects only onto this request's authorized page. A
// stale or failed second read must not affect the shared observation.
func (s *Service) GetAccountInflight(ctx context.Context, rows []*AccountView, snap domain.InflightSnapshot) domain.InflightStatus {
	var resources map[int64]repository.AccountResource
	if snap.HasBindings() {
		var ok bool
		resources, ok = s.accountPageResources(ctx, rows)
		if !ok {
			snap = domain.InflightSnapshot{}
		}
	}
	for _, row := range rows {
		row.Concurrency = nil
		var n int64
		var known bool
		if b := resources[row.ID].BindingID; b != 0 {
			n, known = snap.BindingCount(b)
		} else {
			n, known = snap.AccountCount(row.ID)
		}
		if known {
			row.Concurrency = new(n)
		}
	}
	return snap.Status()
}

func (s *Service) accountPageResources(ctx context.Context, rows []*AccountView) (map[int64]repository.AccountResource, bool) {
	needed := false
	for _, row := range rows {
		if row.Template == nil || row.Template.ID != row.TemplateID || row.Template.DeletedAt != nil || !row.Template.CredentialType.Valid() {
			return nil, false
		}
		needed = needed || row.Template.CredentialType.ValidAccountExt()
	}
	if !needed {
		return nil, true
	}
	ids := make([]int64, len(rows))
	for i, row := range rows {
		ids[i] = row.ID
	}
	ctx, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	resources, err := s.store.ListAccountResources(ctx, ids)
	if err != nil || ctx.Err() != nil || len(resources) != len(rows) {
		return nil, false
	}
	seen := make(map[int64]bool, len(rows))
	for _, row := range rows {
		r, ok := resources[row.ID]
		if !ok || r.TemplateID != row.TemplateID || r.CredentialType != row.Template.CredentialType {
			return nil, false
		}
		if b := r.BindingID; b != 0 {
			if b < 0 || seen[b] || !r.CredentialType.ValidAccountExt() {
				return nil, false
			}
			seen[b] = true
		}
	}
	return resources, true
}

// AccountHealthView 账号级冷却明细（调度器健康投影的管理端副本）。
// Until nil = 无到期；Routes = 该档命中的健康键数（一个键 = 一条候选路由）。
type AccountHealthView struct {
	State  string
	Until  *time.Time
	Routes int
}

// accountHealthProvider 调度器的账号级冷却投影能力（*scheduler.Scheduler 实现）。
//
// 能力探测取用（同 RouteModelsProvider 先例）：**不进 RuntimeProvider 接口**——
// 现有调度器 mock 全部只实现 Runtime/Runtimes，往接口里加方法会一次性打爆它们；
// 未装配该能力时 AccountView.Health 保持 nil（降级 = 无冷却记录）。
type accountHealthProvider interface {
	AccountHealth(accountID int64) (scheduler.AccountHealth, bool)
}

// toAccountHealthView 调度器聚合 → 管理端视图（ok=false ⇒ nil）。
func toAccountHealthView(h scheduler.AccountHealth, ok bool) *AccountHealthView {
	if !ok {
		return nil
	}
	v := &AccountHealthView{State: h.State, Routes: h.Routes}
	if !h.Until.IsZero() {
		until := h.Until
		v.Until = &until
	}
	return v
}

// GetAccountHealth 单账号冷却明细（详情回显用；无记录/未装配 ⇒ nil）。
// 列表走 ListAccountViews 内联取值（同一能力口径），此处供 GET 单个账号复用——
// 名字用 Get 前缀：它是纯读投影（不落库、不推进 C/K），与账号写面门禁同口径。
func (s *Service) GetAccountHealth(accountID int64) *AccountHealthView {
	if s.sched == nil {
		return nil
	}
	hp, ok := s.sched.(accountHealthProvider)
	if !ok {
		return nil
	}
	return toAccountHealthView(hp.AccountHealth(accountID))
}

// ListAccountViews 账号管理端视图（含调度器运行时信息）。handler 列表入口，
// 与 ListAccounts 一致做 sort/order 校验（非法 → ErrInvalidInput → 400）。
func (s *Service) ListAccountViews(ctx context.Context, q inputmodel.ListQuery) ([]*AccountView, int64, error) {
	if err := validateListQuery(q, listSortFields["accounts"]); err != nil {
		return nil, 0, err
	}
	if err := validateAccountGroupFilter(q); err != nil {
		return nil, 0, err
	}
	accs, total, err := s.store.ListAccounts(ctx, q)
	if err != nil {
		return nil, 0, err
	}
	out := make([]*AccountView, 0, len(accs))
	for _, a := range accs {
		v := &AccountView{Account: a}
		if s.sched != nil {
			if ri, ok := s.sched.Runtime(a.ID); ok {
				v.ErrRate, v.ErrCount = ri.ErrRate, ri.ErrCount
			}
			if hp, ok := s.sched.(accountHealthProvider); ok {
				v.Health = toAccountHealthView(hp.AccountHealth(a.ID))
			}
		}
		out = append(out, v)
	}
	return out, total, nil
}
