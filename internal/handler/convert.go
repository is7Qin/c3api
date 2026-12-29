// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package handler

import (
	"errors"
	"fmt"
	"strconv"

	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/internal/httpface"
	"github.com/is7qin/c3api/internal/service"
)

// 本文件实现领域类型 → 生成的契约类型（api.gen.go）的转换。
// oapi-codegen v2.4.1 对 required 属性生成值类型、非 required 生成指针 +
// omitempty 字段，因此响应字段按生成类型取址/取值赋值；
// 枚举类型（RequestFormat/ErrorType）跨包需显式转换。

// toAPITemplate 模板领域对象 → 契约类型。
func toAPITemplate(t *domain.Template) Template {
	formats := make([]TemplateSupportedFormats, 0, len(t.SupportedFormats))
	for _, f := range t.SupportedFormats {
		formats = append(formats, TemplateSupportedFormats(f))
	}
	return Template{
		ID:               t.ID,
		Name:             t.Name,
		BaseURL:          t.BaseURL,
		CredentialType:   new(TemplateCredentialType(t.CredentialType)),
		SupportedFormats: formats,
		Models:           &t.Models,
		FormatModels:     toAPITemplateFormatModels(t.FormatModels),
		ModelMapping:     toAPIModelMapping(t.ModelMapping),
		CreatedAt:        t.CreatedAt,
		UpdatedAt:        t.UpdatedAt,
		DeletedAt:        t.DeletedAt, // 软删除时间戳（只读字段，入参不接收）
	}
}

func domainModeToAPIMode(m domain.ModelMappingMode) ModelMappingEntryMode {
	switch m {
	case domain.ModelMappingModeExplicit:
		return Explicit
	case domain.ModelMappingModeImplicit:
		return Implicit
	default:
		return ""
	}
}

func toAPIModelMapping(m domain.ModelMapping) *map[string]ModelMappingEntry {
	if m == nil {
		return nil
	}
	out := make(map[string]ModelMappingEntry, len(m))
	for k, v := range m {
		out[k] = ModelMappingEntry{MappedModel: v.MappedModel, Mode: domainModeToAPIMode(v.Mode)}
	}
	return &out
}

// toAPIAccount 账号领域对象 → 契约类型（Template 字段由仓库预加载）。
// 可见性由仓储 expandProxies 决定；仅可见集合恰有一项时回显旧标量。
func toAPIAccount(scope domain.AccountScope, a *domain.Account) Account {
	var tpl *Template
	if a.Template != nil {
		t := toAPITemplate(a.Template)
		tpl = &t
	}
	ids, names := proxyEcho(a)
	out := Account{
		ID:             &a.ID,
		Name:           &a.Name,
		TemplateID:     &a.TemplateID,
		Template:       tpl,
		BaseURL:        a.BaseURL, // 账号级覆盖（nil = 继承模板）
		UpstreamKey:    &a.UpstreamKey,
		MaxConcurrency: &a.MaxConcurrency,
		LastError:      a.LastError,
		LastUsedAt:     a.LastUsedAt,
		// intelligent-routing 生命周期契约（只读回显；写面 = PATCH /accounts/{id}）
		Enabled:                &a.Enabled,
		FailedAt:               a.FailedAt,
		FailureSource:          a.FailureSource,
		LifecycleRevision:      &a.LifecycleRevision,
		IdentityRevision:       &a.IdentityRevision,
		UpstreamCostMultiplier: new(multToNormal(domain.MultBp(a.UpstreamCostMultiplierBp))), // bp → 正常值（组倍率边界换算同构）
		CacheDomain:            a.CacheDomain,
		ProxyIds:               ids,
		ProxyNames:             names,
		SupplierUserId:         supplierUserIDPtr(a.SupplierUserID), // 0 = 平台自有 ⇒ null
		CreatedAt:              &a.CreatedAt,
		UpdatedAt:              &a.UpdatedAt,
		DeletedAt:              a.DeletedAt, // 软删除时间戳（只读字段，入参不接收）
	}
	if scope.Set {
		// 历史诊断可含已解绑的平台代理 ID/地址，不能据当前绑定推断可见性。
		out.LastError = nil
	}
	if len(ids) == 1 {
		out.ProxyId, out.ProxyName = &ids[0], &names[0]
	}
	return out
}

