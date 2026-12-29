// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package user

import (
	"context"
	"math"

	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/internal/httpface"
)

// redemptionValueToAPI 单位存储 → 契约面值（与 /admin 兑换码同规则）：
// balance/temp_balance → USD（1 USD = domain.MoneyUnitsPerUSD 单位）；
// concurrency → 并发数 float64 直出（非货币，仅类型转换——整数精确）。
func redemptionValueToAPI(typ domain.RedemptionType, millis int64) float64 {
	if typ == domain.RedemptionTypeConcurrency {
		return float64(millis)
	}
	return httpface.UnitsToUSD(millis)
}

// toAPIUser 用户领域对象 → 契约类型（口令散列永不下发；Balance 单位 → USD
// 展示换算——1 USD = domain.MoneyUnitsPerUSD 单位，与 /admin 用户端点同语义；
// 价格倍率按组挂载，User 无倍率字段）。
func toAPIUser(u *domain.User) User {
	r := UserRole(u.Role)
	st := UserStatus(u.Status)
	return User{
		ID:             &u.ID,
		Email:          &u.Email,
		Role:           &r,
		Status:         &st,
		MaxConcurrency: &u.MaxConcurrency,
		Balance:        new(httpface.UnitsToUSD(u.Balance)),
		CreatedAt:      &u.CreatedAt,
		UpdatedAt:      &u.UpdatedAt,
	}
}

// toAPIGroup 组领域对象 → 契约类型（/api/user/groups 只读列表；PriceMultiplier
// 万分数 → 正常值 float64，API 边界换算）。
func toAPIGroup(g *domain.Group) Group {
	v := GroupVisibility(g.Visibility)
	return Group{
		ID:              &g.ID,
		Name:            &g.Name,
		Description:     new(g.Description),
		Visibility:      &v,
		PriceMultiplier: new(float64(g.PriceMultiplier) / 10000.0),
		CreatedAt:       &g.CreatedAt,
		UpdatedAt:       &g.UpdatedAt,
		DeletedAt:       g.DeletedAt, // 软删除时间戳（只读字段；已删组不进可选列表）
	}
}

// toAPIUserGroup 组领域对象 → 契约类型（Group 全部字段 + 附加式用户级有效倍率）。
// eff 为已换算的正常值（nil = 有效倍率不可得 → JSON 显式 null，前端回落
// Group.PriceMultiplier）。描述只谈倍率，不含时区句（spec §3.4）。
func toAPIUserGroup(g *domain.Group, eff *float64) UserGroup {
	base := toAPIGroup(g)
	return UserGroup{
		ID:                  base.ID,
		Name:                base.Name,
		Description:         base.Description,
		Visibility:          base.Visibility,
		PriceMultiplier:     base.PriceMultiplier,
		ProtocolConvert:     base.ProtocolConvert,
		CreatedAt:           base.CreatedAt,
		UpdatedAt:           base.UpdatedAt,
		DeletedAt:           base.DeletedAt,
		EffectiveMultiplier: eff,
	}
}

// toAPIKey key 领域对象 → 契约类型（明文长期回显——列表/详情/创建/轮换）。
func toAPIKey(k *domain.Key) Key {
	st := KeyStatus(k.Status)
	return Key{
		ID:             &k.ID,
		UserID:         &k.UserID,
		GroupID:        &k.GroupID,
		GroupName:      &k.GroupName,
		Name:           &k.Name,
		Key:            &k.KeyRaw,
		Status:         &st,
		MaxConcurrency: &k.MaxConcurrency,
		Quota:          &k.Quota,
		QuotaUsed:      &k.QuotaUsed,
		CreatedAt:      &k.CreatedAt,
		UpdatedAt:      &k.UpdatedAt,
		DeletedAt:      k.DeletedAt, // 软删除时间戳（只读字段；已删 key 不进列表，GET 单个可查）
	}
}

