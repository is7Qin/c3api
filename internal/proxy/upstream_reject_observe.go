// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package proxy

// 通用上游拒绝观测（spec `siwc-platform-input-normalization` §3.2.2 / V7）：
// 任一协议、任一转换方向的 4xx 上游拒绝，都在**同一个落点**产出一条限频 WARN，
// 携带「上游拒绝字段 + 请求形状指纹」。
//
// 为什么是通用观测而不是 siwc 专用分支：平台面的三种拒绝形状（
// `subscription_sharing_unsupported_capability`、`{"detail":"Unsupported tool
// type: X"}`、通用 400 信封）只是**数据**——`up_code`/`up_type`/`up_param`/
// `up_message` 原值入行（四个字段的日志面脱敏见下），指纹
// （`req_top_keys`/`req_type_hist`/`req_key_hist`）说明「是哪种请求
// 形状被拒」。观测点若按协议/凭据类型分支，每接一个新协议就要再补一份代码。
//
// 判据只有一份、只写 WARN：**不产状态/kind，不冷却账号，不构成第二张码表**
// （`internal/proxy/AGENTS.md` 的「码表只有一份」不变量）。客户端仍拿到原有的
// 归一 502/透传状态，响应字节与计费不受影响。
//
// 指纹面口径（V7）：被指纹遍历的 `body` 是**协议转换后、SDK 整形前**的出网前体
// ——平台面整形（`input[]` 白名单、`tools[]` 闭集白名单）在 SDK 内、本观测点之后
// 执行，且**只删不增** ⇒ 被平台删掉的类型仍然出现在指纹里，这正是观测意图
// （「哪种请求形状被拒」而不是「平台最后放行了什么」）。
//
// 唯一落点 `failoverLoopWithPlan`：未收尾在耗时采样之后、分类之前观测，
// 已收尾的流内拒绝只用本次读错观测，不进入分类。

import (
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unsafe"

	"github.com/tidwall/gjson"

	"github.com/is7qin/c3api/internal/api"
	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/internal/sdkbridge"
	"github.com/is7qin/c3api/pkg/logx"
	"github.com/is7qin/c3api/pkg/sserelay"
)

// 观测字段/键的上限。这些上限是**日志面契约**（测试逐字断言）：
//   - `up_message` 200 rune（上游错误文本，去控制字符后截断）；
//   - `req_*` 三个指纹字段各 300 rune；
//   - `up_code`/`up_type`/`up_param` 三个上游短标量各 64 rune（三者都是上游自由文本，
//     **先脱敏、后截断**——见下方「脱敏与上限的先后」；`up_code` 入限频键前复制并
//     截断——不得持有 `respBody` 子串）；
//   - 顶层键 16 个、type 直方图 distinct 12、键名直方图 distinct 16；
//   - 结构遍历深度 6（type 值）/ 3（成员名）、节点 20000；**深度上限处只有被跳过的值
//     仍是容器时才算命中**（标量叶在上限处没有不可观测的成员名/`type` 值，不虚报截断）。
//
// 任一上限命中 ⇒ `req_shape_trunc=true`（有界截断必须显式回传，禁止静默少算）。
//
// **脱敏覆盖范围 = 四个上游自由文本字段**（`up_message`/`up_code`/`up_type`/`up_param`）：
// 上游 4xx 体不只是 `error.message` 会回显我们自己的账号 key，`error.code`/
// `error.type`/`error.param` 同样是上游可控自由文本 ⇒ 四者进日志前一律
// `redactPatchKey`（见 `observeUpstreamReject`）。
//
// **脱敏与上限的先后是「先脱敏、后截断」**（顺序不是实现细节）：调换顺序时，key 恰好
// 跨越字段上限的文本在截断后只剩 key 的一段**前缀**，`redactPatchKey` 的精确子串替换
// 命中不了 ⇒ key 前缀原样落盘。三个实证形状（各有回归用例）：164 rune 的 key 整值当
// `error.code`/`error.param`、24 rune 的 key 落在 `error.param` 第 41 字符处、`up_message`
// 的 200 rune 边界。唯一例外是**限频门键**：`(template_id, format, up_code)` 用
// 「截断后、未脱敏」的原值——脱敏是日志面动作，不改变键的基数与语义（同一上游码不得
// 因为轮换 key 被当成新键多刷一行）。
const (
	upstreamRejectWarnMessage = "upstream rejected request; request shape fingerprint recorded"

	upstreamRejectMessageMaxLen = 200
	upstreamRejectFieldMaxLen   = 300
	// upstreamRejectCodeMaxLen 是三个上游短标量（`up_code`/`up_type`/`up_param`）
	// 共用的 rune 上限：三者都是单行自由文本，64 rune 装得下真实码/字段名，又堵住
	// 「上游拿超长文本撑日志行」（`up_param` 是唯一可能带点路径的字段，截断是契约）。
	upstreamRejectCodeMaxLen = 64

	upstreamRejectTopKeysLimit    = 16
	upstreamRejectTypeDistinctMax = 12
	upstreamRejectKeyDistinctMax  = 16
	upstreamRejectTypeDepthMax    = 6
	upstreamRejectKeyDepthMax     = 3
	upstreamRejectNodeMax         = 20000

	// upstreamRejectOtherBucket 是被 distinct 上限折叠进来的桶名（出现 ⇒
	// `req_shape_trunc=true`）。
	upstreamRejectOtherBucket = "other"
)

