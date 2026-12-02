# internal/repository — 持久化门面

## 职责

- 所有 SQL/PG 访问的唯一入口；service/proxy 只拿 Repository 或窄接口。
- 账号身份组查重：`FindAccountExtByCodexKey(..., credType)` 按 `credential.IdentityGroup`
  限定作用域，codex-oauth/codex-pat 同组、BPS 独立；越组即视为不存在。
- 版本化 schema 变更只走 `internal/db/migrate`；运行时的幂等分区/价格 bootstrap DDL
  （`partition.go`、`price_bootstrap.go`）是本目录的既有例外，不 auto-migrate。

## 不变量

- `Repository` 的写方法必须在调用方事务/失效链路内；不得在探测/只读路径调用写方法。
- 事务归属：仓储写方法接收调用方事务（ent tx 或 `pgx.Tx`）；`txDriver` 只服务 ent
  分区路径，不要把「必须走 txDriver」推广到所有仓储。
- `account_exts` 的凭据类型与父模板只需 **BPS 位** 一致：模板是 Responses provider
  （codex/bps）时是硬约束（不一致的账号装载时跳过 + 计数 + ERROR 日志）；静态通道
  模板（api_key/custom/responses-special）下的 ext 行是遗留行，读面不断言、不改行为。
  `ext.CredentialType` 始终是列布局的权威（同通道内 oauth/pat 取不同的凭据列）。
  BPS 行 `upstream_key` 恒为空。
- **服务域基座谓词只有一处实现**：`probeBaseAccountPredicate(alias)`（未导出，返回
  `enabled AND deleted_at IS NULL AND failed_at IS NULL`）是「探测目标集 = 服务域 ∩
  选择器」的唯一来源，`DueAndMissing` 与 `CountProbeTargetMatches` 都**渲染**它
  （不要各写一份）。漏掉 `failed_at` 的后果不是冗余，而是 worker 继续周期探测一个路由
  已经不会选的账号。门禁：`TestProbeBasePredicateSingleSource`（生产代码里
  `failed_at IS NULL` 只许出现 1 次）、`TestProbeTargetsFailedAccount`。
- **目标选择器只有一个谓词实现**：`probeTargetPredicate`（未导出）是三维选择器
  （维度间 AND、维度内 OR、空维不设限、坏引用 fail-closed）的唯一 SQL 实现，
  `DueAndMissing` 与 `CountProbeTargetMatches` 共用它。出现第二份判据的后果不是冗余，
  而是「读面说覆盖账号 A、worker 实际只探账号 B」且两边都不报错。
- **`probe_rule_state` 的写入点恰一处**：`SaveState`（七个事实列 + 两个计数，**没有**
  `outcome`/`reason`——它们随 `0011_probe_legacy_contract` 删除）。`AdvanceDueBulk` 只
  推进 `next_due_at`/`observed_at`，**绝不**写事实列或 `probed_at`（后者是真观测时刻，
  跳过路径碰它就是伪造观测）。「有没有有效状态行」由 `st.identity_revision` 是否非空
  判定（`DueRow.hasState`，`sql.NullInt64` 收值），`PrevState` 只填 `Observe` 消费的
  两个计数。门禁：`TestProbeStateSingleWriteSite`、`TestProbeLegacyColumnRefsAbsent`。
- **账号级条件只有一条聚合语句**（`account_conditions_repo.go`）：fresh 判据是
  「本批账号 + `probed_at` 非空 + 双向 fencing（rule_revision/identity_revision）」，
  UPSERT 与 DELETE 共用同一份 fresh SQL。刷新 = **无条件重算**，不得引入单调时间戳
  守卫——`probed_at` 集合会随规则删除/编辑收缩，单调守卫会把合法的收缩重算永久跳过。
  `probe.*` 存储词表只用 `domain.ProbeConditionType*`（SQL 里不出现字面量）。
- **`probe.quality=degraded`（labels）与投影同源**：`HasFreshDegradedCondition` 在
  同一份 fresh 片段上**只**叠加 `degraded_threshold > 0 AND consecutive_answer_failures
  >= degraded_threshold`（阈值取自 **join 出来的 `r.degraded_threshold`**，即该行所属
  规则；SQL 里不写任何字面量阈值）。不得改用 `probeRuleStateWhere` 的 degraded 筛选
  （它没有 fresh 判据）：规则停用/编辑（revision+1）后投影删行而该筛选仍命中旧格，
  0008 遗留格（`probed_at IS NULL`）同理 ⇒ labels 与 items 永久错位。
  这条谓词有**两个判别特征**，各自都有杀变异用例（否则改坏了全仓不红，P6 的 B-1）：
  ① `degraded_threshold > 0` 前置项——删掉它，非 answer 规则（阈值 0、计数 0）在
  `0 >= 0` 下让账号**永久** degraded；② 阈值取 join 出来的行所属规则值——换成任何
  字面量/包级默认值（如 3），同一账号在阈值 3 / 5 的两条规则下就得到同一结论。门禁：
  service 的 `TestConditionsLabelsRequireFresh` 子用例 ④（非 answer 阈值 0 不得降智）与
  ⑤（阈值 5 + 计数 3 不得降智、同账号阈值 3 才降智），两条都做过变异验证。
