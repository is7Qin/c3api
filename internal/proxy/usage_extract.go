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

// anthropicUsageFrame 一帧 Anthropic usage 对象的一次扫描结果（spec
// 2026-12-03-cache-ttl-perf R1/R2）。零分配、帧内切片不外带。
//
// 两组位语义**分离**：扫描器内部的 seen 掩码只决定「这个键还要不要看」
// （首现即置位、无论解析成败）；这里的 *Set 位是**解析成功**位，只服务跨帧
// presence（merge 时覆盖旧值）。
type anthropicUsageFrame struct {
	it, ot, cr, cc         int64
	fiveMin, oneHour       int64
	web, fetch             int64
	ccSet                  bool
	fiveMinSet, oneHourSet bool
	webSet, fetchSet       bool
}

// scanAnthropicUsageFrame Anthropic 专用单遍扫描（spec R1；替代旧的 9 个多遍
// helper——每帧只定位 usage 一次 + usage 对象只走一遍）。
//
// 定位：inMessage=true → message.usage（message_start）；false → 顶层 usage
// （message_delta / 非流式体）。显式 null / 缺失 → ok=false；usage 值区间
// **未闭合**（帧截断）→ ok=false 且全 0。
//
// 容错契约（§4.2）：usage 值闭合之后，内部坏键/缺逗号/截断**保守退出**——
// 已解析字段保留（少收方向，不承诺旧 scanKeyValue 对缺逗号的宽容）。
// usage 值为 `[` → ok=true 零字段；其它字面量（null 等）→ ok=false。
//
// 键派发用 len(key) + bytes.Equal（无 map/闭包）；数组/顶层非对象不遍历；
// 嵌套同名键不参与顶层；\uXXXX 键按原始字节比较（不 unescape）。
func scanAnthropicUsageFrame(data []byte, inMessage bool) (anthropicUsageFrame, bool) {
	var f anthropicUsageFrame
	var usage []byte
	if inMessage {
		start, end, ok := scanKeyValue(data, messageKeyBytes)
		if !ok {
			return f, false
		}
		raw, ok := usageInterval(data[start:end], usageKeyBytes)
		if !ok {
			return f, false
		}
		usage = raw
	} else {
		raw, ok := usageInterval(data, usageKeyBytes)
		if !ok {
			return f, false
		}
		usage = raw
	}
	if len(usage) == 0 {
		return anthropicUsageFrame{}, false
	}
	if usage[0] == '[' {
		return anthropicUsageFrame{}, true
	}
	if usage[0] != '{' {
		return anthropicUsageFrame{}, false
	}

	// 顶层 6 键的 seen 位（含两容器）。键首次出现即置位，后续同键整对忽略。
	const (
		seenInput       uint16 = 1 << iota // input_tokens
		seenOutput                         // output_tokens
		seenCacheRead                      // cache_read_input_tokens
		seenCacheCreate                    // cache_creation_input_tokens（扁平 total）
		seenCreationBox                    // cache_creation（TTL 明细容器）
		seenToolBox                        // server_tool_use（宿主工具容器）
	)
	var seen uint16
	i := skipSpace(usage, 1)
	for {
		i = skipSpace(usage, i)
		if i >= len(usage) {
			return f, true // 截断：已解析字段保留（少收）
		}
		if usage[i] == '}' {
			return f, true // 对象结束
		}
		if usage[i] != '"' {
			return f, true // 畸形：保守退出（少收）
		}
		key, next := parseJSONString(usage, i)
		if next < 0 {
			return f, true
		}
		i = skipSpace(usage, next)
		if i >= len(usage) || usage[i] != ':' {
			return f, true
		}
		i = skipSpace(usage, i+1)
		if i >= len(usage) {
			return f, true
		}
		vEnd := skipValue(usage, i)
		if vEnd < 0 {
			return f, true
		}
		val := usage[i:vEnd]
		// 派发：按 len 预筛后精确比较（同长键在本对象内互斥）。
		switch len(key) {
		case 12: // input_tokens
			if seen&seenInput == 0 && bytes.Equal(key, inputTokensKeyBytes) {
				seen |= seenInput
				f.it, _ = scanIntValueOK(val)
			}
		case 13: // output_tokens
			if seen&seenOutput == 0 && bytes.Equal(key, outputTokensKeyBytes) {
				seen |= seenOutput
				f.ot, _ = scanIntValueOK(val)
			}
		case 23: // cache_read_input_tokens
			if seen&seenCacheRead == 0 && bytes.Equal(key, cacheReadInputTokensKeyBytes) {
				seen |= seenCacheRead
				// 读点 2/4：缓存读在这里归一非负（cc 不走这里——扁平 total 由
				// mergeCacheState 只增不减吸收，明细负值由 finalize 吞掉）。
				v, _ := scanIntValueOK(val)
				f.cr = clampCacheCount(v)
			}
		case 27: // cache_creation_input_tokens（扁平 total）
			if seen&seenCacheCreate == 0 && bytes.Equal(key, cacheCreationInputTokensKeyBytes) {
				seen |= seenCacheCreate
				f.cc, f.ccSet = scanIntValueOK(val)
			}
		case 14: // cache_creation（TTL 明细容器）
			if seen&seenCreationBox == 0 && bytes.Equal(key, cacheCreationKeyBytes) {
				seen |= seenCreationBox
				if len(val) > 0 && val[0] == '{' {
					f.scanCreationDetail(val)
				}
			}
		case 15: // server_tool_use（宿主工具容器）
			if seen&seenToolBox == 0 && bytes.Equal(key, serverToolUseKeyBytes) {
				seen |= seenToolBox
				if len(val) > 0 && val[0] == '{' {
					f.scanToolUseDetail(val)
				}
			}
		}
		i = skipSpace(usage, vEnd)
		if i >= len(usage) {
			return f, true
		}
		if usage[i] == ',' {
			i++ // 消费分隔符（v5 修正：不消费会被下一轮误判为畸形）
			continue
		}
		if usage[i] == '}' {
			return f, true
		}
		return f, true // 缺逗号/其它：保守退出（少收）
	}
}

