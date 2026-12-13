// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

// Package probe 执行 account-model-test 的单账号单模型探测：用账号自身的凭据、
// 出口与模板规则向上游发一条最小请求，返回「模型是否可用 + 延迟 + 失败原因」。
//
// 只读诊断观测：不落库、不计费、不改账号状态、不进调度/规则/失败统计。请求体
// 与 query 不携带 URL/host/路径——出站目标只能是 service 组装进来的已存储配置
// （request_patch 残余失败的可观测性经构造期注入的回调交给组合根，本包不写日志）；
// 本包负责 origin 锁定（scheme + hostname + 规范化端口）、不跟随重定向与响应体
// 硬上限（2 MiB）；结果只含固定分类文案与有限公开错误码，不含任何上游自由文本
// （安全由分类白名单 + 有限错误码结构性保证，不做凭据子串替换）。
package probe

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/tidwall/gjson"

	"github.com/is7qin/c3api/internal/credential"
	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/internal/sdkbridge"
	"github.com/is7qin/c3api/pkg/aiclient"
	"github.com/is7qin/c3api/pkg/egress"
)

// codex 通道的固定官方端点 origin（spec §5.1：base_url 不参与）。两套按**凭据类型**
// 派生——不是两个探测实现：codex-oauth/codex-pat 打 codex 后端面（chatgpt.com），
// siwc 打 OpenAI 平台面（api.openai.com，`/v1/responses`）。派生点唯一在
// `codexProbeOrigin`，`guardedCodexTransport` 与 `StreamBodyOnce` 的凭据类型入参
// 必须同源（同一次 spec）。
const (
	codexOriginScheme = "https"
	codexOriginHost   = "chatgpt.com"
	codexOriginPort   = "443"

	siwcOriginScheme = "https"
	siwcOriginHost   = "api.openai.com"
	siwcOriginPort   = "443"
)

// codexProbeOrigin 按凭据类型派生探测的固定 origin。
//
// 为什么按类型而不是按 format：同一个 Responses 请求在两个面上是不同的上游
// （不同 URL、不同头、不同体规则），决定面的是**凭据**（SDK 的 upstreamProfile 由
// Auth 决定），格式在两边相同。非法/表外类型走 codex 面（与 IsCodex 的零值语义一致：
// 它们本来就在 `probeWithRaw` 的分支里被拒）。
func codexProbeOrigin(cred credential.Type) (scheme, host, port string) {
	if cred == credential.TypeSIWC {
		return siwcOriginScheme, siwcOriginHost, siwcOriginPort
	}
	return codexOriginScheme, codexOriginHost, codexOriginPort
}

// Prober 是探测执行器：aiclient Factory（静态族原始请求）+ 出口池（账号出口）。
// 准入（4 执行 + 16 等待）与 30s 总期限由 service 拥有；本包只执行调用方
// 已经准入、带期限的 ctx。日志由 service 统一记一条（本包不写日志）。
//
// patchWarn 是构造期注入的可选观测回调（request_patch body 残余失败）：本包只
// 调用注入的 func，不 import logx、不写日志——spec §7.4/§8 的 probe 面可观测语义
// 由组合根注入的、与 HTTP/WS 面同一份实现承担。
type Prober struct {
	factory *aiclient.Factory
	pool    *egress.Pool
	// patchWarn 为 nil = 不告警（零分支；默认行为）。
	patchWarn func(templateID int64, format domain.UpstreamPathKey)
}

// Options 是 Prober 的构造期可选项（零值 = 生产默认）：与 sdkbridge.NewCodex 同款
// 「全部构造期依赖一次给齐、没有事后回填」的形态。
type Options struct {
	// PatchWarn 是 request_patch body sjson 残余失败的可选告警回调（spec §7.4/§8）。
	// 组合根（cmd/server）注入 proxy.PatchWarnFunc(log)——即 HTTP/WS 面同一个固定
	// 文案限频 WARN 实现、同一张 template_id+format 限频表；probe 面因此与生产面
	// 同一套可观测语义，而本包仍不写日志、零新增架构边。nil = 不告警。
	PatchWarn func(templateID int64, format domain.UpstreamPathKey)
}

// New 构造探测执行器。nil factory 或 nil pool 不 panic——Probe 返回失败结论
// （装配错误在 service/main 显形）。可选观测回调经 opts 在构造期一次注入。
func New(factory *aiclient.Factory, pool *egress.Pool, opts ...Options) *Prober {
	p := &Prober{factory: factory, pool: pool}
	for _, o := range opts {
		if o.PatchWarn != nil {
			p.patchWarn = o.PatchWarn
		}
	}
	return p
}

// Probe 执行一次探测，直接使用调用方 ctx 的期限（不再自带超时/信号量）。
// 延迟只统计上游调用本身（准入之后）。
//
// 规则引擎 / 巡检 / BPS 面**只准**调本方法：它不携带响应体，批量循环里零额外
// 常驻内存。需要原文的人工测试路径走 ProbeWithRaw。
func (p *Prober) Probe(ctx context.Context, spec domain.ProbeSpec) domain.ProbeResult {
	res, _ := p.probeWithRaw(ctx, spec)
	return res
}

// ProbeWithRaw 与 Probe 完全相同，额外返回上游响应体原文（供账号测试端点原样
// 回执）。零重复实现：Probe 就是丢弃第二个返回值的 probeWithRaw。
//
// ⚠ 只有人工测试路径（service.ProbeAccountRaw → handler /test）可以调它。body 是
// 2 MiB（图片 8 MiB）级，放进批量探测循环会把常驻内存从 64 KiB 级抬到 MiB 级。
// 门禁：TestRulesPathNeverCallsProbeWithRaw 钉住规则/巡检路径的调用点是 Probe。
func (p *Prober) ProbeWithRaw(ctx context.Context, spec domain.ProbeSpec) (domain.ProbeResult, domain.ProbeRawBody) {
	return p.probeWithRaw(ctx, spec)
}

// probeWithRaw 是唯一执行实现：所有出口（含早退失败）都从这里产出
// (ProbeResult, ProbeRawBody) 二元组。
//
// 原始体来源（spec §3）：静态族直接带出 probeStatic* 已有的 readLimitedBody
// 结果（不新增读取/分配）；codex 族带出 scanCodexBody 的 scan.body，即**到首个
// 终态事件为止**的 SSE 文本，不是完整连接字节流（扫描在终态停止读，
// spec-probe-dataplane §11 已裁决不做 drain）。传输层失败 ⇒ raw 为零值：
// 没有响应就没有原文。
func (p *Prober) probeWithRaw(ctx context.Context, spec domain.ProbeSpec) (domain.ProbeResult, domain.ProbeRawBody) {
	if p == nil {
		return finalizeResult(spec, domain.ProbeResult{Error: domain.ProbeErrorRequestFailed}), domain.ProbeRawBody{}
	}
	if err := ctx.Err(); err != nil {
		return finalizeResult(spec, domain.ProbeResult{Error: classifyTransportError(err)}), domain.ProbeRawBody{}
	}

	start := time.Now()
	var (
		res domain.ProbeResult
		raw domain.ProbeRawBody
	)
	codex := spec.CredentialType.IsCodex()
	switch {
	case codex:
		switch spec.Format {
		case domain.FormatOpenAIImages:
			res, raw = p.probeCodexImages(ctx, spec)
		case domain.FormatOpenAISearch:
			res, raw = p.probeCodexSearch(ctx, spec)
		default:
			res, raw = p.probeCodex(ctx, spec)
		}
	case spec.CredentialType == credential.TypeAPIKey ||
		spec.CredentialType == credential.TypeResponsesSpecial ||
		spec.CredentialType == credential.TypeCustom:
		switch spec.Format {
		case domain.FormatOpenAIImages:
			res, raw = p.probeStaticImages(ctx, spec)
		case domain.FormatOpenAISearch:
			res, raw = p.probeStaticSearch(ctx, spec)
		default:
			res, raw = p.probeStatic(ctx, spec)
		}
	default:
		res = domain.ProbeResult{Error: domain.ProbeErrorRequestFailed}
	}
	res.LatencyMS = time.Since(start).Milliseconds()
	return finalizeResult(spec, res), raw
}

