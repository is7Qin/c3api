// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package billing

// batch_controller.go 结算批规模自适应控制（safe_batch = 时间预算 / 实测每行成本）：
// 固定大批次的生产事故——50000 行/批在千万行脏可见性地图上单语句 >settleTimeout(10s)
// → 结算失败时保持 unbilled、由编排层下周期重放。控制器以实测语句时长反馈调节批规模：
// 快且满批（d < 预算/3 且 BatchRows ≥ lim，健康余量 ≥3 倍 + 需求饱和证据）倍增
// 逼近吞吐上限、慢减半退避（不门控——DB 慢是真信号）、超时立即减半、他错保持
// （错误归因不明时不盲调）。v2 满批门控（spec-adaptive-batch-v2）：快但未满批 =
// 需求不足的伪健康信号，保持不倍增——消灭排空尾段空批棘轮。稳态落在预算边界
// 附近：单批时长 ≈ budget/3
// ≈ 2.7s（对比 8000 定批的 1.3-2.6s）。硬上界澄清：单语句由 repo settleTimeout
// (10s) 兜底而非本预算——控制器是事后反应者，首个超预算语句仍会跑满到超时；
// 且 consumeBatch 含双车道顺序执行，最坏一轮超出 ≈ 2×settleTimeout+sweep。
// 真正的收益在自愈性：数据变慢时自动折半逼近安全批，而非固定值静默滑向停摆
// ——与 drainCycleBudget 的「预算到期收尾、剩余积压下周期续排」语义兼容（drain.go）。

import (
	"context"
	"errors"
	"sync"
	"time"
)

const (
	// settleTimeBudget 批控时间预算 = 0.8 × repository.settleTimeout（10s，
	// internal/repository/billing_repo.go:30）。跨包耦合刻意不导出——复制常量
	// 并以此注释锚定；repo 端调整超时须同步复核本值。
	settleTimeBudget = 8 * time.Second
	// maxBatchLimit 倍增封顶（8000 种子的 8 倍上限——防病态快路径无界膨胀）。
	maxBatchLimit = 64000
	// orgMaxBatchLimit org 车道**独立批上限**（spec §7：64000 行批在 org 车道 =
	// 10–21s 持锁 > lock_timeout=5s ⇒ 热 org 转账确定性失败）。控制器仍在
	// [500,8000] 内自适应，只是封顶比用户车道低一个数量级。
	orgMaxBatchLimit = 8000
	// fefoMaxBatchLimit FEFO 车道**独立批上限**（spec subscription-reports §4.4 /
	// 设计 v14 §5.6 的容量算术：FEFO 语句含窗口函数 + 行级条件更新，每行成本系统性
	// 高于余额车道；64000 行批 ≈ 10–21s **持锁** > 别的结算事务的 lock_timeout=5s）。
	// 与 org 车道同值的理由不是"照抄"，是两条车道的持锁算术同级：8000 行 ≈
	// 1.3–2.6s（flusher.go 的 settleBatchLimit 注释实测）。控制器仍在 [500,8000]
	// 内自适应（倍增路径对 FEFO 因此是 no-op，只有减半生效——刻意的）。
	fefoMaxBatchLimit = 8000
	// minBatchLimit 减半托底（保底吞吐下限——防反复减半归零饿死游标）。
	minBatchLimit = 500
)

// batchController 结算批规模控制器（Flusher 私有态）：cur 当前批规模，mu 保护
// ——settleLaneParallel 的 K 个桶 goroutine 并发 limit()/observe()。
type batchController struct {
	mu  sync.Mutex
	cur int
	// max 本车道的倍增/衰减封顶（用户两车道 = maxBatchLimit；org 车道 =
	// orgMaxBatchLimit）。下限恒 minBatchLimit。
	max int
}

// newBatchController 构造用户车道控制器（种子 settleBatchLimit，封顶 maxBatchLimit）。
// 指针返回——内含互斥量不可拷贝。
func newBatchController() *batchController {
	return &batchController{cur: settleBatchLimit, max: maxBatchLimit}
}

// newOrgBatchController 构造 org 车道控制器（同种子 8000，封顶 orgMaxBatchLimit
// = 8000 ⇒ observe 的倍增路径对 org 车道实际是 no-op，只有减半生效——这是刻意的：
// org SQL 每行成本（钱包行锁 + 成员额度空探针）比用户车道高）。
func newOrgBatchController() *batchController {
	return &batchController{cur: settleBatchLimit, max: orgMaxBatchLimit}
}

// newFefoBatchController 构造 FEFO 车道控制器（同种子 8000，封顶 fefoMaxBatchLimit
// = 8000）。与 `newOrgBatchController` 结构相同、常量**各是各的**：两条车道的每行
// 成本来源不同（org = 钱包行锁 + 成员额度；FEFO = 窗口函数 + 行级条件更新），把上限
// 合并成一个常量会让「改一条车道」静默改另一条。
//
// **不改** `newBatchController`：用户两条车道（Balance/FEFO）此前共用一个构造器，
// 给 FEFO 独立封顶的最小改动是新增构造器 + 一个调用点（`flusher.go` 的 `fefoCtl`），
// 余额车道的 [500,64000] 自适应行为逐字不变。
func newFefoBatchController() *batchController {
	return &batchController{cur: settleBatchLimit, max: fefoMaxBatchLimit}
}

// limit 当前批规模。
func (c *batchController) limit() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.cur
}

// observe 反馈一次结算观测（d = 单车道单桶整次 settle 调用时长，err = 其错误，
// subscribed = 该语句用满限额即 summary.BatchRows ≥ lim——受 LIMIT 约束恒 ≤lim，
// 等号 ⟺ 需求饱和）：超时立即减半（errors.Is 全链匹配包装，唯一收缩触发器）；
// 成功快且满批倍增逼近吞吐上限——快而未满批是需求不足的伪健康信号（空批棘轮
// 回归钉），保持不倍增；慢成功保持不收缩（v2.1，spec §八：d(L)=F+c·L 固定成本
// 主导时 d(500)≈d(64000)，slow→halve 是误归因、吞吐 ∝ L 崩溃）；其他错误保持
// 现状。调用方无需持锁。
func (c *batchController) observe(d time.Duration, err error, subscribed bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		c.cur /= 2 // 超时即减半，与时长/满批无关（重试恒超时 = 停摆前兆）
	case err == nil && d < settleTimeBudget/3 && subscribed:
		c.cur *= 2 // 满批且快：需求饱和 + 健康余量 → 倍增逼近吞吐上限
	}
	// default：他错保持；慢成功保持（v2.1）；或快但未满批 = 需求不足伪健康 → 保持
	if c.cur < minBatchLimit {
		c.cur = minBatchLimit
	} else if c.cur > c.max {
		c.cur = c.max
	}
}
