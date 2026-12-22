// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package protoconv

// chat→resp 方向（压测主路径 优化）：请求/响应/流式帧转换均为字节级——
// 不 Unmarshal 到 map[string]any/结构体中间对象，直接对源 JSON 做字段级
// 原始字节提取（gjson，SDK 字节级白名单过滤模式：预筛 + 提取 + 拼接），
// 无需改写的值原字节透传（转义/格式原样保留，解析结果与 map 重排重编码
// 等价）；仅 messages→input、tools、tool_choice 等结构差异字段做消息级/
// 工具级局部处理。输出单缓冲直写（请求/响应按输入长度预分配一次；流式帧
// 复用 StreamMapper 缓冲，逐帧零分配）。语义与 map 版逐字段一致（测试钉住）。

import (
	"encoding/json"
	"errors"
	"unsafe"

	"github.com/tidwall/gjson"

	"github.com/is7qin/c3api/internal/domain"
)

// chatToRespRequest 客户端 chat 请求体 → resp 请求体。字段映射按 Responses
// API 规范（语义与 map 版完全一致）：
//   - messages → input：system / developer → developer 消息项（文本规则相同，
//     assistant 历史的文本部件写 output_text 并附 annotations:[]（RT1/J3））；
//     user/assistant → message 项；assistant tool_calls → 独立 function_call
//     项；tool 消息 → function_call_output 项
//   - max_tokens / max_completion_tokens → max_output_tokens（两者都给时以
//     max_completion_tokens 为准）
//   - tools → tools（{type:"function"} 内嵌扁平化，strict 透传）；
//     tool_choice → tool_choice（{type:"function",function:{name}} 扁平化）
//   - 同名字段透传：model/temperature/top_p/stream/parallel_tool_calls/
//     user/metadata/store（null 值省略，pass 语义）
//   - 显式缓存参数独立透传：prompt_cache_key 非空，prompt_cache_retention
//     只认 in-memory / 24h；同名重复或取值无效只省略该字段
//   - response_format → text.format；reasoning_effort → reasoning.effort
//   - resp 无对应参数 → 按规范丢弃
//
// 输出顶层键序与 map marshal 的排序键序一致（透传值保留源格式
// 而非重排重编码——如 parameters 内空白/键序原样，JSON 语义等价非逐字节）。
func chatToRespRequest(body []byte) ([]byte, error) {
	if !json.Valid(body) {
		return nil, errors.New("invalid JSON")
	}
	// 只在本次同步转换内只读借用 body，省去 ParseBytes 的整段复制。
	// Raw/Str 及工具配对索引不能留到返回后；输出另建缓冲，错误和计数只用常量。
	root := gjson.Parse(unsafe.String(unsafe.SliceData(body), len(body)))
	if !root.IsObject() {
		// null 体与 map 版对齐：decodeObj 解码 null → nil map → 空输出 {}；
		// 其余非对象顶层拒绝。
		if root.Type != gjson.Null {
			return nil, errors.New("invalid JSON: top-level must be an object")
		}
	}
	// ForEach 已解码 k.Str，值仍借用原始 JSON。除缓存参数外沿用 last-wins。
	var (
		msgs, maxCT, maxT, toolChoice, tools, respFormat, reasoningEffort gjson.Result
		model, temperature, topP, stream, parallel, user, metadata, store string
		cacheKey, retention                                               string
		seenKey, seenRetention                                            bool
	)
	root.ForEach(func(k, v gjson.Result) bool {
		switch k.Str {
		case "messages":
			msgs = v
		case "max_completion_tokens":
			maxCT = v
		case "max_tokens":
			maxT = v
		case "tool_choice":
			toolChoice = v
		case "tools":
			tools = v
		case "response_format":
			respFormat = v
		case "reasoning_effort":
			reasoningEffort = v
		case "model":
			model = v.Raw
		case "temperature":
			temperature = v.Raw
		case "top_p":
			topP = v.Raw
		case "stream":
			stream = v.Raw
		case "parallel_tool_calls":
			parallel = v.Raw
		case "prompt_cache_key":
			if !seenKey && v.Type == gjson.String && v.Str != "" {
				cacheKey = v.Raw
			} else {
				cacheKey = ""
			}
			seenKey = true
		case "prompt_cache_retention":
			if !seenRetention && v.Type == gjson.String && (v.Str == "in-memory" || v.Str == "24h") {
				retention = v.Raw
			} else {
				retention = ""
			}
			seenRetention = true
		case "user":
			user = v.Raw
		case "metadata":
			metadata = v.Raw
		case "store":
			store = v.Raw
		}
		return true
	})
	// 旧缓冲可借用被丢弃的缓存字段来展开消息。只补实际发出的字段大小，
	// 长 key 已计入 body，额外空间按消息和工具的结构开销封顶。
	extra := 0
	if cacheKey != "" {
		extra = len(`,"prompt_cache_key":`) + len(cacheKey)
	}
	if retention != "" {
		extra += len(`,"prompt_cache_retention":`) + len(retention)
	}
	const slack = 64
	reserve := slack + min(extra, 2*len(msgs.Raw)+len(tools.Raw))
	out := make([]byte, 0, len(body)+reserve)
	out = append(out, '{')
	first := true
	if msgs.Exists() && msgs.IsArray() {
		first = false
		out = append(out, `"input":`...)
		out = appendChatInputItems(out, msgs)
	}
	inputEnd := len(out)
	if maxCT.Exists() {
		out = appendField(out, &first, "max_output_tokens", maxCT.Raw)
	} else if maxT.Exists() {
		out = appendField(out, &first, "max_output_tokens", maxT.Raw)
	}
	if rawNotNull(metadata) {
		out = appendField(out, &first, "metadata", metadata)
	}
	if rawNotNull(model) {
		out = appendField(out, &first, "model", model)
	}
	if rawNotNull(parallel) {
		out = appendField(out, &first, "parallel_tool_calls", parallel)
	}
	appendCache := func(out []byte) []byte {
		if cacheKey != "" {
			out = appendField(out, &first, "prompt_cache_key", cacheKey)
		}
		if retention != "" {
			out = appendField(out, &first, "prompt_cache_retention", retention)
		}
		return out
	}
	cacheAt := len(out)
	delayCache := false
	if extra != 0 && !first {
		// 已写 input 的实际长度决定缓存字段放置。工具尾部保留原有一次性扩容
		// 路径，纯文本尾部则在前缀已经吃掉初始容量后延后插入，避免 key 和尾部
		// 跨两个容量档位。
		if tools.Exists() && tools.IsArray() {
			limit := inputEnd + len(body) - len(msgs.Raw) + slack + len(tools.Raw)/4
			if cacheAt+extra+1 > cap(out) {
				grown := make([]byte, cacheAt, limit)
				copy(grown, out)
				out = grown
			} else {
				delayCache = limit > cap(out)
			}
		} else {
			delayCache = cacheAt > len(msgs.Raw)+reserve
		}
	}
	if !delayCache {
		out = appendCache(out)
	}
	// reasoning.summary 必须带 "auto"：只发 effort 时上游仅回 encrypted_content，
	// chat 客户端看不到任何思考文本（issue 46）。
	effort := reasoningEffortRaw(reasoningEffort)
	if effort != "" {
		// reasoning 字段对所有白名单值原样写出（含 "none"：忠实透传给上游，OpenAI
		// 侧接受该值）。
		out = appendField(out, &first, "reasoning", `{"effort":`+effort+`,"summary":"auto"}`)
	}
	// 采样参数的丢弃只发生在 reasoning **真正开启**时：`none` ≡ 关闭推理，此时
	// 客户端的 temperature / top_p 必须原样保留（`minimal` 及以上仍算开启）。
	//
	// 注意 reasoningEffortRaw 返回的是**带引号的原始文本**（直接拼进 JSON），
	// 故用 rawStrEq 比较而不是字符串字面量比较。
	reasoningOn := effort != "" && !rawStrEq(effort, "none")
	if rawNotNull(store) {
		out = appendField(out, &first, "store", store)
	}
	if rawNotNull(stream) {
		out = appendField(out, &first, "stream", stream)
	}
	// reasoning 开启时丢弃 temperature / top_p（spec §3.2：所有目标方向同口径）
	// ——思考与自定义采样不兼容，同时带上游行为不可预期。
	if !reasoningOn && rawNotNull(temperature) {
		out = appendField(out, &first, "temperature", temperature)
	}
	if tc := chatToolChoiceRaw(toolChoice); tc != "" {
		out = appendField(out, &first, "tool_choice", tc)
	}
	if tf := textFormatRaw(respFormat); tf != "" {
		out = appendField(out, &first, "text", tf)
	}
	if tools.Exists() && tools.IsArray() {
		if !first {
			out = append(out, ',')
		}
		first = false
		out = append(out, `"tools":[`...)
		out = appendToolsMapped(out, tools, toolsRespFromChat)
		out = append(out, ']')
	}
	if !reasoningOn && rawNotNull(topP) {
		out = appendField(out, &first, "top_p", topP)
	}
	if rawNotNull(user) {
		out = appendField(out, &first, "user", user)
	}
	if delayCache {
		// 工具扁平化可增可减。按实际长度（含右花括号）决定是否扩容，
		// 空间足够时原地右移尾部。input 已写出，缓存字段都带前导逗号。
		tail := out[cacheAt:]
		end := len(out) + extra
		out = out[:cacheAt]
		if end+1 > cap(out) {
			grown := make([]byte, cacheAt, end+1)
			copy(grown, out)
			out = grown
		}
		copy(out[cacheAt+extra:end], tail)
		out = appendCache(out)[:end]
	}
	out = append(out, '}')
	return out, nil
}

