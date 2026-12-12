// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package proxy

import (
	"net/http"

	"github.com/go-chi/chi/v5"

	"github.com/is7qin/c3api/internal/domain"
)

// gemini `models.list` / `models.get`（spec gemini-native-passthrough §5.4 S2）：
// gemini SDK 与服务端的发现面。两个端点与 `/v1/models` 共用同一个数据源
// （`lookupGroupModels`：鉴权快照 → 调度器内存快照 ⇒ **零 DB 零上游**），只是 wire
// 形状不同（google 的 `models[]` 而非 OpenAI 的 `data[]`）。
//
// **不按客户端格式过滤**：gemini 客户端能“用”的模型就是组里可路由的模型集合
// （A8 要求与 `/v1/models` 同一集合）——按请求格式过滤会让 gemini SDK 看不到
// 那些只有转换车道可达的模型，而它其实能通过 `:generateContent` 到达它们。

// geminiSupportedGenerationMethods 每个模型声明的动作（**固定三条** = 本网关真的
// 注册的 gemini 动作：generateContent / streamGenerateContent（T1）+ countTokens
// （S2））。这里不探测“该模型有没有配 xxx 模板”——方法声明是端点能力，不是账号
// 能力（与 google 的模型发现面语义一致：方法列表示“服务端接受该动作”）。
var geminiSupportedGenerationMethods = []string{"generateContent", "streamGenerateContent", "countTokens"}

// geminiModel google Model 的 wire 形状：只保留本网关能保证的字段（discovery 的
// `ListModelsResponse` 没有 required，§4）——name / displayName /
// supportedGenerationMethods。**不造** version / description / inputTokenLimit /
// outputTokenLimit / temperature / topP / topK（没有数据源，编造即假承诺）。
type geminiModel struct {
	Name                       string   `json:"name"`
	DisplayName                string   `json:"displayName"`
	SupportedGenerationMethods []string `json:"supportedGenerationMethods"`
}

// geminiModelOf 模型 id → google wire：`name` 必须带 `models/` 前缀（google 的
// 资源名规则；SDK 会把用户给的 `"gemini-2.5-pro"` 拼成 `models/gemini-2.5-pro`
// 再发请求），`displayName` 用裸 id（人类可读）。
func geminiModelOf(id string) geminiModel {
	return geminiModel{
		Name:        "models/" + id,
		DisplayName: id,
		// 切片是包级只读共享值：`writeJSON` 只序列化不修改，无需逐模型拷贝。
		SupportedGenerationMethods: geminiSupportedGenerationMethods,
	}
}

// HandleGeminiModels GET /v1beta/models：google `models.list`。
//
// 与 `/v1/models` 的差异只有三处（其余共享 `lookupGroupModels`）：
//   - 入站凭据先经 `normalizeGeminiAuth`（`x-goog-api-key` / `?key=` 归一——
//     A10；**无条件**删该头，否则它会随请求流入下游日志/上游）；
//   - 形状是 `{"models":[{name,displayName,supportedGenerationMethods}]}`；
//   - 分页参数 `pageSize`/`pageToken` **忽略**（组模型集合是内存快照，规模有界；
//     返回未截断即合法语义——google 的 nextPageToken 是可选）。
func (p *Proxy) HandleGeminiModels(w http.ResponseWriter, r *http.Request) {
	normalizeGeminiAuth(r)
	_, models, fail := p.lookupGroupModels(r)
	if fail != nil {
		writeGatewayTypeError(w, domain.FormatGemini, fail)
		return
	}
	out := make([]geminiModel, 0, len(models))
	for _, id := range models {
		out = append(out, geminiModelOf(id))
	}
	writeJSON(w, http.StatusOK, map[string]any{"models": out})
}

// HandleGeminiModel GET /v1beta/models/{model}：google `models.get`（单查）。
//
// `{model}` 是**单段**模型 id（不带 `models/` 前缀）：SDK 发 `models/gemini-2.5-pro`
// 时路径是 `/v1beta/models/gemini-2.5-pro`，`models/models/…` 那种双段形态由路由
// 层直接 404（本仓只注册两段路径，不解析多余段）。命中 ⇒ 单对象（不是
// `{"models":[…]}`，google 的 get 返回 Model 本身）；未命中 ⇒ 404 google 信封。
func (p *Proxy) HandleGeminiModel(w http.ResponseWriter, r *http.Request) {
	normalizeGeminiAuth(r)
	_, models, fail := p.lookupGroupModels(r)
	if fail != nil {
		writeGatewayTypeError(w, domain.FormatGemini, fail)
		return
	}
	id := chi.URLParam(r, "model")
	for _, m := range models {
		if m == id {
			writeJSON(w, http.StatusOK, geminiModelOf(m))
			return
		}
	}
	writeGeminiEnvelope(w, http.StatusNotFound, "model not found")
}
