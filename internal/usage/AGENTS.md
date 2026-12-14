# internal/usage — usage_logs 唯一写点 + 配额累加 + 离线聚合

> 根 `AGENTS.md` 覆盖项目级约定；`internal/AGENTS.md` 是分层地图。

## 职责

| 文件 | 内容 |
|---|---|
| `usage.go` | `usage_logs` 的**唯一写点**（`InsertBatch`）+ 在线配额累加 |
| `errlog.go` | `ErrLogWorker` / `ErrLogInserter` / `ErrLogConfig`（错误日志批量写） |
| `attemptlog.go` | `AttemptLogWorker`（尝试链落库，S3 去重锚 `AttemptOrdinal`） |
| `stats.go` / `stats_agg.go` | watermark 离线聚合（`usage_stats` / `usage_entity_stats` / `usage_org_group_hourly`：三桶同事务） |
| `retention.go` | `PartitionManager` / `NewRetention` / `DiskProbe` / `RetentionBlockedAlert`（日分区与保留期） |
| `disk_unix.go` / `disk_other.go` | 磁盘水位探测（build tag 分平台） |

## 不变量

- **请求路径零统计计算**：`usage_stats` 只由离线聚合 worker 写入（DELETE+INSERT 覆盖语义）。
- **P5 组织桶（spec K15–K18）**：stats-agg 每周期同一事务写三处——cube（两源）、entity
  （account/user/key 六查询 + **`entity_type='org'` 单源一条**）、组织×分组×UTC **小时**
  桶 `usage_org_group_hourly`（**与 cube/entity 同一窗口 `[from,to)`**，不扩窗；日粒度
  只在读取面由 ≤24 个小时桶求和合成——写日桶会让每轮整天重算 ≈240× 重复扫描，
  round-1 评审否决；写入 `ON CONFLICT DO UPDATE` 覆盖而非累加 ⇒ 重放不翻倍）。三桶与
  watermark 同事务、失败整体回滚。组织小时桶 **按天分区**（P5 fix round1 F1，
  PARTITION BY RANGE (bucket_time)）：retention worker 在 `StatsRetentionDays` 分支里
  对它 **DROP 过期日分区 + 预建今明**（与两套统计表同 cutoff / 同一循环 / 失败独立
  隔离）；非分区 + 有界 DELETE 的旧路径已删除（删除吞吐上限 12 万行/天会在约 50 个
  满活跃组织处饱和，保留期配置再调大也挡不住无界增长）。
- **日分区**：`usage_logs` / `err_logs` / `usage_stats` / `usage_entity_stats` /
  `usage_org_group_hourly` 五表的分区 DDL 归 `PartitionManager` 管（不在
  `internal/ent` 迁移里；前四张是 bootstrap 建表，最后一张的父表由 0021 迁移建、
  日分区由 `EnsureAllTablePartitions` 预建）。
- **`ttft_hist` 是 PG `bigint[]`**：ent 无数组类型，不进 ent schema；由 SQL 侧
  `count(*) FILTER` 生成，读取面走 pgx 直查扫描。
- **`call_count` 不入 `TotalTokens`**（功能调用非 token）。
- **`total_tokens` 是派生量，本包不算口径**（spec `2026-12-07-stats-cache-accounting`）：
  唯一计算点在 `proxy.buildLog`——`(it + ii) + cr + cc + (ot + io)` = gross 输入 + 输出；
  `usage_logs` 的单写点（`InsertBatch`）与离线聚合（`usage_stats.total_tokens`）只透传该列，
  **不得**在 SQL/聚合侧重新按 in/out 拼。历史行（2026-12-07 之前）按旧口径保留、不回填。
- **缓存写 TTL 两列（spec `2026-12-01-cache-ttl-billing`）**：`usage_logs`
  `cache_creation_1h_tokens bigint NOT NULL DEFAULT 0`（1h 明细子集，历史行/无 1h
  车道 = 0）与 `price_cache_creation_1h_millis bigint NULL`（1h 审计价；NULL =
  无 1h 用量或未发布 1h 价、成本已回退 5m；0 = 手工显式免费）。两列由 **0015 迁移**
  + `repository/partition.go` 的 bootstrap-only 幂等 ALTER 提供——**不在**
  `usageLogColumnDefs` / `usageLogCopyColumns` 的 0001 冻结形状里（唯一写点是
  `repository.UsageRepo.InsertBatch` 经 ent `CreateBulk` 按字段名展开）。
- **按 userID 分片 8**（`usage.flush_interval` 500ms + `quota_flush_interval` 10s）。

## 统计面设计原则（spec K15–K18，本文件是 in-repo 版本）

