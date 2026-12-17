// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

// Package sdkbridge 是 SDK 适配层与网关之间的契约面（零 SDK 依赖——SDK
// 调用从此后）：统一失效回调 + 失效处理链装配（写失效字段 / 调度摘除 /
// 审计）、网关侧信封错误与凭据传递形态（AccountCredential 派生在
// internal/domain）。
package sdkbridge

import (
	"context"
	"errors"
	"fmt"
	"time"

	codexsdk "github.com/is7Qin/codex-sdk"

	"github.com/is7qin/c3api/internal/credential"
	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/internal/identityfence"
	"github.com/is7qin/c3api/internal/storeerr"
	"github.com/is7qin/c3api/pkg/logx"
)

// FailureHandler 账号失效上报的唯一入口——**凭据版本事件**（凭据永久失效/上游封禁/
// 判死 => 账号从调度摘除）。适配层把 SDK 内部判死（OnAuthFatal / errors.As
// fatal 四类——RefreshOAuthError / AuthPermanentlyRevokedError /
// AccountDisabledError / CallbackDeliveryError；RefreshError 可重试，有意排除）
// 翻译成一次统一回调；网关侧只处理这一个入口。
//
// **来源版本约束（§3.3b-2，强制而非建议）**：事件必须携带 `SourceRevision`（产生
// 它的那版凭据的 K）。失效链以它作 expectedRevision 去 CAS，**不读当前 K 覆盖它**；
// 旧请求的错误不得禁用用新凭据的账号，也不得提前摘除新身份的内存状态。
//
// 语义：
//   - 账号级终止（凭据永久失效/上游封禁/判死）才上报；**可重试类（RefreshError
//     等）不上报**（网关按既有 failover 分类处理）
//   - **信封类错误不上报**（透传协议——网关 statusOf/upstreamErrMsg 零改动复用）
//   - 双源去重：rotationAuth 路径同一 fatal 既触发 OnAuthFatal 又随返回错误
//     errors.As 命中——**以回调为准去重、单次上报**（结构或语义级去重，
//     适配层实现；本契约只定义回调形态）
type FailureHandler func(CredentialFailure)

// CredentialFailure 一次**凭据版本事件**：来源账号 + 产生事件的那一版身份代际 K +
// 原因。回调形态用结构体而不是三个参数，是为了让"来源版本"在类型上不可省略——
// 它曾经因为能以"从 accountID 再读一次"补上而被默默省略（§3.3b-2 的成因）。
type CredentialFailure struct {
	AccountID int64
	// SourceRevision 事件来源凭据的身份代际 K（Prepare/构造时冻结的那一版）。
	// 0 = 来源未知（无 Selection 调用面，如管理面额度快照）：失效链拒绝账号级动作
	// （ErrMissingExpectedRevision），**绝不**退化成"读当前 K"。
	SourceRevision int64
	// SourceFailureEpoch 事件来源的**判决代际 E**（account.failure_epoch），与
	// SourceRevision **同源冻结**：产生这条事件的那一版快照（Prepared 句柄 / 凭据
	// 快照 / 条目）读到的 E。失效链以它作 FailAccountCAS 的 E guard，绝不现读——
	// 现读会让"同一事件的 E"随到达时刻漂移，围栏等于没有。
	//
	// 0 = 来源未知（装配缺陷）：失效链 fail-closed 拒绝（ErrMissingExpectedRevision），
	// 不退化成"读当前 E"（那会放行被 recover 作废的旧判决）。
	SourceFailureEpoch int64
	Cause              error
}

// FailureStore 失效字段落库面（repository.AccountRepo 满足；接口化供测试注入
// 与装配侧解耦）。
type FailureStore interface {
	// SetAccountFailed 幂等写 failed_at + last_error（失效原因文本，复用既有
	// last_error——两原因字段并存会漂移；失效后账号摘除
	// 不再被调度，普通失败写点不会覆盖失效原因，复用安全）：failed_at 已置
	//（首次上报）→ 不覆盖（保持首次失效时刻与原因；重复上报不重复写）。
	SetAccountFailed(ctx context.Context, accountID int64, failedAt time.Time, reason string) error
}

type casStore interface {
	FailAccountCAS(ctx context.Context, id int64, expectedRevision, expectedFailureEpoch int64, source string, failedAt time.Time, reason string) error
	GetAccount(ctx context.Context, id int64) (*domain.Account, error)
}

