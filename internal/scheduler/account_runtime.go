// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package scheduler

// 账号配置权威的唯一所有者（spec §3.3b-1）：账号全集、每个账号当前的 responses
// 出口、配置批次代号，以及组级增量路径的基线。
//
// 为什么需要它：这些事实此前散在 routingPublisher（它因此被迫保存"不参与路由的
// 账号影子配置"）与 reload 调用点，两级出口资源（EgressPool 与 sdkbridge 的
// client 表）各自推导"活跃集合"。现在：
//   - routingPublisher 只持 pending/路由发布状态；
//   - 本类型在 **publisher.mu** 下串行推进一份快照；
//   - 两级资源消费**同一份**快照：出口池的摘要集合与传输资源表的
//     `domain.ResourceBatch` 都从 `accountConfig` 派生。
//
// **策略只在这里**（§3.3b-1）：\"账号不在全集 ⇒ 资源删除\"、\"直连恒保留\"这两条都是
// 配置生命周期语义，由本类型翻译成**类型明确的资源指令**；传输资源表只执行指令，
// 不认识账号全集。
//
// 所有方法都由持 publisher.mu 的控制面调用；请求路径不读也不写。

import (
	"maps"

	"github.com/is7qin/c3api/internal/domain"
	// 出口的值类型与端口都在中立侧：本包只认 egressapi.Client 与 EgressPool。
	"github.com/is7qin/c3api/pkg/egressapi"
)

// accountConfig 一个配置批次的**不可变快照**：账号全集 → 当前 responses 出口，
// 批次代号，以及派生出的资源指令。
type accountConfig struct {
	gen    uint64
	egress map[int64]accountEgress
	// batch 交给传输资源表的指令（账号动作 + 保留键 + 批次代号）。表不认识账号
	// 全集与"直连必须保留"——那些判断已经在本文件里做完。
	batch   domain.ResourceBatch
	install *resourceInstall
}

// A fresh stage gets its own readiness token. Only a quiet reissue of the
// exact same universe shares it. No credentials or prior roots are retained.
type resourceInstall struct{ ready bool } // guarded by publisher.mu

// accountRuntime 账号配置权威（guarded by publisher.mu）。
type accountRuntime struct {
	gen uint64
	// Current dispatch authorities, including ungrouped accounts and those
	// without usable egress. Only leaves (never this map) reach request code.
	dispatch map[int64]dispatchAccount
	// universe 上一批的账号全集（id → 当前 responses 出口）。issue 之后归快照
	// 所有、调用方只读；mergedLocked 每次克隆后覆盖，绝不原地改写——上一批的 map
	// 可能仍在锁外的 reclaim/ApplyBatch 手里。
	universe       map[int64]accountEgress
	pendingDeletes map[int64]uint64 // 等待锁外应用确认的显式删除：账号 → 发出代号
	applied        uint64
	install        *resourceInstall // current managed BPS configuration only
	managedBPS     bool
	draining       map[*bpsMember][]domain.RetainedEgress // only exit keys; nil after retirement is issued
}

// The newest batch carries all outstanding deletions. Older completions can
// neither clear those obligations nor wake or invalidate the current stage.
func (s *Scheduler) finishResourceApply(cfg *accountConfig, status domain.ResourceApplyStatus) {
	var detached []*egressapi.Client
	p := s.publisher
	p.mu.Lock()
	defer func() {
		p.mu.Unlock()
		for _, c := range detached {
			c.CloseIdle()
		}
	}()
	if cfg.gen != s.accounts.gen || cfg.install != s.accounts.install {
		return
	}
	if status != domain.ResourceInstalled {
		s.reloadRequired = true
		if cfg.install != nil {
			cfg.install.ready = false
		}
		return
	}
	s.accounts.applied = cfg.gen
	if len(s.accounts.draining) != 0 {
		// A shared Auth may still refresh via the departing current primary.
		// Install its surviving route before detaching the old pool object.
		for _, m := range cfg.batch.RetireMembers {
			delete(s.accounts.draining, m.(*bpsMember))
		}
		detached = s.pruneEgress(cfg.batch)
	}
	if cfg.install != nil && !cfg.install.ready {
		cfg.install.ready = true
		if p.pending != nil && p.install == cfg.install {
			s.RequestCompile()
		}
	}
}