// upstreamRejectWarnInterval 单键 WARN 最小间隔（1/min）。三键 =
// `(template_id, format, up_code)`：同一模板的同一格式在同一上游码上刷屏没有
// 新信息，换码/换格式/换模板各自计数。
const upstreamRejectWarnInterval = time.Minute

// upstreamRejectGate 进程内限频表：键 = `(template_id, format, up_code)`，值 =
// 上次 WARN 的 UnixNano。照 `request_patch.go` 的 `bodyPatchWarnGate` 先例：
// 只在失败路径读写，只 WARN、不加计数器（spec §3.2.2「限频与输出」）。
var upstreamRejectGate sync.Map // map[upstreamRejectGateKey]int64

// upstreamRejectGateKey 限频键。`upCode` 是**已复制并截断**的独立字符串
// （调用方保证不复用 `respBody` 的子串——否则整块上游体被长期持有）。
type upstreamRejectGateKey struct {
	templateID int64
	format     domain.RequestFormat
	upCode     string
}

// upstreamRejectKeyNamesExcluded 是**不进日志**的客户端自定义键容器：容器名本身
// 与整个子树都不采（`*.properties`、`*.schema`、`*.json_schema`、`*.arguments`、
// `*.headers`）。这些容器装的是客户端内容（JSON Schema 属性名、工具参数、自定义
// 请求头），既不是协议词汇也不是我们的观测面——写进日志就是泄漏请求内容
// （spec §3.2.2 指纹口径 + V7「绝不出现请求内容」）。
//
// 元数据容器（`metadata` / `client_metadata` / `turn_metadata`）同一个内容面，
// 走 `upstreamRejectNameExcluded` 的 `*metadata` 后缀判据，不重复列在这里。
var upstreamRejectKeyNamesExcluded = map[string]struct{}{
	"properties":  {},
	"schema":      {},
	"json_schema": {},
	"arguments":   {},
	"headers":     {},
}

// upstreamRejectNameExcluded 判定客户端内容容器名：固定名单 + 后缀匹配
// `*metadata`（`metadata` 是请求级元数据、`client_metadata` 是客户端会话元数据、
// `turn_metadata` 是每轮元数据——三种拼写同一内容面）。命中即**整棵子树不下探**：
// 不占节点/深度预算、不置 `trunc`（容器里的成员与 `type` 值都不属于观测面）。
func upstreamRejectNameExcluded(name string) bool {
	if _, ok := upstreamRejectKeyNamesExcluded[name]; ok {
		return true
	}
	return strings.HasSuffix(name, "metadata")
}