// casStoreTemplate 可选能力：按 id 取账号并**预载模板**。失效判决的候选指纹与
// 凭据判别符都读模板（凭据类型 + 生效 origin），而部分实现的 GetAccount 只取
// 账号行（repository.AccountRepo 即如此）⇒ 缺本能力时判决无法成形。实现方若不
// 预载模板，必须实现本接口，否则失效链在围栏路径上无法工作。
type casStoreTemplate interface {
	GetAccountWithTemplate(ctx context.Context, id int64) (*domain.Account, error)
}

// ensureTemplate 补齐判决所需的模板：已预载则原样返回；否则经可选能力重取。
// 无法补齐时返回原值——后续按"缺凭据判别符"拒绝，不静默放过。
func ensureTemplate(ctx context.Context, cs casStore, acct *domain.Account, accountID int64) (*domain.Account, error) {
	if acct == nil || acct.Template != nil {
		return acct, nil
	}
	withTpl, ok := cs.(casStoreTemplate)
	if !ok {
		return acct, nil
	}
	return withTpl.GetAccountWithTemplate(ctx, accountID)
}

type Latcher interface {
	TryAcquire(accountID int64, fingerprint string, identityRevision int64) bool
	Clear(accountID int64)
	IsLatched(accountID int64, fingerprint string, identityRevision int64) bool
}

// GroupSource 和 GroupPublisher 是轮转与失效共用的组级 NOTIFY 端口。
type GroupSource interface {
	GetAccountGroups(ctx context.Context, accountID int64) ([]int64, error)
}

type GroupPublisher interface {
	PublishGroups(ctx context.Context, gids []int64)
}

// 查询失败交回各自的调用方记录；发布本身由 notify.Publisher 记录错误。
func publishAccountGroups(lookupCtx, publishCtx context.Context, source GroupSource, publisher GroupPublisher, accountID int64) error {
	if source == nil || publisher == nil {
		return nil
	}
	gids, err := source.GetAccountGroups(lookupCtx, accountID)
	if err == nil && len(gids) > 0 {
		publisher.PublishGroups(publishCtx, gids)
	}
	return err
}

// AccountFailer 调度摘除面（*scheduler.Scheduler 满足；接口化供测试注入）。
type AccountFailer interface {
	// FailAccount 快照置 StatusDisabled（运行时摘除）。持久化事实 = failed_at
	//（同链 DB 步落库；重启快照重载经 failed_at 仍摘除——恢复唯一入口
	// /recover fenced 端点）。
	FailAccount(accountID int64)
}

// AccountInvalidator 陈旧失效判决返回前同步重载所属组；区别于轮转回调的异步标记。
type AccountInvalidator interface {
	InvalidateAccount(accountID int64)
}

// FailureDeps 失效处理链依赖（main 装配：repository.Accounts + scheduler）。
type FailureDeps struct {
	Store  FailureStore
	Failer AccountFailer
	// Log 处理错误日志（同一失败只记一条——记在回调侧
	// NewFailureHandler，HandleFailure 不重复记）；nil = no-op。
	Log *logx.Logger
	// Invalidator 陈旧判决的收敛动作：K 已推进（或 CAS 命中 0 行）时失效调度快照，
	// 让下一轮选号看见库里真正的 (K, E) 而不是陈旧视图。nil = 旧行为（只返回错误）。
	Invalidator AccountInvalidator
	// WarnGate 丢弃类 Warn（B3）的限频门；**nil = 空门**（Allow 恒 true、不节流）
	// ——既有无门夹具与 BPS 失效链都走这个语义，不会 panic。
	WarnGate  *WarnGate
	Latch     Latcher
	Publisher GroupPublisher
}

// 主链与重试的 CAS 均已提交；组查询是可选能力，失败只告警、不重试判决。
func (d FailureDeps) publishGroups(lookupCtx, publishCtx context.Context, accountID int64) {
	source, _ := d.Store.(GroupSource)
	if err := publishAccountGroups(lookupCtx, publishCtx, source, d.Publisher, accountID); err != nil {
		d.Log.Warn("account groups lookup failed", logx.Int64("account_id", accountID), logx.Error(err))
	}
}

// invalidateSnapshot 陈旧判决的收敛动作（B1）：把账号从调度快照里失效，使 K 与
// 请求级 E 收敛到库里的真值。nil 装配 = 旧行为（只把错误上抛）。
//
// 刻意**不重试**当前判决：判决本身没变，只是它属于旧身份/旧判决环境——
// 失效快照换来的是"下一次请求按新代际重新得出结论"，不是把旧结论再投一次。
func (d FailureDeps) invalidateSnapshot(accountID int64) {
	if d.Invalidator != nil {
		d.Invalidator.InvalidateAccount(accountID)
	}
}

