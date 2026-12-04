// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package handler

import (
	"encoding/base64"
	"net/http"

	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/internal/httpface"
	"github.com/is7qin/c3api/internal/service"
)

// PostAccountsIdTest 单账号单模型探测 + **原样回执**（ServerInterface；
// account-model-test）。
//
// 契约：请求体只有 model/format/input/image_mode/image_url（不含 URL/host/路径
// 以外的目标字段——出站目标只能来自存储配置）；HTTP 200 恒为本回执（未拿到
// 上游响应也是 200），400 参数/模型/格式/image 参数/出口绑定不合法，404 账号
// 不存在/越域，500 内部故障或探测组件（含原文通道）未装配。
//
// **不做判定**：ok 只表示「拿到了上游响应」，没有 success/fail 语义；内容判定
// 属于探测规则。error 只在传输层失败时非空（status != 200 时真实状态已在
// http_status）。response.body 是上游原文，只回给管理员/账号 owner，绝不写日志。
//
// 请求体上限为 domain.ProbeMaxRequestBytes（8 MiB；其他管理端点仍 1 MiB）；
// input/image_mode/image_url 用 nullable.Nullable 的三态（缺席/null/显式值）
// 投影，显式空串与缺席不是同一输入。
func (h *AdminAPI) PostAccountsIdTest(w http.ResponseWriter, r *http.Request, id int64) {
	var in AccountTestRequest
	if err := httpface.DecodeLimit(r, &in, domain.ProbeMaxRequestBytes); err != nil {
		httpface.WriteErr(w, http.StatusBadRequest, "invalid json: "+err.Error())
		return
	}
	// 只有人工测试路径调 ProbeAccountRaw（带原文）；规则/巡检路径仍走
	// ProbeAccount（不携带 2/8 MiB 的常驻 body）。
	res, raw, echo, err := h.svc.ProbeAccountRaw(r.Context(), id, service.AccountProbeRequest{
		Model:     in.Model,
		Format:    domain.RequestFormat(in.Format),
		Input:     probeOptionalString(in.Input),
		ImageMode: probeOptionalString(in.ImageMode),
		ImageURL:  probeOptionalString(in.ImageUrl),
	})
	if err != nil {
		httpface.WriteServiceErr(w, err)
		return
	}
	httpface.WriteJSON(w, http.StatusOK, accountTestResult(res, raw, echo))
}

// accountTestResult 把 (ProbeResult, ProbeRawBody, ProbeEcho) 投影成新契约回执。
//
// 语义映射（逐条对照 spec §1）：
//   - ok = 拿到了上游响应 = StatusCode != 0。本地/传输失败时 StatusCode 恒 0。
//   - error 只在 ok=false 时填：status != 200 时 res.Error 也有分类文案，但那不是
//     传输层失败——真实状态已在 http_status，重复报错只会误导。
//   - response.body 空响应体时是 ""（不是 null）：raw 零值 ⇒ Body 为 ""。
//   - response.truncated 取 raw.Truncated（body 上限位），**不**取
//     PreviewTruncated（64 KiB preview 位）：两者语义不同，混用会让
//     「body 完整但 preview 截断」误报成「body 被截断」。
//   - output_preview / preview_truncated 是 **纯搬运**：唯一来源是
//     res.OutputPreview / res.PreviewTruncated（探测包 finalizeResult 与 BPS 车道
//     service 的 probe.FinalizePreview 是脱敏+截断的两条落点）。它们既是本回执的
//     展示面，也是规则 `expect_regex` 的**判定面**；**不得**从 raw/response.body
//     反推或解码正文——那会绕过脱敏与 64 KiB 上限，并让「判定拿到的字节」与
//     「回执展示的字节」变成两份。
func accountTestResult(res *domain.ProbeResult, raw domain.ProbeRawBody, echo domain.ProbeEcho) AccountTestResult {
	out := AccountTestResult{
		Ok:               res.StatusCode != 0,
		LatencyMs:        res.LatencyMS,
		HttpStatus:       res.StatusCode,
		OutputPreview:    res.OutputPreview,
		PreviewTruncated: res.PreviewTruncated,
		Request: AccountTestRequestEcho{
			Model:         echo.Model,
			UpstreamModel: optionalEcho(echo.UpstreamModel),
			Format:        string(echo.Format),
			Input:         optionalEcho(echo.Input),
			ImageMode:     optionalEcho(echo.ImageMode),
		},
		Response: accountTestResponse(raw),
	}
	if !out.Ok && res.Error != "" {
		errText := res.Error
		out.Error = &errText
	}
	return out
}

// accountTestResponse 把原文投影成契约的 response 对象。encoding=base64 时在
// 服务端完成 base64（二进制 body 不能直接塞 JSON 字符串：非法 UTF-8 会被编码成
// U+FFFD，原文就毁了）；bytes 恒是**编码前**的字节数。
func accountTestResponse(raw domain.ProbeRawBody) AccountTestResponse {
	encoding := AccountTestResponseEncoding(domain.ProbeRawEncodingUTF8)
	body := ""
	if len(raw.Bytes) > 0 {
		if raw.Encoding == domain.ProbeRawEncodingBase64 {
			encoding = AccountTestResponseEncoding(domain.ProbeRawEncodingBase64)
			body = base64.StdEncoding.EncodeToString(raw.Bytes)
		} else {
			body = string(raw.Bytes)
		}
	}
	out := AccountTestResponse{
		Encoding:  encoding,
		Body:      body,
		Bytes:     int64(len(raw.Bytes)),
		Truncated: raw.Truncated,
	}
	if raw.ContentType != "" {
		ct := raw.ContentType
		out.ContentType = &ct
	}
	return out
}

// optionalEcho 把可省略的回显字段投影为 *string：空串 = 未设置（不出字段），
// 与「显式空串」在**回显**语义上无区别（回显只读，不参与任何判定）。
func optionalEcho(v string) *string {
	if v == "" {
		return nil
	}
	return &v
}

// probeOptionalString 把 nullable.Nullable 的三态投影为 *string：缺席与显式
// null 同为 nil（探测语义中二者同义），显式值（含空串）返回非 nil 指针——
// service 才能区分「缺省」与「显式空串」并给出各自的 400/默认值。
func probeOptionalString(f interface {
	IsSpecified() bool
	IsNull() bool
	MustGet() string
}) *string {
	if !f.IsSpecified() || f.IsNull() {
		return nil
	}
	v := f.MustGet()
	return &v
}
