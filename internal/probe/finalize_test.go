// SPDX-License-Identifier: AGPL-3.0-or-later
package probe

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/domain"
)

func TestFinalizePreview(t *testing.T) {
	out, truncated := FinalizePreview("")
	require.Empty(t, out)
	require.False(t, truncated, "空预览不可能是被截断的")

	out, truncated = FinalizePreview("see https://example.com/x")
	require.Equal(t, "see [url]", out)
	require.False(t, truncated)

	out, truncated = FinalizePreview(strings.Repeat("y", domain.ProbePreviewMaxLen+10))
	require.LessOrEqual(t, len(out), domain.ProbePreviewMaxLen)
	require.Equal(t, domain.ProbePreviewMaxLen, len(out))
	require.True(t, truncated, "超过 64 KiB 必须报告截断（BPS lane 的规则降级依赖它）")
}

func TestErrorCodeDetail(t *testing.T) {
	require.Equal(t, "code=invalid_api_key", ErrorCodeDetail("invalid_api_key"))
	require.Empty(t, ErrorCodeDetail("evil"))
	require.Empty(t, ErrorCodeDetail(""))
	require.Empty(t, ErrorCodeDetail("invalid_api_key\n"))
}
