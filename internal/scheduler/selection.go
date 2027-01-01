// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package scheduler

import (
	"bytes"

	"github.com/is7qin/c3api/internal/api"
	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/internal/identitypool"
	"github.com/is7qin/c3api/pkg/egressapi"
)

// Selection 是数据面契约（api.Selection）的控制面拼写：别名，不是新类型。
//
// 只读事实是 api.Selection 的字段，控制面私有的租约/会话/池在 selection 包装里，
// 只经 Handle 暴露。
type Selection = api.Selection

var (
	_ api.SelectionHandle = (*selection)(nil)
	_ api.AttemptPlan     = (*selectSession)(nil)
)

// selection 持有公开契约、内联租约与私有会话状态。公开 Selection 的副本
// 仍经 Handle 指向同一份私有对象，释放共享一个 CAS。lease 的原子状态首次使用后
// 禁止复制 selection。
//
// amd64 上契约 264B、包装 352B；稳态 Select 为 2 allocs/368B
// （见 selection_contract_test.go）。
//
// payloadDigest 是**随租借冻结**的载荷摘要（spec credential-rotation-propagation §N2）：
// 它与 K/E 同一次视图读取取出，此后**只读**。为什么不能由 `Credential()` 现读
// `accountSnapshot.static`：那样 digest 与 `Ext` 可能来自**不同代**的叶（认领后快照
// 被替换）——凭据内容与"这份内容属于哪一版"必须是同一份快照，否则 SDK 侧的
// 重建签名会指向另一版 AT，轮转结果又会被旧叶覆盖。
type selection struct {
	Selection
	lease leaseToken // acc == nil 表示无租约
	// 即使 OAuth 三元组为空，快照也会计算摘要。零值留给无租约的句柄。
	payloadDigest [32]byte
	version       *staticVersion // 与载荷同源的静态代际和资源批次，不持有静态根。
	// session 本次预留认领的 codex 会话（仅 codex 凭据；nil = 无会话——非 codex
	// 面不认领）。Release 归还；Thread/StepIdentity 经它读写。
	session *identitypool.Session
	// pool 会话所属池（线程退役出口）。全忙兜底的临时会话无池。
	pool *identitypool.Pool
}

// Release 归还租约（幂等）。nil / 无租约 ⇒ no-op——数据面把「没有预留」的
// selection 也丢进同一条收尾路径（leaseGuard / defer）。
func (s *selection) Release() {
	if s == nil || s.lease.acc == nil {
		return
	}
	if s.lease.released.CompareAndSwap(false, true) {
		// 先归还会话，再减并发计数：门禁按 concurrency 放行，若先减计数则释放
		// 窗口内可出现「K 会话全忙而 concurrency=K-1」——新预留放行后
		// claim()==nil（兜底临时身份 + Warn，破坏「K 条稳定会话」）。归还会话
		// 先于计数，使门禁观测到的空闲额度对应的会话已真正可用。
		s.session.Release()
		if m := s.lease.acc.member; m != nil {
			m.Release()
		}
		resource := s.lease.acc.capacity
		resource.concurrency.Add(-1)
		resource.availability.AccountReleased(&resource.concurrency)
	}
}

// BPSLoanFor projects the original handle, not a caller's copy of Selection.
// A released loan must remain distinguishable from an unleased probe.
func BPSLoanFor(sel *Selection) domain.BPSLoan {
	if sel == nil {
		return nil
	}
	s, _ := sel.Handle.(*selection)
	if s == nil {
		return nil
	}
	return s
}

func (s *selection) BPSReservation() (domain.BPSMemberView, uint64, bool) {
	if s.lease.acc == nil || s.lease.acc.member == nil || s.version == nil || s.version.resourceGen == 0 {
		return nil, 0, false
	}
	return s.lease.acc.member, s.version.resourceGen, !s.lease.released.Load()
}

// Match even the first lazy borrow against the actual frozen material. A later
// membership closure doesn't revoke work confirmed before it. Release does.
func (s *selection) MatchesBPS(cred domain.AccountCredential, final *egressapi.Client) bool {
	if final == nil || final != s.Selection.Egress || s.lease.acc == nil || s.lease.acc.member == nil ||
		s.version == nil || cred.ResourceGeneration != s.version.resourceGen {
		return false
	}
	av := s.lease.frozen
	ext := av.acc.Ext
	if ext == nil || cred.AccountID != av.acc.ID || cred.IdentityRevision != av.acc.IdentityRevision ||
		cred.FailureEpoch != av.acc.FailureEpoch || cred.CredentialType != av.tpl.CredentialType ||
		cred.CredentialType != ext.CredentialType || cred.BPSAuthEpoch != ext.BPSAuthEpoch ||
		cred.CodexAccountID != derefString(ext.CodexAccountID) || cred.OAuthToken != derefString(ext.CodexOAuthToken) ||
		cred.OAuthRefreshToken != derefString(ext.CodexOAuthRefreshToken) || !bytes.Equal(cred.BPSProfile, ext.BPSProfile) {
		return false
	}
	expires := ext.CodexOAuthExpiresAt
	if expires != cred.OAuthExpiresAt && (expires == nil || cred.OAuthExpiresAt == nil || !expires.Equal(*cred.OAuthExpiresAt)) {
		return false
	}
	return !s.lease.released.Load()
}

