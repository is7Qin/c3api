// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package probe

// 本文件承载 account-probe-content 新增的两类探测格式（openai-images 的
// generations/edits、openai-search）与安全投影（output_preview/image_previews）。
// 安全边界（spec §4/§6）：只有 HTTP 200 且成功判定通过的上游响应才进入抽取；
// 错误路径的原始 JSON/SSE/envelope、URL、ID、凭据绝不进入结果。成功文本是
// best-effort 脱敏的模型可见输出，**不是 formal secret boundary**，绝不写日志。

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/textproto"
	"net/url"
	"regexp"
	"strings"
	"sync/atomic"
	"time"

	"github.com/tidwall/gjson"

	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/internal/sdkbridge"
)

// ---- 请求载荷（固定字段形状；response_format 仅 dall-e-* 携带） ----
//
// model 恒为映射后的 spec.UpstreamModel 原值；response_format 按该模型判定
// （gpt-image 系不接受该参数，部分上游返回 HTTP 400 Unknown parameter）。

type imagesProbePayload struct {
	Model          string `json:"model"`
	Prompt         string `json:"prompt"`
	ResponseFormat string `json:"response_format,omitempty"`
}

// probeImageResponseFormat 仅对接受该参数的模型返回 b64_json：
// dall-e-* 默认返回 url，探测需要 b64；gpt-image-* / chatgpt-image-* 不接受
// response_format（部分上游返回 HTTP 400 Unknown parameter），恒返回 b64_json；
// 其它/未知模型不发可选参数（沿用上游默认，探测成功不依赖 b64 响应）。
//
// 入参是映射后的 spec.UpstreamModel（实际发往上游的 wire 模型）；先 trim+lower
// 归一仅用于判定，不改写 wire 上的 model 原值。
func probeImageResponseFormat(model string) string {
	if strings.HasPrefix(strings.ToLower(strings.TrimSpace(model)), "dall-e-") {
		return "b64_json"
	}
	return ""
}

func imagesGenerationsPayload(model, prompt string) []byte {
	payload := imagesProbePayload{Model: model, Prompt: prompt}
	if responseFormat := probeImageResponseFormat(model); responseFormat != "" {
		payload.ResponseFormat = responseFormat
	}
	b, _ := json.Marshal(payload)
	return b
}

// imagesEditsMultipart 组静态族 edits 的 multipart：字段表
// model/prompt/[response_format]/image + 图片 Content-Type；response_format 仅
// dall-e-* 携带（gpt-image 系不接受该参数，部分上游返回 HTTP 400 Unknown
// parameter）。model 为映射后的 spec.UpstreamModel 原值。不内置任何测试图片；
// 图片只来自调用方 image_url。
func imagesEditsMultipart(model, prompt, imageMIME string, image []byte) ([]byte, string, error) {
	if !domain.ValidProbeImageMIME(imageMIME) {
		return nil, "", errors.New("probe: invalid image MIME")
	}
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	if err := mw.WriteField("model", model); err != nil {
		return nil, "", err
	}
	if err := mw.WriteField("prompt", prompt); err != nil {
		return nil, "", err
	}
	if responseFormat := probeImageResponseFormat(model); responseFormat != "" {
		if err := mw.WriteField("response_format", responseFormat); err != nil {
			return nil, "", err
		}
	}
	header := make(textproto.MIMEHeader)
	header.Set("Content-Disposition", `form-data; name="image"; filename="image"`)
	header.Set("Content-Type", imageMIME)
	part, err := mw.CreatePart(header)
	if err != nil {
		return nil, "", err
	}
	if _, err := part.Write(image); err != nil {
		return nil, "", err
	}
	if err := mw.Close(); err != nil {
		return nil, "", err
	}
	return buf.Bytes(), mw.FormDataContentType(), nil
}

// searchProbePayloadBody 是 codex CLI 形态的 search 请求体（字段形状固定：
// id/model/input/commands/settings/max_output_tokens）。
type searchProbePayloadBody struct {
	ID              string             `json:"id"`
	Model           string             `json:"model"`
	Input           []searchProbeInput `json:"input"`
	Commands        []struct{}         `json:"commands"`
	Settings        struct{}           `json:"settings"`
	MaxOutputTokens int                `json:"max_output_tokens"`
}

type searchProbeInput struct {
	Type    string             `json:"type"`
	Request searchProbeRequest `json:"request"`
}

type searchProbeRequest struct {
	Queries []string `json:"queries"`
}

