// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package probe

// 本文件是**上游响应声明**的提取层：把一次响应的承载（事件名 / body / 响应头）
// 解析成 domain.UpstreamDecl，判定表本身在 internal/domain/probe_decl.go。
// 本包只做「取值」，不做分类——分类点因此只有一个（避免判定点散落成第 20 处）。

import (
	"net/http"
	"strings"

	"github.com/tidwall/gjson"

	"github.com/is7qin/c3api/internal/domain"
)

// extractDecl 从一次响应的承载里提取结构化声明。ShallowJSON 深度守卫**在本函数内**
// （不变量 6：守卫长在调 gjson 的函数里，不留给调用方）。
//
// 参数：
//   - status 必须由每个 lane 传**观察到的 wire 状态**（静态族 resp.StatusCode、
//     codex 200 路径传 200、非 2xx 传真实状态、one-shot lane 传 status）。本函数
//     原样放进 UpstreamDecl.Status；有声明却传 0 会被序 1 判成传输失败。
//   - name 是终态事件名（`event: error` / `event: response.failed`），静态族与
//     one-shot lane 传 ""。
//   - data 是终态事件的原始 data（或静态族/one-shot 的整个 body）。
//   - hdr 是响应头快照。**三处拿不到响应头，必须传 nil**：两条 one-shot lane
//     （images 的 `sdkbridge.GenerateImageOnce`、search 的 `SearchOnce` 只回
//     `(status, body, err)`）与 **codex 非 200 分支**（`sdkbridge.StreamBodyOnce`
//     的 HTTPError 分支返回 `nil` header——SDK 把非 200 的 body 读尽后只留
//     状态码与 raw，没有 *http.Response 可取）。这是 seam 限制，**不是判定表
//     分叉**：头判据在这些 lane 上不适用时，时间界只能靠 body 内的
//     `error.headers.retry-after*`。
//
// 声明判据（唯一）：事件名 ∈ {error, response.failed} **或** `data.type` ∈
// {error, response.failed} **或** `error`/`response.error` 是 JSON 对象且其中
// 至少一个 `code`/`type` 是非空字符串。`null`、`{}`、数组、空串都不算声明
// （gjson.Exists() 对 null 返回 true，不能拿它判「非空」）。
func extractDecl(status int, name string, data []byte, hdr http.Header) domain.UpstreamDecl {
	decl := domain.UpstreamDecl{Status: status, RetryAfter: headerRetryAfter(hdr)}
	if name == "error" || name == "response.failed" {
		decl.Declared = true
	}
	if len(data) == 0 || !domain.ShallowJSON(data, domain.ProbeMaxJSONDepth) || !gjson.ValidBytes(data) {
		return decl
	}
	if typ := gjson.GetBytes(data, "type"); typ.Type == gjson.String &&
		(typ.String() == "error" || typ.String() == "response.failed") {
		decl.Declared = true
	}
	if declErrorEnvelope(gjson.GetBytes(data, "error")) ||
		declErrorEnvelope(gjson.GetBytes(data, "response.error")) {
		decl.Declared = true
	}
	// 族键取值路径固定；data.type 是**标记**（"error"/"response.failed"），
	// 永远不进 Type/Code，否则 `type:"error"` 会被当成族键参与分类。
	decl.Code = firstNonEmptyString(data, "code", "error.code", "response.error.code")
	decl.Type = firstNonEmptyString(data, "error.type", "response.error.type")
	if payloadRetryAfter(gjson.GetBytes(data, "error.headers")) {
		decl.RetryAfter = true
	}
	return decl
}

// declErrorEnvelope 判断错误信封是否是「真的声明了失败」的 JSON 对象：对象且
// 至少一个 code/type 是非空字符串。null / {} / 数组 / 空串一律不算。
func declErrorEnvelope(envelope gjson.Result) bool {
	if !envelope.IsObject() {
		return false
	}
	for _, field := range []string{"code", "type"} {
		if v := envelope.Get(field); v.Type == gjson.String && v.String() != "" {
			return true
		}
	}
	return false
}

// firstNonEmptyString 按序返回第一个非空字符串值（只认 JSON 字符串；null、
// 数字、对象一律跳过）。
func firstNonEmptyString(data []byte, paths ...string) string {
	for _, path := range paths {
		if v := gjson.GetBytes(data, path); v.Type == gjson.String && v.String() != "" {
			return v.String()
		}
	}
	return ""
}

// headerRetryAfter 只取 HTTP 头的**存在位**（不取值、不解析成时长）。
func headerRetryAfter(hdr http.Header) bool {
	return strings.TrimSpace(hdr.Get("Retry-After")) != ""
}

// payloadRetryAfter 只取载荷内 `error.headers.retry-after` / `retry-after-ms`
// 的存在位（上游把时间界塞在错误信封里，生产样例即此形态）。
//
// 「时间界存在」是**事实**，不因承载类型改变：JSON 字符串（`"368"`）与数值
// （`9`）必须同结论。`null`、对象、数组与空串都不算——它们不携带一个时刻，
// 只是「这个键出现过」。头判据（headerRetryAfter）同理只取存在位。
func payloadRetryAfter(headers gjson.Result) bool {
	if !headers.IsObject() {
		return false
	}
	for _, field := range []string{"retry-after", "retry-after-ms"} {
		if v := headers.Get(field); v.Type == gjson.Number ||
			(v.Type == gjson.String && v.String() != "") {
			return true
		}
	}
	return false
}
