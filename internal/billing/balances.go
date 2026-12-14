// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

// Package billing 计费核心：service_tier 归一化 + 价格矩阵纯函数 + 余额快照
// + 批量扣费 flusher。扣费落库与请求路径分离。
package billing

import (
	"context"
	"fmt"
	"sync"
	"sync/atomic"

	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/pkg/logx"
)

// AssignmentKey 见 domain.AssignmentKey。保留别名使本包内部与既有消费方
// 零改动：它是**同一类型**（`=`），不是新类型，所以 map[AssignmentKey]int
// 与 map[domain.AssignmentKey]int 可以互相赋值。
type AssignmentKey = domain.AssignmentKey

// Wallet 钱包快照的一条条目（**两分量**，单位 = domain.MoneyUnitsPerUSD = 1e9 =
// 1 USD，与 BalanceOf 同单位）：
//   - Balance：users.balance（可为负 = 透支）；
//   - Credit：temp_balances 里未过期正额合计（`amount > 0 AND (expires_at IS NULL
//     OR expires_at > now())`，谓词与 billing_settle_sql.go 的余额/FEFO 两条车道
//     **逐字同形**）⇒ **恒 ≥ 0**。
//
// 两个分量分列而不是合成一个 int64：结算语句回写的是 users.balance 的**绝对值**
// （`Set` 只许动 Balance），压成一个值会让一次扣费回写把授信分量覆盖掉 ⇒ 有授信
// 用户立刻变 402（spec wallet-spendable §5）。
//
// 它是**匿名结构体类型的别名**而不是 defined type：`LoadWallets` 的返回类型要横跨
// 数据源（`internal/repository`）与契约（本包）保持**同一类型**，而 repository 的
// 生产代码不得 import `internal/billing`（architecture importgraph 的 allow 矩阵；
// 且本包内部 PG 测试 import repository 会成环）。两边都写成
// `struct{ Balance, Credit int64 }` 的别名 ⇒ 类型恒等、字段名/类型改一个字符就不再
// 满足 `BalanceLoader`（cmd/server 的装配点编译期钉住）。构造照旧：`billing.Wallet{…}`。
type Wallet = struct {
	Balance int64
	Credit  int64
}

