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
// 落点唯一（`pipeline.go` 的 `failoverLoopWithPlan`，`latency` 采样之后、
// `classifyFailoverAttempt` 之前）：4 个调用点（chat/responses/messages/images/
// gemini 原生、gemini `:countTokens`、search、responses-ws）共用本骨架，覆盖
// 6 个客户端格式与全部协议转换。

import (
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/tidwall/gjson"

	"github.com/is7qin/c3api/internal/api"
	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/pkg/logx"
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
// 顺序是**固定**的（spec §3.2.2「实现口径」）：`gjson` 的 `[]byte` 入口会把整个
// 文档复制一次（`max_body_size` 默认 64 MiB），因此
//
//	①触发判据（零分配早退） ②取 `up_code`（零复制单键扫描）
//	③查限频门 ④门放行后才建指纹与 `logx.*` 字段 ⑤Warn
//
// 触发：`code >= 400 && code < 500 && len(respBody) > 0 && len(body) > 0`。
// `len(body) > 0` 是 **WS 车道的结构性判据**——WS 传 `body == nil`
// （`caller_responses_ws.go`），而它的 4xx `respBody` 是纯文本上游 message，
// 没有该判据就会产出「指纹全空」的假观测行。**不按 format/凭据类型分支**。
//
// format/routeFormat：`format` 取骨架形参（客户端格式）；`routeFormat` 为空时
// 回落到 `format`（`routeFormat` 只在转换路由有真值，其余三条车道恒空且没有
// 协议转换能力 ⇒ 归一后「`route_format != format` ⟺ 协议转换」成立）。
func (p *Proxy) observeUpstreamReject(reqID string, format, routeFormat domain.RequestFormat, accountID, templateID int64, upstreamKey string, lane api.AttemptLane, code int, body, respBody []byte) {
	// ① 触发判据：每次 attempt 都执行，必须零分配早退。
	if p == nil || p.log == nil {
		return
	}
	if code < 400 || code >= 500 || len(respBody) == 0 || len(body) == 0 {
		return
	}
	// ② up_code：`error.code` → `detail.code`（首个非空）。零复制单键扫描
	// （`gjson.GetBytes` 会整文档复制一次，见文件头）。`rawCode` 是**未截断、未脱敏**的
	// 原值：限频门键与日志字段各取所需（门键 = 截断后的原值；日志 = 先脱敏后截断）。
	rawCode := upstreamRejectCode(respBody)
	upCode := truncateRunes(rawCode, upstreamRejectCodeMaxLen)
	// ③ 限频门：`upCode` 已是独立副本，键不持有 `respBody` 子串；键用**未脱敏**原值。
	if !upstreamRejectGateAllow(templateID, format, upCode) {
		return
	}
	// ④ 门放行后才解析上游体/请求体（每 (template,format,up_code) 一分钟一次）。
	if routeFormat == "" {
		routeFormat = format
	}
	resp := gjson.ParseBytes(respBody)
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
	upType := truncateRunes(redactPatchKey(resp.Get("error.type").String(), upstreamKey), upstreamRejectCodeMaxLen)
	upParam := truncateRunes(redactPatchKey(resp.Get("error.param").String(), upstreamKey), upstreamRejectCodeMaxLen)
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
		logx.String("up_message", truncateRunes(redactPatchKey(upstreamRejectMessage(resp, respBody), upstreamKey), upstreamRejectMessageMaxLen)),
		logx.String("req_top_keys", topKeys),
		logx.String("req_type_hist", typeHist),
		logx.String("req_key_hist", keyHist),
		logx.Bool("req_shape_trunc", truncated))
}

// upstreamRejectGateAllow 限频门（唯一实现）：同键 1 分钟内只放行一次。
func upstreamRejectGateAllow(templateID int64, format domain.RequestFormat, upCode string) bool {
	k := upstreamRejectGateKey{templateID: templateID, format: format, upCode: upCode}
	now := time.Now().UnixNano()
	if last, ok := upstreamRejectGate.Load(k); ok {
		if now-last.(int64) < int64(upstreamRejectWarnInterval) {
			return false
		}
	}
	upstreamRejectGate.Store(k, now)
	return true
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
	root := gjson.ParseBytes(body)
	if !root.IsObject() {
		// 非对象请求体（JSON 顶层数组/标量）：没有协议键可采。仍然回答「无键」，
		// 不伪造成截断——指纹面本来就是空的。
		return "", "", "", false
	}
	scan := upstreamRejectScan{
		typeHits: make(map[string]int, 8),
		keyHits:  make(map[string]int, 8),
	}
	scan.walk(root, 0)

	keys := make([]string, 0, upstreamRejectTopKeysLimit+1)
	root.ForEach(func(k, _ gjson.Result) bool {
		keys = append(keys, k.Str)
		return true
	})
	topKeys, topTrunc := upstreamRejectTopKeys(keys)
	typeHist, typeTrunc := upstreamRejectHistogram(scan.typeHits, upstreamRejectTypeDistinctMax)
	keyHist, keyTrunc := upstreamRejectHistogram(scan.keyHits, upstreamRejectKeyDistinctMax)
	return topKeys, typeHist, keyHist, truncated || scan.trunc || topTrunc || typeTrunc || keyTrunc
}