// toAPIUsageLog 用量日志领域对象 → 用户面契约类型（/api/user/usage_logs；
// UserUsageLog 无 AccountID/TemplateID——用户无上游账号拓扑概念；err_logs
// 分表后无 status_code/error_message 字段）。
//
// `payer_is_org` 是 P5 的**组织付款徽标**：只投影布尔（真值 = 出生定态
// `payer_kind='org'`），**绝不**透出 `payer_id`——徽标只显示「组织」（spec §9.3
// 「不泄露 org id」）。恒投影布尔（false 也落 JSON）：前端不需要三态。
func toAPIUsageLog(l *domain.UsageLog) UserUsageLog {
	f := RequestFormat(l.Format)
	et := ErrorType(l.ErrorType)
	payerIsOrg := l.PayerIsOrg()
	return UserUsageLog{
		ID:                         &l.ID,
		RequestID:                  &l.RequestID,
		ClientIP:                   &l.ClientIP,
		GroupID:                    &l.GroupID,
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

// toAPIErrLog 错误明细领域对象 → 用户面契约类型（/api/user/err_logs；
// UserErrLog 无 AccountID/TemplateID——用户无上游账号拓扑概念；BillingTier
// 空 = 未计费路径 → null）。只对本地准入说明保留原文，上游诊断仅供匹配规则。
func (h *UserAPI) toAPIErrLog(l *domain.UsageLog) UserErrLog {
	f := RequestFormat(l.Format)
	et := ErrorType(l.ErrorType)
	e := UserErrLog{
		ID:          &l.ID,
		RequestID:   &l.RequestID,
		ClientIP:    &l.ClientIP,
		GroupID:     &l.GroupID,
		UserID:      &l.UserID,
		KeyID:       &l.KeyID,
		Model:       &l.Model,
		Format:      &f,
		StatusCode:  &l.StatusCode,
		ErrorType:   &et,
		CommitState: l.CommitState, // nil = 未知 ⇒ JSON null（不得展示为 not_sent/upstream_responded）
		LatencyMS:   &l.LatencyMS,
		CreatedAt:   &l.CreatedAt,
	}
	if msg, ok := h.sanitizeErrLog(l); ok {
		e.ErrorMessage = &msg
	} else {
		e.ErrorMessage = l.ErrorMessage
	}
	if l.BillingTier != "" {
		e.BillingTier = &l.BillingTier
	}
	if s := l.Stream; s != nil {
		names := s.Signals.PublicNames()
		e.Stream = &UserErrLogStream{Signals: make([]UserErrLogStreamSignals, len(names)), SourceTerminalSeen: s.SourceTerminal.Bool()}
		for i, name := range names {
			e.Stream.Signals[i] = UserErrLogStreamSignals(name)
		}
		if s.BytesKnown {
			e.Stream.BusinessBytes = &s.BusinessBytes
		}
	}
	return e
}

const upstreamRejectedMsg = "upstream rejected request"

// errTypeKind error_type → 规则事件类别（行级脱敏全函数映射）：Err4xx→4xx、
// Err429→429、Err5xx→5xx、ErrNetwork→network、ErrAbort→5xx、ErrTimeout→5xx
// （后两者保守——半异常行可能含上游文本）；其余 error_type（ErrAuth/ErrBilling/
// ErrNoAccount/ErrNone 等本地拒绝行）一律无 kind——不参与策略匹配，原样返回
// （本地拒绝行 message 恒网关文案 "invalid gateway key"/"no available account"
// 等，无泄漏面）。
func errTypeKind(et domain.ErrorType) (domain.RuleKind, bool) {
	switch et {
	case domain.Err4xx:
		return domain.RuleKind4xx, true
	case domain.Err429:
		return domain.RuleKind429, true
	case domain.Err5xx:
		return domain.RuleKind5xx, true
	case domain.ErrNetwork:
		return domain.RuleKindNetwork, true
	case domain.ErrAbort:
		return domain.RuleKind5xx, true
	case domain.ErrTimeout:
		// 用户面保守：与 ErrAbort 同档（timeout 也可能已下发部分业务帧，
		// 归到 5xx 让用户侧看到「上游故障」而不是别的）。
		return domain.RuleKind5xx, true
	}
	return 0, false
}

// sanitizeErrLog 为上游故障提供公开文案。只有不参与匹配的本地行返回 false。
// 日志原文可能包含内部诊断，不能用实时响应的透传规则恢复。
func (h *UserAPI) sanitizeErrLog(l *domain.UsageLog) (string, bool) {
	k, ok := errTypeKind(l.ErrorType)
	if !ok {
		return "", false
	}
	if h.rules != nil {
		q := ErrLogQuery{
			AccountID: l.AccountID, TemplateID: l.TemplateID,
			Model: l.MappedModel, Kind: k,
		}
		if q.Model == "" {
			q.Model = l.Model
		}
		if l.GroupID > 0 {
			q.GroupID = &l.GroupID
		}
		// 流内失败也可能没有状态码；此时不能命中带 HTTP 状态条件的规则。
		if l.StatusCode > 0 {
			q.HTTPStatus = &l.StatusCode
		}
		if l.ErrorMessage != nil {
			q.ErrorMessage = *l.ErrorMessage
		}
		if msg, ok := h.rules.ClassifyErrLog(context.Background(), q); ok {
			return msg, true
		}
	}
	switch l.ErrorType {
	case domain.Err4xx:
		return upstreamRejectedMsg, true
	case domain.Err429:
		return "rate limited", true
	default:
		return "Upstream request failed", true
	}
}

// toAPIStatsCapabilities 能力投影 → 用户面包内线缆类型（与
// internal/handler/stat.go 的同名函数是**逐句同构的双份**——两面各自生成
// schema 类型，跨包不可共用，这是本仓库既有的双面包惯例：
// toAPIEntityStatTrendPoint / toAPIStatTTFTSummary 同样各有一份）。
// 无数值字面量：上限/覆盖天数全部来自同一份 domain KIND 矩阵投影。
func toAPIStatsCapabilities(c domain.Capabilities) StatsCapabilities {
	kinds := make(map[string]StatsKindCapability, len(c.Kinds))
	for id, k := range c.Kinds {
		storages := make([]StatsKindCapabilityStorages, 0, len(k.Storages))
		caps := make(map[string]int64, len(k.Storages))
		days := make(map[string]int, len(k.Storages))
		for _, s := range k.Storages {
			name := s.String()
			storages = append(storages, StatsKindCapabilityStorages(name))
			caps[name] = k.CostCapSeconds[s]
			days[name] = k.CoverageDays[s]
		}
		kinds[string(id)] = StatsKindCapability{
			Grouping:       k.Grouping.String(),
			Storages:       storages,
			CostCapSeconds: caps,
			CoverageDays:   days,
		}
	}
	return StatsCapabilities{
		BucketGridSeconds: int(c.BucketGridSeconds),
		Kinds:             kinds,
		// P5 K17：报表天数上限（运行时 usage.stats_retention_days）与组织维度可用性
		// ——与 admin 面同一份投影、逐字段搬运，本层零数字。
		MaxDays: c.MaxDays,
		Dims: OrgStatsDims{
			OrgModel: c.Dims.OrgModel,
			OrgGroup: c.Dims.OrgGroup,
			KeyUsage: c.Dims.KeyUsage,
		},
	}
}

func toAPIEntityStatTrendPoint(b *domain.EntityStatBucket) StatTrendPoint {
	var avg float64
	if b.TTFTCount > 0 {
		avg = math.Round(float64(b.TTFTTotalMS) / float64(b.TTFTCount))
	}
	return StatTrendPoint{
		BucketTime:          &b.BucketTime,
		RequestCount:        &b.RequestCount,
		ErrorCount:          &b.ErrorCount,
		CallCount:           &b.CallCount,
		InputTokens:         &b.InputTokens,
		OutputTokens:        &b.OutputTokens,
		TotalTokens:         &b.TotalTokens,
		CacheReadTokens:     &b.CacheReadTokens,
		CacheCreationTokens: &b.CacheCreationTokens,
		Cost:                new(httpface.UnitsToUSD(b.Cost)),
		RawCost:             new(httpface.UnitsToUSD(b.RawCost)),
		TTFTAvgMS:           new(avg),
		TTFTMaxMS:           &b.TTFTMaxMS,
	}
}

func toAPIStatTTFTSummary(s *domain.TTFTSummary) StatTTFTSummary {
	if s == nil {
		s = &domain.TTFTSummary{Source: "sketch"}
	}
	src := StatTTFTSummarySource(s.Source)
	return StatTTFTSummary{
		Count:  s.Count,
		AvgMS:  float64(s.AvgMS),
		P50MS:  s.P50MS,
		P95MS:  s.P95MS,
		P99MS:  s.P99MS,
		MaxMS:  s.MaxMS,
		Source: src,
	}
}
