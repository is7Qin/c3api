// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package user

import (
	"net/http"

	"github.com/is7qin/c3api/internal/httpface"
)

// GetUserAuthCaptcha 人机验证公开配置（**未登录可达**，见 router.go 的 publicPaths）。
//
// K1：未登录页要能知道"这一面要不要验证 + sitekey + 用哪个 provider"——三者都是
// 公开量，且页面未登录 ⇒ 必须有一个公开 GET。装配边界：
//   - **没有 script_url**：脚本地址是前端 provider 组件自己的常量（前端按 provider
//     选组件与地址），不是服务端契约；
//   - 响应**不含 secret**（service 的投影结构里根本没有该字段，这里只是字段搬运）；
//   - 不可用时 provider/sitekey 一律空串：`available=false` 是唯一判据，前端据此
//     渲染"人机验证暂不可用，点此重试"。
func (h *UserAPI) GetUserAuthCaptcha(w http.ResponseWriter, r *http.Request) {
	c := h.svc.CaptchaChallenge()
	httpface.WriteJSON(w, http.StatusOK, CaptchaChallenge{
		Available: c.Available,
		Provider:  c.Provider,
		Sitekey:   c.SiteKey,
		Pages: CaptchaPages{
			Register:       c.Pages.Register,
			RegisterCode:   c.Pages.RegisterCode,
			Login:          c.Pages.Login,
			ForgotPassword: c.Pages.ForgotPassword,
			ResetPassword:  c.Pages.ResetPassword,
		},
	})
}
