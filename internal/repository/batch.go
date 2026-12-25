// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package repository

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"entgo.io/ent/dialect"
	"entgo.io/ent/dialect/sql/sqlgraph"

	"github.com/is7qin/c3api/internal/credential"
	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/internal/ent"
	"github.com/is7qin/c3api/internal/ent/account"
	"github.com/is7qin/c3api/internal/ent/group"
	"github.com/is7qin/c3api/internal/ent/template"
	"github.com/is7qin/c3api/internal/inputmodel"
	"github.com/is7qin/c3api/internal/storeerr"
)

// ErrNotFound 批量操作中存在性检查失败（缺失 id）。
//
// canonical 定义在 internal/storeerr：哨兵是调用方用来分类的控制流，不该逼
// rule/sdkbridge 为一次 errors.Is 而 import 整个存储实现层。本处只许**同值别名**
// （var = storeerr.X），== 与 errors.Is 因此同时成立，包内 40+ 处包裹零改动。
var ErrNotFound = storeerr.ErrNotFound

// ErrConflict 唯一约束冲突（规则 priority/name 等；service 映射 409）。
//
// 别名理由同 ErrNotFound；在此自建 errors.New 只会造出文案相同的第二个实例，
// 静默打断 == 同值判定。
var ErrConflict = storeerr.ErrConflict

// ErrInvalidInput 表示写入会破坏跨实体业务不变量。
var ErrInvalidInput = errors.New("repository: invalid input")

// ErrProviderNotWired rejects a BPS extension/account write that bypasses the
// transaction/CAS entry point required for profile and identity fencing.
var ErrProviderNotWired = errors.New("repository: provider not wired")

// --- 批量更新字段子集（nil 字段 = 不更新） ---

// --- R1-c：输入契约类型的别名（canonical 在 internal/inputmodel）---
//
// 为什么是别名而不是新定义：写成 `type X inputmodel.X`（少了 `=`）会静默变成
// "两份同形 struct"，跨包赋值与同一性判定全部失真。编译期双向可赋值断言
// 在 inputmodel_identity.go（那里一处声明，九个类型全覆盖）。
type TemplatePatch = inputmodel.TemplatePatch

type AccountPatch = inputmodel.AccountPatch

type GroupPatch = inputmodel.GroupPatch

// AccountWriteResult 单账号一次写入的结果：新配置代际 C（客户端 CAS 令牌）与本次
// **真实变更**的字段集。ChangedFields 是调用方推导失效计划的唯一输入
// （IdentityChanged 由 domain 的声明表派生），调用方不得再自行比较补丁字段。
type AccountWriteResult struct {
	AccountID         int64
	LifecycleRevision int64
	ChangedFields     domain.FieldSet
}

// --- 批量删除（软删：deleted_at 置值；事务，全成或全败） ---