// scanCreationDetail cache_creation 对象内的两明细键（首现 + 同域
// scanIntValueOK：引号十进制串也接受）。容器首现非对象时调用方不下钻。
func (f *anthropicUsageFrame) scanCreationDetail(v []byte) {
	const (
		seen5m uint8 = 1 << iota
		seen1h
	)
	var seen uint8
	i := skipSpace(v, 1)
	for {
		i = skipSpace(v, i)
		if i >= len(v) || v[i] != '"' {
			return // 结束/截断/畸形：已解析字段保留
		}
		key, next := parseJSONString(v, i)
		if next < 0 {
			return
		}
		i = skipSpace(v, next)
		if i >= len(v) || v[i] != ':' {
			return
		}
		i = skipSpace(v, i+1)
		if i >= len(v) {
			return
		}
		vEnd := skipValue(v, i)
		if vEnd < 0 {
			return
		}
		val := v[i:vEnd]
		switch len(key) {
		case 25: // ephemeral_{5m,1h}_input_tokens（同长互斥）
			if seen&seen5m == 0 && bytes.Equal(key, ephemeral5mInputTokensKeyBytes) {
				seen |= seen5m
				f.fiveMin, f.fiveMinSet = scanIntValueOK(val)
			} else if seen&seen1h == 0 && bytes.Equal(key, ephemeral1hInputTokensKeyBytes) {
				seen |= seen1h
				f.oneHour, f.oneHourSet = scanIntValueOK(val)
			}
		}
		i = skipSpace(v, vEnd)
		if i >= len(v) {
			return
		}
		if v[i] == ',' {
			i++
			continue
		}
		return // '}' / 缺逗号 / 其它：结束或保守退出
	}
}