> 唯一权威 spec 在 `.omo/plans/spec-org-shared-balance-<date>.md`（**git-ignored，不进仓库**）。
> 本节是随仓库走的可执行摘要：改统计面（写桶/读报表/加维度）前先读这里，每条原则都绑一条机械门
> （见「门禁地图」）。设计原则不能只活在 `.omo`。

- **K15 统计面只读聚合桶**：报表/统计的**任何**查询不得触达 `usage_logs`（明细）。组织用量读
  `usage_entity_stats` 的 `entity_type='org'` 桶与 `usage_org_group_hourly`；我的 key 用量读
  `entity_type='key'` 桶。**禁现聚合**（裁决实测：单组织独占 300 万行时 parallel Seq Scan ×30 =
  0.88–1.08s/请求）。允许对桶做读时 `SUM/GROUP BY`（桶行数被时间桶 + 实体维度约束住）。
- **K16 维度预算（反爆炸）**：① 单桶 ≤2 个业务维度（时间桶不算），永不出现 `(org, model, group)`
  三维交叉；② 高基数维度（`user_id`/`key_id`/`entity_id`，万级）**永不与另一高基数维度同桶**；
  ③ 粒度分级：实体/组织桶**存小时**（`bucket_time` 恒 UTC 整点），**日粒度只在读取面**由 ≤24 个小时桶
  求和合成（写日桶会让每轮重算「今天 00:00→now」≈240× 重复扫描，round-1 已否决）；④ 每个桶必须有用例
  断言行数上界；⑤ 禁止把 `(org,group)` 之类的两维编码进 `entity_id`（不可查/不可索引）。
- **K17 窗口与保留期来自配置（永不写死）**：报表 `days` 上限 = **运行时** `usage.stats_retention_days`
  （`domain.Retention.Stats`，与 retention worker 的 DROP cutoff **同一注入值**），唯一校验入口是
  `service.orgReportWindow`；超限 ⇒ 400 且错误体回带 `max_days`（**不静默裁剪**）；可用维度与
  `max_days` 经 `/api/{admin,user}/stats/capabilities` 下发（内存矩阵、零 DB），前端选择器由
  `web/src/lib/stats-days.ts` 从 `max_days` 派生（含 400 `max_days` 的错误路径收敛），i18n 禁止硬编码天数。
- **K18 不回填**：聚合桶前向推进，上线前无 `entity_type='org'` 行 ⇒ 组织统计**自上线起**；V1 不做历史
  回填；**UI 不得出现「自上线起/数据从某日开始」提示**（空数据按空数据渲染）。**历史回填没有任何工具**
  （原 `cmd/` 下的运维回填工具已按用户裁决整体删除，2026-12-14）：`AcquireStatsAggLock` /
  `LoadAggRange` / `AggregateRange` / `Ensure*Partitions` 的**唯一调用方是 stats-agg worker**
  （`internal/usage/stats_agg.go`），产品路径仍不回填。

### 门禁地图（哪条门守哪条原则）

| 原则 | 门 | 位置 |
|---|---|---|
| K15 禁读 usage_logs | `TestStatsSurfacesIgnoreUsageLogs`（AST 字符串字面量 + 豁免清单逐项带理由 + 反向锚） | `repository/pg_stats_org_buckets_internal_test.go` |
| K15 计划不含 usage_logs + 分区裁剪 | `TestOrgUsageReportPlanUsesEntityStatsPartitions`（真库 EXPLAIN relation 集） | 同上 |
| K15 roster 不聚合明细 | `TestOrgRosterPlanTouchesNoUsageLogs`（EXPLAIN） | `repository/org_roster_explain_internal_test.go` |
| K16 维度预算（通用结构门） | `TestStatsBucketDimensionBudget`（桶表允许清单 + ≤2 维 + 高基数互交 + 列分类 + 基数用例注册） | `repository/pg_stats_bucket_budget_internal_test.go` |
| K16 本表逐字形状 | `TestOrgGroupHourlyDimensionWhitelist`（列集/PK 逐字 + 全库禁 (org,model,group) 三元组） | `repository/pg_stats_org_buckets_internal_test.go` |
| K16-④ 基数上界 | `TestOrgStatsBucketCardinalityBound`（100 组 × 24h 真桶行；三张桶表各自上界） | 同上 |
| K16-③ 成本 / 幂等 | `TestOrgGroupHourlyAggregateWindowBounded` + `TestOrgGroupHourlyAggregateIdempotent` | 同上 |
| K16-③ 读时合成日 + 精确窗口总额 | `TestOrgUsageByGroupFoldsUTCDays` + `TestOrgUsageByGroupWindowTotalExactBeyondLimit` | 同上 / `repository/pg_stats_org_group_window_internal_test.go` |
| K16-①/② 端到端 | `TestOrgUsageByGroupTruncationIsExplicit` + `TestOrgUsageByGroupOwnerAdminParity`（真 server 路由） | `server/org_owner_by_group_pg_test.go` |
| K17 窗口来自配置 | `TestOrgUsageReportWindowFollowsRuntimeRetention`（非默认 7/400）+ `stats-days.test.ts` | service / web |
| K18 文案门 | `k18-forbidden-phrases.test.ts`（i18n 叶子 + org 页面源码） | `web/src/locales/` |
| 迁移/分区冻结 | `Test0021UpDownSQLPinned` + `TestOrgGroupHourlyTableIsPartitioned` + `TestRequiredVersionIsTheBaseline` | `db/migrate/` |
| 授权 / 装配 | `TestOrgScopeFenceSiteListFullyRegistered`（17 条 tag=org）+ `TestOrgOwnerSurfaceRouteMatrix` | `server/` |

