// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package domain

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/is7qin/c3api/internal/credential"
	"github.com/is7qin/c3api/pkg/egressapi"
)

// account-model-test（单账号单模型探测）的共享数据形状与硬上限。探测本身是
// 只读诊断观测：不落库、不计费、不进调度/规则/失败统计。service 负责组装与
// 校验，internal/probe 负责执行，internal/sdkbridge 只承载 codex SDK 机制。
const (
	// ProbeMaxBodyBytes 上游响应体硬上限（2 MiB）。transport 层对非 2xx 截断到
	// 这里；2xx 允许读取到 +1 字节以发现溢出（见 internal/probe 的 capTransport
	// 与 codex 扫描器）。文本/SSE/search 使用本上限。
	ProbeMaxBodyBytes = 2 << 20
	// ProbeMaxImageResponseBytes images 生图响应体上限（8 MiB）。dall-e-* 请求
	// response_format=b64_json；gpt-image-* 等模型默认返回 b64_json（不支持该
	// 参数）。4 MiB 图片 base64 后约 5.33 MiB；2 MiB 会把正常生图结果误判为
	// response exceeds 2 MiB。8 MiB 覆盖单张 4 MiB 图片 + JSON 包装，同时仍为
	// 并发探测保留硬上限。
	ProbeMaxImageResponseBytes = 8 << 20
	// ProbeTimeout 单次探测总期限（常量，不开配置键）。只由 service 在探测入口
	// 创建，prober 不再自行包一层。32000 输出 token 的推理模型可能远超 30s；
	// 期限的作用是给一次探测封顶，而不是衡量模型快慢。
	ProbeTimeout = 120 * time.Second
	// ProbeMaxConcurrency 进程内探测执行槽上限（service 准入；多实例不协调）。
	ProbeMaxConcurrency = 4
	// ProbeMaxWaiters 等待执行槽的请求上限：超出立即返回 probe busy，避免
	// 无限 waiter 各自保留请求体/模型串造成内存放大。
	ProbeMaxWaiters = 16
	// ProbeMaxModelLen 请求模型名最大字节数：通配模板允许自由输入，必须在上游
	// 组装/排队前限制长度（否则 1 MiB 模型串可被大量请求保留）。
	ProbeMaxModelLen = 256
	// ProbeErrorMaxLen / ProbeDetailMaxLen 结果文本截断上限（分类/错误码收敛后截断）。
	ProbeErrorMaxLen  = 1024
	ProbeDetailMaxLen = 2048
	// ProbeMaxJSONDepth 上游 JSON 深度上限（spec §5.2）。gjson.ValidBytes/
	// GetBytes 对 `{`/`[` 按层递归，2 MiB 的深层嵌套可耗尽数百 MB 内存；任何
	// 上游 body / SSE 事件在交给 gjson 前必须先经 ShallowJSON 线性扫描。
	ProbeMaxJSONDepth = 128
	// ProbeMaxInputLen 探测自定输入的 UTF-8 **字节**上限（schema maxLength 同值、
	// 运行时按字节而非 rune 校验）。
	ProbeMaxInputLen = 8192
	// ProbeMaxRequestBytes 探测端点请求体上限（8 MiB；其他管理端点仍走 1 MiB）。
	ProbeMaxRequestBytes = 8 << 20
	// ProbeMaxImageSourceBytes image_url 字符串的 UTF-8 字节上限（6 MiB）。
	ProbeMaxImageSourceBytes = 6 << 20
	// ProbeMaxImageBytes edits 取图原始字节上限与图片预览合计上限（4 MiB；
	// 单张预览解码上限复用 ProbeMaxBodyBytes=2 MiB）。
	ProbeMaxImageBytes = 4 << 20
	// ProbePreviewMaxLen output_preview 截断上限（64 KiB，UTF-8 边界）。
	ProbePreviewMaxLen = 64 << 10
	// ProbeMaxImagePreviews image_previews 最多张数（4）。
	ProbeMaxImagePreviews = 4
	// ProbeDefaultOutputTokens 探测请求的输出 token 上限。探测用于「问一个问题、
	// 看模型答什么」：16 个 token 会让任何需要推理的问题在推理阶段就被截断，
	// 健康账号因此被判失败。codex 族无法设该值（SDK 白名单不含
	// max_output_tokens）——codex 单次探测的输出成本只受 ProbeTimeout 约束。
	ProbeDefaultOutputTokens = 32000
)