// scanToolUseDetail server_tool_use 对象内的两宿主工具键（严格域
// parseStrictIntToken——与计数域不同源，M-7 勿混用）。
func (f *anthropicUsageFrame) scanToolUseDetail(v []byte) {
	const (
		seenWeb uint8 = 1 << iota
		seenFetch
	)
	var seen uint8
	i := skipSpace(v, 1)
	for {
		i = skipSpace(v, i)
		if i >= len(v) || v[i] != '"' {
			return
		}
		key, next := parseJSONString(v, i)
		if next < 0 {
			return
		}
		i = skipSpace(v, next)
		if i >= len(v) || v[i] != ':' {
			return
		}
		i = skipSpace(v, i+1)
		if i >= len(v) {
			return
		}
		vEnd := skipValue(v, i)
		if vEnd < 0 {
			return
		}
		val := v[i:vEnd]
		switch len(key) {
		case 19: // web_search_requests
			if seen&seenWeb == 0 && bytes.Equal(key, webSearchRequestsKeyBytes) {
				seen |= seenWeb
				f.web, f.webSet = parseStrictIntToken(val)
			}
		case 18: // web_fetch_requests
			if seen&seenFetch == 0 && bytes.Equal(key, webFetchRequestsKeyBytes) {
				seen |= seenFetch
				f.fetch, f.fetchSet = parseStrictIntToken(val)
			}
		}
		i = skipSpace(v, vEnd)
		if i >= len(v) {
			return
		}
		if v[i] == ',' {
			i++
			continue
		}
		return
	}
}

// mergeCacheState 把一帧扫描结果合并进跨帧缓存状态（spec R2；零分配）：
//  1. 扁平 total 只增不减（cc = max(所见最大值, 帧值)）——message_delta 的扁平
//     计数是累计值，递减/归零只能是畸形上游；last-wins 会让 delta 的 0 把
//     start 已确认的量清零（PR #32073 同型入口）。
//  2. 明细 presence 覆盖（**负明细也覆盖**——旧行为冻结；负值由 finalize 的
//     非负明细和吞掉）。
//
// **1h 的唯一写入点就是这里**；帧内不 finalize（R1.2）。
func (f *anthropicUsageFrame) mergeCacheState(st *anthropicCacheState) {
	if f.ccSet && f.cc > st.cc {
		st.cc = f.cc
	}
	if f.fiveMinSet {
		st.fiveMin = f.fiveMin
	}
	if f.oneHourSet {
		st.oneHour = f.oneHour
	}
}

