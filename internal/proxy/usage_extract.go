// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package proxy

import (
	"bytes"
	"iter"
	"math"
	"strconv"

	"github.com/tidwall/gjson"

	"github.com/is7qin/c3api/internal/api"
	"github.com/is7qin/c3api/internal/domain"
)

// 用量提取：缓存读取/写入 token 的跨协议归一化（仿 sub2api 的
// cache_read/cache_creation 计费语义）。缺失字段 = 0（不阻塞采集）。
// 拆分独立函数以便用真实上游 JSON 构造单测（不得结构体
// marshal 自证）。

// chatStreamUsage 流式 chat usage 帧 → 元组 + ok（usage 存在判定内建——调用方
// 不再前置 gjson 检查；显式 null 帧 ok=false 不清零：usageInterval 值首字节
// {/[ 判定，null 字面量首字节 n → 不存在）。
// cached_tokens 在 prompt_tokens_details 下（与 SDK CompletionUsage
// 结构体一致——顶层无该字段，流式/非流式同构）。
func chatStreamUsage(data []byte) (usageTuple, bool) {
	raw, ok := usageInterval(data, usageKeyBytes)
	if !ok {
		return usageTuple{}, false
	}
	return usageFieldsFromInterval(raw, promptTokensKeyBytes, completionTokensKeyBytes, promptTokensDetailsKeyBytes), true
}

// anthropicCacheState 跨帧累积的缓存写计数字段（spec 2026-12-01-cache-ttl-billing
// R1.1；零分配）。
//
// 设计依据（LiteLLM PR #32073）：TTL 明细（cache_creation.ephemeral_*）只在
// message_start 出现；message_delta 只有扁平 cache_creation_input_tokens。因此
// 「归一/兜底」只能出口做一次，帧内只做按键 presence 的覆盖。
type anthropicCacheState struct {
	cc, fiveMin, oneHour int64 // cc = 所见扁平 total 的**最大值**（累计语义）
}

// scanFieldInt64OK 同 scanFieldInt64，但能区分「键缺失/不可解析」与「值 0」。
// 接受域与 scanFieldInt64 完全一致（裸十进制整数或引号十进制串；null/浮点/
// 超 int64/非数字 → false）——scanFieldInt64 是 v, _ := 本函数 的唯一包装，
// 不存在第二份解析。
//
// 与 scanFieldInt64Present 的严格判据差异（M-7，勿混用）：
//   - Present 只接受**完整 JSON 整数 token**（不接受引号字符串），是
//     server_tool_use 的 presence 判据（语义已冻结，不复用/不合并）；
//   - 本函数与 scanIntValue 同接受域（额外接受引号十进制串），因为 Anthropic
//     计数字段实际出现过字符串数字形态；新代码不得误用 Present 读 Anthropic
//     计数字段（会丢字符串数字形态）。
func scanFieldInt64OK(raw []byte, key []byte) (int64, bool) {
	s, e, ok := scanKeyValue(raw, key)
	if !ok {
		return 0, false
	}
	return scanIntValueOK(raw[s:e])
}

// applyAnthropicCacheState 把一帧 usage 对象合并进 s（R1.1 状态机，零分配）：
//  1. 扁平 cache_creation_input_tokens 可解析且 v > s.cc → s.cc = v。取「所见
//     最大值」：message_delta 的扁平计数是累计值，递减/归零只能是畸形上游；
//     last-wins 会让 delta 的 0 把 start 已确认的量清零（PR #32073 同型入口）。
//  2. cache_creation 为对象时分别 scan 两明细键：ephemeral_5m_input_tokens →
//     fiveMin；ephemeral_1h_input_tokens → oneHour；各键 presence 覆盖（真实
//     delta 无此对象）。**1h 的唯一写入点就是这里**。
//
// usage 是**已定位的 usage 值区间**（调用点先经 anthropicUsageInterval）。
func applyAnthropicCacheState(s *anthropicCacheState, usage []byte) {
	if v, ok := scanFieldInt64OK(usage, cacheCreationInputTokensKeyBytes); ok && v > s.cc {
		s.cc = v
	}
	start, end, ok := scanKeyValue(usage, cacheCreationKeyBytes)
	if !ok {
		return
	}
	detail := usage[start:end]
	if len(detail) == 0 || detail[0] != '{' {
		return // null / 非对象：明细缺失，保留旧值
	}
	if v, ok := scanFieldInt64OK(detail, ephemeral5mInputTokensKeyBytes); ok {
		s.fiveMin = v
	}
	if v, ok := scanFieldInt64OK(detail, ephemeral1hInputTokensKeyBytes); ok {
		s.oneHour = v
	}
}

