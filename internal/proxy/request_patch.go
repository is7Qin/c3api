// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package proxy

// request_patch 数据面接线（spec custom-request-patch §7.1/§7.2/§7.4/§8，P3/P4）：
//   - 头语义（两层 / Host 三态 / Del / 运行期跳 Accept-Encoding / {api_key} 展开）
//     与 body 执行器的**唯一实现住在 internal/domain**（RequestPatchHeaderLayers /
//     ApplyRequestPatchHeaderLayers / RequestPatchHeaderDecorator /
//     RequestPatchFormat / ApplyRequestPatch）——HTTP、WS 握手与 probe 三个出站面
//     共用同一份判据，本文件只保留 api.Selection 形态的薄适配与 proxy 独有的
//     失败 WARN/脱敏；
//   - 无配置一律 nil / 原切片（零闭包、零 map 复制、零解析），有配置才分配
//     （闭包每 attempt 至多一枚）；
//   - 执行顺序：既有变换（setModel / stripTier / 转换）全部之后、真正出网之前
//     （bodyPatch 是 body 的最后一步；装饰器是 aiclient 头的最后一步）；
//   - {api_key} 由**调用点**把当次 attempt 的原始 cred 传进装饰器（禁止从
//     Authorization 反解，spec 评审 momus C1）；failover 每 attempt 重算；
//   - body sjson 残余失败：裸透传 + 固定文案限频 WARN（按 template_id+format，
//     进程内 sync.Map；只在失败路径访问，不打印 path/value/body，无计数器）。
//     本包是**唯一实现**：HTTP/WS 面走 warnBodyPatchFailure，probe 面经组合根
//     注入 PatchWarnFunc（同一张限频表、同一段文案）——三面同语义（spec §1/§7.4/§8）；
//   - 日志面脱敏：上游回显的账号 key 在 err_logs/attempt_logs 落库前精确替换为
//     [redacted]（返回客户端的 4xx 原文面保持既有契约，不脱敏）。

import (
	"bytes"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/coder/websocket"

	"github.com/is7qin/c3api/internal/api"
	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/pkg/logx"
	"github.com/is7qin/c3api/pkg/sserelay"
)

// patchKey* 是 request_patch 消费的八个格式键（typed；值与 upstream_paths.go
// 的 string 别名同源——upstreamPath 仍收 string 的既有签名不动，装饰器/bodyPatch
// 收 typed 键以避免调用点散落类型转换）。
const (
	patchKeyChat        = domain.UpstreamPathChat
	patchKeyResponses   = domain.UpstreamPathResponses
	patchKeyResponsesWS = domain.UpstreamPathResponsesWS
	patchKeyAnthropic   = domain.UpstreamPathAnthropic
	patchKeySearch      = domain.UpstreamPathSearch
	patchKeyImagesGen   = domain.UpstreamPathImagesGen
	patchKeyImagesEdits = domain.UpstreamPathImagesEdits
	// patchKeyGemini gemini 上游（spec chat-to-gemini）：第八个键、模板形态，
	// request_patch 的 PatchFormat 归属 FormatGemini。
	patchKeyGemini = domain.UpstreamPathGemini
)

// redactedPatchKey 是日志面脱敏后的替换文本（spec §8：精确字符串替换）。
const redactedPatchKey = "[redacted]"

// upstreamOf 取当次尝试的 custom 出站上游修饰（nil = 未配置 = 默认端点 + 无
// patch）。只读快照指针——绝不写、不复制（P2 交接：Selection.Upstream 是只读
// 共享指针）。nil Selection 安全（零值 selection 只出现在测试夹具）。
func upstreamOf(sel *api.Selection) *domain.TemplateUpstream {
	if sel == nil {
		return nil
	}
	return sel.Upstream
}

