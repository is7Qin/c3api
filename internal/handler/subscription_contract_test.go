// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package handler

// subscription_contract_test.go 把「契约的 required」与「handler 真正在跑的键清单」
// 机械对齐（spec `subscription-api` D2b §4.1；A2 复审的原始 finding）。
//
// 为什么需要它：schema 的 `required` **不是运行时校验**（严格解码只拒未知键），每个
// required 字段都必须在 handler 里显式判「在场且不是显式 `null`」。A2 复审发现只有
// `enabled`/`granted_amount_usd` 被校验，其余 request 的 required 字段缺键仍被零值
// 静默接受（套餐静默下架、改条款静默把组清空、开通静默"今天开始"）。判据补齐之后，
// **下一次漂移必须是红灯**：契约新增/删除一个 required 字段而 handler 的键清单没跟上，
// 本用例即红——它比对的是 `subscriptions.go` 那组 `*RequiredKeys` 变量本身，不是另抄
// 一份会与实现一起变旧的副本。
//
// 只读测试用 yaml.v3 直接解析 `openapi/openapi.yaml`（契约是唯一事实源；生产包不
// 依赖 yaml）。同款先例：`supplier_surface_test.go` 的 `openapiSupplierRoutes`。

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v3"
)

// openapiSchemaRequired 解析契约 components.schemas 下每个 schema 的 `required` 数组。
func openapiSchemaRequired(t *testing.T) map[string][]string {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("..", "..", "openapi", "openapi.yaml"))
	require.NoError(t, err, "读取 openapi 契约（required 的唯一事实源）")
	var doc struct {
		Components struct {
			Schemas map[string]struct {
				Required []string `yaml:"required"`
			} `yaml:"schemas"`
		} `yaml:"components"`
	}
	require.NoError(t, yaml.Unmarshal(raw, &doc), "解析 openapi.yaml")
	out := make(map[string][]string, len(doc.Components.Schemas))
	for name, s := range doc.Components.Schemas {
		out[name] = s.Required
	}
	return out
}

// TestSubscriptionRequiredKeysMatchOpenAPI 管理面 5 个 request 的 required 键清单必须
// 与契约**集合相等**：handler 少判一个（键缺席被零值接受）或多判一个（把可选字段
// 误设成必填，前端旧请求体突然 400）都算失败。顺序不参与比较——但 `nonNull` 的先后
// 决定「多个键同时缺失时报哪个」，故实现里的清单按契约顺序写。
func TestSubscriptionRequiredKeysMatchOpenAPI(t *testing.T) {
	required := openapiSchemaRequired(t)
	cases := []struct {
		schema   string
		nonNull  []string
		nullable []string
	}{
		{"SubscriptionPlanInput", subscriptionPlanRequiredKeys, nil},
		{"PatchSubscriptionRequest", patchSubscriptionRequiredKeys, patchSubscriptionNullableKeys},
		{"PostSubscriptionsRequest", postSubscriptionsRequiredKeys, nil},
		{"PatchSubscriptionCycleRequest", patchSubscriptionCycleRequiredKeys, nil},
		{"PostSubscriptionChangeRequest", postSubscriptionChangeRequiredKeys, nil},
	}
	for _, c := range cases {
		t.Run(c.schema, func(t *testing.T) {
			want := required[c.schema]
			require.NotEmpty(t, want, "契约里 %s.required 不能为空（schema 改名了？）", c.schema)
			got := append(append([]string{}, c.nonNull...), c.nullable...)
			require.ElementsMatch(t, want, got,
				"%s：handler 校验的键清单必须与契约 required 集合相等"+
					"（契约新增 required 字段 ⇒ 这里补齐；把可选字段设成必填 ⇒ 同样红）", c.schema)
		})
	}
}
