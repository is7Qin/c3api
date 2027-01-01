// SPDX-License-Identifier: AGPL-3.0-or-later
package scheduler

import (
	"context"
	"slices"
	"time"

	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/internal/identitypool"
	"github.com/is7qin/c3api/internal/loadport"
	"github.com/is7qin/c3api/pkg/logx"
)

// batchStageTimeout is a COOPERATIVE deadline for the folded group-invalidation
// batch (T1): ONE shared deadline covers the refresh and every per-group
// LoadGroupAccounts. When it elapses the loop STOPS issuing further loads and
// routes to the EXISTING failure branch (sticky reloadRequired + skip). It
// bounds only the cooperative I/O (DB round trips that honor ctx); it is NOT a
// hard upper bound on the publisher.mu hold — in-memory map copy/fold, pool
// rebuild, the final freeze and any non-cooperative work still run to
// completion under the lock after the deadline. The single-group paths
// (InvalidateGroup / InvalidateAccount) run through invalidateGroupsLocked too
// and therefore inherit this same deadline. Package-internal fixed bound — NOT
// a config key. It is a var only so tests can substitute a short deadline;
// production never rewrites it.
var batchStageTimeout = 10 * time.Second

// This file owns the folded group-invalidation path (T1): a debouncer window
// that invalidates several groups collapses into ONE publisher.mu critical
// section that loads each group singly (loadport.BatchedGroupLoader when the
// loader offers it, else Loader.LoadGroupAccounts — singular Group, plural
// Accounts), folds it into one mutable working root (with step-wise
// identity-pool conversion), and freezes/stages ONCE at the end.

// batchState 把"批次会话"与"按指针键的模板摘要表"绑成一个**不可分**的寿命单元。
// 两者必须同生同灭：摘要缓存的键是 *domain.Template 的**指针身份**，指针只有批次
// 会话跨组复用才唯一，"每模板一次"才可能在跨组时命中。
//
// 为什么是 struct 而不是两个平行局部变量：同词法块声明是**必要**条件、不充分——
// 两个变量可以被任意 helper 分别重建。装进 struct 之后，"拿到摘要表"必然意味着
// "拿到那一枚批次会话"，helper 的签名里再也传不出"表 A + 会话 B"这种错配。
type batchState struct {
	batch   loadport.GroupAccountBatch // nil = 装载源不支持批次（退回非 scoped 路径）
	digests *templateDigestCache
	// 最后一组已摘除，批内仍保留 byID 和槽位池作复用源，不能再沿用旧组归属。
	ungrouped map[int64]struct{}
}

// newBatchState 是批次状态的**唯一**构造点：一次调用同时建会话与摘要表。
//
// 探针形状：实现了 loadport.BatchedGroupLoader 就问它要一个新批次，拿到 nil 就退回
// 未 scoped 的 LoadGroupAccounts（防御分支，有用例钉住）。typed-nil（接口非 nil、
// 底层指针 nil）探不到——它是**实现违约**，由 repository 包的
// TestGroupRepoNewBatchReturnsUsableSession 钉住，不在热路径上加反射判空。
//
// 这里也是批路径上**唯一**调用 newTemplateDigestCache 的地方：它是 var（测试钩子），
// 验收用例按"一个批次恰好一张表"计数（digest_cache_pg_test.go 的
// require.Len(rec.caches, 1)），多调一次就红。
func newBatchState(loader Loader) *batchState {
	st := &batchState{digests: newTemplateDigestCache()}
	if bl, ok := loader.(loadport.BatchedGroupLoader); ok {
		if b := bl.NewBatch(); b != nil {
			st.batch = b
		}
	}
	return st
}

// loadGroupAccountsInBatch 是批次内单组载入的唯一出口。会话为 nil 时退回未 scoped
// 的 LoadGroupAccounts：功能等价，只是跨组不再共享模板指针，按指针键的摘要缓存随之
// 退化成「每组每模板一次」（跨组命中为零）——这是**功能等价、性能退化**的合法分支。
func (s *Scheduler) loadGroupAccountsInBatch(ctx context.Context, gid int64, st *batchState) ([]*domain.Account, error) {
	if st.batch != nil {
		return st.batch.LoadGroup(ctx, gid)
	}
	return s.loader.LoadGroupAccounts(ctx, gid)
}