// headerDecorator 构造 aiclient HTTP 出站头装饰器（spec §7.1）：直接复用
// domain.RequestPatchHeaderDecorator——与 probe 是**同一个构造**，本函数只做
// api.Selection → *domain.TemplateUpstream 的字段投影。
//
//	无配置 ⇒ nil（aiclient 快路径，零分配）；
//	有配置 ⇒ 一枚闭包：全局层 → 格式层（后者逐键覆盖），Host 走 req.Host，
//	          Accept-Encoding 运行期跳过，{api_key} 用当次 attempt 原始 cred 展开。
//
// apiKey 必须来自当次 attempt 的**原始 cred**（caller 的 cred 参数 /
// credentialFor(sel)），不得从 auth / "Bearer "+key 反解。
func headerDecorator(sel *api.Selection, key domain.UpstreamPathKey, apiKey string) func(*http.Request) {
	return domain.RequestPatchHeaderDecorator(upstreamOf(sel), key, apiKey)
}

// wsHeaderDecorator 构造 ResponsesWSDial 的**握手**装饰器（spec §7.2/§10 P4）：
//   - 无头配置 ⇒ nil（aiclient 快路径，零分配）；
//   - 否则返回闭包：全局层 → 格式层逐层应用（共用
//     domain.ApplyRequestPatchHeaderLayers 的唯一判据；Host 落
//     DialOptions.Host，{api_key} 用闭包捕获的原值展开）。
//
// WS 与 HTTP 的差异只有落点（DialOptions 字段 vs *http.Request 字段）——HTTP 面
// 的 RequestPatchHeaderDecorator 不能直接复用，但层选择与逐层判据全部来自
// domain，本函数不复制任何头语义。
//
// 调用时机由 aiclient.ResponsesWSDial 保证：网关的 Authorization /
// Responses-Websockets 已写入 DialOptions.HTTPHeader **之后**才调本装饰器（后写
// 覆盖赢，可覆盖/删除网关默认头）。apiKey 必须来自当次 attempt 的原始 cred
// （credentialFor(sel)），不得从 Authorization 反解。
func wsHeaderDecorator(sel *api.Selection, key domain.UpstreamPathKey, apiKey string) func(*websocket.DialOptions) {
	global, format := domain.RequestPatchHeaderLayers(upstreamOf(sel), key)
	if len(global) == 0 && len(format) == 0 {
		return nil
	}
	return func(opts *websocket.DialOptions) {
		if opts.HTTPHeader == nil {
			// 防御：aiclient 恒先建好 HTTPHeader；独立调用（测试/未来入口）也不 panic。
			opts.HTTPHeader = make(http.Header)
		}
		domain.ApplyRequestPatchHeaderLayers(opts.HTTPHeader, &opts.Host, global, format, apiKey)
	}
}

// bodyPatch 对出站 JSON body 应用格式层 patch（spec §7.1/§7.4）：
//   - 选择 + 执行都走 domain.ApplyRequestPatch（唯一执行器
//     domain.ApplyRequestBodyPatch 的域内入口）：无该格式层 / 空 patch ⇒ 原 slice
//     （零解析、零分配）；非 JSON / 空 body ⇒ 设计性跳过（原 slice，不 WARN）；
//   - JSON 但 sjson 残余失败 ⇒ 原 body 裸透传 + 固定文案限频 WARN。
//
// 必须在该格式既有 body 变换（setModel/转换）之后、真正出网之前调用：它是
// body 的最后一步（操作员权威可覆盖 model/stream 等任何字段）。
func (p *Proxy) bodyPatch(sel *api.Selection, key domain.UpstreamPathKey, body []byte) []byte {
	out, err := domain.ApplyRequestPatch(upstreamOf(sel), key, body)
	if err != nil {
		p.warnBodyPatchFailure(sel, key)
		return body
	}
	return out
}

// responseCreateTypeBytes 是 WS 客户端请求帧的顶层 type（唯一 body patch 目标；
// response.cancel 等控制帧永不改写，spec §3 矩阵/§7.2）。
var responseCreateTypeBytes = []byte("response.create")

