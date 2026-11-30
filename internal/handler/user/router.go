// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package user

import (
	"net/http"

	"github.com/go-chi/chi/v5"

	"github.com/is7qin/c3api/internal/auth"
	"github.com/is7qin/c3api/internal/httpface"
	"github.com/is7qin/c3api/internal/service"
	"github.com/is7qin/c3api/pkg/logx"
)

// Router 组装 /api/user 组路由（挂载于 /api/user/*）：
// 公开路径（/api/user/auth/register、/api/user/auth/login）跳过鉴权；其余路径
// RequireIdentity（JWT 或管理 key mk- 统一身份鉴权 + 内存快照用户状态校验）。
// 生成路由的 spec 路径自带 /api/user 前缀，故无独立 BaseURL，
// HandlerWithOptions 直接使用 spec 路径。
// rules 为规则判定端口（/api/user/err_logs 行级脱敏用；组合根经此构造注入——
// 非 New，测试构造零回归；nil = 不脱敏）。它是**独立参数而不是 Features 里的一
// 个开关**：这是行为依赖（问"命中什么规则"），不是"开不开某功能"的配置项。
// log 为面日志（/forgot-password 反枚举路径的发送失败可观测出口；nil = 静默）。
// p 为单一鉴权快照面（users + mgmt 合并；proxy.Auth 实现；支持 mk- 凭证以 owner
// 身份访问 /api/user 面）。features 为部署级功能开关（启动配置投影，
// /api/user/features 原样回显 Supplier；零值 = 全部关闭）。Payment 不在此注入：
// 它是运行时设置，处理器每次请求从设置快照读取。
func Router(svc *service.Service, iss *auth.Issuer, p auth.SnapshotProvider, rules ErrLogClassifier, log *logx.Logger, features Features) http.Handler {
	api := New(svc, iss)
	api.rules = rules
	api.log = log
	api.features = features
	return Mount(api, iss, p)
}

// Mount 把已构造的 UserAPI 挂上公开/身份鉴权分流。导出是为了测试在 New 之后
// SetClock 再挂路由；生产走 Router。
//
// 这里顺带把鉴权快照面注入 api（`p` 是既有参数）：快照是 /user 面**角色判定**的唯一
// 数据源（§19-1）。放在 Mount 而不是只放 Router，是因为测试也走 New + Mount ——
// 只改 Router 会让测试路径拿到 nil provider，权限判定静默 fail-closed 成全"普通用户"，
// 权限用例就会以"看不见 admin 条目"的样子假绿。
func Mount(api *UserAPI, iss *auth.Issuer, p auth.SnapshotProvider) http.Handler {
	api.users = p
	publicPaths := map[string]bool{
		"/api/user/auth/register":        true,
		"/api/user/auth/login":           true,
		"/api/user/auth/register-code":   true,
		"/api/user/auth/forgot-password": true,
		"/api/user/auth/reset-password":  true,
		// 人机验证公开配置（K1：未登录页要渲染 widget）：消费者恰恰是未登录页，
		// 带鉴权门 ⇒ 查询永不发出 ⇒ 开了 captcha 的部署全员 400。只回公开量
		//（sitekey/pages），secret 永不出现在响应里。
		"/api/user/auth/captcha": true,
	}
	r := chi.NewRouter()
	r.Use(func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			if publicPaths[req.URL.Path] {
				next.ServeHTTP(w, req)
				return
			}
			auth.RequireIdentity(iss, p)(next).ServeHTTP(w, req)
		})
	})
	// BaseRouter 传入带中间件的路由（否则 HandlerWithOptions 内部新建裸路由，
	// 公开/受保护分流失效）。
	return HandlerWithOptions(api, ChiServerOptions{
		BaseRouter: r,
		ErrorHandlerFunc: func(w http.ResponseWriter, req *http.Request, err error) {
			httpface.WriteErr(w, http.StatusBadRequest, err.Error())
		},
	})
}
