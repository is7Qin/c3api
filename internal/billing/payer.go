// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package billing

// payer.go 付款主体决议（spec 2026-12-12-org-shared-balance §5 K4，P3）：
// **全仓唯一实现**——proxy / service / handler 禁止复制这段真值表。
//
// 结构是性能与安全两件事的交叉点：
//   - `ResolvePayer` 是一条**可内联的薄闸门**（`hasOrgs` 一次 atomic load +
//     一次 bool 判定）：无组织部署每请求 0.96ns、零分配、零 DB（K13 实测）；
//   - 慢体 `resolvePayerSlow` 才做 3 次 map 读（政策域 1 读 memberOrg + 资金域
//     2 读 members/wallets），**必须 `//go:noinline`**（否则闸门的 inline cost
//     会被慢体吃掉，两个热调用点退化成真实 CALL）。
//
// 真值表**顺序不可交换**（spec §5 逐行冻结）：
//  1. 政策域 hasOrgs==false（无任何 active 成员）⇒ (0,true) 个人；
//  2. 非成员 / use_org_balance=false ⇒ (0,true) 个人；
//  3. orgActive==false（kill switch，**政策域单一产出方**）/ 无钱包 / balance<=0 /
//     !BudgetGate ⇒ (0, fallback_personal)；
//  4. 其余 ⇒ (orgID,true)。
//
// 为什么 orgActive 只来自政策域：kill switch 与倍率权益必须同源（双源会在边界上
// 分叉：一个说禁用、一个说可用），所以资金域装载 SQL 不装 status。
//
// 为什么资金域视图为 nil 时对成员 fail-closed（(0,false) ⇒ 402）：视图 nil 只可能
// 是启动首载失败（启动装配期同步首载；稳态失败保留旧视图）。此时「这个成员用不用
// 组织余额」未知——fail-open 会**静默扣成员个人余额**（违反 fallback_personal=false
// 的语义，是 review-funds S2 的原样复现），所以宁可 402。非成员不走这条（第 1/2 行
// 已返回个人）。

import (
	"context"
	"sync/atomic"

	"github.com/is7qin/c3api/pkg/logx"
)

// orgFundMember 是资金域成员事实（装载期产物，热路径只读）。
//
// V1 成员身份 ≤1（`org_members_active_user` 部分唯一索引），但仍按**切片**装
// （形状与政策域 memberOrg 一致：放开多组织只需删部分唯一索引，热路径不用重开）。
type orgFundMember struct {
	orgID            int64
	useOrgBalance    bool
	fallbackPersonal bool
	spendLimitMillis int64
	spendUsedMillis  int64
}

// orgFundView 资金域快照（K6：**第三** atomic.Pointer，独立发布）。
//
//   - members：userID → 成员资金事实切片（use_org_balance / fallback / 额度两态）。
//   - wallets：orgID → *atomic.Int64 余额（毫分）。条目是原子指针：结算车道成功
//     后 `SetOrg` **原地 Store**（O(1) 零拷贝，10s 装载间隙的预检新鲜度靠它）。
//   - hasOrgs：「存在**任何**组织记录」的闸门（= 钱包表非空；钱包行恒存在 ⇒ 任何
//     组织都有一行）。**不得收窄成「存在 active 组织」**：组织全部 disabled 时
//     存量未结算的 org 行仍必须由 org 车道消费，否则它们既不被用户车道取
//     （`payer_kind IS NULL` 正面白名单）也无车道可走 ⇒ 永久滞留。
type orgFundView struct {
	members map[int64][]orgFundMember
	wallets map[int64]*atomic.Int64
	hasOrgs bool
}

// ResolvePayer 付款主体决议（每请求恰一次：guardPipeline → reqMeta.payerID）。
// (0,true)=个人付款；(orgID,true)=组织付款；(*,false)=必须组织但不可用（402，
// 免费倍率照常放行——那一路由调用方先判倍率）。
func (b *Balances) ResolvePayer(userID int64) (int64, bool) {
	if !b.hasOrgs() {
		return 0, true
	}
	return b.resolvePayerSlow(userID)
}

// hasOrgs 政策域闸门（一次 atomic load + nil 检查 + bool 读）。
func (b *Balances) hasOrgs() bool {
	m := b.mult.Load()
	return m != nil && m.hasOrgs
}