// BalanceLoader 钱包（余额 + 未过期授信）+ 倍率快照数据源（repository.Repository
// 门面实现：LoadWallets 委托 Users，LoadGroupMultipliers / LoadAssignmentMultipliers
// 委托 Groups，LoadOrgPolicy / LoadOrgGroupMultipliers / LoadOrgFunds / LoadOrgWallets
// 委托 Orgs）。
type BalanceLoader interface {
	// LoadWallets 全量钱包快照（两分量；单位）：users.balance + temp_balances 未过期
	// 正额合计——**一条 SQL** 同时装载（repository.UserRepo.LoadWallets 的 LEFT JOIN
	// 聚合），Reload 后 SQL 条数仍是 3（本装载 + 两路倍率）。失败必须返回 error：
	// 授信分量失败**不得**被当成 credit=0 半装载（那会把有授信用户 402）。
	LoadWallets(ctx context.Context) (map[int64]Wallet, error)
	// LoadGroupMultipliers 全量组倍率（万分数；组默认 10000 恒在表内）。
	LoadGroupMultipliers(ctx context.Context) (map[int64]int, error)
	// LoadAssignmentMultipliers 全量用户-组专属倍率（万分数；仅
	// group_assignments.price_multiplier 非 NULL 行——缺失 = 未设置 → 用组倍率）。
	LoadAssignmentMultipliers(ctx context.Context) (map[AssignmentKey]int, error)
	// LoadOrgPolicy 政策域成员快照（user_id → 成员身份切片；V1 长度 ≤1，
	// 每个成员身份内含 org_id 与 org_active）。组织是**政策主体**：成员集合决定
	// 谁能享受组织级分组倍率。
	LoadOrgPolicy(ctx context.Context) (map[int64][]domain.OrgMembership, error)
	// LoadOrgGroupMultipliers 全量组织-组专属倍率行（仅
	// org_group_assignments.price_multiplier 非 NULL 行；按 org_id, group_id 升序
	// ——装载顺序是确定性的来源，见 repository.OrgRepo.LoadOrgGroupMultipliers）。
	LoadOrgGroupMultipliers(ctx context.Context) ([]domain.OrgGroupGrant, error)
	// LoadOrgFunds 资金域成员事实（org_members LEFT JOIN org_wallets，spec §10
	// 冻结形状：**必须 LEFT JOIN + COALESCE**——内连接会把 disabled/无钱包成员
	// 整行滤掉 ⇒ 组织拒付静默变成扣个人钱，review-funds S-N2）。装载失败不阻断
	// 用户余额快照发布。
	LoadOrgFunds(ctx context.Context) ([]domain.OrgFundMember, error)
	// LoadOrgWallets 全量组织钱包余额（org_wallets 全表；钱包行恒存在 ⇒ 空表
	// 等价于「没有任何组织记录」，即 org 车道门控的判据来源）。
	LoadOrgWallets(ctx context.Context) (map[int64]int64, error)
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
	// memberOrg 政策域成员条目（值 = 成员身份切片，每项内含 orgActive 与**该组织
	// 的授予小切片**：kill switch 与倍率权益同源，且热路径只有 1 次 map 读。
	// 组织授予不再是一张独立 map（X8+X17）：那会让 org 路径变成 2 次 map 读，且
	// 多组织放开后 (user, 单组织值) 的形状根本装不下第二个组织。
	memberOrg map[int64][]domain.OrgMembership
	// hasOrgPolicy 政策域闸门：没有任何 active 成员时有效倍率完全跳过 org 分支
	// （无组织部署 = 今天的行为，1 个分支的代价）。宁可少一次 map 读，也不要让
	// 未启用该特性的部署为它付钱。
	//
	// 命名是语义的一部分（AX4）：政策域谓词 =「有 active 成员」（hasOrgPolicy），
	// 资金域谓词 =「有任何组织记录」（HasOrgFunds）——两者语义相反，**不得**合并。
	hasOrgPolicy bool
	// policyLoaded 政策域是否**成功装载过**（AX4：nil 视图与「装载了但真空」的
	// 区分器）。false = 从未装载成功（首载失败/未装配），此时 hasOrgPolicy 的
	// false **不代表没有组织**，ResolvePayer 不许据此判个人（见 payer.go）。
	// 运行期装载失败沿用旧视图时保持 prev.policyLoaded 不变（旧视图仍是已装载
	// 的已知正确快照）。
	policyLoaded bool
}

// walletEntry 快照条目的热路径形态：**两分量各一个 atomic.Int64**（Set 命中原地
// Store 只动 balance；读侧零锁零分配）。**禁止**把两个字段压回一个 int64——见
// Wallet 注释：结算回写的绝对值只覆盖余额分量。
type walletEntry struct {
	balance atomic.Int64
	credit  atomic.Int64
}