func searchProbePayload(model, query string) []byte {
	b, _ := json.Marshal(searchProbePayloadBody{
		ID:    searchProbeID(),
		Model: model,
		Input: []searchProbeInput{{
			Type:    "web_search_call",
			Request: searchProbeRequest{Queries: []string{query}},
		}},
		Commands:        []struct{}{},
		MaxOutputTokens: 256,
	})
	return b
}

// ---- search correlation id（启动 seed XOR 单调 counter） ----

// probeIDSeed 在进程启动时生成一次（8 字节 crypto/rand；失败回退纳秒时间
// 戳）。probeIDCounter 单调递增；两者 XOR 后固定输出 16 hex，保证同进程内
// 并发/重复探测不会共用 correlation id。
var (
	probeIDSeed    = newProbeIDSeed()
	probeIDCounter atomic.Uint64
)

func newProbeIDSeed() uint64 {
	return newProbeIDSeedFrom(rand.Reader)
}

// newProbeIDSeedFrom 是 seed 的测试 seam：读取失败回退纳秒时间戳。
func newProbeIDSeedFrom(r io.Reader) uint64 {
	var b [8]byte
	if _, err := io.ReadFull(r, b[:]); err != nil {
		return uint64(time.Now().UnixNano())
	}
	return binary.LittleEndian.Uint64(b[:])
}

func searchProbeID() string {
	return fmt.Sprintf("probe_%016x", probeIDSeed^probeIDCounter.Add(1))
}

// ---- 静态 key 族：images generations/edits ----

func (p *Prober) probeStaticImages(ctx context.Context, spec domain.ProbeSpec) (domain.ProbeResult, domain.ProbeRawBody) {
	if p == nil || p.factory == nil {
		return domain.ProbeResult{Error: domain.ProbeErrorRequestFailed}, domain.ProbeRawBody{}
	}
	key := domain.UpstreamPathImagesGen
	if spec.ImageMode == domain.ProbeImageModeEdits {
		key = domain.UpstreamPathImagesEdits
	}
	path := domain.ResolveUpstreamPath(spec.CredentialType, spec.Upstream, key, domain.UpstreamDefaultTail(key))
	// 新 images 格式：只有 200 允许 2 MiB+1（溢出探测），其他 2xx 恰好 2 MiB。
	hc, err := p.guardedHTTPClient200Only(spec)
	if err != nil {
		return domain.ProbeResult{Error: domain.ProbeErrorRequestFailed}, domain.ProbeRawBody{}
	}

	payload := imagesGenerationsPayload(spec.UpstreamModel, spec.Input)
	contentType := ""
	if spec.ImageMode == domain.ProbeImageModeEdits {
		image, imageMIME, fetchErr := p.fetchProbeImage(ctx, spec)
		if fetchErr != "" {
			return domain.ProbeResult{Error: fetchErr}, domain.ProbeRawBody{}
		}
		var buildErr error
		payload, contentType, buildErr = imagesEditsMultipart(spec.UpstreamModel, spec.Input, imageMIME, image)
		if buildErr != nil {
			return domain.ProbeResult{Error: domain.ProbeErrorRequestFailed}, domain.ProbeRawBody{}
		}
	}

	// request_patch（spec §7.3）：key 已按 ImageMode 选好（与 URL 路径同源）；
	// generations 的 JSON 合成体照常 patch，edits 的 multipart 体在唯一执行器里
	// 按非 JSON 结构性跳过（只注入头、不触回调）。
	payload = p.applyBodyPatch(spec, key, payload)
	decorate := probeHeaderDecorator(spec, key)
	resp, callErr := p.factory.ImagesRaw(ctx, spec.TemplateID, spec.BaseURL, path, spec.Credential, contentType, payload, nil, hc, decorate)
	return imagesRawResult(ctx, resp, callErr)
}