- **`degraded` 的两处 SQL 与 Go 判据必须同形**：`threshold > 0 AND 连续答错 >= threshold`
  （`threshold = 0` ⟺ `kind <> 'answer'`，由 0010 的双向 CHECK 保证）。漏掉 `threshold > 0`
  会让非 answer 规则在 `0 >= 0` 下**永久降智**；把阈值换成包级默认值会让同一计数在两条
  规则上给出同一结论。门禁：`TestDegradedFilterMatchesDomain`（SQL 过滤集合 == Go
  `IsDegraded(行阈值)` 集合）、service 的 `TestProbeDegradedPerRuleThreshold`。
- **规则删除门面是纯委托**：`Repository.DeleteProbeRule` 只返回「删规则 + 同一条语句
  取回删除前的历史命中集」（`ProbeRuleRepo.DeleteProbeRuleWithHistory`），**不**刷新
  条件投影。刷新是派生数据的 best-effort 后续（失败不影响已提交的删除、脱离请求
  取消、计入 service 八计数），三条纪律只有 service 的 `refreshProbeConditions`
  一处实现——在数据层再放一份，删除驱动的刷新就会三条全丢。
- 加新迁移建的对象**不改 PARENT 表**；`0008_probe_observer` 只 ADD COLUMN / CREATE TABLE
  （`0010_probe_rule_threshold` 同理；`0011_probe_legacy_contract` 是**收缩**，只在
  `-allow-contract` 下执行）。`probe_rules.degraded_threshold` **不得**登记进
  `postBaselineUpFiles`：那会把它拉进 baseline 裁列语义，而 `probe_rules` 不是 baseline 表。
- **`usage_logs` 缓存写 1h 两列（spec `2026-12-01-cache-ttl-billing`）**：列由
  `0013_usage_log_cache_ttl` 迁移 + `partition.go` 的两条 bootstrap-only 幂等 ALTER
  （`EnsureUsageLogPartitioned`，与 0003/err_logs 同一判例）提供；`usageLogColumnDefs` /
  `usageLogCopyColumns`（35 列）/ `0001_baseline` 是**冻结 0001 形状**，两列不得加入
  （`TestUsageLogColumnDefsStopAtBaseline` / `TestUsageLogCopyColumnsFrozen` 钉住）。
  写面 `buildUsageLogCreate` 增 `SetCacheCreation1hTokens`（恒落，ent 字段名字母序在
  `cache_creation_tokens` **之前**）+ `SetNillablePriceCacheCreation1hMillis`（nil→不落列
  = NULL）；读面 `QueryUsages` 显式映射两字段（漏映射 = API/前端恒 0/NULL 且无编译错）。
  `PostBaselineColumns` 只登记 `price_entries.cache_write_1h_per_m`，**不**登记 usage_logs
  两列。pgxmock 的 INSERT 位置参数按 ent 字母序（`price_cache_creation_1h_millis` 在
  `price_cache_creation_millis` 之前），由 `repository_test.go` fail-loud 正锚。
- 分区父表（`partitionedCreateDDL`）的新增必须同步 `catalog.PartitionParents`。
- **价格种子只 INSERT + `ON CONFLICT (model) DO NOTHING`**（`EnsureCodexSearchSeed`、
  `EnsureToolCallPriceSeeds`）：保留键（`codex-search` / `web_search` / `file_search` /
  `web_fetch`）被既有行占用时**一律不覆盖**，读回报警字符串（组合根只 WARN 不 fatal）。
  三类工具种子恒为 `mode=call` + `source=manual` + `price_per_call` 非 NULL（含 0 价
  `web_fetch`）——"0 价"与"无价(nil)"是两种语义，不许用 NULL 表达免费。litellm 同步守卫
  `WHERE source != 'manual'` 保护这些行不被整批覆盖；模板库（`testsupport/pgtest`）与
  `cmd/server` 启动都会调用，**两处必须同时存在**，否则新库与既有库的价格面分叉。

## 验证

```bash
go test ./internal/repository -count=1
```
