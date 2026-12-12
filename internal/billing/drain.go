// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package billing

// drain.go 排空消费机制面（v2 三车道拓扑 + P3 的 org 第三个 phase，
// spec-f2opt-settlement §〇-b；spec 2026-12-12-org-shared-balance §7 K7；桶级并行）：
// 每轮顺序执行 Balance 结算 → Temp FEFO 结算 → **org 结算（HasOrgFunds 门控）** →
// 零价批纯标记。车道 batch 谓词互斥（NOT-IN / IN temp-active / payer_kind='org'）
// → 同用户同周期不跨车道（跨道并行即成环）；车道内 K 桶并行
// （settleLaneParallel——用户两车道桶谓词 COALESCE(user_id,0)%K=i，org 车道
// payer_id%K=i；桶间 uid/oid 集合不相交 → 行锁集不相交，无死锁构造性保证）。
// 周期编排（锁/节流/Close 协议）见 flusher.go；结算语句本体见
// repository.BillingRepo.SettleBalanceBatch/SettleFefoBatch/SettleOrgBatch。
//
// **org 是既有 drain 循环里的第三个 phase，不是第二个循环**（K7 冻结）：共用
// 在途屏障/失败抑制/批控制器族/lag 观测，`HasOrgFunds()==false` 时整段跳过（一次
// atomic load）⇒ 未启用组织零成本；禁止新起任何 drain 循环。

import (
	"context"
	"sync"
	"time"

	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/internal/worker"
	"github.com/is7qin/c3api/pkg/logx"
)

// drainCycleBudget 单消费周期内排空循环的时间预算（D 面）：
// 持续到达下零价行持续供进度会使单周期无界持有会话级 advisory lock 与
// flushMu——refreshT 停摆 → Balances.Reload 停摆 → 新用户预检快照缺失
// 402（guardPipeline 预检 fail-closed）。预算到期收尾本周期，剩余积压保持
// unbilled 由下一 tick 续排（RestartConvergence 收敛语义不变）；最坏超出 =
// 单批时长。var（非 const）：测试注入；<=0 = 禁用预算。
var drainCycleBudget = 500 * time.Millisecond

// drainLoop 排空式消费（失败闭合）：循环 三车道消费 直至零进展、
// 周期预算到期或 ctx.Err()——失败闭合要求失败 lane/bucket 在本周期内不再重试
// （下周期 ticker 重试），健康桶继续独立提交。
func (f *Flusher) drainLoop(ctx context.Context) int64 {
	deadline := time.Now().Add(drainCycleBudget)
	var (
		drained       int64
		failedBalance [settleParallelism]bool
		failedFefo    [settleParallelism]bool
		failedOrg     [settleParallelism]bool
	)
	for ctx.Err() == nil {
		n := f.consumeBatchFiltered(ctx, &failedBalance, &failedFefo, &failedOrg)
		if n == 0 {
			return drained // 三车道全零进展：本周期收尾（不空转）
		}
		drained += n
		if drainCycleBudget > 0 && time.Now().After(deadline) {
			return drained // 预算到期：让位 ticker/refreshT，剩余积压下一 tick 续排
		}
	}
	return drained
}

// settleParallelism 桶级并行度（架构裁决：K 由本编排层持有——仓库
// 方法保持 policy-free）：每车道 K 个 goroutine 各自独立 tx/独立连接并发执行
// 同一结算语句的不同桶。K=4 起步（实测单语句串行是天花板——语句内 CTE 串行
// 执行，并行只能来自桶间）。
const settleParallelism = 4

// settleFn 单车道结算面签名（LedgerStore.SettleBalanceBatch/SettleFefoBatch
// 共形：ctx, limit, k, bucket）。
type settleFn func(context.Context, int, int, int) (domain.SettlementSummary, error)