// finalizeResult 统一回显字段 + 截断（所有出口都必须经过这里）。安全由分类
// 白名单 + 有限错误码结构性保证：error/detail 不含动态上游文本，因此不做凭据
// 子串替换——短 key（如 `up`）会破坏 `upstream rejected credentials` 等固定
// 文案。唯一的窄例外是 output_preview：先在抽取侧完成格式投影，这里统一按
// 已知 URL/Bearer/key/ID/UUID 形态脱敏，再按 64 KiB UTF-8 边界截断；
// image_previews 是校验后的 b64 图片，不经过文本脱敏器。
func finalizeResult(spec domain.ProbeSpec, res domain.ProbeResult) domain.ProbeResult {
	res.Format = spec.Format
	res.RequestedModel = spec.RequestedModel
	res.UpstreamModel = spec.UpstreamModel
	// 丢弃截断位：上限（1024/2048）远大于固定文案与白名单错误码，截断不构成信号。
	res.Error, _ = truncateBytes(res.Error, domain.ProbeErrorMaxLen)
	res.Detail, _ = truncateBytes(res.Detail, domain.ProbeDetailMaxLen)
	if res.OutputPreview != "" {
		// 预览是规则引擎的输入：只有它被 64 KiB 截断这件事有观测价值（截断是
		// 我们主动丢数据，规则据此降级为不可判定）。
		res.OutputPreview, res.PreviewTruncated = truncateBytes(sanitizePreview(res.OutputPreview), domain.ProbePreviewMaxLen)
	}
	return res
}

// probeStatic 静态 key 族（api_key / responses-special / custom）：aiclient
// Factory 的原始方法 + 账号出口 client（克隆后替换 Transport = cap∘guard）。
//
// 文本四格式（chat / responses / anthropic / gemini）共用本函数作为**唯一出口**：
// 响应判定（原文 + 「抽到非空可展示输出」）逐字相同，只有出站形态不同（payload、
// 鉴权头、路径展开各一个 switch 分支）。成功判定的两个常量必须留在出口函数里
// （probe_decl_truth_test.go 的 D8 允许名单门），所以 gemini 也走这里而不是
// 另开一个 lane 函数。
//
// 第二个返回值是上游响应体原文（readLimitedBody 的既有结果，不新增读取/分配）；
// 传输层失败或 body 溢出上限时为零值——那两种情况下没有可呈现的完整原文。
func (p *Prober) probeStatic(ctx context.Context, spec domain.ProbeSpec) (domain.ProbeResult, domain.ProbeRawBody) {
	if p == nil || p.factory == nil {
		return domain.ProbeResult{Error: domain.ProbeErrorRequestFailed}, domain.ProbeRawBody{}
	}
	key, ok := domain.UpstreamPathKeyForFormat(spec.Format)
	if !ok {
		return domain.ProbeResult{Error: domain.ProbeErrorRequestFailed}, domain.ProbeRawBody{}
	}
	// 路径：gemini 是**模板键**（`v1beta/models/{model}:{action}`），没有静态尾段
	// ——ResolveUpstreamPath 会拼出 "/v1/" + 空尾段，故走唯一展开器
	// （spec chat-to-gemini §4.7）。其余四格式逐字节不变。
	path := domain.ResolveUpstreamPath(spec.CredentialType, spec.Upstream, key, domain.UpstreamDefaultTail(key))
	if spec.Format == domain.FormatGemini {
		path = domain.ExpandUpstreamPath(spec.CredentialType, spec.Upstream, spec.UpstreamModel, false)
	}
	hc, err := p.guardedHTTPClient(spec)
	if err != nil {
		return domain.ProbeResult{Error: domain.ProbeErrorRequestFailed}, domain.ProbeRawBody{}
	}
	// 与 proxy 数据面同一份 request_patch 语义（spec §7.3）：body patch 在既有
	// payload 合成之后、出网之前；头装饰器在 aiclient 网关头之后（aiclient 保证
	// 后写覆盖）。key 同时用于 URL 路径与 patch 格式层（同一把键）；{api_key} 用
	// spec.Credential 原始裸 key。无配置 ⇒ nil 装饰器 / 原 slice（零分配）。
	payload := p.applyBodyPatch(spec, key, staticPayload(spec.Format, spec.UpstreamModel, spec.Input))
	decorate := probeHeaderDecorator(spec, key)

	var (
		resp *http.Response
		call error
	)
	switch spec.Format {
	case domain.FormatOpenAIChat:
		resp, call = p.factory.ChatCompletionRaw(ctx, spec.TemplateID, spec.BaseURL, path, spec.Credential, payload, nil, hc, decorate)
	case domain.FormatOpenAIResponses, domain.FormatOpenAIResponsesWS:
		resp, call = p.factory.ResponseRaw(ctx, spec.TemplateID, spec.BaseURL, path, spec.Credential, payload, nil, hc, decorate)
	case domain.FormatAnthropic:
		resp, call = p.factory.AnthMessageRaw(ctx, spec.TemplateID, spec.BaseURL, path, spec.Credential, payload, nil, hc, decorate)
	case domain.FormatGemini:
		// 鉴权头是 `x-goog-api-key`（不是 Authorization/x-api-key），URL 不含
		// `?key=`——与数据面同一条判据。复用 Factory.RawPost 的 authHeader 参数面：
		// **不新增导出方法**（egress 门禁的出站方法集合因此不变，只有调用点数变）。
		resp, call = p.factory.RawPost(ctx, spec.TemplateID, spec.BaseURL, path,
			"x-goog-api-key", spec.Credential, payload, nil, hc, decorate)
	default:
		return domain.ProbeResult{Error: domain.ProbeErrorRequestFailed}, domain.ProbeRawBody{}
	}
	if call != nil {
		return domain.ProbeResult{Error: classifyTransportError(call)}, domain.ProbeRawBody{}
	}
	res := domain.ProbeResult{StatusCode: resp.StatusCode}
	body, overflow, readErr := readLimitedBody(resp.Body, domain.ProbeMaxBodyBytes)
	_ = resp.Body.Close() // 恰好一次（body 归本函数）
	if readErr != nil {
		// 响应头已到达但 body 读取失败（含 ctx 超时/取消）：传输失败 = status 0。
		res.StatusCode = 0
		res.Error = classifyTransportError(readErr)
		return res, domain.ProbeRawBody{}
	}
	if overflow {
		// 超限不是「没有原文」：错误文案已经说明读到多少就够判定了，但回执仍要
		// 给出**实际读到的前 N 字节**并标 truncated=true——排障时「前面这些是好的、
		// 后面被截掉了」与「什么都没拿到」是两种完全不同的诊断结论。
		//
		// 注意 truncated 与 ProbeResult.PreviewTruncated 是两个位：这里是 body
		// 上限（2/8 MiB），那里是 preview 的 64 KiB。
		res.Error = domain.ProbeErrorBodyTooLarge
		raw := rawBody(body, resp.Header.Get("Content-Type"), resp.Header.Get("Content-Encoding"))
		raw.Truncated = true
		return res, raw
	}
	// 原文：无论状态码多少都带出同一份已读 body（非 200 的错误体同样是排障原文）。
	raw := rawBody(body, resp.Header.Get("Content-Type"), resp.Header.Get("Content-Encoding"))

	if resp.StatusCode >= 200 && resp.StatusCode <= 299 {
		// 成功 ⇔ 抽到了非空可展示输出。校验面与抽取面因此是同一个元素：不再
		// 分「先 validate 再按 200 决定是否抽取」，也不再认可任何不携带可展示
		// 内容的形态（finish_reason、status:"completed"、output.type 非空）。
		if res.OutputPreview = extractStaticPreview(spec.Format, body); res.OutputPreview != "" {
			res.Success = true
			return res, raw
		}
		// 抽取为空才看声明：`200 + {"error":{"code":"invalid_api_key"}}` 是上游
		// 声明的失败（凭据族），不是「无可用输出」。顺序硬约束：preview 先于声明
		// （`{"error":null,...}` 仍是成功）。
		if errMsg := extractDecl(resp.StatusCode, "", body, resp.Header).ProbeError(); errMsg != "" {
			res.Error = errMsg
			res.Detail = errorCodeDetail(body)
			return res, raw
		}
		res.Error = domain.ProbeErrorNoUsableOutput
		return res, raw
	}

	res.Error = extractDecl(resp.StatusCode, "", body, resp.Header).ProbeError()
	res.Detail = errorCodeDetail(body)
	return res, raw
}

