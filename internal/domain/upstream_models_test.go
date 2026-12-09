// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package domain_test

import (
	"errors"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/domain"
)

// TestParseUpstreamModels 钉住 OpenAI 形状模型目录的解析判据：去空白、去空串、
// 精确去重、升序、超上限截断，以及**每一条**「不是模型目录」的失败面。
func TestParseUpstreamModels(t *testing.T) {
	t.Run("normalizes_dedupes_and_sorts", func(t *testing.T) {
		body := []byte(`{"object":"list","data":[
			{"id":"gpt-4o","object":"model"},
			{"id":"claude-3"},
			{"id":"  gpt-4o  "},
			{"id":"claude-3"},
			{"id":"b-model"},
			{"id":""},
			{"id":"   "},
			{"object":"model"}
		]}`)
		models, truncated, err := domain.ParseUpstreamModels(body, domain.UpstreamModelsMax)
		require.NoError(t, err)
		require.Equal(t, []string{"b-model", "claude-3", "gpt-4o"}, models)
		require.False(t, truncated, "未超上限不得置 truncated")
	})

	t.Run("empty_data_is_an_empty_list_not_an_error", func(t *testing.T) {
		models, truncated, err := domain.ParseUpstreamModels([]byte(`{"data":[]}`), domain.UpstreamModelsMax)
		require.NoError(t, err)
		require.Empty(t, models)
		require.False(t, truncated)
	})

	t.Run("truncates_to_max", func(t *testing.T) {
		body := []byte(`{"data":[{"id":"m5"},{"id":"m3"},{"id":"m1"},{"id":"m4"},{"id":"m2"}]}`)
		models, truncated, err := domain.ParseUpstreamModels(body, 3)
		require.NoError(t, err)
		require.Equal(t, []string{"m1", "m2", "m3"}, models, "先排序再截断（前缀必须是字典序最小的三个）")
		require.True(t, truncated)
	})

	t.Run("exactly_max_is_not_truncated", func(t *testing.T) {
		// 边界在「超过」而不是「达到」：恰好 3 条配 max=3 必须原样返回、不计截断。
		// 判据写成 >= 会把这个正常目录标成 truncated。
		models, truncated, err := domain.ParseUpstreamModels(
			[]byte(`{"data":[{"id":"a"},{"id":"b"},{"id":"c"}]}`), 3)
		require.NoError(t, err)
		require.Len(t, models, 3)
		require.Equal(t, []string{"a", "b", "c"}, models)
		require.False(t, truncated, "恰好等于上限不得置 truncated（判据是严格大于）")
	})

	t.Run("dedupe_is_case_sensitive", func(t *testing.T) {
		// 大小写不同即不同模型名：上游把 gpt-4o 与 GPT-4o 列成两条时，合并会让用户
		// 填的模型名在路由侧查不到。去重键若改成 ToLower，这里会只剩一条。
		models, truncated, err := domain.ParseUpstreamModels(
			[]byte(`{"data":[{"id":"GPT-4o"},{"id":"gpt-4o"}]}`), domain.UpstreamModelsMax)
		require.NoError(t, err)
		require.Equal(t, []string{"GPT-4o", "gpt-4o"}, models, "两条都必须保留（精确去重）")
		require.False(t, truncated)
	})

	t.Run("max_le_zero_does_not_truncate", func(t *testing.T) {
		models, truncated, err := domain.ParseUpstreamModels(
			[]byte(`{"data":[{"id":"a"},{"id":"b"},{"id":"c"}]}`), 0)
		require.NoError(t, err)
		require.Equal(t, []string{"a", "b", "c"}, models)
		require.False(t, truncated)
	})

	badBodies := []struct {
		name string
		body string
	}{
		{name: "invalid_json", body: `{"data":[{"id":"a"}`},
		{name: "html_error_page", body: `<html>502 Bad Gateway</html>`},
		{name: "top_level_array", body: `[{"id":"a"}]`},
		{name: "top_level_null", body: `null`},
		{name: "top_level_scalar", body: `"models"`},
		{name: "missing_data", body: `{"object":"list"}`},
		{name: "data_not_array_object", body: `{"data":{"id":"a"}}`},
		{name: "data_not_array_string", body: `{"data":"a"}`},
		{name: "data_null", body: `{"data":null}`},
		{name: "non_empty_data_with_no_ids", body: `{"data":[{}]}`},
		{name: "non_empty_data_with_blank_ids", body: `{"data":[{"id":""},{"id":"   "}]}`},
		{name: "non_empty_data_with_scalar_items", body: `{"data":["gpt-4o"]}`},
		{name: "id_not_string", body: `{"data":[{"id":123}]}`},
		{name: "id_not_string_object", body: `{"data":[{"id":{"name":"gpt-4o"}}]}`},
	}
	for _, tc := range badBodies {
		t.Run(tc.name, func(t *testing.T) {
			models, truncated, err := domain.ParseUpstreamModels([]byte(tc.body), domain.UpstreamModelsMax)
			require.Error(t, err, "必须判「不是模型目录」，不能伪装成成功")
			require.Nil(t, models)
			require.False(t, truncated)
		})
	}
}

