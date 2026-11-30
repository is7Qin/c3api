// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE.commercial. Copyright (c) 2026 is7Qin.

package domain

import (
	"fmt"
	"time"
)

// 价格解析核：entry → ResolvedPrices 基底 + 首中即停变体应用 + 可选的组覆盖规则层。
// 纯函数、零外部依赖——service 快照读与测试假实现共用同一实现（防逻辑漂移）。

// ResolveEntryPrices 统一价格解析：
//
//  1. 全局基底：entry 分量 + 按 seq 升序第一条匹配（tier/上下文/时段/星期 AND 组合）
//     的全局变体应用 mult_bp/set_*；variants 无需预排序——调用方按 seq 升序传入，
//     首中即停。entry==nil ⇒ 全局无价，尝试自立价（见 2）。
//  2. 组覆盖层（override != nil）：**在全局变体之后**再按同一规则语言首中一条应用
//     （组说了算，且组未配置字段仍按全局生效）。全局基底存在时 override.Mode 一律
//     忽略（陈旧行 tolerated）；全局基底缺失且 override.Mode != nil 时，用组无条件
//     规则合成自立价基底，条件规则再叠加。
//  3. 返回的 VariantSeq 只记录**全局变体** seq；组规则命中不写（同「命中哪条组
//     规则不进 usage_logs」口径）。
//
// 热路径（entry != nil）按 **spec §4.3 r4.2** 刻意内联 BASE 的基底字面量 + 首中
// 变体循环：P1 实测把这段抽成 helper 后 variant-hit 路径 +8.45%（applyEffect 体量
// 606 远超 Go 内联预算 80 ⇒ 每次命中一次真实调用并迫使 rp spill），违反「特性未
// 使用时零额外消耗」。因此 firstMatch/applyEffect 只服务 override 层与自立价路径
// （BASE 的基底字面量/变体循环也不再抽 helper），特性未启用时解析只多一次
// `override != nil` 判断、0 分配。行为对照基线就是内联版本（price_resolve_test.go
// 全绿 + TestResolveEntryPricesExtractionParity 的 legacy 副本逐值对拍）。
func ResolveEntryPrices(entry *PriceEntry, variants []*PriceVariant,
	override *GroupPriceOverride, tier string, promptTokens int64, at time.Time) (ResolvedPrices, bool) {
	if entry != nil {
		// —— 与 BASE price_resolve.go:22-74 逐字一致的内联热路径（勿抽 helper）——
		rp := ResolvedPrices{
			Mode:           entry.Mode,
			InputPerM:      entry.InputPerM,
			OutputPerM:     entry.OutputPerM,
			CacheReadPerM:  entry.CacheReadPerM,
			CacheWritePerM: entry.CacheWritePerM,
			PricePerCall:   entry.PricePerCall,
			ImgInTokPerM:   entry.ImgInTokPerM,
			ImgOutTokPerM:  entry.ImgOutTokPerM,
			PricePerImage:  entry.PricePerImage,
			Provider:       entry.Provider,
		}
		for _, v := range variants {
			if !variantMatches(v, tier, promptTokens, at) {
				continue
			}
			seq := v.Seq
			rp.VariantSeq = &seq
			if v.MultBP != nil {
				mult := int64(*v.MultBP)
				if mult < 0 {
					mult = 0
				} else if mult > 100000 {
					mult = 100000
				}
				applyMult := func(p **int64) {
					if *p != nil {
						val := (**p*mult + 5000) / 10000
						if val < 0 {
							return
						}
						setInt64Ptr(p, &val) // copy new pointer; never alias snapshot-owned memory
					}
				}
				applyMult(&rp.InputPerM)
				applyMult(&rp.OutputPerM)
				applyMult(&rp.CacheReadPerM)
				applyMult(&rp.CacheWritePerM)
				applyMult(&rp.PricePerCall)
				applyMult(&rp.ImgInTokPerM)
				applyMult(&rp.ImgOutTokPerM)
				applyMult(&rp.PricePerImage)
			}
			setInt64Ptr(&rp.InputPerM, v.SetInputPerM)
			setInt64Ptr(&rp.OutputPerM, v.SetOutputPerM)
			setInt64Ptr(&rp.CacheReadPerM, v.SetCacheReadPerM)
			setInt64Ptr(&rp.CacheWritePerM, v.SetCacheCreationPerM)
			setInt64Ptr(&rp.PricePerCall, v.SetPricePerCall)
			setInt64Ptr(&rp.ImgInTokPerM, v.SetImgInTokPerM)
			setInt64Ptr(&rp.ImgOutTokPerM, v.SetImgOutTokPerM)
			setInt64Ptr(&rp.PricePerImage, v.SetPricePerImage)
			break
		}
		if override != nil {
			// 组规则层只在特性启用时执行：同一规则语言首中一条，叠加在全局结果上。
			// 有 base 时无条件规则就是普通规则层（照常参与首中），不再特殊降解。
			if r := firstMatch(override.Rules, tier, promptTokens, at); r != nil {
				applyEffect(&rp, r)
			}
		}
		return rp, true
	}

	// 全局基底缺失：只有「自立价」覆盖（mode 非空）才能计价；否则维持现状 402 语义。
	if override == nil || override.Mode == nil {
		return ResolvedPrices{}, false
	}
	u := override.UnconditionalRule()
	if u == nil {
		return ResolvedPrices{}, false // DB 手改防御：先于任何解引用
	}
	var rp ResolvedPrices
	applyEffect(&rp, u)
	rp.Mode = *override.Mode
	// 防御：合成基底必须可定价（合法写面保证；DB 手改 → 402 而不是错价）。
	if !syntheticBasePriced(&rp) {
		return ResolvedPrices{}, false
	}
	rules := override.ConditionalRules()
	if r := firstMatch(rules, tier, promptTokens, at); r != nil {
		applyEffect(&rp, r)
	}
	return rp, true
}

