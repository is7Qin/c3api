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

// 两个 upstream-models 端点共用的线缆映射：领域层的 nil 切片必须变成非 nil 空切片。
// 前端把 `models` 直接当数组消费（长度/遍历），`null` 与 `[]` 的差别在这里，不在编
// 解码器（`domain.UpstreamModels{}` 的零值就是 nil 切片）。
func TestTemplateUpstreamModelsResponseWireShape(t *testing.T) {
	empty := upstreamModelsResponse(domain.UpstreamModels{})

	require.NotNil(t, empty.Models, "空目录必须给非 nil 空切片：nil 交给 encoding/json 是 null")
	require.Len(t, empty.Models, 0)
	require.Equal(t, 0, empty.Count)
	require.Equal(t, "", empty.Endpoint)
	require.False(t, empty.Truncated)

	raw, err := json.Marshal(empty)
	require.NoError(t, err)
	require.Contains(t, string(raw), `"models":[]`, "空目录必须编码成 []")
	require.NotContains(t, string(raw), `"models":null`, "nil 切片会编码成 null（删掉兜底即复现）")
}

// 非空：count 与 models 同源（len 一次算完），endpoint/truncated 原样透传。
func TestTemplateUpstreamModelsResponsePassesFields(t *testing.T) {
	out := upstreamModelsResponse(domain.UpstreamModels{
		Models:    []string{"a", "b"},
		Endpoint:  "https://h/v1/models",
		Truncated: true,
	})

	require.Equal(t, 2, out.Count)
	require.Equal(t, []string{"a", "b"}, out.Models)
	require.Equal(t, "https://h/v1/models", out.Endpoint)
	require.True(t, out.Truncated)
}
