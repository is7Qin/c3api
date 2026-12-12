// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

// Package server 装配 chi 路由：/api/admin/*（platform_admin JWT 或该身份的管理
// key mk-）+ /api/user/*（身份鉴权，register/login 公开）+ /api/payment/*（支付
// 网关公开回调，**无鉴权**，网关不带 JWT）+ 三个 AI 端点 + /healthz。
// 架构约束：所有 API 统一收口于 /api/*，前端 SPA 占用根及 /api/user/*、/app/*，
// 两者无前缀重叠，SPA fallback 可无歧义地回 index.html。
package server

import (
	"io/fs"
	"net/http"
	"runtime"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/is7qin/c3api/internal/auth"
	"github.com/is7qin/c3api/internal/httpface"
	"github.com/is7qin/c3api/pkg/logx"
)

type Options struct {
	JWTIssuer *auth.Issuer // platform_admin JWT 鉴权（/api/admin 扩展）
	// Auth 单一鉴权快照面（users + mgmt 合并，proxy.Auth 实现）：adminAuth 的
	// JWT 分支查用户快照（status+role+token_version），mk- 分支查管理 key + owner
	// 快照；nil = 两条路径全拒（fail-closed）。
	Auth              auth.SnapshotProvider
	MaxInflight       int64
	ReadHeaderTimeout time.Duration
	MaxHeaderBytes    int
	// Ready 是 schema 启动门的读点（spec §2.5/§2.6）：每次调用返回当前水位与
	// 「本二进制能不能服务这个库」。nil = 恒可服务（无 DB 的单元测试/纯路由用例）。
	// 它返回 false 时：/readyz 503，/api/* 与 /v1/* 在鉴权之前被拒成 503。
	Ready        ReadyFunc
	AdminHandler http.Handler // 已挂 /api/admin/* 路由
	UserHandler  http.Handler // 已挂 /api/user/* 路由（内部完成公开/身份分流）
	// OrgHandler 组织 owner 面（/api/user/org/*，spec 2026-12-12-org-shared-balance
	// §9.1 P4）：独立生成包（tag org）+ 整组 OrgScope（RequireIdentity → RequireOrgOwner，
	// 越域 404）。path 是**绝对**路径、无 BaseURL。nil = 不挂载。
	OrgHandler http.Handler
	// SupplierHandler 供应商面（/api/user/supplier/*）：RequireJWT + 快照基
	// RequireRole(supplier|platform_admin) + 作用域注入 + **契约生成路由**
	// （openapi 里 tag `supplier` 的 path；未登记者未注册 ⇒ 404），账号/分组(只读)/
	// 模板(只读) op 转发到管理面同一批 handler（§2.5/§2.6）。nil = 不挂载。
	SupplierHandler http.Handler
	// PaymentAdminHandler 支付账户/渠道管理面（/api/admin/payment/*，spec §10-3）：
	// **挂在 adminAuth 组内**（与 /api/admin/* 同组）——账户 config 里有商户私钥，
	// 漏到无鉴权路径等于把凭据交给公网。nil = 不挂载。
	PaymentAdminHandler http.Handler
	// PaymentHandler 支付公开回调面（/api/payment/*，spec 支付网关 §7-2）：网关
	// 不带 JWT，故**不进 admin 鉴权组**；暴露面由 openapi tag `payment` 决定
	// （只有 notify/return 两条 GET），协议真伪由 provider 验签判定。nil = 不挂载。
	PaymentHandler http.Handler
	AIHandler      http.Handler // proxy 三个端点
	WebFS          fs.FS        // 前端构建产物（nil = 不挂静态资源）
	Logger         *logx.Logger
}

type Server struct {
	opts     Options
	inflight inflightCounter
	handler  http.Handler
}

