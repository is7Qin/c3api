// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package proxy

import (
	"github.com/is7qin/c3api/internal/billing"
	"github.com/is7qin/c3api/internal/domain"
)

// resolveForcedTier 解析分组级 service_tier 强制覆盖：命中 allowlist 时返回强制
// 后的计费档位与线上（wire）值；无配置 / 未命中 / 非法档位配置 → false。
// 热路径一次 matcher 判空 + 一次精确 map 查找，零分配。
func resolveForcedTier(m *domain.ServiceTierForceMatcher, model string) (tier billing.Tier, wire string, hit bool) {
	if m == nil {
		return billing.TierAuto, "", false
	}
	raw, ok := m.Resolve(model)
	if !ok {
		return billing.TierAuto, "", false
	}
	tier = billing.NormalizeTier(raw)
	switch tier {
	case billing.TierPriority, billing.TierUltrafast, billing.TierFlex:
		return tier, tier.String(), true
	}
	return billing.TierAuto, "", false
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