// proxyEcho 只取仓储按作用域展开的条目，跳过缺失或不可见的槽位（不按 enabled 过滤）。
func proxyEcho(a *domain.Account) (ids []int64, names []string) {
	if a.ProxyID == nil {
		return []int64{}, []string{}
	}
	ids = make([]int64, 0, 1+len(a.AdditionalProxies))
	names = make([]string, 0, cap(ids))
	add := func(p *domain.Proxy) {
		if p != nil {
			ids = append(ids, p.ID)
			names = append(names, p.Name)
		}
	}
	add(a.Proxy)
	for _, p := range a.AdditionalProxies {
		add(p)
	}
	return ids, names
}

// supplierUserIDPtr 归属只读回显：0（平台自有）⇒ nil（契约 null）；非 0 ⇒ 地址。
func supplierUserIDPtr(uid int64) *int64 {
	if uid == 0 {
		return nil
	}
	return &uid
}

// toAPIAccountView 账号运行时视图 → 契约类型（AccountView 是平铺结构，
// 非 allOf 嵌入：所有 Account 字段内联 + concurrency/err_rate/err_count）。
func toAPIAccountView(scope domain.AccountScope, v *service.AccountView, snap domain.InflightSnapshot) AccountView {
	base := toAPIAccount(scope, v.Account)
	out := AccountView{
		ID:         base.ID,
		Name:       base.Name,
		TemplateID: base.TemplateID,
		Template:   base.Template,
		// BaseURL 平铺逐字段拷贝（缺则列表/编辑回显恒缺，前端保存静默清空）
		BaseURL:        base.BaseURL,
		UpstreamKey:    base.UpstreamKey,
		MaxConcurrency: base.MaxConcurrency,
		LastError:      base.LastError,
		LastUsedAt:     base.LastUsedAt,
		// 生命周期字段平铺拷贝（缺则列表编辑回显恒缺——base_url 同款教训）
		Enabled:                base.Enabled,
		FailedAt:               base.FailedAt,
		FailureSource:          base.FailureSource,
		LifecycleRevision:      base.LifecycleRevision,
		IdentityRevision:       base.IdentityRevision,
		UpstreamCostMultiplier: base.UpstreamCostMultiplier,
		CacheDomain:            base.CacheDomain,
		ProxyIds:               base.ProxyIds,
		ProxyNames:             base.ProxyNames,
		ProxyId:                base.ProxyId,
		ProxyName:              base.ProxyName,
		SupplierUserId:         base.SupplierUserId, // 归属回显（列表展示/清空入口依赖）
		CreatedAt:              base.CreatedAt,
		UpdatedAt:              base.UpdatedAt,
		Health:                 toAPIAccountHealth(v.Health), // 冷却明细（nil = 无健康记录）
		ErrRate:                &v.ErrRate,
		ErrCount:               &v.ErrCount,
	}
	if n, ok := snap.AccountCount(v.ID); ok {
		out.Concurrency = &n
	}
	return out
}

// toAPIAccountHealth 账号级冷却明细 → 契约类型（spec 2026-11-14 §3.3）。
// nil 视图 ⇒ nil（契约字段缺席 = 无健康记录）——**不**编造一个 "ready"：
// 「无记录」与「READY 记录存在」是两件事，合成一件事会让运维无法区分。
// routes 是可选字段（*int），nil 视图时不输出。
func toAPIAccountHealth(v *service.AccountHealthView) *AccountHealth {
	if v == nil {
		return nil
	}
	out := &AccountHealth{State: v.State, Until: v.Until}
	if v.Routes > 0 {
		routes := v.Routes
		out.Routes = &routes
	}
	return out
}