// InvalidateGroups 组失效批量合并：同一 publisher.mu 内逐组单组载入
// （批次会话优先，未实现则 LoadGroupAccounts），折叠进同一可变工作根
// （含逐步池转换），末尾一次冻结 newStaticView + stage + scope + wake。
// ids 排序去重；空集 no-op。
//
// 等价契约：在固定 loader 响应、质量/价格、时钟、incident 初态与相同成功/
// 失败序列下，其最终 canonical decision bytes 与静态拓扑 == 按同一排序去重
// ids 顺序执行单组路径并最终编译的结果（允许合并中间 generation/发布序列）。
func (s *Scheduler) InvalidateGroups(ids []int64) {
	s.InvalidateTargets(ids, nil)
}

// InvalidateTargets 在同一发布锁内解析账号所属组并与显式组一起重载。
// pending 整体优先：其中已删除的账号不能再从已发布的旧视图里找回来。
func (s *Scheduler) InvalidateTargets(groupIDs, accountIDs []int64) {
	s.withPublisherLock(func(reclaim *poolReclaim) {
		ids := slices.Clip(groupIDs) // 追加时不能覆盖调用方的备用容量
		if len(accountIDs) > 0 {
			var byID map[int64]*accountSnapshot
			if base := s.publisher.targetLocked(); base != nil {
				byID = base.byID
			}
			for _, id := range accountIDs {
				if a := byID[id]; a != nil {
					ids = append(ids, a.static.Load().groupIDs...)
				}
			}
		}
		s.invalidateGroupsLocked(ids, reclaim)
	})
}