// probeCodex codex 通道（codex-oauth / codex-pat / siwc）：SDK HTTP arm
// （StreamBody），origin 按凭据类型派生（codex 后端面 https://chatgpt.com；SIWC 平台面
// https://api.openai.com）；鉴权入口同样按凭据类型选（PAT vs SIWCToken，见
// sdkbridge.StreamBodyOnce）；200 体由本包扫描器读取到终态/上限。不经过
// sdkbridge.Codex 条目/回调/轮转。准入/期限已在 service 完成。
//
// 第二个返回值的原文是 scan.body，即**到首个终态事件为止**的 SSE 文本——不是
// 完整连接字节流（扫描在终态处停止读入；spec-probe-dataplane §11 已裁决不做
// drain）。UI 与契约注释必须如实说明，否则用户会以为看到了全部。
func (p *Prober) probeCodex(ctx context.Context, spec domain.ProbeSpec) (domain.ProbeResult, domain.ProbeRawBody) {
	transport, err := p.guardedCodexTransport(spec)
	if err != nil {
		return domain.ProbeResult{Error: domain.ProbeErrorRequestFailed}, domain.ProbeRawBody{}
	}
	var scan codexBodyScan
	status, body, hdr, callErr := sdkbridge.StreamBodyOnce(
		ctx, spec.CredentialType, spec.Credential, spec.CodexAccountID, transport,
		codexProbePayload(spec.UpstreamModel, spec.Input),
		func(rc io.ReadCloser) ([]byte, error) {
			scan = scanCodexBody(rc)
			return scan.body, scan.err
		},
	)
	// SDK 对非 200 的 body 读错误可能被吞掉并只返回 HTTP 状态；只要调用方
	// ctx 已取消/过期，传输失败优先于真实状态码，不能被 401/201 掩盖。
	if ctx.Err() != nil {
		return domain.ProbeResult{Error: classifyTransportError(ctx.Err())}, domain.ProbeRawBody{}
	}
	if callErr != nil {
		if status != 0 {
			// 防御性保留：seam 目前把所有 HTTP 响应都以 err=nil 返回；若未来
			// 返回带状态码的错误，仍按 HTTP 结论分类，不丢真实状态。
			//
			// hdr 在这条分支上是 nil（seam 的 HTTPError 路径没有 *http.Response
			// 可取），rawBody 对 nil header 拿到空 Content-Type/Content-Encoding，
			// 于是按字节判定 encoding——正确的降级。若将来 seam 改为能携带
			// *http.Response，记得让它在这里也把 header 交出来。
			//
			// status==200 且带 err 只可能是「200 body 不可用」：落 NoUsableOutput，
			// 而不是把它当成 upstream error（当前不可达，防将来 seam 变更）。
			if status == http.StatusOK {
				return domain.ProbeResult{
						StatusCode: status,
						Error:      domain.ProbeErrorNoUsableOutput,
					},
					rawBody(scan.body, hdr.Get("Content-Type"), hdr.Get("Content-Encoding"))
			}
			return domain.ProbeResult{
					StatusCode: status,
					Error:      extractDecl(status, "", body, hdr).ProbeError(),
					Detail:     errorCodeDetail(body),
				},
				rawBody(scan.body, hdr.Get("Content-Type"), hdr.Get("Content-Encoding"))
		}
		return domain.ProbeResult{Error: classifyTransportError(callErr)}, domain.ProbeRawBody{}
	}
	// nil error ⇒ HTTP 响应；仅 200 走 2 MiB 溢出判定与 SSE 终态结果。
	res := domain.ProbeResult{StatusCode: status}
	if status != http.StatusOK {
		res.Error = extractDecl(status, "", body, hdr).ProbeError()
		res.Detail = errorCodeDetail(body)
		return res, rawBody(scan.body, hdr.Get("Content-Type"), hdr.Get("Content-Encoding"))
	}
	if scan.overflow {
		res.Error = domain.ProbeErrorBodyTooLarge
		return res, domain.ProbeRawBody{}
	}
	// 出口判定只有一个实现（codexScanOutcome）：扫描器只报事实，这里按事实 +
	// 观察到的 status/hdr 建声明。scan.overflow 必须在它之前判定（溢出不是终态）。
	errMsg, detail := codexScanOutcome(scan, status, hdr)
	if scan.success {
		res.Success = true
		res.OutputPreview = scan.preview
		return res, rawBody(scan.body, hdr.Get("Content-Type"), hdr.Get("Content-Encoding"))
	}
	res.Error = errMsg
	res.Detail = detail
	return res, rawBody(scan.body, hdr.Get("Content-Type"), hdr.Get("Content-Encoding"))
}

// codexProbePayload 是 codex 探测的生产请求体：`input` 必须实际存在且非空
// （SDK 白名单保留 input；只写 model/stream 会发出 `"input":null`）。无输出
// token 上限——SDK 白名单会剔除 max_output_tokens 等非白名单键（spec §5.1）。
type codexProbePayloadBody struct {
	Model  string            `json:"model"`
	Input  []codexProbeInput `json:"input"`
	Stream bool              `json:"stream"`
}

type codexProbeInput struct {
	Role    string                `json:"role"`
	Content []codexProbeInputText `json:"content"`
}

type codexProbeInputText struct {
	Type string `json:"type"`
	Text string `json:"text"`
}

func codexProbePayload(model, input string) []byte {
	b, err := json.Marshal(codexProbePayloadBody{
		Model: model,
		Input: []codexProbeInput{{
			Role:    "user",
			Content: []codexProbeInputText{{Type: "input_text", Text: input}},
		}},
		Stream: true,
	})
	if err != nil {
		return nil
	}
	return b
}

// guardedHTTPClient 克隆账号出口 client 并替换 Transport：
// capTransport(originGuard(出口 Transport))；静态族不跟随重定向（文本四格式
// 保持既有 2xx 允许 2 MiB+1 的溢出探测语义）。
func (p *Prober) guardedHTTPClient(spec domain.ProbeSpec) (*http.Client, error) {
	return p.guardedHTTPClientWith(spec, false)
}

