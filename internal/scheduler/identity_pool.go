// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.
//
// 调度器侧与会话池之间只剩三处缝（P5b）：
//
//	Spec      构造参数（buildIdentityPools 组一次）
//	Claim     请求路径领取（claimCodexSession）
//	Reclaimer 锁内只收集退役（poolReclaim 嵌入 identitypool.Reclaim）
//
// 池本体（Session/Pool/Registry/Resize/Sync/CollectRetiredPools）已下沉到
// internal/identitypool：它不知道 accountConfig / egressapi.Client / 资源批次，也
// 不 import 本包（方向由 internal/architecture 硬钉）。这里只留"哪些账号该有池"
// （读账号快照/静态根）与"退役之外的锁外副作用"（配置批次 + 出口 client）。
package scheduler

import (
	"context"
	"sync"
	"time"

	"github.com/is7qin/c3api/internal/credential"
	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/internal/identitypool"
	"github.com/is7qin/c3api/pkg/egressapi"
	"github.com/is7qin/c3api/pkg/logx"
)

// 槽位会话装配期的两种告警（spec platform-session-sticky-slots §2.2/§2.4）：
//
//   - store 失败：按账号 1 分钟一次（同一个账号在一批里可能有 K 个槽位失败，逐槽位
//     warn 会把日志刷成 K 行——失败原因相同，运维只需要一个）。
//   - installation 为空（退化账号）：**一次性**（它不会自愈：账号的 ext 里没有安装号，
//     每次 reload 都会走到同一条分支；每小时一条会变成噪音）。
//
// 表挂在 Scheduler 实例上而不是包级变量（与 codex 适配层的 warnGate 同款纪律：不新增
// 包级可变状态）。只在控制面写，`sync.Mutex` 足够——不在热路径上。
const slotSessionWarnInterval = time.Minute

type slotSessionWarnGate struct {
	mu   sync.Mutex
	fail map[int64]time.Time // accountID ⇒ 上次失败 WARN 时刻
	once map[int64]struct{}  // accountID ⇒ 已打过"无 installation"告警
}

// slotSessionFailed 是一条 store 失败的观测点（identitypool 的回调参数，逐槽位调用）。
func (s *Scheduler) slotSessionFailed(accountID int64, slot uint32, err error) {
	now := s.timeNow()
	s.slotWarn.mu.Lock()
	if s.slotWarn.fail == nil {
		s.slotWarn.fail = make(map[int64]time.Time)
	}
	last, seen := s.slotWarn.fail[accountID]
	if seen && now.Sub(last) < slotSessionWarnInterval {
		s.slotWarn.mu.Unlock()
		return
	}
	s.slotWarn.fail[accountID] = now
	s.slotWarn.mu.Unlock()
	s.log.Warn("codex slot session store unavailable; slot sessions stay instance-local",
		logx.Int64("account_id", accountID), logx.Int("slot", int(slot)), logx.Error(err))
}

// warnSlotSessionNoInstallation 退化账号（installation 为空）的一次性告警。
//
// 为什么由调度器打而不是池：`identitypool` 不 import `pkg/logx`（import 白名单），
// 而"这个账号拿不到跨实例会话"是运维需要知道的事实——它决定了该账号的 codex 面
// `prompt_cache_key` 永远是本实例私有的。
func (s *Scheduler) warnSlotSessionNoInstallation(accountID int64) {
	s.slotWarn.mu.Lock()
	if s.slotWarn.once == nil {
		s.slotWarn.once = make(map[int64]struct{})
	}
	if _, seen := s.slotWarn.once[accountID]; seen {
		s.slotWarn.mu.Unlock()
		return
	}
	s.slotWarn.once[accountID] = struct{}{}
	s.slotWarn.mu.Unlock()
	s.log.Warn("codex account has no installation id; slot sessions stay instance-local",
		logx.Int64("account_id", accountID))
}

// slotBuildCtx 给一次池构建派生 store 预算：已有期限 ⇒ 原样返回（临界区入口那一层
// 已经派生过，本层不再叠加），无期限 ⇒ 派生一次 batchStageTimeout。
//
// 为什么必须是参数而不是 `context.Background()`：一次 Redis 停摆若没有期限，会把
// publisher.mu 钉死（选号与失效全停）。预算只约束协作式 I/O；锁内的内存工作照旧。
func slotBuildCtx(ctx context.Context) (context.Context, context.CancelFunc) {
	if ctx == nil {
		return context.WithTimeout(context.Background(), batchStageTimeout)
	}
	if _, ok := ctx.Deadline(); ok {
		return ctx, func() {}
	}
	return context.WithTimeout(ctx, batchStageTimeout)
}

