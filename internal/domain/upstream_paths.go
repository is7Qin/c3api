// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package domain

import (
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"strings"

	"github.com/is7qin/c3api/internal/credential"
)

// 自定义上游路径的键集合与默认尾段（spec account-model-test §4.2/§5.1）：
// **全仓唯一一份**——proxy 热路径、service 写面校验、探测执行三方共用本文件，
// 不得再抄第二份键表或默认端点。
//
// 默认值只是**端点尾段**，不含 /v1：base_url 是裸根约定（模板校验禁止以 /v1
// 结尾），/v1 是协议段，由 ResolveUpstreamPath 在「走内置端点」时拼一次。默认
// 值里不出现协议段，是因为它不属于配置面——custom 路径写什么就打什么，两者
// 互不影响。
//
// `UpstreamPathGemini`（spec chat-to-gemini §4.1，第 8 键）是**唯一带占位符的
// 键**：gemini 的模型名与动作都在路径里（`/v1beta/models/{model}:generateContent`），
// 静态尾段表表达不了，故它不进 `upstreamDefaultTails`（那张表是「静态尾段」，
// `probe_test.go:31` 断言恰好 7 键），默认值走 `UpstreamDefaultTplGemini`
// 模板 + `ExpandUpstreamPath` 展开。`v1beta` 是 gemini 自己的协议段，由模板
// 自带，展开器**不**再补 /v1。
const (
	UpstreamPathChat        UpstreamPathKey = "openai-chat"
	UpstreamPathResponses   UpstreamPathKey = "openai-responses"
	UpstreamPathResponsesWS UpstreamPathKey = "openai-responses-ws"
	UpstreamPathAnthropic   UpstreamPathKey = "anthropic"
	UpstreamPathSearch      UpstreamPathKey = "openai-search"
	UpstreamPathImagesGen   UpstreamPathKey = "openai-images.generations"
	UpstreamPathImagesEdits UpstreamPathKey = "openai-images.edits"
	UpstreamPathGemini      UpstreamPathKey = "gemini"
)

// UpstreamPathKey 是 template_ext.upstream_paths 的键类型（落库仍是原字符串）。
type UpstreamPathKey string

// 默认端点尾段（不含 /v1、不带前导斜杠；见上方注释）。
const (
	UpstreamDefaultTailChat        = "chat/completions"
	UpstreamDefaultTailResponses   = "responses"
	UpstreamDefaultTailResponsesWS = "responses"
	UpstreamDefaultTailAnthropic   = "messages"
	UpstreamDefaultTailSearch      = "alpha/search"
	UpstreamDefaultTailImagesGen   = "images/generations"
	UpstreamDefaultTailImagesEdits = "images/edits"
)

// upstreamDefaultTails 键 → 默认尾段（探测执行与 proxy 常量别名的同源表）。
var upstreamDefaultTails = map[UpstreamPathKey]string{
	UpstreamPathChat:        UpstreamDefaultTailChat,
	UpstreamPathResponses:   UpstreamDefaultTailResponses,
	UpstreamPathResponsesWS: UpstreamDefaultTailResponsesWS,
	UpstreamPathAnthropic:   UpstreamDefaultTailAnthropic,
	UpstreamPathSearch:      UpstreamDefaultTailSearch,
	UpstreamPathImagesGen:   UpstreamDefaultTailImagesGen,
	UpstreamPathImagesEdits: UpstreamDefaultTailImagesEdits,
}

// upstreamPathFormats 键 → 需要的格式（service 写面校验与 ext 读取共用的唯一
// 映射；两个 images 键都归 FormatOpenAIImages）。
var upstreamPathFormats = map[string]RequestFormat{
	string(UpstreamPathChat):        FormatOpenAIChat,
	string(UpstreamPathResponses):   FormatOpenAIResponses,
	string(UpstreamPathResponsesWS): FormatOpenAIResponsesWS,
	string(UpstreamPathAnthropic):   FormatAnthropic,
	string(UpstreamPathSearch):      FormatOpenAISearch,
	string(UpstreamPathImagesGen):   FormatOpenAIImages,
	string(UpstreamPathImagesEdits): FormatOpenAIImages,
	// gemini 的路径键归 FormatGemini：它既是该键的归属格式（request_patch 的
	// 格式层 / 探测面都按这个格式取），也是「第 8 键」唯一一处新增。
	string(UpstreamPathGemini): FormatGemini,
}

