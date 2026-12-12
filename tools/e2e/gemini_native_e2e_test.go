// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

//go:build e2e

// gemini 原生直通端到端（spec backlog-cleanup-2 §4 S4b；对手面 = tools/fakeupstream
// 的 gemini 端点）。
//
// 为什么要有这一条：`internal/proxy` 的单测夹具是本进程内的 httptest 上游，它证明的是
// 「网关对某个假的上游怎么答」；这里换成**真实二进制 + 真实桩进程 + 真实 PG**，证明的
// 是「整条链路上 gemini 帧/用量/鉴权/错误面对得上」——桩与网关各自算出的字节在这里
// 第一次真正相遇。
//
// 覆盖面（每条都对应 spec 的一个验收项，逐条写在用例注释里）：
//  1. `:generateContent` 非流式：200 + 上游字节原样 + 一行 usage_logs；
//  2. `:streamGenerateContent?alt=sse` 流式：`data:` 帧数 = 桩的 `-chunks`、末帧
//     带 `finishReason` 与累计 usageMetadata（用量只在流末出现一次）；
//  3. `:countTokens`：确定性 `totalTokens`、零 usageMetadata、**零 usage 行**（不计费）；
//  4. 鉴权面：`X-Goog-Api-Key`（gemini 官方头）与 `Authorization: Bearer` 等价可达；
//  5. 失败面：桩的注入（-fail400）必须按**客户端协议**给 google 信封（S4a），且
//     `:countTokens` 的上游原文**字节级透传**（S1 的 sink 契约）。
//
// 边界（tools/e2e/AGENTS.md）：本文件只是场景——资源/进程/端口/库建删全归 harness，
// 场景只写配置、发请求、查库。
package e2e