// HandleFailure 网关侧失效处理链（§3——统一回调装配；适配层在
// FailureHandler 回调中调用；冷面——失败上报低频）：
//
//  1. **围栏校验**：事件的 `SourceRevision`（来源 K）必须仍等于存储里的当前 K；
//     读当前账号只用于这一步校验与"是否已失效"的判定，**不得覆盖来源 K**。
//     被拒（K 不等，或 CAS 命中 0 行）时先做**收敛动作**——
//     `FailureDeps.Invalidator.InvalidateAccount`（可选，nil = 旧行为）失效调度器
//     快照，让下一轮选号看见库里的真值——再返回 `ErrStaleFailureRevision`；
//     **不重试当前判决**（判决本身没变，只是它已不属于当前代际）。
//  2. DB 写 failed_at + last_error（失效原因文本，复用既有 last_error——用户
//     裁决 2026-08-13：两原因字段并存会漂移；幂等：重复上报不重复写，首次
//     失效时刻保持），**以来源 (K, E) 作 CAS guard**——E 是判决代际，recover 会
//     推进它 ⇒ recover 之后到达的旧事件必然被拒
//  3. **CAS 成功之后**才做内存/锁存动作：Latch.TryAcquire（事件登记）→
//     Failer.FailAccount（快照置 StatusDisabled）。顺序不可颠倒：CAS 被拒（K 已
//     推进 = 身份已授权变更 / E 已推进 = 判决环境已换）时不得先摘掉内存状态，否则
//     旧判决要靠下一轮 reload 才自愈
//  4. 调度器状态置 StatusDisabled（快照运行时摘除）——持久化事实 = failed_at
//     （第 2 步/CAS 步落库；重启快照重载经 failed_at 仍摘除）；复用既有选号
//     disabled 过滤器与 MarkResult 防复活守卫（置位后在途请求结果短路）
//  5. 失败请求自身不在此链——由 proxy 既有分类路径处理（fatal → 连接级
//     MarkResult 分流，failover 不重试同一账号；forward.go 语义，不改动）
//
// 来源版本未知（SourceRevision <= 0）⇒ 一律拒绝账号级动作
// （ErrMissingExpectedRevision）：没有来源版本就没有可施加的账号级事实。
//
// 非 CAS 存储（未装配围栏能力的简化实现）：保持 fail-closed——写失败字段 +
// 内存摘除，无围栏可用（该形态下不存在"来源 K"的判据）。
//
// 本函数不记**处理错误**日志——处理错误统一由回调侧（NewFailureHandler）记一条
// （评审：同一失败不得双条 Warn）。它只记**判决被丢弃**的限频 Warn
// （`warnCredentialFailureDropped`，B3）：那一条不是"处理失败"，而是"判决没落地"
// （已失效早退 / 非 responses provider 凭据），两种事实不得混为一谈。
var (
	ErrMissingCredentialDiscriminator = errors.New("sdkbridge: missing credential discriminator")
	// 三枚身份围栏哨兵是 internal/identityfence canonical 的**变量别名**：同一 error 值，
	// 不是本包另造的独立 error 值，也不是 wrap。跨包 errors.Is 由此成立——scheduler /
	// rulepersist 侧拿到的那一枚与本包判到的就是同一个值。要改判据/文案就改
	// identityfence，不要在这里重建（重建会让跨包判等静默 false，正是 P3c 要消的那条）。
	ErrMissingCandidateFingerprint  = identityfence.ErrMissingCandidateFingerprint
	ErrCandidateFingerprintMismatch = identityfence.ErrCandidateFingerprintMismatch
	ErrMissingExpectedRevision      = identityfence.ErrMissingExpectedRevision
	ErrStaleFailureRevision         = errors.New("sdkbridge: stale failure revision")
)

func credentialTypeOf(acct *domain.Account) (credential.Type, bool) {
	if acct == nil || acct.Template == nil {
		return "", false
	}
	if acct.Template.CredentialType == "" {
		return "", false
	}
	return acct.Template.CredentialType, true
}

func canonicalFingerprint(acct *domain.Account) (string, error) {
	if acct == nil || acct.Template == nil {
		return "", fmt.Errorf("%w: missing account or template", ErrMissingCandidateFingerprint)
	}
	if _, ok := credentialTypeOf(acct); !ok {
		return "", ErrMissingCredentialDiscriminator
	}
	fp, err := domain.AccountCandidateFingerprint(acct)
	if err != nil {
		return "", fmt.Errorf("%w: %v", ErrMissingCandidateFingerprint, err)
	}
	return domain.CandidateFPHex(fp), nil
}