// appendChatInputItems messages 数组 → resp input 项数组（逐消息局部处理：
// 角色/内容/工具调用按语义映射，内容值原字节透传）。每个分支先向内容模型
// （dirChatToResp）要该 (形状, role) 的策略行，再由行名决定目标类型。
func appendChatInputItems(out []byte, msgs gjson.Result) []byte {
	out = append(out, '[')
	n := 0
	// 工具配对索引（toolpair.go，spec S4）：**每请求至多一次**扫 messages，惰性——
	// 没有工具结果的请求一次都不扫。声明在这里（而不是调用方）是为了让它跟着
	// 遍历闭包的环境走：值语义零额外分配，`TestHotPathAllocs` 钉住。
	var ix toolPairIndex
	msgs.ForEach(func(_, mv gjson.Result) bool {
		m := mv
		if !m.IsObject() {
			return true
		}
		role := m.Get("role")
		content := m.Get("content")
		r := roleOf(role.Raw)
		switch {
		case r == roleSystem || r == roleDeveloper:
			// system / developer → developer 消息项（文本非空才产生，contentTextRaw 语义）
			rw, ok := mapsTo(dirChatToResp, shCSysdevText, r)
			if !ok {
				return true
			}
			if t, hasText, nonEmpty := contentTextRaw(content); hasText && nonEmpty {
				if n > 0 {
					out = append(out, ',')
				}
				n++
				out = append(out, `{"content":[`...)
				out = appendRespTextPart(out, t, rw)
				out = append(out, `],"role":"developer","type":`...)
				out = appendQuoted(out, rw.name)
				out = append(out, '}')
			}
		case r == roleUser || r == roleAssistant:
			// user/assistant → message 项（部件原字节映射；无部件 → 回退）
			start := len(out)
			if n > 0 {
				out = append(out, ',')
			}
			out = append(out, `{"content":[`...)
			var parts int
			out, parts = appendContentParts(out, content, r)
			if parts == 0 {
				out = out[:start]
			} else {
				// 项类型名由行数据提供（shCUserText/shCAsstText 均为 polMap）；
				// 掩码外本不可达（chatTextShape 已按 role 选行），仍留显式兜底，
				// 避免 rw.name=="" 写出 "type":""。
				name := "message"
				if rw, ok := mapsTo(dirChatToResp, chatTextShape(r), r); ok {
					name = rw.name
				}
				out = append(out, `],"role":`...)
				out = append(out, role.Raw...)
				out = append(out, `,"type":`...)
				out = appendQuoted(out, name)
				out = append(out, '}')
				n++
			}
			// assistant tool_calls → 独立 function_call 项（保持原顺序）
			if r == roleAssistant {
				tcs := m.Get("tool_calls")
				if !tcs.IsArray() {
					return true
				}
				tcs.ForEach(func(_, tc gjson.Result) bool {
					if !tc.IsObject() {
						return true
					}
					fn := tc.Get("function")
					if !fn.IsObject() {
						return true
					}
					rw, ok := mapsTo(dirChatToResp, shCAsstToolFunction, r)
					if !ok {
						return true
					}
					if n > 0 {
						out = append(out, ',')
					}
					n++
					// 请求方向**不写 item id**：Responses 的 function_call.id 是
					// 可选**项 id**（写上就必须以 `fc_` 开头），而 chat 的
					// tool_calls[].id 是**配对键 call id**（`call_…`，或别家上游
					// 的任意前缀）。把它塞进 id 会被上游 400：
					// 「Invalid 'input[N].id': 'call_…'. Expected an ID that
					// begins with 'fc'」（官方输入类型 ResponseFunctionToolCallParam
					// 里 id 非必填、call_id 才是必填配对键）。配对只依赖 call_id，
					// 省略 id 语义无损。
					idRaw := strOrEmpty(tc.Get("id"))
					out = append(out, `{"arguments":`...)
					out = append(out, strOrEmpty(fn.Get("arguments"))...)
					out = append(out, `,"call_id":`...)
					out = append(out, idRaw...)
					out = append(out, `,"name":`...)
					out = append(out, strOrEmpty(fn.Get("name"))...)
					out = append(out, `,"type":`...)
					out = appendQuoted(out, rw.name)
					out = append(out, '}')
					return true
				})
			}
		case r == roleTool:
			// tool/function 消息 → function_call_output 项。`call_id` 必须是**声明的**
			// 调用 id：`tool` 消息用 tool_call_id 回配，legacy `function` 消息写的是
			// 函数名（不是 call id）⇒ 按名回配后写声明里的 id。回配不到 ⇒ 丢弃并
			// 计 `tool_result_orphan`（此前照发引用原文：legacy 时写的是函数名，
			// 上游 400）。
			legacy := rawStrEq(role.Raw, "function")
			sh := shCToolMsg
			if legacy {
				sh = shCFunctionMsg
			}
			if _, ok := mapsTo(dirChatToResp, sh, r); !ok {
				return true
			}
			if t, hasText, _ := contentTextRaw(content); hasText {
				// 引用抽取是**单点**（`toolPairRefsOf`：tool_call_id 权威、name 是
				// legacy 兜底——字段事实，与角色无关；三面同一实现，A-Minor-1）。
				idRef, nameRef := toolPairRefsOf(m)
				ref, ok := ix.pairToolResult(msgs, domain.ProtocolConvertChatToResp, idRef, nameRef)
				if !ok {
					return true
				}
				if n > 0 {
					out = append(out, ',')
				}
				n++
				out = appendToolResult(out, tgtResp, ref.idRaw, t, true)
			}
		}
		return true
	})
	out = append(out, ']')
	return out
}