// finalize 出口归一（唯一实现；只在车道出口调用一次，R1.2）。
//
// cc = max(所见扁平 total 最大值, 非负明细和)：与 LiteLLM「unattributed =
// max(total−Σdetail,0) 按 base + 各明细按 TTL 价」的**成本**等价（总量 < 明细和
// 时不被吞，同时 delta 归零被吞——cc 只增不减）。cc1h 是明细的 1h 子集，钳到
// [0, cc]；cc−cc1h 即 unattributed（按 5m 价）。
//
// 明细和用饱和加法：明细可到 int64 上界，直接加会回绕成负 → 被钳成 0 =
// 静默零成本。
func (s *anthropicCacheState) finalize() (cc, cc1h int64) {
	cc = s.cc // 已钳非负（apply 只接受 > 当前值的非负解析；s.cc 初值 0）
	var sum int64
	add := func(v int64) {
		if v <= 0 {
			return // 负明细不计（畸形上游防御）
		}
		if sum > math.MaxInt64-v {
			sum = math.MaxInt64
			return
		}
		sum += v
	}
	add(s.fiveMin)
	add(s.oneHour)
	if cc < sum {
		cc = sum
	}
	cc1h = s.oneHour
	if cc1h < 0 {
		cc1h = 0
	}
	if cc1h > cc {
		cc1h = cc
	}
	return cc, cc1h
}

// anthropicStartUsage 流式 message_start 帧的 message.usage → 元组 + ok（input/
// cacheRead/cacheCreation 单帧值；ot/tt 无对应字段恒 0——调用点下游 tt = it + ot
// 自算），并把这帧 usage 合并进跨帧 cache 状态。Anthropic 流式用量在
// message_start 的 message.usage 里（前缀 message.usage.*，非顶层）。
// **不在帧内调用 finalize**（R1.2：归一只能在车道出口做一次）。
// 显式 null / 缺失 → ok=false（cache 不变）。
func anthropicStartUsage(data []byte, cache *anthropicCacheState) (usageTuple, bool) {
	start, end, ok := scanKeyValue(data, messageKeyBytes)
	if !ok {
		return usageTuple{}, false
	}
	raw, ok := usageInterval(data[start:end], usageKeyBytes)
	if !ok {
		return usageTuple{}, false
	}
	if cache != nil {
		applyAnthropicCacheState(cache, raw)
	}
	return usageTuple{
		it: scanFieldInt64(raw, inputTokensKeyBytes),
		cr: scanFieldInt64(raw, cacheReadInputTokensKeyBytes),
		cc: scanFieldInt64(raw, cacheCreationInputTokensKeyBytes),
	}, true
}

// anthropicDeltaOutput 流式 message_delta 帧的 usage.output_tokens
// （message_delta.usage 不含 input/cache 字段）。单字段统一走字节扫描族
// （与其余提取同构，消除 gjson 依赖）；缺失/显式 null → 0。
func anthropicDeltaOutput(data []byte) int64 {
	raw, ok := usageInterval(data, usageKeyBytes)
	if !ok {
		return 0
	}
	return scanFieldInt64(raw, outputTokensKeyBytes)
}

// responsesCompletedUsage 流式 response.completed 帧 → 元组 + ok（
// 前缀 response.usage.*；cr/cc 在 input_tokens_details.cached_tokens /
// cache_write_tokens）。显式 null / 缺失 → ok=false（调用方保留此前值）。
func responsesCompletedUsage(data []byte) (usageTuple, bool) {
	start, end, ok := scanKeyValue(data, responseKeyBytes)
	if !ok {
		return usageTuple{}, false
	}
	raw, ok := usageInterval(data[start:end], usageKeyBytes)
	if !ok {
		return usageTuple{}, false
	}
	return usageFieldsFromInterval(raw, inputTokensKeyBytes, outputTokensKeyBytes, inputTokensDetailsKeyBytes), true
}

// responsesBodyUsage 合成体用量：SDK 把 response.completed.response.usage
// 提升到合成体顶层 usage。显式 null / 缺失 → ok=false。
func responsesBodyUsage(data []byte) (usageTuple, bool) {
	raw, ok := usageInterval(data, usageKeyBytes)
	if !ok {
		return usageTuple{}, false
	}
	return usageFieldsFromInterval(raw, inputTokensKeyBytes, outputTokensKeyBytes, inputTokensDetailsKeyBytes), true
}

// sniffResponsesCompletedUsage 流式热路径统一嗅探（唯一实现，resp-ws 与 codex
// HTTP 两条路径共用）：精确匹配顶层 type 为 response.completed，再读
// response.usage。SDK 回调没有 event 行，不能用子串预筛。missing 语义与其余
// 提取同族：type 命中但 response.usage 缺失或为 null（error 终态形状）→
// ok=false（调用方保留此前累积值，不用零值覆盖）。此前 resp-ws 侧独立的
// bytes.Contains 预筛实现（ok=usage 存在）已删除合一。
func sniffResponsesCompletedUsage(data []byte) (usageTuple, bool) {
	start, end, ok := scanKeyValue(data, typeKeyBytes)
	if !ok {
		return usageTuple{}, false
	}
	// type 值必须为字符串字面。含 \uXXXX 转义时字节原样比较不命中，不误计。
	if start >= len(data) || data[start] != '"' {
		return usageTuple{}, false
	}
	if !bytes.Equal(data[start+1:end-1], completedTypeBytes) {
		return usageTuple{}, false
	}
	return responsesCompletedUsage(data)
}

// --- 字节扫描 helper（spec 2026-08-15-gc-opt-ab gjson 多遍扫描 →
// scanKeyValue 单遍字节扫描；热路径零分配——AllocsPerRun==0 测试钉住） ---