// observeUpstreamReject 通用上游拒绝观测的唯一实现（只接标量/只读入参——
// **不得**出现 `*api.Selection` 形参：本 helper 是被数据面契约门禁计数的窄面，
// 账号/模板标识与当次上游 key 由调用点读好再传标量）。
//
// `upstreamKey` 是当次 attempt 的静态账号 key（非静态通道为空串），只用于**日志面**
// 四个上游自由文本字段的脱敏——`up_message`/`up_code`/`up_type`/`up_param`：上游 4xx
// 体经常回显我们自己的凭据（`Incorrect API key provided: sk-...`），不只是在
// `error.message` 里，`error.code`/`error.type`/`error.param` 同样是上游可控文本；
// 仓库硬规则是「上游回显的账号 key 不得进进程日志」（`forward.go` 的
// `redactPatchKey` 调用点 + `AGENTS.md` 反模式 #12）。脱敏只发生在限频门放行之后，
// 且**先脱敏、后截断**（见文件头「脱敏与上限的先后」）。**限频门的键仍用未脱敏的
// `up_code` 原值**：脱敏是日志面动作，不改变键的基数与语义（同一上游码不得因为
// 轮换 key 而被当成新键多刷一行）。
//
// 顺序固定：①触发判据 ②取原码 ③查限频门 ④门放行后才取诊断字段和请求指纹 ⑤Warn。
// 仅观测上游 4xx；必须有请求体和直接载荷、SDK 读体标记或原 HTTP 拒绝体。
// `len(body) > 0` 是 **WS 车道的结构性判据**——WS 传 `body == nil`
// （`caller_responses_ws.go`），而它的 4xx `respBody` 是纯文本上游 message，
// 没有该判据就会产出「指纹全空」的假观测行。**不按 format/凭据类型分支**。
//
// format/routeFormat：`format` 取骨架形参（客户端格式）；`routeFormat` 为空时
// 回落到 `format`（`routeFormat` 只在转换路由有真值，其余三条车道恒空且没有
// 协议转换能力 ⇒ 归一后「`route_format != format` ⟺ 协议转换」成立）。
func (p *Proxy) observeUpstreamReject(reqID string, format, routeFormat domain.RequestFormat, accountID, templateID int64, upstreamKey string, lane api.AttemptLane, code int, body, respBody []byte, cause error) {
	if p == nil || p.log == nil {
		return
	}
	if code < 400 || code >= 500 || len(body) == 0 {
		return
	}
	// 未收尾的本跳拒绝可能在投影后被网关标记预算到期。只剥本层，不回溯历史错误。
	if budget, ok := cause.(gatewayBudgetError); ok && len(respBody) != 0 {
		cause = budget.err
	}
	// 只认直接来源，不从错误链取历史事件。PayloadError.RawJSON 已丢失 code。
	pe, _ := cause.(*sserelay.PayloadError)
	event, _ := cause.(*responsesEventFailure)
	raw, fallback := sdkbridge.ResponsesReadPayload(cause)
	var source responseErrorSource
	var rawCode string
	switch {
	case pe != nil:
		rawCode = pe.Code
	case event != nil:
		source = event.source
		rawCode = source.code
	case raw != nil:
		source = selectResponseError(raw, "", !fallback)
		rawCode = source.code
	case len(respBody) > 0:
		rawCode = upstreamRejectCode(respBody)
	default:
		return
	}
	// 门键只持有独立短串；普通 HTTP 的未截短码已由 upstreamRejectCode 复制。
	upCode := truncateRunes(rawCode, upstreamRejectCodeMaxLen)
	if pe != nil || event != nil || raw != nil || len(upCode) != len(rawCode) {
		upCode = strings.Clone(upCode)
	}
	if !upstreamRejectGateAllow(templateID, format, upCode) {
		return
	}
	// 门后才读其余字段。只有普通 HTTP 拒绝体沿用五源兜底；事件不能回落整帧。
	var typ, param, message string
	switch {
	case pe != nil:
		typ, message = pe.Type, sanitizeLogText(pe.Message)
	case event != nil || raw != nil:
		if event == nil || event.input.code == "" {
			source.message = source.field("message")
		}
		typ, param, message = source.field("type"), source.field("param"), sanitizeLogText(source.message)
	default:
		resp := gjson.ParseBytes(respBody)
		typ, param = resp.Get("error.type").String(), resp.Get("error.param").String()
		message = upstreamRejectMessage(resp, respBody)
	}
	if routeFormat == "" {
		routeFormat = format
	}
	topKeys, typeHist, keyHist, truncated := upstreamRejectFingerprint(body)
	// ⑤ 固定文案 + 逐字段上限（不写「整行截断」——那是 err_logs 的字段口径）。
	//
	// 四个上游自由文本字段（`up_message`/`up_code`/`up_type`/`up_param`）都是
	// **上游可控**的：4xx 体不只在 `error.message` 回显账号 key，`error.code`/
	// `error.type`/`error.param` 同样可以原样带回我们的凭据 ⇒ 四者进 `logx` 前
	// 一律过 `redactPatchKey`（空 key 走零分配快路径；放在门放行之后，未观测的上游
	// 拒绝不付脱敏成本）。脱敏是**日志面**动作：`up_code` 的限频门键（③）用的仍是
	// 未脱敏原值。
	//
	// 每个字段都是 `truncateRunes(redactPatchKey(<未截断原值>), <上限>)`——**先脱敏、
	// 后截断**。上限是字段契约、脱敏是内容变换，但顺序反过来时跨上限的 key 只剩前缀，
	// 精确子串替换命中不了 ⇒ 前缀泄漏（见文件头）。`up_type`/`up_param` 与 `up_code`
	// 同属短标量，共用 64 rune 上限。
	upType := truncateRunes(redactPatchKey(typ, upstreamKey), upstreamRejectCodeMaxLen)
	upParam := truncateRunes(redactPatchKey(param, upstreamKey), upstreamRejectCodeMaxLen)
	p.log.Warn(upstreamRejectWarnMessage,
		logx.String("request_id", reqID),
		logx.String("format", string(format)),
		logx.String("route_format", string(routeFormat)),
		logx.Int64("account_id", accountID),
		logx.Int64("template_id", templateID),
		logx.String("quality_lane", string(lane)),
		logx.Int("up_status", code),
		logx.String("up_code", truncateRunes(redactPatchKey(rawCode, upstreamKey), upstreamRejectCodeMaxLen)),
		logx.String("up_type", upType),
		logx.String("up_param", upParam),
		logx.String("up_message", truncateRunes(redactPatchKey(message, upstreamKey), upstreamRejectMessageMaxLen)),
		logx.String("req_top_keys", topKeys),
		logx.String("req_type_hist", typeHist),
		logx.String("req_key_hist", keyHist),
		logx.Bool("req_shape_trunc", truncated))
}

