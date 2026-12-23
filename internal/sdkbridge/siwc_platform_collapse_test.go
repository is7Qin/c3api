// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package sdkbridge

import (
	"context"
	"errors"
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

func TestSIWCWrappedLocalReject(t *testing.T) {
	for _, tc := range []struct {
		err       error
		code, msg string
	}{
		{codexsdk.ErrPlatformPreviousResponseNotFound, "previous_response_not_found", "Previous response was not found."},
		{codexsdk.ErrPlatformUnsupportedRequest, "unsupported_request", "Unsupported request content or tool choice."},
		{codexsdk.ErrInvalidRequestBody, "", ""},
	} {
		wrapped := NewEnvelopeError(400, "private", &codexsdk.DialError{Err: tc.err})
		require.True(t, IsInvalidBody(wrapped))
		code, msg := CodexLocalReject(wrapped)
		require.Equal(t, tc.code, code)
		require.Equal(t, tc.msg, msg)
		code, msg = CodexLocalReject(errors.New(tc.err.Error()))
		require.Empty(t, code)
		require.Empty(t, msg)
	}
}

// V20（spec §5.7 要求 6 / §8 V20）：平台面折叠 `configuration_update` 输入项，
// **只在平台面生效**——c3api 侧只钉版（折叠判据唯一在 SDK 的 `platformBody`），
// 本用例证明「钉的这版真的折叠」且「fold 没有越界到 codex 后端面」。
//
// 双向：
//   - siwc 臂（平台面 `api.openai.com/v1/responses`）⇒ 出网 body 的 `input[]`
//     不再含该输入项、顶层 `reasoning.effort` 取更新值（折叠必须**覆盖**顶层
//     基线 pin，否则「中途改 effort」在生产常态载荷下静默失效）；
//   - codex-oauth 对照臂（codex 后端面 `chatgpt.com/backend-api/codex/responses`）
//     ⇒ gpt-5 只保留消息，换成支持历史更新的 gpt-6.1-sol 则保留消息和更新项；
//     两者的顶层 `reasoning.effort` 都仍是 `medium`，不做平台面折叠。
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

	// codex-oauth 对照臂：先发送同一份 payload，再只换模型，验证更新项由模型能力决定。
	oauth := siwcTestCred()
	oauth.CredentialType = credential.TypeCodexOAuth
	oauth.SIWC = nil
	b := NewCodex(nil, testEgressPool(newOfficialRewriteTransport(t, up.URL)), nil, RotationDeps{})
	for i, tc := range []struct{ model, wantInput string }{
		{"gpt-5", `[` + msgItem + `]`},
		{"gpt-6.1-sol", `[` + msgItem + `,` + updateItem + `]`},
	} {
		body := strings.Replace(payload, `"gpt-5"`, `"`+tc.model+`"`, 1)
		resp, err := b.StreamBodyPrepared(context.Background(), mustPrepare(t, b, oauth), b.DirectEgress(),
			[]byte(body), codexsdk.Identity{}, domain.CodexResponsesTransportDefault)
		require.NoError(t, err)
		_, err = io.Copy(io.Discard, resp.Body)
		require.NoError(t, err)
		require.NoError(t, resp.Body.Close())

		got = bodiesSnapshot()
		require.Len(t, got, i+2, "%s 对照臂恰一次上游请求", tc.model)
		oauthBody := got[i+1]
		require.NotEmpty(t, oauthBody, "假上游必须收到解压后的请求体")
		require.Equal(t, tc.model, gjson.GetBytes(oauthBody, "model").String())
		require.Equal(t, tc.wantInput, gjson.GetBytes(oauthBody, "input").Raw, tc.model)
		require.Equal(t, "medium", gjson.GetBytes(oauthBody, "reasoning.effort").String(),
			"codex 后端面的顶层基线 pin 不得被改写：%s", oauthBody)
	}
}