// firstMatch 返回按 seq 升序**第一条**条件全过的变体/规则；无命中 nil。
// 首中即停是唯一匹配语义（不引入优先级算术）；nil 条目跳过（装配错误防御，
// 生产装载不会产生 nil）。
//
// 只服务组覆盖层与自立价路径：未启用特性的热路径按 spec §4.3 r4.2 保持内联，
// **不**经过本函数（抽取实测使 variant-hit 路径 +8.45%）。
func firstMatch(list []*PriceVariant, tier string, promptTokens int64, at time.Time) *PriceVariant {
	for _, v := range list {
		if v != nil && variantMatches(v, tier, promptTokens, at) {
			return v
		}
	}
	return nil
}

// applyEffect 应用一条变体/组规则的效果：先 mult_bp（钳制 [0,100000] 后对**当前
// 全部已定价分量**乘算并取整），再 8 个 set_* 绝对覆盖。无返回值：rp 就地更新。
//
// 只服务组覆盖层与自立价路径（特性启用后才执行）：体量 606 超出 Go 内联预算 80，
// 每次调用都是真实函数调用——因此 spec §4.3 r4.2 明确要求**不**把它用于未启用特性
// 的热路径（BASE 那段实现逐字内联在 ResolveEntryPrices 里）。
func applyEffect(rp *ResolvedPrices, v *PriceVariant) {
	if v.MultBP != nil {
		mult := int64(*v.MultBP)
		if mult < 0 {
			mult = 0
		} else if mult > 100000 {
			mult = 100000
		}
		applyMult := func(p **int64) {
			if *p != nil {
				val := (**p*mult + 5000) / 10000
				if val < 0 {
					return
				}
				setInt64Ptr(p, &val) // copy new pointer; never alias snapshot-owned memory
			}
		}
		applyMult(&rp.InputPerM)
		applyMult(&rp.OutputPerM)
		applyMult(&rp.CacheReadPerM)
		applyMult(&rp.CacheWritePerM)
		applyMult(&rp.PricePerCall)
		applyMult(&rp.ImgInTokPerM)
		applyMult(&rp.ImgOutTokPerM)
		applyMult(&rp.PricePerImage)
	}
	setInt64Ptr(&rp.InputPerM, v.SetInputPerM)
	setInt64Ptr(&rp.OutputPerM, v.SetOutputPerM)
	setInt64Ptr(&rp.CacheReadPerM, v.SetCacheReadPerM)
	setInt64Ptr(&rp.CacheWritePerM, v.SetCacheCreationPerM)
	setInt64Ptr(&rp.PricePerCall, v.SetPricePerCall)
	setInt64Ptr(&rp.ImgInTokPerM, v.SetImgInTokPerM)
	setInt64Ptr(&rp.ImgOutTokPerM, v.SetImgOutTokPerM)
	setInt64Ptr(&rp.PricePerImage, v.SetPricePerImage)
}

// syntheticBasePriced 判定「自立价合成基底」是否可定价（与写面 ④e 同一分量口径）：
//
//	token: input+output 齐；call: price_per_call；image: 任一图像分量。
//
// 合法写面到不了缺失（P3 校验 400），这里只为 DB 手改兜底。
func syntheticBasePriced(rp *ResolvedPrices) bool {
	switch rp.Mode {
	case PriceModeToken:
		return rp.InputPerM != nil && rp.OutputPerM != nil
	case PriceModeCall:
		return rp.PricePerCall != nil
	case PriceModeImage:
		return rp.ImgInTokPerM != nil || rp.ImgOutTokPerM != nil || rp.PricePerImage != nil
	default:
		return false
	}
}

// setInt64Ptr points *dst at a fresh copy of *src; nil src leaves dst untouched.
// Copying (never aliasing src) keeps the resolved snapshot immutable for
// concurrent readers.
func setInt64Ptr(dst **int64, src *int64) {
	if src != nil {
		nv := *src
		*dst = &nv
	}
}

// variantMatches 变体条件匹配：全 nil = 通配；非 nil 条件全过才命中。
func variantMatches(v *PriceVariant, tier string, promptTokens int64, at time.Time) bool {
	if v.ServiceTier != nil && *v.ServiceTier != tier {
		return false
	}
	if v.CtxMin != nil && promptTokens < *v.CtxMin {
		return false
	}
	if v.CtxMax != nil && promptTokens >= *v.CtxMax {
		return false
	}
	if v.TimeStart != nil || v.TimeEnd != nil {
		if !timeMatches(v.TimeStart, v.TimeEnd, at) {
			return false
		}
	}
	if v.DowMask != nil {
		wd := int(at.Weekday()) // 0=Sun
		if (*v.DowMask>>wd)&1 == 0 {
			return false
		}
	}
	return true
}

func timeMatches(start, end *string, at time.Time) bool {
	if start == nil && end == nil {
		return true
	}
	// parse HH:MM
	parse := func(s string) int {
		var h, m int
		fmt.Sscanf(s, "%d:%d", &h, &m)
		return h*60 + m
	}
	cur := at.Hour()*60 + at.Minute()
	if start != nil && end != nil {
		s := parse(*start)
		e := parse(*end)
		if s == e {
			return true
		}
		if s < e {
			return cur >= s && cur < e
		}
		// midnight wrap
		return cur >= s || cur < e
	}
	if start != nil {
		s := parse(*start)
		return cur >= s
	}
	if end != nil {
		e := parse(*end)
		return cur < e
	}
	return true
}
