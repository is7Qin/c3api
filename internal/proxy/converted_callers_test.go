// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package proxy

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/credential"
	"github.com/is7qin/c3api/internal/domain"
)

// TestConvCallersComplete 方向 → convertedCaller 的接线必须覆盖全部方向：
// 缺键会让 forwardRoute 拿到 nil UpstreamCaller（failover 骨架直接 panic），
// 而编译器完全帮不上忙——只有穷举断言能挡住"新增方向忘了在这里加一行"。
func TestConvCallersComplete(t *testing.T) {
	p := newConvertedTestProxyAccs(t, map[int64][]*domain.Account{}, nil)
	all := domain.AllProtocolConverts()
	require.Len(t, p.convCallers, len(all), "convCallers 条目数必须等于方向全集")
	for _, pc := range all {
		c, ok := p.convCallers[pc]
		require.True(t, ok, "方向 %q 未接线 convertedCaller（运行期会 nil caller panic）", pc)
		require.NotNil(t, c, "方向 %q 的 caller 是 nil", pc)
	}
}

// TestConvertedTargetProtocols 目标协议派生：chat 目标只应由 mess/resp/gemini 三个
// 源方向产生（既有方向不得因为改动而改指 chat）。
//
// S1 删掉了 `isChatSource` 谓词：**「上游帧是不是 chat chunk」就是
// `dir.Target() == FormatOpenAIChat`**（`StreamMapper.Map` 的 chat 源自解析分支用的
// 正是这个判据），不再有第二份方向白名单。集合在这里显式钉住，新增方向若指向 chat
// 就必须同批复核那三个解析点（chat chunk 无 `event:`、无顶层 type）。
func TestConvertedTargetProtocols(t *testing.T) {
	chatTargets := map[domain.ProtocolConvert]bool{
		domain.ProtocolConvertMessToChat:   true,
		domain.ProtocolConvertRespToChat:   true,
		domain.ProtocolConvertGeminiToChat: true,
	}
	for _, pc := range domain.AllProtocolConverts() {
		tgt := pc.Target()
		require.NotEqual(t, domain.RequestFormat(""), tgt, "方向 %q 缺目标协议", pc)
		require.Equal(t, chatTargets[pc], tgt == domain.FormatOpenAIChat,
			"目标 chat 的方向集合变了（%q）：chat 源自解析分支依赖这个判据", pc)
	}
	_ = credential.TypeAPIKey // 保持 import 一致（helper 依赖 credential 类型）
}