// poolReclaim 是重载路径的**锁外副作用批次**：线程退役与配置面 client 回收都只在
// 锁内收集，由持锁方的调用点在**解锁之后**执行（§3.2「锁外 RetireThread / 锁外
// Close」）。
//
// 线程退役部分**就是** `identitypool.Reclaim`（嵌入，不复制）：池侧只认
// `Reclaimer` 这一个接口，收集实现只有一份、路径只有一条；配置/出口两段仍属
// 调度器——它们与池无关，池也不该知道 `accountConfig`/`egressapi.Client`。
type poolReclaim struct {
	identitypool.Reclaim
	// config 本批次的账号配置快照（账号全集 → 当前出口 + 资源指令 + 批次代号）。
	// nil = 本批次不携带配置（单元用例直接建池）。应用在锁外、与线程退役同一个批次。
	config *accountConfig
	// Old ordinary health records are retired by exact key and generation after unlocking.
	clearHealth func()
	// egress 本批次被摘出注册表的出口 client（EgressPool.Detach 的返回）：与配置
	// 指令共享"锁内只收集、锁外才动系统调用"的纪律——关闭空闲连接可能在连接收尾上
	// 等待，不能留在 publisher.mu 里。
	egress []*egressapi.Client
	retire func(accountID int64, threadKey string)
	apply  func(batch domain.ResourceBatch) domain.ResourceApplyStatus
	sched  *Scheduler
}

// discard 丢弃本批已收集的锁外副作用（本批**不会发布**时调用：装配违例 / 装载
// 失败导致整批放弃）。
//
// 为什么必须显式丢：withPublisherLock 无条件执行 reclaim（它不知道锁内发生了什么），
// 而"新配置不发布"意味着这些退役动作属于一份不存在的配置——照跑会把**旧快照仍在
// 引用**的线程退役掉，比不发布更糟。
func (b *poolReclaim) discard() {
	if b == nil {
		return
	}
	b.Reclaim.Threads = nil
	b.egress = nil
	b.config = nil
	b.clearHealth = nil
}

// run 执行收集到的副作用（必须在 publisher.mu 之外调用；nil 安全）。
func (b *poolReclaim) run() {
	if b == nil {
		return
	}
	// 线程退役先跑（先摘连接、再关 client、最后应用配置）：retire 为 nil 时
	// Reclaim.Run 是 no-op，等价于改前的 `if b.retire != nil { … }`。
	b.Reclaim.Run(b.retire)
	// 出口 client 与线程退役同一批、同一纪律：锁内只摘，锁外关闭。
	// 逐项 CloseIdle 与被删掉的 egress.CloseClients 逐字同义——它本来就只是一层
	// 循环，而 CloseIdle 是 egressapi.Client 的值方法（本包不再 import 实现包）。
	for _, c := range b.egress {
		c.CloseIdle()
	}
	// 配置面回收放最后：账号删除与出口可见性必须在**同一个** gen 准入之后应用——
	// 旧批次删掉的可能是新配置刚建出来的条目。
	if b.config != nil {
		status := domain.ResourceInstalled // no external work when unwired
		if b.apply != nil {
			status = b.apply(b.config.batch)
		}
		b.sched.finishResourceApply(b.config, status)
	}
	if b.clearHealth != nil {
		b.clearHealth()
	}
}

// retireSink 把本批次暴露成池侧的退役汇：本批次**没有**线程退役出口
// （`retire == nil`，测试/纯选号形态）时返回**裸 nil 接口**，池侧因此一条都不收集
// ——与改前 `reclaim.retire == nil ⇒ collectRetiredPools 直接返回` 逐字等价。
//
// 为什么不能直接传 b：`*poolReclaim` 恒非 nil，那会把"未装配"变成"装配了但不执行"
// ——收集期仍要逐槽 CAS（假忙窗口），是一处真实的行为差异。
func (b *poolReclaim) retireSink() identitypool.Reclaimer {
	if b == nil || b.retire == nil {
		return nil
	}
	return b
}

