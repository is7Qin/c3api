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
