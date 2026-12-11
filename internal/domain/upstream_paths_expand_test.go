// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package domain_test

import (
	"net/url"
	"regexp"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/credential"
	"github.com/is7qin/c3api/internal/domain"
)

// A2：gemini 上游路径的**唯一展开器**（spec chat-to-gemini §4.1/§4.3）。

func geminiUpstream(paths map[string]string) *domain.TemplateUpstream {
	if paths == nil {
		return nil
	}
	return &domain.TemplateUpstream{Paths: paths}
}

// TestExpandUpstreamPathDefault 默认模板：`v1beta/models/{model}:{action}` 展开成
// 官方路径，`{action}` 是**唯一**的流式/非流式决策点，`{model}` 必须转义。
func TestExpandUpstreamPathDefault(t *testing.T) {
	cases := []struct {
		name   string
		ct     credential.Type
		up     *domain.TemplateUpstream
		model  string
		stream bool
		want   string
	}{
		{"非流式", credential.TypeAPIKey, nil, "gemini-2.5-pro", false, "/v1beta/models/gemini-2.5-pro:generateContent"},
		{"流式", credential.TypeAPIKey, nil, "gemini-2.5-pro", true, "/v1beta/models/gemini-2.5-pro:streamGenerateContent"},
		// 模型名客户端可控（wildcard 模板）：转义后才能保证它不出路径段。
		// `url.PathEscape` **不转义 `:`**（路径段合法字节，spec §4.3 明确用
		// PathEscape）：模型名里的冒号原样留在路径中，不构成歧义——动作后缀是
		// 最后一个 `:` 之后的部分，模型名按字面透传与上游语义一致。
		{"模型名转义", credential.TypeAPIKey, nil, "a/b:c d", false, "/v1beta/models/a%2Fb:c%20d:generateContent"},
		{"空模型名", credential.TypeAPIKey, nil, "", false, "/v1beta/models/:generateContent"},
		// custom 但没配置 gemini 键（或整行 ext 为空）⇒ 与 api_key 同一条默认分支。
		{"custom 未配置", credential.TypeCustom, geminiUpstream(nil), "m", false, "/v1beta/models/m:generateContent"},
		{"custom 空 paths", credential.TypeCustom, geminiUpstream(map[string]string{}), "m", true, "/v1beta/models/m:streamGenerateContent"},
		{"custom 空值等同未配置", credential.TypeCustom, geminiUpstream(map[string]string{"gemini": ""}), "m", false, "/v1beta/models/m:generateContent"},
		{"custom 只有别的键", credential.TypeCustom, geminiUpstream(map[string]string{"openai-chat": "v1/chat/completions"}), "m", false, "/v1beta/models/m:generateContent"},
		// 覆盖模板：仍带两个占位符 ⇒ 照常展开（含 query 原样保留）。
		{"覆盖模板", credential.TypeCustom, geminiUpstream(map[string]string{"gemini": "proxy/gemini/models/{model}:{action}?x=1"}), "m", true, "/proxy/gemini/models/m:streamGenerateContent?x=1"},
		// 只带一个占位符：另一个按字面保留（用户显式写死某个动作是合法配置）。
		{"只带 model", credential.TypeCustom, geminiUpstream(map[string]string{"gemini": "v1beta/models/{model}:generateContent"}), "m", true, "/v1beta/models/m:generateContent"},
		{"只带 action", credential.TypeCustom, geminiUpstream(map[string]string{"gemini": "v1beta/models/fixed:{action}"}), "m", false, "/v1beta/models/fixed:generateContent"},
		// 静态覆盖值（无占位符）：**原样**返回，展开器不补斜杠、不改写——
		// 允许运维指向代理前缀或固定端点（与 ResolveUpstreamPath 的 custom 透传同义）。
		{"静态覆盖值原样", credential.TypeCustom, geminiUpstream(map[string]string{"gemini": "models/fixed:generateContent"}), "m", true, "models/fixed:generateContent"},
		// 非 custom 即使快照里残留配置也回落默认（custom 门与静态键同一条判据）。
		{"非 custom 忽略覆盖", credential.TypeAPIKey, geminiUpstream(map[string]string{"gemini": "x/{model}:{action}"}), "m", false, "/v1beta/models/m:generateContent"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.want, domain.ExpandUpstreamPath(tc.ct, tc.up, tc.model, tc.stream))
		})
	}
}

