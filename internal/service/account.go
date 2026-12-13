// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package service

import (
	"context"
	"fmt"
	"time"

	"github.com/is7qin/c3api/internal/credential"
	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/internal/inputmodel"
	"github.com/is7qin/c3api/internal/notify"
	"github.com/is7qin/c3api/internal/repository"
	"github.com/is7qin/c3api/internal/scheduler"
	"github.com/is7qin/c3api/pkg/logx"
)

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
	// 出口代理绑定（spec-proxy-pool §3.6 唯一绑定谓词）：目标账号的**归属**先算出来
	// （下方落值处复用它——同一事实只能有一个表达式）：供应商面恒本人，管理面看
	// 补丁的 supplier_user_id（未提供 = 平台账号 0）。私池代理只能承载其主的流量，
	// 平台代理只有管理员能分配；越界一律 404。
	scope := domain.AccountScopeFrom(ctx)
	targetSupplier := int64(0)
	if scope.Set {
		targetSupplier = scope.OwnerUID
	} else if p.SupplierUserID != nil && *p.SupplierUserID > 0 {
		targetSupplier = *p.SupplierUserID
	}
	if err := s.resolveBindableProxy(ctx, p.ProxyID, targetSupplier); err != nil {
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
	// 出口代理绑定落列（>0 已在上方校验存在；0/未提供 = 直连，不落列）。
	if p.ProxyID != nil && *p.ProxyID > 0 {
		v := *p.ProxyID
		a.ProxyID = &v
	}
	// 归属（§2.5 行层作用域的锚点）：
	//   - 供应商面：服务端**钉死** JWT 本人（请求体出现该字段已由 handler 判 400，
	//     故这里的 patch 值不可能来自供应商面请求体）。
	//   - 管理面：投影**已验证的 patch owner**（`supplier_user_id` 是管理面把账号
	//     分配给供应商的入口；前端创建表单就在发该字段）。值域校验（供应商面可达
	//     + active）由仓储在**同一写事务内**锁 users 行后执行（ownership.go），
	//     与禁用路径串行化——管理面单建因此与批量转属同纪律。
	if scope.Set {
		a.SupplierUserID = scope.OwnerUID
	} else if p.SupplierUserID != nil && *p.SupplierUserID > 0 {
		a.SupplierUserID = *p.SupplierUserID
	}
	created, err := s.store.CreateAccount(ctx, a)
	if err != nil {
		return nil, mapRepoErr(err)
	}
	if p.GroupIDs != nil {
		// 创建才有 id；替换语义（含空数组 = 清空，对新建账号即无分组）。
		if err := mapRepoErr(s.store.SetAccountGroups(ctx, created.ID, *p.GroupIDs)); err != nil {
			return nil, err
		}
	}
	// 组级定向：新账号进其分组快照（无分组账号不入任何快照 → 空集 no-op）。
	s.inv.Accounts(groupsOfPatch(p), false)
	s.publish(ctx, notify.Change{Groups: groupsOfPatch(p)})
	// 新账号带供应商归属 ⇒ 财务视图换代（§4.6.3）：否则调度快照已含它、财务
	// 视图未含，供给准入门会一直拒绝该账号入选（可用性缺口）。
	if created.SupplierUserID > 0 {
		s.reloadSupplierView(ctx)
	}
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

// PatchAccount 账号配置的**唯一写点**：三态补丁一次落库，无条件推进配置代际 C
// （客户端 CAS 令牌）。身份字段（模板/base_url/upstream_key）按值变更时另推进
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
	cur, err := s.store.GetAccount(ctx, id)
	if err != nil {
		return nil, mapRepoErr(err) // 缺 id → 404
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
	// 出口代理绑定三态（spec-proxy-pool §3.6 唯一绑定谓词）：nil = 不变（不校验）；
	// &0 = 解绑（无需存在）；&id>0 = 必须存活 ∧ 命中谓词，否则 404。
	//
	// 目标归属取**落库后**的值：同一补丁可以一起转属 + 换出口，谓词要判的是写完之后
	// 那一行的状态（用旧归属会拒绝一个最终状态完全合法的写入）。当前行已在上面读过
	// （cur），不新开一次查询。
	targetSupplier := cur.SupplierUserID
	if p.SupplierUserID != nil {
		targetSupplier = *p.SupplierUserID
	}
	if err := s.resolveBindableProxy(ctx, p.ProxyID, targetSupplier); err != nil {
		return nil, err
	}
	// 只转属、不显式给 proxy_id 时，既存绑定可能落在谓词之外（spec §3.6）——
	// 要求调用方显式解绑/改绑，而不是让一个隐式副作用改掉出栈路径。
	if p.ProxyID == nil {
		if err := s.checkTransferKeepsBinding(ctx, cur.ProxyID, cur.SupplierUserID, targetSupplier); err != nil {
			return nil, err
		}
	}
	// 失效判据来自 repository 回显的**真实变更集**（身份类字段按值变更），
	// 不在本层重写字段清单。
	oldGroups, gErr := s.store.GetAccountGroups(ctx, id)
	results, err := s.store.UpdateAccountsBatch(ctx, []int64{id}, p)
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
	identityChanged := identityChangedIn(results)
	s.inv.Accounts(gids, identityChanged)
	s.publish(ctx, notify.Change{Groups: gids, Clients: identityChanged})
	// 归属/启用变更 ⇒ 财务视图换代（§4.6.3 发布屏障）。
	if p.SupplierUserID != nil || p.Enabled != nil {
		s.reloadSupplierView(ctx)
	}
	return s.accountOrErr(ctx, id)
}

// identityChangedIn 汇总一次写入中是否有账号真的换了路由目标身份（身份类字段
// 按值变更）。判据只来自 repository 回显的变更集，本层不重写字段清单。
func identityChangedIn(results []repository.AccountWriteResult) bool {
	for _, res := range results {
		if res.ChangedFields.IdentityChanged() {
			return true
		}
	}
	return false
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
	// 删除前查旧组（删除后快照须移除该账号）。
	gids, err := s.store.GetAccountGroups(ctx, id)
	if err != nil {
		s.log.Warn("account groups query failed", logx.Int64("account_id", id), logx.Error(err))
	}
	if err := mapRepoErr(s.store.DeleteAccount(ctx, id)); err != nil {
		return err // 404 缺 id（与批量语义对齐）
	}
	s.inv.Accounts(gids, false)
	s.publish(ctx, notify.Change{Groups: gids})
	return nil
}

func (s *Service) DeleteAccountsBatch(ctx context.Context, ids []int64) error {
	if err := validateIDs(ids); err != nil {
		return err
	}
	// 删除前逐个查旧组（组级定向并集）。
	var gids []int64
	for _, id := range ids {
		gs, err := s.store.GetAccountGroups(ctx, id)
		if err != nil {
			s.log.Warn("account groups query failed", logx.Int64("account_id", id), logx.Error(err))
			continue
		}
		gids = append(gids, gs...)
	}
	if err := mapRepoErr(s.store.DeleteAccountsBatch(ctx, ids)); err != nil {
		return err
	}
	s.inv.Accounts(gids, false)
	s.publish(ctx, notify.Change{Groups: gids})
	return nil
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
	// 出口代理绑定三态（spec-proxy-pool §3.6 唯一绑定谓词）：批量面**逐账号**判定
	// ——不同账号可能归属不同供应商，故不能用一次全局校验代替（那会把「第一个账号
	// 合法」误当成整批合法）。任一账号不命中谓词 ⇒ 整批 404，原绑定不变（写事务
	// 尚未开始，仓库层单事务全成或全败）。
	//
	// 逐账号读（GetAccount）同时带来两件事：① 取到该行的 supplier_user_id；② 越域
	// /缺失一律 404（作用域已 AND 进那条 SQL，与 supplier 面同纪律）。目标归属同样
	// 取落库后的值（补丁可在同一批里转属）。
	// 需要逐账号判定归属的两种形状：① 显式绑定（谓词）；② 只转属（既存绑定守卫）。
	// 两者都要读每一行的当前归属，故合成一次扫描。
	if (p.ProxyID != nil && *p.ProxyID > 0) || p.SupplierUserID != nil {
		for _, id := range ids {
			cur, err := s.store.GetAccount(ctx, id)
			if err != nil {
				return nil, mapRepoErr(err) // 缺 id/越域 → 404（整批不落）
			}
			targetSupplier := cur.SupplierUserID
			if p.SupplierUserID != nil {
				targetSupplier = *p.SupplierUserID
			}
			if err := s.resolveBindableProxy(ctx, p.ProxyID, targetSupplier); err != nil {
				return nil, err
			}
			if p.ProxyID == nil {
				if err := s.checkTransferKeepsBinding(ctx, cur.ProxyID, cur.SupplierUserID, targetSupplier); err != nil {
					return nil, err
				}
			}
		}
	}
	// 变更前逐个查旧组 + 替换目标组并集（upstream_key 批量变更 →
	// clients 失效）。
	var gids []int64
	for _, id := range ids {
		gs, err := s.store.GetAccountGroups(ctx, id)
		if err != nil {
			s.log.Warn("account groups query failed", logx.Int64("account_id", id), logx.Error(err))
			continue
		}
		gids = append(gids, gs...)
	}
	if p.GroupIDs != nil {
		gids = append(gids, (*p.GroupIDs)...)
	}
	results, err := s.store.UpdateAccountsBatch(ctx, ids, p)
	if err != nil {
		return nil, mapRepoErr(err)
	}
	// clients 失效判据来自 repository 回显的**真实变更集**：只有身份类字段真的
	// 变了才失效（幂等重写不再白白断连）。
	identityChanged := identityChangedIn(results)
	s.inv.Accounts(gids, identityChanged)
	s.publish(ctx, notify.Change{Groups: gids, Clients: identityChanged})
	// 归属/启用变更 ⇒ 财务视图换代（§4.6.3 发布屏障）。
	if p.SupplierUserID != nil || p.Enabled != nil {
		s.reloadSupplierView(ctx)
	}
	return results, nil
}

// groupsOfPatch 补丁携带的分组 id 列表（nil = 未提供 → 空集）。
func groupsOfPatch(p inputmodel.AccountPatch) []int64 {
	if p.GroupIDs == nil {
		return nil
	}
	return *p.GroupIDs
}

// AccountView 是账号的管理端视图（含调度器运行时信息）。运行时并发/EWMA
// 指标与请求路径同源（快照原子读）；账号生命周期（enabled/failed_at）与失效
// 恢复走 fenced 端点，不在视图内重复。
//
// Health 是**冷却明细**（spec 2026-11-14 §3.2）：nil = 该账号无健康记录
// （与「READY 但记录存在」区分——后者 State="ready"）。
type AccountView struct {
	*domain.Account
	Concurrency int64              `json:"concurrency"`
	ErrRate     float64            `json:"err_rate"`
	ErrCount    int                `json:"err_count"`
	Health      *AccountHealthView `json:"health"`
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
				v.Concurrency, v.ErrRate, v.ErrCount = ri.Concurrency, ri.ErrRate, ri.ErrCount
			}
			if hp, ok := s.sched.(accountHealthProvider); ok {
				v.Health = toAccountHealthView(hp.AccountHealth(a.ID))
			}
		}
		out = append(out, v)
	}
	return out, total, nil
}
