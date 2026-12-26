// SPDX-License-Identifier: AGPL-3.0-or-later
package proxy

import (
	"bytes"
	"encoding/binary"
	"net/http"

	"github.com/cespare/xxhash/v2"
	"github.com/tidwall/gjson"

	"github.com/is7qin/c3api/internal/scheduler"
)

var requestAffinityKeys = [][]byte{
	[]byte("stream"),
	[]byte("model"),
	[]byte("service_tier"),
	[]byte("prompt_cache_key"),
	[]byte("conversation_id"),
	[]byte("session_id"),
}

// 对话类请求头（规范形键）。入口直接查 r.Header map，不调 Get：Get 会对键做
// 规范化，而这三个常量本身已是规范形，直接索引零分配（设计 §2）。
const (
	hdrThreadID   = "Thread-Id"
	hdrSessionID  = "Session-Id"
	hdrXSessionID = "X-Session-Id"
)

// convHeaders 是入口三个对话类请求头的首值（缺失或空 = ""）。值直接引用
// r.Header 里的字符串，零复制。
type convHeaders struct {
	thread, session, xSession string
}

func readConvHeaders(h http.Header) convHeaders {
	return convHeaders{
		thread:   firstHeaderValue(h, hdrThreadID),
		session:  firstHeaderValue(h, hdrSessionID),
		xSession: firstHeaderValue(h, hdrXSessionID),
	}
}

func firstHeaderValue(h http.Header, canonicalKey string) string {
	if v := h[canonicalKey]; len(v) > 0 {
		return v[0]
	}
	return ""
}

// sessionAffinity 头部粘性键：`Session-Id > X-Session-Id > Thread-Id`。
//
// **顺序故意与 setConversation 不同**（那里是 Thread-Id 优先）：会话级标识比线程级
// 更稳定（thread ⊂ session，线程会随窗口轮换），拿它作粘性 basis 才不会让缓存域按
// 线程碎片化；而"这次请求属于哪个对话"要的恰恰是最细的那个标识。两套顺序服务于两个
// 问题，合并其中任何一套都会静默改掉另一种行为：
//   - 既有客户端（发 `Session-Id`/`X-Session-Id`）的粘性 basis **逐字节不变**；
//   - 只有"只发 `Thread-Id`"的请求新增粘性（r8 新增，此前它完全不参与）。
//
// 哈希 basis 是跨版本契约（参与键集合 + CacheAffinityHash 实现）：同一个 hash 同时喂
// 缓存域（`Execution.AffinityHash` → `CacheDomainRing.Lookup`）与亲和槽位
// （`Pool.ClaimAffine`），所以**任何参与键集合的变更都是破坏性变更**（滚动升级期同
// 对话可能两套 session/两个缓存域，首次部署冷启动一次）。见 `internal/proxy/AGENTS.md`。
func (ch convHeaders) sessionAffinity() (uint64, bool) {
	if value, _ := ch.sessionValue(); value != "" {
		return scheduler.CacheAffinityHash(value), true
	}
	return 0, false
}

func (ch convHeaders) sessionValue() (value, source string) {
	switch {
	case ch.session != "":
		return ch.session, "session-id"
	case ch.xSession != "":
		return ch.xSession, "x-session-id"
	case ch.thread != "":
		return ch.thread, "thread-id"
	}
	return "", ""
}

// affinityIdentity 粘性键：Session-Id 头、X-Session-Id 头、Thread-Id 头，然后体键
// prompt_cache_key > conversation_id > session_id（取第一个非空字符串）。三个头都没有
// 时哈希与改动前相同（体键顺序未变）。
//
// **没有第二套"无亲和时用对话哈希兜底"的机制**（r8 §2.3）：对话标识与粘性键是两件事
// （前者含 Thread-Id 优先级、会物化成字符串），在这里兜底既不可达（有对话标识的请求
// 通常也有粘性键）又会在热路径上多一次分配。
func affinityIdentity(ch convHeaders, rawPromptCacheKey, rawConversationID, rawSessionID []byte) (uint64, bool) {
	if hash, ok := ch.sessionAffinity(); ok {
		return hash, true
	}
	if hash, ok := affinityHashValue(rawPromptCacheKey); ok {
		return hash, true
	}
	if hash, ok := affinityHashValue(rawConversationID); ok {
		return hash, true
	}
	if hash, ok := affinityHashValue(rawSessionID); ok {
		return hash, true
	}
	return 0, false
}