// TestExpandUpstreamPathAllocsSingleString 热路径：展开器每请求调用一次（A17 要求 0 alloc）。
func TestExpandUpstreamPathAllocsSingleString(t *testing.T) {
	up := geminiUpstream(map[string]string{"gemini": "v1beta/models/{model}:{action}"})
	for _, tc := range []struct {
		name string
		ct   credential.Type
		up   *domain.TemplateUpstream
	}{
		{"默认模板", credential.TypeAPIKey, nil},
		{"覆盖模板", credential.TypeCustom, up},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := domain.ExpandUpstreamPath(tc.ct, tc.up, "gemini-2.5-pro", false)
			require.NotEmpty(t, got)
			allocs := testing.AllocsPerRun(100, func() {
				_ = domain.ExpandUpstreamPath(tc.ct, tc.up, "gemini-2.5-pro", false)
			})
			// 结果是全新字符串 ⇒ 至少 1 次分配（spec A17 的「0 alloc」对返回
			// 字符串的纯函数不可达，见实现报告「偏离」节）：这里钉住**没有
			// 多余分配**——默认模板走多操作数拼接（1 次）、覆盖模板走单遍
			// Builder（1 次）。回归口径 = 新增一次分配即红。
			require.LessOrEqual(t, allocs, float64(1), "%s: 每次调用分配 %v，超出单次结果分配", tc.name, allocs)
		})
	}
}

// TestUpstreamPathGeminiKey 第 8 键的登记面：格式归属、KeyForFormat、默认尾段表
// **不含**它（静态尾段表断言 7 键，模板值混进去会语义冲突）。
func TestUpstreamPathGeminiKey(t *testing.T) {
	f, ok := domain.UpstreamPathFormat("gemini")
	require.True(t, ok, "第 8 键必须被 UpstreamPathFormat 识别")
	require.Equal(t, domain.FormatGemini, f)

	key, ok := domain.UpstreamPathKeyForFormat(domain.FormatGemini)
	require.True(t, ok, "探测面靠它取键（A11）")
	require.Equal(t, domain.UpstreamPathGemini, key)

	require.Empty(t, domain.UpstreamDefaultTail(domain.UpstreamPathGemini),
		"gemini 是模板键，不得进静态尾段表（probe_test.go:31 的 7 键断言）")
	require.NotContains(t, domain.UpstreamDefaultTplGemini, "/v1/chat", "默认模板不是静态端点")
	require.Contains(t, domain.UpstreamDefaultTplGemini, "{model}")
	require.Contains(t, domain.UpstreamDefaultTplGemini, "{action}")
}

// frozenStaticPathRE 迁移前 service/ext.go 的静态键白名单（**只作等价性 oracle**：
// 该正则已从生产代码删除，判据唯一在 domain.ValidateUpstreamPath）。
var frozenStaticPathRE = regexp.MustCompile(`^(?:v1/)?[A-Za-z0-9._~-]+(?:/[A-Za-z0-9._~-]+)*(?:\?[A-Za-z0-9._~=&%-]+)?$`)

// frozenStaticQueryRE 迁移前的 query 白名单（同上，只作 oracle）。
var frozenStaticQueryRE = regexp.MustCompile(`^[A-Za-z0-9._~=&-]+$`)

// frozenStaticAccept 迁移前 validateUpstreamPaths 的**完整**接受判据（值已归一：
// trim + 剥至多一个前导 `/`），返回 (接受, 归一值)。
func frozenStaticAccept(v string) bool {
	if len(v) < 1 || len(v) > 1024 {
		return false
	}
	if !frozenStaticPathRE.MatchString(v) {
		return false
	}
	pathPart, query := v, ""
	if i := strings.IndexByte(v, '?'); i >= 0 {
		pathPart, query = v[:i], v[i+1:]
		if query == "" {
			return false
		}
		dec, err := url.QueryUnescape(query)
		if err != nil || !frozenStaticQueryRE.MatchString(dec) {
			return false
		}
	}
	for _, seg := range strings.Split(pathPart, "/") {
		if seg == "." || seg == ".." {
			return false
		}
	}
	return true
}

