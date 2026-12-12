// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package proxy

import (
	"net/http"
	"time"

	"github.com/tidwall/sjson"

	"github.com/is7qin/c3api/internal/billing"
	"github.com/is7qin/c3api/internal/domain"
)

// PriceResolver 统一价格解析（零 DB 快照读，首中即停变体解析 + 分组级价格覆盖）。
//
// 售价面唯一入口：**只**暴露 ResolvePricesForGroup（spec group-price-override §6）。
// 成本面（编译道 ResolvedPricesByModel / routing_frontier 的 Service.ResolvePrices）
// 不经本接口——售价/成本混用在这一层结构性隔离：组覆盖只影响售价面。groupID 由
// 计费行/预检作用域携带，预检与计费同源同参。
type PriceResolver interface {
	ResolvePricesForGroup(groupID int64, model string, promptTokens int64, tier string, at time.Time) (domain.ResolvedPrices, bool)
}

// BillingHooks 计费钩子（proxy.New 参数；nil = 计费全关：不查价、不记
// BillingTier、不处理 service_tier 转发策略、不做余额预检）。
type BillingHooks struct {
	Resolver   PriceResolver
	Balances   *billing.Balances // 余额只读快照（预检 + 扣费后定向刷新）
	Flusher    *billing.Flusher  // 批量扣费落库（billed 路由终点）
	TierPolicy func(tier billing.Tier) billing.TierPolicyMode
}

var (
	// errNoPrice 402：模型缺价（计费启用后未设价/未同步；空价格表 = 全模型 402）。
	errNoPrice = &formatError{status: http.StatusPaymentRequired, msg: "no price configured for this model"}
	// errInsufficientBalance 402：余额预检拒绝（快照缺失或 ≤0；免费放行路径
	// 价格倍率扩展）。
	errInsufficientBalance = &formatError{status: http.StatusPaymentRequired, msg: "insufficient balance"}
	// errServiceTierRejected 400：service_tier 策略 reject（不转发，记 ErrBilling）。
	errServiceTierRejected = &formatError{status: http.StatusBadRequest, msg: "service_tier rejected by gateway policy"}
)

// stripServiceTier 删除请求体 service_tier 字段（strip 策略）：sjson 字节级
// 删除（与 WS 面 relayWS 首帧预处理同库同风格，非 map 往返——精度/键序/转义
// 保真同 setModel）。字段缺失时 sjson 删除不存在键 = 无操作返回原字节（与
// map 版 delete 缺失键语义一致）。顶层形状守卫同 setModel（sjson DeleteBytes
// 对标量/数组根无操作返回原字节，map 版报错——调用前 extractTier 已保证
// 对象体，仅防御性一致）。
func stripServiceTier(body []byte) ([]byte, error) {
	if !isJSONObjectRoot(body) {
		return nil, errBodyNotObject
	}
	return sjson.DeleteBytes(body, "service_tier")
}

// forceServiceTier 覆盖/补写顶层 service_tier（sjson 单字段 splice：键序保真、
// 顶层重复键只改首个出现）。空 tier = 不注入；非 JSON object 根原样返回（请求
// 已过 json.Valid/scanKeys 守卫；与 stripServiceTier 不同不返回 error）。
func forceServiceTier(body []byte, tier string) []byte {
	if tier == "" || !isJSONObjectRoot(body) {
		return body
	}
	out, err := sjson.SetBytes(body, "service_tier", tier)
	if err != nil {
		return body
	}
	return out
}

// applyMultiplier 价格倍率应用（用户拍板：整单 round-half-up）：
// (cost×m + 5000)/10000。m==10000（×1 未设置/组默认）恒等短路——默认路径
// 逐指令等价零 round 偏差（函数可内联）。m==0 → cost 0（免费，不扣费）。
// 溢出安全：token/按次分量经 `billing/cost.go` 的钳制后 cost ≤ 5e11 单位（≈$500/请求），
// ×倍率上限 1e5 ≤ 5e16，离 MaxInt64（9.2e18）还有 ~184× 余量。**唯一贴着边的是
// 生图路径**：它的天花板是 cost.go 的 `imageTotalCap = MaxInt64/100_000`（= 92233720368547
// 单位），×1e5 = 9223372036854700000，距 MaxInt64 只剩 75,807；再扣掉本函数 round-half-up
// 的 +5000 后**余量 70,807**。那个 1e5 的除数就是为这条乘积留的 ⇒ 这里的「倍率余量」与
// cost.go 是同一个不变量，别单独改任一侧：抬高倍率上限或抬高 imageTotalCap 都必须同步重算。
func applyMultiplier(cost int64, m int) int64 {
	if m == 10000 {
		return cost
	}
	return (cost*int64(m) + 5000) / 10000
}
