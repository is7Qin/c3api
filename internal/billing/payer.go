// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package billing

// payer.go 付款主体决议（spec 2026-12-12-org-shared-balance §5 K4，P3）：
// **全仓唯一实现**——proxy / service / handler 禁止复制这段真值表。
//
// 结构是性能与安全两件事的交叉点：
//   - `ResolvePayer` 是一条**可内联的薄闸门**（一次 atomic load + nil/布尔判定）：
//     无组织部署每请求约 1ns、零分配、零 DB（K13 实测）；
//   - 慢体 `resolvePayerSlow` 才做 3 次 map 读（政策域 1 读 memberOrg + 资金域
//     2 读 members/wallets），**必须 `//go:noinline`**（否则闸门的 inline cost
//     会被慢体吃掉，两个热调用点退化成真实 CALL）。
//
// 真值表**顺序不可交换**（spec §5 逐行冻结）：
//  1. 政策域已装载且 hasOrgPolicy==false（无任何 active 成员）⇒ (0,true) 个人；
//  2. 非成员 / use_org_balance=false ⇒ (0,true) 个人；
//  3. orgActive==false（kill switch，**政策域单一产出方**）/ 无钱包 / balance<=0 /
//     !BudgetGate ⇒ (0, fallback_personal)；
//  4. 其余 ⇒ (orgID,true)。
//
// 为什么政策域只来自政策指针：kill switch 与倍率权益必须同源（双源会在边界上
// 分叉：一个说禁用、一个说可用），所以资金域装载 SQL 不装 status。
//
// 两个「视图未装载」的失败面（AX4 的同一事实、两种后果，都被这里收口）：
//   - **政策域从未装载成功**（首载失败/未装配，`mult==nil` 或 `!policyLoaded`）：
//     它是「谁付钱」的判据，绝不能把「政策域空」读成「没有组织」⇒ 成员被静默按
//     个人扣费（S-N2 形态）。首载失败由启动装配期 `ReloadMultipliersStrict`
//     fail-fast 拒绝启动；这里再加一道 fail-closed：政策域未装载 + 资金域已证明
//     该用户是成员 ⇒ (0,false) ⇒ 402。
//   - **资金域视图 nil**（首载失败/未完成）：成员用不用组织余额未知 ⇒ fail-closed
//     (0,false)（fail-open 会静默扣成员个人余额）。非成员不走这条（第 1/2 行已
//     返回个人）。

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
//   - wallets：orgID → *atomic.Int64 余额（单位）。条目是原子指针：结算车道成功
//     后 `SetOrg` **原地 Store**（O(1) 零拷贝，10s 装载间隙的预检新鲜度靠它）。
//   - hasOrgFunds：「存在**任何**组织记录」的闸门（= 钱包表非空；钱包行恒存在 ⇒
//     任何组织都有一行）。**不得收窄成「存在 active 组织」**：组织全部 disabled 时
//     存量未结算的 org 行仍必须由 org 车道消费，否则它们既不被用户车道取
//     （`payer_kind IS NULL` 正面白名单）也无车道可走 ⇒ 永久滞留。
//
// 与政策域的命名对照（AX4）：政策域谓词是 `hasOrgPolicy`（有 active 成员），
// 资金域谓词是 `HasOrgFunds`（有任何组织记录）——两者**语义相反**且都挂在
// *Balances 上，曾经同名（hasOrgs/HasOrgs）只差大小写，是"合并两个重复方法"就会
// 把 org 车道收窄成 active 组织的危险源。
type orgFundView struct {
	members     map[int64][]orgFundMember
	wallets     map[int64]*atomic.Int64
	hasOrgFunds bool
}

// ResolvePayer 付款主体决议（每请求恰一次：guardPipeline → reqMeta.payerID）。
// (0,true)=个人付款；(orgID,true)=组织付款；(*,false)=必须组织但不可用（402，
// 免费倍率照常放行——那一路由调用方先判倍率）。
func (b *Balances) ResolvePayer(userID int64) (int64, bool) {
	m := b.mult.Load()
	if m == nil || !m.policyLoaded {
		// 政策域**从未成功装载**：不能读成「没有组织」（见包注释）。
		return b.resolvePayerPolicyUnloaded(userID)
	}
	if !m.hasOrgPolicy {
		return 0, true
	}
	return b.resolvePayerSlow(userID)
}