// fullLocked 全量装载的批次。`all` 是账号全集（含未编组、`MaxConcurrency=0`、
// 没有会话池的账号）。装载源没有全集能力（测试替身）⇒ all == nil，退化为路由根
// 的账号集合——那仍是该源手上能看到的全部账号，语义不破。
//
// `held` 是传输资源表当前持有的账号 id 快照（配置权威向表要；表不自己差分）。
// 账号删除由这份全集的差分判定：表里持有、全集里没有 ⇒ 点名 ResourceDelete。
//
// 编组账号复用静态叶，只有未编组账号需要在这里解析。解析早于 L8 排除：
// 即使绑定未展开，未接出口池仍是装配违例，本批不取号。
func (r *accountRuntime) fullLocked(byID map[int64]*accountSnapshot, all []*domain.Account, pool EgressPool, held []int64) (accountConfig, error) {
	universe := make(map[int64]accountEgress, max(len(byID), len(all)))
	for _, acc := range all {
		if acc == nil || byID[acc.ID] != nil {
			continue
		}
		eg, err := resolveAccountEgress(pool, acc)
		if err != nil {
			return accountConfig{}, err
		}
		if !egressConfigSkip(acc) {
			eg.member = r.memberFor(acc.ID, &eg)
			universe[acc.ID] = eg
		}
	}
	mergeGroupedEgress(universe, byID)
	return r.issue(universe, held, nil), nil
}

// mergedLocked 组级增量批次：组级路径不重扫账号表，所以以上一批的账号全集为基线，
// 再用本次工作根（byID 是折叠后的全量路由根）覆盖其中的账号。
//
// 离组不等于删除：真正的删除由下一次全量装载的账号全集差分发现。
func (r *accountRuntime) mergedLocked(byID map[int64]*accountSnapshot, held []int64) accountConfig {
	universe := make(map[int64]accountEgress, max(len(r.universe), len(byID)))
	maps.Copy(universe, r.universe)
	mergeGroupedEgress(universe, byID)
	return r.issue(universe, held, nil)
}

func mergeGroupedEgress(universe map[int64]accountEgress, byID map[int64]*accountSnapshot) {
	for id, as := range byID {
		av := as.static.Load()
		if av == nil || egressConfigSkip(&av.acc) {
			delete(universe, id) // 组级重载不能遗留上批已失效的绑定。
			continue
		}
		eg := av.accountEgress()
		eg.member = as.member
		universe[id] = eg
	}
}

// issue 取号并把快照定型为当前配置。调用方持 publisher.mu —— 代号因此按锁内顺序
// 单调，传输资源表用"只接受更新的号"拒绝迟到的旧批次。
func (r *accountRuntime) issue(universe map[int64]accountEgress, held []int64, install *resourceInstall) accountConfig {
	r.gen++
	// 旧批可能在本批采样 held 之后才建立成员。上一份全集刚消失的账号
	// 仍须点名；后续批次重复携带，直到有删除回执或账号恢复。
	for id, gen := range r.pendingDeletes {
		if _, restored := universe[id]; restored || gen <= r.applied {
			delete(r.pendingDeletes, id)
		}
	}
	removeIfMissing := func(id int64) {
		if _, ok := universe[id]; !ok {
			if r.pendingDeletes == nil {
				r.pendingDeletes = make(map[int64]uint64)
			}
			r.pendingDeletes[id] = r.gen
		}
	}
	for id, old := range r.universe {
		if old.member != nil && old.member != universe[id].member {
			r.closeMember(old)
		}
		removeIfMissing(id)
	}
	for _, id := range held {
		removeIfMissing(id)
	}
	batch, managed := resourceBatch(r.gen, universe, r.universe, r.pendingDeletes)
	r.retireDrained(&batch)
	if managed && install == nil {
		install = new(resourceInstall)
	}
	r.universe, r.install = universe, install
	return accountConfig{gen: r.gen, egress: universe, batch: batch, install: install}
}

// resourceBatch 把「账号全集 → 当前出口」翻译成**资源指令**（策略的唯一定义点）：
//
//   - 全集内的账号：ResourceRetain，保留键 = 该账号全部可用代理规格（去重）+ 直连。
//     **直连恒保留**是这里的策略而不是传输表的特例：usage 快照面没有 Selection、
//     恒走直连，它的桶必须在配置批次之后仍然可用（否则每批 reload 都会摘掉它、
//     "跨窗口不重连"当场失效）。
//   - 表里还持有、但全集里已经没有的账号：ResourceDelete（账号移除的唯一判据 =
//     账号全集差分，在这里落实成点名删除；传输表不做任何"没被提到就删"的推断）。
//
// 没有会话池的账号同样在全集里（池注册表差分看不见它们）。
func resourceBatch(gen uint64, universe, previous map[int64]accountEgress, removed map[int64]uint64) (domain.ResourceBatch, bool) {
	directives := make([]domain.AccountResourceDirective, 0, len(universe)+len(removed))
	managed := false
	for id, eg := range universe {
		// 只写新装载的项。组级沿用的项和静默轮重发的整个 universe 都已签发。
		if eg.keep == nil {
			eg.keep = eg.signKeep(gen, previous[id].keep)
			universe[id] = eg
		}
		clients := eg.bpsClients()
		var member domain.BPSMember
		if eg.member != nil {
			member = eg.member // never publish a typed nil
			managed = true
		}
		directives = append(directives, domain.AccountResourceDirective{
			AccountID: id, Action: domain.ResourceRetain, Keep: eg.keep, Primary: eg.keep[0].Key, PrimaryOK: eg.primaryOK,
			BPSClients: clients, Member: member,
			IdentityRevision: eg.identityRevision, FailureEpoch: eg.failureEpoch, BPSAuthEpoch: eg.bpsAuthEpoch,
		})
	}
	for id := range removed {
		directives = append(directives, domain.AccountResourceDirective{
			AccountID: id, Action: domain.ResourceDelete,
		})
	}
	return domain.ResourceBatch{Gen: gen, Directives: directives}, managed
}