// chatTextShape 文本部件的形状（user 与 assistant 是不同成员：resp 目标的
// assistant 文本只收 output_text，RT1）。
func chatTextShape(r role) shape {
	if r == roleAssistant {
		return shCAsstText
	}
	return shCUserText
}

// appendRespTextPart 追加 resp 目标的单个文本部件：assistant 附 annotations
// 并写 output_text（J3/RT1），其余角色写 input_text。
func appendRespTextPart(out []byte, raw string, rw row) []byte {
	if rw.ann {
		out = append(out, `{"annotations":[],"text":`...)
		out = append(out, raw...)
		return append(out, `,"type":"output_text"}`...)
	}
	out = append(out, `{"text":`...)
	out = append(out, raw...)
	return append(out, `,"type":"input_text"}`...)
}

// contentTextRaw 返回 content 的文本 JSON 字符串字面量：字符串 → 原字节透传
// （零拷贝）；text 块数组 → 各块 text 剥离首尾引号后以 \n 拼接再整体包裹
// （joinStrings("\n") 语义，转义逐字符保持、concat 即等价转义——修复：
// raw 自带引号直接拼接会产出 ""a"" 非法 JSON；重建仅发生在多部件场景）。
// 返回 (字面量, 是否有文本, 文本是否非空)。字符串形态零分配。
func contentTextRaw(content gjson.Result) (string, bool, bool) {
	if content.Type == gjson.String {
		return content.Raw, true, len(content.Raw) > 2
	}
	if content.IsArray() {
		var joined []byte
		hasText := false
		nonEmpty := false
		content.ForEach(func(_, p gjson.Result) bool {
			if !p.IsObject() {
				return true
			}
			if rawStrEq(p.Get("type").Raw, "text") {
				if t := p.Get("text"); t.Type == gjson.String {
					// 分隔符按部件计数而非 joined 长度（空字符串
					// 首部件剥引号后 0 字节，按长度判空会丢前导 \n）
					if hasText {
						joined = append(joined, '\\', 'n')
					}
					joined = append(joined, t.Raw[1:len(t.Raw)-1]...)
					hasText = true
					if len(t.Raw) > 2 {
						nonEmpty = true
					}
				}
			}
			return true
		})
		if !hasText {
			return "", false, false
		}
		buf := make([]byte, 0, len(joined)+2)
		buf = append(buf, '"')
		buf = append(buf, joined...)
		buf = append(buf, '"')
		return string(buf), true, nonEmpty
	}
	return "", false, false
}