// usageInterval 定位指定键的 usage 值区间：scanKeyValue 单遍定位 + 存在性判定
// （值首字节 { 或 [ ——对齐 gjson JSON Type 含对象/数组；缺失与显式 null 字面量
// 首字节 n → 不存在）。调用方据 ok 决定是否更新元组——"显式 null 帧不得清零"
// 语义由该判定保证（与旧 gjson Type==JSON 前置检查等价）。
func usageInterval(data []byte, usageKey []byte) ([]byte, bool) {
	start, end, ok := scanKeyValue(data, usageKey)
	if !ok {
		return nil, false
	}
	raw := data[start:end]
	if len(raw) == 0 || raw[0] != '{' && raw[0] != '[' {
		return nil, false
	}
	return raw, true
}

// deductCacheTokens OpenAI 族输入归一（spec 2026-08-25；2026-09-29 P0-2 纳入
// cache_write）：OpenAI 语义 input_tokens 为 gross，cached_tokens ⊆ input_tokens
// 且 cache_write_tokens ⊆ input_tokens（唯一口径见 internal/protoconv/protoconv.go
// 顶部），InputTokens 承载**净可计费输入**（扣除缓存读 + 缓存写；cr/cc 分别按
// CacheReadPerM / CacheWritePerM 单列计价——否则缓存部分被 input 价与缓存价
// 重复计费）。Anthropic 语义 cache_read ∉ input_tokens（net），不经本函数。
// 病态上游 cr+cc > it → 钳 0 防负车道（cr/cc 原样保留）。cr/cc 均缺失或 ≤0 →
// 恒等（负值视同缺失）。
func deductCacheTokens(it, cr, cc int64) int64 {
	if cr < 0 {
		cr = 0
	}
	if cc < 0 {
		cc = 0
	}
	cache := cr + cc
	if cache <= 0 {
		return it
	}
	if cache >= it {
		return 0
	}
	return it - cache
}

// usageFieldsFromInterval 从 usage 值区间提取五计数元组（chat/responses 两协议
// 共用——字段名按协议经参数注入：chat 为 prompt_tokens/completion_tokens/
// prompt_tokens_details.cached_tokens，responses 为 input_tokens/output_tokens/
// input_tokens_details.cached_tokens；cr/cc 在 crKey 对象内，cc 取
// cache_write_tokens 两协议同构）。crKey 恒非 nil（调用方按协议注入其
// cached_tokens 内嵌路径——评审认定 nil 分支死代码；Anthropic 不经本 helper，
// 其 cr 由 anthropicStartUsage 直读 cache_read_input_tokens）。键名不匹配/缺失
// → 0（与 gjson 缺失 = 0 等价）。
// 出口施加 deductCacheTokens 归一——it 为可计费输入（uncached = input − cr − cc，
// spec 2026-08-25 + P0-2）；tt 保持
// 线上原值（数值不变量：归一只迁移组成，不改 total——配额扣减按 TotalTokens，
// 数值恒等）。
func usageFieldsFromInterval(raw []byte, itKey, otKey, crKey []byte) usageTuple {
	var u usageTuple
	u.it = scanFieldInt64(raw, itKey)
	u.ot = scanFieldInt64(raw, otKey)
	u.tt = scanFieldInt64(raw, totalTokensKeyBytes)
	if s, e, ok := scanKeyValue(raw, crKey); ok {
		u.cr = scanFieldInt64(raw[s:e], cachedTokensKeyBytes)
		u.cc = scanFieldInt64(raw[s:e], cacheWriteTokensKeyBytes)
	}
	u.it = deductCacheTokens(u.it, u.cr, u.cc)
	return u
}

// scanFieldInt64 定位键值区间并解析 int64（缺失/不可解析 → 0）。
// 唯一解析路径就是 scanFieldInt64OK（同接受域，不维护两份）。
func scanFieldInt64(raw []byte, key []byte) int64 {
	v, _ := scanFieldInt64OK(raw, key)
	return v
}

// scanIntValue 值区间 → int64（usage 计数字段专用；不可解析 → 0）。
// 是 scanIntValueOK 的零值兜底包装（调用点不关心 presence 时用它）。
func scanIntValue(raw []byte) int64 {
	v, _ := scanIntValueOK(raw)
	return v
}

// scanIntValueOK 值区间 → (int64, 可解析)。首字节 " 则 parseJSONString 剥引号
// 再 ParseInt（gjson Int() 对字符串数字同解析——gjson.go String 分支 parseInt）；
// 数字字面直解；null/浮点/指数/超 int64/bool/未闭合串 → (0,false)。
// string([]byte) 转换走编译器免分配优化路径（实测 AllocsPerRun 0——spec）。
//
// 与 gjson 的病态差异（均为"保守 0/false"方向，注释标注——usage 字段恒整数
// token 计数，实际影响趋零）：
//   - float 字面（12.5）：gjson safeInt 截断取 12，本实现 ParseInt 报错 → 不可解析
//   - 非纯十进制整数（小数点/指数 1e3/超 int64 回绕）：gjson parseInt 无溢出
//     检查，本实现 ParseInt 报错 → 不可解析
//   - 字符串数字含 \uXXXX 转义（"12"）：gjson 值 unescape 后解析，本实现
//     parseJSONString 转义原样保留（同族惯例，对键从不 decodeUnicodeEscapes）
//     → ParseInt 失败 → 不可解析
//   - bool 字面：gjson true → 1 / false → 0，本实现非数字字面 → 不可解析
func scanIntValueOK(raw []byte) (int64, bool) {
	if len(raw) == 0 {
		return 0, false
	}
	if raw[0] == '"' {
		val, _ := parseJSONString(raw, 0)
		if val == nil {
			return 0, false // 未闭合（json.Valid 前置下不可达，防御性兜底）
		}
		n, err := strconv.ParseInt(string(val), 10, 64)
		if err != nil {
			return 0, false
		}
		return n, true
	}
	n, err := strconv.ParseInt(string(raw), 10, 64)
	if err != nil {
		return 0, false
	}
	return n, true
}