// resolvePayerPolicyUnloaded 政策域未装载（nil 视图或 policyLoaded==false）时的
// 保守决议。
//
// 资金域已装载且证明该用户是组织成员 ⇒ 政策域（倍率/kill switch/是否已开启组织
// 余额）未知，**不可**按个人静默扣费 ⇒ (0,false) 402；两个域都未装载时没有任何
// 组织证据（无组织部署的首个请求窗口）⇒ 保持个人付款（既有的 fail-open 语义）。
//
// 生产上首载失败已被 `ReloadMultipliersStrict` 的启动 fail-fast 拦住，这条是
// 结构性兜底：任何绕过启动装配的构造（测试/未来热重载）都不会静默扣错主体。
//
//go:noinline
func (b *Balances) resolvePayerPolicyUnloaded(userID int64) (int64, bool) {
	v := b.fund.Load()
	if v == nil {
		return 0, true
	}
	if len(v.members[userID]) > 0 {
		return 0, false
	}
	return 0, true
}

//go:noinline
func (b *Balances) resolvePayerSlow(userID int64) (int64, bool) {
	m := b.mult.Load()
	if m == nil || !m.policyLoaded {
		// 与 ResolvePayer 的未装载分支同义（保留防御：慢体可被测试直接调用）。
		return b.resolvePayerPolicyUnloaded(userID)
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

// HasOrgFunds 组织车道门控（`consumeBatchFiltered` 第三个 phase）：**存在任何组织
// 记录** ⇒ 可能有 payer_kind='org' 的未结算行。一次 atomic load；未启用组织
// （无钱包行）⇒ 整段跳过（未使用零成本）。
//
// 注意与政策域的 `hasOrgPolicy`（有 active 成员）语义**相反**：两者曾同名
// （hasOrgs/HasOrgs）只差大小写，见 orgFundView 注释（AX4 重命名的原因）。
func (b *Balances) HasOrgFunds() bool {
	v := b.fund.Load()
	return v != nil && v.hasOrgFunds
}

// OrgFundViewLoaded 资金域视图是否**已成功装载**（nil 与「装载后确无组织」的区分器）：
//   - false + HasOrgFunds==false ⇒ 从未装载（首载失败/worker 未起）——org 车道
//     「停摆」而非「未启用」，drain 打一次 WARN（不刷屏）；
//   - true  + HasOrgFunds==false ⇒ 真空（无任何组织记录），未启用零成本，不告警。
//
// 与 OrgFundLoader.Stats() 互补：Stats 给装载尝试/失败/最后成功时间，本方法给
// 「当前视图是否存在」这个读侧事实。
func (b *Balances) OrgFundViewLoaded() bool { return b.fund.Load() != nil }

// orgFundKick 触发资金域异步重载（非阻塞、单槽合并）：调用方是
// ReloadMultipliers（KindMultipliers ≤200ms 通路：成员开关/额度改动经管理面写后
// 走同一条失效，装载延迟因此 ≤200ms 而不是 10s）与 RequestOrgFundReload（管理面
// 钱包写后，AX5）。
func (b *Balances) orgFundKick() {
	select {
	case b.fundKick <- struct{}{}:
	default: // 已有待处理触发：合并
	}
}

// RequestOrgFundReload 供装载 worker 之外的通路显式请求一次资金域重载（非阻塞、
// 单槽合并）。两个生产调用方：
//   - service.orgWalletWrite（钱包 credit/debit/write_off 提交成功后，AX5：把
//     「充值后 ≤10s 仍 402」收敛到一次装载）；
//   - ReloadMultipliers（政策写失效 ≤200ms，内部走 orgFundKick）。
//
// 真正的写者仍是 OrgFundLoader goroutine（K6 单写者纪律不变）。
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
		hasOrgFunds: len(walletBal) > 0 || len(members) > 0,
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
