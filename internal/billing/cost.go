// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

// Package billing 计费核心：service_tier 归一化 + 价格矩阵纯函数计算。
// 纯函数零分配零锁；扣费落库与请求路径分离。
package billing

import (
	"strings"

	"github.com/is7qin/c3api/internal/domain"
)

// Tier service_tier 归一化档位。与 sub2api 的 fast→priority 归一不同：fast
// 为独立档位（Anthropic Fast Mode 整单倍率，Anthropic 官方语义）；
// ultrafast 同为独立档（OpenAI Ultrafast，不 alias priority/fast）。
type Tier int

const (
	TierAuto Tier = iota // 默认档（auto/default/scale/空/未知，恒透传）
	TierFast             // Anthropic Fast Mode（fast_multiplier 整单倍率）
	TierPriority
	TierFlex
	TierUltrafast // OpenAI Ultrafast 档（独立单价档）
)

// String 归一化字符串（UsageLog.BillingTier 落库值）。
func (t Tier) String() string {
	switch t {
	case TierFast:
		return "fast"
	case TierPriority:
		return "priority"
	case TierFlex:
		return "flex"
	case TierUltrafast:
		return "ultrafast"
	default:
		return "auto"
	}
}

// NormalizeTier 归一化请求 service_tier：小写去空格；fast/priority/flex/
// ultrafast 精确匹配；空/auto/default/scale/未知 → TierAuto（默认档）。
func NormalizeTier(raw string) Tier {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "fast":
		return TierFast
	case "priority":
		return TierPriority
	case "flex":
		return TierFlex
	case "ultrafast":
		return TierUltrafast
	default:
		return TierAuto
	}
}

// TierPolicyMode service_tier 转发策略（settings 键 service_tier_policy_priority
// / service_tier_policy_flex / service_tier_policy_fast /
// service_tier_policy_ultrafast；缺失/未知值 → passthrough 默认）。auto/空恒
// 透传（proxy 侧短路，不查策略）。
type TierPolicyMode string

const (
	TierPolicyPassthrough TierPolicyMode = "passthrough" // 原样转发（默认）
	TierPolicyStrip       TierPolicyMode = "strip"       // 转发体删除 service_tier 字段
	TierPolicyReject      TierPolicyMode = "reject"      // 直接 400 拒绝（不转发）
)

const milliPerMillion = 1_000_000 // 单位/1M tokens → 单位的除数

// CacheWritePriceSum 成本与均价快照共用的 TTL 乘积和（尚未取整）。
// 1h 价缺失回退 5m 价；显式 0 不回退。两价皆 nil 时该分量不贡献成本。
func CacheWritePriceSum(rp domain.ResolvedPrices, cc5m, cc1h int64) domain.PriceSum {
	w1 := rp.CacheWrite1hPerM
	if w1 == nil {
		w1 = rp.CacheWritePerM
	}
	var sum domain.PriceSum
	sum.Add(cc5m, rp.CacheWritePerM)
	sum.Add(cc1h, w1)
	return sum
}

// CostFromResolvedCacheTTL 合计五个分量后只取整一次（逐分量 half-up 会把
// 0.5+0.5 攒成 2 而不是 1）。false = 成本超出 int64，不是免费。
func CostFromResolvedCacheTTL(rp domain.ResolvedPrices, pt, ct, cr, cc5m, cc1h int64) (int64, bool) {
	sum := CacheWritePriceSum(rp, cc5m, cc1h)
	sum.Add(pt, rp.InputPerM)
	sum.Add(ct, rp.OutputPerM)
	sum.Add(cr, rp.CacheReadPerM)
	return sum.Round(milliPerMillion)
}

// ImageCostFromResolved 图片按张与按 token 互斥；有张数且按张价非 nil 时
// 优先按张（含显式 0 免费），否则才按图像 token。false = 成本超出 int64。
func ImageCostFromResolved(rp domain.ResolvedPrices, inTok, outTok, count int64) (int64, bool) {
	var sum domain.PriceSum
	if rp.PricePerImage != nil && count > 0 {
		sum.Add(count, rp.PricePerImage)
		return sum.Round(1)
	}
	sum.Add(inTok, rp.ImgInTokPerM)
	sum.Add(outTok, rp.ImgOutTokPerM)
	return sum.Round(milliPerMillion)
}

// CallCostFromResolved 按次价（单位/次）不除以 1M。false = 成本超出 int64。
func CallCostFromResolved(rp domain.ResolvedPrices, count int64) (int64, bool) {
	var sum domain.PriceSum
	sum.Add(count, rp.PricePerCall)
	return sum.Round(1)
}
