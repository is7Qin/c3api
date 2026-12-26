// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package handler

import (
	"errors"
	"io"
	"net/http"

	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/internal/httpface"
)

// —— SIWC（Sign in with ChatGPT）登录：两个无状态端点 ——
//
// 管理面与供应商面共用这两个实现（supplier 面的 wrapper 解析一次参数后**类型化
// 直调**，归属字段仅管理面可传）。协议/校验/落库全在 service + sdkbridge；本文件只做
// 「严格解码 → 调 service → 投影 wire 值」，不复制任何判据。
//
// 凭据边界（spec §6）：`callback_url`（含一次性 code）与 `pending.verifier` 只搬运，
// **不写日志、不进错误文案、不回显**——错误由 service 归一成固定文案。

// siwcPendingFromWire 把 wire 结构（生成物的字段名是 Id/Uri）翻译成 domain 值。
// 逐字段显式：新增 pending 字段时这里必须显式跟进（隐式转换会在字段集合变化时静默
// 丢数据）。
func siwcPendingFromWire(in SIWCLoginPending) domain.SIWCPending {
	return domain.SIWCPending{
		State:       in.State,
		Nonce:       in.Nonce,
		Verifier:    in.Verifier,
		DeviceID:    in.DeviceId,
		RedirectURI: in.RedirectUri,
		ClientID:    in.ClientId,
		AgentName:   in.AgentName,
	}
}

// siwcPendingToWire 是上面那条翻译的反向（响应体用）。
func siwcPendingToWire(p domain.SIWCPending) SIWCLoginPending {
	return SIWCLoginPending{
		State:       p.State,
		Nonce:       p.Nonce,
		Verifier:    p.Verifier,
		DeviceId:    p.DeviceID,
		RedirectUri: p.RedirectURI,
		ClientId:    p.ClientID,
		AgentName:   p.AgentName,
	}
}

// PostAccountsCodexSiwcLogin 发起一轮 SIWC 登录。请求体必需（template_id 必填）：
// 缺 body / 缺 template_id 都由 service 归到 400。
func (h *AdminAPI) PostAccountsCodexSiwcLogin(w http.ResponseWriter, r *http.Request) {
	var in SIWCLoginStart
	if err := decodeAccountProxyBody(r, &in, false); err != nil && !errors.Is(err, io.EOF) {
		httpface.WriteErr(w, http.StatusBadRequest, "invalid json: "+err.Error())
		return
	}
	cfg, err := codexBindingFromBody(r.Context(), in.ProxyId, in.ProxyIds, in.SupplierUserId)
	if err != nil {
		httpface.WriteErr(w, http.StatusBadRequest, err.Error())
		return
	}
	res, err := h.svc.StartSIWCLogin(r.Context(), in.TemplateId, in.GroupId, &cfg)
	if err != nil {
		httpface.WriteServiceErr(w, err)
		return
	}
	pending := siwcPendingToWire(res.Pending)
	httpface.WriteJSON(w, http.StatusOK, SIWCLoginResult{
		AuthorizeUrl: optionalStr(res.AuthorizeURL),
		Pending:      &pending,
	})
}

// PostAccountsCodexSiwcLoginComplete 完成一轮 SIWC 登录（单次换码）。
//
// 三种状态共用同一响应形状：authorized 带账号字段、reauth_required 带第二轮
// authorize_url + pending、denied 时只有 status 有意义——其余账号字段仍在线缆上
// 序列化为 null（openapi 里那四列都是 nullable，前端也只读 status）。
// **无 status 字段的响应只可能是发起**，因此这里 status 恒非空（service 只返回
// 三个终态或错误）。
func (h *AdminAPI) PostAccountsCodexSiwcLoginComplete(w http.ResponseWriter, r *http.Request) {
	var in SIWCLoginCompleteBody
	if err := decodeAccountProxyBody(r, &in, false); err != nil {
		httpface.WriteErr(w, http.StatusBadRequest, "invalid json: "+err.Error())
		return
	}
	cfg, err := codexBindingFromBody(r.Context(), in.ProxyId, in.ProxyIds, in.SupplierUserId)
	if err != nil {
		httpface.WriteErr(w, http.StatusBadRequest, err.Error())
		return
	}
	res, err := h.svc.CompleteSIWCLogin(r.Context(), siwcPendingFromWire(in.Pending), in.CallbackUrl,
		in.TemplateId, in.GroupId, &cfg)
	if err != nil {
		httpface.WriteServiceErr(w, err)
		return
	}
	status := SIWCLoginResultStatus(res.Status)
	out := SIWCLoginResult{Status: &status}
	if res.Pending != nil {
		// 第二轮授权：wire 上给的是**新** pending（client_id 已换成回调签发的
		// oaiapp_…）与对应 URL；此时**没有**账号字段（还没落库）。
		pending := siwcPendingToWire(*res.Pending)
		out.Pending, out.AuthorizeUrl = &pending, optionalStr(res.AuthorizeURL)
	}
	if res.AccountID > 0 {
		id, imported := res.AccountID, res.Imported
		out.AccountId, out.Imported = &id, &imported
		out.AccountName = optionalStr(res.AccountName)
		out.Email = optionalStr(res.Email)
		out.CodexAccountId = optionalStr(res.CodexAccountID)
	}
	httpface.WriteJSON(w, http.StatusOK, out)
}