// appendContentParts content → resp 内容部件数组（直接写入 out），按内容模型
// （dirChatToResp）分派：文本部件 → resp 文本部件（assistant 是 output_text，
// 其余 input_text），image_url 部件 → input_image（url 原字节，string 或
// {url}；detail 为 auto|low|high 时原样写入）。行策略不是 polMap 的部件
// （audio / file / assistant 的图片等）整块丢弃。返回 (out, 部件数)。
func appendContentParts(out []byte, content gjson.Result, r role) ([]byte, int) {
	if content.Type == gjson.String {
		rw, ok := mapsTo(dirChatToResp, chatTextShape(r), r)
		if !ok {
			return out, 0
		}
		return appendRespTextPart(out, content.Raw, rw), 1
	}
	if !content.IsArray() {
		return out, 0
	}
	n := 0
	content.ForEach(func(_, p gjson.Result) bool {
		if !p.IsObject() {
			return true
		}
		sh := chatRespPartShape(r, p)
		rw, ok := mapsTo(dirChatToResp, sh, r)
		if !ok {
			return true
		}
		switch sh {
		case shCUserText, shCAsstText:
			if t := p.Get("text"); t.Type == gjson.String {
				if n > 0 {
					out = append(out, ',')
				}
				n++
				out = appendRespTextPart(out, t.Raw, rw)
			}
		case shCAsstRefusal:
			// refusal 是 resp 的合法输出部件（resp.txt:454），不得整项丢弃
			if rf := p.Get("refusal"); rf.Type == gjson.String {
				if n > 0 {
					out = append(out, ',')
				}
				n++
				out = append(out, `{"refusal":`...)
				out = append(out, rf.Raw...)
				out = append(out, `,"type":"refusal"}`...)
			}
		case shCUserFileData:
			out, n = appendRespFilePart(out, n, p)
		case shCUserImgURL, shCUserImgData, shCUserImgBare64:
			if u, ok := imageURLRaw(p); ok {
				if n > 0 {
					out = append(out, ',')
				}
				n++
				out = append(out, '{')
				if d := imageDetailRaw(p); d != "" {
					out = append(out, `"detail":`...)
					out = append(out, d...)
					out = append(out, ',')
				}
				out = append(out, `"image_url":`...)
				out = append(out, u...)
				out = append(out, `,"type":"input_image"}`...)
			}
		}
		return true
	})
	return out, n
}

// chatRespPartShape chat 内容部件 → chat→resp 的成员形状。assistant 只有
// 「文本」与「其它部件」两类（J2：assistant 不写 image/document，其它部件
// 一律落 c_asst_other_parts 丢弃）；user 的图片按 url 形态分三个成员，
// 未建模部件落 tail。
func chatRespPartShape(r role, p gjson.Result) shape {
	typ := p.Get("type")
	if r == roleAssistant {
		switch {
		case rawStrEq(typ.Raw, "text"):
			return shCAsstText
		case rawStrEq(typ.Raw, "refusal"):
			return shCAsstRefusal
		}
		return shCAsstOtherParts
	}
	switch {
	case rawStrEq(typ.Raw, "text"):
		return shCUserText
	case rawStrEq(typ.Raw, "image_url"):
		return chatImgShape(p)
	case rawStrEq(typ.Raw, "input_audio"):
		return shCUserAudio
	case rawStrEq(typ.Raw, "file"):
		if f := p.Get("file"); f.IsObject() {
			// file_id 是 provider 侧句柄，永不跨协议（J10）→ 整块丢
			if id := f.Get("file_id"); id.Type == gjson.String && len(id.Raw) > 2 {
				return shCUserFileID
			}
		}
		return shCUserFileData
	}
	return shCTail
}

// appendRespFilePart chat 的 file 部件 → resp input_file（J5：file_data /
// filename 语义可搬运；两者都没有则整块丢弃，不写空壳）。
func appendRespFilePart(out []byte, n int, p gjson.Result) ([]byte, int) {
	f := p.Get("file")
	if !f.IsObject() {
		return out, n
	}
	data := f.Get("file_data")
	name := f.Get("filename")
	if data.Type != gjson.String && name.Type != gjson.String {
		return out, n
	}
	if n > 0 {
		out = append(out, ',')
	}
	n++
	out = append(out, '{')
	wrote := false
	if data.Type == gjson.String {
		out = append(out, `"file_data":`...)
		out = append(out, data.Raw...)
		wrote = true
	}
	if name.Type == gjson.String {
		if wrote {
			out = append(out, ',')
		}
		out = append(out, `"filename":`...)
		out = append(out, name.Raw...)
	}
	return append(out, `,"type":"input_file"}`...), n
}

// chatImgShape chat 图片部件的 url 形态：http(s) → _img_url，data URL →
// _img_data，裸 base64（chat.txt:162 允许）→ _img_bare64。
func chatImgShape(p gjson.Result) shape {
	u, ok := imageURLRaw(p)
	if !ok {
		return shCTail
	}
	s := gjson.Parse(u).Str
	switch {
	case len(s) >= 8 && s[:8] == "https://", len(s) >= 7 && s[:7] == "http://":
		return shCUserImgURL
	case len(s) >= 11 && s[:11] == "data:image/":
		return shCUserImgData
	}
	return shCUserImgBare64
}

// imageURLRaw image_url 部件 → url JSON 字符串字面量：字符串形态原样透传；
// {url:...} 形态取 url 值。不可得 → false。
func imageURLRaw(p gjson.Result) (string, bool) {
	u := p.Get("image_url")
	if u.Type == gjson.String {
		return u.Raw, true
	}
	if u.IsObject() {
		if v := u.Get("url"); v.Type == gjson.String {
			return v.Raw, true
		}
	}
	return "", false
}

// imageDetailRaw image_url.detail 为 auto|low|high 时返回 JSON 字符串字面量。
// 缺省或其它取值不写（上游默认 auto）。
func imageDetailRaw(p gjson.Result) string {
	img := p.Get("image_url")
	if !img.IsObject() {
		return ""
	}
	d := img.Get("detail")
	if d.Type != gjson.String {
		return ""
	}
	switch d.Str {
	case "auto", "low", "high":
		return d.Raw
	}
	return ""
}

// reasoningEffortRaw reasoning_effort 原样放入 reasoning.effort。枚举外丢弃。
func reasoningEffortRaw(v gjson.Result) string {
	if v.Type != gjson.String {
		return ""
	}
	switch v.Str {
	case "none", "minimal", "low", "medium", "high", "xhigh", "max":
		return v.Raw
	}
	return ""
}

// textFormatRaw response_format → {"format":...}（text 字段的值）。
// json_schema 缺 name 或 schema 则整段丢弃。
func textFormatRaw(v gjson.Result) string {
	if !v.IsObject() {
		return ""
	}
	switch v.Get("type").Str {
	case "text":
		return `{"format":{"type":"text"}}`
	case "json_object":
		return `{"format":{"type":"json_object"}}`
	case "json_schema":
		js := v.Get("json_schema")
		if !js.IsObject() {
			return ""
		}
		name := js.Get("name")
		schema := js.Get("schema")
		if name.Type != gjson.String || len(name.Raw) <= 2 || !schema.Exists() || schema.Type == gjson.Null {
			return ""
		}
		buf := make([]byte, 0, len(js.Raw)+32)
		buf = append(buf, `{"format":{"name":`...)
		buf = append(buf, name.Raw...)
		buf = append(buf, `,"schema":`...)
		buf = append(buf, schema.Raw...)
		if d := js.Get("description"); d.Type == gjson.String {
			buf = append(buf, `,"description":`...)
			buf = append(buf, d.Raw...)
		}
		if s := js.Get("strict"); s.Type == gjson.True || s.Type == gjson.False {
			buf = append(buf, `,"strict":`...)
			buf = append(buf, s.Raw...)
		}
		buf = append(buf, `,"type":"json_schema"}}`...)
		return string(buf)
	}
	return ""
}