### 新增一个统计切片的步骤

**A. 复用既有桶加一个读切片（≈12–16 文件）** —— 不新增桶表、不改写侧：

1. `internal/domain/*.go`：值类型 + 纯函数（折算/汇总；恒等式类只能有一份实现）；
2. `internal/repository/stat_*_repo.go`：只读 SQL（**文件名必须以 `stat_` 开头**——K15 AST 门按命名
   枚举收集文件，新文件不叫 `stat_` 且不在豁免/必含清单里就天然不受门约束）+ 扫描/折算；方法挂
   `Store` 接口；
3. `internal/service/stat*` 或 `org_reports.go`：窗口校验（唯一入口 `orgReportWindow`）+ 汇总；
   若有界读面（LIMIT/上限）**必须显式回执** `truncated`/`total`（禁止静默截断）；
4. `openapi/openapi.yaml`：operation + schema（required 字段与描述）→ `go generate ./internal/handler/`；
5. `internal/handler/{,org/,user/}`：纯搬运方法 + **本包自己的** `toAPI*` 映射（admin 与 org 包各持一份，
   不跨包共享 DTO）；
6. `internal/server`：tag=org 的 op 自动进 fence/授权门；若挂载方式变了跑 `org_routes_pg_test.go` 矩阵；
7. `web`：`client.ts` 方法 + `pnpm gen:api`（`schema.d.ts` 零漂移）+ 共享 `components/org-usage.tsx` +
   i18n 两语言叶子（**新增 worker stats 计数字段必须同时补 `ops.stats.<字段>` 叶子与
   `locales.test.ts` 的 DYNAMIC_SENTINELS**——P4 `org_transfer`、P5 `last_dropped_org_group_partitions`
   都曾漏登记）；
8. 测试：repository 真库门（行数上界/边界）+ service 单测 + handler 契约搬运 + server 路由矩阵。

**B. 新增一张桶表（≈23 文件，含固定税）** —— 先过 spec 评审，再按 K16 维度预算登记：

1. **迁移**：`internal/db/migrate/migrations/NNNN_*.up.sql`（只建**分区父表**
   `PARTITION BY RANGE (bucket_time)`，不造日分区实例；down 反向）+ 抬 `migrate.RequiredVersion`；
2. **migrate anchor**：`db/migrate/catalog/catalog.go` 的 `PartitionParents`、`migrate.go` 的
   RequiredVersion 注释/值、head 快照 `db/migrate/testdata/<ver>.catalog.txt` 重生成、
   down 链/单步回滚用例；
3. **分区机制**：`repository/partition.go` 的列事实源 + CreateDDL + `partPartitionedParents`
   （**顺序 = 迁移顺序，别按字母重排**）+ `Ensure<Table>Partitioned/Partitions` + `Drop<Table>PartitionsBefore`；
4. **retention**：`usage/retention.go` 的 `PartitionManager` 接口/实现 + worker 同 `StatsRetentionDays` 循环
   + `usage/stats.go` 新增 `last_dropped_*` ops 计数（+ i18n 叶子）；
5. **写侧**：`repository/stat_entity_agg.go` 的 loader SQL + `stat_repo.go` 的
   `LoadAggRange`/`AggregateRange`（**同一事务** DELETE+INSERT 覆盖写、同窗口、失败整体回滚）；
6. **读侧**：`repository/stat_*_repo.go` 只读 SQL + `internal/domain` 值类型；
7. **登记 + 门禁**：`repository/pg_stats_bucket_budget_internal_test.go` 的 `statsBucketAllowlist` 加一条
   （维度集 + 基数用例名），给该表写基数上界用例（真库造行断言 ≤ 活跃组合 × 24 × 天数），必要时扩
   `TestOrgGroupHourlyDimensionWhitelist` 的逐字锚；
8. **文档**：本文件 + `repository/AGENTS.md` + 根 `AGENTS.md`（三份都同步）。

### UTC 日与截断策略（读面契约）