// UpstreamDefaultTplGemini gemini 上游路径**模板**（带两个占位符，不含前导
// 斜杠；展开见 ExpandUpstreamPath）。与 7 个静态尾段刻意分离：静态度量表是
// 「拼一次 /v1 + 尾段」，这里是「两次替换 + 补前导斜杠」，语义不同不可合并。
const UpstreamDefaultTplGemini = "v1beta/models/{model}:{action}"

// UpstreamPathFormat 键是否属于固定 8 键全集（7 个静态 + gemini 模板）；返回该键
// 绑定的请求格式。
func UpstreamPathFormat(key string) (RequestFormat, bool) {
	f, ok := upstreamPathFormats[key]
	return f, ok
}

// UpstreamDefaultTail 键的默认端点尾段（未知键返回空串）。
func UpstreamDefaultTail(key UpstreamPathKey) string {
	return upstreamDefaultTails[key]
}

// UpstreamPathKeyForFormat 文本四格式 → 自定义路径键（探测执行用）。images 按
// ImageMode 直接取 UpstreamPathImagesGen/Edits，search 直接取 UpstreamPathSearch，
// 都不经过本表（同一格式两端点，不能共用一个键）。
func UpstreamPathKeyForFormat(f RequestFormat) (UpstreamPathKey, bool) {
	switch f {
	case FormatOpenAIChat:
		return UpstreamPathChat, true
	case FormatOpenAIResponses:
		return UpstreamPathResponses, true
	case FormatOpenAIResponsesWS:
		return UpstreamPathResponsesWS, true
	case FormatAnthropic:
		return UpstreamPathAnthropic, true
	case FormatGemini:
		return UpstreamPathGemini, true
	}
	return "", false
}

// ResolveUpstreamPath 取该格式最终拼进 URL 的路径（单一实现：proxy 热路径与
// 探测执行都调用这里）。**nil 安全在唯一实现里**（spec §5.1）：up == nil、
// up.Paths == nil、非 custom 三种「未配置」形态走同一条默认分支，调用点零判断。
//
//   - custom 模板配置了该键 → **原样返回**：自定义路径就是用户对上游路径的完整
//     表达，这里不做任何补全/改写（"补 /v1" 是内置端点的协议适配，与 custom
//     无关；要打 /v1/x 就写 v1/x，要打 /x 就写 x）。
//   - 其余（非 custom，或 custom 未配置该键，或 up == nil）→ 内置默认端点：
//     "/v1/" + 尾段。裸根 base_url 下得 base/v1/chat/completions 等，与去 SDK
//     前逐字节一致。
//
// defaultTail 是调用方持有的默认尾段（proxy 以常量传入，探测以
// UpstreamDefaultTail(key) 传入）。
func ResolveUpstreamPath(ct credential.Type, up *TemplateUpstream, key UpstreamPathKey, defaultTail string) string {
	if ct == credential.TypeCustom && up != nil && up.Paths != nil {
		if v := up.Paths[string(key)]; v != "" {
			return v
		}
	}
	return "/v1/" + defaultTail
}

// UpstreamAction gemini 上游路径的 `{action}` 展开值（spec gemini-native-passthrough
// §5.3 S2 的 action 参数化）。
//
// 为什么不是 `stream bool`：`{action}` 的值域今天是三值，而布尔只能表达两值——
// `:countTokens` 不是"流式的变体"，它是第三个**动作**（非流式、不追加 `alt=sse`、
// 响应无 usageMetadata）。用布尔编码会让调用点把 countTokens 硬塞进
// `stream=false` 分支、把动作决策从展开器漏到每个调用点（spec §5.3.2 要求动作在
// 唯一展开器里展开）。
type UpstreamAction string

const (
	// UpstreamActionGenerateContent `:generateContent`（非流式）。
	UpstreamActionGenerateContent UpstreamAction = "generateContent"
	// UpstreamActionStreamGenerateContent `:streamGenerateContent`（流式；`alt=sse`
	// 由 proxy 的 geminiUpstreamPath 追加，不是本值的一部分）。
	UpstreamActionStreamGenerateContent UpstreamAction = "streamGenerateContent"
	// UpstreamActionCountTokens `:countTokens`（spec gemini-native-passthrough §5.3：
	// 直通真上游真 tokenizer；非流式、无 alt=sse）。
	UpstreamActionCountTokens UpstreamAction = "countTokens"
)

