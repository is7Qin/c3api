// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package proxy

import (
	"encoding/json"
	"net/http"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/tidwall/sjson"

	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/pkg/logx"
	"github.com/is7qin/c3api/pkg/sserelay"
)

// gemini 客户端面（spec gemini-client-chat T1，方向 gemini→chat）。
//
// 本文件只负责**客户端面**的三件事，其余一律复用既有唯一编排
// （`handleFormatWith` → `convertedRoute` → `convertedCaller`）：
//  1. 鉴权归一（`normalizeGeminiAuth`）：Gemini 客户端用 `x-goog-api-key`/`?key=`；
//  2. body 预处理（`readGeminiFormatBody`）：URL 的 `{model}` 注入 + 重复顶层键硬门；
//  3. 响应编码（`geminiFrameWriter`）：`?alt=sse` 的 `data:` 行 vs 无 `alt=sse` 的
//     官方 **JSON 数组**（`[`/`,`/`]`）。
//
// **禁止**在这里新写选号/计费/日志/失败分类（spec §2 非目标）；也**禁止**新增
// `geminiSink`——错误信封走 errors_envelope.go 的格式感知 helper。

// geminiPathPrefix /v1beta 前缀（`?key=` 只在客户端面上接受）。
const geminiPathPrefix = "/v1beta"

// geminiStreamFlags `formatParams.Stream` 的两个只读地址：用**包级常量**取址
// 而不是每请求 `&stream`，避免每请求一次堆逃逸（四格式恒传零值 formatParams，
// 零成本不变）。
var geminiStreamFlags = [2]bool{false, true}

// geminiStreamParam bool → formatParams.Stream 的只读指针。
func geminiStreamParam(stream bool) *bool {
	if stream {
		return &geminiStreamFlags[1]
	}
	return &geminiStreamFlags[0]
}

// geminiAction 日志用动作词（spec §7：gemini 客户端面的日志字段只允许
// gemini_action / gemini_alt_sse / gemini_lane）。
//
// **值域（唯一声明处）**：`generate`（`:generateContent`，原生直通与转换两条
// 车道共用）/ `stream`（`:streamGenerateContent`，同上）/ `countTokens`
// （`:countTokens`，spec gemini-native-passthrough §5.3 S2 的新增值，只在
// `handleGeminiCountTokens` 写）。前两个值由调用点按请求的 URL 动作给出：
// 本函数只映射 stream 布尔；countTokens 是独立端点、不经过这里（用
// geminiActionCountTokens 常量）。
func geminiAction(stream bool) string {
	if stream {
		return "stream"
	}
	return "generate"
}

// geminiActionCountTokens `:countTokens` 的动作词（值域第三值；不经过
// geminiAction——那个函数只映射 stream 布尔，硬塞第三个分支会让两个既有动作的
// 判据与 countTokens 混在一起）。
const geminiActionCountTokens = "countTokens"

// geminiLane 车道标签（spec §5.2）：`native` = 原生直通调用器（caller_gemini.go），
// `converted` = 协议转换调用器（caller_converted.go）。
//
// **格式化逻辑唯一**：两个调用器各调用一次 `geminiLane(...)` 写进自己的 debug
// 日志字段 `gemini_lane`。不引入新 CallerCategory、不在投递期改类别
// （`formatSpecs` 把 FormatGemini 映射到 `converted`，编译期身份零漂移——车道差异
// 只经本字段表达，见 spec §5.2 裁决与 A11）。
func geminiLane(native bool) string {
	if native {
		return "native"
	}
	return "converted"
}

// geminiAltSSE 客户端是否要求 SSE 编码（`?alt=sse`）。缺省 = 官方 JSON 数组。
func geminiAltSSE(r *http.Request) bool {
	return r.URL.Query().Get("alt") == "sse"
}