// toAPIGroup 分组领域对象 → 契约类型（PriceMultiplier 万分数 → 正常值
// float64，与 balance 单位↔USD 同构的 API 边界换算；ProtocolConverts 集合 →
// 数组，空集合 = 空数组 = off 回显；ServiceTierForce 无配置 → nil（omitempty
// 省略键），有配置 → 只输出非空档位的对象）。
func toAPIGroup(g *domain.Group) Group {
	v := GroupVisibility(g.Visibility)
	converts := make([]GroupProtocolConvert, 0, len(g.ProtocolConverts))
	for _, pc := range g.ProtocolConverts {
		converts = append(converts, GroupProtocolConvert(pc))
	}
	return Group{
		ID:               &g.ID,
		Name:             &g.Name,
		Description:      new(g.Description),
		Visibility:       &v,
		PriceMultiplier:  new(multToNormal(g.PriceMultiplier)),
		ProtocolConvert:  &converts,
		ServiceTierForce: toAPIServiceTierForce(g.ServiceTierForce),
		CreatedAt:        &g.CreatedAt,
		UpdatedAt:        &g.UpdatedAt,
		DeletedAt:        g.DeletedAt, // 软删除时间戳（只读字段，入参不接收）
	}
}

// toAPIServiceTierForce domain 强制 service_tier 配置 → 契约对象：无配置 →
// nil（omitempty 省略键）；有配置 → 只输出非空档位（空列表档位不出现）。
func toAPIServiceTierForce(f domain.ServiceTierForce) *ServiceTierForce {
	if f.IsZero() {
		return nil
	}
	out := &ServiceTierForce{}
	if models, ok := f["priority"]; ok && len(models) > 0 {
		out.Priority = &models
	}
	if models, ok := f["ultrafast"]; ok && len(models) > 0 {
		out.Ultrafast = &models
	}
	if models, ok := f["flex"]; ok && len(models) > 0 {
		out.Flex = &models
	}
	if out.Priority == nil && out.Ultrafast == nil && out.Flex == nil {
		return nil
	}
	return out
}

// apiServiceTierForce 契约对象 → domain 强制 service_tier 配置的输入映射：
// nil（缺省/null）→ nil（保持原值/无配置）；非 nil → 保真透传非 nil 档位
// （含空列表与空串元素——校验统一在 service 层；显式 {} 得到空 map = 清空）。
func apiServiceTierForce(in *ServiceTierForce) map[string][]string {
	if in == nil {
		return nil
	}
	out := make(map[string][]string, 3)
	if in.Priority != nil {
		out["priority"] = *in.Priority
	}
	if in.Ultrafast != nil {
		out["ultrafast"] = *in.Ultrafast
	}
	if in.Flex != nil {
		out["flex"] = *in.Flex
	}
	return out
}

// multToNormal 万分数 → 正常值（API 展示换算：15000 → 1.5；1 USD = 100,000
// 单位同构——内部存储恒万分数，仅 API 边界换算）。委托 httpface 共享实现。
func multToNormal(v int) float64 { return httpface.MultBPToNormalValue(v) }

// normalToMult 正常值 → 万分数（API 输入换算：1.5 → 15000；math.Round 消除
// 浮点取整误差）。委托 httpface 共享实现。
//
// 返回 error 的唯一情形是「正但无法用 1bp 表示」（`0 < v < 0.0001`）：调用方必须
// 冒泡成 400（7 个写面全部如此），**不得**忽略 error 或另写一个无 error 通道的换算（那会把
// 0.00004 静默变成 0 = 免费）。
func normalToMult(v float64) (int, error) { return httpface.NormalToMultBPChecked(v) }

