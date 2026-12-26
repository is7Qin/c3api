// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package proxy

import (
	"context"
	"maps"
	"runtime"
	"sync"
	"sync/atomic"
	"time"

	"github.com/is7qin/c3api/internal/admission"
	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/pkg/logx"
)

// InstancesProvider 集群实例数 N 提供者（discovery.Discovery 实现 ClusterInstances；
// 多实例预算分摊 §3.1——N = Redis 心跳活体数，spec
// 2026-08-25-redis-instance-discovery-design；原 DB settings 手工设置已删）。
// nil（未装配）按 N=1（单实例语义）。N 在每次预算分配现读（instancesN），心跳
// 计数变化 ≤1 tick 天然生效。
type InstancesProvider interface {
	ClusterInstances() int
}

// QuotaUsedReader 预算复核的 DB 只读接口（repository.KeyRepo 实现）：预算耗尽
// 时读 key 当前已用额度（DB 权威值——usage.Recorder 批量增量回写 quota_used，
// 复核时刻分配预算用）。热路径不调（仅复核慢路径）。
type QuotaUsedReader interface {
	QuotaUsed(ctx context.Context, keyID int64) (int64, error)
}

// concurrencyGate 两级并发/额度内存门禁：user/key 在途计数 + key 额度本地预算
// （§3.2 多实例分摊）。快照原子换入换出（reload 时重建），在途/已扣值跨
// reload 继承（复用 scheduler reload 继承教训：跨 reload 的 Release/deduct 命中
// 新快照的继承值，计数不丢不拉负）。热路径零锁零 DB（仅 atomic 读）——预算
// 耗尽才触发 DB 复核（慢路径单飞，见 reclaim）。
//
// 无额度 key（quota=0）不建 quota 条目——HasQuota 短路：检查与扣减均走
// 计数器存在性，路径与现状（无门禁）成本相当（1 次快照读 + map 查）。
type concurrencyGate struct {
	// quotaEnabled 启动期定额策略（NewAuth 注入，构造后不可变）。
	quotaEnabled bool
	store        atomic.Pointer[gateSnapshot]
	snapshotMu   sync.Mutex
	// cluster 集群并发视图（concsync.go worker 双向同步换入的第二 atomic 快照，
	// spec conc-share-borrow-gate §1.2）：超份额借位判定的对账聚合。nil / 陈旧 =
	// 无共识 = fail-open 全额本地语义（结构性质，非错误分支）。
	cluster atomic.Pointer[clusterView]
	// reclaimer 复核 DB 读（NewAuth 从 loader 类型断言注入；nil = 无复核能力，
	// 预算耗尽直接 429——与单实例现状语义一致，仅测试/未装配形态）。
	reclaimer QuotaUsedReader
	// instances N 提供者（装配期 SetInstancesProvider 注入；nil → N=1）。
	instances atomic.Pointer[InstancesProvider]
	log       *logx.Logger
}

// 计数与订阅绑定在一起。跨快照按 ID 共享指针，不拷贝原子值或 Signal。
type gateCounter struct {
	atomic.Int64
	availability admission.Signal
	// 仅在 key 计数器上投影唤醒提示。单个 key 的 Upsert 不会刷新同用户的其它 key。
	// -1 表示仅为归还在途请求保留的旧 key；实际准入始终重验原始凭据。
	userLimit, keyLimit atomic.Int64
}

func (c *gateCounter) setLimits(user, key int) {
	c.userLimit.Store(int64(user))
	c.keyLimit.Store(int64(key))
}

func (s *gateSnapshot) userLimit(keyID int64) (int, bool) {
	if c := s.keys[keyID]; c != nil {
		limit := c.userLimit.Load()
		return int(limit), limit >= 0
	}
	return 0, false
}