// upstreamRejectGateAllow 限频门（唯一实现）：同键 1 分钟内只放行一次。
func upstreamRejectGateAllow(templateID int64, format domain.RequestFormat, upCode string) bool {
	k := upstreamRejectGateKey{templateID: templateID, format: format, upCode: upCode}
	return claimWarn(&upstreamRejectGate, k, time.Now().UnixNano(), int64(upstreamRejectWarnInterval))
}

// upstreamRejectCode 取上游拒绝码：`error.code` → `detail.code`（首个非空）。
//
// 纯字节扫描（`strip_scan.go` 的 `skipValue`/`parseJSONString`/`skipSpace`
// 原语链，不 import 额外解析器、不复制整文档）：`error`/`detail` 的值区间切出来
// 继续按对象扫描。`detail` 是字符串时（search 的 `{"detail":"Forbidden"}`）没有
// `code`，返回空——那段文本进 `up_message`，不是码。
//
// **非字符串的码同样取值**（原文）：gemini 的重启形状是
// `{"error":{"code":400,...}}` ⇒ `up_code == "400"`（spec V7③）。`null` 视为
// 缺席（不是码）。
func upstreamRejectCode(body []byte) string {
	if code := upstreamRejectNestedScalar(body, "error", "code"); code != "" {
		return code
	}
	return upstreamRejectNestedScalar(body, "detail", "code")
}

// upstreamRejectNestedScalar 取 `obj.key` 的标量值原文（obj 必须是对象）：字符串
// 取引号内的**原字节（不去转义）**，数字/布尔取原字节，`null`/对象/数组 ⇒ 空串
// （不是码）。
func upstreamRejectNestedScalar(body []byte, obj, key string) string {
	start, end, ok := scanKeyValue(body, []byte(obj))
	if !ok || start >= end || body[start] != '{' {
		return ""
	}
	ks, ke, ok := scanKeyValue(body[start:end], []byte(key))
	if !ok || ks >= ke || start+ke > len(body) {
		return ""
	}
	raw := body[start+ks : start+ke]
	switch raw[0] {
	case '"':
		val, next := parseJSONString(body[start:end], ks)
		if next < 0 {
			return ""
		}
		return string(val)
	case 'n', '{', '[': // null / 嵌套结构：不是码
		return ""
	}
	return string(raw)
}

