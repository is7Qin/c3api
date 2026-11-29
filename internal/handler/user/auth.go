// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package user

import (
	"errors"
	"net/http"

	"github.com/is7qin/c3api/internal/auth"
	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/internal/httpface"
	"github.com/is7qin/c3api/internal/service"
	"github.com/is7qin/c3api/pkg/logx"
)

// captchaToken 可选字段 captcha_token 的投影：缺席/null 与空串同义（= 未提交），
// 判定权全在 service（面关闭时忽略、开启时 400）。
func captchaToken(in *string) domain.CaptchaToken {
	if in == nil {
		return ""
	}
	return domain.CaptchaToken(*in)
}

// PostUserAuthRegister 注册（signup_enabled 开关检查在 service；注册即登录：
// 直接签发 JWT 返回，ServerInterface）。code 可选：verif=on 时必填（缺→400 sentinel），verif=off 时忽略。
func (h *UserAPI) PostUserAuthRegister(w http.ResponseWriter, r *http.Request) {
	var in UserAuthRegister
	if err := httpface.Decode(r, &in); err != nil {
		httpface.WriteErr(w, http.StatusBadRequest, "invalid json: "+err.Error())
		return
	}
	code := ""
	if in.Code != nil {
		code = *in.Code
	}
	u, err := h.svc.RegisterUserWithCode(r.Context(), in.Email, in.Password, code, captchaToken(in.CaptchaToken))
	if err != nil {
		httpface.WriteServiceErr(w, err)
		return
	}
	h.writeAuthResponse(w, u)
}

// PostUserAuthRegisterCode 发送注册验证码（public）。
func (h *UserAPI) PostUserAuthRegisterCode(w http.ResponseWriter, r *http.Request) {
	var in RegisterCodeRequest
	if err := httpface.Decode(r, &in); err != nil {
		httpface.WriteErr(w, http.StatusBadRequest, "invalid json: "+err.Error())
		return
	}
	if err := h.svc.SendRegisterCode(r.Context(), in.Email, captchaToken(in.CaptchaToken)); err != nil {
		httpface.WriteServiceErr(w, err)
		return
	}
	httpface.WriteJSON(w, http.StatusOK, SentResponse{Sent: true})
}

// PostUserAuthForgotPassword 忘记密码发码（恒 200 反枚举）。发送失败不再静默
// 吞：记 Warn 后仍返回 200（反枚举语义不变——响应码/体不泄露邮箱是否存在）。
//
// **唯一特例**（spec captcha-provider §2.5）：CAPTCHA 判定不参与反枚举——它说的
// 是"这台客户端没通过人机验证"，与邮箱是否存在无关。被吞掉的话，面开启时该端点
// 会变成"永远 200 的静默黑洞"（用户看不出要重试、我方零日志）。
func (h *UserAPI) PostUserAuthForgotPassword(w http.ResponseWriter, r *http.Request) {
	var in ForgotPasswordRequest
	if err := httpface.Decode(r, &in); err != nil {
		httpface.WriteErr(w, http.StatusBadRequest, "invalid json: "+err.Error())
		return
	}
	if err := h.svc.SendForgotPasswordCode(r.Context(), in.Email, captchaToken(in.CaptchaToken)); err != nil {
		if errors.Is(err, service.ErrCaptchaRejected) || errors.Is(err, service.ErrCaptchaUnavailable) {
			httpface.WriteServiceErr(w, err)
			return
		}
		h.log.Warn("user forgot-password: send code failed", logx.Error(err))
	}
	httpface.WriteJSON(w, http.StatusOK, SentResponse{Sent: true})
}

// PostUserAuthResetPassword 重置密码（验证码校验→更新密码；改密即撤销——
// 该用户全部既有 JWT 401，spec 2026-08-25-jwt-password-revocation）。
func (h *UserAPI) PostUserAuthResetPassword(w http.ResponseWriter, r *http.Request) {
	var in ResetPasswordRequest
	if err := httpface.Decode(r, &in); err != nil {
		httpface.WriteErr(w, http.StatusBadRequest, "invalid json: "+err.Error())
		return
	}
	if err := h.svc.ResetPassword(r.Context(), in.Email, in.Code, in.NewPassword, captchaToken(in.CaptchaToken)); err != nil {
		httpface.WriteServiceErr(w, err)
		return
	}
	httpface.WriteJSON(w, http.StatusOK, ChangePasswordResponse{Updated: true})
}

// PostUserAuthLogin 登录：bcrypt 校验 → JWT（ServerInterface）。
func (h *UserAPI) PostUserAuthLogin(w http.ResponseWriter, r *http.Request) {
	var in UserAuthLogin
	if err := httpface.Decode(r, &in); err != nil {
		httpface.WriteErr(w, http.StatusBadRequest, "invalid json: "+err.Error())
		return
	}
	u, err := h.svc.LoginUser(r.Context(), in.Email, in.Password, captchaToken(in.CaptchaToken))
	if err != nil {
		httpface.WriteServiceErr(w, err)
		return
	}
	h.writeAuthResponse(w, u)
}

// GetUserAuthMe 当前用户信息（JWT 已由 Router 中间件验证，ServerInterface）。
func (h *UserAPI) GetUserAuthMe(w http.ResponseWriter, r *http.Request) {
	u, err := h.svc.GetUserMe(r.Context(), currentUserID(r))
	if err != nil {
		httpface.WriteServiceErr(w, err)
		return
	}
	httpface.WriteJSON(w, http.StatusOK, toAPIUser(u))
}

// PostUserAuthChangePassword 修改密码：旧密码校验复用登录语义（失败 401 同
// 登录文案防枚举）+ 新密码非空/≤72 字节（非法 400）→ bcrypt 重哈希落库。
// **改密即撤销既有 JWT**（token_version 原子递增 + 快照比对——本响应返回后
// 当前会话同样失效，需重新登录，spec 2026-08-25-jwt-password-revocation，
// ServerInterface）。
func (h *UserAPI) PostUserAuthChangePassword(w http.ResponseWriter, r *http.Request) {
	var in UserAuthChangePassword
	if err := httpface.Decode(r, &in); err != nil {
		httpface.WriteErr(w, http.StatusBadRequest, "invalid json: "+err.Error())
		return
	}
	if err := h.svc.ChangePassword(r.Context(), currentUserID(r), in.OldPassword, in.NewPassword); err != nil {
		httpface.WriteServiceErr(w, err)
		return
	}
	httpface.WriteJSON(w, http.StatusOK, ChangePasswordResponse{Updated: true})
}

func (h *UserAPI) writeAuthResponse(w http.ResponseWriter, u *domain.User) {
	// ver = 用户当前 token_version（spec 2026-08-25-jwt-password-revocation）：
	// 签发时快照版本号，改密/重置密码递增后旧票全部 401。
	token, err := h.iss.Issue(u.ID, u.Email, string(u.Role), u.TokenVersion)
	if err != nil {
		httpface.WriteErr(w, http.StatusInternalServerError, "token issuance failed")
		return
	}
	httpface.WriteJSON(w, http.StatusOK, UserAuthResponse{Token: token, User: toAPIUser(u)})
}

// currentUserID 取 RequireJWT 写入 context 的 claims.UserID（JWT 保护端点用）。
func currentUserID(r *http.Request) int64 {
	if claims, ok := auth.ClaimsFrom(r.Context()); ok {
		return claims.UserID
	}
	return 0
}
