// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package sdkbridge

import (
	"context"
	"errors"
	"time"

	codexsdk "github.com/is7Qin/codex-sdk"

	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/internal/storeerr"
	"github.com/is7qin/c3api/pkg/logx"
)

// RotationStore 只接受带来源 K 和旧 AT 双围栏的写入。未命中时仓储只窄读 K，
// 区分身份与凭据换代；两种陈旧事件都只在本机采纳，不判死、不广播。
type RotationStore interface {
	WriteOAuthRotationCAS(ctx context.Context, w domain.RotationWrite) error
}

// RotationDeps 由 Codex 在构造时持有。Store 为空不回写；组端口缺一即不广播。
type RotationDeps struct {
	Store RotationStore
	// InvalidateSnapshot 是可选的本地标记；不得在 SDK 单飞内同步重载调度快照。
	InvalidateSnapshot func(accountID int64)
	Log                *logx.Logger
	GroupSource        GroupSource
	Publisher          GroupPublisher
	// ReadPersistedCredential 只供刷新终态裁决，每条目至多一次；nil 保持原判死链。
	ReadPersistedCredential func(ctx context.Context, accountID int64) (*domain.AccountCredential, error)
}

// 回写与组广播各自计时，都是协作式 I/O 预算，不是回调的墙钟上限。
const (
	rotateWritebackTimeout     = 2 * time.Second
	rotateBroadcastTimeout     = time.Second
	rotationVerdictReadTimeout = 3 * time.Second
)

// rotationMaterial 只记最近一次已提交的材料与当时的 CAS 身份围栏。
type rotationMaterial struct {
	accessToken  string
	refreshToken string
	revision     int64
}

// rotationTokens 回写和裁决使用当前材料；首次成功提交前回退到构造时的那一版。
func (e *codexEntry) rotationTokens() (at, rt string) {
	if e == nil {
		return "", ""
	}
	if m := e.rotation.Load(); m != nil {
		return m.accessToken, m.refreshToken
	}
	return e.initialAT, e.sig.oauthRefresh
}

// hasRotationEvidence 仅在表锁内重建 Auth 时调用。普通 OAuth 刷新不返回到期时间，
// 同一 K 的本地提交或有序快照换代才能证明保留的过期时间属于旧 AT。
func (e *codexEntry) hasRotationEvidence(c *domain.AccountCredential, gen uint64) bool {
	if !e.sameOAuth(c) || c.IdentityRevision <= 0 || c.IdentityRevision != e.srcRev.Load() ||
		c.OAuthToken == "" || c.OAuthToken == e.initialAT || c.OAuthExpiresAt == nil || !e.sameExpiry(c) {
		return false
	}
	if m := e.rotation.Load(); m != nil && m.revision == c.IdentityRevision &&
		m.accessToken == c.OAuthToken && m.refreshToken == c.OAuthRefreshToken {
		return true
	}
	return e.credentialGeneration != 0 && gen > e.credentialGeneration && c.CredentialDigest != e.sig.credentialDigest
}

// 条目级陈旧凭据裁决位取值（§N4）。数值本身是契约（atomic.Uint32），常量只给名字。
const (
	// credentialVerdictUnknown 尚未裁决（零值）——下一条刷新终态事件可以单飞消费它。
	credentialVerdictUnknown uint32 = 0
	// credentialVerdictChecking 有且只有一条 goroutine 正在做那次 DB 读。
	credentialVerdictChecking uint32 = 1
	// credentialVerdictSuperseded DB 里的凭据已经换代 ⇒ 本地材料作废，事件丢弃
	// （不判死、不消耗 reported）。
	credentialVerdictSuperseded uint32 = 2
	// credentialVerdictTerminal DB 与本地一致（或裁决不可得，fail-closed）⇒ 走
	// 现有判死链。
	credentialVerdictTerminal uint32 = 3
)

func (a *Codex) markRotation(accountID int64) {
	if mark := a.rotation.InvalidateSnapshot; mark != nil {
		mark(accountID)
	}
}