// Balances 钱包只读快照（两分量；对齐 pricing 快照模式）：atomic.Pointer 换整表，
// 热路径零锁零分配。 优化：条目为 *walletEntry——Set 命中已存在条目原地
// Store（O(1) 零拷贝，不再整表拷贝换指针）。快照读滞后 ≤ BalanceRefreshInterval
// （多实例条件扣 DB 兜底）；请求期判据是派生值 SpendableOf = balance + credit。
type Balances struct {
	loader BalanceLoader
	log    *logx.Logger
	snap   atomic.Pointer[map[int64]*walletEntry]
	mult   atomic.Pointer[multipliers]
	// fund 资金域快照（K6 的**第三** atomic.Pointer：钱包/开关/额度，独立装载与
	// 独立发布）。唯一写者 = OrgFundLoader goroutine（10s + KindMultipliers 触发
	// 的 kick）与启动装配期的一次同步首载；**policy 域不从这条路径发布**。
	fund atomic.Pointer[orgFundView]
	// fundKick 资金域重载触发（缓冲 1 = 单槽合并；非阻塞 send——失效路径绝不
	// 因装载忙而阻塞）。
	fundKick chan struct{}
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
	b := &Balances{loader: loader, log: log, fundKick: make(chan struct{}, 1)}
	m := make(map[int64]*walletEntry)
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
//
// 钱包两个分量（余额 + 未过期授信）由**同一条** LoadWallets SQL 装载 ⇒ 本函数
// 的 SQL 条数仍是 3（LoadWallets + 组倍率 + assignment 倍率）。
func (b *Balances) Reload(ctx context.Context) error {
	m, err := b.loader.LoadWallets(ctx)
	if err != nil {
		b.log.Warn("balance snapshot reload failed", logx.Error(err))
		return err
	}
	// 「读当前政策视图 → 复用 → Store」必须在 writeMu 内完成：否则政策域会在
	// 这次 Reload 与 ReloadMultipliers 之间丢更新（见 writeMu 注释）。
	b.writeMu.Lock()
	defer b.writeMu.Unlock()
	view, _, err := b.loadMultiplierView(ctx, false)
	if err != nil {
		return err
	}
	snap := make(map[int64]*walletEntry, len(m))
	for uid, w := range m {
		v := &walletEntry{}
		v.balance.Store(w.Balance)
		v.credit.Store(w.Credit)
		snap[uid] = v
	}
	b.snap.Store(&snap)
	b.mult.Store(view)
	return nil
}

// ReloadMultipliers 定向刷新倍率快照（接线矩阵：组倍率/assignment 专属倍率/
// 组织政策变更 ≠ 余额变更，不走全量 Reload——避免 O(n) 用户余额重载）。组倍率 +
// 用户专属倍率 + **组织政策域**三路都成功才整体换新（快照内自洽）；**运行期**政策
// 域失败 fail-safe：WARN + 保留旧政策视图（旧视图是一份已知正确的快照），错误由
// 下一次政策写/KindMultipliers 失效收敛。
//
// 首载**不**走这条：政策域首载失败必须 fail-fast（见 ReloadMultipliersStrict），
// 因为「空政策视图」会被 ResolvePayer 读成「没有组织」⇒ 成员静默按个人扣费。
//
// 它是政策域的**唯一装载入口**（spec §10：政策 map 只在这里装）。
func (b *Balances) ReloadMultipliers(ctx context.Context) error {
	b.writeMu.Lock()
	defer b.writeMu.Unlock()
	view, _, err := b.loadMultiplierView(ctx, true)
	if err != nil {
		return err
	}
	b.mult.Store(view)
	// 政策写（KindMultipliers ≤200ms）同时是成员开关/额度变更的失效通路：
	// 触发一次资金域异步重载（非阻塞单槽合并；真正的写者是 OrgFundLoader
	// goroutine——资金域仍只有一个写者，见 K6）。
	b.orgFundKick()
	return nil
}

// ReloadMultipliersStrict **政策域首载**（启动装配期）：与 ReloadMultipliers 同形态，
// 但政策域装载失败 ⇒ 返回 error（调用方拒绝启动），而不是沿用（空的）旧视图。
//
// 为什么首载必须炸（AX4）：P3 之后政策域决定「谁付钱」——空视图会让 ResolvePayer
// 第 1 行判「无组织 ⇒ 个人」，有个人余额的组织成员就被静默按个人扣费（S-N2 形态，
// 且无任何报错）。运行期失败保留旧视图则不同：旧视图是上一轮**成功装载**的已知
// 正确快照，最多陈旧一个周期。
func (b *Balances) ReloadMultipliersStrict(ctx context.Context) error {
	b.writeMu.Lock()
	defer b.writeMu.Unlock()
	view, policyErr, err := b.loadMultiplierView(ctx, true)
	if err != nil {
		return err
	}
	if policyErr != nil {
		return fmt.Errorf("org policy initial load: %w", policyErr)
	}
	b.mult.Store(view)
	b.orgFundKick()
	return nil
}

// loadMultiplierView 是 multipliers 快照的**唯一**装载函数（Reload /
// ReloadMultipliers / ReloadMultipliersStrict 共用）。loadPolicy 决定是否装载组织
// 政策域：
//   - false（Reload：10s 余额刷新 / KindUsers）：**不查 org SQL**，复用当前政策
//     视图（spec §10 的单写者 + 零放大纪律）；调用方必须持 writeMu。
//   - true（ReloadMultipliers：KindMultipliers ≤200ms；ReloadMultipliersStrict：
//     启动首载）：装载政策域。
//
// 返回值：view + policyErr（仅政策域失败）+ err（组/assignment 倍率失败）。把
// policyErr 单独返回是 AX4 的收敛点：**运行期**失败只 WARN + 沿用旧政策视图，
// 而**首载**失败返回给 ReloadMultipliersStrict ⇒ 启动装配期 fail-fast。
//
// 两域发布策略不同，这是刻意的：
//   - 用户/组倍率（既有的两路）失败 ⇒ 返回错误、整份快照保留旧值（快照内自洽，
//     三路混新旧比整份旧值更危险）；
//   - 组织政策域失败 ⇒ **运行期**只 WARN + 沿用旧政策视图，绝不冻结余额/users
//     发布（旧视图是已知正确快照；拿新增事实去砸既有功能没有收益）。
//
// 政策域内部两路（成员 / 授予）是**一个原子单元**：任一路失败就整域沿用旧值，
// 否则会出现「新成员集合 + 旧授予集合」这种两半拼接的中间态。
func (b *Balances) loadMultiplierView(ctx context.Context, loadPolicy bool) (*multipliers, error, error) {
	gm, err := b.loader.LoadGroupMultipliers(ctx)
	if err != nil {
		b.log.Warn("group multiplier snapshot reload failed", logx.Error(err))
		return nil, nil, err
	}
	am, err := b.loader.LoadAssignmentMultipliers(ctx)
	if err != nil {
		b.log.Warn("assignment multiplier snapshot reload failed", logx.Error(err))
		return nil, nil, err
	}
	view := &multipliers{assignments: am, groups: gm}
	if !loadPolicy {
		// 复用当前政策视图（读侧零锁；写侧由调用方持 writeMu 串行）。
		if prev := b.mult.Load(); prev != nil {
			view.memberOrg = prev.memberOrg
			view.hasOrgPolicy = prev.hasOrgPolicy
			view.policyLoaded = prev.policyLoaded
		}
		return view, nil, nil
	}
	members, policyErr := b.loader.LoadOrgPolicy(ctx)
	if policyErr == nil {
		var grants []domain.OrgGroupGrant
		if grants, policyErr = b.loader.LoadOrgGroupMultipliers(ctx); policyErr == nil {
			view.memberOrg = foldOrgGrants(members, grants)
			view.hasOrgPolicy = len(members) > 0
			view.policyLoaded = true
			return view, nil, nil
		}
	}
	b.log.Warn("org policy snapshot reload failed; keeping previous policy view", logx.Error(policyErr))
	if prev := b.mult.Load(); prev != nil {
		view.memberOrg = prev.memberOrg
		view.hasOrgPolicy = prev.hasOrgPolicy
		view.policyLoaded = prev.policyLoaded
	}
	return view, policyErr, nil
}

// foldOrgGrants 把组织授予**折进**成员值（X8+X17，spec K6 政策域形状）：
//   - 热路径从「成员 map 读 + (org, group) 二次 map 读」降为「1 次成员 map 读 +
//     值内短切片扫描」；
//   - 多组织放开后成员值是切片（V1 长度 ≤1），第二个组织天然装得下；
//   - 同一组织的授予切片被该组织的所有成员共享（只读、不复制）。
//
// grants 已按 SQL 的 ORDER BY org_id, group_id 有序 ⇒ 同一组织的切片天然按
// group_id 升序，这里只分桶、不排序（确定性来自装载顺序，见仓库装载器）。
func foldOrgGrants(members map[int64][]domain.OrgMembership, grants []domain.OrgGroupGrant) map[int64][]domain.OrgMembership {
	if len(members) == 0 || len(grants) == 0 {
		return members
	}
	byOrg := make(map[int64][]domain.OrgGrant, 8)
	for _, g := range grants {
		byOrg[g.OrgID] = append(byOrg[g.OrgID], domain.OrgGrant{GroupID: g.GroupID, Mult: g.Mult})
	}
	for uid, ms := range members {
		for i := range ms {
			if gs, ok := byOrg[ms[i].OrgID]; ok {
				ms[i].Grants = gs
			}
		}
		members[uid] = ms
	}
	return members
}

// Set 扣费后定向刷新单用户**余额**分量（结算语句成功后调用）：已存在条目原地
// Store（O(1) 零拷贝——扣费频率 = flush 节奏）。**只写 balance**：授信分量由
// Reload 从 temp_balances 重算（结算语句回写的是 users.balance 的绝对值，它
// 不知道 credit ⇒ 覆盖 credit 会让有授信用户在一次扣费回写后立刻 402）。缺失
// 条目忽略：仅限已存在用户的余额变更（PUT/Redeem/flush 回写，预检时已在快照内
// 恒命中）；新用户创建走全量 Reload 进快照（见接线矩阵）。
func (b *Balances) Set(uid, bal int64) {
	if m := b.snap.Load(); m != nil {
		if e := (*m)[uid]; e != nil {
			e.balance.Store(bal)
		}
	}
}

// BalanceOf 快照读**余额**分量（单位；语义未变——`SetOrg` 不得污染它、预检与
// 钳制改读 SpendableOf）：命中返回 (bal, true)（含 0 与负）；缺失 → (0, false)
// （用户无快照 = 预检 402 拒绝，不按 0 放行）。
func (b *Balances) BalanceOf(uid int64) (int64, bool) {
	if m := b.snap.Load(); m != nil {
		if e := (*m)[uid]; e != nil {
			return e.balance.Load(), true
		}
	}
	return 0, false
}

// SpendableOf 快照读**可花**金额（单位）= 余额 + 未过期授信（spec wallet-spendable
// §4/§5 的唯一请求期判据）：预检（`precheckNeedsMultiplier`）与低余额用户级并发
// 钳制**共读**同一个派生值——调用方一次读、两处用，不二次读、不新增第二个
// 「余额够不够」的函数/字段/快照。
//
// 命中返回 (balance+credit, true)（含 0 与负值：透支余额 + 授信仍不抵）；缺失 →
// (0, false)（与 `!haveWallet` 同义：预检 402，安全侧）。热路径零锁零分配（两次
// atomic load + 一次整数加；直接内联进调用点与 BalanceOf 同形）。
//
// 两分量只读不写：**禁止**把派生值写回条目（Set×Reload 换指针竞态下回写 = 丢
// 更新）。请求期**不做**逐行 expires_at 判定：授信在两次 Reload 之间过期时快照
// 最多还有 ≤ BalanceRefreshInterval（10s）把过期授信算进可花 —— 这是设计已接受
// 的「一个刷新窗口的判定偏差」（spec §5 诚实口径）；结算侧 FEFO 谓词用结算时的
// now()，过期用户自然落余额车道（余额不足走 forced 透支）。
func (b *Balances) SpendableOf(uid int64) (int64, bool) {
	if m := b.snap.Load(); m != nil {
		if e := (*m)[uid]; e != nil {
			return e.balance.Load() + e.credit.Load(), true
		}
	}
	return 0, false
}

// EffectiveMultiplier 有效价格倍率（万分数）：该用户在该组的专属倍率（assignment
// 已设置，非 nil）→ 用户值；否则「组织授予 → 组默认」两层由
// domain.EffectiveMultiplier 定序（组织是价格政策主体：组织授予作用到该组织
// **全部活跃成员**）。均缺 → 10000（×1）。热路径零分配无锁。
//
// **内联形态是实测结论，不是风格（X5）**：本函数是一条**可内联的薄包装**（inline
// cost 72 ≤ 预算 80），只做「快照 Load + 委托」；完整判定（含 assignment 命中
// 早退、组织授予、组默认）在 `//go:noinline` 的 effectiveMultiplierFull 里。
// 三变体同机实测（报告 X5）：
//   - A 现状：单函数 cost 145 ⇒ `forward.go:477` 与 `pipeline.go:108` 两个热调用点
//     退化为真实 CALL（对所有请求 +1.8–2.1ns）；Hit 16.0–16.2ns；
//   - B 把「未命中判定」抽成 noinline、包装保留 Load + nil + assignment 命中早退
//     （cost 102 ⇒ 仍超预算，调用点仍是真实 CALL），Hit 15.4–15.7ns；
//   - C 进一步把 nil + assignment 也移进 noinline（cost 83 ⇒ 仍差 3 点）；
//   - D（本实现）整体判定（含 Load 后的 nil/assignment/org/组）交给 noinline，
//     包装只剩「Load + 委托」（cost 72 ≤ 80）：`-m=2` 实测两个调用点都出现
//     `inlining call to (*billing.Balances).EffectiveMultiplier`；Hit 15.9ns
//     （A/B 比值 0.99 ≤1.02）、OrgHit 8.7–9.6ns（A 10.6–11.5）、NoOrgs 5.5–5.7ns
//     （A 6.5–7.0）——同时满足「调用点内联」与「Hit 比值 ≤1.02」。
//
// **K5 语义逐字保留**：assignment 命中即返回（1 次 map 读 + 早退）、组织授予优先于
// 组默认、hasOrgPolicy==false 时 org 分支整段跳过；组织路径是成员 map 1 次读 + 值内短
// 切片扫描（授予已折进成员值，X8+X17）。m==10000 的恒等短路由调用方
// applyMultiplier 承担。
func (b *Balances) EffectiveMultiplier(userID, groupID int64) int {
	return effectiveMultiplierFull(b.mult.Load(), userID, groupID)
}

// effectiveMultiplierFull 完整判定（assignment 覆盖 → 组织授予 → 组默认 → ×1）。
//
// **必须 `//go:noinline`**：它是被包装的那一半——若允许编译器把它内联回
// EffectiveMultiplier，包装的 inline cost 会重新超过预算（A 变体实测 145），两个热
// 调用点又退化为真实 CALL。当前形态下包装 cost 72、调用点内联，而这条路径的
// 「多一次真实 CALL」对所有请求等价于 A 变体在调用点付的那次 CALL（A/B/C 数据见
// EffectiveMultiplier 注释与报告 X5）。
//
//go:noinline
func effectiveMultiplierFull(m *multipliers, userID, groupID int64) int {
	if m == nil {
		return 10000
	}
	if am, ok := m.assignments[AssignmentKey{UserID: userID, GroupID: groupID}]; ok {
		return am
	}
	var c domain.MultiplierCandidates
	if m.hasOrgPolicy {
		// 组织被 disabled ⇒ 授予不算（kill switch 与倍率权益同源；orgActive 由
		// 政策域装载时折进成员值，不在这里查第二份状态）。
		//
		// V1 成员身份 ≤1（org_members_active_user 部分唯一索引），授予切片通常
		// 1–3 项 ⇒ 短切片线性扫描，不做第二张 map（X8+X17：org 路径 1 次 map 读）。
		if ms, ok := m.memberOrg[userID]; ok {
			for i := range ms {
				if !ms[i].OrgActive {
					continue
				}
				for j := range ms[i].Grants {
					if ms[i].Grants[j].GroupID == groupID {
						c.OrgMult, c.OrgSet = ms[i].Grants[j].Mult, true
						break
					}
				}
				if c.OrgSet {
					break
				}
			}
		}
	}
	if gm, ok := m.groups[groupID]; ok {
		c.GroupMult, c.GroupSet = gm, true
	}
	return domain.EffectiveMultiplier(c)
}
