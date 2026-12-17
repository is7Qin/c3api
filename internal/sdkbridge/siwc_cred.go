// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package sdkbridge

import (
	"time"

	codexsdk "github.com/is7Qin/codex-sdk"

	"github.com/is7qin/c3api/internal/domain"
)

// —— SIWC（Sign in with ChatGPT）数据面鉴权 ——
//
// 本文件是 **domain 投影 → SDK 材料** 的唯一映射点（`AccountCredential` →
// `codexsdk.SIWCCredential`）与 SIWC 的 Auth 装配点。协议（refresh form / issued
// client_id / resource+scope 校验 / 轮转 / 单飞 / 判死分类）全在 codex-sdk，网关只做
// 三件事：
//
//	WithOnTokenRotated        → 唯一 rotateWriteback 入口（account_ext 部分更新）
//	WithOnTokenRotatedExpiry  → 只把**真实**到期时刻存进条目槽（不触发回写）
//	WithOnAuthFatal           → 判死上报（双源去重，与 codex 共用同一回调）
//
// 三者的分工是刻意的：expiry 与回写拆开，是因为 SDK 在**有** expires_in 时先调
// expiry、再调 rotated（同一个失败计数、同一次投递），rotateWriteback 只需读条目槽
// 就能同时覆盖两条路径；把 expiry 混进 rotated 会造出"只有 SIWC 会清空
// codex_oauth_expires_at"的假想分支。

// siwcSDKCredential 把 domain 投影映射成 SDK 落库材料（**唯一**映射点）。
//
// 字段分区（spec §4.2/§4.3，不许两边都当真值）：
//   - at / rt / expires_at 的运行时真值 = oauth 三列（`AccountCredential.OAuth*`）；
//   - 子树字段（client_id / device_id / scope / redirect_uri / id_token / subject /
//     earliest_refresh_at）来自 `codex_identity.siwc`；
//   - 子树里的 at/rt/expires_at 只在**列缺失**时兜底（登录当次的一次性材料）。
//
// 缺 refresh_token 或整棵子树 ⇒ `errCredentialIncomplete`（既有哨兵）：SIWC 没有
// "无凭据也能跑"的降级形态，构造期就失败由 clientFor 在锁外上报。
func siwcSDKCredential(cred *domain.AccountCredential) (codexsdk.SIWCCredential, error) {
	if cred == nil || cred.SIWC == nil {
		return codexsdk.SIWCCredential{}, errCredentialIncomplete
	}
	if cred.OAuthRefreshToken == "" {
		return codexsdk.SIWCCredential{}, errCredentialIncomplete
	}
	sub := cred.SIWC
	out := codexsdk.SIWCCredential{
		ClientID:          sub.ClientID,
		DeviceID:          sub.DeviceID,
		Scope:             sub.Scope,
		RedirectURI:       sub.RedirectURI,
		IDToken:           sub.IDToken,
		Subject:           sub.Subject,
		Email:             sub.Email,
		EarliestRefreshAt: sub.EarliestRefreshAt,
		AccessToken:       cred.OAuthToken,
		RefreshToken:      cred.OAuthRefreshToken,
	}
	// expires_at：列优先（数据面判据），子树值只兜底。nil 列 = 过期时刻未知
	// （401 自愈），此时若子树也没记就保持零值——SDK 只在非零时才预置 at 缓存。
	if cred.OAuthExpiresAt != nil {
		out.ExpiresAt = *cred.OAuthExpiresAt
	} else {
		out.ExpiresAt = sub.ExpiresAt
	}
	return out, nil
}

