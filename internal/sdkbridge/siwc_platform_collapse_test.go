// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package sdkbridge

import (
	"context"
	"errors"
	"fmt"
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
	const unsupported = "Unsupported request content or tool choice."
	for _, tc := range []struct {
		err                   error
		diagnostic, code, msg string
	}{
		{codexsdk.ErrPlatformChoiceConflict, "invalid request body: siwc_choice_conflict", "unsupported_request", unsupported},
		{codexsdk.ErrPlatformSearchHistory, "invalid request body: siwc_search_history", "unsupported_request", unsupported},
		{codexsdk.ErrPlatformPreviousResponseNotFound, "invalid request body: previous_response_not_found", "previous_response_not_found", "Previous response was not found."},
		{codexsdk.ErrPlatformUnsupportedRequest, "", "unsupported_request", unsupported},
		{codexsdk.ErrInvalidRequestBody, "", "", ""},
	} {
		for _, err := range []error{
			tc.err,
			fmt.Errorf("private: %w", tc.err),
			NewEnvelopeError(400, "private", &codexsdk.DialError{Err: tc.err}),
		} {
			require.True(t, IsInvalidBody(err))
			code, msg := CodexLocalReject(err)
			require.Equal(t, tc.code, code)
			require.Equal(t, tc.msg, msg)
			require.Equal(t, tc.diagnostic, CodexLocalRejectDiagnostic(err))

			lookalike := errors.New(err.Error())
			require.Empty(t, CodexLocalRejectDiagnostic(lookalike))
			code, msg = CodexLocalReject(lookalike)
			require.Empty(t, code)
			require.Empty(t, msg)
		}
	}
	require.Empty(t, CodexLocalRejectDiagnostic(nil))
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

// 只看假上游实际收到的首发报文：本地拒绝零次，成功恰一次，不能靠重发修正。
func newPlatformBodySender(t *testing.T, cred *domain.AccountCredential) func(t *testing.T, payload string, reject bool) string {
	t.Helper()
	up, capture := newCodexRespUpstream(t, codexRespStep{status: http.StatusOK, events: []string{t6RespDone}})
	a := transportTestCodex(t, up.URL)
	return func(t *testing.T, payload string, reject bool) string {
		t.Helper()
		before := capture.callsN()
		resp, err := a.StreamBodyPrepared(t.Context(), mustPrepare(t, a, cred), a.DirectEgress(),
			[]byte(payload), codexsdk.Identity{}, domain.CodexResponsesTransportDefault)
		if resp != nil {
			readAndCloseBody(t, resp.Body)
		}
		if reject {
			require.True(t, IsInvalidBody(err), "必须本地拒绝: %v", err)
			require.Equal(t, before, capture.callsN(), "本地拒绝不得出网")
			return ""
		}
		require.NoError(t, err)
		require.NotNil(t, resp)
		require.Equal(t, before+1, capture.callsN(), "每次调用恰一次上游请求")
		body := capture.body(before)
		require.NotEmpty(t, body)
		return string(body)
	}
}

// 同一份 input 和 tools：平台面过滤不支持的项，不能放宽显式选择；
// codex-oauth 改选已声明的 file_search 后，两份数组均逐字节保留。
func TestSIWCPlatformBodyFiltersUnsupportedItemsAndTools(t *testing.T) {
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
	// 平台面整形后，受支持的声明应逐字节保留、不重排。
	wantToolsJSON := `[` + strings.Join(keepTools, ",") + `]`
	const orphan = `{"type":"local_shell_call","id":"x"}`
	orphanInput := strings.Replace(inputJSON, trigger, orphan+`,`+trigger, 1)
	payload := `{"model":"gpt-5","stream":true,"input":` + inputJSON + `,"tools":` + toolsJSON + `}`

	// —— siwc 臂：剔除孤立旧调用，保留末尾触发项；显式指定已过滤工具不得放宽成 auto。——
	send := newPlatformBodySender(t, siwcTestCred())
	orphanBody := send(t, strings.Replace(payload, inputJSON, orphanInput, 1), false)
	require.Equal(t, `[`+strings.Join(keepItems, ",")+`]`, gjson.Get(orphanBody, "input").Raw)
	require.Equal(t, wantToolsJSON, gjson.Get(orphanBody, "tools").Raw)
	require.Equal(t, trigger, gjson.Get(orphanBody, "input").Array()[len(keepItems)-1].Raw)
	send(t, payload[:len(payload)-1]+`,"tool_choice":{"type":"mcp"}}`, true)
	siwcBody := send(t, payload, false)

	require.Equal(t, `[`+strings.Join(keepItems, ",")+`]`, gjson.Get(siwcBody, "input").Raw,
		"白名单内 item 必须按原顺序逐字节保留")
	// 删除项一个不留（`context_compaction` 也在内：平台枚举不接受这个拼写）。
	for _, typ := range dropItemTypes {
		require.False(t, gjson.Get(siwcBody, `input.#(type=="`+typ+`")`).Exists(),
			"平台面出网 body 不得含 %s 输入项：%s", typ, siwcBody)
	}
	require.Equal(t, int64(len(keepItems)), gjson.Get(siwcBody, "input.#").Int(),
		"删 %d 个、留 %d 个：%s", len(dropItemTypes), len(keepItems), siwcBody)
	// 包括未知类型与裸 tool_search 在内，不支持的声明均不得出网。
	for _, keep := range keepTools {
		require.Contains(t, siwcBody, keep, "闭集内工具必须逐字节保留：%s", keep)
	}
	require.Equal(t, wantToolsJSON, gjson.Get(siwcBody, "tools").Raw,
		"tools 只留闭集内类型（删 %d 个）：%s", len(dropToolTypes), gjson.Get(siwcBody, "tools").Raw)

	// 上面过滤的是裸 tool_search，显式的 client 声明须逐字节保留。
	const clientSearch = `[{"type":"tool_search","execution":"client"}]`
	clientBody := send(t, `{"model":"gpt-5","tools":`+clientSearch+`}`, false)
	require.Equal(t, clientSearch, gjson.Get(clientBody, "tools").Raw)

	// 明文任务作为 user 数据跟在空增量之后；namespace 补空说明，不改内层延迟加载与 schema。
	const task = `{"type":"agent_message","author":"root","recipient":"worker","content":[{"type":"input_text","text":"one"},{"type":"input_text","text":"a\"\nb"}]}`
	const schema = `{"type":"object","properties":{"defer_loading":{"type":"boolean"}}}`
	const nested = `{"type":"function","name":"f","defer_loading":true,"parameters":` + schema + `}`
	converted := gjson.Parse(send(t, `{"model":"gpt-5","input":[`+task+`],"tools":[{"type":"namespace","name":"n","tools":[`+nested+`]}]}`, false))
	require.Equal(t, int64(2), converted.Get("input.#").Int())
	require.JSONEq(t, `{"type":"additional_tools","role":"developer","tools":[]}`, converted.Get("input.0").Raw)
	require.Equal(t, "message", converted.Get("input.1.type").Str)
	require.Equal(t, "user", converted.Get("input.1.role").Str)
	require.Equal(t, "input_text", converted.Get("input.1.content.0.type").Str)
	require.JSONEq(t, task, converted.Get("input.1.content.0.text").Str)
	require.Equal(t, `""`, converted.Get("tools.0.description").Raw)
	require.Equal(t, nested, converted.Get("tools.0.tools.0").Raw)

	// codex-oauth 对照臂只替换选择器，两次请求都带原来的孤立旧调用和完整工具清单。
	oauth := siwcTestCred()
	oauth.CredentialType = credential.TypeCodexOAuth
	oauth.SIWC = nil
	sendOAuth := newPlatformBodySender(t, oauth)
	base := `{"model":"gpt-5","stream":true,"input":` + orphanInput + `,"tools":` + toolsJSON + `,"tool_choice":`
	sendOAuth(t, base+`{"type":"mcp"}}`, true)
	const fileSearch = `{"type":"file_search"}`
	oauthBody := sendOAuth(t, base+fileSearch+`}`, false)
	require.Equal(t, orphanInput, gjson.Get(oauthBody, "input").Raw,
		"codex 后端面必须逐字节保留全部 input 项（过滤不得越界成全局整形）：%s", oauthBody)
	require.Equal(t, toolsJSON, gjson.Get(oauthBody, "tools").Raw,
		"codex 后端面必须逐字节保留全部 tools")
	require.Equal(t, fileSearch, gjson.Get(oauthBody, "tool_choice").Raw,
		"codex 后端面必须保留已声明的 file_search 选择")
}

// 未重发工具定义时保留可支持的选择；不支持或因过滤悬空的选择必须本地拒绝，不能放宽。
func TestSIWCPlatformBodyToolChoiceWhitelist(t *testing.T) {
	send := newPlatformBodySender(t, siwcTestCred())
	const unknownWeb = `{"type":"web_search","filters":{"allowed_domains":["example.org"]},"future":true}`

	for _, c := range []struct {
		name, choice, tools string
		reject              bool
	}{
		{"function", `{"type":"function","name":"f"}`, "", false},
		{"custom", `{"type":"custom","name":"c"}`, "", false},
		{"web_search_bare", `{"type":"web_search"}`, `[{"type":"web_search"}]`, false},
		{"web_search_no_definitions", `{"type":"web_search"}`, "", false},
		{"web_search_empty_filters", `{"type":"web_search"}`, `[{"type":"web_search","filters":{}}]`, false},
		{"web_search_filtered", `{"type":"web_search"}`, `[{"type":"web_search","filters":{"allowed_domains":["example.org"]}}]`, false},
		{"web_search_unknown_extension", `{"type":"web_search"}`, `[` + unknownWeb + `]`, true},
		{"namespace", `{"type":"namespace","name":"functions"}`, "", true},
		{"namespace_declared", `{"type":"namespace","name":"functions"}`, `[{"type":"namespace","name":"functions","description":"d","tools":[{"type":"function","name":"f"}]}]`, true},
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
			payload := `{"model":"gpt-5","stream":true,"tool_choice":` + c.choice
			if c.tools != "" {
				payload += `,"tools":` + c.tools
			}
			body := send(t, payload+`}`, c.reject)
			if !c.reject {
				require.Equal(t, c.choice, gjson.Get(body, "tool_choice").Raw, "tool_choice 必须逐字节保留：%s", body)
				if c.tools != "" {
					require.Equal(t, c.tools, gjson.Get(body, "tools").Raw, "不能将受限搜索改成裸搜索")
				}
			}
		})
	}
	t.Run("unknown_web_extension_drops_whole_tool", func(t *testing.T) {
		const fn = `{"type":"function","name":"f"}`
		body := send(t, `{"model":"gpt-5","tools":[`+unknownWeb+`,`+fn+`],"tool_choice":"auto"}`, false)
		require.Equal(t, `[`+fn+`]`, gjson.Get(body, "tools").Raw)
		require.Equal(t, `"auto"`, gjson.Get(body, "tool_choice").Raw)
	})
	t.Run("client_search_supplies_allowed_tools", func(t *testing.T) {
		const tools = `[{"type":"tool_search","execution":"client"}]`
		const input = `[{"type":"tool_search_call","execution":"client","call_id":"c1","status":"completed","arguments":{"query":"f"}},` +
			`{"type":"tool_search_output","execution":"client","call_id":"c1","status":"completed","tools":[{"type":"function","name":"f"}]}]`
		const choice = `{"type":"allowed_tools","mode":"required","tools":[{"type":"function","name":"f"}]}`
		const base = `{"model":"gpt-5","tools":` + tools + `,"tool_choice":` + choice
		send(t, base+`}`, true) // 只有搜索声明时，不能凭空选 f。
		body := send(t, base+`,"input":`+input+`}`, false)
		require.Equal(t, tools, gjson.Get(body, "tools").Raw)
		require.Equal(t, input, gjson.Get(body, "input").Raw)
		require.Equal(t, choice, gjson.Get(body, "tool_choice").Raw)
	})
}
