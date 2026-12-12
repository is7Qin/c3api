// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

// Package billing 计费核心：service_tier 归一化 + 价格矩阵纯函数计算。
// 纯函数零分配零锁；扣费落库与请求路径分离。
package billing

import (
	"math"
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

// 溢出预算（spec money-unit-scale：最小金额单位 = 1e-9 USD，价列量纲随之 ×10⁴）：
// 合法域单段 t×p ≤ **1e17**（t ≤ 1e6 tokens/请求、p ≤ 1e11 单位/1M tokens——价列
// 现在存的是 1e-9 USD 单位，旧口径 1e7 已作废），五分量合计 ≤ 5e17；**求和后**
// 才除 milliPerMillion（1e6）⇒ cost ≤ 5e11 单位（= $500/请求），再乘倍率
// （≤1e5 bp）⇒ ≤ 5e16 < MaxInt64 ≈ 9.22e18（约 184 倍余量）。
//
// ⚠ 不要把「合计 5e17」直接乘倍率当成上界（5e17×1e5 = 5e22 是**错的**读法）：
// 倍率作用在**已除过 1e6** 的 cost 上，见 applyMultiplier（internal/proxy）。
//
// fast 万分数上界由钳制强制（双保险：本函数 fast 分支 + pricing fetch assign 同钳
// > 1e5 → 1e5——快照可经任何途径进入超界值含手动 DB 操作，钳后本预算先决条件恢复
// 成立）。价格列已由写路径校验 ≥ 0（service 校验/fetcher validCost）；负数 token
// 钳 0。除 1e6 在求和后一次完成（单位/1M tokens → 单位）。
const (
	milliPerMillion = 1_000_000 // 单位/1M tokens → 单位的除数
)

// segBudget 单乘积上界（溢出钳制）：成本函数当前 5 个乘积分量（in/out/
// cache_read/cache_write_5m/cache_write_1h），仍在按 8 个乘积预留的预算内
// （5 ≤ 8）：各乘积钳制后总和 ≤ 8×segBudget ≤ MaxInt64 - milliPerMillion/2，
// 末次 (raw + 5e5) 四舍五入不回绕。
const segBudget = (math.MaxInt64 - milliPerMillion/2) / 8

// clampToken 恶意防护：恶意/异常上游可报超大 token 数（如 9e15），t×p 会
// 回绕成负 cost（扣费变反向入账）。乘法前把 token 钳到 segBudget/p，乘积
// 恒 ≤ segBudget；合法输入（t ≤ 1e6、p ≤ 1e11 → 乘积 ≤ 1e17）远低于上界，
// 正常路径仅一次除法一次比较，零分配。负数 token 已在 Cost 入口钳 0。
// ⚠ 上界的"合法域"随最小金额单位变化：p 的量纲是**单位/1M tokens**，单位
// 从 1e-5 USD 改到 1e-9 USD 后同一美元价对应的 p 大了 1e4 倍（spec
// money-unit-scale），所以 1e17 而不是 1e13。
func clampToken(t, p int64) int64 {
	if p > 0 {
		if lim := segBudget / p; t > lim {
			return lim
		}
	}
	return t
}

// imageTotalCap 生图成本的天花板（溢出兜底）：单请求生图总成本 ≤ MaxInt64/100_000
// （= 9.2e13 单位）。除数的来历是**倍率余量**：cost 之后要过 applyMultiplier
// （≤ 100000 bp），留 1e5 的乘积空间 ⇒ 9.2e13 × 1e5 < MaxInt64。
// 单位是**最小金额单位**（1e-9 USD）⇒ 语义天花板 = 单请求 ≤ $92,233（旧 1e-5 USD
// 单位下同一常量 = $922M）。它只防 t×p 回绕，不是业务限额；真实上限由价表决定。
// 单位再变（例如 1e-11）必须重算这个数，别照抄。
const imageTotalCap = math.MaxInt64 / 100_000

// CostFromResolvedCacheTTL 分 TTL 的缓存写成本（spec 2026-12-01-cache-ttl-billing
// R3.1/R3.2）：cc5m/cc1h 是缓存写的 5m/1h 明细（调用方已完成 cc = cc5m + cc1h
// 的拆分与钳制），分别走 CacheWritePerM / CacheWrite1hPerM。
//
// 1h 价回退（F6 parity）：CacheWrite1hPerM == nil → 按 5m 价；非 nil（含 0）不
// 回退——0 = 手工显式免费（与 LiteLLM 的 0/负 → nil 语义不同，见 R2.8）。
// 两价皆 nil 时 cc1h 分量 0（不是免费声明，只是无价）。不做 input×2 折算。
//
// 溢出：5 个分量各自 clampToken 后乘积 ≤ segBudget、合计 ≤ 5×segBudget ≤
// 8×segBudget（segBudget 的乘积预算按 8 个乘法留余量，5 ≤ 8 仍成立），末次
// (raw + 5e5) 四舍五入不回绕。全分量只在**最后取整一次**（逐分量 half-up 会
// 把 0.5+0.5 攒成 2 而不是 1，I4）。
func CostFromResolvedCacheTTL(rp domain.ResolvedPrices, pt, ct, cr, cc5m, cc1h int64) int64 {
	clamp := func(t int64) int64 {
		if t < 0 {
			return 0
		}
		return t
	}
	pt, ct, cr, cc5m, cc1h = clamp(pt), clamp(ct), clamp(cr), clamp(cc5m), clamp(cc1h)
	orInt := func(v *int64) int64 {
		if v == nil {
			return 0
		}
		return *v
	}
	// 1h 价 nil → 5m 回退（LiteLLM 同款）；非 nil 0 不触发回退（显式免费）。
	w5 := orInt(rp.CacheWritePerM)
	w1 := w5
	if rp.CacheWrite1hPerM != nil {
		w1 = *rp.CacheWrite1hPerM
	}
	raw := clampToken(pt, orInt(rp.InputPerM))*orInt(rp.InputPerM) +
		clampToken(ct, orInt(rp.OutputPerM))*orInt(rp.OutputPerM) +
		clampToken(cr, orInt(rp.CacheReadPerM))*orInt(rp.CacheReadPerM) +
		clampToken(cc5m, w5)*w5 +
		clampToken(cc1h, w1)*w1
	return (raw + milliPerMillion/2) / milliPerMillion
}

// ImageCostFromResolved image branch via unified ResolvedPrices.
//
// 分量**互斥、按张优先**：price_per_image（按张）与
// img_in/out_tok_per_m（图像 token）二选一，同时配置时按张赢——不再相加。
// 判据是「按张列非 NULL」而不是「> 0」：显式配 0 表示按张免费，同样压过 token
// 价（与按次价 0 = 免费的口径一致），否则「免费」会被静默改写成按 token 收费。
//
// count <= 0（上游没给出张数）才回落到图像 token 分量：没有张数就没有按张
// 计费的乘数，此时按 token 收是唯一有数据支撑的口径。
func ImageCostFromResolved(rp domain.ResolvedPrices, inTok, outTok, count int64) int64 {
	clamp := func(t int64) int64 {
		if t < 0 {
			return 0
		}
		return t
	}
	inTok, outTok, count = clamp(inTok), clamp(outTok), clamp(count)
	if perP := rp.PricePerImage; perP != nil && count > 0 {
		p := *perP
		if p <= 0 {
			return 0
		}
		if lim := imageTotalCap / p; count > lim {
			count = lim
		}
		return min(count*p, imageTotalCap)
	}
	var inP, outP int64
	if rp.ImgInTokPerM != nil {
		inP = *rp.ImgInTokPerM
	}
	if rp.ImgOutTokPerM != nil {
		outP = *rp.ImgOutTokPerM
	}
	raw := clampToken(inTok, inP)*inP + clampToken(outTok, outP)*outP
	return min((raw+milliPerMillion/2)/milliPerMillion, imageTotalCap)
}

// CallCostFromResolved per-call branch.
func CallCostFromResolved(rp domain.ResolvedPrices, count int64) int64 {
	if count < 0 {
		count = 0
	}
	if rp.PricePerCall == nil {
		return 0
	}
	if p := *rp.PricePerCall; p > 0 {
		if count > imageTotalCap/p {
			count = imageTotalCap / p
		}
		return count * p
	}
	return 0
}