// chatToolChoiceRaw tool_choice 转换（字节级）：字符串 → 原样透传；
// {type:"function", function:{name}} → {name, type:"function"}（扁平化）；
// 其余 → nil（字段省略，与 map 版一致）。
func chatToolChoiceRaw(tc gjson.Result) string {
	if tc.Type == gjson.String {
		return tc.Raw
	}
	if tc.IsObject() && rawStrEq(tc.Get("type").Raw, "function") {
		if fn := tc.Get("function"); fn.IsObject() {
			if name := fn.Get("name"); name.Type == gjson.String {
				buf := make([]byte, 0, len(name.Raw)+16)
				buf = append(buf, `{"name":`...)
				buf = append(buf, name.Raw...)
				buf = append(buf, `,"type":"function"}`...)
				return string(buf)
			}
		}
	}
	return ""
}

// respToChatResponse resp 响应对象 → chat completion 对象（非流式，字节级）：
// output message 项文本拼接 content、function_call 项 → tool_calls（call_id
// 优先）；status/输出 → finish_reason；usage 同构映射。输出键序与 map
// marshal 排序一致。
func respToChatResponse(body []byte) ([]byte, error) {
	if !json.Valid(body) {
		return nil, errors.New("invalid JSON")
	}
	r := gjson.ParseBytes(body)
	if !r.IsObject() {
		// null 体与 map 版对齐（同 chatToRespRequest）
		if r.Type != gjson.Null {
			return nil, errors.New("invalid JSON: top-level must be an object")
		}
	}
	id := r.Get("id")
	model := r.Get("model")
	created := gjsonNumInt(r.Get("created_at"))
	// finish_reason：incomplete 只看 incomplete_details.reason（不再看
	// function_call）；否则含 function_call → "tool_calls"；其余 "stop"。
	finish := `"stop"`
	if rawStrEq(r.Get("status").Raw, "incomplete") {
		finish = `"` + chatFinishFromIncomplete(r.Get("incomplete_details.reason").Str) + `"`
	} else if hasRespFunctionCall(r.Get("output")) {
		finish = `"tool_calls"`
	} else if hasRespRefusal(r.Get("output")) {
		// 上游拒绝且无工具调用 → content_filter（§2.4）
		finish = `"content_filter"`
	}
	out := make([]byte, 0, len(body)+64)
	out = append(out, `{"choices":[{"finish_reason":`...)
	out = append(out, finish...)
	out = append(out, `,"index":0,"message":{"content":`...)
	var tcs, rc []byte
	out, rc, tcs = appendChatMessageBody(out, nil, nil, r.Get("output"), domain.ProtocolConvertChatToResp)
	if len(rc) > 0 {
		out = append(out, `,"reasoning_content":"`...)
		out = append(out, rc...)
		out = append(out, '"')
	}
	out = append(out, `,"role":"assistant"`...)
	if tcs != nil {
		out = append(out, `,"tool_calls":[`...)
		out = append(out, tcs...)
		out = append(out, ']')
	}
	out = append(out, `}}],"created":`...)
	out = appendInt64(out, created)
	out = append(out, `,"id":`...)
	out = append(out, strOrEmpty(id)...)
	out = append(out, `,"model":`...)
	out = append(out, strOrEmpty(model)...)
	out = append(out, `,"object":"chat.completion"`...)
	if u := r.Get("usage"); u.IsObject() {
		out = append(out, `,"usage":`...)
		out = appendChatUsage(out, u)
	}
	out = append(out, '}')
	return out, nil
}

// chatRespOutputPartShape resp output message 的内容部件 → resp→chat 的成员
// 形状。chat 目标只有纯文本通道：refusal 与媒体都没有承载（M2 把 refusal
// 降级为正文，故 x_message_refusal 的行名已是 content）。
func chatRespOutputPartShape(part gjson.Result) shape {
	typ := part.Get("type")
	switch {
	case rawStrEq(typ.Raw, "output_text"), rawStrEq(typ.Raw, "text"):
		return shXMessageOutputText
	case rawStrEq(typ.Raw, "refusal"):
		return shXMessageRefusal
	case rawStrEq(typ.Raw, "input_image"), rawStrEq(typ.Raw, "input_file"),
		rawStrEq(typ.Raw, "image"), rawStrEq(typ.Raw, "file"):
		return shXMessageMedia
	}
	return shXTail
}

