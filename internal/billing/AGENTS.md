# internal/billing — 计费核心（纯函数 + 快照 + 游标消费者）

> 根 `AGENTS.md` 覆盖项目级约定；`internal/AGENTS.md` 是分层地图。扣费链路的**端到端**走向见根
> `WHERE TO LOOK` 的"扣费链路"一行；本文件只讲本包的边界与不变量。

## 职责 / 入口

| 文件 | 导出面 |
|---|---|
| `cost.go` | `CostFromResolvedCacheTTL`（5m/1h 分价，唯一 token 成本入口）/ `CallCostFromResolved` / `ImageCostFromResolved` / `NormalizeTier` / `Tier`（**纯函数**，无状态） |
| `balances.go` | `Balances`（`atomic.Pointer` 整表换的快照，热路径零锁零分配）、`BalanceLoader`（数据源窄接口）、`Wallet`（`Balance` + `Credit` 两分量的**匿名结构体别名**，见下）、`SpendableOf`（可花判据）、`AssignmentKey`（**别名**，见下）、`NewBalances` |
| `flusher.go` | `Flusher`（批量扣费消费者）、`FlushConfig`、`LedgerStore`（游标消费端口） |
| `drain.go` / `batch_controller.go` | 排空与批次控制 |
| `balance_warning.go` | `BalanceWarningSink`（余额告警，经 `internal/notification`） |
| `stats.go` / `image_usage.go` | 统计与图片用量 |
| `temp_reclaim.go` | `TempReclaimWorker`（孤儿授信回收，`Name()=="temp-reclaim"`）、`TempReclaimConfig`、`TempReclaimStats`、`TempBalanceReclaimer`（窄端口，见「孤儿授信回收」节） |

**扣费落库与请求路径分离**：请求路径只写 `usage_logs` 的出生定态，扣费由本包的游标消费者异步完成。

## 不变量

- **`CostFromResolvedCacheTTL` / `CallCostFromResolved` / `ImageCostFromResolved` 是纯函数**：给定价格快照 + 用量，输出成本。无 DB、无时钟、无全局状态
  ——这是它们能被单测穷举的前提。**不要**在里面读配置或打日志。
- **`Balances` 是只读快照**：条目是 `*walletEntry`（两 `atomic.Int64`：`balance` 与
  `credit`）——`Set` 定向刷新只动**余额**分量（原地 `Store` 到 `balance`；`credit` 只在
  `Reload` 写），**不**整表拷贝换指针。读侧走 atomic，零锁。
- **钱包快照两分量（spec `wallet-spendable`）：`Wallet{Balance, Credit}` = 余额 + 未过期授信**。
  `BalanceOf` 语义**不变**（只读 balance 分量）；请求期唯一「可花」判据是 `SpendableOf(uid)`
  = `balance + credit`（缺失条目 → `(0,false)`；命中但 ≤0 仍判拒）。`Set` 只写 balance 分量
  （结算回写 `users.balance` 的绝对值），**绝不覆盖 credit**（覆盖 = 一次扣费回写把只发授信
  的用户打成 402）。`Reload` 一次 `LoadWallets` 取回两分量（`Reload` 的总 SQL 条数仍 = 3：
  钱包 + 两个倍率装载，**不加**额外查询），装载失败保留旧快照、**不**半装载成 credit=0。
  **请求期不做过期判定**：授信在两次 Reload 之间过期时快照最多再把它算进可花
  ≤ `BalanceRefreshInterval`（10s）；结算侧 FEFO 的 `IN` 谓词
  （`billing_settle_sql.go:207-209`）在结算时刻**不再选中**过期行 ⇒ 该用户落余额车道
  （`:33-35`），余额不足时走 `forced` 透支（`:240-244`，`overdraft` 写点 `:259`）。
  这是设计已接受的诚实口径，别在请求路径加 `expires_at` 检查或按行过期。
- **C-5 已实测关闭（`-tags walletplan` 脚本，不进 CI 默认门）**：`LoadWallets` 的
  `LEFT JOIN + GROUP BY` 在 1k/100k/1M users × 1k/100k 在用授信六档（0022 部分索引在位）
  上的 `EXPLAIN (ANALYZE, BUFFERS)` 实测：100k users 档 19.7–61.9ms（旧形态
  `SELECT id, balance FROM users` 的 2.1–8.2×），1M users 档 160–201ms（2.2–2.7×）；
  全部档位在刷新预算内（100k 档 <200ms = 10s 窗口的 2%、1M 档 <2s = 20%）⇒ **按设计
  关闭 C-5，不降级**（不对授信分量降频刷新，仍单 SQL / 单发布者 / 单视图 / 一个指针）。
  跑法：`TEST_DATABASE_URL=<测试库> go test -tags walletplan ./internal/repository -run TestWalletPlanVerify -count=1 -v -timeout 40m`
  （`internal/repository/wallet_plan_verify_test.go`；谓词单一来源的 CI 门是
  `repository` 包的 `TestActiveGrantPredicateSingleSource`）。档位数字与 C-1/A11 事实见
  `internal/repository/AGENTS.md` 的「钱包装载与授信谓词」节。
