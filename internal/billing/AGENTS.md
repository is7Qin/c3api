# internal/billing — 计费核心（纯函数 + 快照 + 游标消费者）

> 根 `AGENTS.md` 覆盖项目级约定；`internal/AGENTS.md` 是分层地图。扣费链路的**端到端**走向见根
> `WHERE TO LOOK` 的"扣费链路"一行；本文件只讲本包的边界与不变量。

## 职责 / 入口

| 文件 | 导出面 |
|---|---|
| `cost.go` | `CostFromResolvedCacheTTL`（5m/1h 分价，唯一 token 成本入口）/ `CallCostFromResolved` / `ImageCostFromResolved` / `NormalizeTier` / `Tier`（**纯函数**，无状态） |
| `balances.go` | `Balances`（`atomic.Pointer` 整表换的快照，热路径零锁零分配）、`BalanceLoader`（数据源窄接口）、`AssignmentKey`（**别名**，见下）、`NewBalances` |
| `flusher.go` | `Flusher`（批量扣费消费者）、`FlushConfig`、`LedgerStore`（游标消费端口） |
| `drain.go` / `batch_controller.go` | 排空与批次控制 |
| `balance_warning.go` | `BalanceWarningSink`（余额告警，经 `internal/notification`） |
| `stats.go` / `image_usage.go` | 统计与图片用量 |

**扣费落库与请求路径分离**：请求路径只写 `usage_logs` 的出生定态，扣费由本包的游标消费者异步完成。

## 不变量

- **`CostFromResolvedCacheTTL` / `CallCostFromResolved` / `ImageCostFromResolved` 是纯函数**：给定价格快照 + 用量，输出成本。无 DB、无时钟、无全局状态
  ——这是它们能被单测穷举的前提。**不要**在里面读配置或打日志。
- **`Balances` 是只读快照**：`Set` 定向刷新只动余额条目（`*atomic.Int64` 原地 Store），
  **不**整表拷贝换指针。读侧走 atomic，零锁。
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

## 付款主体决议与第四车道（P3，spec 2026-12-12-org-shared-balance）

- **`ResolvePayer` 是全仓唯一实现**（`payer.go`）：policy 域 `hasOrgs` 闸门（一次
  atomic load）→ 慢体 3 次 map 读（政策域成员 + 资金域成员 + 钱包）。真值表顺序
  不可交换：无组织/非成员/不用组织余额 ⇒ 个人；`orgActive==false`（kill switch，
  **政策域单一产出方**）/无钱包/`balance<=0`/`!BudgetGate` ⇒ `(0,fallback_personal)`；
  其余 ⇒ `(orgID,true)`。**资金视图 nil + 成员 ⇒ fail-closed `(0,false)`**（402）：
  fail-open 会静默扣成员个人余额。`BudgetGate(limit,used)`=「0 不限 / used<limit」。
- **两域两个指针**：政策域在既有 `multipliers` 快照里（唯一写者 = `ReloadMultipliers`），
  资金域是独立 `atomic.Pointer[orgFundView]`，唯一写者 = `OrgFundLoader` worker
  （`org_fund_loader.go`，10s + `ReloadMultipliers` 末尾 kick 的单槽非阻塞触发）。
  `Reload`（10s 余额刷新）**不查 org SQL**（spec §10）。`SetOrg` 只原地刷新钱包余额
  条目——**绝不**改 `Balances.Set`（org id 与 user id 是两个命名空间）。
- **第 4 车道是 `consumeBatchFiltered` 的第三个 phase**：`f.bal.HasOrgs()`（存在**任何**
  组织记录，不得收窄成 active 组织）门控；`settleOrgLaneParallel` 用独立
  `OrgSettlementSummary` + `SetOrg`；批控制器 `orgCtl` 封顶 `orgMaxBatchLimit=8000`
  （64000 行 org 批 = 10–21s 持锁 > lock_timeout=5s）。**禁止起第二个 drain 循环**。

## 验证

```bash
go test ./internal/billing/ -count=1
go test ./internal/billing/ -run 'TestEffectiveMultiplier|TestReloadMultipliers' -count=1   # 专属倍率查表
```
⚠ `balances_test.go` 用 `map[AssignmentKey]int{{1, 2}: 5000}` 这类**位置字面量**。`AssignmentKey`
两个字段都是 `int64`，对调后**编译器不报错**，只有这些测试会红——它们是字段顺序的唯一守卫，
不要"顺手重排字段"。

PG 集成测试（`*_pg_test.go`）需要 `TEST_DATABASE_URL` + `TEST_REQUIRE_PG=1`。