type gateSnapshot struct {
	users         map[int64]*gateCounter // user_id → 在途请求数
	keys          map[int64]*gateCounter // key_id → 在途请求数
	quotas        map[int64]*keyQuota    // key_id → 额度预算状态（无额度 key 无条目）
	quotaOps      atomic.Int64
	quotaRetiring atomic.Bool
}

// keyQuota 单 key 额度状态（多实例本地预算模型 §3.2 + 收敛修正）：
//
//	budget = consumed + ceil(剩余额/N)   —— 复核时刻分配（reload/upsert/耗尽复核）
//	Allow  = consumed < budget          —— 热路径两原子读，零锁零 DB
//	耗尽   → 触发 DB 复核认领：剩余额扣本地未反映消耗后 > 0 → budget 重分配
//	          继续放行；≤ 0 → 429；DB 错 → Warn + 本请求放行 + 退避 10s
//	          （软门禁语义：放行不产生错计费，扣费恒为条件 UPDATE 精确，
//	          见 billing flusher）
//
// 收敛（击穿 §3.2 误差上界的修复）：quota_used 由 usage.Recorder 每
// quota_flush_interval 批写一次，两次回写间复核读到的 DB 值恒定——若每次复核
// 都重新分配 ceil(remaining/N)，复核循环会无限续额（N=2 压测实证超跑 14 倍）。
// 复核认领因此扣除本地已消耗但 DB 未反映的部分（unreported，见 reclaim）：
// 本实例总放行 ≤ quota - used(DB) + 基线差（≤1 个 flush 窗口）≤ quota（评审
// 与初始份额无关）。429 点 = remainingEff ≤ 0（剩余额扣本地未反映消耗后
// 不足）。保守窗口：本实例上次复核后 flush 而基线未前移时，
// unreported 会重复计入 DB 已回写量 → remainingEff 先于真尽触 0 → 提前 429，
// 欠分配非超分配，下次 reload（R1 兜底 ≤60s）前移基线自愈。旧"允许 ≈1 flush
// 窗口超跑"语义（N=1 注记）随本修正收紧；扣费恒条件 UPDATE 精确的
// 软门禁兜底不变（放行不产生错计费）。
//
// 单飞：同 key 并发复核只允许一个进 DB，其余按旧预算判定（复核窗口 ≈ 1 次 DB
// 往返，额度边缘的瞬时 429 可接受）。所有字段原子——复核与 reload/upsert 重建
// 并发安全（命中旧快照的复核写旧对象，随快照换出作废，无跨快照污染）。
type keyQuota struct {
	consumed   atomic.Int64 // 本地已消耗 token（单调递增；跨 reload 继承，同现状）
	budget     atomic.Int64 // 本地预算绝对上限；consumed >= budget → 触发复核
	reclaiming atomic.Bool  // 复核单飞标志（CAS 抢占，defer 释放）
	exhausted  atomic.Bool  // DB 复核确认真尽（此后 429 短路；reload/upsert 重建时重置）
	retryAt    atomic.Int64 // 复核失败退避截止（unix nano；防 DB 错复核风暴）
	// quotaUsedAtReclaim 复核基准：上次复核/reload 读到的 DB quota_used（全局值，
	// 含所有实例已回写消耗）。unreported = consumed - quotaUsedAtReclaim 衡量
	// "本实例已消耗但 DB 未反映"的量——复核认领时从 remaining 扣除，防止 DB 滞后
	// （usage.Recorder 每 quota_flush_interval 批写）期间复核循环无限续额
	// （压测实证：N=2 单 key quota=20000 超跑 14 倍，2026-08-10）。
	quotaUsedAtReclaim atomic.Int64
}

func newConcurrencyGate(log *logx.Logger, quotaEnabled bool) *concurrencyGate {
	g := &concurrencyGate{log: log, quotaEnabled: quotaEnabled}
	g.store.Store(&gateSnapshot{
		users:  make(map[int64]*gateCounter),
		keys:   make(map[int64]*gateCounter),
		quotas: make(map[int64]*keyQuota),
	})
	return g
}