// appendChatMessageBody resp output → chat assistant message 的 content 文本
// 拼接（message 项 text 部件 join ""，恒为合法 JSON 字符串——修复：
// 部件 raw 剥离首尾引号拼接，转义逐字符保持，concat 即等价转义）与 tool_calls
// 数组字节；reasoning item 的文本另存 rc（去引号片段，caller 负责加引号）。
// 无文本 → content 为 JSON null（纯工具调用）；有文本时仍为字符串。
// 返回 (out, rc, tcs)。
func appendChatMessageBody(out, rc, tcs []byte, output gjson.Result, dir domain.ProtocolConvert) ([]byte, []byte, []byte) {
	hasText := false
	output.ForEach(func(_, item gjson.Result) bool {
		if !item.IsObject() {
			return true
		}
		switch {
		case rawStrEq(item.Get("type").Raw, "reasoning"):
			// reasoning item → message.reasoning_content（chat 只有纯文本通道）：
			// summary[].text 优先，content[].reasoning_text 兜底。
			if _, ok := mapsTo(dirRespToChat, shXReasoning, roleAssistant); ok {
				rc = appendReasoningStripes(rc, item)
			}
		case rawStrEq(item.Get("type").Raw, "message"):
			if content := item.Get("content"); content.IsArray() {
				content.ForEach(func(_, part gjson.Result) bool {
					if !part.IsObject() {
						return true
					}
					sh := chatRespOutputPartShape(part)
					if _, ok := mapsTo(dirRespToChat, sh, roleAssistant); !ok {
						return true
					}
					// refusal 与正文共用 chat 的纯文本通道（§5.1#4）
					key := "text"
					if sh == shXMessageRefusal {
						key = "refusal"
					}
					if t := part.Get(key); t.Type == gjson.String {
						if !hasText {
							out = append(out, '"')
							hasText = true
						}
						out = append(out, t.Raw[1:len(t.Raw)-1]...)
					}
					return true
				})
			}
		case rawStrEq(item.Get("type").Raw, "function_call"):
			if _, ok := mapsTo(dirRespToChat, shXFunctionCall, roleAssistant); !ok {
				return true
			}
			if tcs == nil {
				tcs = make([]byte, 0, 96)
			} else {
				tcs = append(tcs, ',')
			}
			tcs = append(tcs, `{"function":{"arguments":`...)
			tcs = append(tcs, strOrEmpty(item.Get("arguments"))...)
			tcs = append(tcs, `,"name":`...)
			tcs = append(tcs, strOrEmpty(item.Get("name"))...)
			tcs = append(tcs, `},"id":`...)
			tcs = append(tcs, fcIDRaw(item)...)
			tcs = append(tcs, `,"type":"function"}`...)
		default:
			// 宿主工具 item（spec 2026-11-29 §4.8）：只对三类归因，其余类型仍走
			// 既有静默丢弃。dir 由调用点传转换器实际值（chat 客户端 / resp 上游）。
			noteToolItemDrop(dir, item.Get("type").String())
		}
		return true
	})
	if !hasText {
		out = append(out, `null`...)
	} else {
		out = append(out, '"')
	}
	return out, rc, tcs
}

// hasRespFunctionCall output 数组是否含 function_call 项。
func hasRespFunctionCall(output gjson.Result) bool {
	if !output.IsArray() {
		return false
	}
	found := false
	output.ForEach(func(_, item gjson.Result) bool {
		if item.IsObject() && rawStrEq(item.Get("type").Raw, "function_call") {
			found = true
			return false
		}
		return true
	})
	return found
}

// hasRespRefusal output 数组里是否有 refusal 部件（chat 目标据此给
// finish_reason=content_filter，§2.4）。
func hasRespRefusal(output gjson.Result) bool {
	if !output.IsArray() {
		return false
	}
	found := false
	output.ForEach(func(_, item gjson.Result) bool {
		if !item.IsObject() || !rawStrEq(item.Get("type").Raw, "message") {
			return true
		}
		content := item.Get("content")
		if !content.IsArray() {
			return true
		}
		content.ForEach(func(_, part gjson.Result) bool {
			if part.IsObject() && rawStrEq(part.Get("type").Raw, "refusal") {
				found = true
				return false
			}
			return true
		})
		return !found
	})
	return found
}

// appendChatUsage resp usage → chat usage 字节追加到 buf（input/output/total
// 同构；input_tokens_details.cached_tokens/cache_write_tokens > 0 →
// prompt_tokens_details）。调用方自持缓冲与截断语义：非流式直接续写输出
// 缓冲；流式传 m.dbuf[:0] 写入复用缓冲。
func appendChatUsage(buf []byte, u gjson.Result) []byte {
	it := gjsonNumInt(u.Get("input_tokens"))
	ot := gjsonNumInt(u.Get("output_tokens"))
	tt := gjsonNumInt(u.Get("total_tokens"))
	buf = append(buf, `{"completion_tokens":`...)
	buf = appendInt64(buf, ot)
	// reasoning_tokens：resp 侧 output_tokens_details.reasoning_tokens 透传到
	// chat 的 completion_tokens_details（>0 才出现，无明细不多出零值键）。
	if d := u.Get("output_tokens_details"); d.IsObject() {
		if r := gjsonNumInt(d.Get("reasoning_tokens")); r > 0 {
			buf = append(buf, `,"completion_tokens_details":{"reasoning_tokens":`...)
			buf = appendInt64(buf, r)
			buf = append(buf, '}')
		}
	}
	buf = append(buf, `,"prompt_tokens":`...)
	buf = appendInt64(buf, it)
	if d := u.Get("input_tokens_details"); d.IsObject() {
		c := gjsonNumInt(d.Get("cached_tokens"))
		w := gjsonNumInt(d.Get("cache_write_tokens"))
		if c > 0 || w > 0 {
			buf = appendChatPromptDetails(buf, c, w)
		}
	}
	buf = append(buf, `,"total_tokens":`...)
	buf = appendInt64(buf, tt)
	buf = append(buf, '}')
	return buf
}

// appendChatPromptDetails 向 buf 追加 prompt_tokens_details 原始字节：cached_tokens
// 恒写，cache_write_tokens 仅在 cc>0 时写（零值策略与 chat_mess.go chatPromptDetails
// 一致——调用方负责 c>0||w>0 门控）。
func appendChatPromptDetails(buf []byte, cr, cc int64) []byte {
	buf = append(buf, `,"prompt_tokens_details":{"cached_tokens":`...)
	buf = appendInt64(buf, cr)
	if cc > 0 {
		buf = append(buf, `,"cache_write_tokens":`...)
		buf = appendInt64(buf, cc)
	}
	buf = append(buf, '}')
	return buf
}