// TestUpstreamModelsStatusErrorText 钉住 502 body 的拼法：固定前缀 + 可选原因 +
// 可选状态码，且**不含响应体/密钥**。服务面直接把它塞进 ErrUpstream 文案，所以
// 这里逐字断言。
func TestUpstreamModelsStatusErrorText(t *testing.T) {
	cases := []struct {
		name   string
		err    domain.UpstreamModelsStatusError
		expect string
	}{
		{
			name:   "transport_failure_has_no_suffix",
			err:    domain.UpstreamModelsStatusError{},
			expect: "upstream models request failed",
		},
		{
			name:   "status_only",
			err:    domain.UpstreamModelsStatusError{Status: 404},
			expect: "upstream models request failed (status 404)",
		},
		{
			name:   "reason_only",
			err:    domain.UpstreamModelsStatusError{Reason: domain.UpstreamModelsReasonBodyTooLarge},
			expect: "upstream models request failed: response body too large",
		},
		{
			name:   "reason_and_status",
			err:    domain.UpstreamModelsStatusError{Status: 200, Reason: domain.UpstreamModelsReasonNotModelList},
			expect: "upstream models request failed: response is not a model list (status 200)",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.expect, tc.err.Error())
			require.NotContains(t, tc.err.Error(), "upstream models request failed: upstream models request failed",
				"前缀只能出现一次（Status-only 路径不得把前缀再塞进 Reason）")
		})
	}
}

// TestUpstreamModelsConstants 钉住词表与上限的取值：上限是契约（文档/前端/前端
// 提示都引用），改动必须是有意为之。
func TestUpstreamModelsConstants(t *testing.T) {
	require.Equal(t, "/v1/models", domain.UpstreamModelsPathTail)
	require.Equal(t, 2000, domain.UpstreamModelsMax)
	require.Equal(t, 8192, domain.UpstreamModelsMaxKeyLen)
	require.Equal(t, 2048, domain.UpstreamModelsMaxBaseURLLen)
	require.Equal(t, 2, domain.UpstreamModelsMaxConcurrency)
	require.Equal(t, 8, domain.UpstreamModelsMaxWaiters)
	require.Equal(t, "upstream models request failed", domain.UpstreamModelsFetchFailed)
	for _, reason := range []string{
		domain.UpstreamModelsReasonBodyTooLarge,
		domain.UpstreamModelsReasonNotJSON,
		domain.UpstreamModelsReasonNotModelList,
	} {
		require.True(t, strings.HasPrefix(domain.UpstreamModelsFetchFailed, "upstream models"), "前缀必须稳定")
		require.NotEmpty(t, reason)
		require.NotContains(t, reason, "upstream models request failed", "Reason 不得重复前缀")
	}
	require.False(t, errors.Is(&domain.UpstreamModelsStatusError{Status: 404}, errors.New("other")),
		"状态错误不是哨兵，只能 errors.As")
}