// signKeep 只与上批签发的同账号规格比较，不等锁外应用。顺序不变时直接复用；
// 有变化才按键查找（最多 16 个代理加直连），每账号独立持有一片，不牵住整批。
func (eg accountEgress) signKeep(gen uint64, previous []domain.RetainedEgress) []domain.RetainedEgress {
	var buf [domain.MaxAccountProxies + 1]domain.EgressResourceKey
	keys := buf[:0]
	if set := eg.set; set != nil {
		for _, i := range set.active {
			keys = append(keys, set.members[i].key)
		}
	} else if eg.primaryOK {
		if k := domain.EgressResourceKey(egressapi.ResourceKey(eg.client)); k != (domain.EgressResourceKey{}) {
			keys = append(keys, k)
		}
	}
	keys = append(keys, domain.EgressResourceKey{}) // 辅助直连不改变 PrimaryOK。
	if len(keys) == len(previous) {
		i := 0
		for i < len(keys) && keys[i] == previous[i].Key {
			i++
		}
		if i == len(keys) {
			return previous
		}
	}
	prior := domain.AccountResourceDirective{Keep: previous}
	keep := make([]domain.RetainedEgress, len(keys))
	for i, key := range keys {
		since, ok := prior.RetainedSince(key)
		if !ok {
			since = gen
		}
		keep[i] = domain.RetainedEgress{Key: key, Since: since}
	}
	return keep
}

// hasDropped 报告这份 `Accounts()` 快照里是否有账号**已不在账号全集里**——即
// "该点名删除"的差额。它是配置权威对**自己**那份快照的只读判断（表侧仍然不做差分）：
// 静默轮用它决定要不要取号下发，避免每 tick 空转一个新代号、反复下发内容相同的指令。
//
// 必须每次现算、不得缓存"曾经回收过"：请求侧可能在任何时刻为已移除账号新建资源，
// 判据只能是最新的表快照（否则迟到资源会被永久漏掉）。
func (r *accountRuntime) hasDropped(held []int64) bool {
	if r == nil {
		return false
	}
	for _, id := range held {
		if _, ok := r.universe[id]; !ok {
			return true
		}
	}
	return false
}

// pruneEgress 回收当前配置不再引用到的出口 client（spec §8 失效矩阵：代理 CRUD /
// 改绑后旧规格的连接池必须关闭并移除，不靠 GC 猜）。
//
// 输入必须与传输资源表的是**同一份**快照（账号全集，含未编组与没有会话池的
// 账号）：两级资源同口径——否则未编组账号独占的代理会在全量 reload 被这里先关掉、
// 随后又被基线重建，连接池被反复打断。
//
// 池里没有规格 client（零代理部署）⇒ 判空后直接返回：不扫描账号、不分配摘要集合。
//
// **只摘不关**：返回被摘除的 client，由调用方在 publisher.mu 之外关闭
// （EgressPool.Detach 的纪律：CloseIdleConnections 可能在连接收尾上等待）。
func (s *Scheduler) pruneEgress(batch domain.ResourceBatch) []*egressapi.Client {
	pool := s.cfg.Egress
	if pool == nil || pool.Size() == 0 {
		return nil
	}
	active := make(map[[16]byte]struct{}, pool.Size())
	retain := func(keep []domain.RetainedEgress) {
		for _, r := range keep {
			if r.Key != (domain.EgressResourceKey{}) {
				active[r.Key] = struct{}{}
			}
		}
	}
	for _, d := range batch.Directives {
		retain(d.Keep)
	}
	for _, keep := range s.accounts.draining {
		retain(keep)
	}
	return pool.Detach(active)
}