// imagesRawResult 统一 images 静态族响应处理：200 成功 = JSON 深度守卫 +
// data 为非空数组且首元素是对象；预览只取 b64_json。
//
// 第二个返回值是原文（readLimitedBody 的既有结果）。图片响应体是二进制/大 JSON，
// 按 base64 交给调用方（不是「响应本身是 b64」——decoding 由呈现层做）。
func imagesRawResult(ctx context.Context, resp *http.Response, callErr error) (domain.ProbeResult, domain.ProbeRawBody) {
	if callErr != nil {
		return domain.ProbeResult{Error: classifyTransportError(callErr)}, domain.ProbeRawBody{}
	}
	res := domain.ProbeResult{StatusCode: resp.StatusCode}
	bodyLimit := domain.ProbeMaxImageResponseBytes
	if resp.StatusCode != http.StatusOK {
		bodyLimit = domain.ProbeMaxBodyBytes // 非 200 错误体仍严格 2 MiB
	}
	body, overflow, readErr := readLimitedBody(resp.Body, bodyLimit)
	_ = resp.Body.Close() // 恰好一次（body 归本函数）
	if readErr != nil {
		if ctx.Err() != nil {
			return domain.ProbeResult{Error: classifyTransportError(ctx.Err())}, domain.ProbeRawBody{}
		}
		return domain.ProbeResult{Error: classifyTransportError(readErr)}, domain.ProbeRawBody{}
	}
	if overflow {
		res.Error = domain.ProbeErrorImageBodyTooLarge
		return res, domain.ProbeRawBody{}
	}
	raw := rawBody(body, resp.Header.Get("Content-Type"), resp.Header.Get("Content-Encoding"))
	if resp.StatusCode != http.StatusOK {
		res.Error = extractDecl(resp.StatusCode, "", body, resp.Header).ProbeError()
		res.Detail = errorCodeDetail(body)
		return res, raw
	}
	if !validateImages(body) {
		// 抽取为空才看声明：`200 + {"error":{"code":"insufficient_quota"}}` 是
		// 上游声明的失败，不是「无可用输出」。
		if errMsg := extractDecl(resp.StatusCode, "", body, resp.Header).ProbeError(); errMsg != "" {
			res.Error = errMsg
			res.Detail = errorCodeDetail(body)
			return res, raw
		}
		res.Error = domain.ProbeErrorNoUsableOutput
		res.Detail = errorCodeDetail(body)
		return res, raw
	}
	res.Success = true
	res.ImagePreviews = imagePreviews(body)
	return res, raw
}

// ---- 静态 key 族：search ----

func (p *Prober) probeStaticSearch(ctx context.Context, spec domain.ProbeSpec) (domain.ProbeResult, domain.ProbeRawBody) {
	if p == nil || p.factory == nil {
		return domain.ProbeResult{Error: domain.ProbeErrorRequestFailed}, domain.ProbeRawBody{}
	}
	key := domain.UpstreamPathSearch
	path := domain.ResolveUpstreamPath(spec.CredentialType, spec.Upstream, key, domain.UpstreamDefaultTail(key))
	hc, err := p.guardedHTTPClient200Only(spec)
	if err != nil {
		return domain.ProbeResult{Error: domain.ProbeErrorRequestFailed}, domain.ProbeRawBody{}
	}
	// request_patch（spec §7.3）：search 的合成 JSON 体照常应用 body patch；
	// key 与 URL 路径同源（openai-search）。
	payload := p.applyBodyPatch(spec, key, searchProbePayload(spec.UpstreamModel, spec.Input))
	decorate := probeHeaderDecorator(spec, key)
	resp, callErr := p.factory.SearchRaw(ctx, spec.TemplateID, spec.BaseURL, path, spec.Credential,
		payload, nil, hc, decorate)
	return searchRawResult(ctx, resp, callErr)
}

// searchRawResult 统一 search 静态族响应处理：200 成功 = 抽到了非空可展示输出
// （validateSearch 就是 extractSearchPreview != ""，校验面与抽取面同一个元素）。
func searchRawResult(ctx context.Context, resp *http.Response, callErr error) (domain.ProbeResult, domain.ProbeRawBody) {
	if callErr != nil {
		return domain.ProbeResult{Error: classifyTransportError(callErr)}, domain.ProbeRawBody{}
	}
	res := domain.ProbeResult{StatusCode: resp.StatusCode}
	body, overflow, readErr := readLimitedBody(resp.Body, domain.ProbeMaxBodyBytes)
	_ = resp.Body.Close()
	if readErr != nil {
		if ctx.Err() != nil {
			return domain.ProbeResult{Error: classifyTransportError(ctx.Err())}, domain.ProbeRawBody{}
		}
		return domain.ProbeResult{Error: classifyTransportError(readErr)}, domain.ProbeRawBody{}
	}
	if overflow {
		res.Error = domain.ProbeErrorBodyTooLarge
		return res, domain.ProbeRawBody{}
	}
	raw := rawBody(body, resp.Header.Get("Content-Type"), resp.Header.Get("Content-Encoding"))
	if resp.StatusCode != http.StatusOK {
		res.Error = extractDecl(resp.StatusCode, "", body, resp.Header).ProbeError()
		res.Detail = errorCodeDetail(body)
		return res, raw
	}
	if res.OutputPreview = extractSearchPreview(body); res.OutputPreview != "" {
		res.Success = true
		return res, raw
	}
	// preview 先于声明：抽到文本就是成功；抽取为空时才认上游的失败声明。
	if errMsg := extractDecl(resp.StatusCode, "", body, resp.Header).ProbeError(); errMsg != "" {
		res.Error = errMsg
		res.Detail = errorCodeDetail(body)
		return res, raw
	}
	res.Error = domain.ProbeErrorNoUsableOutput
	res.Detail = errorCodeDetail(body)
	return res, raw
}