// mergeToolUse 宿主工具两键的跨帧 presence 覆盖（R2.3）：显式 0 覆盖为 0，
// 缺失/非严格整数 token 保留旧值。
func (f *anthropicUsageFrame) mergeToolUse(dst *domain.ToolCallCounts) {
	if f.webSet {
		dst.WebSearch = f.web
	}
	if f.fetchSet {
		dst.WebFetch = f.fetch
	}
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

// responsesTerminalUsage 流式热路径的**字节入口**（只有裸字节、没有帧分类结果的
// 站点用它，例如 WS 轮的 `round.observeTerminal`）：终态帧 → 元组 + ok。
//
// 判据**不自己比字节**：复用 `classifyResponsesData`（帧分类唯一实现，含 wire 前缀
// 快路），接受 `response.completed` **或** `response.incomplete`。此前这里自带一份
// `bytes.Equal(type, completedTypeBytes)`，于是 incomplete 帧恒返 false——
// 而 `response.incomplete` 的 usage 是那一轮**唯一**的用量（`max_output_tokens`
// 截断是合法的一轮），漏取等于计 0（spec backlog-behavior-fixes S2）。
//
// **不含 failed**：`response.failed` 也带 `response.usage`，但那一轮没有可交付产出，
// 记账走错误行（见 `respFrameKind.usageTerminal`）。
//
// 已有 `responsesFrameInfo` 的站点（`caller_responses` / `codex_responses_http`）与
// 已有 `respFrameKind` 的站点（`ws_relay`）**不要**走本函数：它们各自的谓词
// （`info.usageTerminal()` / `kind.usageTerminal()`）是同一事实的零成本形态，再调
// 本函数等于每帧多分类一次（§10-3 的口径）。
//
// missing 语义与其余提取同族：终态命中但 response.usage 缺失或为 null（error 终态
// 形状）→ ok=false（调用方保留此前累积值，不用零值覆盖）。
func responsesTerminalUsage(data []byte) (usageTuple, bool) {
	if !classifyResponsesData(data).usageTerminal() {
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

// clampCacheCount 缓存分量的**唯一非负归一实现**（spec 2026-12-07-stats-cache-backlog
// D9）：上游可下发负的 `cached_tokens` / `cache_write_tokens` /
// `cache_read_input_tokens`（`scanIntValueOK` 与 gjson 都接受 `-N`），而
// `AttemptOutcome.Validate()` 要求 token 分量 ≥0——负缓存值会让 chat 车道
// （`caller_chat_outcome.go`）与 WS 轮（`ws_report.go`）在 `buildLog` 之前就
// 报错、**整行 usage_logs 不落**（codex HTTP 的错误被丢弃，行照落但列仍为负）。
// 因此归一必须发生在 token 解析处，且只在**四个读点**发生：
//
//  1. `usageFieldsFromInterval` 的 cr/cc（流式 chat/responses 共用）；
//  2. `scanAnthropicUsageFrame` 的 case 23（cache_read_input_tokens）；
//  3. `chatUsageFromResponse` 的 cr/cc（非流式）；
//  4. `responsesUsageFromResponse` 的 cr/cc（非流式）。
//
// **禁止**在 `buildLog`、`usageTuple` 构造点或 `AttemptUsage` 再加第二处钳制：
// 与提取同源才能保住恒等式
// `TotalTokens = InputTokens + CacheReadTokens + CacheCreationTokens + OutputTokens`
// （`buildLog` 只合成）。热路径零分配（一次整数比较，可内联）。
//
// 名字刻意**不叫** `nonNeg`：`internal/service/pricing.go` 有一个同名但签名/语义
// 完全不同（`func(v *int64, name string) error`）的局部闭包，两者无关，
// `grep nonNeg` 会歧义。
func clampCacheCount(v int64) int64 {
	if v < 0 {
		return 0
	}
	return v
}

// deductCacheTokens OpenAI 族输入归一（spec 2026-08-25；2026-09-29 P0-2 纳入
// cache_write）：OpenAI 语义 input_tokens 为 gross，cached_tokens ⊆ input_tokens
// 且 cache_write_tokens ⊆ input_tokens（唯一口径见 internal/protoconv/protoconv.go
// 顶部），InputTokens 承载**净可计费输入**（扣除缓存读 + 缓存写；cr/cc 分别按
// CacheReadPerM / CacheWritePerM 单列计价——否则缓存部分被 input 价与缓存价
// 重复计费）。Anthropic 语义 cache_read ∉ input_tokens（net），不经本函数。
// 病态上游 cr+cc > it → 钳 0 防负车道（cr/cc 原样保留）。cr/cc 均缺失或 ≤0 →
// 恒等（负值视同缺失）。
//
// **职责不变**：本函数只算净额。函数体里的 cr/cc 非负钳制是**防御性副本**
// ——调用方现在一律传入已归一的非负值（见 clampCacheCount 的四个读点），这里再钳一次
// 只是为了让「净额计算」本身对任意入参成立（`cache = cr + cc` 不会因负值
// 反向放大 it）；**不是**归一入口，别把它当唯一钳点。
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

// usageFieldsFromInterval 从 usage 值区间提取四计数元组（chat/responses 两协议
// 共用——字段名按协议经参数注入：chat 为 prompt_tokens/completion_tokens/
// prompt_tokens_details.cached_tokens，responses 为 input_tokens/output_tokens/
// input_tokens_details.cached_tokens；cr/cc 在 crKey 对象内，cc 取
// cache_write_tokens 两协议同构）。crKey 恒非 nil（调用方按协议注入其
// cached_tokens 内嵌路径——评审认定 nil 分支死代码；Anthropic 不经本 helper，
// 其 cr 由 Anthropic 帧扫描器（scanAnthropicUsageFrame）直读
// cache_read_input_tokens）。键名不匹配/缺失
// → 0（与 gjson 缺失 = 0 等价）。
// 出口施加 deductCacheTokens 归一——it 为可计费输入（uncached = input − cr − cc，
// spec 2026-08-25 + P0-2）。
// **不提取上游 `total_tokens`**（spec 2026-12-07-stats-cache-accounting §2）：
// total 是派生量，唯一计算点在 buildLog（`(it + ii) + cr + cc + (ot + io)`，即
// gross 输入 + 输出）。额度也不看 total——扣减走 `DeductQuota(l.KeyID, l.Cost)`
// （forward.go:260 附近），故上游 total 与本算式的关系无需保持数值恒等。
func usageFieldsFromInterval(raw []byte, itKey, otKey, crKey []byte) usageTuple {
	var u usageTuple
	u.it = scanFieldInt64(raw, itKey)
	u.ot = scanFieldInt64(raw, otKey)
	if s, e, ok := scanKeyValue(raw, crKey); ok {
		// 读点 1/4（流式共用）：**赋值即钳后值**——返回值就是归一结果，下游
		// （含 deductCacheTokens 与 buildLog）不再有第二处钳制。
		u.cr = clampCacheCount(scanFieldInt64(raw[s:e], cachedTokensKeyBytes))
		u.cc = clampCacheCount(scanFieldInt64(raw[s:e], cacheWriteTokensKeyBytes))
	}
	u.it = deductCacheTokens(u.it, u.cr, u.cc)
	return u
}

// scanFieldInt64 定位键值区间并解析 int64（缺失/不可解析 → 0）。
// 唯一解析路径就是 scanKeyValue + scanIntValueOK（不维护第二份解析）。
func scanFieldInt64(raw []byte, key []byte) int64 {
	s, e, ok := scanKeyValue(raw, key)
	if !ok {
		return 0
	}
	v, _ := scanIntValueOK(raw[s:e])
	return v
}

// scanIntValueOK 值区间 → (int64, 可解析)，是 **Anthropic 计数字段**的接受域
// （it/ot/cr/cc + cache_creation 两明细）：裸十进制整数或引号十进制串（引号串
// 剥引号后 ParseInt），`+3` 也接受（ParseInt 前导符号）；null/浮点/指数/超
// int64/bool/未闭合串 → (0,false)。`string([]byte)` 转换走编译器免分配优化
// 路径（AllocsPerRun 0 由测试钉住）。
//
// 与旧 gjson 非流式路径的病态差异（spec §4.6 全表；方向一律「保守 0/false」，
// 即少收）：
//   - float 字面（12.5）：旧 gjson safeInt 截断取 12，本实现 ParseInt 报错
//   - 非纯十进制整数（1e3/超 int64 回绕）：旧 gjson parseInt 无溢出检查
//   - 字符串数字含 \uXXXX 转义（"1\u0032"）：旧 gjson 值 unescape 后解析，本
//     实现 parseJSONString 转义原样保留 → ParseInt 失败
//   - bool 字面：旧 gjson true → 1 / false → 0，本实现非数字字面 → 不可解析
//
// 严格 token 域（server_tool_use 两键）**不是**本函数：见 parseStrictIntToken。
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

// parseStrictIntToken 严格整数 token 解析（server_tool_use 两键的 presence 判据，
// hosted-tool spec R2.3 冻结）：可选 '-' + ≥1 位十进制数字，数字后仅允许空白到
// 区间末。`007`→7、`-0`→0、空白包围→值；`+3` 拒绝（首字节 '+' 不是 '-'/数字）；
// `-1e3`/引号串/浮点/布尔/对象/数组/超 int64 → (0,false) 即按「缺失」保留旧值。
//
// **M-7「双解析域勿混用」唯一实现**：本函数与 scanIntValueOK 是两个不同接受域，
// 不得合并/互相替代——
//   - scanIntValueOK（Anthropic 计数字段 it/ot/cr/cc/明细）：额外接受引号十进制
//     串与 `+3`，因为 Anthropic 计数字段实际出现过字符串数字形态；
//   - 本函数（hosted 工具调用两键）：只认**完整 JSON 整数 token**。只验首字节
//     数字不够：1e3/12.5/2x 会被宽松解析成 1/12/2 且 presence=true，把此前累计
//     的 server_tool_use 计数**覆盖成错值**；超 int64 的整数 token 同样按缺失
//     保留——绝不能用解析失败的 0 覆盖旧计数。
func parseStrictIntToken(raw []byte) (int64, bool) {
	i := 0
	if i < len(raw) && raw[i] == '-' {
		i++
	}
	digitsAt := i
	for i < len(raw) && raw[i] >= '0' && raw[i] <= '9' {
		i++
	}
	if i == digitsAt {
		return 0, false // 无数字：空值 / 只有负号 / 非数字首字节
	}
	tokenEnd := i
	// 数字后只允许空白到区间末（scanKeyValue 的正常区间不含尾随空白，这里
	// 防御性兜底；任何其它字符——小数点/指数/字母/JSON 垃圾——都判非整数）。
	for i < len(raw) {
		if !isWS(raw[i]) {
			return 0, false
		}
		i++
	}
	n, err := strconv.ParseInt(string(raw[:tokenEnd]), 10, 64)
	if err != nil {
		return 0, false // 超 int64 等不可表示形态：按缺失处理（保留旧值）
	}
	return n, true
}

// chatUsageFromResponse 非流式 chat 响应用量：直接读上游原始 JSON 字节
// （去 SDK 后不再有结构体/RawJSON 之分）——cr = prompt_tokens_details.cached_tokens、
// cc = prompt_tokens_details.cache_write_tokens。调用方已保证 200 响应体是 JSON。
// 出口施加 deductCacheTokens 归一（spec 2026-08-25 + P0-2）——it 为可计费输入
// （input − cached − cache_write）。
// **不提取上游 `total_tokens`**（spec 2026-12-07-stats-cache-accounting §2）：
// total 是派生量，唯一计算点在 buildLog（gross 输入 + 输出）。上游 total 与
// in+out 的历史分歧因此不再有承载面。
func chatUsageFromResponse(data []byte) (it, ot, cr, cc int64) {
	u := gjson.GetBytes(data, "usage")
	if u.Type != gjson.JSON {
		return 0, 0, 0, 0
	}
	it, ot = u.Get("prompt_tokens").Int(), u.Get("completion_tokens").Int()
	// 读点 3/4（非流式 chat）：gjson 直读的缓存分量在这里归一，钳后值即返回。
	cr = clampCacheCount(u.Get("prompt_tokens_details.cached_tokens").Int())
	cc = clampCacheCount(u.Get("prompt_tokens_details.cache_write_tokens").Int())
	return deductCacheTokens(it, cr, cc), ot, cr, cc
}

// gemini 用量键（spec chat-to-gemini §4.3/§4.6）
var (
	geminiUsageKeyBytes       = []byte("usageMetadata")
	geminiPromptKeyBytes      = []byte("promptTokenCount")
	geminiCandidatesKeyBytes  = []byte("candidatesTokenCount")
	geminiThoughtsKeyBytes    = []byte("thoughtsTokenCount")
	geminiCachedContentKey    = []byte("cachedContentTokenCount")
	geminiCandidatesListKey   = []byte("candidates")
	geminiBlockReasonKeyBytes = []byte("blockReason")
)

// geminiHasCandidates 本帧是否带了**非空**候选数组。
//
// 判定必须看**值形态**，不能看键存在性：`"candidates":[]`（显式拦截）与
// `"candidates":null` 在字节上都出现了这个键，语义却是"没有候选"，必须与键缺失
// 同判。此前用 `bytes.Contains(data, `"candidates":`)` 的写法会让 `[]`/`null` 两种
// 形状漏判 ⇒ 客户端面用量归 0 而 `usage_logs.InputTokens` 记 9（账单与响应不一致）。
//
// 走既有 `usageInterval`（= `scanKeyValue` 顶层精确键 + 值区间）：缺失/null 都
// `ok=false`（null 首字节是 `n`，不是 `{`/`[`），零分配、不引 gjson。
//
// 空数组判定按**形态**而不是字节比较 `[]`：上游/中间层会发出带空白的非规范形态
// （`[ ]`、`[\n]`、`[ \n ]`），与 protoconv 侧的 `len(cands.Array()) == 0`
// 必须同判——否则同一种"没有候选"在两边一个是 0 一个是 9（账单与响应不一致）。
func geminiHasCandidates(data []byte) bool {
	raw, ok := usageInterval(data, geminiCandidatesListKey)
	if !ok {
		return false
	}
	raw = bytes.TrimSpace(raw)
	if len(raw) < 2 || raw[0] != '[' || raw[len(raw)-1] != ']' {
		return true // 非数组形态（异常/非规范值）：按"有候选"处理，不冒误计 0 的险
	}
	// 方括号内除空白外还有内容 ⇒ 非空数组。
	return skipSpace(raw, 1) != len(raw)-1
}

// geminiUsageFields gemini 上游 `usageMetadata` 的**逐字段**提取结果。
//
// 为什么不是 `(it, ot, cr, ok)`：`usageMetadata` 是**累计值快照**，流式每帧只带
// 变化的键。用"对象存在"当开关会把缺失键读成归零：
//   - 帧1 `{prompt:1000, candidates:500}` + 帧2 `{prompt:1000}` ⇒ 少收 500 输出；
//   - 帧1 带 `cachedContentTokenCount:800`、帧2 无该键 ⇒ 净额 200 变 1000（多收 800 输入）；
//   - 任一帧 `"usageMetadata":{}` ⇒ 三值全清零。
//
// 因此提取层给"存在位"，由调用方决定叠加语义：非流式直接 `tuple()`；流式用
// `merge` 逐字段覆盖（见 `caller_converted.go` 的 gemini case）。
type geminiUsageFields struct {
	prompt int64 // promptTokenCount（gross）
	out    int64 // candidatesTokenCount + thoughtsTokenCount
	cached int64 // cachedContentTokenCount

	hasPrompt bool
	hasOutput bool
	hasCached bool
}

// any 是否提到了任何用量字段（流式据此决定要不要赋值）。
func (g geminiUsageFields) any() bool {
	return g.hasPrompt || g.hasOutput || g.hasCached
}

// merge 把一帧的用量**按字段**叠加进累计状态（存在才覆盖，缺失保持）。
func (g *geminiUsageFields) merge(next geminiUsageFields) {
	if next.hasPrompt {
		g.prompt, g.hasPrompt = next.prompt, true
	}
	if next.hasOutput {
		g.out, g.hasOutput = next.out, true
	}
	if next.hasCached {
		g.cached, g.hasCached = next.cached, true
	}
}

// tuple 出口归一：输入折净额（input − cached），输出与缓存分量原样返回。
func (g geminiUsageFields) tuple() (it, ot, cr int64) {
	cr = clampCacheCount(g.cached)
	return deductCacheTokens(g.prompt, cr, 0), g.out, cr
}

// geminiUsage 是 gemini 上游用量的**唯一**提取实现（非流式与流式同一个函数：
// 两者读的是同一个 `usageMetadata` 对象，差别只在调用点是否逐字段覆盖）。
//
// 口径（三条反向共用）：
//   - `promptTokenCount` 是 **gross**（官方注释即"含缓存"）⇒ `tuple()` 用
//     `deductCacheTokens` 折成净额，缓存分量另行返回；
//   - 输出 = `candidatesTokenCount + thoughtsTokenCount`（思考 token 是输出的
//     一部分，上游单列但计费口径包含它）；
//   - `cachedContentTokenCount` 是缓存命中（`clampCacheCount` 归一）；
//   - 上游 `totalTokenCount` **不提取**（total 唯一计算点在 buildLog，见报告 D8）。
//
// **拦截响应计 0**（spec §4.3/§4.5）：`promptFeedback.blockReason` 存在且整包无
// `candidates` ⇒ 上游没产出任何 token，返回"显式零"（三个存在位都置真但值为 0），
// 让流式累计状态也被清零；否则会把 `usageMetadata.promptTokenCount` 当消耗收钱。
//
// 用字节扫描而不是 gjson：本文件的不变量是「Anthropic 路径零 gjson」且只有两个
// chat/responses 读点保留 gjson 路径（legacy_helpers_gate_test 钉住），流式这里
// 又是每帧热路径——`usageInterval` + `scanFieldInt64` 与 chat 流式同源、零分配。
func geminiUsage(data []byte) geminiUsageFields {
	if bytes.Contains(data, geminiBlockReasonKeyBytes) && !geminiHasCandidates(data) {
		// 拦截：无候选内容，用量记 0（存在位全真 = "本帧明确声明零消耗"）。
		return geminiUsageFields{hasPrompt: true, hasOutput: true, hasCached: true}
	}
	raw, ok := usageInterval(data, geminiUsageKeyBytes)
	if !ok {
		return geminiUsageFields{}
	}
	var g geminiUsageFields
	if bytes.Contains(raw, geminiPromptKeyBytes) {
		g.prompt, g.hasPrompt = scanFieldInt64(raw, geminiPromptKeyBytes), true
	}
	if bytes.Contains(raw, geminiCandidatesKeyBytes) {
		g.out, g.hasOutput = scanFieldInt64(raw, geminiCandidatesKeyBytes), true
	}
	if bytes.Contains(raw, geminiThoughtsKeyBytes) {
		g.out += scanFieldInt64(raw, geminiThoughtsKeyBytes)
		g.hasOutput = true
	}
	if bytes.Contains(raw, geminiCachedContentKey) {
		g.cached, g.hasCached = scanFieldInt64(raw, geminiCachedContentKey), true
	}
	return g
}

// responsesUsageFromResponse 非流式 Responses 响应用量：读上游原始 JSON 字节
// （input_tokens_details.cached_tokens / cache_write_tokens）。出口施加
// deductCacheTokens 归一（spec 2026-08-25 + P0-2）。
// 上游 `total_tokens` 同样不提取（total 唯一计算点在 buildLog）。
func responsesUsageFromResponse(data []byte) (it, ot, cr, cc int64) {
	u := gjson.GetBytes(data, "usage")
	if u.Type != gjson.JSON {
		return 0, 0, 0, 0
	}
	it, ot = u.Get("input_tokens").Int(), u.Get("output_tokens").Int()
	// 读点 4/4（非流式 responses）：同上，归一在读取处、返回钳后值。
	cr = clampCacheCount(u.Get("input_tokens_details.cached_tokens").Int())
	cc = clampCacheCount(u.Get("input_tokens_details.cache_write_tokens").Int())
	return deductCacheTokens(it, cr, cc), ot, cr, cc
}

// anthropicUsageFromResponse 非流式 Anthropic 响应用量 → usageTuple（**与流式
// 同源**：同一个 scanAnthropicUsageFrame 单遍扫描 + merge + finalize，spec
// 2026-12-03-cache-ttl-perf R3/R4——非流式 gjson 路径已删除）。
//
// 接受域差异（vs 旧非流式 gjson，spec §4.6 全表）是**已裁决**的两向容差：
// 数值类一律「少收」（浮点/1e3/bool/饱和溢出/转义串 → 0），body 级非法前缀
// 「多收」（扫描器不要求整包 JSON 合法）、BOM 前缀「少收」（顶层非 `{` 即
// 无 usage）。缺逗号按 §4.2 保守退出（首键后少收）；usage 值未闭合 → 全 0。
// 不引入 body 级 json.Valid。
// 本实现 supersede 功能 spec 2026-12-01-cache-ttl-billing 的 R1.4/Q3（旧裁决
// 「非流式 it/ot/tt/cr 保持 gjson、且只有流式承诺零分配」已废：两车道同源、非流式
// 也零分配，spec 2026-12-03-cache-ttl-perf R4 记录）。
func anthropicUsageFromResponse(data []byte) usageTuple {
	f, ok := scanAnthropicUsageFrame(data, false)
	if !ok {
		return usageTuple{}
	}
	var st anthropicCacheState
	f.mergeCacheState(&st)
	cc, cc1h := st.finalize()
	u := usageTuple{it: f.it, ot: f.ot, cr: f.cr, cc: cc, cc1h: cc1h}
	f.mergeToolUse(&u.tools)
	return u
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
		c.observeTerminal(data)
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

// observeTerminal 终态帧取代 done 累加值：**仅当 response.output 定位成功**（R2.2
// 无环退化方向②/③/④的根因守卫）。
//
// 名字是 terminal 而不是 completed（A 裁 A-Minor-4）：WS 轮由
// `round.observeTerminal` 转发，那里喂进来的终态帧**可以是 completed 也可以是
// incomplete**（上游截断）——两者都带完整 `output[]`，都该作权威值（见 round.go
// 的 `observeTerminal` 头注释）。HTTP 车道目前只经 `onFrame` 的
// `respFrameCompleted` 分支进来（分类器把 incomplete 单列，未走本函数 ⇒ 该车道
// 保留 done 累加值）。改名不改行为，四个调用面（HTTP onFrame / WS round /
// 两处测试）同名同义。
func (c *respStreamCounts) observeTerminal(data []byte) {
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