func NewServer(opts Options) *Server {
	if opts.ReadHeaderTimeout == 0 {
		opts.ReadHeaderTimeout = 10 * time.Second
	}
	if opts.MaxHeaderBytes == 0 {
		opts.MaxHeaderBytes = 1 << 20
	}
	s := &Server{opts: opts}

	r := chi.NewRouter()
	// 顺序：accessLog 最外层、recoverer 内层——recoverer 的 w 即
	// statusWriter，已写头判定（headersWritten）与 500 状态回写都经同一包装；
	// 旧序（recoverer 外层）recoverer 只见裸 writer，无法感知已写头。
	r.Use(accessLog(opts.Logger))
	r.Use(recoverer(opts.Logger))
	// schema 闸门（spec §2.6 的三个写面收口点之一，也是业务面的唯一 HTTP 收口）：
	// 必须挂在**注册任何路由之前**（chi 的 Use 只允许在路由注册前调用），否则
	// 摘流信号只对后续注册的路由生效——那种"部分路由 503"的形态没有任何测试能
	// 一眼看出来。
	r.Use(schemaGuard(opts.Ready))

	r.Get("/healthz", func(w http.ResponseWriter, r *http.Request) {
		var ms runtime.MemStats
		runtime.ReadMemStats(&ms)
		httpface.WriteJSON(w, http.StatusOK, map[string]any{
			"inflight":   s.inflight.Load(),
			"goroutines": runtime.NumGoroutine(),
			"heap":       ms.HeapAlloc,
		})
	})

	// /readyz 是**唯一的摘流信号**（spec §2.6）：/healthz 恒 200（liveness 永不为
	// schema 抖动重启进程），不可服务只在这里体现为 503。必须在 SPA fallback 之前
	// 注册，并且出现在 NotFound 的 API 白名单里——否则浏览器导航（Accept: text/html）
	// 会拿到 index.html = 200，readinessProbe 永远绿。
	r.Get("/readyz", func(w http.ResponseWriter, r *http.Request) {
		status, ready := schemaReadiness(opts.Ready)
		code := http.StatusOK
		if !ready {
			code = http.StatusServiceUnavailable
		}
		httpface.WriteJSON(w, code, map[string]any{"schema": status})
	})

	r.Group(func(r chi.Router) {
		// 管理面鉴权（adminAuth，定义见 middleware.go）：platform_admin JWT 或
		// platform_admin 身份的管理 key mk-（两者都过才拒）。/api/admin/ops/workers
		// 运维观测在 AdminHandler 内（生成路由），同组鉴权。
		r.Use(adminAuth(opts))
		if opts.AdminHandler != nil {
			// 用 Handle 而非 Mount：chi v5.3.1 对同一 pattern 重复 Mount 会 panic，
			// 且 AI 组已挂 Mount("/", ...)。Handle 不剥离前缀，AdminHandler
			// （HandlerWithOptions BaseURL="/api/admin"）按完整路径 /api/admin/* 匹配。
			r.Handle("/api/admin/*", opts.AdminHandler)
		}
		if opts.PaymentAdminHandler != nil {
			// 与 AdminHandler 同一前缀 + 同一鉴权组：chi 按注册顺序匹配 /api/admin/*
			// 的具体子路由（payment/accounts…），两条 Handle 的 pattern 相同前缀但
			// 互斥（各自的生成路由只认自己的 path），后注册者接管未命中前者的请求。
			r.Handle("/api/admin/payment/*", opts.PaymentAdminHandler)
		}
	})

	// 支付公开回调面（/api/payment/*，spec 支付网关 §7-2）：**非 admin 鉴权组**
	// ——网关不会带 JWT，挂进上面那组会把每一条合法通知都变成 401（= 收了钱但
	// 永远不入账）。暴露面只有 openapi tag `payment` 的两条 GET（生成的子路由），
	// 协议真伪由 provider 验签判定；未知 provider 由 handler 回 404。
	// 该前缀下的 access log 只记 path（accessLog 统一不记 query）：notify 的 query
	// 里带签名与买家信息。
	if opts.PaymentHandler != nil {
		r.Handle("/api/payment/*", opts.PaymentHandler)
	}

	// 供应商面：挂在 /api/user 之前——更具体的静态前缀 /api/user/supplier/*
	// 优先于 /api/user/*（chi 路由树按最长静态匹配）。门控/作用域/**暴露面
	// （openapi tag supplier 的登记）**在 SupplierHandler 内部完成
	// （handler.NewSupplierSurface）。
	if opts.SupplierHandler != nil {
		r.Handle("/api/user/supplier/*", opts.SupplierHandler)
	}
	// 组织 owner 面（/api/user/org*，P4）：比 /api/user/* 更具体的静态前缀（chi 路由树
	// 最长静态优先；仍按 supplier 先例**先**注册，不靠隐式树语义）。整组鉴权在
	// OrgHandler 内部完成（RequireIdentity → RequireOrgOwner）。
	//
	// **必须两条 pattern**：`/api/user/org/*` 只匹配带尾斜杠的子路径，不匹配无尾斜杠的
	// 精确路径 `/api/user/org`（spec §9.2 冻结的 GET/PATCH）——只挂通配时这两条请求会
	// 落到后面的 `/api/user/*` 的 user handler 上（user 生成包没有该路由 ⇒ 纯文本 404），
	// 即 13 条 owner 路由里 2 条结构性不可达（P4 裁决 P1）。用 Handle 不用 Mount：
	// chi v5.3.1 对同一 pattern 重复 Mount 会 panic（见 admin 组注释），Handle 不剥离前缀。
	//
	// 组根 + 尾斜杠 `/api/user/org/`（复验 P3-N3）：chi 的 `/*` 通配可匹配空剩余段 ⇒ 该
	// 请求会进 org handler，但生成包的精确路由不认尾斜杠 ⇒ 落 chi 兜底纯文本 404。
	// 用 canonicalOrgRoot 把它归一到 canonical 路径，与 `/api/user/org` **同 200**
	// （不引入 301/307：仓里零重定向中间件，且 301 会把 PATCH 降级成 GET/丢 body）。
	if opts.OrgHandler != nil {
		orgHandler := canonicalOrgRoot(opts.OrgHandler)
		r.Handle("/api/user/org", orgHandler)
		r.Handle("/api/user/org/*", orgHandler)
	}
	// /api/user 组：内部完成公开（register/login）与 JWT 保护分流。
	if opts.UserHandler != nil {
		r.Handle("/api/user/*", opts.UserHandler)
	}

	r.Group(func(r chi.Router) {
		r.Use(inflightLimiter(opts.MaxInflight, &s.inflight))
		if opts.AIHandler != nil {
			// AI 面路由全部位于 /v1/*（proxy.AIRouter）。必须用 Handle 静态前缀
			// 挂载而非 Mount("/", …)：Mount("/") 注册 /* 通配吞掉一切未匹配路径，
			// SPA 深链（/app、/user）与任意非 API 路径会误入 AI 组——冷启动
			// 未发布计划时经 planReadyGate 变 503（控制台不可达）、计划就绪后落
			// AI 子路由默认 404；且 planReadyGate 包装后不再是 *chi.Mux，chi 的
			// NotFound 子路由传播（updateSubRoutes 的 Routes 断言）失效，根 SPA
			// fallback 永远不可达。
			r.Handle("/v1/*", opts.AIHandler)
			// Gemini 原生协议客户端面（spec gemini-client-chat §4.2）：`/v1beta/*`
			// 必须挂进**同一个** inflightLimiter 组（否则绕过在途限流）。
			// 根 NotFound 的 `strings.HasPrefix(p, "/v1")` 已覆盖 `/v1beta`，无需改。
			r.Handle("/v1beta/*", opts.AIHandler)
		}
	})

	// 静态资源 + SPA fallback：必须在 admin/AI/healthz 之后注册。
	// AI 面无通配挂载（见上），未匹配路径到达本层 NotFound：未知 API（/api/*
	// 除 admin/user 外）直接 404，其余路径仅对浏览器导航（Accept: text/html）
	// 回 index.html；/v1/*、/assets/*、/favicon.svg 由各自静态路由吸收。
	if opts.WebFS != nil {
		web := webFSNoDirs{fs: opts.WebFS} // 目录请求 → 404（不渲染 HTML 目录列表）
		r.Handle("/assets/*", http.FileServerFS(web))
		// favicon 位于 dist 根（index.html 引用 /favicon.svg），不走 SPA fallback，
		// 否则会返回 index.html（content-type text/html，浏览器拒绝渲染）。
		r.Handle("/favicon.svg", http.FileServerFS(web))
		r.Get("/", func(w http.ResponseWriter, r *http.Request) {
			index, err := fs.ReadFile(opts.WebFS, "index.html")
			if err != nil {
				http.NotFound(w, r)
				return
			}
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			_, _ = w.Write(index)
		})
		// SPA fallback：API 404 与页面路由彻底分离（架构根治）。
		// 所有 API 统一在 /api/* 与 /v1/*，未知 API 直接 404；其余路径
		// （/、/user/*、/app/* 等前端路由）仅对浏览器导航（Accept: text/html）
		// 回 index.html。
		r.NotFound(func(w http.ResponseWriter, r *http.Request) {
			p := r.URL.Path
			if strings.HasPrefix(p, "/api/") || strings.HasPrefix(p, "/v1") || strings.HasPrefix(p, "/assets/") || p == "/healthz" || p == "/readyz" || p == "/favicon.svg" {
				http.NotFound(w, r)
				return
			}
			if !strings.Contains(r.Header.Get("Accept"), "text/html") {
				http.NotFound(w, r)
				return
			}
			index, err := fs.ReadFile(opts.WebFS, "index.html")
			if err != nil {
				http.NotFound(w, r)
				return
			}
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			_, _ = w.Write(index)
		})
	}

	s.handler = r
	return s
}