// chatUsageFromResponse 非流式 chat 响应用量：直接读上游原始 JSON 字节
// （去 SDK 后不再有结构体/RawJSON 之分）——cr = prompt_tokens_details.cached_tokens、
// cc = prompt_tokens_details.cache_write_tokens。调用方已保证 200 响应体是 JSON。
// 出口施加 deductCacheTokens 归一（spec 2026-08-25 + P0-2）——it 为可计费输入
// （input − cached − cache_write）；tt 信任
// 上游 TotalTokens 原值（数值不变量：归一不改 total）。上游 total 与 in+out 的
// 既有分歧维持现状（不收敛也不扩大）。
func chatUsageFromResponse(data []byte) (it, ot, tt, cr, cc int64) {
	u := gjson.GetBytes(data, "usage")
	if u.Type != gjson.JSON {
		return 0, 0, 0, 0, 0
	}
	it, ot, tt = u.Get("prompt_tokens").Int(), u.Get("completion_tokens").Int(), u.Get("total_tokens").Int()
	cr, cc = u.Get("prompt_tokens_details.cached_tokens").Int(), u.Get("prompt_tokens_details.cache_write_tokens").Int()
	return deductCacheTokens(it, cr, cc), ot, tt, cr, cc
}

// responsesUsageFromResponse 非流式 Responses 响应用量：读上游原始 JSON 字节
// （input_tokens_details.cached_tokens / cache_write_tokens）。出口施加
// deductCacheTokens 归一（spec 2026-08-25 + P0-2）——tt 先按原始 in+out 定值
// 再归一 it
// （数值不变量：归一不改 total）。
func responsesUsageFromResponse(data []byte) (it, ot, tt, cr, cc int64) {
	u := gjson.GetBytes(data, "usage")
	if u.Type != gjson.JSON {
		return 0, 0, 0, 0, 0
	}
	it, ot = u.Get("input_tokens").Int(), u.Get("output_tokens").Int()
	tt = it + ot
	cr, cc = u.Get("input_tokens_details.cached_tokens").Int(), u.Get("input_tokens_details.cache_write_tokens").Int()
	return deductCacheTokens(it, cr, cc), ot, tt, cr, cc
}

// anthropicUsageFromResponse 非流式 Anthropic 响应用量：it/ot/tt/cr 保持既有
// gjson 读法（逐字保留，含其病态截断；R1.4 明确不迁移），cc/cc1h 走**与流式
// 同一套扫描状态机**（anthropicUsageInterval + applyAnthropicCacheState +
// finalize），保证两车道接受域一致：null/浮点/1e3/数组/超 int64 等一律按缺失
// 处理，不受 gjson `.Exists()`/`.Int()` 的 presence/截断语义影响。
// 零分配只承诺流式 scanner；非流式仍用 gjson（it/cr 路径允许分配）。
func anthropicUsageFromResponse(data []byte) (it, ot, tt, cr, cc, cc1h int64) {
	u := gjson.GetBytes(data, "usage")
	if u.Type != gjson.JSON {
		return 0, 0, 0, 0, 0, 0
	}
	it, ot = u.Get("input_tokens").Int(), u.Get("output_tokens").Int()
	var st anthropicCacheState
	if raw, ok := anthropicUsageInterval(data, false); ok {
		applyAnthropicCacheState(&st, raw)
	}
	cc, cc1h = st.finalize()
	return it, ot, it + ot, u.Get("cache_read_input_tokens").Int(), cc, cc1h
}

// --- resp/resp-ws 响应侧宿主工具 + image 检测（spec 2026-11-29
// hosted-tool-call-billing §4.2；BASE 的 image 检测旁路 spec §6） ---

// respImageDetectOn 响应侧 image 检测开关判定：只看模板 ext
// strip_image_tools（开 = 图像工具已剥、响应不会出图 → 不数）。
//
// spec 2026-11-29 R5.1：删除 BASE 的凭据 switch（api_key 恒 false）。理由：
// api_key 模板同样可能收到 hosted image_generation_call（上游自带 hosted 工具），
// 「按凭据类型猜」是缺口的根因之一；唯一门就是配置意图 StripImageTools。
// **保函数名/文件/位置**（spec 与测试的引用锚点），但**没有 AST 白名单**：
// credential_channel_gate_test.go 的凭据门禁全量扫描 proxy 非测试源、无豁免函数——
// 在本函数体写回 `sel.CredentialType == credential.TypeAPIKey`（被删的「api_key
// 不计」策略真身）或任何凭据类型常量/谓词/字面量分支都会红。
func respImageDetectOn(sel *api.Selection) bool {
	return !sel.StripImageTools
}