- **`Wallet` 是匿名结构体别名，不是 defined type**：`type Wallet = struct{ Balance, Credit int64 }`。
  `billing` 不 import `internal/repository`（下一条），而仓库层也**不得** import `billing`
  （`internal/architecture/importgraph_test.go` 的 allow 矩阵；且 `billing` 内部测试 import
  `repository` 会构成测试环）⇒ 两侧各自声明同形别名靠 Go 类型同一性对齐
  （`*repository.Repository` 因此仍满足 `billing.BalanceLoader`）。改字段/改成 defined type
  会断——要么加跨包转换层（arch 门会红），要么破坏「billing 无 DB 依赖」。
- **`billing` 不 import `internal/repository`**：数据源经 `BalanceLoader` / `LedgerStore` 窄接口注入
  （方向固定：实现 → 契约）。这是它能保持无 DB 依赖的原因。
- **`AssignmentKey` 是 `domain.AssignmentKey` 的别名**（`type AssignmentKey = domain.AssignmentKey`）。
  它下沉到 `domain` 是因为**存储层要按这个二元组聚合**，不该为纯二元组反向依赖计费包（P4-c-2）。
  `alias_assert.go` 用**无转换赋值**钉住这个同一性——改名成 defined type 会立刻红。
- **计费扣费路径绝不发布 NOTIFY**（每 flush 即风暴）。见 `internal/notify`。
- **`CallCount` 是「按次单元」计数，不是图片数**（spec `hosted-tool-call-billing` v7）：
  `usage_logs.call_count = 图片张数 + Σ宿主工具调用（web_search/file_search/web_fetch）`，
  单价列 `price_per_call_millis` 存**生效均价**（`(分量 + units/2) / units`），不是某一类的价。
  因此它**不能**再被读成"图片数"：`AttemptUsage.CallCount` 仍是图片口径（未扩义），
  只有落库行是扩义后的值。快照有五种语义（纯图/纯工具/混合/免费/无价），见
  `internal/proxy/forward.go` `applyBilling` 的分支注释——改这里等于改对账口径。
- **缓存写按 TTL 分价（spec `2026-12-01-cache-ttl-billing`）**：
  `CostFromResolvedCacheTTL(rp, pt, ct, cr, cc5m, cc1h)` 是唯一分价实现（五分量
  各走自己的价，`clampToken` 防回绕，**全局末次一次取整**——逐分量 half-up 会把
  0.5+0.5 攒成 2）。**1h 价 nil = 未发布 → 回退 5m 价（收费，不是免费）；非 nil 0 =
  手工显式免费，不触发回退**；两价皆 nil → 该分量 0。旧的无 TTL 包装入口
  （cc1h 恒 0）已在 spec `2026-12-03-cache-ttl-perf` L1 删除，
  `CostFromResolvedCacheTTL` 是唯一入口（`cost_gate_test.go` AST 门钉住）。`applyBilling` 的快照走纯 helper
  `snapshotCacheWritePrices`（在 `internal/proxy/forward.go`）：纯 5m 行 = 价表
  指针别名（0 alloc），混合/纯 1h 行 = 生效均价（1 alloc）+ 1h 单价原值
  （nil→NULL；成本已回退时仍 NULL），两价皆 nil → 双 NULL（无价 ≠ 免费）。
  已知取舍（N4）：变体/分组折扣/tier 价**不作用于 1h 价**——混合行可能「5m 折后价 +
  1h 基础价」，快照两列不支持逐分量复算 cost，**Cost 权威**。回滚止血：
  `UPDATE price_entries SET cache_write_1h_per_m = cache_write_per_m`（恢复 BASE
  等价计费）或置 NULL（回退 5m）；**不要置 0**（显式免费会比 BASE 少收）。

## 双车道结算

`SettleBalanceBatch` / `SettleFefoBatch` 在 `internal/repository/billing_settle.go`：扣减 + `billed`
标记**同事务原子**（每窗口一次往返）。`runSettleStmt` 的 `marked == batch` 比对守卫 →
`errConcurrentMark`，堵"锁丢失导致双扣"。计数不齐 ⇒ 整事务回滚重放。