// TestValidateUpstreamPathStaticEquivalence A2：静态 7 键的接受集**与原正则逐例
// 等价**（表驱动 12 例；迁移只允许换位置，不允许换语义）。
func TestValidateUpstreamPathStaticEquivalence(t *testing.T) {
	values := []string{
		"v1/chat/completions",             // 1 接受
		"/v1/chat/completions",            // 2 归一后与 1 同
		"x",                               // 3 接受
		"v1/a/b/c",                        // 4 接受
		"v1/x?y=1&z=2",                    // 5 接受（query 白名单）
		"v1/x?a=%2F",                      // 6 接受（解码后 `%` 才被拒）
		"v1/x?a=%25",                      // 7 拒（解码成 `%`）
		"v1/x?",                           // 8 拒（空 query）
		"v1/" + strings.Repeat("a", 1020), // 9 长度 1024 接受
		"v1/" + strings.Repeat("a", 1021), // 10 长度 1025 拒
		"v1/x y",                          // 11 拒（空格）
		"v1/x/../y",                       // 12 拒（点段）
	}
	require.Len(t, values, 12, "例数固定为 12（spec A2）")
	for _, v := range values {
		norm := strings.TrimPrefix(strings.TrimSpace(v), "/")
		want := frozenStaticAccept(norm)
		err := domain.ValidateUpstreamPath(domain.UpstreamPathChat, norm)
		require.Equal(t, want, err == nil, "%q 与原正则不一致（原判据=%v）", v, want)
		if err != nil {
			require.ErrorIs(t, err, domain.ErrInvalidUpstreamPath)
		}
	}
	// 键必须属于已知全集：未知键一律拒（service 写面先查 UpstreamPathFormat，这里是兜底）。
	require.ErrorIs(t, domain.ValidateUpstreamPath(domain.UpstreamPathKey("bogus"), "v1/x"), domain.ErrInvalidUpstreamPath)
}

// TestValidateUpstreamPathGeminiTemplate gemini 键的模板放宽面与收紧面：允许
// `:`/占位符，仍拒点段、未知占位符、越界 query，并拒绝覆盖值自带 `alt=`。
func TestValidateUpstreamPathGeminiTemplate(t *testing.T) {
	ok := []string{
		"v1beta/models/{model}:{action}",
		"v1beta/models/{model}:generateContent",
		"models/{model}:{action}?x=1",
		"proxy/gemini/{model}:{action}",
		"v1beta/models/fixed:generateContent",
		"v1beta/models/{model}::{action}", // `::` 只是两个字面冒号：段白名单不禁止
		"v1beta/models/{model}",           // 用户显式写死动作，合法
	}
	for _, v := range ok {
		require.NoError(t, domain.ValidateUpstreamPath(domain.UpstreamPathGemini, v), "%q 应被接受", v)
	}
	bad := map[string]string{
		"v1beta/models/{modelX}:{action}":            "未知占位符",
		"v1beta/models/{}:generateContent":           "空占位符",
		"v1beta//models/{model}:{action}":            "空段",
		"v1beta/models/../{model}":                   "点段",
		"v1beta/models/{model}:{action}?alt=sse":     "alt 归网关所有（流式由网关追加）",
		"v1beta/models/{model}:{action}?a=1&alt=sse": "同上，任意位置的 alt 都拒",
		"v1beta/models/{model}:{action}?":            "空 query",
		"v1beta/models/{model}:{action}?a=%25":       "query 解码后含 %",
		"v1beta/models/{model}:{action}/x y":         "空格不在白名单",
		"":                                           "空值",
	}
	for v, why := range bad {
		require.ErrorIs(t, domain.ValidateUpstreamPath(domain.UpstreamPathGemini, v), domain.ErrInvalidUpstreamPath, "%q 应被拒（%s）", v, why)
	}
}