// outputItem 响应 output 数组/单 item 元素视图（只取宿主工具计费需要的顶层键）。
//
//   - Type：去引号（scanStringValue；**不解 \u**——含转义的 type 保守少计）
//   - Status：去引号；缺失/非字符串（null/数字）→ nil（工具 item 的 status 过滤
//     判据见 toolStatusCounted；图片 item 不看 status，R5.4）
//   - Result：字符串 → 去引号内容；非字符串 → 裸区间（{} / 数字 / 布尔 / 数组）；
//     imgOn=false 时**不提取**（省一次键扫描——图不数就没有 result 语义）
//   - ID：id 字符串值，供单帧去重（>16 退化全计）
//
// 结构体只放**帧内切片**（不拷贝、不跨回调保留）：生命周期 = 一次扫描回调。
type outputItem struct {
	Type   []byte
	Status []byte
	Result []byte
	ID     []byte
}

// outputCounts 一次扫描的宿主工具/图片计数（Img 仅在 imgOn 时累加）。
type outputCounts struct{ Web, File, Img int64 }

// toolCounts outputCounts → 计费拆分（Responses 面只产生 web_search/file_search；
// web_fetch 仅 Anthropic 面有信号，这里恒 0）。
func (c outputCounts) toolCounts() domain.ToolCallCounts {
	return domain.ToolCallCounts{WebSearch: c.Web, FileSearch: c.File}
}

// serverToolUse Anthropic usage.server_tool_use 两键的解析结果。ok 是
// **presence** 语义：键存在（含显式 0）才覆盖旧值，缺失/非数字 → 保留（R2.3）。
type serverToolUse struct {
	web, fetch     int64
	webOK, fetchOK bool
}

// scanOutputItems 迭代 output 数组元素（range-over-func 标准迭代器形态）。
//
// **独立扫描器**：禁止复用 scanTools——后者的元素级 `image`/`\u` 预筛是请求侧
// 剥离成本论证的一部分（该预筛让非图像 item 的 type 永不提取），用它做计费
// 会漏掉所有 web_search_call/file_search_call。这里按需提取、无预筛。
//
// imgOn 即图片门（形参即门，无结构体字段双源）：false 时不提取 result。
// 元素边界用 skipSpace/skipElement/trimWS（与 scanToolsIter 同族）。
func scanOutputItems(raw []byte, imgOn bool) iter.Seq[outputItem] {
	return func(yield func(outputItem) bool) {
		scanOutputItemsIter(raw, imgOn, yield)
	}
}

// scanOutputItemsIter output 数组元素扫描状态机（外层适配闭包体仅一次调用，
// 可内联到调用方——热路径闭包零分配；完整状态机在这里）。
func scanOutputItemsIter(raw []byte, imgOn bool, yield func(outputItem) bool) {
	i := skipSpace(raw, 0)
	if i >= len(raw) || raw[i] != '[' {
		return // 数组守卫（调用方已判定；防御性兜底）
	}
	i = skipSpace(raw, i+1)
	for {
		i = skipSpace(raw, i)
		if i >= len(raw) || raw[i] == ']' {
			return
		}
		elemStart := i
		j := skipElement(raw, i) // 元素末字节后一位置（指向 ',' 或 ']'）
		if j < 0 {
			return
		}
		s, e := trimWS(raw, elemStart, j)
		if !yield(parseOutputItem(raw[s:e], imgOn)) {
			return // break 提前终止
		}
		i = j
		if i >= len(raw) || raw[i] == ']' {
			return
		}
		i++ // 跳过顶层逗号
	}
}

// parseOutputItem 提取单个 item 的顶层键（type → status/result/id，按需递增）。
//
// 成本：先 scanKeyValue 到命中 type 为止（type 通常靠前 ⇒ 与 item 长度无关）；
// 只有三类宿主工具 item 才继续扫 status/result/id——普通 function_call /
// message item 一次键扫描即返回。
//
// 退化登记（spec §4.2）：type/status **不解 \u**（type 保守少计——转义形态的
// type 不会命中三类字面；status 保守多计——转义形态的 failed 不被识别为
// failed）；非字符串 result 一律按「非空」处理（既有口径）。
func parseOutputItem(elem []byte, imgOn bool) outputItem {
	var it outputItem
	typ, ok := scanStringValue(elem, typeKeyBytes)
	if !ok {
		return it // 无字符串 type：非宿主工具 item，零后续扫描
	}
	it.Type = typ
	switch {
	case bytes.Equal(typ, imageGenCallBytes):
		if !imgOn {
			return it // 门：imgOn=false 连 result 都不提取
		}
		if r, ok := scanResultValue(elem); ok {
			it.Result = r
		}
		if id, ok := scanStringValue(elem, idKeyBytes); ok {
			it.ID = id
		}
	case bytes.Equal(typ, webSearchCallBytes), bytes.Equal(typ, fileSearchCallBytes):
		if st, ok := scanStringValue(elem, statusKeyBytes); ok {
			it.Status = st
		}
		if id, ok := scanStringValue(elem, idKeyBytes); ok {
			it.ID = id
		}
	}
	return it
}