func HandleFailure(ctx context.Context, deps FailureDeps, event CredentialFailure) error {
	if event.Cause == nil {
		return nil // 防御：无错误不上报
	}
	accountID := event.AccountID
	reason := domain.TruncateErrMsg(event.Cause.Error())
	source := failureSourceOf(event.Cause)
	// 来源版本 fail-closed：没有 K 或没有 E 就没有可施加的账号级事实。E 缺失会让
	// CAS 的 E guard 恒假——该失效的账号永远失效不了（比误判更危险），故与 K 同级
	// 在最前面拒绝，不留到 CAS 层去发现。
	if event.SourceRevision <= 0 || event.SourceFailureEpoch <= 0 {
		return ErrMissingExpectedRevision
	}
	// Unified path with latch+revision+NOTIFY when store supports CAS and latch present.
	if deps.Latch != nil {
		if cs, ok := deps.Store.(casStore); ok {
			acct, err := cs.GetAccount(ctx, accountID)
			if err != nil {
				return err
			}
			// **性能短路，不是新鲜度围栏**：已失效就不再获取模板/指纹/上报。失效是
			// 终态（恢复唯一入口 /recover）；重复上报（如失效账号的在途请求又收到
			// token revoked）不得再推进生命周期代际。跳过 FailAccount/组发布是安全的：
			// 首次失效的胜者已执行两者（本分支正常只在竞态下被重复上报命中）；多实例
			// 下对端经 NOTIFY/周期兜底收敛。
			//
			// 竞态场景里 failed_at 恰为 nil（recover 刚清空），本早退不命中——唯一的
			// 新鲜度围栏在 FailAccountCAS 的 (K, E, failed_at IS NULL)。两处轴不同，
			// 不得以为这条早退挡住了「recover 之后到达的旧事件」。
			if acct != nil && acct.FailedAt != nil {
				warnCredentialFailureDropped(deps.Log, deps.WarnGate, accountID,
					event.SourceRevision, event.SourceFailureEpoch, warnReasonAlreadyFailed)
				return nil
			}
			acct, err = ensureTemplate(ctx, cs, acct, accountID)
			if err != nil {
				return err
			}
			ct, ok := credentialTypeOf(acct)
			if !ok {
				return ErrMissingCredentialDiscriminator
			}
			if !ct.IsResponsesProvider() {
				warnCredentialFailureDropped(deps.Log, deps.WarnGate, accountID,
					event.SourceRevision, event.SourceFailureEpoch, warnReasonNotResponsesProvider)
				return nil
			}
			fp, ferr := canonicalFingerprint(acct)
			if ferr != nil {
				return ferr
			}
			// 围栏维度是 K（身份代际）**与 E（判决代际）**，且两个期望值**只能来自
			// 事件**：SDK 上报的失效只在"产生它的那一版身份与判决环境仍是当前那一版"
			// 时成立。此处读到的 acct 只用于校验——用它覆盖来源 K/E 会把"管理面已换
			// 凭据、旧条目还没重建"或"recover 刚作废全部旧判决"这两段窗口的旧判决
			// 放行（C-M1 与本单 bug 的共同成因）。
			expectedRev := event.SourceRevision
			expectedEpoch := event.SourceFailureEpoch
			if acct != nil && acct.IdentityRevision != expectedRev {
				// 陈旧 K：这条判决属于旧身份。先失效调度快照（下一轮选号按库里真值
				// 重载），再上抛——**不重试、不写库**：判决没变，变的只是它属于哪一代。
				deps.invalidateSnapshot(accountID)
				return fmt.Errorf("%w: account_id=%d source=%d current=%d",
					ErrStaleFailureRevision, accountID, expectedRev, acct.IdentityRevision)
			}
			err = cs.FailAccountCAS(ctx, accountID, expectedRev, expectedEpoch, source, time.Now(), reason)
			if err != nil {
				if errors.Is(err, storeerr.ErrStaleIdentityRevision) {
					// CAS 被拒 = 身份已授权变更（旧判决作废）。此时**什么都没做**：
					// 内存/锁存动作尚未执行，无需回滚，也不得反过来清掉新身份的
					// 锁存（新身份本来就该可选）。同样先失效快照再上抛——判决被判
					// 陈旧时若快照仍停在旧视图，后续请求会继续拿旧代际重复撞围栏。
					deps.invalidateSnapshot(accountID)
					return fmt.Errorf("%w: %v", ErrStaleFailureRevision, err)
				}
				// fencing for fingerprint mismatch is handled via ErrCandidateFingerprintMismatch at retry time;
				// transient errors -> enqueue retry for process lifetime, nonblocking.
				if isTransientFailure(err) {
					// 来源必须与主链**同批冻结**：重试执行时会重读账号行，但对「这是
					// 哪一类终止」的判断只能来自产生判决的那个错误值。丢掉它（重试
					// 车道曾硬编码 FailureSourceSDK）会让资格类终止在落库后变成
					// 「凭据失效」，额度面于是给出相反的处置建议。
					enqueueFailureRetry(deps, accountID, fp, expectedRev, expectedEpoch, reason, source)
				}
				return err
			}
			// **CAS 成功之后**才动内存与锁存：先摘再判会让陈旧判决在 CAS 被拒时
			// 留下"已禁用但库里没失效"的状态（要靠下一轮 reload 自愈）。
			deps.Latch.TryAcquire(accountID, fp, expectedRev)
			deps.Failer.FailAccount(accountID)
			deps.Latch.Clear(accountID)
			deps.publishGroups(ctx, context.WithoutCancel(ctx), accountID)
			return nil
		}
	}
	// 降级装配：走到这里意味着没有「Latch + CAS 存储」中的至少一项。本链因此没有
	// 新鲜度围栏（SetAccountFailed 不 guard K/E），recover 之后到达的旧事件会**静默
	// 撤销恢复**。不得静默——记一条 Warn 让装配缺陷可见。
	//
	// 两个来源代际都要打：K 与 E 合起来才是这条判决的身份（"哪一代身份、哪一代判决
	// 环境"）。只打 account_id 时，运维无法判断这次无围栏落库是否本来就是陈旧判决
	// ——而"判断它是不是旧的"正是本 Warn 存在的理由。字段名与事件侧
	// `source_identity_revision` / `source_failure_epoch` 对齐，便于跨日志串联。
	if deps.Log != nil {
		deps.Log.Warn("降级装配：本次失效无围栏保护",
			logx.Int64("account_id", accountID),
			logx.Int64("source_identity_revision", event.SourceRevision),
			logx.Int64("source_failure_epoch", event.SourceFailureEpoch))
	}
	err := deps.Store.SetAccountFailed(ctx, accountID, time.Now(), reason)
	// 无围栏能力的存储：保持 fail-closed——DB 故障时内存摘除先生效（持久化事实 =
	// failed_at，DB 恢复后同链重试落库；重启重载经 failed_at 收敛）。
	deps.Failer.FailAccount(accountID)
	return err
}

