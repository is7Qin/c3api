// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package handler

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/domain"
)

// TestCommitStateAPINull 契约读回（H8）：commit_state 字段恒在；nil ⇒ JSON null
// （未知不得展示成 not_sent/upstream_responded），有值原样透出。
func TestCommitStateAPINull(t *testing.T) {
	usageNull := toAPIUsageLog(&domain.UsageLog{ID: 1})
	require.Nil(t, usageNull.CommitState)
	b, err := json.Marshal(usageNull)
	require.NoError(t, err)
	require.Contains(t, string(b), `"commit_state":null`, "nil = 未知 ⇒ JSON null")
	require.NotContains(t, string(b), `"CommitState"`, "契约字段名必须是 commit_state")

	v := "upstream_responded"
	usageVal := toAPIUsageLog(&domain.UsageLog{ID: 2, CommitState: &v})
	require.NotNil(t, usageVal.CommitState)
	require.Equal(t, v, *usageVal.CommitState)
	b, err = json.Marshal(usageVal)
	require.NoError(t, err)
	require.Contains(t, string(b), `"commit_state":"upstream_responded"`)

	errNull := toAPIErrLog(&domain.UsageLog{ID: 3})
	b, err = json.Marshal(errNull)
	require.NoError(t, err)
	require.Contains(t, string(b), `"commit_state":null`)

	errVal := toAPIErrLog(&domain.UsageLog{ID: 4, CommitState: &v})
	b, err = json.Marshal(errVal)
	require.NoError(t, err)
	require.Contains(t, string(b), `"commit_state":"upstream_responded"`)
}

// PricePerCallMillis 两列直通。价格 nil 必须保持 null——0 是"按次价配成 0 =
// 免费"，与"没有按次分量"语义不同，不能回落成 0。
func TestToAPIUsageLogCallComponent(t *testing.T) {
	price := int64(5400)
	dto := toAPIUsageLog(&domain.UsageLog{ID: 1, CallCount: 2, PricePerCallMillis: &price})
	require.NotNil(t, dto.CallCount)
	require.Equal(t, int64(2), *dto.CallCount)
	require.NotNil(t, dto.PricePerCallMillis)
	require.Equal(t, int64(5400), *dto.PricePerCallMillis)

	// PricePerCallMillis = nil → DTO 字段 nil（不是 0）
	dto = toAPIUsageLog(&domain.UsageLog{ID: 2, CallCount: 0, PricePerCallMillis: nil})
	require.NotNil(t, dto.CallCount)
	require.Equal(t, int64(0), *dto.CallCount)
	require.Nil(t, dto.PricePerCallMillis)

	// CallCount = 0 且价格非 nil → 两字段并存为 0（0 = 免费，不是缺失）
	zero := int64(0)
	dto = toAPIUsageLog(&domain.UsageLog{ID: 3, CallCount: 0, PricePerCallMillis: &zero})
	require.NotNil(t, dto.CallCount)
	require.Equal(t, int64(0), *dto.CallCount)
	require.NotNil(t, dto.PricePerCallMillis)
	require.Equal(t, int64(0), *dto.PricePerCallMillis)
}

// TestToAPIUsageLogPayerIsOrg P5 组织付款徽标（spec §9.3）：只投影布尔
// payer_is_org，**绝不**透出 payer_id（"不泄露 org id"）；个人付款行恒 false。
func TestToAPIUsageLogPayerIsOrg(t *testing.T) {
	personal := toAPIUsageLog(&domain.UsageLog{ID: 1})
	require.NotNil(t, personal.PayerIsOrg)
	require.False(t, *personal.PayerIsOrg, "PayerKind=nil ⇒ 个人付款（false，不是缺键）")
	raw, err := json.Marshal(personal)
	require.NoError(t, err)
	require.Contains(t, string(raw), `"payer_is_org":false`)

	kind, orgID := domain.PayerKindOrg, int64(77)
	org := toAPIUsageLog(&domain.UsageLog{ID: 2, PayerKind: &kind, PayerID: &orgID})
	require.NotNil(t, org.PayerIsOrg)
	require.True(t, *org.PayerIsOrg)
	raw, err = json.Marshal(org)
	require.NoError(t, err)
	require.Contains(t, string(raw), `"payer_is_org":true`)
	require.NotContains(t, string(raw), "payer_id", "徽标绝不透出组织 id（只显示「组织」）")
	require.NotContains(t, string(raw), `"77"`, "组织 id 不得出现在响应字节里")
}