// scanStringValue 定位元素顶层键并对值区间直接剥引号（不二次解析、不解 \u）。
// 缺失 / 非字符串（null、数字、对象、数组、布尔）→ ok=false。
func scanStringValue(elem, key []byte) ([]byte, bool) {
	s, e, ok := scanKeyValue(elem, key)
	if !ok {
		return nil, false
	}
	raw := elem[s:e]
	if len(raw) < 2 || raw[0] != '"' || raw[len(raw)-1] != '"' {
		return nil, false
	}
	return raw[1 : len(raw)-1], true
}

// scanResultValue 取 result 值：字符串 → 去引号内容；非字符串 → 裸区间
// （imageResultNonEmpty 统一判空语义）。缺失 → ok=false。
func scanResultValue(elem []byte) ([]byte, bool) {
	s, e, ok := scanKeyValue(elem, resultKeyBytes)
	if !ok {
		return nil, false
	}
	raw := elem[s:e]
	if len(raw) >= 2 && raw[0] == '"' && raw[len(raw)-1] == '"' {
		return raw[1 : len(raw)-1], true
	}
	return raw, true
}

// toolStatusCounted 工具 item 的 status 过滤（R2.1）：failed / cancelled /
// canceled / incomplete → 不计；缺失 / null / 其它 → 计。图片 item **不走本判据**
// （R5.4：不看 status）。
func toolStatusCounted(status []byte) bool {
	return !bytes.Equal(status, failedStatusBytes) &&
		!bytes.Equal(status, cancelledStatusBytes) &&
		!bytes.Equal(status, canceledStatusBytes) &&
		!bytes.Equal(status, incompleteStatusBytes)
}

// countOutputItems 计数核心（raw = output 数组值字节；调用方完成定位）。
//
// 单帧 id 去重（三类共用一张 [16][]byte 栈表；线性查找）：官方 item 数上限
// 10 零分配兜底；>16 唯一 id 的病态帧去重退化为全计（只可能虚增不虚减）。
// id 缺失按出现顺序全数计入（与 BASE image 计数同款 wire 语义）。
func countOutputItems(raw []byte, imgOn bool) outputCounts {
	var (
		c   outputCounts
		ids [16][]byte
		n   int
	)
	for it := range scanOutputItems(raw, imgOn) {
		class, counted := classifyOutputItem(it)
		if !counted {
			continue
		}
		if outputItemDupID(&ids, &n, it.ID) {
			continue
		}
		switch class {
		case outputClassWeb:
			c.Web++
		case outputClassFile:
			c.File++
		case outputClassImg:
			c.Img++
		}
	}
	return c
}

// countOutputElement 单个 item 的计数（output_item.done 形态：顶层 item 是对象，
// 不是数组——一帧至多 1 个，无需帧内去重）。
func countOutputElement(elem []byte, imgOn bool) outputCounts {
	var c outputCounts
	class, counted := classifyOutputItem(parseOutputItem(elem, imgOn))
	if !counted {
		return c
	}
	switch class {
	case outputClassWeb:
		c.Web = 1
	case outputClassFile:
		c.File = 1
	case outputClassImg:
		c.Img = 1
	}
	return c
}

// outputCounts 的类别（classifyOutputItem 的返回；0 = 不计数）。
const (
	outputClassNone uint8 = iota
	outputClassWeb
	outputClassFile
	outputClassImg
)

// classifyOutputItem type + 语义过滤（工具看 status、图片看 result），返回类别
// 与「是否计入」。type 不在三类内 → (none,false)。
func classifyOutputItem(it outputItem) (uint8, bool) {
	switch {
	case bytes.Equal(it.Type, webSearchCallBytes):
		return outputClassWeb, toolStatusCounted(it.Status)
	case bytes.Equal(it.Type, fileSearchCallBytes):
		return outputClassFile, toolStatusCounted(it.Status)
	case bytes.Equal(it.Type, imageGenCallBytes):
		// 图片口径（R5.4）：result 非空即计、**不看 status**。
		return outputClassImg, imageResultNonEmpty(it.Result)
	}
	return outputClassNone, false
}

// outputItemDupID 单帧 id 去重登记：已见过 → true；首次 → 登记并返回 false。
// id 缺失不登记也不去重（按出现顺序全数计入）。
func outputItemDupID(ids *[16][]byte, n *int, id []byte) bool {
	if len(id) == 0 {
		return false
	}
	for j := 0; j < *n; j++ {
		if bytes.Equal(ids[j], id) {
			return true
		}
	}
	if *n < len(ids) {
		ids[*n] = id
		*n++
	}
	return false
}

