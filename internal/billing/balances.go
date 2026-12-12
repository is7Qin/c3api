// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

// Package billing 计费核心：service_tier 归一化 + 价格矩阵纯函数 + 余额快照
// + 批量扣费 flusher。扣费落库与请求路径分离。
package billing

import (
	"context"
	"sync"
	"sync/atomic"

	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/pkg/logx"
)

// AssignmentKey 见 domain.AssignmentKey。保留别名使本包内部与既有消费方
// 零改动：它是**同一类型**（`=`），不是新类型，所以 map[AssignmentKey]int
// 与 map[domain.AssignmentKey]int 可以互相赋值。
type AssignmentKey = domain.AssignmentKey

// BalanceLoader 余额 + 倍率快照数据源（repository.Repository 门面实现：
// LoadBalances 委托 Users，LoadGroupMultipliers / LoadAssignmentMultipliers
// 委托 Groups，LoadOrgPolicy / LoadOrgGroupMultipliers 委托 Orgs）。
type BalanceLoader interface {
	// LoadBalances 全量余额（毫分）。
	LoadBalances(ctx context.Context) (map[int64]int64, error)
	// LoadGroupMultipliers 全量组倍率（万分数；组默认 10000 恒在表内）。
	LoadGroupMultipliers(ctx context.Context) (map[int64]int, error)
	// LoadAssignmentMultipliers 全量用户-组专属倍率（万分数；仅
	// group_assignments.price_multiplier 非 NULL 行——缺失 = 未设置 → 用组倍率）。
	LoadAssignmentMultipliers(ctx context.Context) (map[AssignmentKey]int, error)
	// LoadOrgPolicy 政策域成员快照（user_id → 所属组织 + 该组织是否 active）。
	// 组织是**政策主体**：成员集合决定谁能享受组织级分组倍率。
	LoadOrgPolicy(ctx context.Context) (map[int64]domain.OrgMemberPolicy, error)
	// LoadOrgGroupMultipliers 全量组织-组专属倍率（万分数；仅
	// org_group_assignments.price_multiplier 非 NULL 行）。
	LoadOrgGroupMultipliers(ctx context.Context) (map[domain.OrgAssignKey]int, error)
}

// multipliers 倍率快照（价格倍率，万分数；并行快照与余额分离——Set 定向
// 刷新只动余额条目，不牵动倍率）。
//
// 组织（政策域）**就在这份快照里**，不是第三个指针：唯一写者必须是既有的
// multipliers 装载路径（再加一个 goroutine 写同一个 atomic.Pointer 就会丢更新）。
// 资金域（钱包/开关/额度）才需要独立指针与独立装载器，那是 P3 的事。
type multipliers struct {
	assignments map[AssignmentKey]int // 仅设置了专属倍率的用户-组（存在 = 已设置）
	groups      map[int64]int         // 全部组（NOT NULL 默认 10000）
	// memberOrg 政策域成员条目（值内含 orgActive：kill switch 与倍率权益同源）。
	memberOrg map[int64]domain.OrgMemberPolicy
	// orgAssign 组织级分组专属倍率；缺失 = 未设置 → 回退组默认。
	orgAssign map[domain.OrgAssignKey]int
	// hasOrgs 闸门：没有 active 成员时有效倍率完全跳过 org 分支（无组织部署
	// = 今天的行为，1 个分支的代价）。宁可少一次 map 读，也不要让未启用该特性的
	// 部署为它付钱。
	hasOrgs bool
}

// Balances 余额只读快照（毫分；对齐 pricing 快照模式）：atomic.Pointer 换整表，
// 热路径零锁零分配。 优化：条目为 *atomic.Int64——Set 命中已存在条目原地
// Store（O(1) 零拷贝，不再整表拷贝换指针）。预检读滞后 ≤ BalanceRefreshInterval
// （多实例条件扣 DB 兜底）。
type Balances struct {
	loader BalanceLoader
	log    *logx.Logger
	snap   atomic.Pointer[map[int64]*atomic.Int64]
	mult   atomic.Pointer[multipliers]
	// writeMu 保护 multipliers 的「读当前视图 → 改自己那部分 → Store」三步。
	// 写这个指针的 goroutine 有两个：flusher 的周期 Reload（余额刷新）与
	// invalidate 去抖后的 ReloadMultipliers（倍率/政策变更）。没有这把锁，
	// Reload 会读到旧政策视图、装载完再 Store，把另一侧刚写进去的新政策覆盖掉
	// ——丢更新窗 ≤ BalanceRefreshInterval（spec §10 单写者纪律的并发形态）。
	// 读侧（EffectiveMultiplier/ResolvePayer）仍零锁：只有写侧串行。
	writeMu sync.Mutex
}