// wsClientFrameHook 构造 relayWS 的**客户端→上游**帧 hook（spec §7.2/§7.4/§10 P4）：
//   - 无该格式层或 body 面为空（无 set/delete）⇒ nil（relayWS 快路径，零成本）；
//   - 返回闭包后逐帧由 isResponseCreateFrame 零分配扫描顶层 type，
//     只按裸字节精确匹配 "response.create"；
//     未命中（response.cancel / 其他控制帧 / 非 JSON）返回 nil = 原样转发，**字节
//     不变、不复制帧、不解析帧**；
//   - 命中才执行 body patch——**复用 bodyPatch**（domain.ApplyRequestPatch 是唯一
//     执行入口：delete 排序→set 排序、set 胜、非 JSON 结构性跳过；sjson 残余
//     失败 ⇒ bodyPatch 返回原 slice + 固定文案限频 WARN，此处随之裸透传，不中止
//     会话、不改写帧）；
//   - {api_key} 只用于握手头，body 值是字面量（spec §2.4）。
//
// 生命周期：每次 attempt 构造一次（有配置才分配 1 枚闭包），client-loop 单
// goroutine 调用，无锁无全局查询；成功路径零日志。
func (p *Proxy) wsClientFrameHook(sel *api.Selection) func([]byte) []byte {
	fp, ok := domain.RequestPatchFormat(upstreamOf(sel), patchKeyResponsesWS)
	if !ok || (len(fp.Set) == 0 && len(fp.Delete) == 0) {
		return nil
	}
	return func(frame []byte) []byte {
		if !isResponseCreateFrame(frame) {
			return nil // 原样转发：response.cancel 等控制帧字节不变
		}
		return p.bodyPatch(sel, patchKeyResponsesWS, frame)
	}
}

// isResponseCreateFrame 判定一帧是否是客户端 response.create 请求帧（顶层 type
// 的裸字节精确匹配）。零分配、不反序列化：scanKeyValue 单遍字节扫描（type 通常
// 为首键 ⇒ 与帧长无关的常数成本；非对象/结构非法返回 false）。
func isResponseCreateFrame(frame []byte) bool {
	start, end, ok := scanKeyValue(frame, typeKeyBytes)
	if !ok || start >= len(frame) || frame[start] != '"' {
		return false
	}
	return bytes.Equal(frame[start+1:end-1], responseCreateTypeBytes)
}

// bodyPatchWarnGate 是 sjson 残余失败的进程内限频表：键 = template_id+format，
// 值 = 上次 WARN 的 UnixNano。只在失败路径读写（spec §7.4 评审 momus M-i/M-j：
// 成功路径零状态、零锁、零分配；只 WARN、不加计数器）。
//
// 单一真值：HTTP、WS 与 probe 三个出站面**共用这张表**（probe 经组合根注入
// PatchWarnFunc 回调）。同一模板+格式的残余失败不因出站面不同而重复刷屏——
// 这是 spec §1「三面同一套语义」在可观测面的直接落点。
var bodyPatchWarnGate sync.Map // map[bodyPatchWarnKey]int64

// bodyPatchWarnKey 限频键（template_id + 出站格式键）。
type bodyPatchWarnKey struct {
	templateID int64
	format     domain.UpstreamPathKey
}

// bodyPatchWarnInterval 单个 (template,format) 的 WARN 最小间隔。
const bodyPatchWarnInterval = time.Minute

// bodyPatchWarnMessage 是残余失败 WARN 的固定文案：不打印任何 path/value/body
// （配置值可能是密钥；spec §2.4/§8）。文案是日志面契约——测试逐字断言，改文案
// 等于改可观测契约。
const bodyPatchWarnMessage = "request patch body apply failed; forwarding unmodified body"

// PatchWarnFunc 构造 request_patch body sjson 残余失败的固定文案限频 WARN 回调。
//
// 这是三个出站面的**单一实现**：HTTP/WS 面（warnBodyPatchFailure）与它共用
// emitBodyPatchWarn 与 bodyPatchWarnGate。组合根（cmd/server）把它注入 probe
// 构造期的 Options.PatchWarn，让 probe 面也有 spec §7.4/§8 的同一可观测语义，
// 而 probe 包仍不 import logx、不写日志、不加架构边。
//
// 模板共用时不同账号命中同一键 ⇒ 限频按模板+格式而不是账号，避免每请求一条刷屏。
// log == nil ⇒ 返回 nil 回调（调用点判 nil 即不告警，不产生分支外的状态）。
func PatchWarnFunc(log *logx.Logger) func(templateID int64, format domain.UpstreamPathKey) {
	if log == nil {
		return nil
	}
	return func(templateID int64, format domain.UpstreamPathKey) {
		emitBodyPatchWarn(log, templateID, format)
	}
}