import (
	"bytes"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

// gemini 场景常量：模型名/两组上游 key（干净 + 注入 400）/流式帧数。
const (
	gpModel  = "gemini-2.5-pro"
	gpKeyOK  = "sk-gemini-ok"
	gpKey400 = "sk-gemini-400"
	gpChunks = 2
)

// gpConfigTOML 单实例配置（键集与 routing_e2e_test.go 的 rtConfigTOML 同构——未知键
// 会 fail-fast，禁私自加键）：usage flush 300ms + billing 300ms 让「一行 usage_logs
// 已落库」可以靠有界轮询收敛，不需要 sleep。
func gpConfigTOML(in gatewayInputs) string {
	return fmt.Sprintf(`server = { addr = "%s", read_header_timeout = "10s", max_header_bytes = 1048576 }
log = { level = "warn", output = "stdout" }
auth = { jwt_secret = "%s" }
db = { dsn = "%s", max_conns = 10 }
redis = { addr = "%s", db = %d }
proxy = { max_body_size = 4194304, max_inflight = 50000, upstream_timeout = "120s", upstream_stream_timeout = "30m", failover_attempts = 3, usage_capture = true }
upstream = { max_idle_conns = 64, max_idle_conns_per_host = 16, idle_conn_timeout = "90s", dial_timeout = "10s", force_http2 = false }
scheduler = { default_max_concurrency = 8, sync_interval = "3s" }
usage = { batch_size = 500, flush_interval = "300ms", log_retention_days = 2, quota_flush_interval = "5s" }
billing = { enabled = true, flush_interval = "300ms", balance_refresh_interval = "500ms" }
`, in.Addr, jwtSecret, in.DSN, in.RedisAddr, in.RedisDB)
}

// gpPost 发一条 `/v1beta` 请求。鉴权头显式给出（`X-Goog-Api-Key` 是 gemini 官方写法，
// 由 `normalizeGeminiAuth` 归一成本仓的 Authorization；这里正是要证明两种写法等价）。
func gpPost(t *testing.T, env *e2eEnv, path, keyHeader, key, body string) (int, string) {
	t.Helper()
	req, err := http.NewRequest(http.MethodPost, env.aiURL(path), strings.NewReader(body))
	require.NoError(t, err)
	req.Header.Set(keyHeader, key)
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	defer resp.Body.Close()
	buf := new(bytes.Buffer)
	_, _ = buf.ReadFrom(resp.Body)
	return resp.StatusCode, buf.String()
}

// gpSSEData 取出 `data:` 行的载荷（gemini 流式帧是裸 JSON 对象，没有 event: 行）。
func gpSSEData(body string) []string {
	var out []string
	for _, line := range strings.Split(body, "\n") {
		if v, ok := strings.CutPrefix(line, "data: "); ok {
			out = append(out, v)
		}
	}
	return out
}

// gpUsageRows 该用户的 gemini 面 usage_logs 行数（计费明细唯一落点）。
func gpUsageRows(t *testing.T, env *e2eEnv, userID int64) int64 {
	t.Helper()
	n, err := env.dbInt(`SELECT count(*) FROM usage_logs WHERE user_id=$1 AND format='gemini'`, userID)
	require.NoError(t, err)
	return n
}

// gpWaitUsageRows 有界轮询等到该用户的 gemini usage 行数达到 want（usage flusher
// 300ms 一跳；禁 sleep）。
func gpWaitUsageRows(t *testing.T, env *e2eEnv, userID, want int64) {
	t.Helper()
	pollUntil(t, fmt.Sprintf("gemini usage_logs 行数收敛到 %d", want), func() (bool, string) {
		got := gpUsageRows(t, env, userID)
		return got >= want, fmt.Sprintf("usage_logs=%d want>=%d", got, want)
	})
}

// TestGeminiNativePassthroughE2E gemini 客户端面的端到端（直通车道 + countTokens +
// 鉴权面 + 注入失败面）。
func TestGeminiNativePassthroughE2E(t *testing.T) {
	run := newE2ERun(t, e2eRunOptions{})
	up := run.fakeUpstream(t, upstreamSpec{
		Name:  "gemini-fakeupstream",
		Flags: []string{"-chunks", fmt.Sprint(gpChunks), "-latency", "1ms", "-fail400", gpKey400},
	})
	gw := run.gateway(t, gatewaySpec{Name: "gemini-main", Config: gpConfigTOML})
	env := run.env(gw)

	// --- seed：定价 → 模板 → 两组账号 → 两组用户/key ---
	putPrice(t, env, gpModel, map[string]any{"input_per_m": 100.0, "output_per_m": 200.0})
	tpl := env.create("/templates", map[string]any{
		"name": "gemini-tpl", "base_url": "http://" + up.Addr,
		"supported_formats": []string{"gemini"},
		"models":            []string{gpModel},
	})
	gOK := env.create("/groups", map[string]any{"name": "gemini-ok"})
	gBad := env.create("/groups", map[string]any{"name": "gemini-inject-400"})
	env.create("/accounts", map[string]any{
		"name": "gemini-acc-ok", "template_id": tpl, "upstream_key": gpKeyOK,
		"group_ids": []int64{gOK},
	})
	env.create("/accounts", map[string]any{
		"name": "gemini-acc-400", "template_id": tpl, "upstream_key": gpKey400,
		"group_ids": []int64{gBad},
	})
	uOK := createUser(t, env, "gemini-ok@example.com", 20.0)
	_, keyOK := userKey(t, env, uOK, gOK)
	uBad := createUser(t, env, "gemini-400@example.com", 20.0)
	_, keyBad := userKey(t, env, uBad, gBad)
	waitSnapshot(t, env)

	genPath := "/v1beta/models/" + gpModel + ":generateContent"
	streamPath := "/v1beta/models/" + gpModel + ":streamGenerateContent?alt=sse"
	ctPath := "/v1beta/models/" + gpModel + ":countTokens"
	const genBody = `{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}`
	const ctBody = `{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}`

	// --- ① 非流式直通（Authorization: Bearer 鉴权） ---
	code, body := gpPost(t, env, genPath, "Authorization", "Bearer "+keyOK, genBody)
	require.Equal(t, http.StatusOK, code, "generateContent 必须 200：%s", body)
	require.Equal(t, "x", gjson.Get(body, "candidates.0.content.parts.0.text").String(),
		"上游字节原样（不重新序列化/不改写）：%s", body)
	require.Equal(t, "STOP", gjson.Get(body, "candidates.0.finishReason").String(), body)
	require.Equal(t, int64(30), gjson.Get(body, "usageMetadata.totalTokenCount").Int(), body)
	require.Equal(t, gpModel, gjson.Get(body, "modelVersion").String(), body)

	// --- ② `X-Goog-Api-Key` 鉴权面（A10：gemini 官方头与 Bearer 等价） ---
	code, body = gpPost(t, env, genPath, "X-Goog-Api-Key", keyOK, genBody)
	require.Equal(t, http.StatusOK, code, "X-Goog-Api-Key 必须被接受：%s", body)
	require.Equal(t, "x", gjson.Get(body, "candidates.0.content.parts.0.text").String(), body)

	// --- ③ 流式直通：帧数 = 桩 `-chunks`，终态（finishReason + usage）只出一次 ---
	code, body = gpPost(t, env, streamPath, "Authorization", "Bearer "+keyOK, genBody)
	require.Equal(t, http.StatusOK, code, "streamGenerateContent 必须 200：%s", body)
	frames := gpSSEData(body)
	require.Len(t, frames, gpChunks, "帧数必须等于桩的 -chunks：%s", body)
	finishCount := 0
	for _, frame := range frames {
		require.True(t, gjson.Valid(frame), "每帧是完整 GenerateContentResponse：%s", frame)
		if gjson.Get(frame, "candidates.0.finishReason").Exists() {
			finishCount++
		}
	}
	require.Equal(t, 1, finishCount, "finishReason 只在末帧出现一次：%s", body)
	last := frames[len(frames)-1]
	require.Equal(t, "STOP", gjson.Get(last, "candidates.0.finishReason").String(), last)
	require.Equal(t, int64(30), gjson.Get(last, "usageMetadata.totalTokenCount").Int(),
		"累计用量只在流末出现一次：%s", last)

	// --- ④ 计费面：① ② ③ 三次真实上游调用各落一行 usage_logs（gemini 格式） ---
	gpWaitUsageRows(t, env, uOK, 3)
	require.Equal(t, int64(3), gpUsageRows(t, env, uOK), "三次成功调用三行（不多不少）：%s", body)

	// --- ⑤ `:countTokens`：确定性 totalTokens、无 usageMetadata、**零 usage 行** ---
	code, ctBody1 := gpPost(t, env, ctPath, "X-Goog-Api-Key", keyOK, ctBody)
	require.Equal(t, http.StatusOK, code, "countTokens 必须 200：%s", ctBody1)
	require.Positive(t, gjson.Get(ctBody1, "totalTokens").Int(), "totalTokens 必须出现：%s", ctBody1)
	require.False(t, gjson.Get(ctBody1, "usageMetadata").Exists(), "countTokens 无 usageMetadata：%s", ctBody1)
	code, ctBody2 := gpPost(t, env, ctPath, "Authorization", "Bearer "+keyOK, ctBody)
	require.Equal(t, http.StatusOK, code, ctBody2)
	require.Equal(t, ctBody1, ctBody2, "确定性：同一请求体同一答案（两种鉴权头等价）")

	// 零 usage 行的**证明方式**（不是 sleep）：同一 user 的分片队列 FIFO，所以只要
	// 「countTokens 之后发的那次计费调用」的行已经落库，countTokens 若曾排队也必然
	// 早已落库——此时总数仍是 4（而不是 5/6）就说明它一行都没写。
	code, body = gpPost(t, env, genPath, "Authorization", "Bearer "+keyOK, genBody)
	require.Equal(t, http.StatusOK, code, body)
	gpWaitUsageRows(t, env, uOK, 4)
	require.Equal(t, int64(4), gpUsageRows(t, env, uOK),
		"countTokens 不计费、不落 usage_logs（生产语义：并发已由单测 p.rec.Pending()==0 钉住）")

	// --- ⑥ 注入失败面：桩回 google 信封（S4a），网关按客户端协议归一 ---
	code, body = gpPost(t, env, genPath, "Authorization", "Bearer "+keyBad, genBody)
	require.Equal(t, http.StatusBadRequest, code, "注入 400 必须原状态回给客户端：%s", body)
	require.Equal(t, int64(400), gjson.Get(body, "error.code").Int(), "google 信封 code：%s", body)
	require.Equal(t, "INVALID_ARGUMENT", gjson.Get(body, "error.status").String(), "google 状态词：%s", body)
	require.False(t, gjson.Get(body, "error.type").Exists(), "gemini 面不得回 OpenAI 形状：%s", body)

	// `:countTokens` 的 4xx 是**字节级透传**（客户端拿到的是真实 google 错误体，
	// spec gemini-native-passthrough §5.3.4；S1 之后仍由 countTokens 自己的 sink 承担）。
	code, body = gpPost(t, env, ctPath, "X-Goog-Api-Key", keyBad, ctBody)
	require.Equal(t, http.StatusBadRequest, code, "countTokens 注入 400：%s", body)
	require.Contains(t, body, "injected 400", "上游错误体原样透传（网关不改写）：%s", body)
	require.Equal(t, "INVALID_ARGUMENT", gjson.Get(body, "error.status").String(), body)

	// --- ⑦ 失败面不计费：注入 400 的用户零 usage 行 ---
	require.Zero(t, gpUsageRows(t, env, uBad), "4xx 失败行不进 usage_logs（错误审计归 err_logs）")
}