// buildSIWCAuth 构造 SIWC 的 SDK Auth（buildAuth 的 TypeSIWC 分支）。
//
// 平台面由 Auth 自身决定（SDK 的 upstreamProfile），网关不传 URL/头：SIWC 的请求打
// `https://api.openai.com/v1/responses`，不发任何 codex 伪装头，也不发
// `Chatgpt-Account-Id`（`WithOAuthAccountID` 对 SIWC 无意义，这里**不**传）。
//
// **expiry 槽**：构造期先以 `cred.OAuthExpiresAt` 初始化条目槽，expiry 回调再在每次
// 轮转时覆盖它。槽是 `atomic.Pointer[time.Time]`（见 codexEntry），因此
// rotateWriteback 与 SDK 回调并发安全；**绝不**在回写时传 nil 去清列——
// `WriteOAuthRotationCAS` 的 nil 语义是 `ClearCodexOauthExpiresAt()`，而探测面把本地
// 过期列当唯一过期判据，清列等于让账号立刻被判定过期。
func (a *Codex) buildSIWCAuth(cred *domain.AccountCredential, e *codexEntry) (codexsdk.Auth, error) {
	// 构造期初始化槽（必须在可能失败的映射之前：账号级凭据的旧过期时刻是"回写保旧"
	// 的基线，即使本次构造失败也不该被清成 nil）。
	e.expiresAt.Store(cred.OAuthExpiresAt)
	// 首帧守卫：**唯一开关点**（作用域硬约束：只对 siwc 打开）。置位时机是条目
	// 定型（本函数由 buildAuth 的 TypeSIWC 分支独占调用），消费点是
	// `clientOnEgress` 的客户端构造闭包——决策与生效各只有一处，别处不得再有
	// "按凭据类型开守卫"的判断。
	//
	// 为什么 siwc 需要它：平台面在"上游 200 之后、任何内容帧之前"直接发
	// `event: error` / `response.failed` 就断流（实测形状）。守卫在 SDK 读阶段把
	// 失败声明折成 typed error（配额族 ⇒ 带 `Code` 的 `*HTTPError{429}`，判死码走
	// 同一判死入口），拉回**未提交出口**，于是 429/判死与 HTTP 体、WS 升级体、
	// 错误事件帧**同裁决**。
	// 与 main 的 pre-delivery hold 的关系：`codexDirectStreamPlan` 的 `holdPrelude`
	// 会让 `event: error`（已知配额码）在无守卫车道也落未提交 429/换号（同客户端
	// 结论）；但 `response.failed` 载荷不在 `sserelay` 的失败载荷判据里（只认
	// `event: error` / 顶层 `type:error` / 顶层 `error` 对象），无守卫时它只作为流内
	// 终态帧释放前导帧并交付（200 已交付、不换号）——这正是守卫作用域可观察差异的
	// 形状（`TestSIWCFirstFrameGuardWiring` 的 `response.failed` 一对照子用例）。
	e.firstFrameGuard = true
	sdkCred, err := siwcSDKCredential(cred)
	if err != nil {
		return nil, err
	}
	opts := []codexsdk.OAuthOption{
		// 判死：与 codex 同一条回调（双源去重、来源 K = 条目当前 K）。
		codexsdk.WithOnAuthFatal(func(fatal error) {
			a.reportCredentialEvent(e, e.srcRev.Load(), e.failureEpoch.Load(), fatal)
		}),
		// expiry：只写条目槽（上游未下发 expires_in 时 SDK 根本不调用本回调，因此
		// 槽不会被零值覆盖）。
		codexsdk.WithOnTokenRotatedExpiry(func(at, rt string, expiresAt time.Time) {
			e.storeRotatedExpiry(expiresAt)
		}),
		// 回写：唯一入口，读槽（构造期旧值或最近一次 expiry）。
		codexsdk.WithOnTokenRotated(func(at, rt string) { a.rotateWriteback(e, at, rt) }),
	}
	return codexsdk.SIWCWithRotation(sdkCred, opts...), nil
}

// storeRotatedExpiry 把一次轮转的真实到期时刻写进条目槽。
//
// 零值 = 上游未提供（SDK 契约：此时 expiry 回调不被调用；本判断是第二条防线）：
// 既不覆盖已有槽，也不清空落库列。槽里的指针指向本次调用的入参副本，调用方（SDK）
// 的回调参数是每次投递独立的值，因此不存在共享可变状态。
func (e *codexEntry) storeRotatedExpiry(expiresAt time.Time) {
	if expiresAt.IsZero() {
		return
	}
	v := expiresAt
	e.expiresAt.Store(&v)
}