// rotateWriteback 在 SDK 的刷新单飞中运行。提交后先发布材料和本地标记，
// 再用独立预算通知其它实例；本地组解析与装载由现有去抖器执行。
func (a *Codex) rotateWriteback(e *codexEntry, at, rt string) {
	if a.rotation.Store == nil || e == nil || at == "" || rt == "" || !a.clients.isCurrent(e) {
		return
	}
	// 同一 Auth 可能已获新 K 授权；轮转用条目当前 K，而非某次请求冻结的 K。
	srcRev := e.srcRev.Load()
	writeCtx, cancelWrite := context.WithTimeout(context.Background(), rotateWritebackTimeout)
	// 普通 OAuth 保旧；SIWC 的 WithOnTokenRotatedExpiry 已先写入实际到期时刻。
	expiresAt := e.expiresAt.Load()
	prev, _ := e.rotationTokens()
	err := a.rotation.Store.WriteOAuthRotationCAS(writeCtx, domain.RotationWrite{
		AccountID:                e.accountID,
		ExpectedIdentityRevision: srcRev,
		ExpectedAccessToken:      prev,
		AccessToken:              at,
		RefreshToken:             rt,
		ExpiresAt:                expiresAt,
	})
	cancelWrite() // 释放回写计时器：广播的预算是**独立**的一份
	if err != nil {
		if errors.Is(err, storeerr.ErrStaleIdentityRevision) || errors.Is(err, storeerr.ErrStaleCredential) {
			// 只标记本地快照待重载，不修改材料槽、不广播、不触发 SDK 重试。
			reason := warnReasonRotationSupersededIdentity
			if errors.Is(err, storeerr.ErrStaleCredential) {
				reason = warnReasonRotationSupersededCredential
			}
			warnCredentialFailureDropped(a.rotation.Log, a.warnGate, e.accountID, srcRev, e.failureEpoch.Load(), reason)
			a.markRotation(e.accountID)
			return
		}
		// 运维信号即时留痕（重试至多 3 次各记一条——DB 故障持续期的
		// 真实告警；fatal 上报后账号摘除，告警自停）
		a.rotation.Log.Warn("codex rotation writeback failed", logx.Int64("account_id", e.accountID), logx.Error(err))
		// 契约：回调失败 → panic → SDK recover → pending 重试 → 达阈值
		// CallbackDeliveryError fatal（令牌无法持久化 = 账号失效信号）
		panic(err)
	}
	// 用 CAS 实际提交的 K，而非提交返回后可能已被抬升的条目 K。
	e.rotation.Store(&rotationMaterial{accessToken: at, refreshToken: rt, revision: srcRev})
	a.markRotation(e.accountID)

	// 查询和发布共享完整的 1s 预算。通知失败不回滚已经提交的轮转。
	ctx, cancel := context.WithTimeout(context.Background(), rotateBroadcastTimeout)
	defer cancel()
	if err := publishAccountGroups(ctx, ctx, a.rotation.GroupSource, a.rotation.Publisher, e.accountID); err != nil {
		a.rotation.Log.Warn("codex rotation group lookup failed", logx.Int64("account_id", e.accountID), logx.Error(err))
	}
}

// decideCredentialVerdict 只裁决刷新/鉴权终态。返回 true 表示已换代或其它
// 回调已接管，调用方不应上报。读不到持久凭据时按终止处理（fail-closed）。
func (a *Codex) decideCredentialVerdict(e *codexEntry, fatal error) bool {
	if a.rotation.ReadPersistedCredential == nil || e == nil || fatal == nil {
		return false // 未装配/无对象：旧行为（不裁决、不丢事件）
	}
	if !isRefreshTerminal(fatal) {
		return false // 只裁决刷新/鉴权终态类；其它 fatal 不触碰裁决位
	}
	if !e.rotationVerdict.CompareAndSwap(credentialVerdictUnknown, credentialVerdictChecking) {
		// 见到 1/2/3：本事件没有新信息（判过终止 / 已知换代 / 别人正在判）。
		return true
	}
	settled := false
	defer func() {
		if !settled { // 兜底：任何提前返回都不得把条目留在 state=1（fail-open）
			e.rotationVerdict.Store(credentialVerdictTerminal)
		}
	}()
	ctx, cancel := context.WithTimeout(context.Background(), rotationVerdictReadTimeout)
	defer cancel()
	cred, err := a.rotation.ReadPersistedCredential(ctx, e.accountID)
	if err != nil || cred == nil {
		// 读失败/缺失 ⇒ fail-closed：置 3 继续走判死链，但留一条限频 Warn 让
		// "这次裁决不可得"在日志里可见（否则运维无法区分"DB 说没换代"与"没读到 DB"）。
		settled = true
		e.rotationVerdict.Store(credentialVerdictTerminal)
		warnCredentialFailureDropped(a.rotation.Log, a.warnGate, e.accountID,
			e.srcRev.Load(), e.failureEpoch.Load(), warnReasonVerdictUnavailable)
		return false
	}
	at, rt := e.rotationTokens()
	if cred.IdentityRevision != e.srcRev.Load() || cred.OAuthToken != at || cred.OAuthRefreshToken != rt {
		// DB 已经换代：本地这份材料（及其 Auth）作废。**不判死、不消耗 reported**。
		settled = true
		e.rotationVerdict.Store(credentialVerdictSuperseded)
		a.clients.evictIfCurrent(e)
		a.markRotation(e.accountID)
		warnCredentialFailureDropped(a.rotation.Log, a.warnGate, e.accountID,
			e.srcRev.Load(), e.failureEpoch.Load(), warnReasonCredentialSuperseded)
		return true
	}
	settled = true
	e.rotationVerdict.Store(credentialVerdictTerminal)
	return false
}

// isRefreshTerminal 判定一条 fatal 是否属于"刷新/鉴权终态"——只有这两类才值得做
// 陈旧凭据裁决（§N4）：它们既可能是真终止，也可能是"同一 RT 被别的实例抢先轮转"
// 的假象。判据是 SDK 的**类型**（`*RefreshOAuthError` / `*AuthPermanentlyRevokedError`），
// 不解析任何码字符串（码表/形状判据在 SDK）。
func isRefreshTerminal(fatal error) bool {
	if fatal == nil {
		return false
	}
	var refresh *codexsdk.RefreshOAuthError
	if errors.As(fatal, &refresh) && refresh != nil {
		return true
	}
	var revoked *codexsdk.AuthPermanentlyRevokedError
	return errors.As(fatal, &revoked) && revoked != nil
}