// ---- codex 族：images / search（one-shot seam） ----

func (p *Prober) probeCodexImages(ctx context.Context, spec domain.ProbeSpec) (domain.ProbeResult, domain.ProbeRawBody) {
	transport, err := p.guardedCodexTransport(spec)
	if err != nil {
		return domain.ProbeResult{Error: domain.ProbeErrorRequestFailed}, domain.ProbeRawBody{}
	}
	params := &domain.ImageGenParams{Model: spec.UpstreamModel, Prompt: spec.Input}
	if spec.ImageMode == domain.ProbeImageModeEdits {
		imageURL := spec.ImageURL
		params.Images = []domain.ImageRef{{ImageURL: &imageURL}}
	}
	status, body, callErr := sdkbridge.GenerateImageOnce(ctx, spec.Credential, spec.CodexAccountID, transport, params)
	return codexFormatResult(ctx, status, body, callErr, true)
}

func (p *Prober) probeCodexSearch(ctx context.Context, spec domain.ProbeSpec) (domain.ProbeResult, domain.ProbeRawBody) {
	transport, err := p.guardedCodexTransport(spec)
	if err != nil {
		return domain.ProbeResult{Error: domain.ProbeErrorRequestFailed}, domain.ProbeRawBody{}
	}
	status, body, callErr := sdkbridge.SearchOnce(ctx, spec.Credential, spec.CodexAccountID, transport,
		searchProbePayload(spec.UpstreamModel, spec.Input))
	return codexFormatResult(ctx, status, body, callErr, false)
}

// codexFormatResult 统一 codex images/search 结论：ctx 取消/到期优先于 body
// 超限与状态分类；ErrBodyTooLarge 按 images 选择 8 MiB/2 MiB 固定文案；其余 err 在 status != 0 时按
// 真实 HTTP 状态分类（201/204/206 → upstream error），status=0 才走传输分类。
//
// 第二个返回值：seam 已把完整 raw body 交给本包（GenerateImageOnce/SearchOnce）
// ⇒ 有响应就带出原文；传输失败 / 溢出上限时为零值。images 原文按 base64 标记
// （二进制可能不是合法 UTF-8），search 按 utf8。
func codexFormatResult(ctx context.Context, status int, body []byte, callErr error, images bool) (domain.ProbeResult, domain.ProbeRawBody) {
	raw := func() domain.ProbeRawBody {
		// one-shot seam 不返回响应头，故只能按声明/字节判定 encoding。
		return rawBody(body, "", "")
	}
	if ctx.Err() != nil {
		return domain.ProbeResult{Error: classifyTransportError(ctx.Err())}, domain.ProbeRawBody{}
	}
	if errors.Is(callErr, sdkbridge.ErrBodyTooLarge) {
		errMsg := domain.ProbeErrorBodyTooLarge
		if images {
			errMsg = domain.ProbeErrorImageBodyTooLarge
		}
		return domain.ProbeResult{StatusCode: status, Error: errMsg}, domain.ProbeRawBody{}
	}
	if callErr != nil {
		// status 200 + err 只可能来自“200 body 不可用”（SDK 解析失败/读取失败）：
		// 固定判 missing usable output，而不是把它当成 upstream error。
		if status == http.StatusOK {
			return domain.ProbeResult{StatusCode: status, Error: domain.ProbeErrorNoUsableOutput}, domain.ProbeRawBody{}
		}
		if status != 0 {
			return domain.ProbeResult{
				StatusCode: status,
				// one-shot seam 拿不到响应头（只回 status/body/err），头判据不适用。
				Error:  extractDecl(status, "", body, nil).ProbeError(),
				Detail: errorCodeDetail(body),
			}, raw()
		}
		return domain.ProbeResult{Error: classifyTransportError(callErr)}, domain.ProbeRawBody{}
	}
	res := domain.ProbeResult{StatusCode: status}
	if status != http.StatusOK {
		res.Error = extractDecl(status, "", body, nil).ProbeError()
		res.Detail = errorCodeDetail(body)
		return res, raw()
	}
	if images {
		if !validateImages(body) {
			// 抽取为空才看声明（同静态族：preview/校验先于声明）。
			if errMsg := extractDecl(status, "", body, nil).ProbeError(); errMsg != "" {
				res.Error = errMsg
				res.Detail = errorCodeDetail(body)
				return res, raw()
			}
			res.Error = domain.ProbeErrorNoUsableOutput
			res.Detail = errorCodeDetail(body)
			return res, raw()
		}
		res.Success = true
		res.ImagePreviews = imagePreviews(body)
		return res, raw()
	}
	if !validateSearch(body) {
		if errMsg := extractDecl(status, "", body, nil).ProbeError(); errMsg != "" {
			res.Error = errMsg
			res.Detail = errorCodeDetail(body)
			return res, raw()
		}
		res.Error = domain.ProbeErrorNoUsableOutput
		res.Detail = errorCodeDetail(body)
		return res, raw()
	}
	res.Success = true
	res.OutputPreview = extractSearchPreview(body)
	return res, raw()
}

