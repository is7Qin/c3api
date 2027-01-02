// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package httpface

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"math/big"
	"strings"

	"github.com/is7qin/c3api/internal/domain"
)

// 管理面/用户面共享的 API 边界单位换算（spec 2026-10-13 §3.6/I5）：原为管理面包
// （internal/handler/convert.go）私有，用户面模型目录（handler/user）需同口径——
// 下沉到本包唯一一份，管理面包私有实现改为委托本包（签名不变）。
//
// 金额最小单位 = domain.MoneyUnitsPerUSD（1e-9 USD，旧「毫分」的 1/10000）：
// 本文件是 **USD ↔ 单位** 的唯一入口。`*_millis` / `*_milli` 标识符与列名沿用
// 历史命名，语义按新单位解读；任何包内都不许再手写金额标度常量（旧「毫分」标度
// 已作废），USD ↔ 单位只能经本文件（spec money-unit-scale §4 S1）。
//
// 依赖仍仅 domain + service/errors 叶子集（math 为标准库），依赖图无环。

// UnitsToUSD 单位 → USD float64（1 USD = domain.MoneyUnitsPerUSD 单位；API 边界
// 展示换算，内部存储恒单位）。
func UnitsToUSD(units int64) float64 { return float64(units) / float64(domain.MoneyUnitsPerUSD) }

// FormatOrderUSDExact 管理详情保留原单美分以下金额；不经过浮点数，也不更改旧 amount_usd。
func FormatOrderUSDExact(units int64) string {
	if units%domain.MoneyUnitsPerCent == 0 {
		return FormatUSDFromMilli(units)
	}
	whole, fraction := units/domain.MoneyUnitsPerUSD, units%domain.MoneyUnitsPerUSD
	sign := ""
	if units < 0 {
		sign, whole, fraction = "-", -whole, -fraction
	}
	return strings.TrimRight(fmt.Sprintf("%s%d.%09d", sign, whole, fraction), "0")
}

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

// BPToPercent 分成率万分数 → 百分点（9000 → 90）。
func BPToPercent(bp int) float64 { return float64(bp) / 100 }

// PercentToBPChecked 按原始 JSON 数字精确判定步长，避免先转 float64 将越界或过小的值舍入为合法值。
func PercentToBPChecked(raw json.RawMessage) (int, error) {
	v, ok := new(big.Rat).SetString(string(raw))
	if !ok || v.Sign() < 0 || v.Cmp(big.NewRat(100, 1)) > 0 {
		return 0, errors.New("share_percent must be a number between 0 and 100")
	}
	v.Mul(v, big.NewRat(100, 1))
	if !v.IsInt() {
		return 0, errors.New("share_percent must be a multiple of 0.01")
	}
	return int(v.Num().Int64()), nil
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

// ErrMultiplierUnrepresentable 是「倍率合法域内无法用 bp 表示」的唯一哨兵：
// `0 < v < 0.0001`（即 `0 < v*10000 < 1`）。调用方（7 个写面）一律冒泡成 400，
// **不得**静默舍成 0（0 的语义是"免费"，把 0.00004 变成免费是资损级错误）。
var ErrMultiplierUnrepresentable = errors.New("multiplier must be 0 or >= 0.0001 (1 basis point)")

// MinMultiplierStep 是倍率的最小非零步长 = 1bp = 0.0001（万分数一格）。倍率是
// 万分数 bp 的业务语义，与金额最小单位无关。
const MinMultiplierStep = 0.0001

// NormalToMultBPChecked 正常值 → 万分数 int（四舍五入到最近 bp），**允许 0 与
// [0.0001, +∞)**，拒绝 `0 < v < 0.0001`（返回 ErrMultiplierUnrepresentable）。
//
// 判据按**值**不按 bp：`0.00009` 四舍五入是 1bp，但它比最小步长还小 ⇒ 拒绝（spec
// §S3.3「允许 v == 0 与 v ≥ 0.0001，其余报错」）。≥0.0001 的值照旧四舍五入到最近 bp
// （`0.12345` → 1235），这是既有的存储精度口径，不因本次改动收紧。
//
// 为什么需要它：无 error 通道的旧换算器（已删除的 `NormalToMultBP`）把 `0.00004`
// 舍成 0，而 0 的语义是"这个组免费"——
// 用户填 0.00004 期望的是"几乎免费"，拿到的是"完全免费"，且没有任何错误可见。判据
// 只能是「能不能被 1bp 精确表示」，因此放在换算函数里（唯一入口），而不是散在 7 个
// 写面的 if 里（那正是用户实测踩到的 `PUT /api/admin/groups/{id}` 漏判的原因）。
//
// 上界（>10）不在这里判：它是业务上限、错误文案是各写面自己的（含 id/字段名），
// 由调用方的前置检查负责；这里只管"能不能表示"。
func NormalToMultBPChecked(v float64) (int, error) {
	if math.IsNaN(v) || math.IsInf(v, 0) {
		return 0, ErrMultiplierUnrepresentable
	}
	// 判据按**值**而不是按 bp：`0.00009` 四舍五入后是 1bp，但它比最小步长还小，
	// 属「正但不可表示」——spec §S3.3 的口径是「允许 0 与 ≥0.0001，其余报错」。
	if v > 0 && v < MinMultiplierStep {
		return 0, ErrMultiplierUnrepresentable
	}
	return int(math.Round(v * 10000)), nil
}