// buildIdentityPools 按当前 byID 重建 codex 会话池注册表：仅 codex **通道**
// （ChannelOf == ChannelCodex，今天 = oauth/pat；表外类型落静态通道 ⇒ 不建池）
// 且 MaxConcurrency>0 建池；与静态叶**同发布点**（挂
// StaticView.identityPools），使门禁读的 MaxConcurrency 与池 K 恒同源。prevReg
// 供复用（未变的池原样保留在途 busy 与会话身份）；删除/非 codex 的账号不在新
// 表中 → 旧池随之 GC。K 的上界已在 buildSnapshots 装载期施加于 acc.MaxConcurrency。
//
// 退役只写进 reclaim（锁外执行）；reclaim 为 nil / 未装配退役出口时（单元用例直接
// 建池）退役不执行——调用方自己决定要不要真退役。**账号移除不在这里判定**：池注册表
// 只回答"这个账号此刻有没有会话池"，账号资源回收只由账号全集差分（accountConfig）驱动。
// ctx 是本次池构建的 store 预算（调用方在临界区入口派生一次；见 slotBuildCtx）；
// `s.cfg.SlotSessions` 作为**参数**下传给 Sync/Resize——池不持有它，也不因此改变
// 布局。store 失败走 `s.slotSessionFailed`（按账号 1/min），不阻塞构建。
func (s *Scheduler) buildIdentityPools(ctx context.Context, byID, oldByID map[int64]*accountSnapshot, prevReg *identitypool.Registry, reclaim *poolReclaim) *identitypool.Registry {
	pools := make(map[int64]*identitypool.Pool)
	sink := reclaim.retireSink()
	store := s.cfg.SlotSessions
	for id, as := range byID {
		av := as.static.Load()
		if av == nil || av.tpl == nil || av.acc.Ext == nil {
			continue
		}
		if credential.ChannelOf(av.tpl.CredentialType) != credential.ChannelCodex {
			continue
		}
		k := av.acc.MaxConcurrency
		if k <= 0 {
			continue
		}
		inst := installationIDOf(av.acc.Ext)
		if inst == "" {
			// 退化账号：池照建（选号与门禁语义不变），只是 session 退化成实例本地
			// 随机值——一次性 WARN，不在每 build 重复。
			s.warnSlotSessionNoInstallation(id)
		}
		prev := prevReg.Lookup(id)
		// Only an authoritative reload can replace a resource under the same
		// account. A registry diff cannot see that replacement; retire idle
		// threads here and keep even Resize from migrating the old slots.
		if old := oldByID[id]; old != nil && old.capacity != as.capacity {
			prev.CollectThreads(sink)
			prev = nil
		}
		pools[id] = identitypool.Sync(prev, identitypool.Spec{
			AccountID:      id,
			K:              k,
			InstallationID: inst,
			Policy:         s.cfg.RotatePolicy,
			Retire:         s.cfg.RetireThread,
		}, sink, ctx, store, s.slotSessionFailed)
	}
	return &identitypool.Registry{Pools: pools}
}

// claimCodexSession 为一次**已成功预留**的 codex 调用认领会话：入参是已解析好的
// **凭据通道**（调用方在装配点时算过一次 ChannelOf，不再重复查表）；仅
// ChannelCodex 认领；其余通道 / 无池 → nil（不认领、不注入会话身份）。pools 取自
// 本次预留所用视图的静态根（与门禁 limit 同源）；全忙兜底 = 临时一次性身份
// （不落池、无代际/退役面，计一条 warn）——installation/policy 取自池的**不可变
// 字段**，不在租借之外读任何会话状态。
// 显式亲和从 hash 起环扫，前缀提示只试一个槽位，避免并发请求从同一热点重复扫描。
// 最后一个返回值是实际槽位；没有持久槽位（含临时身份）时为 -1。
func (s *Scheduler) claimCodexSession(pools *identitypool.Registry, accountID int64, ch credential.Channel, hash uint64, mode slotPreference) (*identitypool.Session, *identitypool.Pool, int) {
	if ch != credential.ChannelCodex {
		return nil, nil, -1
	}
	pool := pools.Lookup(accountID)
	if pool == nil {
		return nil, nil, -1
	}
	switch mode {
	case slotExplicit:
		if session, slot := pool.ClaimAffineIndexed(hash); session != nil {
			return session, pool, slot
		}
	case slotPrefix:
		if session := pool.TryClaimSlot(hash); session != nil {
			return session, pool, int(hash % uint64(pool.Len()))
		}
	}
	// 没有偏好或首选失手都走旋转游标。显式亲和全忙时仍可接住刚归还的会话。
	if session, slot := pool.ClaimIndexed(); session != nil {
		return session, pool, slot
	}
	s.log.Warn("codex session pool exhausted; using ephemeral identity", logx.Int64("account_id", accountID))
	return identitypool.NewSession(pool.InstallationID(), "", pool.RotatePolicy()), nil, -1
}

// installationIDOf 取账号 ext 的安装 ID（账号级稳定项；缺列 → 空串）。
func installationIDOf(ext *domain.AccountExt) string {
	if ext == nil || ext.CodexIdentity == nil {
		return ""
	}
	return ext.CodexIdentity.InstallationID
}