// ---- 成功判定（200-only；JSON 深度守卫先于 gjson） ----

func validateImages(body []byte) bool {
	if len(body) == 0 || !domain.ShallowJSON(body, domain.ProbeMaxJSONDepth) || !gjson.ValidBytes(body) {
		return false
	}
	data := gjson.GetBytes(body, "data")
	if !data.IsArray() {
		return false
	}
	// Get("#") / Get("0") 不物化整个数组；Array() 会为每个元素分配
	// gjson.Result（2 MiB 的密集数组可放大出数十 MB）。
	return data.Get("#").Int() > 0 && data.Get("0").IsObject()
}

// validateSearch 是 search 的成功判定：与 extractSearchPreview 同一个谓词。
// 不再接受 status=="completed"（完成了不等于有可读文本）或「results 非空但
// title/content 皆空」——没有可读文本就不是可判定输出。
func validateSearch(body []byte) bool {
	return extractSearchPreview(body) != ""
}

// ---- 安全预览抽取（成功体；确定性字段路径） ----

// extractStaticPreview 是文本三格式唯一的抽取入口，同时充当成功判定（见
// validateStatic）：空 body、超深 JSON、非法 JSON 都先被线性深度守卫拒绝，
// 任何递归 gjson 解析之前就排除了上游可控的深层嵌套。
func extractStaticPreview(format domain.RequestFormat, body []byte) string {
	if len(body) == 0 || !domain.ShallowJSON(body, domain.ProbeMaxJSONDepth) || !gjson.ValidBytes(body) {
		return ""
	}
	r := gjson.ParseBytes(body)
	switch format {
	case domain.FormatOpenAIChat:
		return extractChatPreview(r)
	case domain.FormatOpenAIResponses, domain.FormatOpenAIResponsesWS:
		return extractResponsesPreview(r)
	case domain.FormatAnthropic:
		return extractAnthropicPreview(r)
	case domain.FormatGemini:
		return extractGeminiPreview(r)
	default:
		return ""
	}
}

// extractGeminiPreview gemini 的**唯一**字段判据（spec chat-to-gemini §4.7）：
// 按 candidates 顺序取 content.parts[] 的 text，跳过 `thought:true` 的思考段
// （那不是可展示输出，与客户端转换侧的下发判据同源）；再按 parts[] 的
// functionCall 追加 `name(args)`（args 为空对象也追加——零参工具调用是有效
// 结论）。preview 只做**安全投影**：不回显 usageMetadata/modelVersion/凭据。
//
// 与 chat/responses/anthropic 三格式同一形态：空 body、超深 JSON、非法 JSON 都
// 已被 extractStaticPreview 的守卫拒绝，这里只按确定性路径取值。
func extractGeminiPreview(r gjson.Result) string {
	candidates := r.Get("candidates")
	if !candidates.IsArray() {
		return ""
	}
	var parts []string
	candidates.ForEach(func(_, cand gjson.Result) bool {
		cand.Get("content.parts").ForEach(func(_, part gjson.Result) bool {
			if part.Get("thought").Bool() {
				return true
			}
			if text := part.Get("text"); text.Type == gjson.String && text.String() != "" {
				parts = append(parts, text.String())
			}
			if fc := part.Get("functionCall"); fc.Exists() && fc.IsObject() {
				name := fc.Get("name").String()
				args := fc.Get("args").Raw
				if args == "" {
					args = "{}"
				}
				parts = append(parts, name+"("+args+")")
			}
			return true
		})
		return true
	})
	return strings.Join(parts, "\n")
}