func (s *Server) Handler() http.Handler { return s.handler }

// canonicalOrgRoot 把组织组根的尾斜杠形态 `/api/user/org/` 归一到 canonical
// `/api/user/org`（复验 P3-N3）：与 canonical **同 200**，不重定向。
//
// 为什么需要它：org 面必须两条 pattern（精确 + `/*`），而 chi 的 `/*` 通配能匹配空
// 剩余段 ⇒ 尾斜杠请求被送进 org handler；但生成包的精确路由不认尾斜杠 ⇒ 落 chi 的
// 纯文本 404（既不是契约 JSON 404，也不是「落 user handler」）。
//
// 为什么是「同 200」而不是 301/307：仓里没有 RedirectSlashes/重定向中间件（唯一的
// http.Redirect 在支付跳转面），给单个精确路径引入新的重定向语义会改客户端可见行为，
// 且 301/302 会让 PATCH 在部分客户端被降级成 GET、body 丢失。归一后 GET/PATCH 与
// canonical 完全同构。**只归一组根**：子路径的尾斜杠（如 `/api/user/org/members/`）
// 不是契约面，仍按 chi 默认 404——不给整棵子树造隐式别名。
//
// 请求级浅拷贝（req.Clone）而不是原地改 URL：access log/下游看到的是原始请求行，
// 只有交给 org handler 的那一份路径被归一。
func canonicalOrgRoot(h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.URL.Path != "/api/user/org/" {
			h.ServeHTTP(w, req)
			return
		}
		canonical := req.Clone(req.Context())
		canonical.URL.Path = "/api/user/org"
		canonical.URL.RawPath = "" // RawPath 与新 Path 不一致会干扰下游 EscapedPath 路由
		h.ServeHTTP(w, canonical)
	})
}

// webFSNoDirs 包装 fs.FS：目录请求返回 fs.ErrNotExist（404）。/assets/* 若裸用
// http.FileServerFS，目录会被渲染成 HTML 目录列表（go:embed all:dist 全部内容
// 可枚举，静态资源被遍历暴露）。文件请求不受影响（Open 后 Stat 判定 IsDir）。
type webFSNoDirs struct{ fs fs.FS }

func (w webFSNoDirs) Open(name string) (fs.File, error) {
	f, err := w.fs.Open(name)
	if err != nil {
		return nil, err
	}
	st, err := f.Stat()
	if err != nil {
		f.Close()
		return nil, err
	}
	if st.IsDir() {
		f.Close()
		return nil, fs.ErrNotExist
	}
	return f, nil
}