// apiMultiplierToMillis 生成类型倍率（正常值 *float64，nil = 未指定）→ 万分数
// *int；越界（<0 或 >10）→ 错误（400 文案）。
func apiMultiplierToMillis(v *float64) (*int, error) {
	if v == nil {
		return nil, nil
	}
	if *v < 0 || *v > 10 {
		return nil, errors.New("price_multiplier must be in [0, 10]")
	}
	m, err := normalToMult(*v)
	if err != nil {
		return nil, fmt.Errorf("price_multiplier: %w", err)
	}
	return &m, nil
}

// apiMultiplierMap 生成类型 multipliers（map[string]*float64，key = user_id /
// group_id 字符串）→ 万分数 map[int64]*int（nil 值 = 清除为未设置）；key 非法/
// 越界 → 错误。
func apiMultiplierMap(in map[string]*float64) (map[int64]*int, error) {
	if len(in) == 0 {
		return nil, nil
	}
	out := make(map[int64]*int, len(in))
	for k, v := range in {
		id, err := strconv.ParseInt(k, 10, 64)
		if err != nil {
			return nil, fmt.Errorf("multipliers: invalid key %q", k)
		}
		if v == nil {
			out[id] = nil // null = 清除为未设置
			continue
		}
		if *v < 0 || *v > 10 {
			return nil, fmt.Errorf("multipliers: price_multiplier must be in [0, 10] for id %d", id)
		}
		m, err := normalToMult(*v)
		if err != nil {
			return nil, fmt.Errorf("multipliers: id %d: %w", id, err)
		}
		out[id] = &m
	}
	return out, nil
}

// toAPIMultipliers 万分数 map[int64]*int → 契约类型 map[string]*float64（正常
// 值；nil = 未设置 → null）。nil 输入 → nil（omitempty 缺省不输出）。
func toAPIMultipliers(m map[int64]*int) *map[string]*float64 {
	if m == nil {
		return nil
	}
	out := make(map[string]*float64, len(m))
	for uid, v := range m {
		if v == nil {
			out[strconv.FormatInt(uid, 10)] = nil
			continue
		}
		f := multToNormal(*v)
		out[strconv.FormatInt(uid, 10)] = &f
	}
	return &out
}

// millisToUSD 单位 → USD float64（1 USD = 1e9 单位；handler 边界展示换算，
// 内部存储恒单位）。委托 httpface 共享实现（用户面模型目录同口径）。
func millisToUSD(millis int64) float64 { return httpface.UnitsToUSD(millis) }

// usdToMillis USD float64 → 单位（math.Round 消除浮点取整误差；API 输入边界
// 换算，内部存储恒单位）。委托 httpface 共享实现。
func usdToMillis(usd float64) int64 { return httpface.USDToUnits(usd) }

// millisToUSDPtr *int64（单位）→ *float64（USD）；nil 透传（价格矩阵可选列）。
// 委托 httpface 共享实现。
func millisToUSDPtr(v *int64) *float64 { return httpface.UnitsToUSDPtr(v) }

// usdToMillisPtr *float64（USD）→ *int64（单位）；nil 透传（缺省 = 清空该价）。
func usdToMillisPtr(v *float64) *int64 {
	if v == nil {
		return nil
	}
	i := usdToMillis(*v)
	return &i
}

// --- 图片价格 API 边界换算（单位规则与 pricings 相同，独立函数自文档化） ---
//
// 1 USD = domain.MoneyUnitsPerUSD（1e9）单位。token 价：USD/1M image tokens 经
// usdToMillis（USDToUnits）→ 单位/1M——与 pricings 同系数同口径，直接复用不另设
// 函数；per-image 价：USD/张 经同一个 USDToUnits → 单位/张（系数与 usdToMillis
// 相同但单位语义不同：按张 flat，不走 /1e6 除法，独立函数自文档化）。

// usdPerImageToMilliPtr *float64（USD/张）→ *int64（单位/张）；nil 透传。
func usdPerImageToMilliPtr(v *float64) *int64 { return usdToMillisPtr(v) }