// setReclaimer 注入复核 DB 读（NewAuth 从 loader 类型断言；构造期调用，不可变）。
func (g *concurrencyGate) setReclaimer(r QuotaUsedReader) { g.reclaimer = r }

// SetInstancesProvider 注入集群实例数 N（装配期；nil 清空 → N=1）。N 在每次
// 预算分配（reload/upsert/复核）现读，下次分配即生效；由 Auth.SetInstancesProvider
// 触发 reload 完成即时重算（§3.4）。
func (g *concurrencyGate) SetInstancesProvider(p InstancesProvider) {
	g.instances.Store(&p)
}

// instancesN 当前集群实例数（N ≥ 1；provider 缺失/非法值 → 1）。
func (g *concurrencyGate) instancesN() int {
	if p := g.instances.Load(); p != nil && *p != nil {
		if n := (*p).ClusterInstances(); n > 0 {
			return n
		}
	}
	return 1
}

// reload 从鉴权快照重建计数器；在途值跨 reload 继承（旧快照与新快照共有的
// user/key 计数平移——跨 reload 的 Release/deduct 命中新快照继承值）。
// 额度预算按最新快照重新分配（§3.3：key CRUD → NOTIFY → 全实例 Reload →
// 预算按新 quota_used 重算）。
func (g *concurrencyGate) reload(metas map[string]domain.KeyMeta) {
	g.snapshotMu.Lock()
	defer g.snapshotMu.Unlock()
	snap := &gateSnapshot{
		users:  make(map[int64]*gateCounter, len(metas)),
		keys:   make(map[int64]*gateCounter, len(metas)),
		quotas: make(map[int64]*keyQuota),
	}
	old := g.retireSnapshot()
	// 移除后仍在途的 ID 也须保留，避免同 ID 重建时并发翻倍；归零后下次重载清除。
	for id, c := range old.users {
		if c.Load() != 0 {
			snap.users[id] = c
		}
	}
	for _, meta := range metas {
		if snap.users[meta.UserID] == nil {
			if c := old.users[meta.UserID]; c != nil {
				snap.users[meta.UserID] = c
			} else {
				snap.users[meta.UserID] = &gateCounter{}
			}
		}
		c := old.keys[meta.KeyID]
		if c == nil {
			c = &gateCounter{}
		}
		c.setLimits(meta.UserMaxConc, meta.KeyMaxConc)
		snap.keys[meta.KeyID] = c
		if g.quotaEnabled && meta.HasQuota {
			q := &keyQuota{}
			if o, ok := old.quotas[meta.KeyID]; ok {
				q.consumed.Store(o.consumed.Load()) // 在途额度继承（评审提醒②）
			} else {
				q.consumed.Store(meta.QuotaUsed)
			}
			g.allocBudget(q, meta) // 预算按最新快照重分配（§3.2 复核时刻）
			snap.quotas[meta.KeyID] = q
		}
	}
	for id, c := range old.keys {
		if c.Load() != 0 && snap.keys[id] == nil {
			c.setLimits(-1, -1)
			snap.keys[id] = c
		}
	}
	g.store.Store(snap)
}