// guardedHTTPClient200Only 是 images/search 的静态族 client：只有 200 允许
// max+1，其余状态（含 201/204/206）恰好 max（不判溢出）；max 由
// probeResponseLimits 按格式选择（images 8 MiB/2 MiB，search 2 MiB/2 MiB）。
func (p *Prober) guardedHTTPClient200Only(spec domain.ProbeSpec) (*http.Client, error) {
	return p.guardedHTTPClientWith(spec, true)
}

func (p *Prober) guardedHTTPClientWith(spec domain.ProbeSpec, onlyOKOverflow bool) (*http.Client, error) {
	if p.pool == nil {
		return nil, errEgressPoolNotConfigured
	}
	eg := p.pool.For(spec.Egress)
	if eg == nil || eg.HTTP() == nil {
		return nil, errEgressClientNotConfigured
	}
	u, err := url.Parse(spec.BaseURL)
	if err != nil || u.Scheme == "" || u.Hostname() == "" {
		return nil, fmt.Errorf("invalid base_url %q", spec.BaseURL)
	}
	if onlyOKOverflow {
		okMax, errorMax := probeResponseLimits(spec)
		return p.guardedClient(u, eg, okMax, errorMax, true)
	}
	// 文本族：2xx 与非 2xx 都恰好 2 MiB，2xx 允许读到 +1 用于发现溢出——不走
	// probeResponseLimits，那条按格式选 8 MiB 的判据只属于 200-only 车道。
	return p.guardedClient(u, eg, domain.ProbeMaxBodyBytes, domain.ProbeMaxBodyBytes, false)
}

// guardedClient 是**三件守卫的唯一构造器**（origin 锁定 + 不跟随重定向 + 响应体硬
// 上限）：克隆出口 client 并替换 Transport 为 capTransport(originGuard(出口
// Transport))，同时关掉重定向跟随。三件事一次都不少。
//
// 生产入口：guardedHTTPClient / guardedHTTPClient200Only（文本族与 images/search 的
// 静态族 client，二者都是本函数的**薄包装**）与 ListModels。任何新出站面都必须从
// 这里拿 client，不得自建第二份。
//
// 唯一例外是 guardedCodexTransport：它的 origin 是**固定派生值**（codexOrigin* /
// siwcOrigin*，不是调用方给的 base_url）、底座是出口的 NoCompression transport，
// 因此**自建** originGuard + cap。
// 判据与这里同源（同一个 originGuard/capTransport 类型、同一份上限判据），但它不是
// 本函数的包装——别把它算进「薄包装」清单。
//
// okMax/errorMax 是成功/非成功响应体上限，onlyOKOverflow = true 时只有 200 允许
// okMax+1（images/search 语义），否则全部 2xx 允许 +1（文本族溢出探测语义）。
// 调用方先做**出口池**判空（`p.pool == nil` 属调用面）；`eg` 的判空在本函数保留
// 一份参数防御（与 `guardedCodexTransport` 共用同一文案）——两个生产调用点虽然都
// 已先判过，删掉这一份会让未来的调用点直接 nil-deref。
//
// target **必须非 nil**：两个生产入口（guardedHTTPClientWith 与 ListModels）都在
// 调用前校验已解析 URL 的 Scheme/Hostname，解析失败/空值在调用面就已经返回，本
// 函数不重复判。nil 在这里既不可达也不可观测，加一条判据只会多一个谁都不该看到
// 的错误文案（本包不写固定文案字面量，词表在 internal/domain）。
func (p *Prober) guardedClient(target *url.URL, eg *egress.Client, okMax, errorMax int64, onlyOKOverflow bool) (*http.Client, error) {
	if eg == nil || eg.HTTP() == nil {
		return nil, errEgressClientNotConfigured
	}
	hc := *eg.HTTP()
	hc.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	guard := &originGuard{
		next:   transportOrDefault(eg.HTTP().Transport),
		scheme: strings.ToLower(target.Scheme),
		host:   strings.ToLower(target.Hostname()),
		port:   effectivePort(target),
	}
	hc.Transport = newCappedTransportLimit(guard, okMax, errorMax, onlyOKOverflow)
	return &hc, nil
}

// probeResponseLimits 按格式选择上游响应体上限：images 的成功体可到 8 MiB
// （b64_json），但非 200 错误体仍严格 2 MiB；文本/SSE/search 两者均 2 MiB。
func probeResponseLimits(spec domain.ProbeSpec) (okMax, errorMax int64) {
	if spec.Format == domain.FormatOpenAIImages {
		return domain.ProbeMaxImageResponseBytes, domain.ProbeMaxBodyBytes
	}
	return domain.ProbeMaxBodyBytes, domain.ProbeMaxBodyBytes
}

// guardedCodexTransport 构造 codex 通道的传输守卫（origin 按凭据类型派生：codex 面
// chatgpt.com / SIWC 面 api.openai.com），下层是出口的 Codex 底座（关闭自动压缩）。
func (p *Prober) guardedCodexTransport(spec domain.ProbeSpec) (http.RoundTripper, error) {
	if p.pool == nil {
		return nil, errEgressPoolNotConfigured
	}
	eg := p.pool.For(spec.Egress)
	if eg == nil || eg.HTTP() == nil {
		return nil, errEgressClientNotConfigured
	}
	// Codex 出站用出口的"关闭自动压缩"底座（egress.Client.NoCompression()）；Codex
	// 为 nil 只出现在测试里手写的出口字面量，回退 HTTP 面 transport。
	next := eg.HTTP().Transport
	if eg.NoCompression() != nil {
		next = eg.NoCompression().Transport
	}
	okMax, errorMax := probeResponseLimits(spec)
	scheme, host, port := codexProbeOrigin(spec.CredentialType)
	return newCappedTransportLimit(&originGuard{
		next:   transportOrDefault(next),
		scheme: scheme,
		host:   host,
		port:   port,
	}, okMax, errorMax, true), nil
}

func transportOrDefault(rt http.RoundTripper) http.RoundTripper {
	if rt == nil {
		return http.DefaultTransport
	}
	return rt
}

// 出口未装配的装配错误（探测与上游模型目录两个执行面共用同一份文案）：值放在
// 变量里而不是逐个 errors.New 字面量，免得同一个装配判据在包里出现两份拼写。
var (
	errEgressPoolNotConfigured   = errors.New("egress pool not configured")
	errEgressClientNotConfigured = errors.New("egress client not configured")
)

// errBlockedOrigin 是 originGuard 的拒绝哨兵：classifyTransportError 用
// errors.Is 识别（而不是匹配错误文本），普通传输失败不会因 host/URL 文本
// 含 "redirect" 被误分类。
var errBlockedOrigin = errors.New("probe blocked request")

// originGuard 只放行与目标 origin（scheme + hostname + 规范化端口）完全一致的
// 请求；其余立即失败（凭据不会被重定向/换端口带到第二个 origin）。
type originGuard struct {
	next   http.RoundTripper
	scheme string
	host   string
	port   string
}

func (g *originGuard) RoundTrip(req *http.Request) (*http.Response, error) {
	u := req.URL
	if u == nil || !strings.EqualFold(u.Scheme, g.scheme) || !strings.EqualFold(u.Hostname(), g.host) || effectivePort(u) != g.port {
		target := "unknown"
		if u != nil {
			target = u.Scheme + "://" + u.Host
		}
		return nil, fmt.Errorf("%w to %s", errBlockedOrigin, target)
	}
	return g.next.RoundTrip(req)
}