### 车道封顶（spec `subscription-reports` §4.4 / C-2 实测）

三条车道各有**独立**的批上限常量（控制器仍按自身 deadline 在 `[500, 上限]` 内自适应）：

| 车道 | 控制器构造 | 上限常量 | 值 |
|---|---|---|---|
| 用户余额（Balance） | `newBatchController()` | `maxBatchLimit` | 64000 |
| FEFO（Temp） | `newFefoBatchController()` | `fefoMaxBatchLimit` | **8000** |
| 组织（Org） | `newOrgBatchController()` | `orgMaxBatchLimit` | 8000 |

- **为什么 FEFO 要独立封顶**：自适应控制器只对**自身** `settleTimeout=10s` 的
  `DeadlineExceeded` 减半，对「别的结算事务的 `lock_timeout=5s`」结构性失明。FEFO 车道此前
  与余额车道共用 `newBatchController()`（上限 64000），一旦膨胀即长时间持锁。
  `newBatchController` 的**签名与既有调用点不改**（余额车道行为逐字不变）。
- **C-2 实测（`subscription_report_perf_test.go`，`//go:build perf`，真库 + 每侧独立克隆 +
  `ANALYZE`；单用户单行、单授信行、成本 100）**：
  - 1000 行：balance ≈ 44–47 ms（≈45 µs/行）、FEFO ≈ 29–114 ms（均值 72 ms）⇒ ≈1.6×；
  - 8000 行：balance ≈ 143–156 ms（≈19 µs/行）、FEFO ≈ 0.18–1.37 s（均值 0.80 s，
    多次运行区间 0.18–1.37 s）⇒ 1.3–5.9×（本机负载方差大）；
  - **8000 行的 FEFO 单批远低于 `lock_timeout=5s`**（最差观测 1.37 s）⇒ 封顶 8000 有实测依据；
  - 64000 行：单批 3.9 s（FEFO，一次）/ 8.1 s（balance，一次）/ 另一次 FEFO 5.2 s
    ⇒ **两条车道在 64000 都会跨越 5 s 线**，FEFO 不得继承 64000 的封顶。
  - 控制器收敛点（把实测喂给真实控制器）：FEFO 停在 **8000**（倍增路径对它是 no-op，
    只有减半生效）、余额车道可倍增到 16000（一次观测）→ 64000 上限不变。
  - 跑法：`TEST_DATABASE_URL=… go test -tags perf ./internal/billing -run TestFefoBatchPerf -count=1 -v`
    （`C3API_FEFO_PERF_ROWS=1000,8000,64000`、`C3API_FEFO_PERF_REPEATS=n` 覆盖缺省 1000,8000 / 2）。
  - **不改 SQL/语义**：本切片只改批规模；结算正确性由既有 PG 用例全绿证明。
- **报表读面的规模用例（同文件的 `TestSubscriptionReportScalePerf`，`//go:build perf`）**：
  造 20k 订阅 / 200k 周期行 / 100k 订单 / 20 套餐（四张表各一条 `INSERT … SELECT
  generate_series` + `ANALYZE`），一次 `Repository.SubscriptionReportFacts`（七条只读语句）
  在 **365 天**窗口上必须 < 2 s（spec §11 的停手线）。断言同时校验夹具真的进了窗口（周期
  行数 20 万、paid 订阅单 10 万），所以它量的确实是那套数据量。跑法：
  `TEST_DATABASE_URL=… go test -tags perf ./internal/billing -run TestSubscriptionReportScalePerf -count=1 -v`
  （本机复跑实测 ≈177 ms，与实现报告里的 ≈162 ms 同档；单次造数 ≈15 s，属 clone 建库税）。
  它是**报表**的规模证据，与上面两条车道的 C-2 结论互不替代。

## 孤儿授信回收（temp-reclaim worker，spec temp-grant-reclaim 切片 C）

