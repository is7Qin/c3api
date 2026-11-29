package probe

import (
	"testing"

	"github.com/is7qin/c3api/internal/domain"
	"github.com/stretchr/testify/require"
)

// TestExtractorsRejectAllEmptyText 钉住一条容易被忽略的边界：**所有文本块都为空**
// 的响应必须判失败，而不是拼出一个只有换行的 preview。
//
// 为什么这条必须单独存在：如果抽取器只判「字段类型是 string」而不判非空，几个空
// 块经 strings.Join(parts, "\n") 会产出 "\n"。它非空，于是 Success=true 而
// OutputPreview 里没有任何可读内容——正是「成功但没输出」的同一个病，规则的
// expect_regex 必然失败并且无法从 preview 看出原因。
func TestExtractorsRejectAllEmptyText(t *testing.T) {
	cases := []struct {
		name   string
		format domain.RequestFormat
		body   string
	}{
		{
			name:   "responses-all-empty-output-text",
			format: domain.FormatOpenAIResponses,
			body:   `{"output":[{"type":"message","content":[{"type":"output_text","text":""},{"type":"output_text","text":""}]}]}`,
		},
		{
			name:   "responses-single-empty-output-text",
			format: domain.FormatOpenAIResponses,
			body:   `{"output":[{"type":"message","content":[{"type":"output_text","text":""}]}]}`,
		},
		{
			name:   "anthropic-all-empty-text",
			format: domain.FormatAnthropic,
			body:   `{"content":[{"type":"text","text":""},{"type":"text","text":""}]}`,
		},
		{
			name:   "anthropic-single-empty-text",
			format: domain.FormatAnthropic,
			body:   `{"content":[{"type":"text","text":""}]}`,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			preview := extractStaticPreview(tc.format, []byte(tc.body))
			require.Empty(t, preview, "全空文本块不得拼出换行")
			require.False(t, validateStatic(tc.format, []byte(tc.body)),
				"全空文本块必须判失败——否则 Success=true 而 preview 无可读内容")
		})
	}

	// 正向：一个空块 + 一个非空块，只被取到非空那个，不得多出前导/尾随换行。
	t.Run("responses-empty-then-text", func(t *testing.T) {
		body := []byte(`{"output":[{"type":"message","content":[{"type":"output_text","text":""},{"type":"output_text","text":"21"}]}]}`)
		require.Equal(t, "21", extractStaticPreview(domain.FormatOpenAIResponses, body))
	})
	t.Run("anthropic-empty-then-text", func(t *testing.T) {
		body := []byte(`{"content":[{"type":"text","text":""},{"type":"text","text":"21"}]}`)
		require.Equal(t, "21", extractStaticPreview(domain.FormatAnthropic, body))
	})
}