// consumeBatchFiltered 失败闭合：同 consumeBatch 但传入周期内已失败桶集合——
// 失败桶在本周期内不再重试（下周期重试），健康桶继续。
//
// org 车道是**第三个 phase**（K7）：`HasOrgFunds()` 一次 atomic load 门控——没有组织
// 记录时整段跳过（未启用 = 零 SQL、零 goroutine）。**不得**收窄成「存在 active 组织」：
// 组织全部 disabled 时，禁用前产生的未结算 org 行仍必须被消费，否则它们既不在
// 用户两车道（`payer_kind IS NULL` 正面白名单）也无车道可走 ⇒ 永久滞留顶住游标。
//
// 门控的 nil 与「真空」必须可区分（AX4）：
//   - 视图已装载 + 无组织记录 ⇒ 未启用，正常路径，静默跳过；
//   - 视图**从未装载**（nil：首载失败/worker 未起）⇒ org 车道停摆，打**一次** WARN
//     并置边沿（不每周期刷屏），视图装载成功后复位。
func (f *Flusher) consumeBatchFiltered(ctx context.Context, failedBalance, failedFefo, failedOrg *[settleParallelism]bool) int64 {
	var drained int64
	drained += f.settleLaneParallel(ctx, "balance", f.store.SettleBalanceBatch, f.balanceCtl, failedBalance)
	drained += f.settleLaneParallel(ctx, "fefo", f.store.SettleFefoBatch, f.fefoCtl, failedFefo)
	switch {
	case f.bal == nil:
		// 未装配余额快照（测试/降级）：org 车道不可达，历史行为保持。
	case f.bal.HasOrgFunds():
		f.orgLaneStalled.Store(false)
		drained += f.settleOrgLaneParallel(ctx, failedOrg)
	case !f.bal.OrgFundViewLoaded() && f.orgLaneStalled.CompareAndSwap(false, true):
		// 资金域视图 nil ⇒ 无法判断「是否有组织记录」，org 行会一直不结算。
		// 这不是未启用（真空），是停摆：唯一信号只在这里，必须打出来（一次）。
		f.log.Warn("billing org settle lane stalled: org fund snapshot never loaded (nil view); payer_kind='org' rows stay unbilled until the next successful load")
	}
	drained += f.sweepZeroCost(ctx)
	return drained
}

// settleLaneParallel 单车道 K 桶并行结算（失败闭合）：K
// goroutine 各自调用 settle(ctx, ctl.limit(), K, i)（i=0..K-1，独立 tx/连接），
// 批规模取本车道专用控制器当前值，调用后 observe 反馈。failed 非 nil 时跳过本
// 周期已失败桶（不重试，下周期重试）；失败桶按 lane/bucket 粒度 Warn（可观测
// 性：lane, bucket, retry_scope=next_cycle, error）。WaitGroup 全量收敛后合并
// summary；成功桶照常 applySettlement，失败桶零贡献且记录到 failed 集合。
func (f *Flusher) settleLaneParallel(ctx context.Context, lane string, settle settleFn, ctl *batchController, failed *[settleParallelism]bool) int64 {
	var (
		wg    sync.WaitGroup
		mu    sync.Mutex
		total domain.SettlementSummary
	)
	for bucket := range settleParallelism {
		if failed != nil && (*failed)[bucket] {
			continue
		}
		wg.Add(1)
		go func(bucket int) {
			defer wg.Done()
			defer worker.CatchPanic("billing-bucket", f.log)
			lim := ctl.limit()
			t0 := time.Now()
			s, err := settle(ctx, lim, settleParallelism, bucket)
			ctl.observe(time.Since(t0), err, s.BatchRows >= int64(lim))
			mu.Lock()
			defer mu.Unlock()
			if err != nil {
				if failed != nil {
					failed[bucket] = true
				}
				if ctx.Err() == nil {
					f.log.Warn("billing settle lane failed",
						logx.String("lane", lane),
						logx.Int("bucket", bucket),
						logx.String("retry_scope", "next_cycle"),
						logx.Error(err))
				}
				return
			}
			total.Marked += s.Marked
			total.BatchRows += s.BatchRows
			total.DebitedUsers += s.DebitedUsers
			total.ForcedUsers += s.ForcedUsers
			total.Quarantined += s.Quarantined
			total.Balances = append(total.Balances, s.Balances...)
			total.BalanceWarnings = append(total.BalanceWarnings, s.BalanceWarnings...)
		}(bucket)
	}
	wg.Wait()
	f.applySettlement(total)
	return total.Marked
}