- **谓词（只置 0，不删行）**：`temp_reclaim.go` 的 `TempReclaimWorker`（`Name()=="temp-reclaim"`；
  `Start` 启动**立即跑一轮** + 每 10 分钟一圈；每圈**循环**调
  `TempBalanceReclaimer.ReclaimExpiredTempBalances(ctx, batchLimit)` 直到返回 0——唯一 SQL 在
  `internal/repository/temp_reclaim.go` 的 `reclaimExpiredTempBalancesSQL`）。它把
  「`amount > 0 AND expires_at IS NOT NULL AND expires_at < now()`」的行 `SET amount = 0`
  （`ORDER BY expires_at LIMIT $1 FOR UPDATE SKIP LOCKED`，调用常量 5000）。**只置 0**：
  不删行（`COUNT(*)` 不变）、**不碰 `amount <= 0`**（负额是扣减记录，不倒扣）、**不碰
  `expires_at IS NULL`**（永久）、**不碰未过期行**。`TempBalanceReclaimer` 是窄端口（方向：
  实现 → 契约），生产实现 `*repository.Repository`，装配点编译期断言在
  `cmd/server/wiring_billing.go`；`billing` 因此仍不 import `internal/repository`。
  **未收口周期排除已落地**（切片 D1，0023 建出 `subscription_cycles` 的同一次改动）：SQL 的
  CTE WHERE 还含 `AND NOT EXISTS (SELECT 1 FROM subscription_cycles c WHERE
  c.grant_temp_balance_id = t.id AND c.settled_at IS NULL)` ⇒ 被未收口周期认领的授信行
  **不由回收器零化**（`closeCycle` 要读剩余额写 `unused_amount` 报表快照，抢跑会让快照恒 0；
  设计 §7.4 / F5）。`closeCycle` 与 `unused_amount` 本身仍由切片 D2 实现；行为证据是
  `repository` 的 `TestPGReclaimSkipsOpenCycles`（未收口 ⇒ 不回收；无 cycle / 已收口 ⇒ 回收；
  收口后 ⇒ 回收），前瞻门 `TestPGReclaimSQLExcludesOpenCyclesOnceCyclesTableExists` 已转 PASS。
- **不是产品语义，是 0022 索引的规模保险**：到期作废由 FEFO 谓词的 `expires_at > now()` 保证
  （过期行本来就不可花，请求期快照最多再把它算进可花 ≤ `BalanceRefreshInterval`）；而
  `tempbalance_active_grant` 的部分索引谓词只有 `amount > 0`（`now()` 不是 immutable）⇒ 过期
  正额行留在索引里、不提供选择性，只有零化它们索引规模才 ∝ 在用授信行。回收延迟/失败**不影响
  正确性**，只影响索引规模。
- **严禁在此清零用户用量/计数器**（那是 v2board 的模型，设计 §7.4 明令禁止）——本 worker 只动
  `temp_balances.amount` 一个列，不碰 `usage_logs`/`billed`/`overdraft`/用户余额/组织余额/钱包
  快照。
- **周期 10 分钟 / 单批 5000 是「实现选择」不是配置契约**：`TempReclaimConfig{Interval,
  BatchLimit}` 的 `<= 0` 回退 `defaultTempReclaimInterval` / `defaultTempReclaimBatchLimit`
  两个代码常量；settings 注册表与 TOML 都没有这两个键（本切片不加配置键）。设计只规定
  `LIMIT 5000`，实现把它参数化成 `LIMIT $1` 是**有意偏离**（语义等价，测试/计划实测要注入
  更小的批）。别把它写成用户可配项，也别在文档里当契约承诺。
- **失败 / 降级 / 停机**：`err != nil` 且**不是** ctx 打断 ⇒ 记失败计数 + `LastError` +
  `Warn` 一行并**结束本轮**，下一 tick 重试（fail-safe；不 panic——`worker.GoLoop` 兜
  panic）；`n == 0` ⇒ 本轮收敛；**ctx 打断**（批间 `ctx.Err() != nil`，**以及**在途查询被
  ctx 打断后驱动把取消当错误吐出来——判据 `ctx.Err() != nil` 或
  `errors.Is(err, context.Canceled/DeadlineExceeded)`）⇒ 本轮按已回收量记账后退出，
  **既不计成功也不计失败**（不涨 `consecutive_failures`、不写 `last_error`、不 `Warn`——
  停机打断不是回收故障，否则每次关机都会在运维面留一次假失败/假成功）。两种打断形态各有
  单测：`TestTempReclaimWorkerCanceledSweepIsNeitherSuccessNorFailure`（批间）、
  `TestTempReclaimWorkerCanceledInFlightQueryIsNeitherSuccessNorFailure`（在途查询）。
  **不设人为批次数上限**（直到 `n == 0`；`StartAll` 传入的是 run ctx，停机可中断）；一轮
  总量 > 0 时 `Info("reclaimed expired temp balances", count)`。
  **诚实口径（取消时的少计）**：若一批**服务端已提交**而驱动因取消报错，本轮拿不到
  `RowsAffected` ⇒ `TotalReclaimed` 少计那一批（进程内计数、非持久化事实，可接受；不加
  补偿查询）。
  `Close` **等 loop 退出**（`started.Load()` 守卫 + `select { case <-loopDone: case
  <-ctx.Done(): Warn }`，照 `OrgFundLoader.Close`；有界于停机 ctx 预算、超时 `Warn` 后返回，
  可能仍有在途 SQL；幂等、未 Start 安全；`Close` **复位 `started`**（照 `OrgFundLoader`）
  ⇒ Close 后可再次 Start（新 loop 覆盖 `loopDone`），运行中重复 Start 仍报错）——**与
  `retention` 的 `Close`（直接 `return nil`、
  不等待）不同**；回收 worker 在 `workerOrder` 的 `retention` 之后（index 18）登记 ⇒ 停机时
  **先于** retention 停（只置 0 不删行，先停无害）；`billing.enabled=false` 时合法缺席
  （`byName` 不塞键，不写 typed nil）。
