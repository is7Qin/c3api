// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package proxy

import (
	"bytes"
	"encoding/json"
	"net/http"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/pkg/logx"
	"github.com/is7qin/c3api/pkg/sserelay"
)

// gemini 客户端面（spec gemini-client-chat T1，方向 gemini→chat）。
//
// 本文件只负责**客户端面**的三件事，其余一律复用既有唯一编排
// （`handleFormatWith` → `convertedRoute` → `convertedCaller`）：
//  1. 鉴权归一（`normalizeGeminiAuth`）：Gemini 客户端用 `x-goog-api-key`/`?key=`；
//  2. body 预处理（`readGeminiFormatBody`）：URL 模型与动作 + 重复顶层键硬门；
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

// readGeminiFormatBody 校验原体并取 URL 元数据；头部亲和由调用方在校验通过后处理。
// 此处不改写原体，只有选号回退到协议转换时才把 URL 模型写进转换器输入。
func (p *Proxy) readGeminiFormatBody(body []byte, fp formatParams, w http.ResponseWriter) (reqModel string, stream bool, out []byte, ok bool) {
	out, ok = readGeminiBody(body, fp.Model, w)
	return fp.Model, fp.Stream != nil && *fp.Stream, out, ok
}

// readGeminiBody 三个动作共享 URL 模型必填、合法 JSON 和重复顶层键硬门；
// countTokens 直接使用返回的原始字节，不注入也不剥离 model/stream。
func readGeminiBody(body []byte, model string, w http.ResponseWriter) ([]byte, bool) {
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
//   - `?alt=sse`：每个逻辑行带 `data: ` 前缀，帧末一个空行（无事件名）；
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

// newClientStreamOutput 上游 200 后按客户端编码选择保活；只有 Gemini SSE 用空分隔符。
func newClientStreamOutput(w http.ResponseWriter, r *http.Request, gw *geminiFrameWriter, interval time.Duration, opts sserelay.OutputOptions) *sserelay.Output {
	interval = writeClientStreamHeaders(w, r, gw, interval)
	opts.EmptyHeartbeat = gw != nil && !gw.array
	return sserelay.NewOutput(w, interval, opts)
}

// writeClientStreamHeaders 只设置头，不提前提交。非 Gemini 车道传 nil，仍走 SSE。
// 数组不允许保活注释；上游用什么传输不影响客户端编码。
func writeClientStreamHeaders(w http.ResponseWriter, r *http.Request, gw *geminiFrameWriter, interval time.Duration) time.Duration {
	if gw != nil {
		gw.array = !geminiAltSSE(r)
		interval = geminiStreamInterval(interval, gw.array)
		if gw.array {
			w.Header().Set("Content-Type", "application/json")
			return interval
		}
	}
	writeSSEHeaders(w)
	return interval
}

// sserelay 把多个 data 行合成 LF；写回 SSE 时空行也必须有前缀，否则会提前结束事件。
func (g *geminiFrameWriter) sseFrame(obj []byte) []byte {
	const prefix = "data: "
	breaks := bytes.Count(obj, []byte{'\n'})
	out := make([]byte, 0, len(obj)+(breaks+1)*len(prefix)+2)
	out = append(out, prefix...)
	for range breaks {
		end := bytes.IndexByte(obj, '\n') + 1
		out = append(out, obj[:end]...)
		out = append(out, prefix...)
		obj = obj[end:]
	}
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

// closeArrayIfNeeded 只补已打开数组的 `]`，不合成终态帧。原生流干净 EOF 没装
// Terminal；转换流发出终态后又遇读错，relay 会跳过 Terminal。两者都必须把
// 收尾写错交回既有失败出口；其它协议（nil）、SSE、零帧或已闭合时无需补写。
func (g *geminiFrameWriter) closeArrayIfNeeded(out *sserelay.Output) error {
	if g == nil || !g.array || !g.open || g.closed {
		return nil
	}
	if _, err := out.WriteFrame(g.close(nil)); err != nil {
		return err
	}
	return out.DrainFlush()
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