// upstreamRejectMessage 上游拒绝文本（五源兜底，与 `pipeline.go` 的既有兜底
// 同口径）：`error.message` → `detail`（字符串）→ `detail.message` → `message`
// → `respBody` 原文。随后只去控制字符/换行，**不截断**——200 rune 上限由调用点在
// **脱敏之后**执行（`truncateRunes(redactPatchKey(...), upstreamRejectMessageMaxLen)`：
// 先截断会让跨边界的 key 只剩前缀、精确子串替换命中不了，见文件头）。
//
// 内容只在错误路径、且本来就是上游错误文本；**不得**打印请求内容。返回值**不是**
// 日志面终值：末源（`respBody` 原文）与 `error.message` 都可能回显我们自己的账号
// key，调用点必须先脱敏再截断，才能进 `logx`。
func upstreamRejectMessage(resp gjson.Result, respBody []byte) string {
	msg := resp.Get("error.message").String()
	if msg == "" {
		if d := resp.Get("detail"); d.Exists() && d.Type == gjson.String {
			msg = d.Str
		}
	}
	if msg == "" {
		msg = resp.Get("detail.message").String()
	}
	if msg == "" {
		msg = resp.Get("message").String()
	}
	if msg == "" {
		msg = string(respBody) // 非 JSON 体（如 HTML 4xx 页）：原文（截断由调用点在脱敏后做）
	}
	return sanitizeLogText(msg)
}

// sanitizeLogText 把控制字符/换行替换成空格：日志行是单行 JSON，控制字符进来
// 只会让 gjson/日志消费方把一行拆成两行（伪装成第二条日志）。
func sanitizeLogText(s string) string {
	if !strings.ContainsFunc(s, isControlRune) {
		return s
	}
	return strings.Map(func(r rune) rune {
		if isControlRune(r) {
			return ' '
		}
		return r
	}, s)
}

// isControlRune 控制字符判定（C0 区 + DEL；不含空格）。
func isControlRune(r rune) bool { return r < 0x20 || r == 0x7f }

// truncateRunes rune 安全截断：超过 max 个 rune 就截到 max（不切半个字符）。
// 不追加省略号——字段上限是契约（测试按长度断言），不是展示格式。
func truncateRunes(s string, max int) string {
	if len(s) <= max { // 字节数 ≤ max ⇒ rune 数必然 ≤ max（快速路径，零分配）
		return s
	}
	n := 0
	for i := range s {
		if n == max {
			return s[:i]
		}
		n++
	}
	return s
}

// upstreamRejectFingerprint 请求形状指纹（协议无关，一份实现覆盖所有协议与
// 转换方向）：返回 `req_top_keys` / `req_type_hist` / `req_key_hist` 三个已
// 格式化的字段值 + 「是否命中任何上限」。
//
// 指纹取自**落点的 `body`**，即协议转换后、**SDK 整形前**的出网前体（chat→responses
// 时是 responses 形：`input[]`/`input[].type`）。客户端原始形状在该点不可得；
// 平台面整形只删不增，故被删类型会出现在指纹里——这正是观测意图。
func upstreamRejectFingerprint(body []byte) (topKeys, typeHist, keyHist string, truncated bool) {
	// 仅在本函数内同步只读借用 body，返回的三个字段必须持有独立字节。
	root := gjson.Parse(unsafe.String(unsafe.SliceData(body), len(body)))
	if !root.IsObject() {
		// 非对象请求体（JSON 顶层数组/标量）：没有协议键可采。仍然回答「无键」，
		// 不伪造成截断——指纹面本来就是空的。
		return "", "", "", false
	}
	scan := upstreamRejectScan{
		topKeys:  make([]string, 0, upstreamRejectTopKeysLimit),
		typeHits: make(map[string]int, 8),
		keyHits:  make(map[string]int, 8),
		nodes:    1, // 根对象
	}
	scan.walk(root, 0)

	sort.Strings(scan.topKeys)
	topKeys, topTrunc := upstreamRejectShapeField(strings.Join(scan.topKeys, ","), scan.topClipped)
	if len(scan.topKeys) == 1 {
		topKeys = strings.Clone(topKeys) // 单键 Join 直接返回原串；多键和直方图已复制。
	}
	typeHist, typeTrunc := upstreamRejectHistogram(scan.typeHits, upstreamRejectTypeDistinctMax)
	keyHist, keyTrunc := upstreamRejectHistogram(scan.keyHits, upstreamRejectKeyDistinctMax)
	return topKeys, typeHist, keyHist, scan.overBudget || scan.depthClipped || topTrunc || typeTrunc || keyTrunc
}

// upstreamRejectScan 一次有界结构遍历的状态。depth 是**当前值**的嵌套深度
// （根对象 = 0）：成员名与 type 值都在「成员」层级判定，故成员深度 = depth+1。
type upstreamRejectScan struct {
	topKeys      []string
	typeHits     map[string]int
	keyHits      map[string]int
	nodes        int
	topClipped   bool
	depthClipped bool
	overBudget   bool
}