- **日桶 = UTC 日历日**（`bucket_time AT TIME ZONE 'UTC'` 的 `::date`）；与既有 `/stats` 的**浏览器时区**
  桶是两套口径（后者请求带 `timezone`，桶起点是绝对时刻）。展示层日列必须按 UTC 渲染
  （`web/src/components/fmt.ts` 的 `formatUTCDate`）并在表头标注 UTC——用浏览器时区会在负偏移时区错一天。
- **窗口半开** `[from, to)`，`to = 请求时刻`；`days` 缺省 30（**不是上限**），上限恒为运行时保留期。
- **有界读面必须显式截断**：by-group 默认 `LIMIT 100`（唯一事实源 `domain.OrgMaxGroups`：service 写面
  校验与 repository 读面防御性 LIMIT 共用，别处不得再定义第二份 100）时，窗口总额用 SQL 窗口函数
  `SUM(SUM(x)) OVER ()` 在 **LIMIT 之前**求精确值，回执 `truncated`/`total_groups`（owner usage 的
  groups 列表：`groups_truncated`/`groups_total`）；my-key >200 key 同理回执
  `keys_truncated`/`keys_total`。**禁止「LIMIT 后各自求和当总额」**（静默少算）。
- by-group 只覆盖 `group_id IS NOT NULL` 的请求（未分组进组织总量/按模型；不存在 0 号组）。

### 聚合成本口径（改聚合前必读）

- **13× 是实测均值**：每轮重算窗口 = `[trunc_hour(W), trunc_hour(T)+1h)`，同小时内 1h、跨小时那轮 2h
  ⇒ 平均 1.083h/轮 × 288 轮/天 = **312 窗口小时/天 ÷ 24h = 日均扫描放大 13×**（相对「每行每小时
  只扫一次」）。
- **24× 是「每轮都 2h」的最坏上界**，不是常态成本口径——别拿它当预算，也别拿 13× 当上界。
- P5 新增两条 org 查询：每轮聚合 8→10 条、`usage_logs` 扫描 4→6 次（+29.6% 耗时，整轮 ≈0.14% 单核）。
  **以后每加一条 org 维桶 = 每轮多一次 `usage_logs` 扫描**，必须重测「每轮聚合耗时 / 整轮占比」。
- **`GROUPING SETS` 合并实测更慢**（107ms vs 分开 99ms，+8%）⇒ 保留两条独立查询，**不合并**。
- **`error_count` 口径**：桶里的 `error_count` = `count(*) FILTER (WHERE error_type <> 'none')`
  ——**已交付失败行**（`usage_logs` 里 `commit_state` 可计费且 `error_type<>'none'`）。cube/entity
  另加 `err_logs` 的 `notBillableErrSQL` 未覆盖子集（**纯拒绝行**，只计两个计数列，防双计）；
  **组织桶（`entity_type='org'` / `usage_org_group_hourly`）只有 `usage_logs` 源**——`err_logs` 没有
  payer 列，纯拒绝行无法归属组织 ⇒ 组织 `error_count` **只含已交付失败子集**（契约事实，写侧不伪造）。

### 分区父表的固定税（bootstrap / retention / adopt / 快照 / 夹具）

新增第 N 张按日分区父表时，以下锚点**必须同步**（P5 F1 收尾真炸过一次：pgtest 陈旧模板缺第 8 张父表，
`EnsureAllTablePartitions` 拒绝补建 ⇒ 整包 PG 测试红）：

| 面 | 锚点 |
|---|---|
| bootstrap | `repository/partition.go`：列事实源 / CreateDDL / `partPartitionedParents` / `Ensure*` 族 |
| retention | `usage/retention.go` 接口 + 实现 + worker 循环（DROP 过期 + 预建今明，逐表错误隔离）；`usage/stats.go` ops 计数 |
| adopt / 迁移 | `catalog.PartitionParents`（漏登记 ⇒ 日分区进静态指纹 / adopt 报 unexpected）、`RequiredVersion`、head 快照 `testdata/<ver>.catalog.txt`、down 链 |
| 快照 / 指纹 | runner 的 relkind='p' / 分区键 /「迁移不造分区实例」断言；`go run ./internal/db/migrate/gen/cmd -check` 零漂移 |
| pgtest 夹具 | 「陈旧模板必须带齐所有父表」用例（缺表 ⇒ 真红） |
| 文档 | 本文件 + `repository/AGENTS.md` + 根 `AGENTS.md` 的分区计数（**逐字核对**，别写「3 张 / 七张」这类陈旧数） |

## 验证

```bash
go test ./internal/usage/ -count=1
```
⚠ 本包多数测试是 PG 集成测试，需要 `TEST_DATABASE_URL` + `TEST_REQUIRE_PG=1`。