// invalidateGroupsLocked 是加锁私有本体（调用方已持 publisher.mu）。禁止
// 私有本体/helper 内再调用公开加锁包装（防重入死锁）。失败义务：任一 gid
// load 失败 → Warn + 同锁置位 s.reloadRequired（粘性，仅 full reload 清）+
// 跳过该 gid 的直接 load/替换（不主动覆盖 m[gid]、不建空快照）但继续；失败
// gid 仍可被后续成功 gid 的共享账号 fix-up 依单组规则修改其共享引用/池。
// 全批共享一个 batchStageTimeout deadline（refresh + 各单组 load），步骤间复查；
// 超时走同一失败分支（置位 + 跳过），不把失败响应当空组。
// 仅当至少一组成功且批内输入一致才 stage：一次 newStaticView + 一次 stage +
// 一次 enqueueCompileScope（有序去重）+ 一次 RequestCompile（先 scope 后 wake）。
func (s *Scheduler) invalidateGroupsLocked(ids []int64, reclaim *poolReclaim) {
	gids := sortedUniqueInt64(ids)
	if len(gids) == 0 {
		return
	}
	// ONE shared deadline for the whole critical section: the refresh and every
	// per-group load share it, and the loop re-checks it between steps so a
	// stalled source cannot pin publisher.mu across unbounded DB round trips.
	// A timeout takes the EXISTING failure branch (sets reloadRequired and skips
	// that group) — it is never treated as a failed group's empty response.
	ctx, cancel := context.WithTimeout(context.Background(), batchStageTimeout)
	defer cancel()
	sample := s.sampleCompileProbe(ctx)
	base := s.publisher.targetLocked()
	if s.stalenessProbe != nil && (sample == nil || !base.covers(sample.setRev)) {
		// The group cannot account for a missing deletion or transfer. Reuse
		// this sample, lock and deadline for one authoritative load instead.
		if err := s.reloadLocked(ctx, reclaim, sample); err != nil {
			s.log.Warn("account universe refresh failed", logx.Error(err))
		}
		return
	}
	// 批次状态：**循环外**建一次。摘要表（一批一张，不是一组一张）与载入会话同生
	// 同灭：生产上会话的模板表贯穿整批（repository 的批次会话自持那张表），同一模板
	// 因此在跨组时仍是同一枚指针——缓存若建在 per-group 的 buildSnapshots 里，
	// 同一模板会被派生 G 次。
	st := newBatchState(s.loader)
	// Collect before folding. A later group can contradict an earlier one;
	// by then the pool builder could already have touched shared slots.
	// A successful empty group is distinct from a failed load.
	loaded := make(map[int64][]*domain.Account, len(gids))
	for _, gid := range gids {
		if ctx.Err() != nil {
			// Deadline exhausted between steps: stop issuing further loads,
			// keep the sticky obligation so the next tick retries the rest.
			s.reloadRequired = true
			break
		}
		accs, err := s.loadGroupAccountsInBatch(ctx, gid, st)
		if err != nil {
			s.log.Warn("group reload failed", logx.Int64("group_id", gid), logx.Error(err))
			s.reloadRequired = true
			continue
		}
		loaded[gid] = accs
		// 组级装载同样的账号级隔离审计（每次装载覆盖，见 AccountExtMismatchSource）。
		s.logAccountExtMismatches()
	}
	if len(loaded) == 0 {
		return
	}
	if !s.consistentAccountInputs(base, loaded, nil) {
		if err := s.reloadLocked(ctx, reclaim, sample); err != nil {
			s.log.Warn("account universe refresh failed", logx.Error(err))
		}
		return
	}
	m, byID, pools := s.workingRootLocked(base)
	statuses := pendingRuntimeStatuses(loaded, byID)
	prevPools := pools
	var scope []int64
	for _, gid := range gids {
		accs, ok := loaded[gid]
		if !ok {
			continue
		}
		// ctx 一路透传到 buildIdentityPools：池构建的 store 预算**就是**本批共享的
		// batchStageTimeout（临界区入口派生一次，步骤之间不再叠加新预算）。
		stepScope, nextPools, err := s.invalidateOneIntoLocked(ctx, m, byID, pools, gid, accs, st, reclaim)
		if err != nil {
			// 出口解析失败 = 装配违例（resolveAccountEgress）：整批放弃，一次都不 stage
			// ——半成品快照比不发布更糟。工作根是私有副本，丢弃即可；已收集的锁外
			// 副作用必须一起丢（它们属于一份不会发布的配置，照跑会退役旧快照仍在
			// 引用的线程）。不置 reloadRequired：重试不会让装配回来。
			s.log.Warn("group invalidate aborted; keeping previous snapshot", logx.Error(err))
			reclaim.discard()
			return
		}
		pools = nextPools
		scope = unionScope(scope, stepScope)
	}
	// 无全集能力的装载源只摘路由与槽位，不能从离组推断删除。
	for id := range st.ungrouped {
		delete(byID, id)
		delete(pools.Pools, id)
	}
	identitypool.CollectRetiredPools(prevPools, pools, reclaim.retireSink())
	// 邻组可被多次修补或直接载入覆盖，只为最后留下的私有副本派生路由。
	// m 是浅拷贝，不写旧根；直接载入的 routes（包括非 nil 空集）已完整。
	for _, gid := range scope {
		gs := m[gid]
		if gs != nil && gs.routes == nil && (base == nil || gs != base.groups[gid]) {
			gs.routes = buildRoutes(gs.accounts)
		}
	}
	// 账号配置快照：以全量装载的全集为基线，用折叠后的工作根（byID）覆盖本次触达的
	// 账号。从组里移除账号不是账号移除——它仍在全集里，资源保留；真正的删除由下一次
	// 全量装载的全集差分发现（§3.3b-4）。
	cfg := s.accounts.mergedLocked(byID, s.clientAccounts())
	dispatch := s.beginDispatch(nil)
	sv := newStaticView(m, byID, pools, &dispatch)
	receivers := s.acceptDispatch(sv, nil, nil, dispatch)
	statuses.apply(byID)
	if base != nil {
		sv.ungroupedQuota = base.ungroupedQuota
		sv.coverage = base.coverage
	}
	if sample != nil {
		s.lastHints = sample.compileHints
	}
	s.publisher.stageLocked(sv, &cfg, receivers)
	// 与全量重载使用同一批资源指令，锁内摘表、锁外关闭。
	if len(s.accounts.draining) == 0 {
		reclaim.egress = s.pruneEgress(cfg.batch)
	}
	reclaim.config = &cfg
	// this staging touches exactly scope — the lane recomputes only their
	// routes. Scope-first, then wake.
	s.enqueueCompileScope(scope, nil, scopeCauseGroup)
	s.RequestCompile()
}

// workingRootLocked builds a fresh shallow-copied mutable working root
// (groups + byID) from the newest staged-or-published static root, plus the
// latest pending-or-published identity registry as the prev pool source.
// Caller must hold publisher.mu.
func (s *Scheduler) workingRootLocked(base *StaticView) (map[int64]*groupSnapshot, map[int64]*accountSnapshot, *identitypool.Registry) {
	var m map[int64]*groupSnapshot
	var byID map[int64]*accountSnapshot
	var pools *identitypool.Registry
	if base != nil {
		m, byID, pools = base.groups, base.byID, base.identityPools
	}
	// byID 兼作复用查询源（oldByID）：组级重载同样复用旧实例——errRate/errCount
	// 跨组级 NOTIFY 重载保留，静态字段 DB 权威同步。持 publisher.mu 读取安全。
	return cloneSnapMap(m), cloneSnapMap(byID), pools
}

