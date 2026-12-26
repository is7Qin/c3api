// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package domain

import (
	"encoding/json"
	"time"

	"github.com/is7qin/c3api/internal/credential"
)

// AccountCredential 网关侧凭据传递形态（SDK 接入契约，§4）：每次调用必传
// （调度器按请求选账号）。从 AccountExt 派生（CredentialFromExt）——codex-oauth
// → OAuthToken/OAuthRefreshToken/OAuthExpiresAt；codex-pat → PATKey。适配层
// （此后）把 cred 转成 SDK Auth 账号级缓存键：同账号复用、失效剔除。Codex
// 数据面 URL 归 SDK 官方默认所有，网关不再派生或传递 BaseURL。
type AccountCredential struct {
	AccountID         int64
	CredentialType    credential.Type
	OAuthToken        string
	OAuthRefreshToken string
	OAuthExpiresAt    *time.Time
	PATKey            string
	// CodexAccountID 上游账号/空间标识（ChatGPT-Account-ID 头——SDK 内部注入面；
	// 空 = 不发头，向后兼容）。落库点定值（导入行/单账号保存派生），热路径只读。
	CodexAccountID string
	// InstallationID 账号安装级稳定标识（codex_identity.installation_id 的投影）。
	// 它属于会话身份，不参与凭据 owner（sdkbridge.CredOwner）或重建签名（credKey）。
	InstallationID string
	// BPSProfile is an opaque, cloned profile JSON projection; BPS does not use
	// Codex installation identity semantics. Its canonical digest remains an
	// internal routing/cache discriminator rather than a public credential field.
	BPSProfile json.RawMessage
	// BPSAuthEpoch 只用于 BPS 持久凭据的 Owner 版本（0 沿用 K），不替代 K/E 围栏。
	BPSAuthEpoch int64 `json:"-"`
	// SIWC 是 SIWC 登录材料（`codex_identity.siwc` 子树的解码结果）。
	//
	// **分区（不许两边都当真值）**：at / rt / expires_at 的运行时真值在
	// OAuthToken/OAuthRefreshToken/OAuthExpiresAt（oauth 三列，§4.2 持久化面）；
	// SIWC 子树里的同名字段只是「本次授权尝试」的登录材料，重登整体替换。sdkbridge
	// 构造 SDK 材料时按此口径合并（siwc_cred.go 是唯一映射点）。
	// nil = 该账号没有 SIWC 登录材料（投影缺失）⇒ sdkbridge 报凭据不完整。
	SIWC *SIWCCredential
	// IdentityRevision **来源身份代际 K**（account.identity_revision 的投影，与上面
	// 各列**同一次快照读**）。凭据事件（判死/构造失败/轮转回写）必须带着"产生它的
	// 那一版身份"走到持久化围栏：K 只由管理面身份类写入推进（SDK 自刷新不动），
	// 所以"来源 K = 当前 K"才是"这份判决仍然生效"的判据。
	//
	// 0 = 来源未知（装配缺陷）：拿不到来源版本的事件不得退化去读"当前"——那正是
	// "旧凭据的判决禁用新凭据"的来源。消费方（sdkbridge）对 0 拒绝账号级动作。
	IdentityRevision int64
	// FailureEpoch **来源判决代际 E**（account.failure_epoch 的投影），与 IdentityRevision
	// **同一次快照读**。凭据事件必须与 K 一起带上它：失效链以 (K, E) 围栏，E 缺失会让
	// guard 恒假（该失效的账号永远失效不了）。0 = 来源未知（无快照调用面），消费方拒绝。
	FailureEpoch int64
	// CredentialDigest 是**派生**字段（不落库、不序列化）：调度器在认领租借时随凭据快照
	// **冻结**的 OAuth 载荷摘要（`scheduler.payloadDigest`：AT/RT/expires 三元组的
	// SHA-256）。它回答的问题只有一个——"这份凭据材料还是不是同一版"——因此被
	// sdkbridge 的 credSig 吸收（`credKey.credentialDigest`）：
	//
	//   - 新快照的 AT 换代（哪怕 RT 不变）⇒ 摘要变 ⇒ 重建 codexEntry；
	//   - 零值 = 未知（如同步额度快照），本身不证明换代。
	CredentialDigest [32]byte `json:"-"`
	// CredentialGeneration 是预留时与摘要同源的静态视图代际，非缓存键。
	// 仅在同实例、同一正 K 内有序；代际或摘要为零均无序。二者都不得落库或写日志。
	CredentialGeneration uint64 `json:"-"`
	// ResourceGeneration 是预留所用静态根对应的资源批次，仅用于传输缓存。
	// 无租约或未装配资源表时为零；不参与凭据版本比较，不落库、不写日志。
	ResourceGeneration uint64 `json:"-"`
}