// effectivePort 规范化端口：显式端口原样，缺省按 scheme 补 80/443。换端口/降级
// 协议都因此被判成不同 origin。
func effectivePort(u *url.URL) string {
	if u == nil {
		return ""
	}
	if p := u.Port(); p != "" {
		return p
	}
	switch strings.ToLower(u.Scheme) {
	case "https":
		return "443"
	case "http":
		return "80"
	}
	return ""
}

// newCappedTransportLimit 是 capTransport 的唯一构造：okMax 是成功响应
// （200，或 onlyOKOverflow=false 时的全部 2xx）上限，errorMax 是非成功响应
// 上限。成功体允许读取 okMax+1 用于发现溢出；错误体恰好 errorMax。
func newCappedTransportLimit(next http.RoundTripper, okMax, errorMax int64, onlyOKOverflow bool) http.RoundTripper {
	if okMax <= 0 {
		okMax = domain.ProbeMaxBodyBytes
	}
	if errorMax <= 0 {
		errorMax = domain.ProbeMaxBodyBytes
	}
	return &capTransport{next: next, okMax: okMax, errorMax: errorMax, onlyOKOverflow: onlyOKOverflow}
}

type capTransport struct {
	next http.RoundTripper
	// okMax 是成功响应上限；成功体额外放行 1 字节用于发现溢出。
	okMax int64
	// errorMax 是非成功响应上限；错误体严格截断到 errorMax。
	errorMax int64
	// onlyOKOverflow 只对 200 放行 okMax+1（codex/images 的非 200 必须严格 errorMax）。
	onlyOKOverflow bool
}

func (t *capTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	resp, err := t.next.RoundTrip(req)
	if err != nil {
		return nil, err
	}
	if resp.Body == nil {
		return resp, nil
	}
	limit := t.errorMax
	if resp.StatusCode == http.StatusOK ||
		(!t.onlyOKOverflow && resp.StatusCode >= 200 && resp.StatusCode <= 299) {
		limit = t.okMax
		limit++ // 检测溢出需要第 okMax+1 字节
	}
	resp.Body = &cappedBody{rc: resp.Body, remaining: limit}
	return resp, nil
}

type cappedBody struct {
	rc        io.ReadCloser
	remaining int64
}

func (b *cappedBody) Read(p []byte) (int, error) {
	if b.remaining <= 0 {
		return 0, io.EOF
	}
	if int64(len(p)) > b.remaining {
		p = p[:b.remaining]
	}
	n, err := b.rc.Read(p)
	b.remaining -= int64(n)
	return n, err
}

func (b *cappedBody) Close() error { return b.rc.Close() }

// readLimitedBody 读取至多 max+1 字节；len > max = 溢出（body 内容不再使用）。
// readLimitedBody 读到 max+1 字节即判定溢出，并返回**前 max 字节**。
//
// 溢出时保留前缀而不是丢弃：诊断回执要能区分「读到一部分、后面被截了」与
// 「什么都没拿到」——前者仍可看出上游在说什么。多读的那 1 字节只用来判溢出，
// 不进返回值（回执里 bytes 与实际 body 长度必须一致）。
func readLimitedBody(r io.Reader, max int) ([]byte, bool, error) {
	body, err := io.ReadAll(io.LimitReader(r, int64(max)+1))
	if err != nil {
		return nil, false, err
	}
	if len(body) > max {
		return body[:max], true, nil
	}
	return body, false, nil
}

// rawBody 是**唯一**的 raw-body 构造入口：按响应体实际内容决定 encoding。
//
// 为什么不能一律标 utf8：原文的回执承诺是「逐字」。非 UTF-8 字节序列放进 Go
// string 再 JSON 编码会被替换成 U+FFFD，原文当场毁掉且不可逆。所以只要 body
// 不是合法 UTF-8，就必须用 base64 承载（客户端解码后与上游字节完全一致）。
//
// 为什么还要看 Content-Type：文本类端点偶尔回二进制（网关错误页、误配的图片
// 上游）。Content-Type 声明是 text/* 或 JSON/SSE 时按文本；声明是 image/* 或
// application/octet-stream 时即便字节碰巧是合法 UTF-8 也按二进制——否则一段
// 二进制图片刚好是合法 UTF-8 时会被当文本送去 JSON，控制字符破坏契约。
func rawBody(body []byte, contentType, contentEncoding string) domain.ProbeRawBody {
	return domain.ProbeRawBody{
		Bytes:       body,
		Encoding:    rawEncodingFor(body, contentType, contentEncoding),
		ContentType: contentType,
	}
}

// rawEncodingFor 决定该响应体用哪种承载。判定顺序固定（spec §3 D5）：
//
//  1. Content-Encoding 非 identity ⇒ base64。此时 body 是**压缩后的字节**，
//     不是文本——放进 JSON 当 UTF-8 只是乱码。
//  2. Content-Type 非空且不属文本族 ⇒ base64（二进制族的声明，字节再像文本
//     也不改判）。
//  3. 否则看字节：严格合法 UTF-8 **且**无二进制控制字节 ⇒ utf8，否则 base64。
//
// 为什么顺序不能颠倒：前两条是**声明**，第 3 条是**字节**。声明说它是二进制时
// 不该因为「这段二进制碰巧是合法 UTF-8」就改判文本（控制字符会破坏 JSON 契约）；
// 声明缺省（没有 Content-Type）时不再默认二进制——缺省是「没有声明」，不是
// 「二进制证据」，此时 utf8.Valid + 控制字节闸门是最后一道判据（非法字节与裸
// C0 绝不进 JSON string）。
//
// utf8.Valid 是全字节严格校验（含超长编码、代理对、截断序列）。
func rawEncodingFor(body []byte, contentType, contentEncoding string) string {
	if enc := strings.ToLower(strings.TrimSpace(contentEncoding)); enc != "" && enc != "identity" {
		return domain.ProbeRawEncodingBase64
	}
	if ct := strings.ToLower(strings.TrimSpace(contentType)); ct != "" && !textContentType(ct) {
		return domain.ProbeRawEncodingBase64
	}
	if utf8.Valid(body) && !hasBinaryControlBytes(body) {
		return domain.ProbeRawEncodingUTF8
	}
	return domain.ProbeRawEncodingBase64
}

// textContentType 判断（已 trim+lower 的）Content-Type 是否属于文本族。
//
// 这是白名单而不是二进制黑名单：黑名单永远补不完（application/x-gzip、x-tar、
// x-7z-compressed……），漏一个就意味着某段二进制因为「恰好是合法 UTF-8」被当
// 文本送进 JSON。反过来文本类型可枚举：只有 text/* 与 JSON/XML/YAML/SSE/JS/
// 表单这几族有「逐字可读」的意义。判错方向也是安全的——多标 base64 只让客户端
// 多解一层，标错 utf8 却会毁原文。
func textContentType(ct string) bool {
	return strings.HasPrefix(ct, "text/") ||
		strings.Contains(ct, "json") ||
		strings.Contains(ct, "xml") ||
		strings.Contains(ct, "yaml") ||
		strings.Contains(ct, "event-stream") ||
		strings.Contains(ct, "javascript") ||
		strings.Contains(ct, "x-www-form-urlencoded")
}