// upsert 增量刷新单 key 计数器（创建/轮换后；已存在条目不动在途值；
// 低频管理路径，重建快照可接受）。预算随最新 meta 重分配（额度调整即时生效）；
// 额度取消（quota→0）→ 门禁条目移除，不再拦截。
func (g *concurrencyGate) upsert(meta domain.KeyMeta) {
	g.snapshotMu.Lock()
	defer g.snapshotMu.Unlock()
	old := g.retireSnapshot()
	// COW 最小克隆：快照不变式 = 已发布映射从不原地写；只有真正要写的映射
	// 才克隆（新增 user/key 条目、配额增删）。旧实现无条件克隆三张表，在
	// 5000 键规模下每次配额刷新都是 O(N) 分配（压测 heap：cloneCounters
	// flat 2.50%）。未触及的映射直接共享旧表——计数推进走指针原子量，
	// 映射本身在别处也从不原地改。
	users := old.users
	if _, ok := users[meta.UserID]; !ok {
		users = cloneCounters(users)
		users[meta.UserID] = &gateCounter{}
	}
	keys := old.keys
	if _, ok := keys[meta.KeyID]; !ok {
		keys = cloneCounters(keys)
		keys[meta.KeyID] = &gateCounter{}
	}
	keys[meta.KeyID].setLimits(meta.UserMaxConc, meta.KeyMaxConc)
	quotas := old.quotas
	snap := &gateSnapshot{users: users, keys: keys, quotas: quotas}
	if g.quotaEnabled && meta.HasQuota {
		if _, ok := quotas[meta.KeyID]; !ok {
			quotas = cloneCounters(quotas)
			q := &keyQuota{}
			q.consumed.Store(meta.QuotaUsed)
			quotas[meta.KeyID] = q
			snap.quotas = quotas
		}
		g.allocBudget(snap.quotas[meta.KeyID], meta) // 配额调整即时生效（在途 consumed 不动）
	} else if _, ok := quotas[meta.KeyID]; ok {
		quotas = cloneCounters(quotas)
		delete(quotas, meta.KeyID)
		snap.quotas = quotas
	}
	g.store.Store(snap)
}

// delete 移除 key 计数器与额度条目（user 计数保留——紧随其后的 invalidate
// → Reload 会按剩余 key 重建；删除到 0 的用户在下一次 reload 收敛）。
func (g *concurrencyGate) delete(keyID int64) {
	g.snapshotMu.Lock()
	defer g.snapshotMu.Unlock()
	old := g.store.Load()
	if _, ok := old.keys[keyID]; !ok {
		return
	}
	old = g.retireSnapshot()
	// 同 upsert：只有被删除项所在的映射才克隆，users 表整体共享。
	keys := old.keys
	keys[keyID].setLimits(-1, -1)
	if keys[keyID].Load() == 0 {
		keys = cloneCounters(keys)
		delete(keys, keyID)
	}
	quotas := old.quotas
	if _, ok := quotas[keyID]; ok {
		quotas = cloneCounters(quotas)
		delete(quotas, keyID)
	}
	g.store.Store(&gateSnapshot{users: old.users, keys: keys, quotas: quotas})
}

func cloneCounters[T any](m map[int64]*T) map[int64]*T {
	out := make(map[int64]*T, len(m))
	maps.Copy(out, m)
	return out
}

// retireSnapshot prevents a deduction accepted on the old view from being lost
// while a management-path snapshot rebuild copies its quota counters.
func (g *concurrencyGate) retireSnapshot() *gateSnapshot {
	old := g.store.Load()
	old.quotaRetiring.Store(true)
	for old.quotaOps.Load() != 0 {
		runtime.Gosched()
	}
	return old
}

// 非 nil 指针就是持有位；只归还实际抢到的计数器，不按新快照或新策略猜测。
type gatePermits struct{ user, key *gateCounter }

func (h gatePermits) level() int {
	level := 0
	if h.user != nil {
		level = 1
	}
	if h.key != nil {
		level |= 2
	}
	return level
}

func (c *gateCounter) release() {
	if c != nil {
		c.Add(-1)
		c.availability.Released()
	}
}

func (rm *reqMeta) releaseGate() {
	h := rm.held
	rm.held = gatePermits{}
	h.key.release()
	h.user.release()
}

// gateSlot 也作为拒绝结果：只订阅真正阻塞的层。限额先判再 CAS，避免
// 超额试探的 Add/回滚被等待者误认成空位。不限用户仍参与并发排行。
type gateSlot struct {
	counter *gateCounter
	id      int64
	limit   int
	key     bool
}

func (s gateSlot) available(g *concurrencyGate, n int64, instances int) bool {
	return n < int64(s.limit) && (instances == 1 || n < int64(concShare(s.limit, instances)) ||
		g.concAllows(s.key, s.id, int64(s.limit), n+1))
}