// invalidateOneIntoLocked folds ONE group's reload into the mutable working
// root IN PLACE: m/byID are private mutable working maps and pools is the
// step-wise identity registry; the caller holds publisher.mu. It does NOT build
// global facts/index, stage, or wake. Returns the step's affected group scope
// and the next pool source (callers MUST thread pools forward — never re-read
// the pre-batch registry from the publisher).
//
// Equivalence to the single-group path: the pre-step read source is captured
// explicitly (oldGroup := m[gid] BEFORE the overwrite; each removed account's
// old membership/runtime is read before its byID entry is overwritten); other
// groups' fix-ups read the CURRENT step's working m (seeing prior groups and
// this step's removed-group replacement); pools are rebuilt once per successful
// group (step-wise buildIdentityPools over the updated working byID).
//
// st 是**批次作用域**的状态（由 invalidateGroupsLocked 建、整批共享）：摘要表必须
// 一路传到这里，否则两个单叶构造点会各自退回逐次计算——功能不变，但批次内"每模板
// 一次"的收益只剩 buildSnapshots 那一半。传整个 *batchState 而不是只传 digests：
// 表与会话不可分（见 batchState 的注释），helper 拿不到半个。
func (s *Scheduler) invalidateOneIntoLocked(ctx context.Context, m map[int64]*groupSnapshot, byID map[int64]*accountSnapshot, pools *identitypool.Registry, gid int64, accs []*domain.Account, st *batchState, reclaim *poolReclaim) (scope []int64, poolsOut *identitypool.Registry, err error) {
	// Capture the pre-step source: oldGroup must be read before m[gid] is
	// replaced by this step's fresh snapshot.
	oldGroup := m[gid]
	gs, _, err := s.accounts.buildSnapshots(map[int64][]*domain.Account{gid: accs}, byID, s.cfg.Egress, st.digests)
	if err != nil {
		// 装配违例：本步**一个字节都不折叠**（buildSnapshots 在写 m/byID 之前
		// 就失败），错误由批路径统一处理（整批放弃 + 丢弃 reclaim）。
		return nil, pools, err
	}
	newAccs := gs[gid].accounts
	// 直接复用 buildSnapshots 产出的快照：accounts 与 routes 一并生效，
	// 避免组级重载后 routes 为 nil（编译车道枚举域断裂）。
	m[gid] = gs[gid]
	scope = []int64{gid}
	// 从组移除的账号（旧组有、新组无）：仍属其它组 → 保留实例并摘本组引用；
	// 已不属于任何组 → 延至本批结束从 byID 删除，避免先摘后加重置运行态。
	// 先建 新组账号ID 索引再单遍扫描——嵌套循环对 50k 大组批量删
	// 25k 是 ≈1.25e9 次比较 ≈1s 停顿（去抖单 goroutine 内拉大所有失效延迟/
	// 新用户 402 窗口），索引后 O(旧组大小)。
	// staged groups bound the scoped fire — the reloaded group plus
	// every other group sharing its accounts (their snapshots are rebuilt
	// with the new leaves, so their routes must recompute too).
	if oldGroup != nil {
		newIDs := make(map[int64]struct{}, len(newAccs))
		for _, ns := range newAccs {
			newIDs[ns.static.Load().acc.ID] = struct{}{}
		}
		// Track leaves needing other-group replacement for removed-but-still-present accounts.
		removedOtherRefs := make(map[int64][]*accountSnapshot)
		for _, os := range oldGroup.accounts {
			ost := os.static.Load()
			if _, stillIn := newIDs[ost.acc.ID]; stillIn {
				continue
			}
			newGids := removeGid(append([]int64(nil), ost.groupIDs...), gid)
			if len(newGids) == 0 {
				if st.ungrouped == nil {
					st.ungrouped = make(map[int64]struct{})
				}
				st.ungrouped[ost.acc.ID] = struct{}{}
				continue
			}
			// Changed account gets new immutable static leaf sharing separate runtime, old root stable.
			// gid 必须随 groupIDs 一起重派生：组被移除后，旧 gid 可能已不在
			// newGids 中（原 gid 恰为被移除组，且是当时的最小值）——
			// 沿用 ost.gid 会让 gid ∉ groupIDs，破坏「gid = min(groupIDs)」
			// 不变量，事件投递归组会指向一个该账号已不属于的组。
			// 只改组归属，整套已解析出口原样接续，不重新查池。
			newStatic := newSnapshotStatic(ost.acc, ost.tpl, newGids, ost.accountEgress(), st.digests)
			newLeaf := &accountSnapshot{accountID: ost.acc.ID, runtime: os.runtime, capacity: os.capacity, permit: os.permit, member: os.member}
			newLeaf.static.Store(newStatic)
			byID[ost.acc.ID] = newLeaf
			// Record for other group replacement.
			for _, og := range newGids {
				removedOtherRefs[og] = append(removedOtherRefs[og], newLeaf)
			}
		}
		// Apply other-group replacements for removed accounts.
		for og, leaves := range removedOtherRefs {
			scope = append(scope, og)
			ogp, ok := m[og]
			if !ok {
				continue
			}
			repl := make([]*accountSnapshot, len(ogp.accounts))
			copy(repl, ogp.accounts)
			leafByID := make(map[int64]*accountSnapshot, len(leaves))
			for _, lf := range leaves {
				leafByID[lf.static.Load().acc.ID] = lf
			}
			for i, oas := range repl {
				if nl, ok := leafByID[oas.static.Load().acc.ID]; ok {
					repl[i] = nl
				}
			}
			m[og] = &groupSnapshot{accounts: repl}
		}
	}
	// 新实例同步替换 byID 与其它组成员引用；邻组路由留到整批折叠后再建。
	// 其它组引用替换同禁嵌套扫描——每其它组先建 账号ID→位置 索引
	// （O(该组大小)），替换 O(1)，总量 O(受影响组账号和)。
	type ogRef struct {
		gs  *groupSnapshot
		idx map[int64]int
	}
	otherRefs := make(map[int64]*ogRef)
	for _, ns := range newAccs {
		var otherGids []int64
		nst := ns.static.Load()
		if _, moved := st.ungrouped[nst.acc.ID]; moved {
			delete(st.ungrouped, nst.acc.ID)
		} else if oa, ok := byID[nst.acc.ID]; ok {
			// Preserve other groupIDs from old immutable root.
			for _, g := range oa.static.Load().groupIDs {
				if g != gid {
					otherGids = append(otherGids, g)
				}
			}
		}
		// buildSnapshots already froze [gid]. Only a fresh leaf with other
		// memberships needs new static keys; never write to a reused leaf.
		if len(otherGids) != 0 && ns != byID[nst.acc.ID] {
			ns.static.Store(newSnapshotStatic(nst.acc, nst.tpl, append([]int64{gid}, otherGids...), nst.accountEgress(), st.digests))
		}
		byID[nst.acc.ID] = ns
		for _, og := range otherGids {
			if _, ok := otherRefs[og]; ok {
				continue
			}
			ogp, ok := m[og]
			if !ok {
				continue
			}
			ref := &ogRef{gs: ogp, idx: make(map[int64]int, len(ogp.accounts))}
			for i, oas := range ogp.accounts {
				ref.idx[oas.static.Load().acc.ID] = i
			}
			otherRefs[og] = ref
		}
	}
	for og, ref := range otherRefs {
		scope = append(scope, og)
		repl := make([]*accountSnapshot, len(ref.gs.accounts))
		copy(repl, ref.gs.accounts)
		for _, ns := range newAccs {
			if i, ok := ref.idx[ns.static.Load().acc.ID]; ok {
				repl[i] = ns
			}
		}
		m[og] = &groupSnapshot{accounts: repl}
	}
	// codex 槽位池与静态叶**同一发布点**：组级重载同样按新 byID 重建注册表
	// （P0-3）——否则调高 max_concurrency / 新增账号的窗口内门禁上限已变新而池
	// 仍旧（新增账号无池 → 不注入身份；旧 K 槽不足 → claim==nil 兜底）。
	// 逐步池转换：每成功组一次全表重建，prev 源 = 上一步工作池，不得重取批前源。
	// consistentAccountInputs 已排除资源变更，增量步骤无需再比对旧叶。
	poolsOut = s.buildIdentityPools(ctx, byID, nil, pools, reclaim)
	return scope, poolsOut, nil
}

// unionScope 合并有序去重 scope：保留 scope 的既有顺序，追加 add 中尚未出现
// 的组（首次出现序）。
func unionScope(scope, add []int64) []int64 {
	if len(add) == 0 {
		return scope
	}
	seen := make(map[int64]struct{}, len(scope)+len(add))
	for _, g := range scope {
		seen[g] = struct{}{}
	}
	for _, g := range add {
		if _, ok := seen[g]; ok {
			continue
		}
		seen[g] = struct{}{}
		scope = append(scope, g)
	}
	return scope
}

// sortedUniqueInt64 升序排序去重（空返回 nil）。批路径 ids 的确定性顺序：
// 等价契约按「同一排序去重 ids 顺序」执行单组路径。
func sortedUniqueInt64(ids []int64) []int64 {
	if len(ids) == 0 {
		return nil
	}
	out := append([]int64(nil), ids...)
	slices.Sort(out)
	return slices.Compact(out)
}
