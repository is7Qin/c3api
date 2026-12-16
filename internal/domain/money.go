// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package domain

import (
	"math"
	"math/bits"
)

// MoneyUnitsPerUSD 金额最小单位数/1 USD：1e-9 USD 一个单位（旧「毫分」的 1/10000）。
// 改这个数 = 全链路改单位（含迁移 0016），除此之外不许出现第二个换算常量。
//
// 历史沿革：2026-12-12 之前最小单位是「毫分」（1 USD = 100,000 毫分，即 1e-5 USD）。
// `*_millis` / `*_milli` / `credit_milli` 等**列名与标识符沿用历史命名**，语义一律
// 按本常量（1 USD = 1e9 单位）解读——改单位不动列名（避免 schema 大改名）。
//
// 不许在本包以外再手写金额标度常量（旧「毫分」标度已作废）；USD ↔ 单位的唯一
// 入口是 httpface.UnitsToUSD / httpface.USDToUnits。
const MoneyUnitsPerUSD int64 = 1_000_000_000

// MoneyUnitsPerCent 1 分（0.01 USD）对应的单位数 = MoneyUnitsPerUSD/100。
// 只在需要「按分计价」的换算处使用（支付渠道 pay_minor ↔ credit_milli）。
const MoneyUnitsPerCent int64 = MoneyUnitsPerUSD / 100

// PriceSum 累加同量纲的非负乘积，最后统一除以计价基数。零值可用。
// 128 位仍溢出 ⇒ 除以任何正 int64 后也必超 int64，保留失败状态。
type PriceSum struct {
	hi, lo   uint64
	overflow bool
}

// Add 加入 count × price；缺价和非正分量不贡献成本。
func (s *PriceSum) Add(count int64, price *int64) {
	if count <= 0 || price == nil || *price <= 0 {
		return
	}
	hi, lo := bits.Mul64(uint64(count), uint64(*price))
	var carry uint64
	s.lo, carry = bits.Add64(s.lo, lo, 0)
	s.hi, carry = bits.Add64(s.hi, hi, carry)
	s.overflow = s.overflow || carry != 0
}

// Round 返回 round-half-up(sum / divisor)。非法除数或商超出 int64 时返回 (0,false)。
func (s PriceSum) Round(divisor int64) (int64, bool) {
	if divisor <= 0 || s.overflow {
		return 0, false
	}
	d := uint64(divisor)
	lo, carry := bits.Add64(s.lo, d/2, 0)
	hi, carry := bits.Add64(s.hi, 0, carry)
	if carry != 0 || hi >= d { // Div64 要求商可容纳于 uint64
		return 0, false
	}
	q, _ := bits.Div64(hi, lo, d)
	if q > math.MaxInt64 {
		return 0, false
	}
	return int64(q), true
}

// MultiplyBP 价格变体与整单倍率共用的万分数乘算，每层独立取整。
func MultiplyBP(value int64, bp int) (int64, bool) {
	var sum PriceSum
	sum.Add(int64(bp), &value)
	return sum.Round(10000)
}
