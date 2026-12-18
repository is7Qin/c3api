// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package sdkbridge

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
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

// TestSIWCPlatformBodyFiltersUnsupportedItemsAndTools 钉住**钉版这版 SDK**的平台面
// 输入归一化（spec siwc-platform-input-normalization §2/§3.1、V1/V1b/V2/V3 的 c3api
// 侧断言）：`input[]` 里平台白名单之外的 item 被删、白名单内逐字节保留；`tools[]`
// 用**闭集白名单** `{function, custom, web_search, namespace}`（SDK `278e91e`）：闭集
// 内且成员全在白名单内 ⇒ 逐字节保留、闭集外一律删；`tool_choice` 指向闭集外的工具时删键。
//
// tools 从黑名单改白名单是**语义反转**，两种失败模式的成本不对称——删错=静默能力
// 丢失（可观测、可回滚），留错=整请求 400（客户端每次都失败）——所以本用例同时钉
// 「未知类型必须消失」与「`namespace` 必须留下」两个反向事实：把 tools 改回黑名单
// 或把 `namespace` 加进删除集，两条都会红。`context_compaction` 同理：SDK 自己的
// 压缩项判定认它，但平台 API 枚举不接受（`Invalid value`）⇒ 必须删，而 `compaction`
// / `compaction_summary` 必须留。
//
// 对照臂是 codex-oauth（codex 后端面）：同一份 payload 一行不整形——证明这不是
// 全局整形，而是平台面（profile）决定的行为。
func TestSIWCPlatformBodyFiltersUnsupportedItemsAndTools(t *testing.T) {
	type captured struct {
		mu     sync.Mutex
		bodies [][]byte
	}
	cap := &captured{}
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b := readUpstreamBody(r)
		cap.mu.Lock()
		cap.bodies = append(cap.bodies, b)
		cap.mu.Unlock()
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: {\"type\":\"response.completed\"}\n\n")
	}))
	defer up.Close()
	bodies := func() [][]byte {
		cap.mu.Lock()
		defer cap.mu.Unlock()
		return append([][]byte(nil), cap.bodies...)
	}

	// 白名单内（保留）——这些字面量必须逐字节出现在出网体里。
	const (
		keepMsg       = `{"type":"message","role":"user","content":[{"type":"input_text","text":"hi"}]}`
		keepFnCall    = `{"type":"function_call","call_id":"c1","name":"f","arguments":"{}"}`
		keepFnOut     = `{"type":"function_call_output","call_id":"c1","output":"ok"}`
		keepCustomOut = `{"type":"custom_tool_call_output","call_id":"c2","output":"ok"}`
		keepReasoning = `{"type":"reasoning","id":"rs_1","summary":[]}`
		keepWebSearch = `{"type":"web_search_call","id":"ws_1"}`
		keepItemRef   = `{"type":"item_reference","id":"it_1"}`
		// 压缩项三种拼写只留两种：`compaction` / `compaction_summary` 平台 API 枚举
		// 接受（探针只回 invalid_encrypted_content，形状没有问题），`context_compaction`
		// 是 `Invalid value`（见下方 drop 清单）。
		keepCompaction        = `{"type":"compaction","id":"c_1"}`
		keepCompactionSummary = `{"type":"compaction_summary","summary":"s"}`
		// 无 type 但有 role ⇒ 按 message 保留（V1b：删掉等于丢正文）。
		keepNoTypeMsg = `{"role":"developer","content":"be brief"}`
		// 非对象元素 ⇒ 保留（用户正文）。
		keepScalar = `"hi"`
	)
	keepItems := []string{keepMsg, keepFnCall, keepFnOut, keepCustomOut, keepReasoning,
		keepWebSearch, keepItemRef, keepCompaction, keepCompactionSummary, keepNoTypeMsg, keepScalar}

	// 平台白名单外（删除）。`context_compaction` 与 `future_tool` 是新语义的两端：
	// 前者是「SDK 自己认、平台不认」的拼写，后者是闭集对未知类型的兜底。
	dropItemTypes := []string{"apply_patch_call", "mcp_call", "file_search_call",
		"image_generation_call", "computer_call", "local_shell_call", "context_compaction"}

	// 闭集内工具（保留，逐字节不变）与闭集外工具（删除）。
	keepTools := []string{
		`{"type":"function","name":"f"}`,
		`{"type":"custom","name":"c"}`,
		`{"type":"web_search"}`,
		// `namespace` 是 Codex CLI 的形状依赖（带 description 平台回 200），必须原样保留。
		`{"type":"namespace","name":"functions","description":"d"}`,
	}
	dropToolTypes := []string{"apply_patch", "mcp", "file_search", "code_interpreter",
		"tool_search", "programmatic_tool_calling", "image_generation", "computer", "shell",
		"future_tool"}

	items := append([]string(nil), keepItems...)
	for _, typ := range dropItemTypes {
		items = append(items, `{"type":"`+typ+`","id":"x"}`)
	}
	// Codex Remote Compaction V2 的控制项位于 input 末尾，过滤后仍须在末尾。
	const trigger = `{"type":"compaction_trigger"}`
	items = append(items, trigger)
	keepItems = append(keepItems, trigger)
	tools := append([]string(nil), keepTools...)
	for _, typ := range dropToolTypes {
		tools = append(tools, `{"type":"`+typ+`"}`)
	}
	inputJSON := `[` + strings.Join(items, ",") + `]`
	toolsJSON := `[` + strings.Join(tools, ",") + `]`
	// 平台面整形后的期望 tools：闭集内 4 个元素，逐字节、原顺序，不带任何重排。
	wantToolsJSON := `[` + strings.Join(keepTools, ",") + `]`
	payload := `{"model":"gpt-5","stream":true,"input":` + inputJSON +
		`,"tools":` + toolsJSON + `,"tool_choice":{"type":"mcp"}}`

	// —— siwc 臂：平台面归一化 ——
	a := NewCodex(nil, testEgressPool(newOfficialRewriteTransport(t, up.URL)), nil, RotationDeps{})
	resp, err := a.StreamBodyPrepared(context.Background(), mustPrepare(t, a, siwcTestCred()), a.DirectEgress(),
		[]byte(payload), codexsdk.Identity{}, domain.CodexResponsesTransportDefault)
	require.NoError(t, err)
	_, err = io.Copy(io.Discard, resp.Body)
	require.NoError(t, err)
	require.NoError(t, resp.Body.Close())

	got := bodies()
	require.Len(t, got, 1, "siwc 臂恰一次上游请求")
	siwcBody := string(got[0])
	require.NotEmpty(t, siwcBody)

	require.Equal(t, `[`+strings.Join(keepItems, ",")+`]`, gjson.Get(siwcBody, "input").Raw,
		"白名单内 item 必须按原顺序逐字节保留")
	// 删除项一个不留（`context_compaction` 也在内：平台枚举不接受这个拼写）。
	for _, typ := range dropItemTypes {
		require.False(t, gjson.Get(siwcBody, `input.#(type=="`+typ+`")`).Exists(),
			"平台面出网 body 不得含 %s 输入项：%s", typ, siwcBody)
	}
	require.Equal(t, int64(len(keepItems)), gjson.Get(siwcBody, "input.#").Int(),
		"删 %d 个、留 %d 个：%s", len(dropItemTypes), len(keepItems), siwcBody)
	// tools 闭集白名单：闭集内 4 个类型逐字节保留，闭集外 10 个（含未知类型）全部删。
	for _, keep := range keepTools {
		require.Contains(t, siwcBody, keep, "闭集内工具必须逐字节保留：%s", keep)
	}
	require.Equal(t, wantToolsJSON, gjson.Get(siwcBody, "tools").Raw,
		"tools 只留闭集内类型（删 %d 个）：%s", len(dropToolTypes), gjson.Get(siwcBody, "tools").Raw)
	// tool_choice 指向闭集外类型 ⇒ 删键。
	require.False(t, gjson.Get(siwcBody, "tool_choice").Exists(),
		"tool_choice 指向闭集外工具必须删键：%s", siwcBody)

	// —— codex-oauth 对照臂：同一 payload 一行不整形 ——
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

	got = bodies()
	require.Len(t, got, 2, "对照臂恰一次上游请求")
	oauthBody := string(got[1])
	require.NotEmpty(t, oauthBody)
	// 逐字节全留：闭集内的工具、闭集外的工具、被删的 input 项、悬空的 tool_choice
	// 全部原样——过滤只发生在平台面。
	require.Equal(t, inputJSON, gjson.Get(oauthBody, "input").Raw,
		"codex 后端面必须逐字节保留全部 input 项（过滤不得越界成全局整形）：%s", oauthBody)
	require.Equal(t, toolsJSON, gjson.Get(oauthBody, "tools").Raw,
		"codex 后端面必须逐字节保留全部 tools")
	require.Equal(t, `{"type":"mcp"}`, gjson.Get(oauthBody, "tool_choice").Raw,
		"codex 后端面 tool_choice 原样保留")
}