// Thread 本次请求的槽位身份数据（identity 是**请求数据**，§3.1）。
//
// first = 本请求是一轮的第一个请求（调用方取 `!AnalyzeConversationInput(payload).FollowUp()`）。
// 槽位路径不重放、不捕获 turn-state：Sink 恒 nil、Turn.State 恒空——与此前
// `codexTurnStateReplay=false` 的线上行为等价。全部取自会话（installation 是账号级
// 稳定项、与 session/thread/window 同源），字段拷贝、零分配。
//
// 无会话（非 codex / 池缺席 / 会话路径不认领槽位）→ 零值（SDK 视为匿名）。
func (s *selection) Thread() identitypool.ThreadHandle {
	if s == nil || s.session == nil {
		return identitypool.ThreadHandle{}
	}
	return s.session.Thread()
}

// StepIdentity 推进本会话一次完成轮（§3.2 推进）——**仅成功取到 usage、且上游
// 连接已归还（`Body.Close`）之后**调用一次；无会话 no-op。
//
// 退休（窗口数达 wmax）在此发生：会话独占租借，本函数不持任何锁，退役旧线程的
// 空闲连接是锁外动作（§3.2 ④）。
func (s *selection) StepIdentity() {
	if s == nil || s.session == nil {
		return
	}
	if old := s.session.Step(); old != "" {
		s.pool.Retire(old)
	}
}

// Credential 本次请求的凭据投影：`CredentialFromExt` 的各列 + **来源 (K, E)** +
// **随租借冻结的载荷摘要**。
//
// 调用方一律用它而不是 `domain.CredentialFromExt(sel.Ext)`：凭据内容与代际必须
// 同一次快照读，否则"内容属于某一版、代际属于另一版"会让 SDK 侧的事件围栏失准。
// K 与 E 一起冻结在租借上（不是再读快照）——请求准备路径因此没有第二次静态读。
//
// 摘要、静态代际和资源批次也只读预留时冻结的那一份；
// Ext 为 nil 时仅扩展列为空，已认领的租约仍携带这些版本事实。
func (s *selection) Credential() domain.AccountCredential {
	cred := domain.CredentialFromExt(s.Ext)
	cred.IdentityRevision = s.identityRevision()
	cred.FailureEpoch = s.failureEpoch()
	cred.CredentialDigest = s.payloadDigest
	if s.version != nil {
		cred.CredentialGeneration = s.version.generation
		cred.ResourceGeneration = s.version.resourceGen
	}
	return cred
}

// identityRevision 本次请求所用凭据的**来源身份代际 K**（认领租借时冻结的那一版）。
// 0 = 无租借（非选号调用面）。
func (s *selection) identityRevision() int64 {
	if s == nil || s.lease.frozen == nil {
		return 0
	}
	return s.lease.frozen.acc.IdentityRevision
}

// failureEpoch 本次请求所用凭据的**来源判决代际 E**（与 K 同批冻结）。0 = 无租借。
func (s *selection) failureEpoch() int64 {
	if s == nil || s.lease.frozen == nil {
		return 0
	}
	return s.lease.frozen.acc.FailureEpoch
}

// leaseAccountForTest 暴露租借账号（测试断言租借归属用）。
func (s *selection) leaseAccountForTest() *accountSnapshot {
	if s == nil {
		return nil
	}
	return s.lease.acc
}

// Select 选号并占用并发槽：执行预编译 DecisionView 计划
// （NewAttemptPlan + ReserveAttempt：lane 顺序、完整唯一 overflow 尾、
// reservation reject 不耗 attempt）。未编译路由（编译车道尚未产出该桶）
// 直接 ErrFormatUnavailable。
// 调用方完成请求后必须 Release + MarkResult。
//
// 映射恒开。需要不映射的调用方（如 proxy 的 search）经 NewAttemptPlan
// 显式传入 Execution{ApplyModelMapping:false}。
//
// the session is a stack value; the scheduler call takes a stack
// pointer that never escapes (nothing retained across calls).
func (s *Scheduler) Select(groupID int64, format domain.RequestFormat, model string) (*Selection, error) {
	plan, err := s.NewAttemptPlan(AttemptPlanIdentity{}, RouteRefFor(groupID, string(format), model), Execution{ApplyModelMapping: true}, Eligibility{})
	if err != nil {
		return nil, err
	}
	sel, _, err := s.ReserveAttempt(&plan)
	if err != nil {
		return nil, err
	}
	if err := FinalizeEgress(&plan, sel, EgressHint{}); err != nil {
		sel.Handle.Release()
		plan.AbandonLastAttempt()
		return nil, err
	}
	return sel, nil
}