// hasBinaryControlBytes 单遍判断 body 是否含 NUL 或 C0 控制字符（`\t`/`\n`/`\r`
// 除外）。合法 JSON/SSE 不含裸 C0（`\u0000` 是 6 个 ASCII 字节），故零误伤。
//
// ASCII 快路径直接判定，非 ASCII 才走 utf8.DecodeRune 慢路径；零分配、单遍
// （不是「先扫一遍再查一次」）。非法 UTF-8 字节在这里不重复判定——调用方的
// utf8.Valid 已经拦住它们。
func hasBinaryControlBytes(body []byte) bool {
	for i := 0; i < len(body); {
		b := body[i]
		if b < utf8.RuneSelf {
			if b < ' ' && b != '\t' && b != '\n' && b != '\r' {
				return true
			}
			i++
			continue
		}
		_, size := utf8.DecodeRune(body[i:])
		if size <= 1 {
			// 非法首字节：交给 utf8.Valid 的判据，这里只前进一个字节。
			i++
			continue
		}
		i += size
	}
	return false
}

// ---- 请求载荷（spec §5.1 最小形态；字段顺序稳定） ----

type probeMessage struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

type probeInputText struct {
	Type string `json:"type"`
	Text string `json:"text"`
}

type probeInputContent struct {
	Role    string           `json:"role"`
	Content []probeInputText `json:"content"`
}

type chatProbePayload struct {
	Model     string         `json:"model"`
	Messages  []probeMessage `json:"messages"`
	MaxTokens int            `json:"max_tokens"`
	Stream    bool           `json:"stream"`
}

type responsesProbePayload struct {
	Model           string              `json:"model"`
	Input           []probeInputContent `json:"input"`
	MaxOutputTokens int                 `json:"max_output_tokens"`
	Stream          bool                `json:"stream"`
}

type anthProbePayload struct {
	Model     string         `json:"model"`
	MaxTokens int            `json:"max_tokens"`
	Messages  []probeMessage `json:"messages"`
}

func staticPayload(format domain.RequestFormat, model, input string) []byte {
	switch format {
	case domain.FormatOpenAIChat:
		b, _ := json.Marshal(chatProbePayload{
			Model:     model,
			Messages:  []probeMessage{{Role: "user", Content: input}},
			MaxTokens: domain.ProbeDefaultOutputTokens,
		})
		return b
	case domain.FormatOpenAIResponses, domain.FormatOpenAIResponsesWS:
		b, _ := json.Marshal(responsesProbePayload{
			Model: model,
			Input: []probeInputContent{{
				Role:    "user",
				Content: []probeInputText{{Type: "input_text", Text: input}},
			}},
			MaxOutputTokens: domain.ProbeDefaultOutputTokens,
		})
		return b
	case domain.FormatAnthropic:
		b, _ := json.Marshal(anthProbePayload{
			Model:     model,
			MaxTokens: domain.ProbeDefaultOutputTokens,
			Messages:  []probeMessage{{Role: "user", Content: input}},
		})
		return b
	case domain.FormatGemini:
		// 模型名**不进** body（在路径里，由 ExpandUpstreamPath 展开）：这是 gemini
		// 与其余三格式的唯一形态差异。
		b, _ := json.Marshal(geminiProbePayload{
			Contents: []geminiProbeContent{{
				Role:  "user",
				Parts: []geminiProbePart{{Text: input}},
			}},
			GenerationConfig: geminiProbeConfig{MaxOutputTokens: domain.ProbeDefaultOutputTokens},
		})
		return b
	default:
		return nil
	}
}

// geminiProbePayload gemini 探测体的最小形态（spec §4.7）：单条 user text +
// 输出上限。不含 system/tools/thinking——探测只判「这个模型在这个账号上能不能
// 给出可展示输出」。
type geminiProbePayload struct {
	Contents         []geminiProbeContent `json:"contents"`
	GenerationConfig geminiProbeConfig    `json:"generationConfig"`
}

type geminiProbeContent struct {
	Role  string            `json:"role"`
	Parts []geminiProbePart `json:"parts"`
}

type geminiProbePart struct {
	Text string `json:"text"`
}

type geminiProbeConfig struct {
	MaxOutputTokens int `json:"maxOutputTokens"`
}

// ---- 成功判定（spec §5.2；与抽取面同一份判据） ----

// validateStatic 是文本四格式（chat/responses/anthropic）的成功判定，定义只有
// 一条：**抽到了非空可展示输出**。它直接复用抽取面（extractStaticPreview），
// 不再另写一遍字段判据——校验面与抽取面必须是同一个元素，否则「Success=true 但
// output_preview 为空」会让规则的 expect_regex 必然失败。
//
// 空 body / 超深 JSON / 非法 JSON 的拒绝也只在抽取面保留一份（那里返回空串）。
func validateStatic(format domain.RequestFormat, body []byte) bool {
	return extractStaticPreview(format, body) != ""
}

// ---- SSE 事件块解析（spec §5.1/§5.2） ----

// sseDone 是 SSE 的 `[DONE]` 哨兵（线上以 data 字段给出）。
var sseDone = []byte("[DONE]")

// sseLineEmpty 只把真正的空行（`\n` 或 `\r\n`）视为事件分隔；仅含空白的行
// 属于事件内容（spec §5.1/§5.2，A20）。
func sseLineEmpty(line []byte) bool {
	if len(line) > 0 && line[len(line)-1] == '\n' {
		line = line[:len(line)-1]
	}
	if len(line) > 0 && line[len(line)-1] == '\r' {
		line = line[:len(line)-1]
	}
	return len(line) == 0
}

// codexBodyScan 是一次 200 body 增量扫描的结果——**只装事实，不装结论**。
//
// body 供调用方返回/截断，err 是读取错误（传输失败），overflow 表示超过
// 2 MiB（含 +1 探测字节）。terminal/declared/terminalName/noOutput/success/
// preview/data 是首个终态事件的**原始事实**：扫描器拿不到 status 与响应头，
// 因此不在这里建 UpstreamDecl（分类唯一落点是 codexScanOutcome）。
type codexBodyScan struct {
	body     []byte
	overflow bool
	err      error
	// terminal 收到终态事件；零值（终态前 EOF）必须由出口判定拦下。
	terminal bool
	// declared 终态事件显式声明失败（事件名或 data.type 为 error/response.failed）。
	declared bool
	// terminalName 终态事件名（`event:` 行；无事件名时为空），供 extractDecl 判声明。
	terminalName string
	// noOutput 终态但没有可用输出（response.incomplete / completed 无 output）。
	noOutput bool
	// success 终态且带可用输出（response.completed + output[0] 是对象）。
	success bool
	// preview 成功终态的文本投影（允许为空）。
	preview string
	// data 终态事件的原始 data，Detail 用它过白名单（errorCodeDetail）。
	data []byte
}

// scanCodexBody 增量读取 200 body，在**真正空行事件边界**（或 EOF）判定终态：
// response.completed / response.failed / error 时立即返回；总量上限 2 MiB+1
// （到限即停，由调用方判溢出）。扫描用索引循环（bytes.IndexByte）而不是
// bytes.Split/ReadBytes：2 MiB 纯换行 body 不能产生百万级行头/行缓冲分配。
// 事件在 buf 内以 [eventStart, lineEnd) 表示，只在边界解析一次——既不会把多行
// 事件的首行误当完整事件截断，也避免逐行重解析的二次放大。
//
// body 的 Close 由 sdkbridge.StreamBodyOnce 负责；本函数只读。
func scanCodexBody(rc io.Reader) codexBodyScan {
	return scanCodexBodyLimit(rc, int64(domain.ProbeMaxBodyBytes)+1, true)
}