// TestSIWCPlatformBodyToolChoiceWhitelist 钉住平台面 `tool_choice` 的清理判据（与
// `tools[]` 元素**同一份**闭集判据，SDK `278e91e` 的 `isDisallowedToolElement`，外加
// N6 的**最终工具集合真值**）：
//
//   - 对象形 `type` 在闭集 `{function, custom, web_search, namespace}` 内 ⇒ 保留（与
//     「本次是否真删过工具」无关）；唯一例外是 `web_search`：它还按归一化后的工具
//     集合真值再判一次——`tools[]` + `additional_tools[].tools[]` 里**没有** web_search
//     工具 ⇒ 删键（引用悬空），有裸 `{"type":"web_search"}` 工具 ⇒ 保留；
//   - 闭集外 ⇒ 删键；对象形但没有字符串 `type` ⇒ 删键（非法声明留着只会整请求 400）；
//   - 字符串形态（`auto`/`none`/`required`）⇒ 保留。
//
// 白名单翻转带来的两处行为变化都在这里钉住：**未知类型也删**（旧「已实测拒收集」
// 黑名单会保留）与**缺 `type` 的对象删键**（旧语义保留）。这两条只要回退一条，
// 平台面就会重新整请求 400。`web_search` 的最终集合真值同理：官方客户端的
// `web_search` 工具带非 `type` 成员、被**整工具删除**（N6；SDK 侧 `profile_test.go` 的
// `TestPlatformBodyWebSearch` 钉住官方形状整工具删除），悬空的
// `tool_choice` 必须一起删，否则平台面又是整请求 400——所以 kept / dropped 拆成两格，
// 各自身后带着自己的 `tools`。
func TestSIWCPlatformBodyToolChoiceWhitelist(t *testing.T) {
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

	// send 发一个平台面请求（`tools` 非空时带上 `tools[]`），返回该次出网 body。
	send := func(t *testing.T, choice, tools string) string {
		t.Helper()
		mu.Lock()
		before := len(bodies)
		mu.Unlock()

		a := NewCodex(nil, testEgressPool(newOfficialRewriteTransport(t, up.URL)), nil, RotationDeps{})
		payload := `{"model":"gpt-5","stream":true,"tool_choice":` + choice
		if tools != "" {
			payload += `,"tools":` + tools
		}
		payload += `}`
		resp, err := a.StreamBodyPrepared(context.Background(), mustPrepare(t, a, siwcTestCred()), a.DirectEgress(),
			[]byte(payload), codexsdk.Identity{}, domain.CodexResponsesTransportDefault)
		require.NoError(t, err)
		_, err = io.Copy(io.Discard, resp.Body)
		require.NoError(t, err)
		require.NoError(t, resp.Body.Close())

		mu.Lock()
		defer mu.Unlock()
		require.Len(t, bodies, before+1, "每次调用恰一次上游请求")
		return string(bodies[before])
	}

	for _, c := range []struct {
		name   string
		choice string
		tools  string
		want   string
	}{
		// 最终工具集合真值：其它闭集内类型保留（与 tools[] 是否列出无关）。
		{name: "function_kept", choice: `{"type":"function","name":"f"}`, want: `{"type":"function","name":"f"}`},
		{name: "custom_kept", choice: `{"type":"custom","name":"c"}`, want: `{"type":"custom","name":"c"}`},
		// web_search：有裸工具 ⇒ 保留；没有 web_search 工具 ⇒ 删键。
		{name: "web_search_kept_with_bare_tool", choice: `{"type":"web_search"}`,
			tools: `[{"type":"web_search"}]`, want: `{"type":"web_search"}`},
		{name: "web_search_dropped_without_tool", choice: `{"type":"web_search"}`, want: ""},
		{name: "namespace_kept", choice: `{"type":"namespace","name":"functions"}`, want: `{"type":"namespace","name":"functions"}`},
		// 闭集外 ⇒ 删键（悬空引用同样删：与本次是否真删过工具无关）。
		{name: "mcp_dropped", choice: `{"type":"mcp"}`, want: ""},
		{name: "tool_search_dropped", choice: `{"type":"tool_search"}`, want: ""},
		{name: "programmatic_tool_calling_dropped", choice: `{"type":"programmatic_tool_calling"}`, want: ""},
		{name: "image_generation_dropped", choice: `{"type":"image_generation"}`, want: ""},
		{name: "computer_dropped", choice: `{"type":"computer"}`, want: ""},
		{name: "shell_dropped", choice: `{"type":"shell"}`, want: ""},
		// 未知类型同样删（闭集是闭的）。
		{name: "future_tool_dropped", choice: `{"type":"future_tool"}`, want: ""},
		// 对象形但没有字符串 type ⇒ 删键。
		{name: "object_without_type_dropped", choice: `{"name":"f"}`, want: ""},
		// 字符串形态 ⇒ 保留（同一条判据里「非对象不命中」的那一支）。
		{name: "auto_string_kept", choice: `"auto"`, want: `"auto"`},
		{name: "required_string_kept", choice: `"required"`, want: `"required"`},
	} {
		t.Run(c.name, func(t *testing.T) {
			body := send(t, c.choice, c.tools)
			got := gjson.Get(body, "tool_choice")
			if c.want == "" {
				require.False(t, got.Exists(), "tool_choice 必须删键：%s", body)
				return
			}
			require.Equal(t, c.want, got.Raw, "tool_choice 必须逐字节保留：%s", body)
		})
	}
}
