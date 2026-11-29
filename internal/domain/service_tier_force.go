// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package domain

// ServiceTierForce 分组级 service_tier 强制覆盖配置：档位 → 精确模型名 allowlist。
// nil / 空 map = 未配置（该组不强制任何档位）；空列表档位与全空配置由 service
// 层归一为 nil（无配置只有一种形态）。模型名区分大小写、不做通配。
type ServiceTierForce map[string][]string

// IsZero 报告配置是否为空：nil、len == 0、或所有档位的 allowlist 都为空
// ⇒ 无强制档。
func (f ServiceTierForce) IsZero() bool {
	if len(f) == 0 {
		return true
	}
	for _, models := range f {
		if len(models) > 0 {
			return false
		}
	}
	return true
}

// serviceTierForceOrder 是 Compile 的固定遍历顺序：与允许档位枚举一致，
// DB 手改出跨档重复模型时按此顺序确定性首中（priority → ultrafast → flex）。
var serviceTierForceOrder = [...]string{"priority", "ultrafast", "flex"}

// ServiceTierForceMatcher 是 ServiceTierForce 的只读编译产物：model → tier 的
// 一次哈希查找（数据面热路径按客户端请求模型精确匹配）。
type ServiceTierForceMatcher struct {
	byModel map[string]string
}

// Compile 把配置编译成 matcher（构造期一次，读路径只读共享）。
// IsZero → nil（热路径一次判空即走原逻辑）；跨档重复模型按固定顺序首中。
func (f ServiceTierForce) Compile() *ServiceTierForceMatcher {
	if f.IsZero() {
		return nil
	}
	m := &ServiceTierForceMatcher{byModel: make(map[string]string)}
	for _, tier := range serviceTierForceOrder {
		for _, model := range f[tier] {
			if _, dup := m.byModel[model]; dup {
				continue
			}
			m.byModel[model] = tier
		}
	}
	return m
}

// Resolve 按模型名精确查找强制档位：nil receiver / 未命中 → false。
// 零分配（map 查找，不构造中间值）。
func (m *ServiceTierForceMatcher) Resolve(model string) (tier string, ok bool) {
	if m == nil {
		return "", false
	}
	tier, ok = m.byModel[model]
	return tier, ok
}