func (s gateSlot) take(g *concurrencyGate, instances int) bool {
	if s.limit == 0 {
		s.counter.Add(1)
		return true
	}
	for {
		n := s.counter.Load()
		if !s.available(g, n, instances) {
			return false
		}
		if s.counter.CompareAndSwap(n, n+1) {
			return true
		}
	}
}

func (g *concurrencyGate) take(snap *gateSnapshot, m *admittedKey, strict bool) (gatePermits, gateSlot) {
	return g.takeWithWait(snap, m, strict, nil)
}

func (g *concurrencyGate) takeWithWait(snap *gateSnapshot, m *admittedKey, strict bool, w *admissionWait) (gatePermits, gateSlot) {
	u, k := snap.users[m.UserID], snap.keys[m.KeyID]
	if strict && (u == nil || k == nil) {
		return gatePermits{}, gateSlot{} // 生产路径必须有 user 持有位，否则拒绝
	}
	// 两层共享一次实例数读取，任何外部回调都在取得第一个许可之前。
	instances := 1
	if m.UserMaxConc > 0 || m.KeyMaxConc > 0 {
		instances = g.instancesN()
	}
	user := gateSlot{counter: u, id: m.UserID, limit: m.UserMaxConc}
	if u != nil && !user.take(g, instances) {
		return gatePermits{}, user
	}
	if m.KeyMaxConc <= 0 {
		return gatePermits{user: u}, gateSlot{}
	}
	key := gateSlot{counter: k, id: m.KeyID, limit: m.KeyMaxConc, key: true}
	if k != nil && !key.take(g, instances) {
		// 用户槽已拿到：先结清对应提示，再让回滚唤醒下一位，否则转交时同一槽会计两次。
		if w != nil && u != nil && w.grant == &u.availability {
			w.settle()
		}
		u.release()
		return gatePermits{}, key
	}
	return gatePermits{user: u, key: k}, gateSlot{}
}

// acquire/release 保留独立门禁的位掩码及缺失层跳过语义。转发入口走严格模式。
func (g *concurrencyGate) acquire(meta domain.KeyMeta) (int, bool) {
	snap := g.store.Load()
	m := projectKey(meta)
	h, blocked := g.take(snap, &m, false)
	if snap.quotaRetiring.Load() {
		// 旧接口只能按 ID 释放，不能让尚未发布成功的迟到抢占逃出旧快照。
		h.key.release()
		h.user.release()
		return 0, false
	}
	return h.level(), blocked.counter == nil
}

func (g *concurrencyGate) release(meta domain.KeyMeta, level int) {
	snap := g.store.Load()
	if level&2 != 0 {
		snap.keys[meta.KeyID].release()
	}
	if level&1 != 0 {
		snap.users[meta.UserID].release()
	}
}

// quotaExhausted 额度检查：本地预算快读（两原子读，零锁零 DB）→ 预算耗尽时
// 触发 DB 复核认领（§3.2：不直接 429——先复核，有剩余重分配预算继续放行）。
// 复核是慢路径（DB 读）但单飞去重 + 原子更新 budget：热路径读永不阻塞。
// 无额度 key 短路 false。
func (g *concurrencyGate) quotaExhausted(meta domain.KeyMeta) bool {
	if !g.quotaEnabled || !meta.HasQuota {
		return false
	}
	snap := g.store.Load()
	q, ok := snap.quotas[meta.KeyID]
	if !ok || q == nil {
		return meta.QuotaUsed >= meta.Quota // 无内存计数（新 key/竞态窗口）→ 快照值
	}
	if q.exhausted.Load() {
		return true // 复核确认真尽：429 短路（直到 reload/upsert 重建）
	}
	if q.consumed.Load() < q.budget.Load() {
		return false // 热路径：本地预算充足
	}
	return !g.reclaim(meta, q)
}