//go:noinline
func (b *Balances) resolvePayerSlow(userID int64) (int64, bool) {
	m := b.mult.Load()
	if m == nil {
		return 0, true
	}
	ms := m.memberOrg[userID]
	if len(ms) == 0 {
		return 0, true // 非成员：个人付款（今天的行为）
	}
	v := b.fund.Load()
	if v == nil {
		// 首载失败/未完成：成员的组织付款可用性未知 ⇒ fail-closed（见包注释）。
		return 0, false
	}
	fm := v.members[userID]
	if len(fm) == 0 {
		return 0, true // 政策域说是成员但资金域没有（装载竞态/数据损坏）：按个人
	}
	// 逐条成员身份求值（V1 长度 ≤1；多组织放开后顺序即装载序）。
	// **所有身份都不可用时的兜底也必须走 fallback_personal**：kill switch 的
	// 回落语义与「无钱包/余额<=0/额度用尽」三种不可用同权（spec §5 第 3 行）。
	var fallback bool
	matched := false
	for i := range ms {
		for j := range fm {
			if fm[j].orgID != ms[i].OrgID {
				continue
			}
			matched = true
			fallback = fm[j].fallbackPersonal
			// 行序不可交换（spec §5 冻结：成员/开关 → orgActive → 钱包/余额/额度）：
			// 「成员显式不用组织余额」必须在 kill switch **之前**判——它是成员的付款
			// 选择权，与组织是否 disabled 无关。反序的后果：disabled 组织 + 成员从未开
			// 过组织余额（默认 false）+ fallback_personal=false 会返回 (0,false) ⇒ 402，
			// 而 spec 要求个人付款放行（kill switch 只该停组织付款，不该停这些成员的
			// 个人付款；P3 真库裁决 P1-1）。
			if !fm[j].useOrgBalance {
				return 0, true // 成员显式不用组织余额 ⇒ 个人
			}
			if !ms[i].OrgActive {
				continue // kill switch：政策域单一产出方，资金域不装 status
			}
			wal, ok := v.wallets[ms[i].OrgID]
			if !ok {
				continue // 无钱包（数据损坏）
			}
			if wal.Load() <= 0 {
				continue
			}
			if !BudgetGate(fm[j].spendLimitMillis, fm[j].spendUsedMillis) {
				continue
			}
			return ms[i].OrgID, true
		}
	}
	if !matched {
		return 0, true // 政策域与资金域没有同一组织（装载竞态）：按个人
	}
	// 组织存在但不可用（disabled / 无钱包 / balance<=0 / 额度用尽）⇒ 回落语义。
	return 0, fallback
}

// BudgetGate 成员额度判据（K8，**唯一实现**）：limit==0 = 不限；>0 = used 必须
// 严格小于 limit（在途允许超额：预检读快照，新鲜度 = 装载周期 10s + 结算 lag）。
func BudgetGate(limit, used int64) bool { return limit == 0 || used < limit }

// SetOrg 结算后定向刷新单组织钱包余额（org 车道 applySettlement 调用）：
// 命中条目原地 Store（O(1) 零拷贝）。缺失条目忽略（未装载的组织 = 快照不含它，
// 下次 10s 装载收敛；绝不 panic、更不回落成员个人）。
//
// **不得**改写成 Balances.Set：org id 与 user id 是两个命名空间，同号会污染
// 个人余额快照（review-funds A3，P3 硬门 TestSetOrgDoesNotPolluteUserBalance）。
func (b *Balances) SetOrg(orgID, balance int64) {
	v := b.fund.Load()
	if v == nil {
		return
	}
	if e := v.wallets[orgID]; e != nil {
		e.Store(balance)
	}
}

// HasOrgs 组织车道门控（`consumeBatchFiltered` 第三个 phase）：**存在任何组织
// 记录** ⇒ 可能有 payer_kind='org' 的未结算行。一次 atomic load；未启用组织
// （无钱包行）⇒ 整段跳过（未使用零成本）。
func (b *Balances) HasOrgs() bool {
	v := b.fund.Load()
	return v != nil && v.hasOrgs
}

// orgFundKick 触发资金域异步重载（非阻塞、单槽合并）：调用方是
// ReloadMultipliers（KindMultipliers ≤200ms 通路：成员开关/额度改动经管理面写后
// 走同一条失效，装载延迟因此 ≤200ms 而不是 10s）。
func (b *Balances) orgFundKick() {
	select {
	case b.fundKick <- struct{}{}:
	default: // 已有待处理触发：合并
	}
}

// RequestOrgFundReload 供装载 worker 之外的通路显式请求一次资金域重载（非阻塞）。
func (b *Balances) RequestOrgFundReload() { b.orgFundKick() }

// ReloadOrgFunds 资金域全量重载（**唯一写者 = OrgFundLoader 独立 goroutine**；
// 启动装配期允许显式同步调一次首载，此后只有该 goroutine 写）。
//
// 两路（成员 / 钱包）都成功才整体换新；任一路失败 ⇒ WARN + 保留旧视图，**绝不**
// 冻结/影响用户余额快照发布（K6：两域互不阻断）。发布单元内两路必须同源：成员
// 与钱包拼成半新半旧的视图比整份旧值更危险。
func (b *Balances) ReloadOrgFunds(ctx context.Context) error {
	members, err := b.loader.LoadOrgFunds(ctx)
	if err != nil {
		b.log.Warn("org fund member snapshot reload failed; keeping previous view", logx.Error(err))
		return err
	}
	walletBal, err := b.loader.LoadOrgWallets(ctx)
	if err != nil {
		b.log.Warn("org wallet snapshot reload failed; keeping previous view", logx.Error(err))
		return err
	}
	view := &orgFundView{
		members: make(map[int64][]orgFundMember, len(members)),
		wallets: make(map[int64]*atomic.Int64, len(walletBal)),
		// 「任何组织记录」的见证 = 钱包表非空（钱包行恒存在）。members 兜底是为了
		// 测试夹具/半构造数据：有成员即证明有组织，同样必须让 org lane 跑。
		hasOrgs: len(walletBal) > 0 || len(members) > 0,
	}
	for _, m := range members {
		view.members[m.UserID] = append(view.members[m.UserID], orgFundMember{
			orgID:            m.OrgID,
			useOrgBalance:    m.UseOrgBalance,
			fallbackPersonal: m.FallbackPersonal,
			spendLimitMillis: m.SpendLimitMillis,
			spendUsedMillis:  m.SpendUsedMillis,
		})
	}
	for orgID, bal := range walletBal {
		e := &atomic.Int64{}
		e.Store(bal)
		view.wallets[orgID] = e
	}
	b.fund.Store(view)
	return nil
}