// mapRespToChat 流式：resp SSE 事件 → chat 流（字节级：事件字段 gjson 原始
// 字节提取 + 帧复用缓冲组装，逐帧零分配）。事件映射表：
//
//	response.created                  → 角色前导 chunk（delta.role=assistant）
//	response.output_text.delta        → content delta chunk
//	response.output_item.added(FC)    → tool_calls 前导 chunk（id+name）
//	response.function_call_arguments.delta → tool_calls arguments delta
//	response.completed                → 收尾 chunk（finish_reason，usage 省略）
//	                                  + 单独 usage 帧（choices 为空）+ [DONE]
//	response.incomplete               → **同一条收尾路径**（S2）：finish_reason 由
//	                                  incomplete_details.reason 决定（length /
//	                                  content_filter…），usage 帧与 [DONE] 照发
//	response.failed                   → data-only {"error":{...}} 帧 + [DONE]
//	                                  （无 error 时只写 [DONE]）
//	其余（in_progress/output_item.done/content_part.* 等）→ 丢弃
func (m *StreamMapper) mapRespToChat(name string, data []byte) ([]byte, bool) {
	switch name {
	case "response.output_text.delta", "response.refusal.delta":
		// refusal 的增量与正文共用 chat 的纯文本通道（§5.1#9）
		if raw, _, ok := literalTop(data, "delta", ""); ok {
			m.dbuf = append(m.dbuf[:0], `{"content":`...)
			m.dbuf = append(m.dbuf, raw...)
			m.dbuf = append(m.dbuf, '}')
			return m.chatChunkFrame(m.dbuf, nil, nil), false
		}
	case "response.function_call_arguments.delta":
		if raw, index, ok := literalTop(data, "delta", "output_index"); ok {
			m.dbuf = append(m.dbuf[:0], `{"tool_calls":[{"function":{"arguments":`...)
			m.dbuf = append(m.dbuf, raw...)
			m.dbuf = append(m.dbuf, `},"index":`...)
			m.dbuf = appendInt64(m.dbuf, index)
			m.dbuf = append(m.dbuf, `}]}`...)
			return m.chatChunkFrame(m.dbuf, nil, nil), false
		}
	case "response.reasoning_summary_text.delta", "response.reasoning_text.delta":
		if raw, _, ok := literalTop(data, "delta", ""); ok {
			m.dbuf = append(m.dbuf[:0], `{"reasoning_content":`...)
			m.dbuf = append(m.dbuf, raw...)
			m.dbuf = append(m.dbuf, '}')
			return m.chatChunkFrame(m.dbuf, nil, nil), false
		}
	}
	if !json.Valid(data) {
		return nil, true
	}
	ev := gjson.ParseBytes(data)
	if !ev.IsObject() {
		return nil, true
	}
	switch name {
	case "response.created":
		if m.started {
			return nil, true
		}
		m.started = true
		if resp := ev.Get("response"); resp.IsObject() {
			if v := resp.Get("id"); v.Type == gjson.String {
				m.id = v.String()
			}
			if v := resp.Get("model"); v.Type == gjson.String {
				m.model = v.String()
			}
			m.created = gjsonNumInt(resp.Get("created_at"))
		}
		m.dbuf = append(m.dbuf[:0], `{"content":"","role":"assistant"}`...)
		return m.chatChunkFrame(m.dbuf, nil, nil), false
	case "response.output_text.delta", "response.refusal.delta":
		m.dbuf = append(m.dbuf[:0], `{"content":`...)
		m.dbuf = append(m.dbuf, strOrEmpty(ev.Get("delta"))...)
		m.dbuf = append(m.dbuf, '}')
		return m.chatChunkFrame(m.dbuf, nil, nil), false
	case "response.reasoning_summary_text.delta", "response.reasoning_text.delta":
		// resp 的思考文本 → chat 的 delta.reasoning_content（chat 只有纯文本
		// 通道；encrypted_content 无处表达，丢弃）。
		m.dbuf = append(m.dbuf[:0], `{"reasoning_content":`...)
		m.dbuf = append(m.dbuf, strOrEmpty(ev.Get("delta"))...)
		m.dbuf = append(m.dbuf, '}')
		return m.chatChunkFrame(m.dbuf, nil, nil), false
	case "response.output_item.added":
		item := ev.Get("item")
		if !item.IsObject() || !rawStrEq(item.Get("type").Raw, "function_call") {
			return nil, true
		}
		idRaw := fcIDRaw(item) // call_id 优先（客户端回传匹配键）
		index := gjsonNumInt(ev.Get("output_index"))
		m.dbuf = append(m.dbuf[:0], `{"tool_calls":[{"function":{"arguments":"","name":`...)
		m.dbuf = append(m.dbuf, strOrEmpty(item.Get("name"))...)
		m.dbuf = append(m.dbuf, `},"id":`...)
		m.dbuf = append(m.dbuf, idRaw...)
		m.dbuf = append(m.dbuf, `,"index":`...)
		m.dbuf = appendInt64(m.dbuf, index)
		m.dbuf = append(m.dbuf, `,"type":"function"}]}`...)
		return m.chatChunkFrame(m.dbuf, nil, nil), false
	case "response.function_call_arguments.delta":
		index := gjsonNumInt(ev.Get("output_index"))
		m.dbuf = append(m.dbuf[:0], `{"tool_calls":[{"function":{"arguments":`...)
		m.dbuf = append(m.dbuf, strOrEmpty(ev.Get("delta"))...)
		m.dbuf = append(m.dbuf, `},"index":`...)
		m.dbuf = appendInt64(m.dbuf, index)
		m.dbuf = append(m.dbuf, `}]}`...)
		return m.chatChunkFrame(m.dbuf, nil, nil), false
	case "response.output_item.done":
		// 宿主（hosted）工具 item 的收尾帧（spec 2026-11-29 §4.8）：chat 协议只有
		// content / tool_calls 两种增量通道，web_search_call / file_search_call /
		// image_generation_call 都没有载体 ⇒ 丢弃并**归因**（网关已按次计费，静默
		// 丢会让运营看不到「这个方向在丢已计费的 item」）。其余 item 类型（message
		// / function_call / reasoning）保持既有 no-op。
		// **禁止改 added 分支**：同一 item 在 added+done 各归因一次就是双计。
		noteToolItemDrop(m.dir, ev.Get("item.type").Str)
		return nil, true
	}
	// 终态事件：判据唯一在 `RespSourceTerminal`（S2），本文件不写字面量。
	// completed 与 **incomplete 同一条收尾路径**——差别只在停因：
	// `response.status == "incomplete"` 时由 incomplete_details.reason 查
	// `chatFinishFromIncomplete`（length / content_filter / stop），其余照旧。
	// 漏认 incomplete = 截断轮客户端拿不到终止帧（只能等连接关闭），且该轮
	// usage 帧、[DONE] 一并丢失。
	status := RespSourceTerminal(name)
	switch status {
	case RespSourceCompleted, RespSourceIncomplete:
		if m.done {
			return nil, true
		}
		m.done = true
		// 停因优先级（S2）：**事件名** `response.incomplete` ＞ 帧体
		// `response.status == "incomplete"` ＞ 工具调用 ＞ 拒答 ＞ stop。
		// 事件名是权威终态的载体：帧体漏写 status 的非规范上游也不许把截断轮
		// 退化成 stop（客户端会以为模型自然收尾）。
		resp := ev.Get("response")
		incomplete := status == RespSourceIncomplete ||
			rawStrEq(resp.Get("status").Raw, "incomplete")
		finish := stopFinish
		switch {
		case incomplete:
			finish = finishQuoted(chatFinishFromIncomplete(resp.Get("incomplete_details.reason").Str))
		case hasRespFunctionCall(resp.Get("output")):
			finish = toolFinish
		case hasRespRefusal(resp.Get("output")):
			finish = filtFinish
		}
		var usage []byte
		// 上游 usage 存在时单独成帧（choices 为空）。finish 帧省略 usage
		// （不是 null）。中间 delta 不写 usage:null。usage 先写入 ubuf，
		// chatChunkFrame 会覆盖 dbuf。
		//
		// 截断轮的 usage 同样取（S2）：它是那一轮**唯一**的用量。
		if u := resp.Get("usage"); u.IsObject() {
			m.dbuf = appendChatUsage(m.dbuf[:0], u)
			usage = append(m.ubuf[:0], m.dbuf...)
			m.ubuf = usage
		}
		m.buf = m.chatChunkFrame([]byte(`{}`), finish, nil)
		if usage != nil {
			m.buf = m.appendUsageOnlyChunk(m.buf, usage)
		}
		m.buf = append(m.buf, `data: [DONE]`...)
		m.buf = append(m.buf, '\n', '\n')
		return m.buf, false
	case RespSourceFailed:
		if m.done {
			return nil, true
		}
		m.done = true
		if resp := ev.Get("response"); resp.IsObject() {
			if e := resp.Get("error"); e.IsObject() {
				m.buf = append(m.buf[:0], `data: {"error":{"message":`...)
				m.buf = append(m.buf, strOrEmpty(e.Get("message"))...)
				m.buf = append(m.buf, '}', '}', '\n', '\n')
				m.buf = append(m.buf, `data: [DONE]`...)
				m.buf = append(m.buf, '\n', '\n')
				return m.buf, false
			}
		}
		m.buf = append(m.buf[:0], `data: [DONE]`...)
		m.buf = append(m.buf, '\n', '\n')
		return m.buf, false
	}
	return nil, true
}