// NewBalances 构造余额快照（初始空表——未 Reload 前预检全部 402 拒绝，安全侧；
// 倍率空表 → EffectiveMultiplier 默认 10000 ×1）。
func NewBalances(loader BalanceLoader, log *logx.Logger) *Balances {
	b := &Balances{loader: loader, log: log}
	m := make(map[int64]*atomic.Int64)
	b.snap.Store(&m)
	return b
}

// Reload 全量重载（启动同步 + BalanceRefreshInterval ticker + 管理面改余额/
// 倍率/Redeem 后 invalidate 调用）。失败 fail-safe：Warn + 保留旧快照（不替换，
// 预检继续用旧值，条件扣 DB 兜底）。余额/组倍率/assignment 倍率三路都成功才
// 整体换新——任一路失败三路都保留旧值（快照内自洽）。
//
// **组织政策域不在这里装载**（loadPolicy=false ⇒ 复用当前政策视图，零 org SQL）：
// 这条 Reload 挂在 10s 余额刷新与 KindUsers（≤10 条/s）上，把两条 org 查询加进
// 来就是 spec §10 明文禁止的查询放大。政策的新鲜度由 ReloadMultipliers 保证
// （政策写 → KindMultipliers 失效 ≤200ms；启动首刷显式调一次）。
//
// 全新条目整体原子换（O(n) 只在 Reload——管理面变更频率，非热路径）。
// Set×Reload 换指针竞态 = 良性丢更新：Set 持旧快照条目 Store 而 Reload 已换新
// 指针 → 该次更新不进新快照（DB 值权威，下次 Reload 收敛；快照读本就滞后 ≤
// BalanceRefreshInterval，不为此时序加锁误导）。
func (b *Balances) Reload(ctx context.Context) error {
	m, err := b.loader.LoadBalances(ctx)
	if err != nil {
		b.log.Warn("balance snapshot reload failed", logx.Error(err))
		return err
	}
	// 「读当前政策视图 → 复用 → Store」必须在 writeMu 内完成：否则政策域会在
	// 这次 Reload 与 ReloadMultipliers 之间丢更新（见 writeMu 注释）。
	b.writeMu.Lock()
	defer b.writeMu.Unlock()
	view, err := b.loadMultiplierView(ctx, false)
	if err != nil {
		return err
	}
	snap := make(map[int64]*atomic.Int64, len(m))
	for uid, bal := range m {
		v := &atomic.Int64{}
		v.Store(bal)
		snap[uid] = v
	}
	b.snap.Store(&snap)
	b.mult.Store(view)
	return nil
}

// ReloadMultipliers 定向刷新倍率快照（接线矩阵：组倍率/assignment 专属倍率/
// 组织政策变更 ≠ 余额变更，不走全量 Reload——避免 O(n) 用户余额重载）。组倍率 +
// 用户专属倍率 + **组织政策域**三路都成功才整体换新（快照内自洽）；失败 fail-safe：
// Warn + 保留旧倍率快照（错误 ≤ BalanceRefreshInterval ticker 兜底收敛）。
//
// 它是政策域的**唯一装载入口**（spec §10：政策 map 只在这里装）。
func (b *Balances) ReloadMultipliers(ctx context.Context) error {
	b.writeMu.Lock()
	defer b.writeMu.Unlock()
	view, err := b.loadMultiplierView(ctx, true)
	if err != nil {
		return err
	}
	b.mult.Store(view)
	return nil
}