// 探测 image mode（openai-images 的 wire 取值）。service 校验后写入 ProbeSpec；
// 其他格式恒为空。
const (
	ProbeImageModeGenerations = "generations"
	ProbeImageModeEdits       = "edits"
)

// 探测缺省输入：input 缺省或显式 null 时按格式（images 再按 mode）取默认值。
const (
	ProbeDefaultInputText   = "hi"
	ProbeDefaultInputImages = "A simple red apple on a white table"
	ProbeDefaultInputEdits  = "Turn this image into a watercolor painting"
	ProbeDefaultInputSearch = "OpenAI"
)

// 探测结果的固定分类文案。service（准入/期限/凭据早退）与 internal/probe
// （传输/上游/流式）共用这一份词表；结果与日志不得出现表外动态文本。
const (
	ProbeErrorRequestFailed     = "probe request failed"
	ProbeErrorTimedOut          = "probe timed out"
	ProbeErrorCanceled          = "probe canceled"
	ProbeErrorBusy              = "probe busy"
	ProbeErrorBlockedRedirect   = "probe blocked cross-origin redirect"
	ProbeErrorUpstreamRedirect  = "upstream redirect rejected"
	ProbeErrorUpstreamAuth      = "upstream rejected credentials"
	ProbeErrorUpstreamNotFound  = "upstream endpoint or model not found"
	ProbeErrorUpstreamRateLimit = "upstream rate limited"
	ProbeErrorUpstreamRejected  = "upstream rejected request"
	// ProbeErrorUpstreamNotIncluded 是「计划未含该模型」（`usage_not_included`）的固定
	// 文案。刻意**不含** `rate limited`：这条结论不是限流，重试不会变。
	// 41 字节 < 两个 token-expired 文案（各 47 字节）⇒ ProbeRuleReasonMaxLen 的
	// 「最长一条」前提不变。
	ProbeErrorUpstreamNotIncluded = "upstream plan does not include this model"
	ProbeErrorUpstream            = "upstream error"
	ProbeErrorNoUsableOutput      = "upstream response missing usable output"
	ProbeErrorStreamFailed        = "upstream stream failed"
	ProbeErrorBodyTooLarge        = "response exceeds 2 MiB"
	ProbeErrorImageBodyTooLarge   = "response exceeds 8 MiB"
	ProbeErrorCodexTokenExpired   = "codex access token expired; re-run device login"
	// ProbeErrorSIWCTokenExpired 与上一条同族：本地 `codex_oauth_expires_at` 是**唯一**
	// 过期判据（§5.3），到期即返回、不发网络请求。文案与上一条等长（47 字节），
	// 因此 ProbeRuleReasonMaxLen 的「最长一条」口径不变。
	ProbeErrorSIWCTokenExpired = "siwc access token expired; re-login the account"
	// 图片取图/输入校验固定文案（不得拼入 image_url/原始值——错误路径绝不回显
	// 请求字段）。取图失败时 status_code=0。
	ProbeErrorImageFetchFailed    = "probe image fetch failed"
	ProbeErrorImageInvalid        = "probe image invalid"
	ProbeErrorImageTooLarge       = "probe image exceeds 4 MiB"
	ProbeErrorInputEmpty          = "probe input is empty"
	ProbeErrorInputTooLarge       = "probe input exceeds 8192 bytes"
	ProbeErrorImageModeInvalid    = "probe image mode invalid"
	ProbeErrorImageModeUnexpected = "probe image mode unexpected"
	ProbeErrorImageURLRequired    = "probe image url required"
	ProbeErrorImageURLInvalid     = "probe image url invalid"
	ProbeErrorImageURLTooLarge    = "probe image url exceeds 6 MiB"
)