// normalizeGeminiAuth Gemini 凭据归一（spec §4.3）：`Authorization: Bearer` 缺失
// 时按 `x-goog-api-key` → `x-api-key`（由 `Authenticate` 自己的回退消费，这里只
// 保证不被更弱的来源覆盖）→ `?key=`（**仅** `/v1beta*`）顺序补齐，最终统一成
// `Authorization: Bearer <k>` 交给既有鉴权快照。
//
// **无条件** `Del("X-Goog-Api-Key")`：`pkg/aiclient` 的 `relayDeny` 不含该键，
// 不删则网关 key 随出站头直达上游（凭据泄漏）。改 `internal/auth` 是不可接受的
// 替代方案——那会给 `/v1/chat/completions` 也开 google 头。
func normalizeGeminiAuth(r *http.Request) {
	defer r.Header.Del("X-Goog-Api-Key")
	if h := r.Header.Get("Authorization"); strings.HasPrefix(h, "Bearer ") {
		return
	}
	key := r.Header.Get("X-Goog-Api-Key")
	if key == "" {
		// x-api-key 优先于 ?key=（更显式的来源先赢）；它由 Authenticate 的既有
		// 回退消费，此处只需不被 query 覆盖。
		if r.Header.Get("X-Api-Key") != "" {
			return
		}
		if strings.HasPrefix(r.URL.Path, geminiPathPrefix) {
			key = r.URL.Query().Get("key")
		}
	}
	if key == "" {
		return
	}
	r.Header.Set("Authorization", "Bearer "+key)
}

// handleGemini /v1beta 两个路由的共用入口（`stream` 来自**路由后缀**，不接受
// body 里的同名字段——Gemini 的 stream 在 URL）。
func (p *Proxy) handleGemini(w http.ResponseWriter, r *http.Request, stream bool) {
	normalizeGeminiAuth(r)
	// 日志只加两个字段（spec §7：gemini_action / gemini_alt_sse）；其余沿用 routeLog。
	// 热路径纪律：`DebugEnabled()` 先判，info 档下 `geminiAltSSE` 与两个字段都不构造。
	if p.log.DebugEnabled() {
		p.log.Debug("gemini request",
			logx.String("gemini_action", geminiAction(stream)),
			logx.Bool("gemini_alt_sse", geminiAltSSE(r)))
	}
	p.handleFormatWith(domain.FormatGemini, formatParams{
		Model:  chi.URLParam(r, "model"),
		Stream: geminiStreamParam(stream),
	}, w, r)
}

// readGeminiFormatBody gemini 请求体的读后处理（spec §4.2 第 1–4 步）：
//
//  1. `{model}` 来自 URL：先 `sjson.DeleteBytes` 再 `sjson.SetBytes`（URL 优先、
//     保证单键——`ConvertRequest`/`convertedCaller` 都需要 `body.model`）；
//  2. 重复顶层 `model`/`stream` 硬门与四格式共用（`duplicateTopLevelKey`）：
//     防「URL 看首值 / 上游执行末值」的模型白名单绕过；
//  3. **不跑 `scanKeys`**、不解析 `service_tier` ⇒ `rm.AffinityHash/HasAffinity/
//     hasConv` 恒零：gemini 客户端面无亲和/会话标识（显式声明，禁顺手补扫描）。
func (p *Proxy) readGeminiFormatBody(body []byte, fp formatParams, w http.ResponseWriter) (reqModel string, stream bool, out []byte, ok bool) {
	if fp.Model == "" {
		writeMessageOnlyError(w, domain.FormatGemini, http.StatusBadRequest, "invalid request body: model is required")
		return "", false, nil, false
	}
	if !json.Valid(body) {
		writeMessageOnlyError(w, domain.FormatGemini, http.StatusBadRequest, "invalid request body: invalid JSON")
		return "", false, nil, false
	}
	if k := duplicateTopLevelKey(body, sensitiveBodyKeys); k != "" {
		writeMessageOnlyError(w, domain.FormatGemini, http.StatusBadRequest, "invalid request body: duplicate "+k+" key")
		return "", false, nil, false
	}
	stripped, err := sjson.DeleteBytes(body, "model")
	if err != nil {
		writeMessageOnlyError(w, domain.FormatGemini, http.StatusBadRequest, "invalid request body: "+err.Error())
		return "", false, nil, false
	}
	injected, err := sjson.SetBytes(stripped, "model", fp.Model)
	if err != nil {
		writeMessageOnlyError(w, domain.FormatGemini, http.StatusBadRequest, "invalid request body: "+err.Error())
		return "", false, nil, false
	}
	return fp.Model, fp.Stream != nil && *fp.Stream, injected, true
}

