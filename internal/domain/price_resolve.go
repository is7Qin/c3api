// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE.commercial. Copyright (c) 2026 is7Qin.

package domain

import (
	"fmt"
	"time"
)

// 价格解析核：entry → ResolvedPrices 基底 + 首中即停变体应用。纯函数、
// 零外部依赖——service 快照读与测试假实现共用同一实现（防逻辑漂移）。

// ResolveEntryPrices 统一价格解析：基底取 entry 分量，按 seq 升序找第一条
// 匹配（tier/上下文/时段/星期 AND 组合）的变体应用 mult_bp/set_* 后返回。
// variants 无需预排序——调用方按 seq 升序传入；首中即停。
func ResolveEntryPrices(entry *PriceEntry, variants []*PriceVariant, tier string, promptTokens int64, at time.Time) (ResolvedPrices, bool) {
	if entry == nil {
		return ResolvedPrices{}, false
	}
	rp := ResolvedPrices{
		Mode:           entry.Mode,
		InputPerM:      entry.InputPerM,
		OutputPerM:     entry.OutputPerM,
		CacheReadPerM:  entry.CacheReadPerM,
		CacheWritePerM: entry.CacheWritePerM,
		// 1h 缓存写价**只**取基底：变体的 mult/set 效果表（8 分量）不触碰它（N4），
		// 语义判别由 TestResolvePricesCacheWrite1h 的 tier/above/fast 用例钉住。
		CacheWrite1hPerM: entry.CacheWrite1hPerM,
		PricePerCall:     entry.PricePerCall,
		ImgInTokPerM:     entry.ImgInTokPerM,
		ImgOutTokPerM:    entry.ImgOutTokPerM,
		PricePerImage:    entry.PricePerImage,
		Provider:         entry.Provider,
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
	return rp, true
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

// ---- 分组级价格覆盖扩展（group price override；spec §4.3 r4.5）----
//
// S0 严格短路：成本面入口 ResolveEntryPrices 保持 BASE 签名与函数体逐位不变
// （未启用特性 = 0 新增指令）；组覆盖只在售价面入口 ResolveEntryPricesForGroup
// 执行，且 override == nil 时第一次判断就短路回 BASE 内核——未启用路径不进入任何
// 覆盖层代码/helper。所以本文件的 helper 只服务「特性启用」分支。

// ResolveEntryPricesForGroup 组覆盖解析：在全局基底 + 全局变体（BASE 内核）之后
// 叠加该组的规则层（字段级 set_* + mult_bp，首中即停），或在全局基底缺失时用
// 组无条件规则合成自立价基底、再叠加条件规则。
//
//   - override == nil：**直接短路**回 ResolveEntryPrices（未启用路径零语义分叉、
//     零分配，与成本面同一实现）。
//   - 有全局基底：组规则层叠加在全局变体结果之上；`override.Mode` 一律忽略
//     （陈旧行 tolerated，§4.4.5）；`VariantSeq` 保留全局变体 seq（组规则命中不写）。
//   - 无全局基底：只有 `override.Mode != nil` 才能自立价；无条件规则合成基底后，
//     条件规则首中叠加（指针排除无条件规则，零分配）。
func ResolveEntryPricesForGroup(entry *PriceEntry, variants []*PriceVariant,
	override *GroupPriceOverride, tier string, promptTokens int64, at time.Time) (ResolvedPrices, bool) {
	if override == nil {
		return ResolveEntryPrices(entry, variants, tier, promptTokens, at)
	}

	rp, ok := ResolveEntryPrices(entry, variants, tier, promptTokens, at)
	if ok {
		// 有 base 时无条件规则就是普通规则层（照常参与首中），不再特殊降解。
		if r := firstMatch(override.Rules, tier, promptTokens, at); r != nil {
			applyEffect(&rp, r)
		}
		return rp, true
	}

	// 全局基底缺失：只有「自立价」覆盖（mode 非空）才能计价；否则维持现状 402 语义。
	if override.Mode == nil {
		return ResolvedPrices{}, false
	}
	u := override.UnconditionalRule()
	if u == nil {
		return ResolvedPrices{}, false // DB 手改防御：先于任何解引用
	}
	// entry==nil ⇒ 上面的 ResolveEntryPrices 已走 !ok 分支并返回零值 rp，无需再显式归零。
	applyEffect(&rp, u)
	rp.Mode = *override.Mode
	if !syntheticBasePriced(&rp) {
		return ResolvedPrices{}, false // DB 手改防御：合成基底不可定价 ⇒ 402 而不是错价
	}
	// 条件规则叠加：逐条指针排除 u（**不调用 ConditionalRules()**——那会 make 新切片，
	// 破坏「自立价 0 额外分配」门；其返回值只服务展示面）。
	//
	// 退化数据（DB 手改）语义：合法写面保证「无条件规则唯一且排在最后」（§4.5 ④c/④g），
	// 此处只排除**首个**无条件规则 u（它已充作合成基底）；若非法数据带多条无条件规则，
	// 其余无条件规则会作为「条件层首中」被叠加（variantMatches 恒真）——防御性未定义行为，
	// 不产生 panic/错价以外的副作用。多无条件规则由 P3 写面 ④g 校验拒绝。
	for _, v := range override.Rules {
		if v == nil || v == u {
			continue
		}
		if variantMatches(v, tier, promptTokens, at) {
			applyEffect(&rp, v)
			break
		}
	}
	return rp, true
}

// firstMatch 返回按 seq 升序**第一条**条件全过的规则；无命中 nil。
// 首中即停是唯一匹配语义（不引入优先级算术）；nil 条目跳过（装配错误防御）。
// 只服务 ResolveEntryPricesForGroup 的启用分支（override != nil）。
func firstMatch(list []*PriceVariant, tier string, promptTokens int64, at time.Time) *PriceVariant {
	for _, v := range list {
		if v != nil && variantMatches(v, tier, promptTokens, at) {
			return v
		}
	}
	return nil
}

// applyEffect 应用一条组规则的效果：先 mult_bp（钳制 [0,100000] 后对**当前全部
// 已定价分量**乘算并取整），再 8 个 set_* 绝对覆盖。无返回值：rp 就地更新。
// 只服务 ResolveEntryPricesForGroup 的启用分支（BASE 内核路径不经过本函数）。
//
// 钳制/负值分支是 **DB 手改防御**：合法写面 §4.5 ④f 禁止自立价规则带 mult_bp
// （有基底时 mult 语义正常），因此该分支只在数据绕过写面校验时才可能命中；
// 自立价路径的无条件规则若仍带 mult（非法），因合成基底此前无任何已定价字段，
// mult 分支是 no-op（set_* 随后才生效），不会产生错价。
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