// UpstreamActionForStream 流式布尔 → 动作（**唯一**映射点）：既有 bool 入口
// `ExpandUpstreamPath` 只经这里取动作，别处不得再写一份 stream?stream:generate。
func UpstreamActionForStream(stream bool) UpstreamAction {
	if stream {
		return UpstreamActionStreamGenerateContent
	}
	return UpstreamActionGenerateContent
}

// ExpandUpstreamPath 既有 bool 入口：把 stream 归一成动作后委托**唯一展开器**
// `ExpandUpstreamPathAction`。
//
// 它保留的唯一理由是「既有调用点零行为变化」（spec gemini-native-passthrough
// §10/§12.1）：proxy 的三个 gemini 上游方向与探测执行都传 `stream bool`，改签名
// 会把动作决策的改动扩散到它们（probe 不在本切片路径所有权内）。薄包装只做一次
// `UpstreamActionForStream`，被内联后热路径的分配面与参数化之前逐位相同
// （`TestExpandUpstreamPathAllocsSingleString` 的「1 次结果分配」口径不变，
// `BenchmarkExpandUpstreamPathAction` 给出两个入口的 ns/alloc 对照）。
//
// 需要第三个动作（`:countTokens`）时**直接**调 `ExpandUpstreamPathAction`，
// 不要给本函数再加一个布尔。
func ExpandUpstreamPath(ct credential.Type, up *TemplateUpstream, model string, stream bool) string {
	return ExpandUpstreamPathAction(ct, up, model, UpstreamActionForStream(stream))
}

// geminiPathTemplate gemini 上游路径**模板决议的唯一实现**（custom 门 + 键名都在
// 这里，`ExpandUpstreamPathAction` 与 `UpstreamPathExpandsAction` 共用）：覆盖值
// 非空则用它，否则用默认模板。调用面不得自取 `up.Paths["gemini"]`——那会变成第二
// 份模板决议，两份判据漂移时「展开到什么」与「能不能展开这个动作」会互相矛盾。
func geminiPathTemplate(ct credential.Type, up *TemplateUpstream) string {
	if ct == credential.TypeCustom && up != nil && up.Paths != nil {
		if v := up.Paths[string(UpstreamPathGemini)]; v != "" {
			return v
		}
	}
	return UpstreamDefaultTplGemini
}

// UpstreamPathExpandsAction 报告 gemini 上游路径模板里**有没有** `{action}` 占位符
// （spec gemini-native-passthrough §14-E10）。
//
// 用途是 `:countTokens` 的 fail-closed 判据：custom 模板可以把动作写死
// （`v1beta/models/{model}:generateContent` 或静态的 `models/fixed:generateContent`），
// 这时第三个动作**根本无处可展开**——展开器会返回写死动作的路径，请求被当成
// generateContent 打到上游，而网关还在对外宣称支持 countTokens。模板形态在写面
// （ValidateUpstreamPath）只校验字符集/长度，不校验占位符，所以在数据面必须由调用
// 方按本谓词 fail-closed（404 + `count_tokens_unsupported`，与「组里没有 gemini
// 模板」同一条路径），**不得**退化成"按写死的动作发出去"。
//
// 判据与 `ExpandUpstreamPathAction` **同源**（同一个 `geminiPathTemplate`）：模板
// 决议只有一处，谓词不会与展开器读到不同的模板。
func UpstreamPathExpandsAction(ct credential.Type, up *TemplateUpstream) bool {
	return strings.Contains(geminiPathTemplate(ct, up), "{action}")
}