// milliPerImageToUSDPtr *int64（单位/张）→ *float64（USD/张）；nil 透传。
// 委托 httpface 共享实现。
func milliPerImageToUSDPtr(v *int64) *float64 { return httpface.UnitsToUSDPtr(v) }

// --- 按单元价 API 边界换算（价格表三件套；单位规则独立，函数自文档化） ---
//
// 1 USD = domain.MoneyUnitsPerUSD（1e9）单位。按单元价：USD/次 经 USDToUnits →
// 单位/次（litellm input_cost_per_query 原生口径；系数与 usdToMillis 相同但
// 单位语义独立——按次 flat 计费不走 /1e6 除法，独立函数防误用）。

// usdPerCallToMilliPtr *float64（USD/次，litellm 原生口径）→ *int64（单位/次）；
// nil 透传。
func usdPerCallToMilliPtr(v *float64) *int64 { return usdToMillisPtr(v) }

// milliPerCallToUSDPtr *int64（单位/次）→ *float64（USD/次）；nil 透传。
// 委托 httpface 共享实现。
func milliPerCallToUSDPtr(v *int64) *float64 { return httpface.UnitsToUSDPtr(v) }

// toAPIUser 用户领域对象 → 契约类型（PasswordHash 永不下发；Balance 单位 →
// USD 展示换算；价格倍率按组挂在 group_assignment 上，User 无
// 倍率字段）。
func toAPIUser(u *domain.User) User {
	r := UserRole(u.Role)
	st := UserStatus(u.Status)
	return User{
		ID:             &u.ID,
		Email:          &u.Email,
		Role:           &r,
		Status:         &st,
		MaxConcurrency: &u.MaxConcurrency,
		Balance:        new(millisToUSD(u.Balance)),
		CreatedAt:      &u.CreatedAt,
		UpdatedAt:      &u.UpdatedAt,
	}
}

// toAPIBalanceLog 余额变动记录领域对象 → 契约类型（Amount/BalanceAfter 单位 →
// USD 展示换算；Amount 有符号——正=增加/负=减少）。
func toAPIBalanceLog(l *domain.BalanceLog) BalanceLog {
	return BalanceLog{
		ID:           l.ID,
		UserID:       l.UserID,
		Amount:       millisToUSD(l.Amount),
		BalanceAfter: millisToUSD(l.BalanceAfter),
		Source:       BalanceLogSource(l.Source),
		OperatorID:   l.OperatorID,
		Note:         l.Note,
		CreatedAt:    l.CreatedAt,
	}
}