// walk 只下探已计入预算的容器。对象成员和数组元素（含深度 6 的标量叶）
// 共用准入判据。深度上限只剪当前分支；首个超预算节点才停止整个遍历。
func (s *upstreamRejectScan) walk(v gjson.Result, depth int) {
	object := v.IsObject()
	if !object && !v.IsArray() {
		return
	}
	if depth >= upstreamRejectTypeDepthMax {
		s.depthClipped = true
		return
	}
	memberDepth := depth + 1
	v.ForEach(func(k, val gjson.Result) bool {
		name := k.Str
		// 根 input 是 Responses 协议项；非根 input 可能是工具实参，整棵跳过。
		excluded := object && (upstreamRejectNameExcluded(name) || (depth != 0 && name == "input"))
		if !excluded && s.nodes >= upstreamRejectNodeMax {
			s.overBudget = true
			return false
		}
		validKey := object && memberDepth <= upstreamRejectKeyDepthMax && isKeyName(name)
		if depth == 0 {
			// 顶层保留 metadata 等协议容器名；只收前 16 个合法键，不影响直方图。
			if i := len(s.topKeys); validKey && i < cap(s.topKeys) {
				// 在预分配容量内扩展；这里用 append 会让底层数组和两个直方图逃逸到堆。
				s.topKeys = s.topKeys[:i+1]
				s.topKeys[i] = name
			} else {
				s.topClipped = true
			}
		}
		if excluded {
			return true // 客户端内容整棵不下探，不占节点/深度预算
		}
		s.nodes++
		if validKey {
			s.keyHits[name]++
		}
		if name == "type" && val.Type == gjson.String && isLowerTypeName(val.Str) {
			s.typeHits[val.Str]++
		}
		s.walk(val, memberDepth)
		return !s.overBudget
	})
}

// 指纹只含 ASCII；恰好 300 字符不算截断。
func upstreamRejectShapeField(s string, truncated bool) (string, bool) {
	if len(s) > upstreamRejectFieldMaxLen {
		return s[:upstreamRejectFieldMaxLen], true
	}
	return s, truncated
}

// upstreamRejectHistogram 把命中表格式化成**有界**直方图字符串：
// 按出现次数降序（并列按键名升序）取前 max 个，其余折叠成 `other`（计数求和），
// 输出按键名升序的 `name=count` 逗号列表，整串截断 300。
//
// 折叠发生 ⇒ 返回的 truncated = true（有界截断必须显式回传）。命中表只装
// `isKeyName`/`isLowerTypeName` 已放行的名字（过滤在 `walk` 入账前完成），所以这里
// 不需要第二道字符集判据——`other` 只表示「distinct 超上限」这一种事实。
func upstreamRejectHistogram(hits map[string]int, max int) (string, bool) {
	type bucket struct {
		name  string
		count int
	}
	buckets := make([]bucket, 0, len(hits))
	other := 0
	for name, count := range hits {
		buckets = append(buckets, bucket{name: name, count: count})
	}
	sort.Slice(buckets, func(i, j int) bool {
		if buckets[i].count != buckets[j].count {
			return buckets[i].count > buckets[j].count
		}
		return buckets[i].name < buckets[j].name
	})
	if len(buckets) > max {
		for _, b := range buckets[max:] {
			other += b.count
		}
		buckets = buckets[:max]
	}
	if other > 0 {
		buckets = append(buckets, bucket{name: upstreamRejectOtherBucket, count: other})
	}
	sort.Slice(buckets, func(i, j int) bool { return buckets[i].name < buckets[j].name })
	var b strings.Builder
	for i, bk := range buckets {
		if i > 0 {
			b.WriteByte(',')
		}
		b.WriteString(bk.name)
		b.WriteByte('=')
		b.WriteString(strconv.Itoa(bk.count))
	}
	return upstreamRejectShapeField(b.String(), other > 0)
}

// isKeyName 键名字符集 `[a-zA-Z0-9_]{1,32}`（顶层键与成员名共用）。
func isKeyName(s string) bool {
	if len(s) == 0 || len(s) > 32 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c == '_' || (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') {
			continue
		}
		return false
	}
	return true
}

// isLowerTypeName type 值字符集 `[a-z0-9_]{1,32}`（响应/请求的 item 类型词汇
// 一律 snake_case 小写；其它形状不采）。
func isLowerTypeName(s string) bool {
	if len(s) == 0 || len(s) > 32 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c == '_' || (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') {
			continue
		}
		return false
	}
	return true
}
