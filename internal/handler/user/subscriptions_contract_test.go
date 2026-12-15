// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package user

// subscriptions_contract_test.go 是 `subscriptions.go` 的契约对齐门禁（用户面两个写面）。
//
// schema 的 `required` **不是运行时校验**（严格解码只拒未知键），故每个 required 字段
// 都必须由 handler 显式判「在场且不是显式 `null`」（`httpface.DecodeRequiredScalar`）。
// 本用例把 `subscriptions.go` 里那组 `*RequiredKeys` 变量与 `openapi/openapi.yaml` 的
// `required` 集合逐字对齐：契约新增一个 required 字段而 handler 漏判 ⇒ 红；把可选字段
// 误设成必填 ⇒ 也红。管理面同款门禁在 `internal/handler/subscription_contract_test.go`。
//
// 本包**不 import `internal/handler`**（那会成环：管理面包要 import 用户面路由），故
// 这里自带一份极小的 openapi 只读解析（与 `internal/handler/supplier_surface_test.go`
// 同一套做法：只读测试用 yaml.v3，生产包不依赖它）。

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
	raw, err := os.ReadFile(filepath.Join("..", "..", "..", "openapi", "openapi.yaml"))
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

// TestSubscriptionRequiredKeysMatchOpenAPI 用户面两个写面的 required 键清单必须与契约
// 集合相等（顺序不参与比较；实现里的清单按契约顺序写，因为 `nonNull` 的顺序决定
// 「多个键同时缺失时报哪个」）。
func TestSubscriptionRequiredKeysMatchOpenAPI(t *testing.T) {
	required := openapiSchemaRequired(t)
	cases := []struct {
		schema string
		keys   []string
	}{
		{"PostUserSubscriptionCheckoutRequest", postUserSubscriptionCheckoutRequiredKeys},
		{"PostUserSubscriptionAutoRenewRequest", postUserSubscriptionAutoRenewRequiredKeys},
	}
	for _, c := range cases {
		t.Run(c.schema, func(t *testing.T) {
			want := required[c.schema]
			require.NotEmpty(t, want, "契约里 %s.required 不能为空（schema 改名了？）", c.schema)
			require.ElementsMatch(t, want, c.keys,
				"%s：handler 校验的键清单必须与契约 required 集合相等", c.schema)
		})
	}
}