- **并发边界（诚实口径，别写「行集天然不相交」）**：可花/结算取 `expires_at IS NULL OR
  expires_at > now()`（唯一文本 `temp_balance_sql.go` 的 `activeGrantPredicate`；结算消费点
  `billing_settle_sql.go:35/:209/:219`），回收取 `expires_at IS NOT NULL AND expires_at <
  now()`——**两条语句各用自己的事务 `now()`**，所以边界上存在极窄窗口：
  `expires_at ∈ (T_FEFO, T_reclaim]` 的行同时被 FEFO 看到、也被回收选中。若回收先提交把该行
  `amount = 0`，FEFO 的条件扣 `UPDATE temp_balances tt ... WHERE tt.amount >= x.take`
  （`billing_settle_sql.go:228`）会不命中（EPQ 重检失败）⇒ 这笔 take 掉出 `temp_drawn` ⇒
  `spill` 扣 `users.balance`（可能透支；`:230-244`）——**与设计 §11「吊销瞬间」同一个机制**。
  概率极小（回收按 `expires_at` 升序、刚过期的行排在最后，需要积压 ≤ 批量），且**不产生
  错账**（差额落余额车道，与「无硬上限」一致）；**不**通过加
  `expires_at < now() - interval '1 minute'` 消除（那会改设计 §7.4 的谓词，属设计变更 ⇒
  记为 residual，不在本切片）。`SKIP LOCKED` 让并发回收器取不相交批次；回收不碰
  `usage_logs`/`billed`/`overdraft`、不改用户余额。`expires_at == now()` 的行两集合都不含
  （严格 `>` 与严格 `<`）：下一 tick 才回收，不泄漏。
- **切片 D 必须补 `NOT EXISTS(未收口周期)`，且有前瞻门兜底**：
  `AND NOT EXISTS (SELECT 1 FROM subscription_cycles c WHERE c.grant_temp_balance_id = t.id
  AND c.settled_at IS NULL)` 本切片写不了（`subscription_cycles` 在切片 D 的
  `0023_subscription_core` 才建）；D 之前没有 cycle 行，排除恒真 ⇒ 回收所有过期正额行 =
  正确行为。**切片 D 引入该表的同一次改动必须把这条排除补进
  `reclaimExpiredTempBalancesSQL`**（收口要写 `unused_amount` 报表快照，回收不得抢跑——设计
  §7.4/F5）。前瞻门 `TestPGReclaimSQLExcludesOpenCyclesOnceCyclesTableExists`
  （`internal/repository/temp_reclaim_pg_test.go`）：`to_regclass('public.subscription_cycles')`
  为 NULL ⇒ skip 并写理由；表存在 ⇒ 按**最终 SQL 值**断言 `NOT EXISTS` +
  `subscription_cycles` + `settled_at IS NULL`（D 落地后本门自动生效）。
- **`Stats()` 字段清单 + 同步义务**：`TempReclaimStats`（**导出 struct + json tag**；计数一律
  `int64`——与 `openapi.yaml` 的字段清单和 `FlusherStats`/`supplier.ViewLoadStats` 先例同型；
  `Stats() any` 满足 `handler.StatsProvider` ⇒ 自动进 `/api/admin/ops/workers`；键名即消费方
  契约）：`attempts`（sweep 轮数，含失败轮与被 ctx 取消中断的轮——批间与在途两种都算；
  `ops.stats.attempts` 叶子被 `supplier.ViewLoadStats` **共用** ⇒ 保持中性措辞 en
  "Attempts" / zh "尝试次数"，别写回 supplier 专用文案）、`succeeded`（成功轮数；
  被 ctx 取消中断的轮**既不计成功也不计失败**——停机打断不是回收失败）、
  `consecutive_failures`（成功即清零；被取消中断的轮不改它）、`last_reclaimed`（上轮置 0
  行数；失败/被取消轮记已回收的那部分）、`total_reclaimed`
  （进程内累计，非持久化事实，重启归零；取消打断时可少计一批——见上）、
  `last_run_unix_ms`、`last_success_unix_ms`、
  `last_error`（`omitempty`；成功后**保留**最后一次失败文本，照 `OrgFundLoaderStats` 口径；
  只含仓储包装错误，不含 SQL/参数）。**改字段必须同步** `openapi/openapi.yaml` 的
  `WorkerStatus.stats` 字段清单注释 + `web/src/locales/{en,zh}.ts` 的
  `ops.workers.temp-reclaim` / `ops.stats.<键>` 叶子 + `web/src/locales/locales.test.ts` 的
  `DYNAMIC_SENTINELS`（漏了页面显示原始蛇形名）。