// ProbeTokenExpiredError 是「本地过期列已过期」这条结论的**唯一投影点**：登录专属的
// 两条通道（codex-oauth / siwc）静态探测同形——凭据材料同为 oauth 列组、同样不能
// 刷新（刷新会轮换 RT 而探测不落库）——只有固定文案不同，因为续期动作不同
// （codex 重跑设备码，siwc 重新登录）。
//
// 为什么投影放在 domain 而不是调用方：`internal/service` 与 `internal/probe` 都要给
// 这条结论取文案，各自写一次 `if t == TypeSIWC { … }` 就是第二份判据；词表本来就在
// 本文件，投影与词表同行才不会分叉。非登录专属类型不会走到这里（service 的凭据分支
// 只对 codex 族展开），返回 codex 文案是保守方向：它描述的是"该凭据已过期"。
func ProbeTokenExpiredError(t credential.Type) string {
	if t == credential.TypeSIWC {
		return ProbeErrorSIWCTokenExpired
	}
	return ProbeErrorCodexTokenExpired
}

// ProbeErrorAvailability 把固定错误分类映射成 availability 三态（spec §5.2）。
//
// 口径是「**确定性、重试也不会变的账号/端点事实**」：
//
//	false   —— 凭据被拒/端点或模型不存在/请求被拒/重定向/我方 origin 拦截/
//	           凭据过期/upstream error。这些事实换一次重试也一样，可以据此说
//	           「这个账号此刻不能当这个端点用」。BlockedRedirect 与
//	           UpstreamRedirect 同族，都是 base_url 配错的确定性症状；
//	           CodexTokenExpired / SIWCTokenExpired 都是确定性凭据事实（本地过期列
//	           已过期，重试不会变）。upstream error 的**输入面**
//	           由 UpstreamDecl.Class() 序 11/13/15 决定：5xx（无族键、无时间界）、
//	           2xx≠200 / 1xx、裸声明（无族键、无时间界）、服务端故障族命中
//	           （未被前序状态/族键/时间界命中时）。
//	unknown —— 其余 20 条：超时/取消/繁忙/限流/计划未含该模型/流式失败/无可用输出/
//	           响应体或输入超限/图片取图与校验类/输入为空。它们回答的是「这次没测
//	           出来」或「换个模型/升级计划才行」，不「这个账号坏了」。把它们当
//	           false 会制造一批看起来坏掉的账号。
//
// 表外值（含空串）一律 unknown：availability=false 是**会被聚合进账号条件**的
// 断言，任何新增常量都必须在这里显式登记才能获得 false 语义，漏登记只会退化成
// 「暂不可判定」——这是唯一安全的默认值。穷举由
// TestObserveCoversProbeErrorVocabulary 逐常量钉住（它扫描 domain 包内**全部**
// 非测试 `*.go`，因此新文件里的常量绕不过这条裁决）。
func ProbeErrorAvailability(class string) string {
	switch class {
	case ProbeErrorUpstreamAuth,
		ProbeErrorUpstreamNotFound,
		ProbeErrorUpstreamRejected,
		ProbeErrorUpstream,
		ProbeErrorUpstreamRedirect,
		ProbeErrorBlockedRedirect,
		ProbeErrorCodexTokenExpired,
		ProbeErrorSIWCTokenExpired:
		return ProbeConditionStatusFalse
	case ProbeErrorRequestFailed,
		ProbeErrorTimedOut,
		ProbeErrorCanceled,
		ProbeErrorBusy,
		ProbeErrorUpstreamRateLimit,
		ProbeErrorUpstreamNotIncluded,
		ProbeErrorNoUsableOutput,
		ProbeErrorStreamFailed,
		ProbeErrorBodyTooLarge,
		ProbeErrorImageBodyTooLarge,
		ProbeErrorImageFetchFailed,
		ProbeErrorImageInvalid,
		ProbeErrorImageTooLarge,
		ProbeErrorInputEmpty,
		ProbeErrorInputTooLarge,
		ProbeErrorImageModeInvalid,
		ProbeErrorImageModeUnexpected,
		ProbeErrorImageURLRequired,
		ProbeErrorImageURLInvalid,
		ProbeErrorImageURLTooLarge:
		return ProbeConditionStatusUnknown
	default:
		return ProbeConditionStatusUnknown
	}
}