func (r *TemplateRepo) DeleteTemplatesBatch(ctx context.Context, ids []int64) error {
	tx, err := r.client.Tx(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback() // nolint:errcheck // Commit 成功后 Rollback 返回 ErrTxDone，忽略
	if err := checkTemplateExist(ctx, tx.Template.Query, ids); err != nil {
		return err
	}
	// 逐个软删 UPDATE（无 re-SELECT）；0 行命中 = check→update 竞态窗口缺 id
	//（与 errMissingID 同格式，语义同 DeleteOne 时代的 NotFound 映射）。
	for _, id := range ids {
		n, err := tx.Template.Update().Where(template.IDEQ(id)).SetDeletedAt(time.Now()).Save(ctx)
		if err != nil {
			return err
		}
		if n == 0 {
			return fmt.Errorf("%w: id=%d missing", ErrNotFound, id)
		}
	}
	return tx.Commit()
}

func (r *AccountRepo) DeleteAccountsBatch(ctx context.Context, ids []int64) error {
	tx, err := r.client.Tx(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback() // nolint:errcheck
	if err := checkAccountExist(ctx, tx.Account.Query, ids); err != nil {
		return err
	}
	// 逐个软删 UPDATE（无 re-SELECT）；0 行命中 = check→update 竞态窗口缺 id。
	for _, id := range ids {
		n, err := tx.Account.Update().Where(account.IDEQ(id)).SetDeletedAt(time.Now()).Save(ctx)
		if err != nil {
			return err
		}
		if n == 0 {
			return fmt.Errorf("%w: id=%d missing", ErrNotFound, id)
		}
	}
	return tx.Commit()
}

func (r *GroupRepo) DeleteGroupsBatch(ctx context.Context, ids []int64) error {
	tx, err := r.client.Tx(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback() // nolint:errcheck
	if err := checkGroupExist(ctx, tx.Group.Query, ids); err != nil {
		return err
	}
	// 逐个软删 UPDATE（无 re-SELECT）；0 行命中 = check→update 竞态窗口缺 id。
	for _, id := range ids {
		n, err := tx.Group.Update().Where(group.IDEQ(id)).SetDeletedAt(time.Now()).Save(ctx)
		if err != nil {
			return err
		}
		if n == 0 {
			return fmt.Errorf("%w: id=%d missing", ErrNotFound, id)
		}
	}
	return tx.Commit()
}

// --- 批量更新（事务，全成或全败；Set 链只按 patch 非 nil 字段） ---

func (r *TemplateRepo) UpdateTemplatesBatch(ctx context.Context, ids []int64, p TemplatePatch) error {
	return withWriteTx(ctx, r.driver, func(client *ent.Client, driver dialect.Driver) error {
		if err := lockTemplateWrites(ctx, driver, ids); err != nil {
			return err
		}
		templates, err := loadTemplates(ctx, client, ids)
		if err != nil {
			return err
		}
		if p.BaseURL != nil && *p.BaseURL != "" {
			for _, id := range ids {
				tpl := templates[id]
				if tpl.CredentialType.IsCodex() || (tpl.CredentialType.IsBPS() && !domain.BPSBaseURLAllowed(*p.BaseURL)) {
					return fmt.Errorf("%w: provider template base_url is not allowed", ErrInvalidInput)
				}
			}
		}
		for _, id := range ids {
			if templates[id].CredentialType.IsBPS() && p.SupportedFormats != nil && !domain.BPSFormatsOnly(*p.SupportedFormats) {
				return fmt.Errorf("%w: BPS template requires Responses formats", ErrInvalidInput)
			}
			u := client.Template.UpdateOneID(id)
			if p.Name != nil {
				u = u.SetName(*p.Name)
			}
			if p.BaseURL != nil {
				u = u.SetBaseURL(*p.BaseURL)
			}
			if p.SupportedFormats != nil {
				u = u.SetSupportedFormats(formatsToStrings(*p.SupportedFormats))
			}
			if p.Models != nil {
				u = u.SetModels(*p.Models)
			}
			if p.FormatModels != nil {
				u = u.SetFormatModels(formatModelsToStrings(*p.FormatModels))
			}
			if p.ModelMapping != nil {
				u = u.SetModelMapping(*p.ModelMapping)
			}
			if _, err := u.Save(ctx); err != nil {
				if sqlgraph.IsUniqueConstraintError(err) && p.Name != nil {
					return fmt.Errorf("%w: name=%q", ErrConflict, *p.Name)
				}
				return errMissingID(err, id)
			}
		}
		return nil
	})
}

// maxOwnershipLockRelocks 归属锁集合重启上限（N1）：每轮重启至少把一个新的最终
// owner 纳入锁集合（单调增长 ⇒ 收敛），故正常 1–2 轮即定；上限防病态抖动
// （持续转属）下的活锁。
const maxOwnershipLockRelocks = 8

// errOwnershipLockSetStale 内部哨兵（N1）：锁内读到的最终 owner 不在预锁 users
// 集合内——需整体重启，在锁 accounts 前按统一升序把该 owner 也纳入预锁，避免
// 「已持 accounts 后补锁 users」的 accounts→users 反序死锁面。
var errOwnershipLockSetStale = errors.New("repository: ownership lock set stale")

// lockSetHas 报告 uid 是否已在锁集合内（N1 重启判据；集合小、线性即可）。
func lockSetHas(set []int64, uid int64) bool {
	return slices.Contains(set, uid)
}

// UpdateAccountsBatch 批量更新账号配置（公共入口，无测试钩子）。
func (r *AccountRepo) UpdateAccountsBatch(ctx context.Context, ids []int64, p AccountPatch) ([]AccountWriteResult, error) {
	return r.updateAccountsBatch(ctx, ids, p, nil)
}

// updateAccountsBatch 批量更新账号（公共入口的逻辑）。afterOwnerRead 是**私有测试
// 钩子**（prod 恒 nil）：在「读当前归属」之后、「锁 users/accounts」之前触发——供
// N1 交错测试在两读之间以独立连接提交一次转属（无 sleep 的确定性屏障）。hook 由调用
// 方私有持有，不再是包级可变全局；内层公共调用（传入 nil）自然不继承 hook。
func (r *AccountRepo) updateAccountsBatch(ctx context.Context, ids []int64, p AccountPatch, afterOwnerRead func()) ([]AccountWriteResult, error) {
	scope := domain.AccountScopeFrom(ctx)
	if p.SupplierUserID != nil && (scope.Set || *p.SupplierUserID < 0) {
		return nil, ErrInvalidInput
	}
	requested, err := domain.RequestedProxyIDs(p.ProxyID, p.ProxyIDs)
	if err != nil {
		return nil, ErrInvalidInput
	}
	// 归属锁集合协议（N1，§2.5/§5.7）：users 锁集合必须在锁 accounts **之前**
	// 确定并锁死（固定锁序 users → accounts，与「禁用/转属」同序）。无锁读得到的
	// 当前 owner 可能陈旧（并发转属）——若在已持 accounts 后才发现最终 owner 不在
	// 集合内并补锁 users，即 accounts→users 反序，与「禁用/转属持 users 后等
	// accounts」构成 ABBA 死锁面。故这里：预锁 users（当前 owner ∪ 目标 owner ∪
	// 历史发现的最终 owner）→ 锁 accounts → 锁内复核；一旦发现集合外的最终 owner
	// 就**整体重启**（回滚释放已持锁），下轮把它并入预锁集合（单调增长 ⇒ 收敛），
	// 绝不在持 accounts 后补锁 users。
	extraOwners := make(map[int64]struct{})
	for attempt := 0; ; attempt++ {
		var results []AccountWriteResult
		err := withWriteTx(ctx, r.driver, func(client *ent.Client, driver dialect.Driver) error {
			currentOwners, err := loadAccountOwners(ctx, client, ids)
			if err != nil {
				return err
			}
			if afterOwnerRead != nil {
				afterOwnerRead()
			}
			lockSet := make([]int64, 0, len(currentOwners)+1+len(extraOwners))
			lockSet = append(lockSet, currentOwners...)
			if p.SupplierUserID != nil {
				lockSet = append(lockSet, *p.SupplierUserID)
			}
			for uid := range extraOwners {
				lockSet = append(lockSet, uid)
			}
			if err := lockOwnershipUsers(ctx, driver, lockSet); err != nil {
				return err
			}
			locked, err := lockAccountsForUpdate(ctx, driver, ids)
			if err != nil {
				return err
			}
			// 锁内回读的真实 owner 才是权威判据。最终 owner 不在预锁集合 ⇒ 不得在
			// 持 accounts 后补锁 users；登记该 owner 并整体重启（下轮按统一升序预锁）。
			for _, row := range locked {
				if p.ExpectedLifecycleRevision != nil && row.LifecycleRevision != *p.ExpectedLifecycleRevision {
					return ErrStaleRevision
				}
				finalOwner := row.SupplierUserID
				if p.SupplierUserID != nil {
					finalOwner = *p.SupplierUserID
				}
				if finalOwner > 0 && !lockSetHas(lockSet, finalOwner) {
					extraOwners[finalOwner] = struct{}{}
					return errOwnershipLockSetStale
				}
			}
			templateIDs := make([]int64, 0, len(locked)+1)
			for _, row := range locked {
				templateIDs = append(templateIDs, row.TemplateID)
			}
			if p.TemplateID != nil {
				templateIDs = append(templateIDs, *p.TemplateID)
			}
			if err := lockTemplateWrites(ctx, driver, templateIDs); err != nil {
				return err
			}
			templates, err := loadTemplates(ctx, client, templateIDs)
			if err != nil {
				return err
			}
			for _, row := range locked {
				templateID := row.TemplateID
				if p.TemplateID != nil {
					templateID = *p.TemplateID
				}
				// 上游面边界（与 service 的 PATCH 判据**同一条**判据、同一个消费形状
				// `SameUpstreamFace`）：跨面换模板会留下与模板矛盾的 account_ext 行。
				// 只比 BPS 位会漏掉 `codex-oauth ↔ siwc`；比 LoginOnly 位会放行
				// `bps ↔ siwc`（两个面，只是都登录专属）。同面内 oauth ↔ pat 照旧放行。
				//
				// **只在凭据类型真的换了时才问面**（`cur != next`），与 service 的
				// PATCH、`UpdateTemplate` 的改型面同形。这不是放宽——类型没变就没有
				// 跨面可言，同一个类型与它自己当然同面。反过来，无条件比较会把
				// 「不换模板的批量改 Enabled/倍率/并发」也一起判成跨面：
				// `SameUpstreamFace` 对**非法**类型恒 false（spec：非法类型永远不可
				// 切换），于是一张没有类型的历史模板下面连改个倍率都被拒。
				// 判据管的是**切换**，不是状态本身。
				if p.TemplateID != nil {
					cur, next := templates[row.TemplateID].CredentialType, templates[*p.TemplateID].CredentialType
					if cur != next && !cur.SameUpstreamFace(next) {
						return fmt.Errorf("%w: cannot change an account across upstream faces (%s)", ErrInvalidInput, credential.FaceBoundaryHint)
					}
				}
				key := row.UpstreamKey
				if p.UpstreamKey != nil {
					key = *p.UpstreamKey
				}
				if templates[templateID].CredentialType.IsBPS() && key != "" {
					return fmt.Errorf("%w: BPS accounts cannot use an upstream key", ErrInvalidInput)
				}
				baseURL := row.BaseURL
				if p.BaseURL != nil {
					baseURL = p.BaseURL
				}
				if err := validateCodexAccountBaseURL(templates[templateID], baseURL); err != nil {
					return err
				}
			}
			if p.GroupIDs != nil && len(*p.GroupIDs) > 0 {
				if err := checkGroupExist(ctx, client.Group.Query, *p.GroupIDs); err != nil {
					return err
				}
			}
			// 归属最终态复核（§2.5/A13⑤）：**每个账号**按补丁合并后的最终归属判定
			// ——不是只在补丁出现 supplier_user_id 时才查。普通 `{enabled:true}` 撞上
			// 已被禁用/降权的归属供应商同样被拒（否则即「重新启用 disabled 供应商的
			// 账号」，spec I1 反例）。users 行已在上方锁定，禁用路径无法在本事务期间
			// 提交 ⇒ 无 TOCTOU。
			for _, row := range locked {
				finalOwner := row.SupplierUserID
				if p.SupplierUserID != nil {
					finalOwner = *p.SupplierUserID
				}
				if finalOwner > 0 {
					if err := validateOwnershipTarget(ctx, driver, finalOwner); err != nil {
						return err
					}
				}
			}
			var proxyIDs []int64
			if requested != nil || p.SupplierUserID != nil {
				proxyIDs = append(proxyIDs, requested...)
				for _, row := range locked {
					proxyIDs = append(proxyIDs, row.proxyIDs()...)
				}
			}
			proxies, err := lockBindingProxies(ctx, client, proxyIDs)
			if err != nil {
				return err
			}
			for _, row := range locked {
				id := row.ID
				patch := p
				if requested != nil || p.SupplierUserID != nil {
					target := row.SupplierUserID
					if p.SupplierUserID != nil {
						target = *p.SupplierUserID
					}
					actual, err := resolveProxyWrite(scope, target, row.proxyIDs(), requested, p.ProxyID != nil, proxies)
					if err != nil {
						return err
					}
					if requested != nil {
						patch.ProxyID, patch.ProxyIDs = nil, &actual
					}
				}
				// C（配置代际）**无条件**推进：一次配置变更就是一个新代际，读-改-写的
				// 客户端据此必然重读。K（身份代际）**按值**推进：仅当身份类字段真的变了
				// 才推进——幂等重写不推进。二者分开是因为在途判定（失效判决 / latch /
				// 健康记录 / continuation）围栏在 (I,K) 上：身份变了旧判定必须作废，而
				// 普通配置变更不得白白作废它们。用**相对递增**而非先读后写：行已在本
				// 事务内 lockAccountsForUpdate 锁定，故 row 的旧值即为判据。
				result := AccountWriteResult{AccountID: id, ChangedFields: ChangedFields(patch, row)}
				u := client.Account.UpdateOneID(id).AddLifecycleRevision(1)
				if identity := result.ChangedFields & domain.IdentityFields(); identity != 0 {
					u.AddIdentityRevision(1)
					// BPS 纯改线：第一次冻结旧 K，以后保持。其它身份变更跟随新 K。
					if identity == 1<<domain.FieldProxyID && templates[row.TemplateID].CredentialType == credential.TypeBPS {
						if row.BPSAuthEpoch == 0 {
							u.SetBpsAuthEpoch(row.IdentityRevision)
						}
					} else if row.BPSAuthEpoch != 0 {
						u.ClearBpsAuthEpoch()
					}
				}
				if p.Name != nil {
					u = u.SetName(*p.Name)
				}
				if p.TemplateID != nil {
					u = u.SetTemplateID(*p.TemplateID)
				}
				if p.UpstreamKey != nil {
					u = u.SetUpstreamKey(*p.UpstreamKey)
				}
				if p.BaseURL != nil {
					if *p.BaseURL == "" {
						u = u.ClearBaseURL()
					} else {
						u = u.SetBaseURL(*p.BaseURL)
					}
				}
				if p.MaxConcurrency != nil {
					u = u.SetMaxConcurrency(*p.MaxConcurrency)
				}
				if p.GroupIDs != nil {
					u = u.ClearGroups().AddGroupIDs(*p.GroupIDs...)
				}
				if p.Enabled != nil {
					u = u.SetEnabled(*p.Enabled)
				}
				if p.UpstreamCostMultiplierBp != nil {
					u = u.SetUpstreamCostMultiplierBp(*p.UpstreamCostMultiplierBp)
				}
				if p.CacheDomain != nil {
					if *p.CacheDomain == "" {
						u = u.ClearCacheDomain()
					} else {
						u = u.SetCacheDomain(*p.CacheDomain)
					}
				}
				// 归属（§2.5）：&0 = 清空（回平台自有，落 NULL）；&uid>0 = 分配。
				if p.SupplierUserID != nil {
					if *p.SupplierUserID == 0 {
						u = u.ClearSupplierUserID()
					} else {
						u = u.SetSupplierUserID(*p.SupplierUserID)
					}
				}
				if result.ChangedFields.Has(domain.FieldProxyID) {
					ids := *patch.ProxyIDs
					if len(ids) == 0 {
						u.ClearProxyID().SetAdditionalProxyIds([]int64{})
					} else {
						u.SetProxyID(ids[0]).SetAdditionalProxyIds(ids[1:])
					}
				}
				updated, err := u.Save(ctx)
				if err != nil {
					return errMissingID(err, id)
				}
				result.LifecycleRevision = updated.LifecycleRevision
				results = append(results, result)
			}
			return nil
		})
		if errors.Is(err, errOwnershipLockSetStale) {
			if attempt >= maxOwnershipLockRelocks {
				return nil, fmt.Errorf("%w: ownership changed repeatedly during batch update; retry", ErrConflict)
			}
			continue
		}
		if err != nil {
			return nil, err
		}
		return results, nil
	}
}

func (r *GroupRepo) UpdateGroupsBatch(ctx context.Context, ids []int64, p GroupPatch) error {
	tx, err := r.client.Tx(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback() // nolint:errcheck
	if err := checkGroupExist(ctx, tx.Group.Query, ids); err != nil {
		return err
	}
	for _, id := range ids {
		u := tx.Group.UpdateOneID(id)
		if p.Name != nil {
			u = u.SetName(*p.Name)
		}
		if p.Visibility != nil {
			u = u.SetVisibility(group.Visibility(*p.Visibility))
		}
		if _, err := u.Save(ctx); err != nil {
			if sqlgraph.IsUniqueConstraintError(err) {
				return fmt.Errorf("%w: name=%q", ErrConflict, *p.Name)
			}
			return errMissingID(err, id)
		}
	}
	return tx.Commit()
}

// loadAccountOwners 读出 ids 的当前归属（0 = 平台自有），用于「锁哪些 users 行」
// 这一**锁集合**决策——不是写入判据（写入判据来自 FOR UPDATE 后回读的
// AccountFieldValues）。无锁读：即使并发转属改了这一集合，最坏是多锁/少锁一个
// users 行，而真正写入仍由锁内复核串行化保证正确。
func loadAccountOwners(ctx context.Context, client *ent.Client, ids []int64) ([]int64, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	rows, err := client.Account.Query().
		Where(account.IDIn(sortedUniqueIDs(ids)...)).
		Select(account.FieldSupplierUserID).
		All(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]int64, 0, len(rows))
	for _, row := range rows {
		if row.SupplierUserID != nil {
			out = append(out, *row.SupplierUserID)
		}
	}
	return out, nil
}

// errMissingID 把 per-id 执行错误映射为 ErrNotFound 包装（与 diffMissing 同格式）。
// 覆盖 check→exec 竞态窗口：存在性检查通过后、DeleteOne/UpdateOne 执行前若并发
// 请求已删同 id，ent 对 0 行删除/更新返回 NotFoundError（ent.IsNotFound）。
func errMissingID(err error, id int64) error {
	if ent.IsNotFound(err) {
		return fmt.Errorf("%w: id=%d missing", ErrNotFound, id)
	}
	return err
}

// --- 事务内存在性检查：ids 必须全部存在，否则 ErrNotFound（含缺失 id） ---

// checkTemplateExist 查询实际存在的 ids 与输入比对，拼出第一个缺失 id。
// （ent v0.14 生成的查询无 Ints/Ints64，用等价的 IDs —— 内部即
// q.Select(FieldID).Scan(&ids)。）IN 按 inChunkSize 分片：ids 超 65,535 时
// 单条 `WHERE id IN (...)` 超 PG 参数上限（service 层已限 ≤100，repo 层
// 自保护不依赖调用方约束）。
func checkTemplateExist(ctx context.Context, q func() *ent.TemplateQuery, ids []int64) error {
	return checkIDsExist(ids, func(chunk []int64) ([]int64, error) {
		return q().Where(template.IDIn(chunk...)).IDs(ctx)
	})
}

func checkAccountExist(ctx context.Context, q func() *ent.AccountQuery, ids []int64) error {
	return checkIDsExist(ids, func(chunk []int64) ([]int64, error) {
		// 作用域 AND 进存在性检查（§2.5）：越域 id 视为缺失 ⇒ 整事务失败（404）。
		return q().Where(account.IDIn(chunk...)).Where(accountOwnerPred(domain.AccountScopeFrom(ctx))...).IDs(ctx)
	})
}

func checkGroupExist(ctx context.Context, q func() *ent.GroupQuery, ids []int64) error {
	return checkIDsExist(ids, func(chunk []int64) ([]int64, error) {
		return q().Where(group.IDIn(chunk...)).IDs(ctx)
	})
}

// checkIDsExist 通用存在性检查：按块逐块查询（每块新建查询——ent Where 原地
// 追加谓词，复用同一查询会跨块累加 IN）后合并 existing，再 diffMissing。
// 合并只做集合并集（diffMissing 不依赖顺序）；空 ids → 零块 → diffMissing
// 空集直接返回 nil。错误带 (chunk i/n, N ids) 上下文。
func checkIDsExist(ids []int64, each func(chunk []int64) ([]int64, error)) error {
	chunks := chunkIDs(ids, inChunkSize)
	var existing []int64
	for i, chunk := range chunks {
		got, err := each(chunk)
		if err != nil {
			return fmt.Errorf("exists check (chunk %d/%d, %d ids): %w", i+1, len(chunks), len(chunk), err)
		}
		existing = append(existing, got...)
	}
	return diffMissing(existing, ids)
}

// diffMissing 返回 ids 中不在 existing 里的第一个缺失 id 错误。
func diffMissing(existing, ids []int64) error {
	seen := make(map[int64]struct{}, len(existing))
	for _, id := range existing {
		seen[id] = struct{}{}
	}
	for _, id := range ids {
		if _, ok := seen[id]; !ok {
			return fmt.Errorf("%w: id=%d missing", ErrNotFound, id)
		}
	}
	return nil
}