// toAPIUsageLog 用量日志领域对象 → 契约类型（err_logs 分表后 usage_logs 无
// status_code/error_message——响应不含该两字段）。
//
// `payer_is_org` 是 P5 的**组织付款徽标**：只投影布尔（真值 = 出生定态
// `payer_kind='org'`），**绝不**透出 `payer_id`——徽标只显示「组织」（spec §9.3
// 「不泄露 org id」）。恒投影布尔（false 也落 JSON）：前端不需要三态。
func toAPIUsageLog(l *domain.UsageLog) UsageLog {
	f := RequestFormat(l.Format)
	et := ErrorType(l.ErrorType)
	payerIsOrg := l.PayerIsOrg()
	return UsageLog{
		ID:                         &l.ID,
		RequestID:                  l.RequestID,
		ClientIP:                   &l.ClientIP,
		GroupID:                    &l.GroupID,
		AccountID:                  &l.AccountID,
		TemplateID:                 &l.TemplateID,
		UserID:                     &l.UserID,
		KeyID:                      &l.KeyID,
		Model:                      &l.Model,
		MappedModel:                &l.MappedModel,
		Format:                     &f,
		ErrorType:                  &et,
		CommitState:                l.CommitState, // nil = 未知（历史行/未接事实路径）⇒ JSON null，不补默认值
		LatencyMS:                  &l.LatencyMS,
		TTFTMS:                     l.TTFTMS,
		InputTokens:                &l.InputTokens,
		PriceInputMillis:           l.PriceInputMillis,
		OutputTokens:               &l.OutputTokens,
		PriceOutputMillis:          l.PriceOutputMillis,
		TotalTokens:                &l.TotalTokens,
		CacheReadTokens:            &l.CacheReadTokens,
		PriceCacheReadMillis:       l.PriceCacheReadMillis,
		CacheCreationTokens:        &l.CacheCreationTokens,
		PriceCacheCreationMillis:   l.PriceCacheCreationMillis,
		CacheCreation1hTokens:      &l.CacheCreation1hTokens,
		PriceCacheCreation1hMillis: l.PriceCacheCreation1hMillis,
		CallCount:                  &l.CallCount,
		PricePerCallMillis:         l.PricePerCallMillis,
		Cost:                       &l.Cost,
		RawCost:                    &l.RawCost,
		BillingTier:                &l.BillingTier,
		AboveHit:                   &l.AboveHit,
		Overdraft:                  &l.Overdraft,
		PayerIsOrg:                 &payerIsOrg,
		CreatedAt:                  &l.CreatedAt,
	}
}

// toAPIErrLog 错误明细领域对象（*domain.UsageLog 瞬态审计字段投影）→ /err_logs
// 契约类型（瘦表字段：审计归属 + 错误面字段，无 token/价格列）。BillingTier 空
// = 未计费路径 → null（与 err_logs NULL 语义一致）。
func toAPIErrLog(l *domain.UsageLog) ErrLog {
	f := RequestFormat(l.Format)
	et := ErrorType(l.ErrorType)
	e := ErrLog{
		ID:           &l.ID,
		RequestID:    l.RequestID,
		ClientIP:     &l.ClientIP,
		GroupID:      &l.GroupID,
		AccountID:    &l.AccountID,
		TemplateID:   &l.TemplateID,
		UserID:       &l.UserID,
		KeyID:        &l.KeyID,
		Model:        &l.Model,
		Format:       &f,
		StatusCode:   &l.StatusCode,
		ErrorType:    &et,
		CommitState:  l.CommitState, // nil = 未知 ⇒ JSON null（不得展示为 not_sent/upstream_responded）
		ErrorMessage: l.ErrorMessage,
		LatencyMS:    &l.LatencyMS,
		CreatedAt:    &l.CreatedAt,
	}
	if l.BillingTier != "" {
		e.BillingTier = &l.BillingTier
	}
	if s := l.Stream; s != nil {
		names := s.Signals.Names()
		e.Stream = &ErrLogStream{Signals: make([]ErrLogStreamSignals, len(names)), SourceTerminalSeen: s.SourceTerminal.Bool()}
		for i, name := range names {
			e.Stream.Signals[i] = ErrLogStreamSignals(name)
		}
		if s.BytesKnown {
			e.Stream.BusinessBytes = &s.BusinessBytes
		}
	}
	return e
}

// toAPISetting 设置领域对象 → 契约类型。
func toAPISetting(s *domain.Setting) Setting {
	t := SettingType(s.Type)
	return Setting{
		Key:       &s.Key,
		Type:      &t,
		Value:     &s.Value,
		UpdatedAt: &s.UpdatedAt,
	}
}

// toAPITemplateFormatModels 把领域 map（键为 domain.RequestFormat）转换为契约
// map（键为 string）；nil 输入产出指向 nil map 的指针（wire 上仍为 "FormatModels":null）。
func toAPITemplateFormatModels(m map[domain.RequestFormat][]string) *map[string][]string {
	var out map[string][]string
	if m != nil {
		out = make(map[string][]string, len(m))
		for k, v := range m {
			out[string(k)] = v
		}
	}
	return &out
}