- **零值安全**：`&TempReclaimWorker{}` 的 `Name`/`Stats`/`Close` 均不得 panic（`started
  atomic.Bool` / `statsMu sync.Mutex` 是值字段；`Stats` 对 nil receiver 返回零值结构；
  `Close` 用 `started.Load()` 守卫）。单测 `temp_reclaim_test.go`（无 PG，fake reclaimer；
  channel 屏障 + `cancel`+`Close` 确定性收敛，**不用 `time.Sleep`**）。

## 付款主体决议、资金域快照与第三车道 phase（P3，spec 2026-12-12-org-shared-balance）

- **`ResolvePayer` 是全仓唯一 payer 决议**（`payer.go`；proxy/service/handler 禁止复制这段
  真值表）：政策域 `hasOrgPolicy` 闸门（一次 atomic load）→ 慢体 3 次 map 读（政策域成员 +
  资金域成员 + 钱包）。**行序不可交换**（spec §5 冻结）：
  ① 无组织 / 非成员 ⇒ `(0,true)` 个人；
  ② `use_org_balance==false` ⇒ `(0,true)` 个人——**这一行必须先于 kill switch**：它是成员的
  付款选择权，与组织是否 disabled 无关。反序会让「disabled 组织 + 成员从未开过组织余额 +
  fallback_personal=false」返回 `(0,false)` ⇒ 402，把个人付款打死（P3 裁决 P1-1，矩阵格
  `disabled_成员未开启组织余额_fallback_false`）；
  ③ `orgActive==false`（kill switch，**政策域单一产出方**）/ 无钱包 / `balance<=0` /
  `!BudgetGate` ⇒ `(0, fallback_personal)`；
  ④ 其余 ⇒ `(orgID,true)`。
  **两个视图未装载都 fail-closed**：资金视图 nil + 成员 ⇒ `(0,false)`（402，fail-open 会
  静默扣成员个人余额）；**政策域从未成功装载**（`policyLoaded==false`）而资金域证明该用户是
  成员 ⇒ 同样 `(0,false)`——空政策视图**不得**被读成「没有组织」（S-N2 的第二个入口）。
  政策域首载失败更早一步：启动装配期 `ReloadMultipliersStrict` 返回 error ⇒ 组合根 fail-fast
  拒绝启动（AX4）；运行期装载失败只 WARN + 保留上一份成功快照。
  命名对照（AX4）：政策域谓词 = `hasOrgPolicy`（有 active 成员），资金域谓词 = `HasOrgFunds`（有
  任何组织记录）——语义相反，**不得合并**（旧名 `hasOrgs`/`HasOrgs` 只差大小写）。
  `BudgetGate(limit,used)`=「0=不限 / used<limit」（两态，在途允许超额）。
  `len(fm)==0`（两域快照竞态）按个人 fail-open，是已知观察项（spec 裁决记录）。
- **两域两个指针、单写者**：政策域在既有 `multipliers` 快照里（唯一写者 =
  `ReloadMultipliers`，在 `writeMu` 内整表换指针）；资金域是独立
  `atomic.Pointer[orgFundView]`（**第三指针**），唯一写者 = `OrgFundLoader` worker
  （`org_fund_loader.go`：10s 循环 + `ReloadMultipliers` 末尾 `orgFundKick` 单槽非阻塞触发 +
  管理面钱包写成功后的显式 `RequestOrgFundReload`（AX5：把「充值后 ≤10s 仍 402」收敛到一次
  装载），装载失败 WARN + 保留旧视图，绝不阻塞用户余额快照发布）。`Stats()` 暴露
  `Attempts/Successes/ConsecutiveFailures/LastSuccess/LastError`（AX4，照 supplier.ViewLoadStats
  先例：资金域装载故障从「只有一行 WARN」变成可观测事实）。`Reload`（10s 余额刷新）**不查
  org SQL**（spec §10）。
  **`SetOrg` 与 `Set` 必须分离**：`SetOrg` 只原地刷新 `wallets[orgID]` 的条目（O(1) Store，
  结算后预检新鲜度）；`Set` 只动用户余额。**禁止把 org id 喂 `Balances.Set`**——org id 与
  user id 是两个命名空间，同号会污染个人余额快照（A3 硬门；接线门
  `TestDrainOrgSettlementRefreshesWalletNotUser`）。