// ValidProbeImageMIME 校验会被写入 multipart part 头的图片 MIME：必须是
// image/<subtype>，且不得含 CR/LF 或其他 C0/DEL 控制字符。mime/multipart 会把
// Content-Type 原样写进 part 头，data URL 元数据里的 CRLF 可注入额外头。
// 允许 `;` 参数（调用方通常再经 mediaType 归一）。
func ValidProbeImageMIME(mime string) bool {
	if !strings.HasPrefix(strings.ToLower(mime), "image/") || len(mime) <= len("image/") {
		return false
	}
	for i := 0; i < len(mime); i++ {
		if mime[i] < 0x20 || mime[i] == 0x7f {
			return false
		}
	}
	return true
}

// ProbeContextError 把 ctx 错误归一为固定文案；其余错误按请求失败处理。
// 调用方必须先用它处理 context.Canceled/DeadlineExceeded，再走各自的传输
// 分类（例如 origin 阻止），避免 busy/上游分类掩盖取消。
func ProbeContextError(err error) string {
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		return ProbeErrorTimedOut
	case errors.Is(err, context.Canceled):
		return ProbeErrorCanceled
	default:
		return ProbeErrorRequestFailed
	}
}

// ProbeSpec 是 service **组装并校验完成后**交给探测执行器的全部事实：出站目标
// 只来自已存储的账号/模板配置（请求体与 query 不携带 URL/host/路径）。
type ProbeSpec struct {
	AccountID int64
	// TemplateID 只用于 aiclient Factory 的 URL 缓存键（模板 × base_url × path）。
	TemplateID     int64
	CredentialType credential.Type
	// Format 原样回显请求值。codex 族恒走 HTTP responses 语义（与 format 无关）。
	Format         RequestFormat
	RequestedModel string
	UpstreamModel  string
	// BaseURL 有效 base_url：模板值，账号非空 BaseURL 覆盖（静态族使用；
	// codex 族由 SDK 固定官方端点，不读它）。
	BaseURL string
	// Upstream 仅 custom 模板携带（template_ext 的 paths + request_patch，同一
	// 结构体指针，与快照 Template.Upstream 同形）；nil = 全部回落默认端点、无
	// 请求修饰。ext 行缺失在 service 已归为 nil。
	Upstream *TemplateUpstream
	// Credential 本次探测使用的静态 key 或 codex 访问令牌/PAT（只用于出站鉴权，
	// 不进入结果/日志；结果字段只有分类白名单与有限错误码）。
	Credential string
	// CodexAccountID codex 账号标识（ChatGPT-Account-ID 头；空 = 不发）。
	CodexAccountID string
	// Egress 已由 service 按 fail-closed 规则解析的出口规格（零值 = 直连）。
	Egress egressapi.Spec
	// Input 已 trim、已按字节校验的自定输入（缺省值由 service 填好；prober 不再
	// 取默认值，避免第二份默认表）。
	Input string
	// ImageMode/ImageURL 仅 openai-images 使用：service 已按 mode 完成三态与
	// scheme/长度校验（generations 恒空 URL；edits 恒非空 URL）。
	ImageMode string
	ImageURL  string
}