func scanCodexBodyLimit(rc io.Reader, limit int64, enforceMax bool) codexBodyScan {
	var scan codexBodyScan
	var buf bytes.Buffer
	chunk := make([]byte, 32*1024)
	eventStart, lineStart, scanFrom := 0, 0, 0

	evaluate := func(end int) bool {
		terminal, declared, noOutput, success, terminalName, preview, data := evaluateSSEBlock(buf.Bytes()[eventStart:end])
		if !terminal {
			return false
		}
		scan.body = buf.Bytes()[:end]
		if enforceMax {
			scan.overflow = len(scan.body) > domain.ProbeMaxBodyBytes
		}
		scan.terminal = true
		scan.declared = declared
		scan.terminalName = terminalName
		scan.noOutput = noOutput
		scan.success = success
		scan.preview = preview
		scan.data = data
		return true
	}
	for {
		room := limit - int64(buf.Len())
		if room <= 0 {
			break
		}
		readBuf := chunk
		if int64(len(readBuf)) > room {
			readBuf = readBuf[:room]
		}
		n, readErr := rc.Read(readBuf)
		if n > 0 {
			_, _ = buf.Write(readBuf[:n])
			data := buf.Bytes()
			// scanFrom 只在换行边界推进；未完成的尾行这里只扫新增字节，
			// 不会每块从 lineStart 重扫（2 MiB 单行 + 1 KiB 块不再是 O(n²)）。
			// lineStart 保留未完成行的起点，空白行判定不看被块边界切开的尾巴。
			for scanFrom < len(data) {
				idx := bytes.IndexByte(data[scanFrom:], '\n')
				if idx < 0 {
					scanFrom = len(data)
					break
				}
				lineEnd := scanFrom + idx + 1
				if sseLineEmpty(data[lineStart:lineEnd]) {
					// 空行 = 事件块结束；此时事件已完整收齐，可判定终态。
					if evaluate(lineEnd) {
						// 只返回到终态空行为止的字节：同一次 read 的预读尾巴
						// 不得把有效终态误判成 2 MiB 溢出。
						return scan
					}
					eventStart = lineEnd
				}
				lineStart = lineEnd
				scanFrom = lineEnd
			}
		}
		if readErr != nil {
			if !errors.Is(readErr, io.EOF) {
				scan.body = buf.Bytes()
				scan.err = readErr
				return scan
			}
			// EOF 也是事件边界（无尾随空行）。
			if evaluate(len(buf.Bytes())) {
				return scan
			}
			scan.body = buf.Bytes()
			if enforceMax {
				scan.overflow = len(scan.body) > domain.ProbeMaxBodyBytes
			}
			return scan
		}
	}
	scan.body = buf.Bytes()
	if enforceMax {
		scan.overflow = len(scan.body) > domain.ProbeMaxBodyBytes
	}
	return scan
}

// evaluateSSEBlock 解析一个完整 SSE 事件块并返回**事实**（终态、声明、无输出、
// 成功、终态事件名、preview、终态 data），不做分类：判定表只有
// domain.UpstreamDecl 一份，本函数拿不到 status/hdr，因此不建 decl。
//
// 六条终态枚举穷尽、按序首中即定：
//
//  1. 事件名 ∈ {error, response.failed} 或 data.type ∈ 同名集合 ⇒ 终态 + 声明
//     （失败事件名优先：即使 data 为空、[DONE]、非 JSON 或自相矛盾
//     （type=completed）也是失败，不得静默放过让后续 completed 覆盖）；
//  2. response.incomplete ⇒ 终态 + 无输出（截断不是流断）；
//  3. response.completed 且 response.output 是数组、output[0] 是对象 ⇒ 成功
//     （preview 允许为空——「成功 ≠ preview 非空」）；
//  4. response.completed 其余 ⇒ 终态 + 无输出；
//  5. data 为空 / [DONE] ⇒ 非终态；
//  6. 非 JSON / 超深 JSON ⇒ 非终态。
//
// `type` 为空时取事件名（保持既有 `typ = name` 语义）；行 2/3/4 **不得**调用
// extractDecl——声明只在行 1 才有。
func evaluateSSEBlock(block []byte) (terminal, declared, noOutput, success bool, terminalName, preview string, data []byte) {
	var (
		name    string
		single  []byte
		hasData bool
		multi   bool
		joined  bytes.Buffer
	)
	for start := 0; start < len(block); {
		lineEnd := bytes.IndexByte(block[start:], '\n')
		var line []byte
		if lineEnd < 0 {
			line = block[start:]
			start = len(block)
		} else {
			line = block[start : start+lineEnd+1]
			start += lineEnd + 1
		}
		if sseLineEmpty(line) {
			continue
		}
		// 行首空白与终态检测使用同一规则：` data:` 也是 data 字段，不能被一边
		// 忽略、另一边当内容（否则同一事件在两边语义不同）。
		field := bytes.TrimSpace(line)
		switch {
		case bytes.HasPrefix(field, []byte("event:")):
			name = string(bytes.TrimSpace(field[len("event:"):]))
		case bytes.HasPrefix(field, []byte("data:")):
			chunk := bytes.TrimSpace(field[len("data:"):])
			if !hasData {
				single, hasData = chunk, true
				continue
			}
			if !multi {
				multi = true
				joined.Reset()
				joined.Write(single)
			}
			// 与 SSE 规范一致：多行 data 以 '\n' 合并（空行也参与分隔）。
			if joined.Len() > 0 {
				joined.WriteByte('\n')
			}
			joined.Write(chunk)
		}
	}
	data = single
	if multi {
		data = joined.Bytes()
	}
	// 行 1（事件名）先于行 5（空 data）：失败事件名不需要可解析的 data。
	if name == "error" || name == "response.failed" {
		return true, true, false, false, name, "", data
	}
	// 行 2 的事件名入口同样先于空 data：`event: response.incomplete` 没有 data
	// 也仍是「有输出但不完整」的终态，不能退回 EOF 的 stream failed。data 原样
	// 带出供 Detail 过白名单（errorCodeDetail 自己守深度/合法性）。
	if name == "response.incomplete" {
		return true, false, true, false, name, "", data
	}
	if len(data) == 0 || bytes.Equal(data, sseDone) {
		return false, false, false, false, "", "", nil
	}
	// 深层嵌套事件在 gjson 之前丢弃（线性深度守卫）。
	if !domain.ShallowJSON(data, domain.ProbeMaxJSONDepth) || !gjson.ValidBytes(data) {
		return false, false, false, false, "", "", nil
	}
	typ := gjson.GetBytes(data, "type").String()
	if typ == "" {
		typ = name
	}
	switch typ {
	case "error", "response.failed":
		return true, true, false, false, name, "", data
	case "response.incomplete":
		// 上游按 max_output_tokens 截断：这是「有输出但不完整」，不是传输故障。
		// 归 noOutput（出口 → NoUsableOutput），而不是声明失败——它既不是流断了，
		// 也不是账号有问题。少了这条分支，incomplete 会落进「非终态」读到 EOF，
		// 错误文案被固定成 stream failed，健康账号因此被误判。
		return true, false, true, false, name, "", data
	case "response.completed":
		response := gjson.GetBytes(data, "response")
		output := response.Get("output")
		if output.IsArray() && output.Get("0").IsObject() {
			// 成功与预览同源：extractResponsesPreview 对 output_text 优先、
			// output[].content[].output_text 兜底，与静态 responses 面一致。
			return true, false, false, true, name, extractResponsesPreview(response), data
		}
		return true, false, true, false, name, "", data
	default:
		return false, false, false, false, "", "", nil
	}
}

