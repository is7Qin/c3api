// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package sdkbridge

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	codexsdk "github.com/is7Qin/codex-sdk"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"

	"github.com/is7qin/c3api/internal/credential"
	"github.com/is7qin/c3api/internal/domain"
)

// V20（spec §5.7 要求 6 / §8 V20）：平台面折叠 `configuration_update` 输入项，
// **只在平台面生效**——c3api 侧只钉版（折叠判据唯一在 SDK 的 `platformBody`），
// 本用例证明「钉的这版真的折叠」且「fold 没有越界到 codex 后端面」。
//
// 双向：
//   - siwc 臂（平台面 `api.openai.com/v1/responses`）⇒ 出网 body 的 `input[]`
//     不再含该输入项、顶层 `reasoning.effort` 取更新值（折叠必须**覆盖**顶层
//     基线 pin，否则「中途改 effort」在生产常态载荷下静默失效）；
//   - codex-oauth 对照臂（codex 后端面 `chatgpt.com/backend-api/codex/responses`）
//     ⇒ 同一份 payload 的 `input[]` **逐字节保留**、顶层 `reasoning.effort` 仍是
//     `medium`（证明这不是全局整形）。
//
// 载荷用**真实形态**（spec §5.7 已实测的客户端事实）：Codex CLI 的顶层
// `reasoning.effort` 是会话基线 pin（`medium`，每个请求都带），「中途改 effort」
// 的唯一载体是 `input[]` 里追加的
// `{"type":"configuration_update","reasoning":{"effort":"high"}}`。
func TestSIWCPlatformBodyDropsConfigurationUpdate(t *testing.T) {
	// 出网 body 的唯一观察点：假上游（经 newOfficialRewriteTransport 改写目标）。
	// 只有 codex 后端面臂对 `/responses` 请求体做 zstd 压缩（平台面不压缩）；
	// readUpstreamBody 两种形态都收（非 zstd 原样返回）。
	var (
		mu     sync.Mutex
		bodies [][]byte
	)
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b := readUpstreamBody(r)
		mu.Lock()
		bodies = append(bodies, b)
		mu.Unlock()
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: {\"type\":\"response.completed\"}\n\n")
	}))
	defer up.Close()
	// handler goroutine 写、测试 goroutine 读：加锁快照（同包既有写法，如
	// codex_test.go 的 TestCodex401RotationSuccess），断言面不变。
	bodiesSnapshot := func() [][]byte {
		mu.Lock()
		defer mu.Unlock()
		return append([][]byte(nil), bodies...)
	}

	// 真实载荷形态：顶层 baseline pin + 消息项 + 更新项（顺序同客户端：更新项追加在尾部）。
	const (
		msgItem    = `{"type":"message","role":"user","content":[{"type":"input_text","text":"hi"}]}`
		updateItem = `{"type":"configuration_update","reasoning":{"effort":"high"}}`
		payload    = `{"model":"gpt-5","stream":true,"reasoning":{"effort":"medium"},` +
			`"input":[` + msgItem + `,` + updateItem + `]}`
	)

	// —— siwc 臂：平台面折叠（删项 + 顶层取更新值，覆盖基线 pin）——
	a := NewCodex(nil, testEgressPool(newOfficialRewriteTransport(t, up.URL)), nil, RotationDeps{})
	siwc := siwcTestCred()
	resp, err := a.StreamBodyPrepared(context.Background(), mustPrepare(t, a, siwc), a.DirectEgress(),
		[]byte(payload), codexsdk.Identity{}, domain.CodexResponsesTransportDefault)
	require.NoError(t, err)
	_, err = io.Copy(io.Discard, resp.Body)
	require.NoError(t, err)
	require.NoError(t, resp.Body.Close())

	got := bodiesSnapshot()
	require.Len(t, got, 1, "siwc 臂恰一次上游请求")
	siwcBody := got[0]
	require.NotEmpty(t, siwcBody, "假上游必须收到解压后的请求体")
	require.False(t, gjson.GetBytes(siwcBody, `input.#(type=="configuration_update")`).Exists(),
		"平台面出网 body 不得含 configuration_update 输入项：%s", siwcBody)
	require.Equal(t, int64(1), gjson.GetBytes(siwcBody, "input.#").Int(),
		"只删更新项、消息项必须保留：%s", siwcBody)
	require.Equal(t, "high", gjson.GetBytes(siwcBody, "reasoning.effort").String(),
		"更新项必须覆盖顶层基线 pin（medium → high），否则「中途改 effort」静默失效：%s", siwcBody)
	require.Equal(t, msgItem, gjson.GetBytes(siwcBody, "input.0").Raw,
		"存活输入项逐字节保留（不是 unmarshal 后重建）：%s", siwcBody)

	// —— codex-oauth 对照臂：同一 payload 走 codex 后端面，一行不整形 ——
	// 只把凭据类型从 siwc 换成 codex-oauth（oauth 三列逐字段相同）：两臂的唯一差异
	// 是 profile，因此「输入项是否被折叠」只能由 profile 决定。
	//
	// 必须是**独立实例**：条目缓存按 `credSig`（rt/PAT/上游账号）复用、**不看凭据
	// 类型**，同一实例里两条臂签名相同 ⇒ 会命中 siwc 的 Auth，测出来的就不是
	// codex 后端面了。
	oauth := siwcTestCred()
	oauth.CredentialType = credential.TypeCodexOAuth
	oauth.SIWC = nil
	b := NewCodex(nil, testEgressPool(newOfficialRewriteTransport(t, up.URL)), nil, RotationDeps{})
	resp2, err := b.StreamBodyPrepared(context.Background(), mustPrepare(t, b, oauth), b.DirectEgress(),
		[]byte(payload), codexsdk.Identity{}, domain.CodexResponsesTransportDefault)
	require.NoError(t, err)
	_, err = io.Copy(io.Discard, resp2.Body)
	require.NoError(t, err)
	require.NoError(t, resp2.Body.Close())

	got = bodiesSnapshot()
	require.Len(t, got, 2, "对照臂恰一次上游请求")
	oauthBody := got[1]
	require.NotEmpty(t, oauthBody, "假上游必须收到解压后的请求体")
	require.Equal(t, `[`+msgItem+`,`+updateItem+`]`, gjson.GetBytes(oauthBody, "input").Raw,
		"codex 后端面必须**逐字节保留**该输入项（折叠不得越界成全局整形）：%s", oauthBody)
	require.Equal(t, "medium", gjson.GetBytes(oauthBody, "reasoning.effort").String(),
		"codex 后端面的顶层基线 pin 不得被改写：%s", oauthBody)
}