// ProbeResult 是探测结论（HTTP 200 恒返回本对象；success=false 不映射为
// 4xx/5xx）。Error/Detail 只含固定分类文案与有限公开错误码，并已截断。
//
// 它是规则引擎消费的**白名单**对象：绝不含原始 JSON/SSE/envelope。上游响应
// 原文由并列的 ProbeRawBody 承载（见 probe.Prober.ProbeWithRaw），**不进本
// 结构体**——原文是 2/8 MiB 级，放进每次探测的常驻结果会把并发内存从 64 KiB
// 级放大到 MiB 级，而且它是排障视图而非判定输入。
type ProbeResult struct {
	Success    bool
	LatencyMS  int64
	StatusCode int
	Format     RequestFormat
	// RequestedModel 客户端模型名；UpstreamModel 映射后的上游模型名。
	RequestedModel string
	UpstreamModel  string
	Error          string
	Detail         string
	// OutputPreview 成功响应按格式抽取的文本投影（已脱敏、≤64 KiB）；错误路径与
	// 图片格式恒为空。绝不含原始 JSON/SSE/envelope。
	OutputPreview string
	// PreviewTruncated 为 true 表示 OutputPreview 被 ProbePreviewMaxLen（64 KiB）
	// 截断。规则判定据此降级为「不可判定」——截断是我们主动丢数据，不得据此
	// 判账号失败。
	//
	// 它**不**表示上游响应体溢出 2/8 MiB：那种情况 Success 恒为 false，规则在
	// 第一步就判失败（reason 为该错误文案），根本读不到本字段。
	PreviewTruncated bool
	// ImagePreviews 仅图片格式 200 成功响应中通过 base64+魔数校验的
	// data:image/<mime>;base64,... 列表（最多 4 张，恒非 nil 返回给 handler）。
	ImagePreviews []string
}

// ProbeRawBody 是一次探测的原始响应体，只用于人工诊断回执（账号测试端点）。
//
// 它**不进入 ProbeResult**：ProbeResult 是规则引擎的输入，必须保持白名单契约
// （不落库、不写日志、不含上游自由文本）。本对象只由 probe.Prober.ProbeWithRaw
// 返回，调用方限人工测试路径，**绝不写日志、不落库**。
//
// Bytes 是未脱敏、未投影的上游响应体原文（codex 族为「到终态事件为止的 SSE
// 文本」，不是完整连接字节流——扫描在终态即停止读，见 spec-probe-dataplane §11）。
// Truncated 是本字段的**body 上限截断位**（文本 2 MiB / 图片 8 MiB），与
// ProbeResult.PreviewTruncated（64 KiB preview 截断）是两个不同的位，不得混用。
// Encoding 标记 Bytes 的承载形态（"utf8" | "base64"），由调用方决定如何呈现。
type ProbeRawBody struct {
	Bytes       []byte
	Encoding    string
	Truncated   bool
	ContentType string
}

// ProbeEcho 是原样回执里 request 段的来源：service 前处理**已经算好**的实际
// 出站参数（input 已按缺省填好、image_mode 已按三态归一）。它单独返回而不是
// 塞进 ProbeResult：后者是规则引擎的白名单对象，多一个字段就等于多一条规则
// 可见面；回显只服务人工排障。
type ProbeEcho struct {
	Model         string
	UpstreamModel string
	Format        RequestFormat
	Input         string
	ImageMode     string
}

// 原始响应体的编码标记（ProbeRawBody.Encoding；契约 AccountTestResponse.encoding
// 的 enum 唯一词表）。
const (
	ProbeRawEncodingUTF8   = "utf8"
	ProbeRawEncodingBase64 = "base64"
)

// ShallowJSON 线性、零分配地判断 b 的 `{`/`[` 嵌套深度是否不超过 maxDepth。
// 它正确跳过字符串字面量与转义（`"..."` 内的括号不计数），且不校验 JSON 是否
// 合法——调用方在 false 时必须按「不可用/非终态」处理，绝不能把上游可控的深层
// 嵌套交给 gjson 等递归解析器（2 MiB 的 `[` 可耗尽数百 MB 内存）。
func ShallowJSON(b []byte, maxDepth int) bool {
	depth := 0
	inString := false
	escaped := false
	for _, c := range b {
		if inString {
			switch {
			case escaped:
				escaped = false
			case c == '\\':
				escaped = true
			case c == '"':
				inString = false
			}
			continue
		}
		switch c {
		case '"':
			inString = true
		case '{', '[':
			depth++
			if depth > maxDepth {
				return false
			}
		case '}', ']':
			if depth > 0 {
				depth--
			}
		}
	}
	return true
}