// readGeminiCountTokensBody `:countTokens` 的读后处理（spec
// gemini-native-passthrough §5.3.2）：URL 的 `{model}` 必填、body 只做
// **JSON 合法性与重复顶层键硬门**，**不注入 model**。
//
// 与 `readGeminiFormatBody` 的唯一差别就是"不注入"：`CountTokensRequest` 没有
// `model` 字段（模型在 URL 里），注入会往上游发一个它不认识的顶层键，且出网体的
// 「除 model 外零改动」不再成立。重复键硬门仍然保留——`model`/`stream` 重复会
// 让「网关看到的」与「上游执行的」分叉，虽然本端点不消费它们（防御一致性，
// 判据与四条转发面同一份 `duplicateTopLevelKey`）。
func readGeminiCountTokensBody(body []byte, model string, w http.ResponseWriter) ([]byte, bool) {
	if model == "" {
		writeMessageOnlyError(w, domain.FormatGemini, http.StatusBadRequest, "invalid request body: model is required")
		return nil, false
	}
	if !json.Valid(body) {
		writeMessageOnlyError(w, domain.FormatGemini, http.StatusBadRequest, "invalid request body: invalid JSON")
		return nil, false
	}
	if k := duplicateTopLevelKey(body, sensitiveBodyKeys); k != "" {
		writeMessageOnlyError(w, domain.FormatGemini, http.StatusBadRequest, "invalid request body: duplicate "+k+" key")
		return nil, false
	}
	return body, true
}

// geminiStreamInterval 通用保活间隔的 gemini 决议：JSON 数组模式下必须为 0
// （`: keepalive` 注释帧会破坏 JSON，spec §5.4），SSE 模式沿用既有间隔。
func geminiStreamInterval(interval time.Duration, array bool) time.Duration {
	if array {
		return 0
	}
	return interval
}

// geminiFrameWriter gemini 客户端帧的**唯一**编码点（spec §5.4）：
//
//   - `?alt=sse`：每帧一行 `data: <json>` + 空行（不加 `event:` 行——Gemini 的
//     流没有事件名）；
//   - 缺省（官方 JSON 数组模式）：首帧前 `[`、帧间 `,`、末尾 `]`，**无** `: keepalive`
//     注释帧（会破坏 JSON），Content-Type 由调用方设 `application/json`。
//
// 分隔符状态由本实例持有（StreamMapper 的 `started` 未导出，且 gemini 不需要
// started 语义）；mapper 只产裸 JSON 对象，编码全在这里——两处各写一份分隔符
// 必然漂移。
type geminiFrameWriter struct {
	array bool // JSON 数组模式（无 ?alt=sse）
	open  bool // 数组已写出 `[`
	// closed 数组的 `]` 已写出（`close` 与 `errFrame` 都置位）。**幂等位**：
	// 收尾出口不止一个（正常 EOF 的 `sserelay.Config.Terminal`、【P6b】上游在
	// 已发 `data: [DONE]` 后非常规终止时 caller 补的收尾）——没有这一位就可能
	// 写出两个 `]`（`json.Valid=false`），有它则两处都安全可调。
	closed bool
}

// sseFrame `data: <obj>\n\n`（Gemini 的流无 event 名）。
func (g *geminiFrameWriter) sseFrame(obj []byte) []byte {
	out := make([]byte, 0, len(obj)+8)
	out = append(out, "data: "...)
	out = append(out, obj...)
	return append(out, '\n', '\n')
}

// frame 增量帧（mapper 的非终止产出）。
func (g *geminiFrameWriter) frame(obj []byte) []byte {
	if !g.array {
		return g.sseFrame(obj)
	}
	out := make([]byte, 0, len(obj)+2)
	if !g.open {
		out = append(out, '[')
		g.open = true
	} else {
		out = append(out, ',')
	}
	return append(out, obj...)
}

// close 终止帧（`obj` 可为 nil：mapper 已在 `[DONE]` 出过终止帧时 `Finish()`
// 返回 nil，此时数组仍必须闭合）。**幂等**：`]` 写过一次后再调用返回 nil。
func (g *geminiFrameWriter) close(obj []byte) []byte {
	if g.closed {
		return nil
	}
	if !g.array {
		if len(obj) == 0 {
			return nil
		}
		return g.sseFrame(obj)
	}
	g.closed = true
	out := make([]byte, 0, len(obj)+2)
	if !g.open {
		out = append(out, '[')
		g.open = true
	} else if len(obj) > 0 {
		out = append(out, ',')
	}
	out = append(out, obj...)
	return append(out, ']')
}

