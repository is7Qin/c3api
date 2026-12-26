// SPDX-License-Identifier: AGPL-3.0-or-later
package proxy

import (
	"bytes"
	"encoding/binary"
	"net/http"

	"github.com/cespare/xxhash/v2"
	"github.com/tidwall/gjson"

	"github.com/is7qin/c3api/internal/domain"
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

func firstHeaderValue(h http.Header, canonicalKey string) string {
	if v := h[canonicalKey]; len(v) > 0 {
		return v[0]
	}
	return ""
}

// Affinity and risk prefer a session; the SDK uses the narrower thread.
// Only a selected source index and the existing borrowed input survive entry.
var sessionHeaders = [...]struct{ key, source string }{
	{hdrSessionID, "session-id"}, {hdrXSessionID, "x-session-id"}, {hdrThreadID, "thread-id"},
}

var frameAffinityKeys = [...]string{"prompt_cache_key", "conversation_id", "session_id"}

func (rm *reqMeta) setEntryIdentity(h http.Header, aliases [][]byte, format domain.RequestFormat) {
	rm.ingressHeaders, rm.headerKey, rm.bodyKey = h, 0, 0
	rm.AffinityHash, rm.HasAffinity = 0, false
	rm.hasConv, rm.convHeader, rm.convBody = false, "", nil
	for i, header := range sessionHeaders {
		value := firstHeaderValue(h, header.key)
		if value == "" {
			continue
		}
		rm.AffinityHash, rm.HasAffinity = scheduler.CacheAffinityHash(value), true
		rm.headerKey = uint8(i + 1)
		if format != domain.FormatGemini {
			rm.hasConv, rm.convHeader = true, value
			if header.key != hdrThreadID {
				if thread := firstHeaderValue(h, hdrThreadID); thread != "" {
					rm.convHeader = thread
				}
			}
		}
		return
	}
	for i, raw := range aliases {
		if !nonEmptyJSONString(raw) {
			continue
		}
		// WS affinity decodes every escape; REST and the SDK only decode
		// Unicode escapes. Risk always gets the original quoted interval.
		if format == domain.FormatOpenAIResponsesWS && bytes.IndexByte(raw, '\\') >= 0 {
			rm.AffinityHash = scheduler.CacheAffinityHash(gjson.ParseBytes(raw).Str)
		} else {
			value, _ := parseStringValue(raw)
			rm.AffinityHash = scheduler.CacheAffinityHash(string(value))
		}
		rm.HasAffinity, rm.hasConv = true, true
		rm.convBody, rm.bodyKey = raw, uint8(i)
		return
	}
}

func nonEmptyJSONString(raw []byte) bool {
	return len(raw) > 2 && raw[0] == '"'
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