// TestSIWCPlatformBodyFiltersUnsupportedItemsAndTools 钉住**钉版这版 SDK**的平台面
// 输入归一化（spec siwc-platform-input-normalization §2/§3.1、V1/V1b/V2/V3 的 c3api
// 侧断言）：`input[]` 里平台白名单之外的 item 被删、白名单内逐字节保留；`tools[]`
// 用**闭集白名单** `{function, custom, web_search, namespace}`（SDK `278e91e`）：闭集
// 内且成员全在白名单内 ⇒ 逐字节保留、闭集外一律删。无法保留的显式选择须整请求拒绝。
//
// tools 从黑名单改白名单是**语义反转**，两种失败模式的成本不对称——删错=静默能力
// 丢失（可观测、可回滚），留错=整请求 400（客户端每次都失败）——所以本用例同时钉
// 「未知类型必须消失」与「`namespace` 必须留下」两个反向事实：把 tools 改回黑名单
// 或把 `namespace` 加进删除集，两条都会红。`context_compaction` 同理：SDK 自己的
// 压缩项判定认它，但平台 API 枚举不接受（`Invalid value`）⇒ 必须删，而 `compaction`
// / `compaction_summary` 必须留。
//
// codex-oauth 对照臂拒绝不支持的 mcp 选择，改选已声明的 file_search 后，
// 同一份 input 和 tools 逐字节保留，验证上述过滤只在平台面生效。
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
		"image_generation_call", "computer_call", "context_compaction"}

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
	const orphan = `{"type":"local_shell_call","id":"x"}`
	orphanInput := strings.Replace(inputJSON, trigger, orphan+`,`+trigger, 1)
	payload := `{"model":"gpt-5","stream":true,"input":` + inputJSON + `,"tools":` + toolsJSON + `}`

	// —— siwc 臂：孤立旧调用不得静默丢弃，显式指定已过滤工具不得放宽成 auto。——
	a := NewCodex(nil, testEgressPool(newOfficialRewriteTransport(t, up.URL)), nil, RotationDeps{})
	send := func(body string) error {
		t.Helper()
		resp, err := a.StreamBodyPrepared(t.Context(), mustPrepare(t, a, siwcTestCred()), a.DirectEgress(),
			[]byte(body), codexsdk.Identity{}, domain.CodexResponsesTransportDefault)
		if err == nil {
			_, err = io.Copy(io.Discard, resp.Body)
			require.NoError(t, resp.Body.Close())
		}
		return err
	}
	for _, body := range []string{
		strings.Replace(payload, inputJSON, orphanInput, 1),
		payload[:len(payload)-1] + `,"tool_choice":{"type":"mcp"}}`,
	} {
		require.True(t, IsInvalidBody(send(body)), "不能无损转换时必须本地拒绝")
		require.Empty(t, bodies(), "本地拒绝不得出网")
	}
	require.NoError(t, send(payload))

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

	// 明文任务变成普通 user 数据；namespace 内仅去掉工具的 defer_loading，不动 schema。
	const task = `{"type":"agent_message","author":"root","recipient":"worker","content":[{"type":"input_text","text":"one"},{"type":"input_text","text":"a\"\nb"}]}`
	const schema = `{"type":"object","properties":{"defer_loading":{"type":"boolean"}}}`
	require.NoError(t, send(`{"model":"gpt-5","input":[`+task+`],"tools":[{"type":"namespace","name":"n","tools":[{"type":"function","name":"f","defer_loading":true,"parameters":`+schema+`}]}]}`))
	got = bodies()
	require.Len(t, got, 2)
	converted := gjson.ParseBytes(got[1])
	require.Equal(t, "message", converted.Get("input.0.type").Str)
	require.Equal(t, "user", converted.Get("input.0.role").Str)
	require.JSONEq(t, task, converted.Get("input.0.content.0.text").Str)
	require.Equal(t, `{"type":"function","name":"f","parameters":`+schema+`}`, converted.Get("tools.0.tools.0").Raw)

	// codex-oauth 对照臂只替换选择器，两次请求都带原来的孤立旧调用和完整工具清单。
	oauth := siwcTestCred()
	oauth.CredentialType = credential.TypeCodexOAuth
	oauth.SIWC = nil
	b := NewCodex(nil, testEgressPool(newOfficialRewriteTransport(t, up.URL)), nil, RotationDeps{})
	sendOAuth := func(choice string) error {
		t.Helper()
		body := `{"model":"gpt-5","stream":true,"input":` + orphanInput + `,"tools":` + toolsJSON + `,"tool_choice":` + choice + `}`
		resp, err := b.StreamBodyPrepared(t.Context(), mustPrepare(t, b, oauth), b.DirectEgress(),
			[]byte(body), codexsdk.Identity{}, domain.CodexResponsesTransportDefault)
		if err == nil {
			_, err = io.Copy(io.Discard, resp.Body)
			require.NoError(t, resp.Body.Close())
		}
		return err
	}
	before := len(got)
	require.True(t, IsInvalidBody(sendOAuth(`{"type":"mcp"}`)), "不支持的 mcp 选择必须本地拒绝")
	require.Len(t, bodies(), before, "拒绝 mcp 选择时不得出网")
	const fileSearch = `{"type":"file_search"}`
	require.NoError(t, sendOAuth(fileSearch))
	got = bodies()
	require.Len(t, got, before+1, "选择已声明的 file_search 只发一次上游请求")
	oauthBody := string(got[before])
	require.NotEmpty(t, oauthBody)
	require.Equal(t, orphanInput, gjson.Get(oauthBody, "input").Raw,
		"codex 后端面必须逐字节保留全部 input 项（过滤不得越界成全局整形）：%s", oauthBody)
	require.Equal(t, toolsJSON, gjson.Get(oauthBody, "tools").Raw,
		"codex 后端面必须逐字节保留全部 tools")
	require.Equal(t, fileSearch, gjson.Get(oauthBody, "tool_choice").Raw,
		"codex 后端面必须保留已声明的 file_search 选择")
}