// 结束原因字面量。包级常量，避免每条流的 completed 帧再分配。
var (
	stopFinish = []byte(`"stop"`)
	toolFinish = []byte(`"tool_calls"`)
	lenFinish  = []byte(`"length"`)
	filtFinish = []byte(`"content_filter"`)
)

func finishQuoted(reason string) []byte {
	switch reason {
	case "stop":
		return stopFinish
	case "tool_calls":
		return toolFinish
	case "length":
		return lenFinish
	case "content_filter":
		return filtFinish
	default:
		return []byte(`"` + reason + `"`)
	}
}

// appendUsageOnlyChunk 在已写完的 finish 帧之后追加 choices:[] 的 usage 帧。
// 不经 chatChunkFrame（那会清空 m.buf）。id/model 与 finish 帧同一状态。
func (m *StreamMapper) appendUsageOnlyChunk(out, usage []byte) []byte {
	out = append(out, `data: {"choices":[],"created":`...)
	out = appendInt64(out, m.created)
	out = append(out, `,"id":`...)
	out = appendJSONString(out, m.id)
	out = append(out, `,"model":`...)
	out = appendJSONString(out, m.model)
	out = append(out, `,"object":"chat.completion.chunk","usage":`...)
	out = append(out, usage...)
	out = append(out, '}', '\n', '\n')
	return out
}

// chatChunkFrame 组装 chat 流式 chunk 帧（字节级，写入复用缓冲 m.buf）：
// delta/finish/usage 为预组装 JSON 值字节（nil → null）。帧为完整 SSE 形态：
// `data: ` 前缀 + 载荷 + 空行终止（修复）。返回 m.buf 当前字节——
// 生命周期仅限本次 Map 调用（sserelay 契约：Mapper 返回后立即写出，调用方
// 可复用缓冲）。
func (m *StreamMapper) chatChunkFrame(delta, finish, usage []byte) []byte {
	m.buf = append(m.buf[:0],
		`data: {"choices":[{"delta":`...)
	m.buf = append(m.buf, delta...)
	m.buf = append(m.buf, `,"finish_reason":`...)
	if finish == nil {
		m.buf = append(m.buf, `null`...)
	} else {
		m.buf = append(m.buf, finish...)
	}
	m.buf = append(m.buf, `,"index":0}],"created":`...)
	m.buf = appendInt64(m.buf, m.created)
	m.buf = append(m.buf, `,"id":`...)
	m.buf = appendJSONString(m.buf, m.id)
	m.buf = append(m.buf, `,"model":`...)
	m.buf = appendJSONString(m.buf, m.model)
	m.buf = append(m.buf, `,"object":"chat.completion.chunk"`...)
	if usage != nil {
		m.buf = append(m.buf, `,"usage":`...)
		m.buf = append(m.buf, usage...)
	}
	m.buf = append(m.buf, '}', '\n', '\n')
	return m.buf
}

// chatFrame 组装 chat 流式 chunk 帧（map 版，chat_mess.go 共用——非字节级
// 方向仍走 map 组装）。usage 非 nil 时内联；最终 usage 帧走 chatUsageOnlyFrame。
func (m *StreamMapper) chatFrame(delta map[string]any, finish, usage any) []byte {
	c := map[string]any{
		"id":      m.id,
		"object":  "chat.completion.chunk",
		"created": m.created,
		"model":   m.model,
		"choices": []any{map[string]any{"index": 0, "delta": delta, "finish_reason": finish}},
	}
	if usage != nil {
		c["usage"] = usage
	}
	return EncodeFrame("", c)
}

// chatUsageOnlyFrame include_usage 的单独帧：choices 为空，只含 usage。
func (m *StreamMapper) chatUsageOnlyFrame(usage any) []byte {
	c := map[string]any{
		"id":      m.id,
		"object":  "chat.completion.chunk",
		"created": m.created,
		"model":   m.model,
		"choices": []any{},
		"usage":   usage,
	}
	return EncodeFrame("", c)
}