// codexScanOutcome 是 codex 族失败出口的**唯一**判定实现：扫描器只报事实，
// 这里按五段严格按序给出 (errMsg, detail)。probeCodex 与 validateCodexSSE 共用。
//
// 第 2 段先于第 3 段是硬约束：decl 只在有终态声明时才存在；incomplete /
// completed-无输出两支不置 declared，因此它们走第 4 段。零值 scan（终态前 EOF）
// 必须在第 2 段拦下，绝不进判定表——否则序 1（Status==0）会把它判成传输失败。
func codexScanOutcome(scan codexBodyScan, status int, hdr http.Header) (errMsg, detail string) {
	if scan.success {
		return "", ""
	}
	if !scan.terminal {
		return domain.ProbeErrorStreamFailed, ""
	}
	if scan.declared {
		d := extractDecl(status, scan.terminalName, scan.data, hdr)
		return d.ProbeError(), errorCodeDetail(scan.data)
	}
	if scan.noOutput {
		return domain.ProbeErrorNoUsableOutput, errorCodeDetail(scan.data)
	}
	return domain.ProbeErrorStreamFailed, ""
}

// validateCodexSSE 是完整 body 校验入口，复用同一增量扫描器与同一出口判定
// （不保留第二份行/字段/终态解析，也不保留第二份分类）。仅测试与对已读 body
// 的诊断使用；它没有真实响应头，故 hdr 传 nil，status 传 200。
func validateCodexSSE(body []byte) (bool, string, string) {
	// 多留 1 字节让 scanner 看到 EOF；否则完整 body 恰好等于 limit 时会在
	// room<=0 退出，EOF 边界事件（无尾随空行）永远不会被评估。
	scan := scanCodexBodyLimit(bytes.NewReader(body), int64(len(body))+1, false)
	if scan.err != nil {
		return false, domain.ProbeErrorRequestFailed, ""
	}
	if scan.overflow {
		return false, domain.ProbeErrorBodyTooLarge, ""
	}
	// 成功与失败同源：codexScanOutcome 的第一段就是 `scan.success`，这里不再
	// 维护第二份「成功早退」（两份判据迟早会漂）。
	errMsg, detail := codexScanOutcome(scan, http.StatusOK, nil)
	return scan.success, errMsg, detail
}

// ---- 失败分类（根 AGENTS.md 反模式 7：结果/日志不回显上游自由文本） ----
//
// 状态码 + 声明的分类**只有一个落点**：domain.UpstreamDecl（Class/ProbeError）。
// 旧的 classifyUpstreamStatus 已删除——它把「状态码」与「上游声明」当成两个
// 事实空间，同一事实（authentication_error）于是因承载形态（200 错误信封 vs
// 401）得到不同结论。本包只负责把承载提取成 UpstreamDecl（extractDecl）。

// probeErrorCodes 是唯一允许回显的公开错误码集合（spec §5.2 的有限表，lowercase
// snake）。上游可把别家 key / 内部请求 id 塞进 error.code/error.type，因此只认
// 表内命中值；表外值（含任意形态）一律丢弃，绝不做形态正则放行。
var probeErrorCodes = map[string]struct{}{
	"invalid_request_error":      {},
	"invalid_api_key":            {},
	"model_not_found":            {},
	"context_length_exceeded":    {},
	"rate_limit_exceeded":        {},
	"rate_limit_error":           {},
	"insufficient_quota":         {},
	"server_error":               {},
	"api_error":                  {},
	"overloaded_error":           {},
	"authentication_error":       {},
	"permission_error":           {},
	"not_found_error":            {},
	"request_too_large":          {},
	"content_policy_violation":   {},
	"usage_not_included":         {},
	"invalid_prompt":             {},
	"model_not_supported":        {},
	"unsupported_model":          {},
	"billing_hard_limit_reached": {},
	"account_deactivated":        {},
}

// FinalizePreview applies the shared preview pipeline (sanitize + 64 KiB UTF-8
// truncation) so callers outside this package cannot forget the cap. The bool
// reports whether the 64 KiB cap actually cut the preview, so a caller can
// surface it as domain.ProbeResult.PreviewTruncated.
func FinalizePreview(s string) (string, bool) {
	if s == "" {
		return "", false
	}
	return truncateBytes(sanitizePreview(s), domain.ProbePreviewMaxLen)
}

// ErrorCodeDetail returns code=<value> only for a code in the finite public
// allowlist; everything else (including empty) is dropped.
func ErrorCodeDetail(code string) string {
	if _, ok := probeErrorCodes[code]; !ok {
		return ""
	}
	return "code=" + code
}

// errorCodeDetail 只从上游错误对象提取**内置有限公开表**内的 error.code/
// error.type，以 code=<value> 返回；message/原始 JSON/其他文本/表外 code 一律
// 丢弃。
func errorCodeDetail(body []byte) string {
	if len(body) == 0 || !domain.ShallowJSON(body, domain.ProbeMaxJSONDepth) || !gjson.ValidBytes(body) {
		return ""
	}
	for _, path := range []string{"error.code", "error.type", "response.error.code", "response.error.type"} {
		v := gjson.GetBytes(body, path)
		if v.Type != gjson.String {
			continue
		}
		if detail := ErrorCodeDetail(v.String()); detail != "" {
			return detail
		}
	}
	return ""
}

// isTimeoutError 覆盖 ctx deadline、客户端超时与 net.Error.Timeout。
func isTimeoutError(err error) bool {
	if errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	var ne net.Error
	return errors.As(err, &ne) && ne.Timeout()
}

// isMalformedLocationError 识别 Go http.Client 解析重定向 Location 失败时返回
// 的特定错误：*url.Error 包裹 "failed to parse Location header"。只有这一种
// redirect 解析错误归为 cross-origin 阻止；host/URL 文本里出现 "redirect" 的
// 普通传输失败不得误分类。
func isMalformedLocationError(err error) bool {
	var uerr *url.Error
	if !errors.As(err, &uerr) || uerr.Err == nil {
		return false
	}
	return strings.HasPrefix(uerr.Err.Error(), "failed to parse Location header")
}

// classifyTransportError 把传输层错误归一为固定文案；originGuard 拒绝与
// malformed Location 解析失败记 cross-origin 阻止，绝不回显 URL/Location/
// 底层错误文本。
func classifyTransportError(err error) string {
	if err == nil {
		return domain.ProbeErrorRequestFailed
	}
	if isTimeoutError(err) {
		return domain.ProbeErrorTimedOut
	}
	if errors.Is(err, context.Canceled) {
		return domain.ProbeErrorCanceled
	}
	if errors.Is(err, errBlockedOrigin) || isMalformedLocationError(err) {
		return domain.ProbeErrorBlockedRedirect
	}
	return domain.ProbeErrorRequestFailed
}

// ---- 截断（spec §5.2/§6） ----

// truncateBytes 按 max 字节截断到 UTF-8 边界。第二个返回值表示是否真的截断：
// 预览消费者需要它（截断是主动丢数据，规则据此降级为不可判定），而 error/detail
// 的调用点丢弃它——它们的上限远大于固定文案，截断不构成信号。
//
// 返回的字符串与入参共享底层数组（不回退到 `s[:max]` 就复制），因此不引入新拷贝。
func truncateBytes(s string, max int) (string, bool) {
	if len(s) <= max {
		return s, false
	}
	s = s[:max]
	for len(s) > 0 && !utf8.ValidString(s) {
		s = s[:len(s)-1]
	}
	return s, true
}