// completedOutputInterval 定位 completed 帧的 response.output 值区间
// （completed 帧形态：先定位 "response" 对象，再定位其内 "output"——嵌套同名键
// 不误定位）。ok=false ⇒ output 缺失**或非数组**（R2.2：不取代已有 done 计数）。
//
// 「定位成功」= 键存在**且值是 JSON 数组**：scanKeyValue 对 null/标量/对象同样
// 返回 ok（skipValue 接受全部 JSON 值），若不校验首字节，`"output":null` /
// `"output":{…}` / `"output":"…"` 会把已观测的 done 累加值清零（少计少收）。
// scanKeyValue 的值区间已跳过前导空白；这里再取首非空白字节是防御性兜底。
func completedOutputInterval(data []byte) ([]byte, bool) {
	respStart, respEnd, ok := scanKeyValue(data, responseKeyBytes)
	if !ok {
		return nil, false
	}
	sub := data[respStart:respEnd]
	outStart, outEnd, ok := scanKeyValue(sub, outputKeyBytes)
	if !ok {
		return nil, false
	}
	raw := sub[outStart:outEnd]
	if i := skipSpace(raw, 0); i >= len(raw) || raw[i] != '[' {
		return nil, false
	}
	return raw, true
}

// respOutputCountsCompleted completed 帧/事件（response.output 信封——流式
// Observer 与 resp-ws relay 同族）。output 缺失 → 零值。
func respOutputCountsCompleted(data []byte, imgOn bool) outputCounts {
	raw, ok := completedOutputInterval(data)
	if !ok {
		return outputCounts{}
	}
	return countOutputItems(raw, imgOn)
}

// respOutputCountsBody 非流式响应体（output 顶层直定位：SDK 合成体无 response
// 信封）。output 缺失/非数组 → 零值。
func respOutputCountsBody(data []byte, imgOn bool) outputCounts {
	outStart, outEnd, ok := scanKeyValue(data, outputKeyBytes)
	if !ok {
		return outputCounts{}
	}
	return countOutputItems(data[outStart:outEnd], imgOn)
}

// respItemDoneCounts response.output_item.done 帧（顶层 item 是单个对象）。
func respItemDoneCounts(data []byte, imgOn bool) outputCounts {
	s, e, ok := scanKeyValue(data, itemKeyBytes)
	if !ok {
		return outputCounts{}
	}
	return countOutputElement(data[s:e], imgOn)
}

// anthropicUsageInterval 定位 Anthropic usage 对象值区间（四调用点复用）：
// inMessage=true → 前缀 message.usage（message_start）；false → 顶层 usage
// （message_delta / 非流式体）。显式 null / 缺失 → ok=false。
func anthropicUsageInterval(data []byte, inMessage bool) ([]byte, bool) {
	if inMessage {
		start, end, ok := scanKeyValue(data, messageKeyBytes)
		if !ok {
			return nil, false
		}
		return usageInterval(data[start:end], usageKeyBytes)
	}
	return usageInterval(data, usageKeyBytes)
}

// anthropicServerToolUse 读 usage.server_tool_use 的两键（R2.3）：入参是**已定位
// 的 usage 值区间**（调用点先经 anthropicUsageInterval）。两键各自 presence——
// 显式 0 覆盖为 0，缺失/非数值保留旧值。累计语义与 anthropicDeltaOutput 同款
// （递减按最后值）。
func anthropicServerToolUse(usage []byte) serverToolUse {
	var r serverToolUse
	if len(usage) == 0 {
		return r
	}
	s, e, ok := scanKeyValue(usage, serverToolUseKeyBytes)
	if !ok {
		return r
	}
	sub := usage[s:e]
	if len(sub) == 0 || sub[0] != '{' {
		return r // null / 非对象：两键均无 presence
	}
	if v, ok := scanFieldInt64Present(sub, webSearchRequestsKeyBytes); ok {
		r.web, r.webOK = v, true
	}
	if v, ok := scanFieldInt64Present(sub, webFetchRequestsKeyBytes); ok {
		r.fetch, r.fetchOK = v, true
	}
	return r
}

// scanFieldInt64Present 同 scanFieldInt64，但区分「缺失」与「显式 0」
// （presence 覆盖语义的判据；usage 计数字段专用）。
//
// presence 判据（quality M-2 + Minor-3）：命中键后，值区间必须**完整是一个 JSON
// 整数 token**——可选 '-' + ≥1 位十进制数字，数字后仅允许空白到区间末。任一位置
// 出现 `.`/`e`/`E`/其它字符（`1e3`、`12.5`、`2x`、`"2"`、`null`、`true`、`{}`…）
// 一律 (0,false)，与「缺失」同路、保留旧值。只验首字节数字不够：`1e3`/`12.5`/`2x`
// 会被 scanIntValue 解析成 1/12/2 且 presence=true，把此前累计的 server_tool_use
// 计数**覆盖成错值**；超 int64 的整数 token（不可表示）同样按缺失保留——绝不能用
// 解析失败的 0 覆盖旧计数。scanKeyValue 对 null/true/{…}/"…" 同样返回 ok，本判据
// 也是 serverToolUse 结构体注释（「缺失/非数字 → 保留」）的唯一实现。
func scanFieldInt64Present(raw []byte, key []byte) (int64, bool) {
	s, e, ok := scanKeyValue(raw, key)
	if !ok {
		return 0, false
	}
	v := raw[s:e]
	// 完整整数 token：可选负号 + 至少一位数字。
	i := 0
	if i < len(v) && v[i] == '-' {
		i++
	}
	digitsAt := i
	for i < len(v) && v[i] >= '0' && v[i] <= '9' {
		i++
	}
	if i == digitsAt {
		return 0, false // 无数字：空值 / 只有负号 / 非数字首字节
	}
	tokenEnd := i
	// 数字后只允许空白到区间末（scanKeyValue 的正常区间不含尾随空白，这里防御性
	// 兜底；任何其它字符 —— 小数点/指数/字母/JSON 垃圾 —— 都判非整数）。
	for i < len(v) {
		if !isWS(v[i]) {
			return 0, false
		}
		i++
	}
	n, err := strconv.ParseInt(string(v[:tokenEnd]), 10, 64)
	if err != nil {
		return 0, false // 超 int64 等不可表示形态：按缺失处理（保留旧值）
	}
	return n, true
}