// extractChatPreview：按 choices 顺序取 message.content（字符串，或数组内
// type=="text" 的 text）；choice 没有可用正文时退回 message.reasoning_content
// （推理模型常把可读结论留在那里而 content 为空）；每个 tool_call 的
// function.arguments 按序追加（args 为空串的调用跳过——发起了调用却没给参数，
// 不是可判定内容）。多个值用 "\n" 连接。
//
// 这里是 chat 的**唯一**字段判据：成功判定也走它，因此凡是被认可的输出形态
// 都必然产生非空 preview。
func extractChatPreview(r gjson.Result) string {
	choices := r.Get("choices")
	if !choices.IsArray() {
		return ""
	}
	var parts []string
	choices.ForEach(func(_, choice gjson.Result) bool {
		before := len(parts)
		content := choice.Get("message.content")
		// 先判数组：gjson 把 JSON 空串也报告为 IsArray()，所以字符串分支必须
		// 排除空串，否则空 content 会落进数组分支并什么都不产出。
		switch {
		case content.IsArray():
			content.ForEach(func(_, item gjson.Result) bool {
				if item.Get("type").String() != "text" {
					return true
				}
				if text := item.Get("text"); text.Type == gjson.String && text.String() != "" {
					parts = append(parts, text.String())
				}
				return true
			})
		case content.Type == gjson.String && content.String() != "":
			parts = append(parts, content.String())
		}
		if len(parts) == before {
			// content 缺失、空串或没有 text 块时，reasoning_content 是唯一可读输出。
			if reasoning := choice.Get("message.reasoning_content"); reasoning.Type == gjson.String && reasoning.String() != "" {
				parts = append(parts, reasoning.String())
			}
		}
		toolCalls := choice.Get("message.tool_calls")
		if !toolCalls.IsArray() {
			return true
		}
		toolCalls.ForEach(func(_, call gjson.Result) bool {
			if args := call.Get("function.arguments"); args.Type == gjson.String && args.String() != "" {
				parts = append(parts, args.String())
			}
			return true
		})
		return true
	})
	return strings.Join(parts, "\n")
}

// extractResponsesPreview：顶层 output_text 非空时只用它；否则按 output 顺序
// 取 content[].type=="output_text" 的 text。
func extractResponsesPreview(r gjson.Result) string {
	if out := r.Get("output_text"); out.Type == gjson.String && out.String() != "" {
		return out.String()
	}
	return responsesOutputText(r)
}

func responsesOutputText(r gjson.Result) string {
	output := r.Get("output")
	if !output.IsArray() {
		return ""
	}
	var parts []string
	output.ForEach(func(_, item gjson.Result) bool {
		content := item.Get("content")
		if !content.IsArray() {
			return true
		}
		content.ForEach(func(_, block gjson.Result) bool {
			if block.Get("type").String() != "output_text" {
				return true
			}
			// 上面的 type 过滤已经排除 text 缺失/null（gjson 对二者都返回 Null，
			// Type 不是 String），所以这里只剩「已确信是字符串」的情形；再判非空
			// 是为了挡住 text:"" —— 它是 String，会把空串 append 进去，几个空块
			// join 出换行，于是 Success=true 而 preview 无可读内容。
			if text := block.Get("text"); text.String() != "" {
				parts = append(parts, text.String())
			}
			return true
		})
		return true
	})
	return strings.Join(parts, "\n")
}

// extractAnthropicPreview：按 content 顺序取 type=="text" 的 text。
func extractAnthropicPreview(r gjson.Result) string {
	content := r.Get("content")
	if !content.IsArray() {
		return ""
	}
	var parts []string
	content.ForEach(func(_, block gjson.Result) bool {
		if block.Get("type").String() != "text" {
			return true
		}
		// 同上：type 过滤已排除空/null 的块，这里只防 text:""。
		if text := block.Get("text"); text.String() != "" {
			parts = append(parts, text.String())
		}
		return true
	})
	return strings.Join(parts, "\n")
}

// extractSearchPreview：只取 output 字符串；为空时按顺序取
// results[].web_search.title 与 content；url 永不投影。
//
// 深度守卫与合法性检查必须在这里，不能只在 validateSearch 里：validateSearch
// 现在就是本函数的一行包装，守卫若留在调用方一侧会随着那次折叠蒸发掉，而上游
// 可控的超深 body 一旦直接进 gjson.ParseBytes 就是数百 MB 的分配（AGENTS.md
// 不变量 6）。静态三格式在 extractStaticPreview 里是同一条判据，两边保持同形。
func extractSearchPreview(body []byte) string {
	if len(body) == 0 || !domain.ShallowJSON(body, domain.ProbeMaxJSONDepth) || !gjson.ValidBytes(body) {
		return ""
	}
	return searchPreviewFromResult(gjson.ParseBytes(body))
}

