// SPDX-License-Identifier: AGPL-3.0-or-later
package proxy

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json/jsontext"
	"net/http"
	"unicode/utf8"

	"github.com/cespare/xxhash/v2"
	"github.com/tidwall/gjson"

	"github.com/is7qin/c3api/internal/api"
	"github.com/is7qin/c3api/internal/credential"
	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/internal/scheduler"
	"github.com/is7qin/c3api/internal/sdkbridge"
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
var sessionHeaders = [...]struct {
	key, source string
	bps         byte
}{
	{hdrSessionID, "session-id", bpsSessionHeader},
	{hdrXSessionID, "x-session-id", bpsXSessionHeader},
	{hdrThreadID, "thread-id", bpsThreadHeader},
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
			source := header.bps
			if header.key != hdrThreadID {
				if thread := firstHeaderValue(h, hdrThreadID); thread != "" {
					rm.convHeader, source = thread, bpsThreadHeader
				}
			}
			if format == domain.FormatOpenAIResponses {
				rm.bpsSource = source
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

const (
	bpsThreadHeader byte = iota + 1
	bpsSessionHeader
	bpsXSessionHeader
	bpsConversationBody
	bpsSessionBody
)

func explicitBodyID(conversation, session []byte) ([]byte, byte) {
	if nonEmptyJSONString(conversation) {
		return conversation, bpsConversationBody
	}
	if nonEmptyJSONString(session) {
		return session, bpsSessionBody
	}
	return nil, 0
}

// bpsReuseKey 隔离来源、租户和完整标识。按需派生并释放原体引用；不用 64 位粘性键授权复用。
func (rm *reqMeta) bpsReuseKey() [32]byte {
	if rm.bpsSource == 0 {
		return rm.bpsKey
	}
	var buf [256]byte
	buf[0] = rm.bpsSource
	raw := rm.bpsBody
	rm.bpsSource, rm.bpsBody = 0, nil
	binary.BigEndian.PutUint64(buf[1:], uint64(rm.meta.UserID))
	binary.BigEndian.PutUint64(buf[9:], uint64(rm.meta.GroupID))
	binary.BigEndian.PutUint64(buf[17:], uint64(rm.meta.KeyID))
	h := sha256.New()
	h.Write(buf[:25])
	n := 0
	if raw != nil {
		for id := raw[1 : len(raw)-1]; len(id) != 0; {
			part, rest := bpsIDPart(id, buf[:0])
			if part == nil || !utf8.Valid(part) {
				return [32]byte{} // json.Valid 允许无效 UTF-8 或孤立代理项，不能用替换字符合并身份。
			}
			h.Write(part)
			n += len(part)
			id = rest
		}
	} else {
		// []byte(header) 会复制长字符串到堆，改为分段写栈缓冲。
		for s := rm.convHeader; s != ""; {
			k := copy(buf[:], s)
			h.Write(buf[:k])
			s = s[k:]
		}
		n = len(rm.convHeader)
	}
	// 长度放末尾，转义标识无需为预计算长度再解码一遍。
	binary.BigEndian.PutUint64(buf[:], uint64(n))
	h.Write(buf[:8])
	h.Sum(rm.bpsKey[:0])
	return rm.bpsKey
}

// bpsIDPart 原串直接借用；只解码单个 JSON 转义（包括代理对），避免复制整条长 ID。
// 入参已通过入口 json.Valid，反斜线后必有转义字符，\u 后必有四个十六进制位。
func bpsIDPart(id, scratch []byte) ([]byte, []byte) {
	if i := bytes.IndexByte(id, '\\'); i < 0 {
		return id, nil
	} else if i > 0 {
		return id[:i], id[i:]
	}
	n := 2
	if id[1] == 'u' {
		n = 6
		if r := decodeHex4(id[2:6]); r >= 0xd800 && r <= 0xdbff && len(id) >= 12 {
			n = 12
		}
	}
	var quoted [14]byte
	quoted[0], quoted[n+1] = '"', '"'
	copy(quoted[1:], id[:n])
	v, err := jsontext.AppendUnquote(scratch, quoted[:n+2])
	if err != nil {
		return nil, nil
	}
	return v, id[n:]
}

func bpsHTTPReuseKey(ctx context.Context, transport domain.CodexResponsesTransport) [32]byte {
	if transport == domain.CodexResponsesTransportWS {
		if rm, ok := ctx.Value(ctxKeyReqMeta{}).(*reqMeta); ok {
			return rm.bpsReuseKey()
		}
	}
	return [32]byte{}
}

// conversation 只在 Codex 尝试构造对话键时物化。体值至多解码一次；
// 出口定型、SDK 调用及跨域重试复用标识，不复用上一域的键。
func (rm *reqMeta) conversation() string {
	if rm.convHeader == "" && rm.convBody != nil {
		v, _ := parseStringValue(rm.convBody)
		rm.convHeader = string(v)
	}
	return rm.convHeader
}

func (rm *reqMeta) bookIdentity(cacheDomain string) sdkbridge.BookRequest {
	return sdkbridge.BookRequest{CacheDomain: cacheDomain, APIKeyID: rm.meta.KeyID, ConversationID: rm.conversation(), Memo: &rm.bookKey}
}

// requestEgressHint 只补齐调度器不可见的会话簿和 BPS 复用提示。此时尚未准备凭据或打开会话。
func requestEgressHint(ctx context.Context, plan *scheduler.AttemptPlan, sel *api.Selection) scheduler.EgressHint {
	var hint scheduler.EgressHint
	if scheduler.NeedsEgressChoice(plan) {
		channel := credential.ChannelOf(sel.CredentialType)
		switch {
		case channel == credential.ChannelCodex && sel.Conversation && (sel.Format == domain.FormatOpenAIResponses || sel.Format == domain.FormatOpenAIResponsesWS):
			if rm, ok := ctx.Value(ctxKeyReqMeta{}).(*reqMeta); ok && rm.hasConv {
				key := rm.bookIdentity(sel.CacheDomain).Key()
				hint = scheduler.EgressHint{Hash: binary.BigEndian.Uint64(key[:8]), Set: true}
			}
		case channel == credential.ChannelBPS && sel.Format == domain.FormatOpenAIResponses:
			if key := bpsHTTPReuseKey(ctx, sel.CodexResponsesTransport); key != [32]byte{} {
				hint = scheduler.EgressHint{Hash: binary.BigEndian.Uint64(key[:8]), Set: true}
			}
		}
	}
	return hint
}

func (p *Proxy) finalizeEgress(ctx context.Context, plan *scheduler.AttemptPlan, sel *api.Selection) *formatError {
	if err := scheduler.FinalizeEgress(plan, sel, requestEgressHint(ctx, plan, sel)); err != nil {
		return errTooMany
	}
	return nil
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
