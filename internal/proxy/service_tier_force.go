// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package proxy

import (
	"github.com/is7qin/c3api/internal/billing"
	"github.com/is7qin/c3api/internal/domain"
)

// resolveForcedTier 只允许三种强制档；无配置、未命中或非法配置均返回 TierAuto。
func resolveForcedTier(m *domain.ServiceTierForceMatcher, model string) billing.Tier {
	raw, ok := m.Resolve(model)
	if !ok {
		return billing.TierAuto
	}
	tier := billing.NormalizeTier(raw)
	switch tier {
	case billing.TierPriority, billing.TierUltrafast, billing.TierFlex:
		return tier
	}
	return billing.TierAuto
}

func (rm *reqMeta) forcedWire() string {
	if rm.forceTier == billing.TierAuto {
		return ""
	}
	return rm.forceTier.String()
}

// canReachResponses 报告该客户端格式的命中请求是否必须把 service_tier 转发策略
// 延迟到路由定稿后：responses 直连恒真；其他格式仅当组配置了到 responses 的
// 转换方向（转换回退成功后最终上行格式 = responses）；其余格式最终不可能落在
// responses，前置执行策略即可。方向判定复用 convertedRoute（唯一转换方向匹配）。
func canReachResponses(format domain.RequestFormat, converts []domain.ProtocolConvert) bool {
	if format == domain.FormatOpenAIResponses {
		return true
	}
	target, _, ok := convertedRoute(converts, format)
	return ok && target == domain.FormatOpenAIResponses
}