// ExpandUpstreamPathAction 取 gemini 上游最终拼进 URL 的路径（spec chat-to-gemini
// §4.1/§4.3 + spec gemini-native-passthrough §5.3，**全仓唯一展开器**：proxy 热
// 路径、探测执行共用本函数）。动作由调用方显式给出（三个 `UpstreamAction*` 值）。
//
// 与 ResolveUpstreamPath 的区别只有两点，都是为了 gemini 的路径形态：
//   - 默认值是**模板**（`UpstreamDefaultTplGemini`，带 `{model}`/`{action}`）
//     而不是静态尾段——gemini 把模型名与动作都放在路径里；
//   - 展开后**补前导 `/`**（默认值不含前导斜杠，与静态尾段表同一约定）。
//
// 语义（与 ResolveUpstreamPath 逐条对齐，custom 门也不变）：
//   - custom 且配置了 `gemini` 键 → 用该值当模板；
//   - 其余（非 custom / 未配置 / up == nil / Paths == nil）→ 默认模板；
//   - 覆盖值里既无 `{model}` 也无 `{action}` ⇒ **原样返回**（静态路径：允许
//     运维指向代理前缀或固定端点，展开器不猜也不补斜杠）；
//   - `{action}` → 调用方给的 `UpstreamAction`（**单点决策**：动作只在这里按参数
//     选一次）；`{model}` → `url.PathEscape(model)`（客户端可控，必须转义）。
//     注意 PathEscape 的**实际语义**：它编码 `/`、`?`、`#`、`%` 等分隔符，但
//     **保留** `:`（以及 `@`、`+`、`$`、`&`、`=` 等 sub-delims；`'` 与 `;` 反而
//     **会**被编码成 `%27`/`%3B`）——所以模型名 `evil:443` 转义后仍是 `evil:443`，
//     `:` 不会被编码。「不会越出路径段」靠的是 `/` 被编码（`%2F`），不是靠 `:`。
//
// 无 error 出口是**契约**（spec §6.2）：模板形态已在写面（ValidateUpstreamPath）
// 校验，PathEscape 不会失败 ⇒ 数据面不新增错误分支，datapath 门禁的
// Release 计数因此保持不变。
func ExpandUpstreamPathAction(ct credential.Type, up *TemplateUpstream, model string, action UpstreamAction) string {
	tpl := geminiPathTemplate(ct, up)
	hasModel := strings.Contains(tpl, "{model}")
	hasAction := strings.Contains(tpl, "{action}")
	if !hasModel && !hasAction {
		return tpl // 静态覆盖值：原样使用（与 ResolveUpstreamPath 的 custom 透传同义）
	}
	// 热路径专项（占绝大多数请求）：默认模板 = 一次多操作数拼接（单次分配）+
	// PathEscape（干净模型名零分配），比通用单遍展开少 1 次分配。语义与下面的
	// 通用分支逐字节等价（`UpstreamDefaultTplGemini` 就是这个字面量）。
	if tpl == UpstreamDefaultTplGemini {
		return "/v1beta/models/" + url.PathEscape(model) + ":" + string(action)
	}
	// 通用模板：单遍展开（一次 Grow + 一次 String ⇒ 1 次结果分配），不引入
	// strings.Replacer（每请求构造会多 2 次分配）。
	var b strings.Builder
	b.Grow(len(tpl) + 32 + 3*len(model))
	if !strings.HasPrefix(tpl, "/") {
		b.WriteByte('/')
	}
	rest := tpl
	for {
		i := strings.IndexByte(rest, '{')
		if i < 0 {
			b.WriteString(rest)
			break
		}
		b.WriteString(rest[:i])
		rest = rest[i:]
		switch {
		case strings.HasPrefix(rest, "{model}") && hasModel:
			b.WriteString(url.PathEscape(model))
			rest = rest[len("{model}"):]
		case strings.HasPrefix(rest, "{action}") && hasAction:
			b.WriteString(string(action))
			rest = rest[len("{action}"):]
		default:
			// 未展开的花括号：写面已拒（ValidateUpstreamPath 的段白名单），这里
			// 只原样透出，不 panic、不发明语义。
			b.WriteByte('{')
			rest = rest[1:]
		}
	}
	return b.String()
}

// UpstreamPathMaxLen custom 路径值的长度上限（写面校验唯一常量；service 与
// domain 不得各留一份）。
const UpstreamPathMaxLen = 1024

