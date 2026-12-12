// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package proxy

import (
	"net/http"

	"github.com/go-chi/chi/v5"

	"github.com/is7qin/c3api/internal/domain"
)

// AIRouter 挂载 AI 端点（规格 §6.1/§9）：路径决定请求格式，全部走通用转发
// 骨架 handleFormat（UpstreamCaller 注册表分发）；resp-ws 与 HTTP
// responses 同路径（真实客户端无 /ws 后缀）——/v1/responses 带 upgrade 头
// → 按 resp-ws 处理，走专用编排 HandleResponsesWS（caller_responses_ws.go）。
func AIRouter(p *Proxy) http.Handler {
	r := chi.NewRouter()
	r.Post("/v1/chat/completions", func(w http.ResponseWriter, req *http.Request) {
		p.handleFormat(domain.FormatOpenAIChat, w, req)
	})
	r.Post("/v1/responses", func(w http.ResponseWriter, req *http.Request) {
		if isWebSocketUpgrade(req) {
			p.HandleResponsesWS(w, req)
			return
		}
		p.handleFormat(domain.FormatOpenAIResponses, w, req)
	})
	// WS 升级请求是 GET（RFC 6455），HTTP responses 是 POST——GET 路由只放行
	// upgrade，普通 GET 保持 405（API 语义不变）。
	r.Get("/v1/responses", func(w http.ResponseWriter, req *http.Request) {
		if !isWebSocketUpgrade(req) {
			writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"error": map[string]any{"message": "method not allowed"}})
			return
		}
		p.HandleResponsesWS(w, req)
	})
	// Gemini 原生协议客户端面（spec gemini-client-chat §4.2）：**只**注册两个带
	// `:action` 后缀的具体路径。裸 `/v1beta/models/{model}` 实测会把 `:countTokens`
	// 吞进 `{model}`（chi v5.3.1）——**动作面**因此绝不能注册裸路径；动作面的 404
	// 交给 AIHandler 的 NotFound。发现面（spec gemini-native-passthrough §5.4）是
	// 另外两条 GET（见本函数末尾）：它与动作面不冲突——`/v1beta/models/{model}`
	// 的 GET 与 `…/{model}:generateContent` 的 POST 方法不同、尾段不同。
	r.Post("/v1beta/models/{model}:generateContent", func(w http.ResponseWriter, req *http.Request) {
		p.handleGemini(w, req, false)
	})
	r.Post("/v1beta/models/{model}:streamGenerateContent", func(w http.ResponseWriter, req *http.Request) {
		p.handleGemini(w, req, true)
	})
	// :countTokens（spec gemini-native-passthrough §5.3）：同样必须是带 `:action`
	// 后缀的具体路径；编排不经 handleFormatWith（不注入 model、不转换、不计费），
	// 见 caller_gemini.go 的 handleGeminiCountTokens。
	r.Post("/v1beta/models/{model}:countTokens", p.handleGeminiCountTokens)
	r.Post("/v1/messages", func(w http.ResponseWriter, req *http.Request) {
		p.handleFormat(domain.FormatAnthropic, w, req)
	})
	// 图片生成双端点（§5.1）：同一格式 openai-images，上游子路径由
	// handleFormat 内 imagesCallerFor 按路径区分（generations/edits）。
	r.Post("/v1/images/generations", func(w http.ResponseWriter, req *http.Request) {
		p.handleFormat(domain.FormatOpenAIImages, w, req)
	})
	r.Post("/v1/images/edits", func(w http.ResponseWriter, req *http.Request) {
		p.handleFormat(domain.FormatOpenAIImages, w, req)
	})
	// codex /v1/alpha/search（spec 2026-08-13）：codex CLI web search 独立 unary
	// 端点——透传路由（专用编排 HandleSearch：独立选号 + 四类型分派 + 按次计费
	// 落账，forward_search.go）。
	r.Post("/v1/alpha/search", p.HandleSearch)
	// GET /v1/models（OpenAI 兼容模型列表）：user API key 鉴权；端点冷面——
	// 快照读零 DB（models.go）。
	r.Get("/v1/models", p.HandleModels)
	// Gemini 发现面（spec gemini-native-passthrough §5.4 S2，google `models.list` /
	// `models.get`）：与 `/v1/models` 同一个快照数据源，只是 wire 形状是 google 的
	// `models[]`。**不注册** `models/*` 双段形态（`/v1beta/models/models/x` 落到
	// AIHandler 的 NotFound——资源名带前缀的路径在 google 里等价于单段 id，本仓
	// 不另开一条会歧义的入口）。
	//
	// 注意与动作面的优先级：`GET /v1beta/models/{model}` 会匹配
	// `/v1beta/models/gemini-2.5-pro:countTokens` 这类 GET（`{model}` 吞掉后缀），
	// 但动作面只有 POST——GET 形态不是任何客户端的契约，按单查 404 处理即可。
	r.Get("/v1beta/models", p.HandleGeminiModels)
	r.Get("/v1beta/models/{model}", p.HandleGeminiModel)
	return r
}
