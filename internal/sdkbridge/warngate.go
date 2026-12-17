// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package sdkbridge

// WarnGate 是**日志面**的限频门：按 `(accountID, reason)` 每个窗口放行一条 WARN。
//
// 为什么是一个独立类型而不是某处的一张 sync.Map：判死 WARN（`platform_generic_400`）
// 与失效判决的丢弃 Warn（`dropped_*`）都是"同一事实重复到达时没有新信息"的低频事件，
// 它们共用同一份限频口径；把它们放在**一个实例字段**上（而不是包级可变全局，S8 纪律），
// 装配点就能把**同一个实例**同时交给失效链（`FailureDeps.WarnGate`）与适配层
// （`Options.WarnGate`），于是"同账号同类事件 1/min"在两条路径上是同一个判定。
//
// **nil 语义 = 空门**：未装配 `WarnGate`（测试夹具、BPS 的失效链等）时 `Allow` 恒
// true、不节流——**不 panic、也不静默丢弃**。这既是既有调用点的兼容面，也是
// `FailureDeps` 里所有可选依赖的同一个口径。
//
// 时间源是构造期依赖（`NewWarnGate` 的 `now`，nil ⇒ `time.Now`）：门禁要求"推进时间"
// 而不是 sleep，测试按实例替换时钟。零值 `WarnGate{}` 等价于一个不节流、不 panic 的门
// （`now`/`last` 都在 `Allow` 里兜底），因此手工字面量不会成为运行期炸弹。

import (
	"sync"
	"time"

	"github.com/is7qin/c3api/pkg/logx"
)

// warnGateKey 限频键：账号 × reason。
//
// reason 必须进键：同一账号上 `platform_generic_400`（凭据被平台面判死）与各类
// `dropped_*`（判决被围栏/去重/版本门丢弃）是**不同的事实**，共用一个键会让先到的那条
// 把另一条压掉——那样"判决被丢弃"这条证据会随机消失，正是 B3 要消除的静默。
type warnGateKey struct {
	accountID int64
	reason    string
}

// WarnGate 限频门。字段全部实例私有：没有包级可变状态，也就没有跨实例串扰。
type WarnGate struct {
	mu       sync.Mutex
	interval time.Duration
	// now 时间源（构造期 = time.Now）。判死/丢弃路径非热，测试按实例推进时间。
	now func() time.Time
	// last 每个键上次放行的时刻。只在锁内读写。
	last map[warnGateKey]time.Time
}

// NewWarnGate 构造限频门：同一 `(accountID, reason)` 每 interval 放行一条。
// now == nil ⇒ time.Now。实例构造一次后由调用方共享（装配点注入同一实例）。
func NewWarnGate(interval time.Duration, now func() time.Time) *WarnGate {
	if now == nil {
		now = time.Now
	}
	return &WarnGate{interval: interval, now: now, last: make(map[warnGateKey]time.Time)}
}

