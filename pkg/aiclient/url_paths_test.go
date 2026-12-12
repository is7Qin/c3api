// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package aiclient

import (
	"net/url"
	"strconv"
	"testing"

	"github.com/stretchr/testify/require"
)

// TestParseFullURLJoinsPathVerbatim 路径派生：path 是**完整尾段**，本层原样
// 拼接。是否带 /v1 由调用方决定（proxy.targetPath 给内置端点拼 /v1、custom
// 自定义路径原样透传），本层不做任何前缀判定——所以「不以 v1/ 开头」是合法输入，
// 不需要被纠正成 /v1/…。
func TestParseFullURLJoinsPathVerbatim(t *testing.T) {
	cases := []struct{ base, path, want string }{
		// 内置端点的完整尾段（/v1 由 proxy 层拼好）
		{"https://api.example.com", "v1/chat/completions", "https://api.example.com/v1/chat/completions"},
		{"https://api.example.com", "v1/responses", "https://api.example.com/v1/responses"},
		{"https://api.example.com", "v1/alpha/search", "https://api.example.com/v1/alpha/search"},
		{"https://api.example.com", "v1/images/generations", "https://api.example.com/v1/images/generations"},
		{"https://api.example.com", "v1/messages", "https://api.example.com/v1/messages"},

		// custom 自定义路径：原样到达上游，不补 /v1（这正是自定义的意义）
		{"https://api.example.com", "chat/completions", "https://api.example.com/chat/completions"},
		{"https://api.example.com", "messages", "https://api.example.com/messages"},
		{"https://api.example.com", "backend-api/codex/responses", "https://api.example.com/backend-api/codex/responses"},
		{"https://api.example.com", "v1foo/x", "https://api.example.com/v1foo/x"},

		// base 上的协议前缀继续生效（路径段不回退掉 base 的子路径）
		{"https://api.example.com/zen", "v1/messages", "https://api.example.com/zen/v1/messages"},
		{"https://api.example.com/zen", "acme/chat", "https://api.example.com/zen/acme/chat"},

		// query：切分后设 RawQuery，不得出现 %3F
		{"https://api.example.com", "v1/chat/completions?api-version=2024-10-21",
			"https://api.example.com/v1/chat/completions?api-version=2024-10-21"},
		{"https://api.example.com/zen", "v1/messages?beta=true",
			"https://api.example.com/zen/v1/messages?beta=true"},
	}
	for _, tc := range cases {
		u, err := parseFullURL(tc.base, tc.path)
		require.NoError(t, err, "%s + %s", tc.base, tc.path)
		require.Equal(t, tc.want, u.String(), "%s + %s", tc.base, tc.path)
	}
}

// TestURLCachePerTemplateCap gemini 的路径按模型分桶 ⇒ 单模板的 URL 缓存条目数
// 由**客户端模型名**决定，必须有界（spec chat-to-gemini §5.6）。这里直接对
// `cacheInsert` 施压：插满上限后该模板重建，**其它模板的键不受影响**、条目数仍
// 有界，且被丢掉的键能再插回去（不是一次性自毁）。
func TestURLCachePerTemplateCap(t *testing.T) {
	m := map[urlKey]*url.URL{
		{templateID: 2, baseURL: "https://b", path: "keep/1"}: {},
		{templateID: 2, baseURL: "https://b", path: "keep/2"}: {},
	}
	// 模板 1 插到上限（256）：条目数必须恰好到上限。
	for i := 0; i < urlCacheMaxPerTemplate; i++ {
		m = cacheInsert(m, urlKey{templateID: 1, baseURL: "https://a", path: geminiCachePath(i)}, &url.URL{Path: geminiCachePath(i)})
		require.LessOrEqual(t, countTemplateEntries(m, 1), urlCacheMaxPerTemplate,
			"第 %d 次插入后模板 1 的条目数越界", i+1)
	}
	require.Equal(t, urlCacheMaxPerTemplate, countTemplateEntries(m, 1))
	require.Equal(t, 2, countTemplateEntries(m, 2), "别的模板的键不得被牵连")

	// 再插一条 ⇒ 触发重建：模板 1 只剩新键，模板 2 原样。
	m = cacheInsert(m, urlKey{templateID: 1, baseURL: "https://a", path: "models/new:generateContent"}, &url.URL{Path: "models/new:generateContent"})
	require.Equal(t, 1, countTemplateEntries(m, 1), "达上限后按模板重建（不是无限增长）")
	require.Equal(t, 2, countTemplateEntries(m, 2), "重建只作用于同一模板")
	require.Contains(t, m, urlKey{templateID: 1, baseURL: "https://a", path: "models/new:generateContent"}, "新键必须在")
	require.NotContains(t, m, urlKey{templateID: 1, baseURL: "https://a", path: geminiCachePath(0)}, "旧键被清")

	// 淘汰不是自毁：清空后能继续装到上限。
	for i := 0; i < urlCacheMaxPerTemplate; i++ {
		m = cacheInsert(m, urlKey{templateID: 1, baseURL: "https://a", path: geminiCachePath(i)}, &url.URL{Path: geminiCachePath(i)})
	}
	require.LessOrEqual(t, countTemplateEntries(m, 1), urlCacheMaxPerTemplate)
	require.Equal(t, 2, countTemplateEntries(m, 2))
}

// geminiCachePath 第 i 个模拟模型路径（gemini 的 path 按模型分桶）。
func geminiCachePath(i int) string {
	return "v1beta/models/m" + strconv.Itoa(i) + ":generateContent"
}
