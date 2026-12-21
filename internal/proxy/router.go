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
	// Files is an optional resource, not another inference format.
	if p.filesEnabled() {
		r.Post("/v1/files", p.handleFiles)
		r.Get("/v1/files", p.handleFiles)
		r.Get("/v1/files/{file_id}", p.handleFiles)
		r.Delete("/v1/files/{file_id}", p.handleFiles)
		r.Get("/v1/files/{file_id}/content", p.handleFiles)
	}
	// Gemini 发现面（spec gemini-native-passthrough §5.4 S2，google `models.list` /
	// `models.get`）：与 `/v1/models` 同一个快照数据源，只是 wire 形状是 google 的
	// `models[]`。**不注册** `models/*` 双段形态（`/v1beta/models/models/x` 落到本
	// 函数末尾的 `/v1beta/*` 通配 404——资源名带前缀的路径在 google 里等价于单段
	// id，本仓不另开一条会歧义的入口）。
	//
	// 注意与动作面的优先级：`GET /v1beta/models/{model}` 会匹配
	// `/v1beta/models/gemini-2.5-pro:countTokens` 这类 GET（`{model}` 吞掉后缀），
	// 但动作面只有 POST——GET 形态不是任何客户端的契约，按单查 404 处理即可。
	r.Get("/v1beta/models", p.HandleGeminiModels)
	r.Get("/v1beta/models/{model}", p.HandleGeminiModel)
	// 未注册路径的 404（spec `backlog-behavior-fixes` F4）：`/v1beta/*` 是 google
	// 客户端面，未注册动作（`:predict` / `:embedContent`）、未注册形态（双段
	// `models/x/y`）**与方法不符的形态**都必须回 **google 信封**，否则 google SDK
	// 拿到的是 `text/plain`（或空体）——它按 `error.code`/`error.status` 解析，
	// 失败后只能报「unmarshal」这种与真实原因无关的错。
	//
	// **为什么是整个面（含方法不符）一律 404，而不是「404 + 405 混用」**
	// （B 裁 I1 的裁决，实测见 `TestGeminiV1BetaUnknownPathIsGoogleEnvelope`）：
	//   - `GET /v1beta/models/{model}` 的 `{model}` 是单段通配，会吞掉 POST 的整段
	//     `gemini-2.5-pro:predict` ⇒ chi 认为「路径匹配、方法不符」，本来会走
	//     MethodNotAllowedHandler（**405 + 空体**，chi 的默认形态），`NotFound` 轮不到；
	//   - 这条 `Handle` 通配对**任意方法**生效，于是 `PUT …:generateContent` /
	//     `PUT /v1beta/models/{model}` / `DELETE /v1beta/models` 也落到这里，
	//     拿到 404 + google 信封（BASE 是 405 + 空体 ⇒ **可观测的行为变更**，
	//     A8 逐条钉住）；
	//   - 「方法不符」在 google 客户端眼里没有独立语义：动作面的路径存在性本来就
	//     由方法决定（`POST …:generateContent`），同路径的 `PUT` 没有任何契约；
	//     405 既不在 google 的错误码词汇里，空体又要客户端先按 wire 判状态码再
	//     放弃解析——统一成它能解析的 404 信封才是可诊断的答案。
	//
	// 这条通配是「`/v1beta` 面 404 体形状」的**唯一**承载点（`r.NotFound` 里不再有
	// gemini 分支：它被本通配完全遮蔽 ⇒ 死代码，B 裁已删；别再加回来）。若将来为
	// 别的目的收窄/删除本通配，**必须同批复核**这条契约与 A8 用例——那时上层
	// `MethodNotAllowedHandler` 会重新暴露 405 + 空体。
	//
	// 非 gemini 前缀不注册 `NotFound` ⇒ chi 默认 `http.NotFound`（openai/anthropic
	// 的 404 形状契约不变；A8 的 `/v1/nope` 对照组钉住）。
	//
	// 可达性前提：`internal/server` 用 `r.Handle("/v1beta/*", opts.AIHandler)` 静态
	// 前缀挂载（不是 `Mount`），未匹配路径会带着**完整**路径进本 mux。
	r.Handle("/v1beta/*", http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		writeGeminiEnvelope(w, http.StatusNotFound, "unsupported gemini action or path")
	}))
	return r
}