// Allow 报告这次 `(accountID, reason)` 是否可以打一条 WARN；放行时同时记账。
//
// **nil 接收者恒返回 true**（空门，不节流）：未装配的门不改变任何日志行为。
func (g *WarnGate) Allow(accountID int64, reason string) bool {
	if g == nil {
		return true
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	now := time.Now
	if g.now != nil {
		now = g.now
	}
	ts := now()
	key := warnGateKey{accountID: accountID, reason: reason}
	if last, ok := g.last[key]; ok && ts.Sub(last) < g.interval {
		return false
	}
	if g.last == nil { // 零值门：延迟初始化，字面量不会 panic
		g.last = make(map[warnGateKey]time.Time, 1)
	}
	g.last[key] = ts
	return true
}

// Reset 清掉某个 `(accountID, reason)` 的限频记账（nil-safe）。测试用它"放开限频"
// ——替身不靠 sleep 等窗口过去。
func (g *WarnGate) Reset(accountID int64, reason string) {
	if g == nil {
		return
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	delete(g.last, warnGateKey{accountID: accountID, reason: reason})
}

// —— 失效判决丢弃点的日志面契约（B3）——

// credentialFailureDroppedMessage 丢弃类 Warn 的固定文案（日志面契约：测试用字面量
// 断言，不从常量取）。
const credentialFailureDroppedMessage = "credential failure dropped"

// 丢弃原因取值（日志面契约，逐落点一条，语义即"判决为什么没落地"）：

const (
	// warnReasonAlreadyFailed 账号已失效（`HandleFailure` 的性能短路）：失效是终态，
	// 重复上报不再推进生命周期代际。
	warnReasonAlreadyFailed = "dropped_already_failed"
	// warnReasonNotResponsesProvider 凭据类型不是 responses provider：失效链对这类
	// 凭据没有账号级动作可用（它们的失效面在别处）。
	warnReasonNotResponsesProvider = "dropped_not_responses_provider"
	// warnReasonDuplicate 同一条目的同一 fatal 已上报过（CAS 去重败者）：
	// 回调路径与 errors.As 补报路径共享同一个去重门。
	warnReasonDuplicate = "dropped_duplicate"
	// warnReasonEntrySuperseded 事件的来源条目已不是该账号的当前条目（三个落点：
	// reportCredentialEvent / FatalPrepared / reportConfigFailure 的版本门）。
	warnReasonEntrySuperseded = "dropped_entry_superseded"
	// warnReasonStaleRetry 重试车道的判决来源 K 与库里当前 K 不等（身份已被授权变更）。
	warnReasonStaleRetry = "dropped_stale_retry"
	// warnReasonRotationSupersededIdentity 轮转回写被**身份**围栏拒：管理面已换凭据
	// （K 推进）。陈旧事件，丢弃即可（spec credential-rotation-propagation §N3/§N5）。
	warnReasonRotationSupersededIdentity = "rotation_superseded_identity"
	// warnReasonRotationSupersededCredential 轮转回写被**凭据**围栏拒：同身份下别的
	// 实例已经轮转出新的 AT（§N3/§N5）。陈旧事件，本地采纳 DB 真值。
	warnReasonRotationSupersededCredential = "rotation_superseded_credential"
	// warnReasonCredentialSuperseded 刷新终态裁决发现 DB 凭据已换代 ⇒ 采纳 DB、不判死
	// （§N4/§N5）。
	warnReasonCredentialSuperseded = "credential_superseded"
	// warnReasonVerdictUnavailable 刷新终态裁决**读不到** DB 凭据（读失败/条目缺失）
	// ⇒ fail-closed 走现有判死链（§N4）。单独一个 reason 是刻意的：运维必须能区分
	// "DB 说没换代"与"根本没读到 DB"——后者会把可能有救的账号判死。
	warnReasonVerdictUnavailable = "credential_verdict_unavailable"
)

// warnCredentialFailureDropped 失效判决**被丢弃**的唯一 Warn 实现（各丢弃落点共用）。
//
// 字段集固定：`account_id` / `source_identity_revision` / `source_failure_epoch` /
// `reason`。K 与 E 都必须打——它们合起来才是这条判决的身份（"哪一代身份、哪一代判决
// 环境"），只打 account_id 时运维无法判断这次丢弃是否本来就该发生。字段名与事件侧
// 对齐，便于跨日志串联；**不打**上游原文/凭据文本。
//
// 限频走 `gate.Allow`（nil 门恒放行）；日志走 `logger.Warn`——`logx` 的 nil 接收者
// 本就静默，**不得**在这里加任何"空 logger 会 panic"式的空指针守卫
// （`TestLogGuardManifest` 会把小写的 log 判空比较打红）。
// 本函数不改变任何控制流/返回值：调用方在原返回点调用它。
func warnCredentialFailureDropped(log *logx.Logger, gate *WarnGate, accountID, srcRev, srcEpoch int64, reason string) {
	if !gate.Allow(accountID, reason) {
		return
	}
	log.Warn(credentialFailureDroppedMessage,
		logx.Int64("account_id", accountID),
		logx.Int64("source_identity_revision", srcRev),
		logx.Int64("source_failure_epoch", srcEpoch),
		logx.String("reason", reason))
}