// upstreamRejectScan 一次有界结构遍历的状态。depth 是**当前值**的嵌套深度
// （根对象 = 0）：成员名与 type 值都在「成员」层级判定，故成员深度 = depth+1。
type upstreamRejectScan struct {
	typeHits map[string]int
	keyHits  map[string]int
	nodes    int
	trunc    bool
}

// walk 有界遍历：深度 ≤6 采 `type` 成员字符串值、深度 ≤3 采成员名；
// 节点上限 20000。深度上限处**停止下探**，且只有被跳过的值仍是容器
// （对象/数组——里面还有不可观测的成员名与 `type` 值）才置 `trunc`：标量叶在
// 上限处没有可观测内容，不虚报截断。对象成员与数组元素两条路径**同一条判据**
// （见两个分支的注释）。
//
// 客户端自定义键容器（见 `upstreamRejectNameExcluded`）的元素**整棵不下探**：
// 既不占节点/深度预算，也不置 `trunc`——那里是客户端内容面，既不该进日志，也不该
// 用它的体量把真正要观测的协议键挤出预算（一个带 2 万成员 `metadata` 的请求不得
// 让 `input[].type` 消失）。
func (s *upstreamRejectScan) walk(v gjson.Result, depth int) {
	if s.trunc {
		return
	}
	s.nodes++
	if s.nodes > upstreamRejectNodeMax {
		s.trunc = true
		return
	}
	switch {
	case v.IsObject():
		v.ForEach(func(k, val gjson.Result) bool {
			if s.trunc {
				return false
			}
			name := k.Str // 对象迭代时 key.Str 是成员名
			if upstreamRejectNameExcluded(name) {
				return true // 客户端内容容器：整棵子树不进观测面
			}
			memberDepth := depth + 1
			if memberDepth <= upstreamRejectKeyDepthMax && isKeyName(name) {
				s.keyHits[name]++
			}
			if memberDepth <= upstreamRejectTypeDepthMax &&
				name == "type" && val.Type == gjson.String && isLowerTypeName(val.Str) {
				s.typeHits[val.Str]++
			}
			if memberDepth < upstreamRejectTypeDepthMax {
				s.walk(val, memberDepth)
			} else if val.IsObject() || val.IsArray() {
				// 深度上限：更深的成员名/type 值不可观测 ⇒ 显式回传截断。
				s.trunc = true
			}
			return !s.trunc
		})
	case v.IsArray():
		v.ForEach(func(_, val gjson.Result) bool {
			// 数组分支的深度上限：元素落在 depth+1，与对象分支的**同一条判据**
			// （对象分支只在 memberDepth < 上限时下探）。用 `>=` 而不是 `>`：
			// 元素在 depth+1 == 上限时不可再下探，否则数组会比对象多探一层
			// （`{"a":[[[[[{"type":"x"}]]]]]}` 的 `type` 会被采到）。**且只在值仍是
			// 容器时置 `trunc`**——镜像对象分支：标量叶在深度上限处没有不可观测的
			// 成员，无条件过报会让「数组套标量」永远显示形状截断。
			if depth+1 >= upstreamRejectTypeDepthMax {
				if val.IsObject() || val.IsArray() {
					s.trunc = true
				}
				return !s.trunc
			}
			s.walk(val, depth+1)
			return !s.trunc
		})
	}
}

// upstreamRejectTopKeys 顶层键名集合：排序、≤16、字符集 `[a-zA-Z0-9_]{0,32}`、
// 截断 300。超出 16 个或丢弃非规范键名 ⇒ 有界截断（`trunc`）。
func upstreamRejectTopKeys(keys []string) (string, bool) {
	kept := make([]string, 0, upstreamRejectTopKeysLimit)
	trunc := false
	for _, k := range keys {
		if !isKeyName(k) {
			trunc = true // 非规范键名（客户端内容/自定义头名）不进日志
			continue
		}
		kept = append(kept, k)
	}
	if len(kept) > upstreamRejectTopKeysLimit {
		kept = kept[:upstreamRejectTopKeysLimit]
		trunc = true
	}
	sort.Strings(kept)
	return truncateRunes(strings.Join(kept, ","), upstreamRejectFieldMaxLen), trunc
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
	truncated := other > 0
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
	return truncateRunes(b.String(), upstreamRejectFieldMaxLen), truncated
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