func searchPreviewFromResult(r gjson.Result) string {
	if out := r.Get("output"); out.Type == gjson.String && out.String() != "" {
		return out.String()
	}
	results := r.Get("results")
	if !results.IsArray() {
		return ""
	}
	var parts []string
	results.ForEach(func(_, item gjson.Result) bool {
		web := item.Get("web_search")
		for _, field := range []string{"title", "content"} {
			if value := web.Get(field); value.Type == gjson.String && value.String() != "" {
				parts = append(parts, value.String())
			}
		}
		return true
	})
	return strings.Join(parts, "\n")
}

// ---- 图片预览（base64 + 魔数校验；单张/合计/张数上限） ----

var pngMagic = []byte{0x89, 'P', 'N', 'G', 0x0D, 0x0A, 0x1A, 0x0A}

// imageMagicMIME 只认 PNG/JPEG/WebP 魔数；顶层 output_format 不参与判定。
func imageMagicMIME(raw []byte) (string, bool) {
	switch {
	case bytes.HasPrefix(raw, pngMagic):
		return "image/png", true
	case len(raw) >= 3 && raw[0] == 0xFF && raw[1] == 0xD8 && raw[2] == 0xFF:
		return "image/jpeg", true
	case len(raw) >= 12 && bytes.Equal(raw[:4], []byte("RIFF")) && bytes.Equal(raw[8:12], []byte("WEBP")):
		return "image/webp", true
	default:
		return "", false
	}
}

// imagePreviews 只取 data[].b64_json：标准 base64 解码、魔数校验、单张解码
// ≤2 MiB、合计 ≤4 MiB、最多 4 张；不合格的图片丢弃。返回恒非 nil。
func imagePreviews(body []byte) []string {
	out := make([]string, 0, domain.ProbeMaxImagePreviews)
	data := gjson.GetBytes(body, "data")
	if !data.IsArray() {
		return out
	}
	total := 0
	data.ForEach(func(_, item gjson.Result) bool {
		if len(out) >= domain.ProbeMaxImagePreviews {
			return false
		}
		encoded := item.Get("b64_json")
		if encoded.Type != gjson.String || encoded.String() == "" {
			return true
		}
		raw, err := base64.StdEncoding.DecodeString(encoded.String())
		if err != nil || len(raw) == 0 || len(raw) > domain.ProbeMaxBodyBytes {
			return true
		}
		if total+len(raw) > domain.ProbeMaxImageBytes {
			return true
		}
		mime, ok := imageMagicMIME(raw)
		if !ok {
			return true
		}
		total += len(raw)
		out = append(out, "data:"+mime+";base64,"+base64.StdEncoding.EncodeToString(raw))
		return len(out) < domain.ProbeMaxImagePreviews
	})
	return out
}

// ---- 图片源取图（静态族 edits）：data URL 本地解码 / http(s) 账号出口下载 ----

// fetchProbeImage 返回 (原始字节, 图片 Content-Type, 固定错误文案)。失败文案
// 只来自 domain.ProbeError*，绝不包含 image_url/host/query。
func (p *Prober) fetchProbeImage(ctx context.Context, spec domain.ProbeSpec) ([]byte, string, string) {
	if strings.HasPrefix(strings.ToLower(spec.ImageURL), "data:") {
		return decodeProbeDataImage(spec.ImageURL)
	}
	return p.downloadProbeImage(ctx, spec)
}

func decodeProbeDataImage(raw string) ([]byte, string, string) {
	meta, payload, ok := strings.Cut(raw, ",")
	if !ok {
		return nil, "", domain.ProbeErrorImageInvalid
	}
	lower := strings.ToLower(meta)
	if !strings.HasPrefix(lower, "data:image/") || !strings.HasSuffix(lower, ";base64") {
		return nil, "", domain.ProbeErrorImageInvalid
	}
	mime := mediaType(meta[len("data:") : len(meta)-len(";base64")])
	if !domain.ValidProbeImageMIME(mime) {
		return nil, "", domain.ProbeErrorImageInvalid
	}
	decoded, err := base64.StdEncoding.DecodeString(payload)
	if err != nil || len(decoded) == 0 {
		return nil, "", domain.ProbeErrorImageInvalid
	}
	if len(decoded) > domain.ProbeMaxImageBytes {
		return nil, "", domain.ProbeErrorImageTooLarge
	}
	return decoded, mime, ""
}