func affinityHashValue(raw []byte) (uint64, bool) {
	value, ok := parseStringValue(raw)
	if !ok || len(value) == 0 {
		return 0, false
	}
	return scheduler.CacheAffinityHash(string(value)), true
}

var frameAffinityKeys = [...]string{"prompt_cache_key", "conversation_id", "session_id"}

// affinityIdentityFromFrame WS 版粘性键：升级头 Session-Id、X-Session-Id 优先；
// 否则按体键顺序取首帧第一个非空字符串（gjson 取值，哈希与改动前相同）。
// convRaw 是该体值在 frame 里的原始字节切片（含引号，引用 frame，零复制）——
// 体对话标识与体粘性键是同一组键、同一顺序、同一"非空字符串"判据，故同源。
// 头命中时不扫首帧，convRaw 为 nil（此时对话标识也来自头，见 setConversation）。
func affinityIdentityFromFrame(ch convHeaders, frame []byte) (hash uint64, ok bool, convRaw []byte, bodyKey uint8) {
	if hash, ok := ch.sessionAffinity(); ok {
		return hash, true, nil, 0
	}
	for i, key := range frameAffinityKeys {
		result := gjson.GetBytes(frame, key)
		if result.Type == gjson.String && result.Str != "" {
			return scheduler.CacheAffinityHash(result.Str), true, frameRawValue(frame, result, key), uint8(i)
		}
	}
	return 0, false, nil, 0
}

// frameRawValue 取 gjson 结果在原 frame 中的原始字节区间（Index 已知时零扫描；
// 未知时回退 scanKeyValue 定位同一顶层键）。
func frameRawValue(frame []byte, r gjson.Result, key string) []byte {
	if r.Index > 0 && r.Index+len(r.Raw) <= len(frame) {
		return frame[r.Index : r.Index+len(r.Raw)]
	}
	if s, e, ok := scanKeyValue(frame, []byte(key)); ok {
		return frame[s:e]
	}
	return nil
}

// setWSEntryIdentity WS 入口：升级请求头 + 首帧 → 粘性键与对话标识。首帧体值
// 的原始切片由亲和取值同时给出（同一组键、同一顺序），零新增分配。
func (rm *reqMeta) setWSEntryIdentity(h http.Header, first []byte) {
	ch := readConvHeaders(h)
	hash, ok, convRaw, source := affinityIdentityFromFrame(ch, first)
	rm.AffinityHash, rm.HasAffinity = hash, ok
	rm.setConversation(ch, convRaw, nil, nil)
	rm.ingressHeaders, rm.bodyKey = h, source
}

// nonEmptyJSONString 原始值是非空 JSON 字符串（非 `""`、首字节是引号）。零分配。
func nonEmptyJSONString(raw []byte) bool {
	return len(raw) > 2 && raw[0] == '"'
}

// setConversation 按设计 §2 的六个来源取第一个非空：头 Thread-Id、Session-Id、
// X-Session-Id，然后体 prompt_cache_key、conversation_id、session_id（体值传入
// 前三者的原始切片）。只记录来源（头值或体原始切片），不物化字符串。
func (rm *reqMeta) setConversation(ch convHeaders, rawPromptCacheKey, rawConversationID, rawSessionID []byte) {
	rm.hasConv, rm.convHeader, rm.convBody, rm.bodyKey = false, "", nil, 0
	switch {
	case ch.thread != "":
		rm.convHeader = ch.thread
	case ch.session != "":
		rm.convHeader = ch.session
	case ch.xSession != "":
		rm.convHeader = ch.xSession
	default:
		for i, raw := range [...][]byte{rawPromptCacheKey, rawConversationID, rawSessionID} {
			if nonEmptyJSONString(raw) {
				rm.convBody, rm.bodyKey = raw, uint8(i)
				break
			}
		}
		if rm.convBody == nil {
			return
		}
	}
	rm.hasConv = true
}