- **org 结算是 `consumeBatchFiltered` 的第三个 phase，不是第二个循环**（K7 冻结）：
  `drain.go` 的形状是 `settleLaneParallel(balance) → settleLaneParallel(fefo) →
  if f.bal.HasOrgFunds() { settleOrgLaneParallel(ctx, &failedOrg) } → sweepZeroCost`，与用户两车道
  共用同一 drain 循环、`flushMu`/在途屏障、失败桶抑制（`failedOrg` 下周期重试）与
  `batchController` 族；`HasOrgFunds()==false` 时整段跳过（一次 atomic load ⇒ 未启用零 SQL、零
  goroutine）。**禁止起第二个 drain 循环**（会复制在途屏障/失败抑制/停机排空序）。
  **nil 与「真空」可区分**（AX4）：`OrgFundViewLoaded()==false` = 资金域从未装载（org 车道
  停摆，账单永远不结算）⇒ 打**一次** WARN（`orgLaneStalled` 边沿门，不刷屏）；true +
  `HasOrgFunds()==false` = 真空（无任何组织记录）= 正常未启用路径，静默跳过。
  `HasOrgFunds` 语义 = 存在**任何**组织记录（钱包行非空），**不得**收窄成「存在 active 组织」：
  组织全部 disabled 时存量未结算 org 行仍必须由 org 车道消费。org 车道用**独立 summary
  类型**（`domain.OrgSettlementSummary`）+ 独立并行函数 `settleOrgLaneParallel`（K7 想要
  共用 `settleLaneParallel`，实现因 summary 类型不同写成同构变体——这是已登记的 P2 结构
  偏离，不是新自由；改它必须保持桶键/失败抑制/汇总同形）。
- **锁序（K7′，P3 真库裁决冻结）**：`org_wallets → organizations(FOR KEY SHARE) →
  org_members → users`（`users` 永远最后）。**按动到的资源分族**（两种形态，不可互相复用）：
  ① 结算语句 `settleOrgSQL` 里的 `org_lock_anchor AS MATERIALIZED (SELECT … FROM organizations …
  FOR KEY SHARE)`，且 `budgeted` 必须依赖它（`AND (SELECT COUNT(*) FROM org_lock_anchor) >= 0`）；
  ② **成员类资金事务**首语句 `LockOrganization`（service `orgFundPolicyTx`：budget reset / 成员
  开关额度；P4 软删/邀请同形）——动成员/审计行，锁集里**没有钱包**；
  ③ **钱包类 / 转账 = 钱包先行**：`repository.TransferOrgFunds` 的前两条语句就是
  `org_wallets(FOR UPDATE) → organizations(FOR KEY SHARE)`（service `orgFundTransferTx`
  **不**预锁 organizations；credit/debit/write_off 的首锁同样是 `lockOrgWallet`）。
  **不要照 policyTx 的 O-first 改回转账**（P4 锁序裁决真库负对照：转账变异成
  organizations-first 后 `transfer-in × credit` = **246/500** 事务 40P01、确定性交错 ×settle/×credit
  必现死锁；K7′ 恢复后 0/500）。成员类事务安全的前提正是它的锁集里没有 W；钱包/转账先锁 W
  才能与结算车道同向。入口↔形态的机器判据在 service 的 `TestOrgFundEntryTxForms`
  （`orgWriteEntryForms`），原语↔封装配对在 `TestOrgRawPrimitiveCallSiteGate`
  （`orgWrapperAllowedPrimitives`）。
  **禁止依赖外键/触发器顺带取 `organizations`**：`org_balance_logs.org_id` 的 FK 锁由 AFTER
  ROW 触发器在**语句末尾**取得 ⇒ 只靠 FK 时 organizations 永远排在同一语句所有显式锁之后
  （HEAD 的 settle 因此把 org_members 排到了 organizations 之前，与 P1 替换写
  `organizations → org_members` 成确定性 ABBA 40P01）。`users` 禁止 `FOR UPDATE`（用条件
  `UPDATE` = NO KEY UPDATE，与 FK 的 KEY SHARE 兼容）。`pgretry` 只是兜底：正确性凭 K7′
  全序 + repository 的确定性交错门（`TestPGOrgNoDeadlockSettleReplace` /
  `TestPGOrgNoDeadlockResetReplace`）。
  **org 批上限 `orgMaxBatchLimit=8000`**：64000 行 org 批实测 10–21s 持锁 > `lock_timeout=5s`
  ⇒ 结算事务被锁超时打断；org 批每行最多锁 1 个钱包 + 1 个成员 +（欠款时）1 条流水。

