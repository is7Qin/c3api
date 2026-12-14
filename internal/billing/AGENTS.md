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
```
⚠ `balances_test.go` 用 `map[AssignmentKey]int{{1, 2}: 5000}` 这类**位置字面量**。`AssignmentKey`
两个字段都是 `int64`，对调后**编译器不报错**，只有这些测试会红——它们是字段顺序的唯一守卫，
不要"顺手重排字段"。

PG 集成测试（`*_pg_test.go`）需要 `TEST_DATABASE_URL` + `TEST_REQUIRE_PG=1`。