// loadMultiplierView 是 multipliers 快照的**唯一**装载函数（Reload 与
// ReloadMultipliers 共用）。loadPolicy 决定是否装载组织政策域：
//   - false（Reload：10s 余额刷新 / KindUsers）：**不查 org SQL**，复用当前政策
//     视图（spec §10 的单写者 + 零放大纪律）；调用方必须持 writeMu。
//   - true（ReloadMultipliers：KindMultipliers ≤200ms / 启动首刷）：装载政策域。
//
// 两域发布策略不同，这是刻意的：
//   - 用户/组倍率（既有的两路）失败 ⇒ 返回错误、整份快照保留旧值（快照内自洽，
//     三路混新旧比整份旧值更危险）；
//   - 组织政策域失败 ⇒ **只 WARN + 沿用旧政策视图**，绝不阻断余额/users 发布：
//     组织是新增的次要事实，让它冻结余额快照是拿新特性去砸既有功能。
//
// 政策域内部两路（成员 / 授予）是**一个原子单元**：任一路失败就整域沿用旧值，
// 否则会出现「新成员集合 + 旧授予集合」这种两半拼接的中间态。
func (b *Balances) loadMultiplierView(ctx context.Context, loadPolicy bool) (*multipliers, error) {
	gm, err := b.loader.LoadGroupMultipliers(ctx)
	if err != nil {
		b.log.Warn("group multiplier snapshot reload failed", logx.Error(err))
		return nil, err
	}
	am, err := b.loader.LoadAssignmentMultipliers(ctx)
	if err != nil {
		b.log.Warn("assignment multiplier snapshot reload failed", logx.Error(err))
		return nil, err
	}
	view := &multipliers{assignments: am, groups: gm}
	if !loadPolicy {
		// 复用当前政策视图（读侧零锁；写侧由调用方持 writeMu 串行）。
		if prev := b.mult.Load(); prev != nil {
			view.memberOrg = prev.memberOrg
			view.orgAssign = prev.orgAssign
			view.hasOrgs = prev.hasOrgs
		}
		return view, nil
	}
	members, err := b.loader.LoadOrgPolicy(ctx)
	if err == nil {
		var assign map[domain.OrgAssignKey]int
		if assign, err = b.loader.LoadOrgGroupMultipliers(ctx); err == nil {
			view.memberOrg = members
			view.orgAssign = assign
			view.hasOrgs = len(members) > 0
			return view, nil
		}
	}
	b.log.Warn("org policy snapshot reload failed; keeping previous policy view", logx.Error(err))
	if prev := b.mult.Load(); prev != nil {
		view.memberOrg = prev.memberOrg
		view.orgAssign = prev.orgAssign
		view.hasOrgs = prev.hasOrgs
	}
	return view, nil
}

// Set 扣费后定向刷新单用户余额（结算语句成功后调用）：已存在条目原地
// Store（O(1) 零拷贝——扣费频率 = flush 节奏）。缺失条目忽略：仅限已存在用户
// 的余额变更（PUT/Redeem/flush 回写，预检时已在快照内恒命中）；新用户创建
// 走全量 Reload 进快照（见接线矩阵）。
func (b *Balances) Set(uid, bal int64) {
	if m := b.snap.Load(); m != nil {
		if e := (*m)[uid]; e != nil {
			e.Store(bal)
		}
	}
}

// BalanceOf 快照读余额（毫分）：命中返回 (bal, true)（含 0）；缺失 → (0, false)
// （用户无快照 = 预检 402 拒绝，不按 0 放行）。
func (b *Balances) BalanceOf(uid int64) (int64, bool) {
	if m := b.snap.Load(); m != nil {
		if e := (*m)[uid]; e != nil {
			return e.Load(), true
		}
	}
	return 0, false
}

// EffectiveMultiplier 有效价格倍率（万分数 修正：按组查序）：该用户在该
// 组的专属倍率（assignment 已设置，非 nil）→ 用户值；否则「组织授予 → 组默认」
// 两层由 domain.EffectiveMultiplier 定序（组织是价格政策主体：组织授予作用到
// 该组织**全部活跃成员**）。均缺 → 10000（×1）。热路径零分配无锁：一次
// atomic.Load + 命中路径 ≤1 次 map 查找，与 BalanceOf 同级。
//
// **命中路径逐字保留**（spec K5）：`assignments` 命中即返回，1 次 map 读 + 早退。
// 只在未命中路径才去取 org/组两个候选 —— 无组织部署因此只多一次 hasOrgs 分支
// （hasOrgs==false 时 org 分支整段跳过），不会把热路径的 map 读 1→3。
// m==10000 的恒等短路由调用方 applyMultiplier 承担（默认路径逐指令等价）。
func (b *Balances) EffectiveMultiplier(userID, groupID int64) int {
	m := b.mult.Load()
	if m == nil {
		return 10000
	}
	if am, ok := m.assignments[AssignmentKey{UserID: userID, GroupID: groupID}]; ok {
		return am
	}
	var c domain.MultiplierCandidates
	if m.hasOrgs {
		// 组织被 disabled ⇒ 授予不算（kill switch 与倍率权益同源；orgActive 由
		// 政策域装载时折进 memberOrg 的值，不在这里查第二份状态）。
		if p, ok := m.memberOrg[userID]; ok && p.OrgActive {
			if v, ok := m.orgAssign[domain.OrgAssignKey{OrgID: p.OrgID, GroupID: groupID}]; ok {
				c.OrgMult, c.OrgSet = v, true
			}
		}
	}
	if gm, ok := m.groups[groupID]; ok {
		c.GroupMult, c.GroupSet = gm, true
	}
	return domain.EffectiveMultiplier(c)
}