// upstreamPathRE 静态键白名单：黑名单枚举不出 `\`、`;`、`%00` 等分隔符变体
// （spec account-model-test §5.1，逐字节迁自 service/ext.go，判据只此一份）。
var upstreamPathRE = regexp.MustCompile(`^(?:v1/)?[A-Za-z0-9._~-]+(?:/[A-Za-z0-9._~-]+)*(?:\?[A-Za-z0-9._~=&%-]+)?$`)

// upstreamQueryRE 解码后的 query 白名单（`%` 不再允许——已解码完成）。
var upstreamQueryRE = regexp.MustCompile(`^[A-Za-z0-9._~=&-]+$`)

// upstreamTplSegRE gemini 模板路径的**段**白名单：额外允许 `:`（`{model}:{action}`
// 是官方路径形态）与两个占位符整体。裸花括号不在字符类里 ⇒ `{modelX}`、`{}`、
// `{path}` 这类脏占位符被拒（不是"任意模板引擎"）。
var upstreamTplSegRE = regexp.MustCompile(`^(?:[A-Za-z0-9._~:-]|\{model\}|\{action\})+$`)

// ErrInvalidUpstreamPath 上游路径值不合法（写面 400 的唯一判据；调用方映射成
// 各自的哨兵，不自行复制规则）。
var ErrInvalidUpstreamPath = errors.New("invalid upstream path")

// ValidateUpstreamPath 校验**已归一的**上游路径值（写面唯一判据：service 写面
// 只做 trim/剥前导斜杠，规则全在这里，禁止保留第二份正则）。
//
// 静态 7 键：沿用既有语义（`^[A-Za-z0-9._~-]` 白名单 + query 解码后白名单 +
// 段不得为 `.`/`..`）。`gemini` 键：段白名单额外允许 `:` 与 `{model}`/`{action}`，
// 并**拒绝**覆盖值自带 `alt=`（流式由网关按 `?alt=sse` 追加，见
// ExpandUpstreamPath 的调用面；覆盖值里再写一次会得到两个 alt，上游行为未定义）。
func ValidateUpstreamPath(key UpstreamPathKey, value string) error {
	format, ok := upstreamPathFormats[string(key)]
	if !ok {
		return fmt.Errorf("%w: unknown key %q", ErrInvalidUpstreamPath, key)
	}
	if len(value) < 1 || len(value) > UpstreamPathMaxLen {
		return fmt.Errorf("%w: length must be 1..%d", ErrInvalidUpstreamPath, UpstreamPathMaxLen)
	}
	pathPart, query := value, ""
	if i := strings.IndexByte(value, '?'); i >= 0 {
		pathPart, query = value[:i], value[i+1:]
		if query == "" {
			return fmt.Errorf("%w: empty query", ErrInvalidUpstreamPath)
		}
		dec, err := url.QueryUnescape(query)
		if err != nil || !upstreamQueryRE.MatchString(dec) {
			return fmt.Errorf("%w: query must match [A-Za-z0-9._~=&-]", ErrInvalidUpstreamPath)
		}
	}
	if format != FormatGemini {
		if !upstreamPathRE.MatchString(value) {
			return fmt.Errorf("%w: path must match %s", ErrInvalidUpstreamPath, upstreamPathRE)
		}
		for _, seg := range strings.Split(pathPart, "/") {
			if seg == "." || seg == ".." {
				return fmt.Errorf("%w: dot segments are rejected", ErrInvalidUpstreamPath)
			}
		}
		return nil
	}
	// gemini：模板段白名单 + 显式拒绝 `alt=`（解码后再判，防 `%61lt=`）。
	if query != "" {
		dec, _ := url.QueryUnescape(query)
		for _, pair := range strings.Split(dec, "&") {
			if k, _, _ := strings.Cut(pair, "="); k == "alt" {
				return fmt.Errorf("%w: `alt` is owned by the gateway (streaming appends alt=sse)", ErrInvalidUpstreamPath)
			}
		}
	}
	for _, seg := range strings.Split(pathPart, "/") {
		if seg == "" || seg == "." || seg == ".." {
			return fmt.Errorf("%w: empty or dot path segment", ErrInvalidUpstreamPath)
		}
		if !upstreamTplSegRE.MatchString(seg) {
			return fmt.Errorf("%w: segment %q must use [A-Za-z0-9._~:-] or {model}/{action}", ErrInvalidUpstreamPath, seg)
		}
	}
	return nil
}
