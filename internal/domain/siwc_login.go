// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package domain

import (
	"errors"
	"fmt"
	"time"
)

// —— SIWC（Sign in with ChatGPT）登录 ——
//
// 协议（authorize URL / 回调校验 / 换码 / 再授权 / 令牌刷新）全在 codex-sdk；本文件
// 的类型是**跨层契约**：sdkbridge 把 SDK 结果映射成这里的类型，service/handler 不直引
// codexsdk（分层纪律同 codex_login.go；`usage_wiring_test.go` 与
// `sdkbridge/boundary_gate_test.go` 机械钉住）。
//
// **无服务端会话**：pending（含 PKCE verifier）由发起者的浏览器持有并回传，与设备码
// 登录的 device_auth_id 同信任模型——网关不落任何中转状态，因此无 Redis 依赖、无 TTL
// 语义、无跨实例原子消费问题。**平台不在 127.0.0.1:1455 起监听**：授权页跳转失败是
// 预期行为，用户从地址栏复制回调 URL 粘贴回控制台（契约见 spec §4.2）。
//
// **状态走返回值，错误只留给真实失败**：拒绝授权（denied）与「需再授权一轮」
// （reauth_required）都是正常结果，不是 error；error 只承载三类真实失败
// （回调非法 → 400 / scope 缺 → 502 + 提示 / 上游 → 502 + status+request_id）。
// 这与 device code 的「状态枚举 + 载荷」形状一致，service 不感知 SDK 错误类型。

// SIWCPending 一次待授权的登录尝试（浏览器持有，服务端不存）。
//
// 第二轮（reauth_required）沿用同一 State/Nonce/Verifier/DeviceID，只把 ClientID 换成
// 回调签发的 `oaiapp_…`（spec §5.1）。
type SIWCPending struct {
	State       string `json:"state"`
	Nonce       string `json:"nonce"`
	Verifier    string `json:"verifier"`     // PKCE 校验值：敏感，不落日志
	DeviceID    string `json:"device_id"`    // SIWC 的 host 身份（落 siwc.device_id）
	RedirectURI string `json:"redirect_uri"` // 默认 http://127.0.0.1:1455/auth/callback
	ClientID    string `json:"client_id"`    // 第一轮 ""；第二轮 = 回调签发的 oaiapp_…
	AgentName   string `json:"agent_name"`
}

// SIWCCredential 登录产出的材料（字段与 codexsdk.SIWCCredential 同名同义）。
//
// **落库分区（唯一口径，见 spec §4.2/§4.3）**：
//   - oauth 三列持久化 AccessToken / RefreshToken / ExpiresAt；
//   - `codex_identity.siwc` 子树持久化 ClientID / DeviceID / Scope / RedirectURI /
//     IDToken / Subject / EarliestRefreshAt（外加 Email 供管理面显示）。
//
// ExpiresAt 是令牌响应 `expires_in` 的**真实**到期时刻（不扣任何余量）：落库列
// `codex_oauth_expires_at` 存的就是它，探测面以该列为唯一过期判据。SDK 的
// SIWCExpiryMargin 只影响「是否预置 at 缓存」，运行时刷新只由 401 触发（无定时器）。
//
// ClientID 与 RefreshToken **必须同源**（都是本次授权尝试签发的）：旧 client_id 配新
// RT 刷新会 invalid_grant 判死，所以重登时两者必须一次写入整体替换。
type SIWCCredential struct {
	ClientID     string `json:"client_id"`
	DeviceID     string `json:"device_id"`
	Scope        string `json:"scope"`
	RedirectURI  string `json:"redirect_uri"`
	IDToken      string `json:"id_token"` // 只取 claims（不验签，D1），不入日志
	AccessToken  string `json:"access_token"`
	RefreshToken string `json:"refresh_token"`
	// ExpiresAt 真实到期时刻（不扣余量）。
	ExpiresAt time.Time `json:"expires_at"`
	// EarliestRefreshAt 上游 earliest_refresh_at；零值 = 未知。
	EarliestRefreshAt time.Time `json:"earliest_refresh_at"`
	Subject           string    `json:"subject"` // id_token sub（= codex_account_id）
	Email             string    `json:"email"`   // id_token email（组合幂等键之一）
}

// SIWCLoginStatus 完成调用的状态（service → handler 契约，落响应体 status）。
//
// **不复用** CodexLoginStatus：设备码的 pending/expired 在本协议里没有对应物（无服务端
// 会话可过期），而 reauth_required 在设备码里没有对应物。混用会让两种状态机互相解释。
type SIWCLoginStatus string

const (
	// SIWCLoginAuthorized 换码成功，凭据已导入（或更新既有账号）。
	SIWCLoginAuthorized SIWCLoginStatus = "authorized"
	// SIWCLoginReauthRequired 第一轮换码被拒（invalid_grant）：按文档丢弃该 code，
	// 用**已签发的 client_id** 重新发起一轮授权（pending 已填入新 ClientID）。
	SIWCLoginReauthRequired SIWCLoginStatus = "reauth_required"
	// SIWCLoginDenied 用户在授权页拒绝（`error=access_denied`）——正常结果，不是错误。
	SIWCLoginDenied SIWCLoginStatus = "denied"
)

// SIWCError 上游（令牌端点）失败的结构化载体。
//
// **不含 Body**：上游响应体可能含令牌片段/自由文本，凭据边界（spec §6）禁止它离开
// sdkbridge。适配器只搬 Op / StatusCode / RequestID（排障所需的三个标量）。
type SIWCError struct {
	Op         string // 失败的操作名（SDK 侧固定文案，如 "exchange"）
	StatusCode int    // 上游 HTTP 状态码（0 = 无响应）
	RequestID  string // 上游 request id（排障关联；空 = 未提供）
}

func (e *SIWCError) Error() string {
	if e == nil {
		return "siwc: upstream error"
	}
	return fmt.Sprintf("siwc: upstream error: op=%s status=%d request_id=%s", e.Op, e.StatusCode, e.RequestID)
}

var (
	// ErrSIWCCallbackInvalid 回调 URL 形状非法或 state 不匹配（**先校验后换码**，不消费
	// 上游 code）。映射到 serviceerr.ErrInvalidInput → 400——伪造 state 必须是 400，
	// 不是 502（把客户端错误报成上游故障会掩盖攻击与配置错误）。
	ErrSIWCCallbackInvalid = errors.New("siwc: 回调 URL 非法或 state 不匹配")
	// ErrSIWCScopeMissing 授权缺 `chatgpt.tokens.use.direct`（计划用量未开启）。映射到
	// ErrUpstream → 502，日志提示「计划用量未开启」；这不是我们或上游的故障，但账号
	// 确实无法用于推理面。
	ErrSIWCScopeMissing = errors.New("siwc: 授权未包含 chatgpt.tokens.use.direct")
)
