// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package domain

// MoneyUnitsPerUSD 金额最小单位数/1 USD：1e-9 USD 一个单位（旧「毫分」的 1/10000）。
// 改这个数 = 全链路改单位（含迁移 0016），除此之外不许出现第二个换算常量。
//
// 历史沿革：2026-12-12 之前最小单位是「毫分」（1 USD = 100,000 毫分，即 1e-5 USD）。
// `*_millis` / `*_milli` / `credit_milli` 等**列名与标识符沿用历史命名**，语义一律
// 按本常量（1 USD = 1e9 单位）解读——改单位不动列名（避免 schema 大改名）。
//
// 不许在本包以外再写 `1e5` / `100_000` 做金额换算；USD ↔ 单位的唯一入口是
// httpface.UnitsToUSD / httpface.USDToUnits。
const MoneyUnitsPerUSD int64 = 1_000_000_000

// MoneyUnitsPerCent 1 分（0.01 USD）对应的单位数 = MoneyUnitsPerUSD/100。
// 只在需要「按分计价」的换算处使用（支付渠道 pay_minor ↔ credit_milli）。
const MoneyUnitsPerCent int64 = MoneyUnitsPerUSD / 100
