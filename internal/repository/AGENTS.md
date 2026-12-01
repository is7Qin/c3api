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
- **目标选择器只有一个谓词实现**：`probeTargetPredicate`（未导出）是三维选择器
  （维度间 AND、维度内 OR、空维不设限、坏引用 fail-closed）的唯一 SQL 实现，
  `DueAndMissing` 与 `CountProbeTargetMatches` 共用它。出现第二份判据的后果不是冗余，
  而是「读面说覆盖账号 A、worker 实际只探账号 B」且两边都不报错。
- **`probe_rule_state` 的写入点恰一处**：`SaveState`（含 outcome/reason 兼容镜像与
  七个事实列）。`AdvanceDueBulk` 只推进 `next_due_at`/`observed_at`，**绝不**写判定列
  或 `probed_at`（后者是真观测时刻，跳过路径碰它就是伪造观测）。门禁：
  `TestProbeStateSingleWriteSite`。
- **账号级条件只有一条聚合语句**（`account_conditions_repo.go`）：fresh 判据是
  「本批账号 + `probed_at` 非空 + 双向 fencing（rule_revision/identity_revision）」，
  UPSERT 与 DELETE 共用同一份 fresh SQL。刷新 = **无条件重算**，不得引入单调时间戳
  守卫——`probed_at` 集合会随规则删除/编辑收缩，单调守卫会把合法的收缩重算永久跳过。
  `probe.*` 存储词表只用 `domain.ProbeConditionType*`（SQL 里不出现字面量）。
- **`probe.quality=degraded`（labels）与投影同源**：`HasFreshDegradedCondition` 在
  同一份 fresh 片段上**只**叠加 `outcome='fail' AND 连续答错 >= 阈值`（阈值与 outcome
  取值由 Go 传入，SQL 不写字面量）。不得改用 `probeRuleStateWhere` 的 degraded 筛选
  （只有 outcome/计数、没有 fresh 判据）：规则停用/编辑（revision+1）后投影删行而
  该筛选仍命中旧格，0008 遗留格（`probed_at IS NULL`）同理 ⇒ labels 与 items 永久错位。
- **规则删除门面是纯委托**：`Repository.DeleteProbeRule` 只返回「删规则 + 同一条语句
  取回删除前的历史命中集」（`ProbeRuleRepo.DeleteProbeRuleWithHistory`），**不**刷新
  条件投影。刷新是派生数据的 best-effort 后续（失败不影响已提交的删除、脱离请求
  取消、计入 service 八计数），三条纪律只有 service 的 `refreshProbeConditions`
  一处实现——在数据层再放一份，删除驱动的刷新就会三条全丢。
- 加新迁移建的对象**不改 PARENT 表**；`0008_probe_observer` 只 ADD COLUMN / CREATE TABLE。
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