// downloadProbeImage 用账号出口下载图片：不跟随重定向、全新空请求头（仅
// Accept image/* 与 User-Agent，绝不携带入站头/账号 key/Authorization/
// ChatGPT-Account-ID/Cookie）、Jar 清空、HTTP 200、Content-Type image/*
// （缺失时用 http.DetectContentType）、原始字节 ≤4 MiB。
func (p *Prober) downloadProbeImage(ctx context.Context, spec domain.ProbeSpec) ([]byte, string, string) {
	if p == nil || p.pool == nil {
		return nil, "", domain.ProbeErrorImageFetchFailed
	}
	eg := p.pool.For(spec.Egress)
	if eg == nil || eg.HTTP() == nil {
		return nil, "", domain.ProbeErrorImageFetchFailed
	}
	target, err := url.Parse(spec.ImageURL)
	if err != nil {
		return nil, "", domain.ProbeErrorImageFetchFailed
	}
	// URL userinfo 会被 net/http 自动转成 Basic Authorization 头；探测取图必须
	// 保持全新空头，不能把 URL 里的凭据带到图片源。
	target.User = nil
	hc := *eg.HTTP()
	hc.Jar = nil // 克隆 client 必须清空 Jar
	hc.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	hc.Transport = transportOrDefault(eg.HTTP().Transport)

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target.String(), nil)
	if err != nil {
		return nil, "", domain.ProbeErrorImageFetchFailed
	}
	req.Header = make(http.Header) // 全新空头
	req.Header.Set("Accept", "image/*")
	req.Header.Set("User-Agent", "c3api-probe/1")

	resp, err := hc.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return nil, "", classifyTransportError(ctx.Err())
		}
		return nil, "", domain.ProbeErrorImageFetchFailed
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return nil, "", domain.ProbeErrorImageFetchFailed
	}
	data, overflow, readErr := readLimitedBody(resp.Body, domain.ProbeMaxImageBytes)
	if readErr != nil {
		if ctx.Err() != nil {
			return nil, "", classifyTransportError(ctx.Err())
		}
		return nil, "", domain.ProbeErrorImageFetchFailed
	}
	if overflow {
		return nil, "", domain.ProbeErrorImageTooLarge
	}
	if len(data) == 0 {
		return nil, "", domain.ProbeErrorImageInvalid
	}
	imageMIME := mediaType(resp.Header.Get("Content-Type"))
	if imageMIME == "" {
		imageMIME = mediaType(http.DetectContentType(data))
	}
	if !domain.ValidProbeImageMIME(imageMIME) {
		return nil, "", domain.ProbeErrorImageInvalid
	}
	return data, imageMIME, ""
}

// mediaType 归一 Content-Type/DetectContentType：去掉参数并小写。
func mediaType(value string) string {
	if i := strings.IndexByte(value, ';'); i >= 0 {
		value = value[:i]
	}
	return strings.ToLower(strings.TrimSpace(value))
}

// ---- 脱敏（唯一实现；只作用于 output_preview） ----

var (
	previewSchemeURL  = regexp.MustCompile(`(?i)[a-z][a-z0-9+.-]*://[^\s"'<>]+`)
	previewMailtoURL  = regexp.MustCompile(`(?i)\bmailto:[^\s"'<>]+`)
	previewDataURL    = regexp.MustCompile(`(?i)\bdata:[^\s"'<>]+`)
	previewWWWURL     = regexp.MustCompile(`(?i)\bwww\.[^\s"'<>]+`)
	previewBearer     = regexp.MustCompile(`(?i)\bBearer\s+[^\s"'<>]+`)
	previewKeyToken   = regexp.MustCompile(`(?i)\b(?:sk|pk|mk|pat|rk|ak)-[a-z0-9_-]{6,}`)
	previewPrefixedID = regexp.MustCompile(`(?i)\b(?:req|resp|msg|chatcmpl|call|fc|toolu|run|thread|asst|file|img|igc)_[a-z0-9]{4,}`)
	previewUUID       = regexp.MustCompile(`(?i)\b[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}\b`)
)

// sanitizePreview 替换任意 URL-like 文本（任意 scheme://、mailto:、data:、
// www.）、Bearer token、常见 key 形态、内部 ID 前缀与 UUID。不删除普通文本；
// 不因脱敏改变成功判定。
func sanitizePreview(s string) string {
	if s == "" {
		return ""
	}
	s = previewSchemeURL.ReplaceAllString(s, "[url]")
	s = previewMailtoURL.ReplaceAllString(s, "[url]")
	s = previewDataURL.ReplaceAllString(s, "[url]")
	s = previewWWWURL.ReplaceAllString(s, "[url]")
	s = previewBearer.ReplaceAllString(s, "Bearer [redacted]")
	s = previewKeyToken.ReplaceAllString(s, "[redacted]")
	s = previewPrefixedID.ReplaceAllString(s, "[redacted-id]")
	s = previewUUID.ReplaceAllString(s, "[redacted-id]")
	return s
}