// settleOrgLaneParallel org 车道 K 桶并行结算（失败闭合；与 settleLaneParallel
// 同构，唯一差异是**独立 summary 类型 + SetOrg**——K7 冻结：org id 绝不进
// Balances.Set，否则同号 user 的个人余额快照被污染）。
func (f *Flusher) settleOrgLaneParallel(ctx context.Context, failed *[settleParallelism]bool) int64 {
	var (
		wg    sync.WaitGroup
		mu    sync.Mutex
		total domain.OrgSettlementSummary
	)
	for bucket := range settleParallelism {
		if failed != nil && (*failed)[bucket] {
			continue
		}
		wg.Add(1)
		go func(bucket int) {
			defer wg.Done()
			defer worker.CatchPanic("billing-bucket", f.log)
			lim := f.orgCtl.limit()
			t0 := time.Now()
			s, err := f.store.SettleOrgBatch(ctx, lim, settleParallelism, bucket)
			f.orgCtl.observe(time.Since(t0), err, s.BatchRows >= int64(lim))
			mu.Lock()
			defer mu.Unlock()
			if err != nil {
				if failed != nil {
					failed[bucket] = true
				}
				if ctx.Err() == nil {
					f.log.Warn("billing settle lane failed",
						logx.String("lane", "org"),
						logx.Int("bucket", bucket),
						logx.String("retry_scope", "next_cycle"),
						logx.Error(err))
				}
				return
			}
			total.Marked += s.Marked
			total.BatchRows += s.BatchRows
			total.Quarantined += s.Quarantined
			total.BudgetedMembers += s.BudgetedMembers
			total.ArrearsLogged += s.ArrearsLogged
			total.Wallets = append(total.Wallets, s.Wallets...)
		}(bucket)
	}
	wg.Wait()
	f.applyOrgSettlement(total)
	return total.Marked
}

// applyOrgSettlement org 车道成功收尾：(orgID,balance_after) 对 SetOrg 定向刷新
// 钱包快照（O(1) 原地 Store——10s 装载间隙的预检新鲜度）；幽灵行（钱包行缺失 =
// 数据损坏）计数 + WARN，**绝不**回落成员个人余额（标记行已 billed，欠款记在
// receivables 的差额上——但钱包行不存在时连应收都无处记，所以只可能是损坏）。
func (f *Flusher) applyOrgSettlement(s domain.OrgSettlementSummary) {
	for _, w := range s.Wallets {
		f.bal.SetOrg(w.OrgID, w.Balance)
	}
	if s.Quarantined > 0 {
		f.quarantined.Add(s.Quarantined)
		f.log.Warn("billing settle: org wallet rows missing, rows marked without deduction (data damage)",
			logx.Int64("rows", s.Quarantined))
	}
	if s.ArrearsLogged > 0 {
		f.log.Debug("billing settle: org arrears logged",
			logx.Int64("rows", s.ArrearsLogged))
	}
}

// applySettlement 结算成功收尾：(uid,balance_after) 对定向刷新余额快照（O(1)
// 原地 Store——10s Reload 间隙预检新鲜度）；幽灵/隔离行计数 +
// Warn（毒用户不卡游标）。
func (f *Flusher) applySettlement(s domain.SettlementSummary) {
	for _, p := range s.Balances {
		f.bal.Set(p.UserID, p.Balance)
	}
	if f.warningSink != nil {
		for _, event := range s.BalanceWarnings {
			f.warningSink.TrySubmit(event)
		}
	}
	if s.Quarantined > 0 {
		f.quarantined.Add(s.Quarantined)
		f.log.Warn("billing settle: rows marked without deduction",
			logx.Int64("rows", s.Quarantined))
	}
}

// sweepZeroCost 零价批车道（§〇-b 车道 3）：取批余量中 cost<=0 行一次
// MarkBilledBulk 纯标记。cost>0 行忽略（两结算车道的后续窗口取批——本车道只
// 吃免费行，绝不越权标记未扣费行）。
func (f *Flusher) sweepZeroCost(ctx context.Context) int64 {
	rows, err := f.store.FetchUnbilledBatch(ctx, fetchBatchLimit)
	if err != nil {
		if ctx.Err() == nil {
			f.log.Warn("billing cursor fetch failed", logx.Error(err))
		}
		return 0
	}
	var zeroIDs []int64
	for _, r := range rows {
		if r.Cost <= 0 {
			zeroIDs = append(zeroIDs, r.ID)
		}
	}
	if len(zeroIDs) == 0 {
		return 0
	}
	if err := f.store.MarkBilledBulk(ctx, zeroIDs); err != nil {
		if ctx.Err() == nil {
			f.log.Warn("billing cursor zero-cost mark failed", logx.Error(err))
		}
		return 0
	}
	return int64(len(zeroIDs))
}