// 未重发工具定义时保留可支持的选择；不支持或因过滤悬空的选择必须本地拒绝，不能放宽。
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

	send := func(t *testing.T, choice, tools string, reject bool) string {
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
		if reject {
			if resp != nil {
				_ = resp.Body.Close()
			}
			require.True(t, IsInvalidBody(err), "不支持的显式选择不能静默删除: %v", err)
			mu.Lock()
			defer mu.Unlock()
			require.Len(t, bodies, before)
			return ""
		}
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
		name, choice, tools string
		reject              bool
	}{
		{"function", `{"type":"function","name":"f"}`, "", false},
		{"custom", `{"type":"custom","name":"c"}`, "", false},
		{"web_search_bare", `{"type":"web_search"}`, `[{"type":"web_search"}]`, false},
		{"web_search_no_definitions", `{"type":"web_search"}`, "", false},
		{"web_search_filtered", `{"type":"web_search"}`, `[{"type":"web_search","filters":{}}]`, true},
		{"namespace", `{"type":"namespace","name":"functions"}`, "", false},
		{"mcp", `{"type":"mcp"}`, "", true},
		{"tool_search", `{"type":"tool_search"}`, "", true},
		{"programmatic_tool_calling", `{"type":"programmatic_tool_calling"}`, "", true},
		{"image_generation", `{"type":"image_generation"}`, "", true},
		{"computer", `{"type":"computer"}`, "", true},
		{"shell", `{"type":"shell"}`, "", true},
		{"future_tool", `{"type":"future_tool"}`, "", true},
		{"object_without_type", `{"name":"f"}`, "", true},
		{"auto", `"auto"`, "", false},
		{"none", `"none"`, "", false},
		{"required", `"required"`, "", false},
		{"required_filtered", `"required"`, `[{"type":"mcp"}]`, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			body := send(t, c.choice, c.tools, c.reject)
			if !c.reject {
				require.Equal(t, c.choice, gjson.Get(body, "tool_choice").Raw, "tool_choice 必须逐字节保留：%s", body)
			}
		})
	}
}