// applyServerToolUse 按键 presence 覆盖宿主工具计数（R2.3 唯一实现，六个
// Anthropic 调用点共用：message_start / message_delta / 非流式 × 原生/转换）。
// usage 是**已定位的 usage 值区间**（调用点先经 anthropicUsageInterval）。
func applyServerToolUse(dst *domain.ToolCallCounts, usage []byte) {
	stu := anthropicServerToolUse(usage)
	if stu.webOK {
		dst.WebSearch = stu.web
	}
	if stu.fetchOK {
		dst.WebFetch = stu.fetch
	}
}

// respStreamCounts Responses 流式车道的宿主工具/图片计数器（HTTP 全车道 + WS 轮
// 共用；spec §4.2）。
//
// 无跨帧去重环（R2.2）：done 帧**累加**，completed 帧在 response.output 定位
// 成功时**整体取代** done（不是相加）；≥2 个 completed → 最后一次取代。
// 单帧内 id 去重保留（见 countOutputItems）。
//
// imgOn 是连接/请求级不变量：reset() **不清**它（WS 翻轮后图片门仍在，
// R5.2/R2.6）。
type respStreamCounts struct {
	imgOn                      bool  // 检测门（连接级，reset 不清）
	doneWeb, doneFile, doneImg int64 // output_item.done 累加
	cWeb, cFile, cImg          int64 // 最近一次定位成功的 completed 取代值
	hasCompleted               bool  // 仅当 response.output 定位成功
}

// reset 清计数与取代标志（WS roll 专用）：保持 imgOn 不变。
func (c *respStreamCounts) reset() {
	c.doneWeb, c.doneFile, c.doneImg = 0, 0, 0
	c.cWeb, c.cFile, c.cImg = 0, 0, 0
	c.hasCompleted = false
}

// onFrame HTTP 全车道唯一计数入口（spec §4.10）：入参是**已分类**的帧种类
// （classifyResponsesFrame 一次解析，四车道共用唯一实现）——本函数不再自行扫
// type/JSON 键。空行门（截断末帧不计 calls）已在分类器内完成（R7.3）。
func (c *respStreamCounts) onFrame(kind respFrameKind, data []byte) {
	switch kind {
	case respFrameItemDone:
		c.observeItemDone(data)
	case respFrameCompleted:
		c.observeCompleted(data)
	}
}

// observeItemDone output_item.done 帧累加（item 类型/status/result 语义见
// parseOutputItem + classifyOutputItem）。
func (c *respStreamCounts) observeItemDone(data []byte) {
	oc := respItemDoneCounts(data, c.imgOn)
	c.doneWeb += oc.Web
	c.doneFile += oc.File
	c.doneImg += oc.Img
}

// observeCompleted completed 帧取代：**仅当 response.output 定位成功**（R2.2
// 无环退化方向②/③/④的根因守卫）。
func (c *respStreamCounts) observeCompleted(data []byte) {
	raw, ok := completedOutputInterval(data)
	if !ok {
		return // output 缺失/非数组：不取代（保留 done 累加值）
	}
	oc := countOutputItems(raw, c.imgOn)
	c.cWeb, c.cFile, c.cImg = oc.Web, oc.File, oc.Img
	c.hasCompleted = true
}

// imageCount 生效图片张数：completed 取代过就用 cImg，否则用 done 累加。
func (c *respStreamCounts) imageCount() int64 {
	if c.hasCompleted {
		return c.cImg
	}
	return c.doneImg
}

// toolCounts 生效宿主工具计数（Responses 面只产生 web_search/file_search；
// web_fetch 仅 Anthropic 面有信号）。
func (c *respStreamCounts) toolCounts() domain.ToolCallCounts {
	if c.hasCompleted {
		return domain.ToolCallCounts{WebSearch: c.cWeb, FileSearch: c.cFile}
	}
	return domain.ToolCallCounts{WebSearch: c.doneWeb, FileSearch: c.doneFile}
}

// imageResultNonEmpty result 非空判定（spec §6：result 必填非空 = 图已生成）：
// 缺失/空串/null 字面量/空数组 → 空；非空字符串（base64）与非空数组
// （image_url 对象形态）→ 非空。与 gjson 版（Exists && Type!=Null && 非空）
// 语义等价；status 不参与（实证终态 status="generating"）。
func imageResultNonEmpty(r []byte) bool {
	if len(r) == 0 {
		return false
	}
	if r[0] == '[' {
		return !(len(r) == 2 && r[1] == ']') // 空数组 → 空
	}
	if r[0] == 'n' && bytes.Equal(r, nullBytes) {
		return false // null 字面量 → 空
	}
	return true
}