// RotationWrite 是一次 OAuth 轮转回写（SDK 自刷新成功后落库）的**值对象**。
//
// 为什么要值对象而不是六个位置参数：CAS 的两个期望值（身份代际 K、旧 AT）与三个
// 新值在同一次写入里缺一不可，位置参数让"少传一个期望值"在调用点读不出来，也让
// 新旧 AT 相邻的两个 string 容易被调换（编译器不会说话）。
//
// 语义（与仓储实现的谓词逐字对应）：
//   - 谓词 = `account_id = AccountID AND identity_revision = ExpectedIdentityRevision
//     AND COALESCE(codex_oauth_token,”) = ExpectedAccessToken`（ExpectedAccessToken
//     为空串时谓词退化为"AT 为空或 NULL"，即 legacy 行也算命中）；落库面只有
//     `AccountExtRepo.WriteOAuthRotationCAS` 这一个入口，**没有**不带旧 AT 谓词的
//     变体可以给它喂空期望值以外的语义；
//   - 命中 0 行 ⇒ 仓储侧**窄读**（只取 `identity_revision`，不 JOIN 模板行）
//     区分 `ErrStaleIdentityRevision`（K 已被管理面推进）与
//     `storeerr.ErrStaleCredential`（同身份 AT 已被别的实例轮转）——两者都是**陈旧
//     事件**，调用方丢弃即可，不得禁用账号；
//   - `ExpiresAt == nil` ⇒ 写 NULL（"未知过期"），不得发明新值。
type RotationWrite struct {
	AccountID                int64
	ExpectedIdentityRevision int64
	// ExpectedAccessToken 是**产生这次轮转的**那一版 AT（CAS 谓词）。它不参与身份
	// 语义，只判"这一版凭据是不是已经被别人换掉了"。
	ExpectedAccessToken string
	AccessToken         string
	RefreshToken        string
	ExpiresAt           *time.Time
}

// CredentialFromExt 从账号扩展行派生每次调用必传的凭据（投影语义：按类型取
// 对应凭据列组——codex-oauth/bps/siwc → codex_oauth_* 列组、codex-pat →
// codex_pat_key；SIWC 另外解码 `codex_identity.siwc` 子树；nil 列 → 空值；不报错
// ——调用方按类型分流，非本类型的列不触达）。nil ext → 全零值。
//
// **SIWC 缺这一支的后果不是空值而是不可用**：sdkbridge 的 buildAuth 拿不到
// SIWC 材料会报「凭据不完整」，账号在数据面恒定失败（A11b 的反例断言）。
func CredentialFromExt(e *AccountExt) AccountCredential {
	if e == nil {
		return AccountCredential{}
	}
	c := AccountCredential{AccountID: e.AccountID, CredentialType: e.CredentialType}
	// ChatGPT account id is shared by Codex/BPS OAuth, but installation
	// identity remains Codex-only.
	if e.CredentialType.IsResponsesProvider() {
		if e.CodexAccountID != nil {
			c.CodexAccountID = *e.CodexAccountID
		}
		if e.CredentialType.IsCodex() && e.CodexIdentity != nil {
			c.InstallationID = e.CodexIdentity.InstallationID
		}
	}
	switch e.CredentialType {
	case credential.TypeSIWC:
		// oauth 三列 + siwc 子树（§4.3 的投影唯一入口）。子树为空 ⇒ SIWC 为 nil，
		// 由消费方按「凭据不完整」处理；这里不报错（投影是纯函数，不返回 error）。
		if e.CodexOAuthToken != nil {
			c.OAuthToken = *e.CodexOAuthToken
		}
		if e.CodexOAuthRefreshToken != nil {
			c.OAuthRefreshToken = *e.CodexOAuthRefreshToken
		}
		c.OAuthExpiresAt = e.CodexOAuthExpiresAt
		if len(e.SIWCProfile) > 0 {
			cred := &SIWCCredential{}
			if err := json.Unmarshal(e.SIWCProfile, cred); err == nil {
				c.SIWC = cred
			}
		}
	case credential.TypeCodexOAuth, credential.TypeBPS:
		if e.CodexOAuthToken != nil {
			c.OAuthToken = *e.CodexOAuthToken
		}
		if e.CodexOAuthRefreshToken != nil {
			c.OAuthRefreshToken = *e.CodexOAuthRefreshToken
		}
		c.OAuthExpiresAt = e.CodexOAuthExpiresAt
		if e.CredentialType.IsBPS() {
			c.BPSProfile = append(json.RawMessage(nil), e.BPSProfile...)
			c.BPSAuthEpoch = e.BPSAuthEpoch
		}
	case credential.TypeCodexPAT:
		if e.CodexPATKey != nil {
			c.PATKey = *e.CodexPATKey
		}
	}
	return c
}