// reclaim 预算耗尽后的 DB 复核认领（§3.2 公式 + 收敛修正）：
//
//	remaining = quota - quota_used(DB 复核读)
//	unreported = max(0, consumed - quotaUsedAtReclaim)  —— 本地已消耗但 DB
//	              未反映的量（quota_used 每 quota_flush_interval 批写一次，
//	              两次回写间 DB 值恒定；不扣除则每次复核重新分配 full 份额
//	              → 复核循环无限续额，压测实证超跑 14 倍）
//	remaining_eff = remaining - unreported
//	remaining_eff > 0 → budget = consumed + ceil(remaining_eff/N)，放行，
//	                     quotaUsedAtReclaim = 本次 quota_used（基准前移）
//	remaining_eff ≤ 0 → exhausted（真尽，此后 429 短路）
//	DB 错         → Warn + 本请求放行（预算补 1）+ 退避 10s——软门禁语义：
//	                 放行不产生错计费（扣费恒条件 UPDATE，DB 错时同样失败）；
//	                 退避期内预算耗尽按 429，防复核风暴
//	无复核能力    → 429（与单实例现状语义一致）
//
// 收敛论证：两次回写间 used 恒定、quotaUsedAtReclaim = 上次复核读值，
// 复核循环的每次认领 = ceil((Q - used - max(0, consumed - 基线))/N)，随 consumed
// 单调增长等比收缩 → 本实例总放行收敛 ≤ 初始份额 + 滞后差（滞后差 = 本实例在
// 上次回写后消耗但 DB 未反映的量，≤1 个 flush 窗口）——不复核则不续额，不再是
// 每次复核都全额重发。
//
// 单飞：CAS 抢到才进 DB；同 key 并发到达按当前 budget 判定（复核窗口 ≈ 1 次
// DB 往返，额度边缘瞬时 429 可接受）。复核用独立超时 ctx（不用请求 ctx——
// 请求中途断开不能悬挂 reclaiming 标志，否则该 key 永久 429 直到 reload）。
//
// 缺失 key（ErrNotFound）与瞬时 DB 错同等对待：同上"Warn+放行"策略，
// 删除传播存在快照残留期（≤60s，R1 兜底），其间该 key 退避涓流
// 放行 ≤6 笔/60s，可接受；残留条目本身由 Reload 移除收敛。
//
// budget 更新为读-改-写（consumed.Load + Store），并发扣减可能落在两次原子
// 操作之间 → 丢失（lost-update）。方向保守：budget 偏低 → 更早触发
// 下次复核 → 更早再认领，无超限风险。
//
// 返回 true = 本请求放行。
func (g *concurrencyGate) reclaim(meta domain.KeyMeta, q *keyQuota) bool {
	if !q.reclaiming.CompareAndSwap(false, true) {
		return q.consumed.Load() < q.budget.Load() // 他人复核中：用旧预算判定
	}
	defer q.reclaiming.Store(false)
	if q.retryAt.Load() > time.Now().UnixNano() {
		return false // 复核失败退避期：保守 429（防 DB 风暴）
	}
	if g.reclaimer == nil {
		q.exhausted.Store(true) // 无复核能力：耗尽即 429（仅测试/未装配形态）
		return false
	}
	ctx, cancel := context.WithTimeout(context.Background(), quotaReclaimTimeout)
	defer cancel()
	used, err := g.reclaimer.QuotaUsed(ctx, meta.KeyID)
	if err != nil {
		q.retryAt.Store(time.Now().Add(quotaReclaimRetry).UnixNano())
		g.log.Warn("quota budget reclaim failed (read quota_used)", logx.Error(err),
			logx.Int64("key_id", meta.KeyID))
		// 软门禁：DB 错不误伤——本请求放行，预算补 1（退避期内其余到达 429）
		q.budget.Store(q.consumed.Load() + 1)
		return true
	}
	if remaining := meta.Quota - used; remaining > 0 {
		// 复核认领扣除本地未反映消耗（收敛修复）：DB quota_used 每
		// quota_flush_interval 批写一次，两次回写间 used 恒定 → 若不加扣除，
		// 每次复核重新分配 ceil(remaining/N) → 复核循环无限续额（超跑实证）。
		// unreported = consumed - 上次复核基线（本地已消耗但 DB 未反映的量）；
		// remainingEff 扣掉它 → 复核循环收敛：每实例独立收敛
		// ≤ quota - used(DB) + 基线差（与初始份额无关）；多实例 + DB 恒滞后
		// 病理形态总量有界 ≈2Q - U（生产 flush 推进 U，总量 ≈ Q + N×flush
		// 窗口滞后）。
		unreported := max(q.consumed.Load()-q.quotaUsedAtReclaim.Load(),
			// 其他实例回写使 DB 值领先于本地 → 无未反映消耗
			0)
		if remainingEff := remaining - unreported; remainingEff > 0 {
			q.quotaUsedAtReclaim.Store(used) // 基准前移：本次复核读到的 DB 值
			q.budget.Store(q.consumed.Load() + ceilDiv(remainingEff, int64(g.instancesN())))
			return true
		}
		q.exhausted.Store(true) // 剩余不足覆盖本地未反映消耗 → 真尽（额度边缘）
		return false
	}
	q.exhausted.Store(true) // 额度真尽 → 429（budget 不动，exhausted 短路后续复核）
	return false
}