// conversation 物化对话标识（只在 Codex 尝试构造 ConversationKey 时调用）：头值
// 直接用；体值经 parseStringValue 解码。
func (rm *reqMeta) conversation() string {
	if rm.convHeader != "" {
		return rm.convHeader
	}
	v, _ := parseStringValue(rm.convBody)
	return string(v)
}

// chatPrefixHash 仅读已校验数组的开头至首条 user。先截窗口，连跳过未知字段也不能越界。
// 指纹只供 Chat → Responses 计划选路，不能用作显式亲和或对话标识。
func chatPrefixHash(messages []byte, keyID, groupID int64, model string) (uint64, bool) {
	const (
		version          = "chat-resp-v1"
		maxModel         = 256
		maxInstructions  = 4
		instructionBytes = 64
		userBytes        = 256
	)
	if keyID <= 0 || groupID <= 0 || len(model) == 0 || len(model) > maxModel || len(messages) == 0 || messages[0] != '[' {
		return 0, false
	}
	messages = messages[:min(len(messages), 65536)]

	// 版本 + 两个行 ID + 模型/指令/user 各自的标签、两字节长度与原始样本。
	var buf [len(version) + 16 + (3 + maxModel) + maxInstructions*(3+instructionBytes) + (3 + userBytes)]byte
	data := append(buf[:0], version...)
	data = binary.LittleEndian.AppendUint64(data, uint64(keyID))
	data = binary.LittleEndian.AppendUint64(data, uint64(groupID))
	data = binary.LittleEndian.AppendUint16(append(data, 'm'), uint16(len(model)))
	data = append(data, model...)

	i := skipSpace(messages, 1)
	for n := 0; ; n++ {
		role, content, end, ok := chatPrefixFields(messages[i:], "role", "content")
		if !ok {
			return 0, false
		}
		tag, limit := byte('d'), instructionBytes
		switch string(role) {
		case `"system"`, `"developer"`:
			if n >= maxInstructions {
				return 0, false
			}
		case `"user"`:
			tag, limit = 'u', userBytes
		default:
			return 0, false
		}
		if content[0] == '[' {
			kind, text, _, ok := chatPrefixFields(content[skipSpace(content, 1):], "type", "text")
			if !ok || string(kind) != `"text"` {
				return 0, false
			}
			content = text
		}
		if len(content) < 2 || content[0] != '"' {
			return 0, false
		}
		sample := content[1:min(len(content)-1, 1+limit)]
		if tag == 'u' && skipSpace(sample, 0) == len(sample) {
			return 0, false
		}
		data = binary.LittleEndian.AppendUint16(append(data, tag), uint16(len(sample)))
		data = append(data, sample...)
		if tag == 'u' {
			return xxhash.Sum64(data), true
		}
		i = skipSpace(messages, i+end)
		if i == len(messages) || messages[i] != ',' {
			return 0, false
		}
		i = skipSpace(messages, i+1)
	}
}

// chatPrefixFields 读完一个消息或首部件对象，返回两个唯一字段的原值和 } 后位置。
// 即使两键已齐也需检查其余同级键名，嵌套值一律整体跳过。
func chatPrefixFields(obj []byte, a, b string) (first, second []byte, end int, ok bool) {
	if len(obj) == 0 || obj[0] != '{' {
		return nil, nil, 0, false
	}
	for i := skipSpace(obj, 1); i < len(obj) && obj[i] == '"'; i = skipSpace(obj, i+1) {
		key, next := parseJSONString(obj, i)
		if next < 0 || bytes.IndexByte(key, '\\') >= 0 {
			break
		}
		i = skipSpace(obj, next)
		if i == len(obj) || obj[i] != ':' {
			break
		}
		start := skipSpace(obj, i+1)
		end = skipValue(obj, start)
		if end <= start {
			break
		}
		// 直接比较，动态 case 的 switch string(key) 会为超过 32 字节的键分配。
		switch {
		case string(key) == a:
			if first != nil {
				return nil, nil, 0, false
			}
			first = obj[start:end]
		case string(key) == b:
			if second != nil {
				return nil, nil, 0, false
			}
			second = obj[start:end]
		}
		i = skipSpace(obj, end)
		if i == len(obj) {
			break
		}
		if obj[i] == '}' {
			return first, second, i + 1, first != nil && second != nil
		}
		if obj[i] != ',' {
			break
		}
	}
	return nil, nil, 0, false
}