// 三枚身份哨兵按 canonical（identityfence）判等：本包的导出名只是它们的别名
// （同一 error 值），所以这里写哪一侧都等价——写 canonical 是为了让"判据的主语"
// 在源码上就看得出来，防止下一个人把别名换成本包自建 error 后判等静默漂移。
func isTransientFailure(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, storeerr.ErrStaleIdentityRevision) || errors.Is(err, ErrStaleFailureRevision) || errors.Is(err, identityfence.ErrCandidateFingerprintMismatch) || errors.Is(err, identityfence.ErrMissingCandidateFingerprint) || errors.Is(err, identityfence.ErrMissingExpectedRevision) || errors.Is(err, ErrMissingCredentialDiscriminator) {
		return false
	}
	return true
}

// failureSourceOf 把 SDK 的终止类别投影成 `account.failure_source` 的取值。
//
// 判据只看 SDK 的**类型化类别**（`*AccountDisabledError.Kind` 枚举），不解析任何码
// 字符串——码集副本在网关侧是禁止的（`boundary_gate_test.go` 的边界门与
// `source_revision_gate_test.go` 的同族纪律）。零值类别
// （`AccountTerminalDisabled`）与非 `AccountDisabledError` 的错误都落到既有 `sdk`：
// 这不是"未知兜底"，而是"既有的唯一来源"——本函数只把资格类**分出来**。
func failureSourceOf(cause error) string {
	var disabled *codexsdk.AccountDisabledError
	if errors.As(cause, &disabled) && disabled != nil && disabled.Kind == codexsdk.AccountTerminalIneligible {
		return domain.FailureSourceIneligible
	}
	return domain.FailureSourceSDK
}

func NewFailureHandler(deps FailureDeps) FailureHandler {
	return func(event CredentialFailure) {
		if err := HandleFailure(context.Background(), deps, event); err != nil && deps.Log != nil {
			deps.Log.Warn("account failure handling failed", logx.Int64("account_id", event.AccountID),
				logx.Int64("source_identity_revision", event.SourceRevision), logx.Error(err))
		}
	}
}
