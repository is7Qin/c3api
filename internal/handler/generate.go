// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package handler

// 管理面（/admin）：排除 user / supplier / payment / payment-admin / org 五个**非本包**
// 的 tag（/ops/workers 运维观测并入管理面，tags: [ops] 正常生成；支付订单 tags:
// [orders] 也属于管理面——paths 不带 /api/admin 前缀——故正常生成）。生成到本包。
// ⚠ 排除表漏一个 non-admin tag ⇒ 该 tag 的端点被生成进本包（编译期缺实现 / 管理面
// 静默多出非管理端点）。`org` 是 P4 的第 6 个生成包（只装 /api/user/org/*），必须排除。
//go:generate go run github.com/oapi-codegen/oapi-codegen/v2/cmd/oapi-codegen@v2.4.1 -generate types,chi-server -exclude-tags user,supplier,payment,payment-admin,org -package handler -o api.gen.go ../../openapi/openapi.yaml
// 用户面（/user）：仅 user tag；独立包（共享 schema 类型在各自包内不冲突）。
//go:generate go run github.com/oapi-codegen/oapi-codegen/v2/cmd/oapi-codegen@v2.4.1 -generate types,chi-server -include-tags user -package user -o user/api.gen.go ../../openapi/openapi.yaml
// 供应商面（/api/user/supplier）：仅 supplier tag；独立包——该 tag 的 path 一律写
// **绝对路径**（业务面 + §2.5 的账号/分组/模板子集 + spec-proxy-pool 的代理池；op 总数
// 以 openapi 的 tag 为准，当前 41 op——含 siwc 登录发起/完成），故**无独立
// BaseURL**，HandlerWithOptions 直接用 spec 路径（与 user 面包同款）。账号/分组/模板
// op 的 requestBody/响应/query 参数**全部 $ref 复用管理面 components**（零平行字段
// 清单）；生成的 supplier wrapper **仅供路由绑定**——解析参数**一次**后，supplier surface
// 类型化直调同一批 AdminAPI 实现（字段层零差异化，不再经管理面 ServerInterfaceWrapper）。
// **tag 即边界**：未登记为 supplier 的 path 不进本包 ⇒ 未注册 ⇒ 404（default-deny
// 是结构性的，不再有手写允许清单/guard）。
//go:generate go run github.com/oapi-codegen/oapi-codegen/v2/cmd/oapi-codegen@v2.4.1 -generate types,chi-server -include-tags supplier -package supplier -o supplier/api.gen.go ../../openapi/openapi.yaml
// 支付公开面（/api/payment/{account}/*）：仅 payment tag；独立包——无身份鉴权（网关
// 无 JWT），由 server.go 以 `r.Handle("/api/payment/*", …)` 挂在**非 admin 鉴权组**。
//go:generate go run github.com/oapi-codegen/oapi-codegen/v2/cmd/oapi-codegen@v2.4.1 -generate types,chi-server -include-tags payment -package payment -o payment/api.gen.go ../../openapi/openapi.yaml
// 支付账户管理面（payment-admin）：仅 payment-admin tag；独立包——该 tag 的 paths
// **不带** /api/admin 前缀（同 orders），但账户/渠道 CRUD 与订单运维面解耦，故单独
// 生成到 paymentadmin 包（server.go 以管理面鉴权组挂载；默认不进主 handler 包）。
//go:generate go run github.com/oapi-codegen/oapi-codegen/v2/cmd/oapi-codegen@v2.4.1 -generate types,chi-server -include-tags payment-admin -package paymentadmin -o paymentadmin/api.gen.go ../../openapi/openapi.yaml
// 组织 owner 面（/api/user/org/*）：仅 org tag；独立包（第 6 个生成包）——该 tag 的
// path 一律写**绝对路径**（无独立 BaseURL，HandlerWithOptions 直接用 spec 路径，与
// user 面包同款）。**结构边界**：一个 handler 一个鉴权模型——整组 `auth.OrgScope`
// （零值拒绝 + 路径前缀即授权，零逐路由白名单；K10）。成员本人面 `/api/user/me/*`
// **不**进本包（进既有 user tag）：两个前缀分开是结构性的，混在一起必然要靠白名单豁免。
// 管理面组织端点（tags: [organizations]）留在 admin tag/包，**不要**塞进来——相对路径
// 与绝对路径不能同包共存。
//go:generate go run github.com/oapi-codegen/oapi-codegen/v2/cmd/oapi-codegen@v2.4.1 -generate types,chi-server -include-tags org -package org -o org/api.gen.go ../../openapi/openapi.yaml