// closeArrayIfNeeded 已提交的数组流若还差收尾 `]` 就补写一次并 flush。
//
// 只服务**异常收尾**：【P6b】上游发了 `data: [DONE]`（`mapper.Done()` 已 true）
// 之后连接非常规终止（RST/截断/挂到 `UpstreamStreamTimeout`）⇒
// `sserelay.Relay` 内部 `err != nil`，而它的终止帧调用是 `if err == nil &&
// cfg.Terminal != nil`，于是 `Terminal`（→ `gw.close`）被跳过；caller 又把该读错
// 当「已见终态」吞掉 ⇒ 体成 `[{…},{…}` 无 `]` 却以 200 下发。这里补上。
//
// 不会二次写：`close` 由 `closed` 位保证幂等，且本函数只写 `]`（`obj` 恒 nil），
// 不产终止帧内容——终态内容已由 `[DONE]` 那帧交付。
func (g *geminiFrameWriter) closeArrayIfNeeded(out *sserelay.Output) bool {
	if !g.array || g.closed || !g.open || out.WriteFailed() {
		return false
	}
	b := g.close(nil)
	if len(b) == 0 {
		return false
	}
	if _, err := out.WriteFrame(b); err != nil {
		return false
	}
	_ = out.DrainFlush()
	return true
}

// errFrame 已提交流的错误帧：**经本实例编码**（spec §5.4「写出层唯一」）。
//
//   - `?alt=sse`：`data: <信封>\n\n`（**无** `event:` 行）；
//   - JSON 数组模式：`[`/`,` 分隔 + `]` **在本方法内闭合**。闭合必须在这里做：
//     `sserelay.Config.Terminal` 只在**无错误**收尾时调用（`err != nil` 的出口
//     在 caller 里直接 return），所以数组模式下没有别的收尾点——漏了就是
//     `[{"candidates":…}data: {…}` 这种既没闭合又混编码的坏体（P6 评审 #1）。
//
// 不给 `buildErrorFrame` 加 gemini 分支：那个函数的 `event: error` 形态被
// `client_error_frame_test.go` 钉住（其他客户端协议依赖它）。
func (g *geminiFrameWriter) errFrame(obj []byte) []byte {
	if g.closed {
		// 收尾已发生（正常终止帧或补写的 `]`）：客户端已拿到合法 JSON，再追加
		// 任何字节都会破坏它。
		return nil
	}
	if !g.array {
		return g.sseFrame(obj)
	}
	g.closed = true
	out := g.frame(obj)
	g.open = false
	return append(out, ']')
}

// geminiErrorPayload google 错误信封的**裸** JSON（不含任何传输编码）。
func geminiErrorPayload(msg string, status int) []byte {
	payload, err := json.Marshal(map[string]any{"error": map[string]any{
		"code": status, "message": msg, "status": geminiStatus(status),
	}})
	if err != nil {
		return nil
	}
	return payload
}

// geminiErrorStatus 流内错误的 google `code`：上游给过 4xx/5xx 就原样用；
// 传输层中断（`statusOf` 返回 0）按 D7 **归一**——超时类 504、其余 502。
//
// **不允许 code:0**：google 客户端按 `code` 分类错误，0 既不是成功也没有词表
// 项（`geminiStatus(0)` 会退化成 UNKNOWN，客户端只能显示一个无意义的码）。
func geminiErrorStatus(f streamFailure) int {
	if f.Status >= http.StatusBadRequest {
		return f.Status
	}
	return geminiTransportStatus(f.ET == domain.ErrTimeout)
}

// geminiTransportStatus 传输层中断的 google `code` **唯一**归一表（B-M1）：
// 超时类 504、其余 502。两个调用点共用它——流内错误（`geminiErrorStatus`，事实
// 由 `streamFailure.ET` 提供）与 `:countTokens` 的非流出栈（事实由
// `errors.Is(err, errGatewayUpstreamTimeout)` 提供）。两处曾经各写一份三元分支，
// 改一处漏一处会让同一个上游中断在两个端点上回不同的码。
func geminiTransportStatus(timeout bool) int {
	if timeout {
		return http.StatusGatewayTimeout
	}
	return http.StatusBadGateway
}

// geminiWriteStreamError 已提交流的 gemini 错误帧**唯一**写出点。
func geminiWriteStreamError(out *sserelay.Output, gw *geminiFrameWriter, msg string, status int) {
	if frame := gw.errFrame(geminiErrorPayload(msg, status)); len(frame) > 0 {
		_ = out.WriteError(frame)
	}
}