// allocBudget 复核时刻预算分配（§3.2 公式）：budget = consumed + ceil(remaining/N)。
// remaining = quota - quota_used（快照值；reload/upsert 携带）。remaining ≤ 0 →
// exhausted（真尽，429 短路直到下次重建）。consumed 恒不动（在途纪律）。
// 复核基准 quotaUsedAtReclaim 同步前移 = 快照 quota_used（DB 刷新后 unreported 复位，
// 压测：防止陈旧基准使剩余额被过度扣除）。
func (g *concurrencyGate) allocBudget(q *keyQuota, meta domain.KeyMeta) {
	remaining := meta.Quota - meta.QuotaUsed
	if remaining <= 0 {
		q.budget.Store(q.consumed.Load())
		q.exhausted.Store(true)
		return
	}
	q.quotaUsedAtReclaim.Store(meta.QuotaUsed)
	q.budget.Store(q.consumed.Load() + ceilDiv(remaining, int64(g.instancesN())))
	q.exhausted.Store(false)
}

// deductQuota 请求结束扣减（后扣模型；无额度 key 无条目 → no-op，恒 0）。
func (g *concurrencyGate) deductQuota(keyID, cost int64) int64 {
	if !g.quotaEnabled || keyID <= 0 || cost <= 0 {
		return 0
	}
	for {
		snap := g.store.Load()
		snap.quotaOps.Add(1)
		if snap.quotaRetiring.Load() || g.store.Load() != snap {
			snap.quotaOps.Add(-1)
			continue
		}
		q, ok := snap.quotas[keyID]
		if !ok || q == nil {
			snap.quotaOps.Add(-1)
			return 0
		}
		q.consumed.Add(cost)
		snap.quotaOps.Add(-1)
		return cost
	}
}

// ceilDiv 向上取整除法（§3.2 ceil(remaining/N)）；b ≥ 1（N 恒 ≥ 1），
// a+b-1 溢出仅在 a 接近 MaxInt64 时可能——额度量级远小于此。
func ceilDiv(a, b int64) int64 {
	if a <= 0 {
		return 0
	}
	return (a + b - 1) / b
}

// 复核超时与退避（DB 复核是慢路径：单次上限防慢 DB 拖垮请求；失败退避防
// 复核风暴——DB 错窗口内每 key 至多一次复核）。
const (
	quotaReclaimTimeout = 3 * time.Second
	quotaReclaimRetry   = 10 * time.Second
)