## 规模上限（P5 统计面规模硬化，2026-12-12 实测）

组织功能的三处容量上限——**改形状前先读这节**，它们是 owner 规模质询的答复（spec §11 之外的
代码侧记录；数字来自本机 PG 18 + 真实数据夹具，不是猜测）：

- ① **资金域快照内存 ≈ 106–113 B/成员**（两域快照里的一块；容量规划按 113B 上限算）：
  - `orgFundMember` 结构 = **32 B**（`orgID/useOrgBalance/fallbackPersonal/spendLimitMillis/
    spendUsedMillis`，unsafe.Sizeof 实测）；
  - 成员 map `map[int64][]orgFundMember` 的每项 = 桶摊销（key 8B + slice header 24B，
    load-factor 摊到 ~42B）+ slice backing（1 元素 32B）+ 结构 32B ≈ **106–113 B**；
  - **政策域另占 ≈100 B/成员**（`multipliers.memberOrg`：`OrgMembership` 40B + slice header
    + 桶摊销），与资金域同一批成员行 ⇒ 端到端规划值 ≈ **220 B/成员**。
  - 上限表（资金域 113B 口径）：1 万成员 ≈ 1.1 MB；10 万 ≈ 11 MB；100 万 ≈ 113 MB；
    两域合计翻倍（10 万成员 ≈ 22 MB）。**装载是全量换表**（atomic.Pointer 整表新分配 +
    旧表待 GC）⇒ 峰值 ≈ 2×。
  - 因此：**不要在资金域快照里加每成员大字段**（例如把用量/统计累加器搬进来）；成员级
    明细留给报表端点按需查库（P5 S1 已把 roster 的用量聚合删掉）。
- ② **单组织结算 = 单桶 + 单钱包行锁**（吞吐上限 3–6k 行/s）：
  - org 车道桶键是 `payer_id % K`（K=4），**一个组织的全部行恒落在同一个桶** ⇒ 该组织的
    结算由**一个** worker 串行执行，且同语句 `covered` 更新同一行 `org_wallets`（行锁）⇒
    同一组织的并发结算天然串行到一行；
  - 每批上限 `orgMaxBatchLimit = 8000`；实测 64000 行 org 批 10–21s（持锁 > lock_timeout=5s
    会失败）⇒ 折合 **3–6k 行/s** 是该锁形态下的突发上限。1k 成员 × 100 请求/天 = 10 万行/天
    ≈ 17–33s 组织车道工作量/天（分摊到多个 1s flush 周期，正常）；**历史回填/突发 300 万行
    ≈ 8–17 分钟**（需要接受延迟或临时停服回填，不要靠调大批上限解决——那会撞锁超时）。
  - 结论：单组织规模不改变资金安全（A′ 部分覆盖/应收/额度都是同一条语句），只改变**结算
    延迟**；`drainCycleBudget` 与失败桶抑制保证不阻塞其它车道。

## 验证

```bash
go test ./internal/billing/ -count=1
go test ./internal/billing/ -run 'TestEffectiveMultiplier|TestReloadMultipliers' -count=1   # 专属倍率查表
go test ./internal/billing/ -run 'Test_batchController|Test_newFlusher' -count=1             # 三车道封顶 + 接线
# C-2（可选，需真库；不进默认门禁）：TEST_DATABASE_URL=… go test -tags perf ./internal/billing -run TestFefoBatchPerf -count=1 -v
# 报表规模（可选，需真库；不进默认门禁）：TEST_DATABASE_URL=… go test -tags perf ./internal/billing -run TestSubscriptionReportScalePerf -count=1 -v
```
⚠ `balances_test.go` 用 `map[AssignmentKey]int{{1, 2}: 5000}` 这类**位置字面量**。`AssignmentKey`
两个字段都是 `int64`，对调后**编译器不报错**，只有这些测试会红——它们是字段顺序的唯一守卫，
不要"顺手重排字段"。

PG 集成测试（`*_pg_test.go`）需要 `TEST_DATABASE_URL` + `TEST_REQUIRE_PG=1`。
