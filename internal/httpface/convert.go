// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package httpface

import (
	"math"

	"github.com/is7qin/c3api/internal/domain"
)

// 管理面/用户面共享的 API 边界单位换算（spec 2026-10-13 §3.6/I5）：原为管理面包
// （internal/handler/convert.go）私有，用户面模型目录（handler/user）需同口径——
// 下沉到本包唯一一份，管理面包私有实现改为委托本包（签名不变）。
//
// 金额最小单位 = domain.MoneyUnitsPerUSD（1e-9 USD，旧「毫分」的 1/10000）：
// 本文件是 **USD ↔ 单位** 的唯一入口。`*_millis` / `*_milli` 标识符与列名沿用
// 历史命名，语义按新单位解读；任何包内都不许再写 `1e5` / `100_000` 做金额换算
// （spec money-unit-scale §4 S1）。
//
// 依赖仍仅 domain + service/errors 叶子集（math 为标准库），依赖图无环。

// UnitsToUSD 单位 → USD float64（1 USD = domain.MoneyUnitsPerUSD 单位；API 边界
// 展示换算，内部存储恒单位）。
func UnitsToUSD(units int64) float64 { return float64(units) / float64(domain.MoneyUnitsPerUSD) }

// UnitsToUSDPtr *int64（单位）→ *float64（USD）；nil 透传（价格矩阵可选列）。
func UnitsToUSDPtr(v *int64) *float64 {
	if v == nil {
		return nil
	}
	f := UnitsToUSD(*v)
	return &f
}

// USDToUnits USD float64 → 单位（math.Round 消除浮点取整误差；API 输入边界换算，
// 内部存储恒单位）。
func USDToUnits(usd float64) int64 {
	return int64(math.Round(usd * float64(domain.MoneyUnitsPerUSD)))
}

// MultBPToNormal 万分数 *int → 正常值 *float64（API 展示换算：15000 → 1.5）；
// nil 透传。
func MultBPToNormal(v *int) *float64 {
	if v == nil {
		return nil
	}
	f := MultBPToNormalValue(*v)
	return &f
}

// MultBPToNormalValue 万分数 int → 正常值 float64（API 展示换算：15000 → 1.5）；
// 值语义，供调用方无需指针往返即可换算（MultBPToNormal 的指针版包装）。
func MultBPToNormalValue(v int) float64 { return float64(v) / 10000.0 }

// NormalToMultBP 正常值 → 万分数 int（API 输入换算：1.5 → 15000；math.Round
// 消除浮点取整误差）。
//
// Deprecated: 没有 error 通道 ⇒ 无法拒绝「正但不可表示」的倍率（`0.00004`
// 会被静默舍成 0 = 免费）。写面一律改用 NormalToMultBPChecked。
func NormalToMultBP(v float64) int { return int(math.Round(v * 10000)) }