// claimWarn 原子领取单键的 WARN 窗口；先 Load，抑制路径不为写表装箱分配。
func claimWarn[K comparable](gate *sync.Map, key K, now, interval int64) bool {
	last, ok := gate.Load(key)
	if !ok {
		_, loaded := gate.LoadOrStore(key, now)
		return !loaded
	}
	return now-last.(int64) >= interval && gate.CompareAndSwap(key, last, now)
}

// emitBodyPatchWarn 是限频 WARN 的**唯一实现**（HTTP/WS 的 warnBodyPatchFailure 与
// 注入 probe 的 PatchWarnFunc 都落到这里）：固定文案 + template_id/format 两个
// 结构化字段，绝不打印 path/value/body。
func emitBodyPatchWarn(log *logx.Logger, templateID int64, format domain.UpstreamPathKey) {
	if log == nil {
		return
	}
	k := bodyPatchWarnKey{templateID: templateID, format: format}
	if !claimWarn(&bodyPatchWarnGate, k, time.Now().UnixNano(), int64(bodyPatchWarnInterval)) {
		return
	}
	log.Warn(bodyPatchWarnMessage,
		logx.Int64("template_id", templateID),
		logx.String("format", string(format)))
}

// warnBodyPatchFailure 是 HTTP/WS 出站面的 api.Selection 形态薄适配：把当次尝试
// 的 template_id 与格式键交给唯一实现 emitBodyPatchWarn（行为/文案/限频与 probe
// 面逐字节同一份）。
func (p *Proxy) warnBodyPatchFailure(sel *api.Selection, key domain.UpstreamPathKey) {
	if p == nil {
		return
	}
	emitBodyPatchWarn(p.log, sel.TemplateID, key)
}

// upstreamKeyOf 取当次尝试的静态账号 key（nil 安全；非静态通道的空串 =
// 无需脱敏）。这是 Selection 上的只读值拷贝，零分配。
func upstreamKeyOf(sel *api.Selection) string {
	if sel == nil {
		return ""
	}
	return sel.UpstreamKey
}

// redactPatchKey 只处理网关诊断和重建的错误文案，不改透传原体。空 key/未出现 ⇒ 原串零分配。
func redactPatchKey(text, key string) string {
	if text == "" || key == "" || !strings.Contains(text, key) {
		return text
	}
	if strings.Contains(redactedPatchKey, key) {
		// 完整占位符优先，避免把已投影的载荷再次展开成 [[redacted]]。
		return strings.NewReplacer(redactedPatchKey, redactedPatchKey, key, redactedPatchKey).Replace(text)
	}
	return strings.ReplaceAll(text, key, redactedPatchKey)
}

// 规则、健康和落库共用同一条诊断。先脱敏再裁长，避免留下跨界 key 的前缀。
func diagnosticText(text, key string) string {
	text = redactPatchKey(text, key)
	return domain.TruncateErrMsg(strings.ReplaceAll(text, "\x00", "�"))
}

// Relay 直接返回解码后的载荷。仅在命中时拷贝，保留归因用的 Type、Code，不拆其他错误链。
func redactStreamPayload(err error, key string) error {
	pe, ok := err.(*sserelay.PayloadError)
	if !ok {
		return err
	}
	message := redactPatchKey(pe.Message, key)
	if message == pe.Message {
		return err
	}
	safe := *pe
	safe.Message = message
	return &safe
}

// redactLogKey 是未走统一归因的记录入口的末端防线。只有上限正好切断占位符时，
// 才先补全它再做整行脱敏、裁长，避免把 500 字尾部的 [redacted 展开成 [[redacted]]。
func redactLogKey(msg *string, key string) *string {
	if msg == nil || key == "" || !strings.Contains(*msg, key) {
		return msg
	}
	text := *msg
	if strings.Contains(redactedPatchKey, key) && len([]rune(text)) == domain.ErrMsgMaxLen {
		if i := strings.LastIndexByte(text, '['); i >= 0 && strings.HasPrefix(redactedPatchKey, text[i:]) {
			text = text[:i] + redactedPatchKey
		}
	}
	redacted := domain.TruncateErrMsg(redactPatchKey(text, key))
	if redacted == *msg {
		return msg
	}
	return &redacted
}
