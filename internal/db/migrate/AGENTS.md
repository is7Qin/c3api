# internal/db/migrate — 版本化 schema

## 职责

- `migrations/NNNN_*.sql` 是 schema 唯一来源；runner 按版本执行并记账（checksum、
  `RequiredVersion`、adopt）。
- `gen/` 生成 0001 基线与 head 快照；`catalog/` 导出结构指纹与分区合法性。

## 不变量

- 已应用的 `migrations/*.sql` **不可变**（含注释），漂移会让二进制 NotReady。
- `testdata/0001.catalog.txt` 由 `gen` 重写；当前 head 的 `testdata/<tag>.catalog.txt`
  由 `-snapshot-head` 重写，禁止手改。历史版本（如 0002）已冻结，不随 head 重生成。
- 新增运行时分区父表必须登记 `catalog.PartitionParents`，否则真实库 adopt 会把分区
  报成 unexpected，gen 的 `unregisteredPartitionParent` 也会在生成时失败。
- 迁移文件必须 LF、无 BOM。
- **catalog 指纹是「每对象一行」**（`catalog.go` 的 `Static`）：PG 会把长 CHECK 折成
  多行渲染，于是那个对象在指纹里变成多行、续行不含 `|` 字段分隔符。`runner_pg_test`
  的认领表必须把续行随父对象一起认领（`claimedPrev`），不要试图在 SQL 里把 CHECK
  写成单行来回避——`pg_get_constraintdef` 的输出不受源文件排版影响。
- 0008（`probe_observer`）是 probe 面的第二次 expand：`probe_rules` 的选择器/语义参数、
  `probe_rule_state` 的七个事实列、`account_conditions` 新表。`RequiredVersion` 随之
  抬到 8（这些列/表都是请求路径与 worker 每 tick 真的读写；raw SQL 面没有 ent 自动迁移
  兜底）。

## 验证

```bash
TEST_DATABASE_URL=postgres://postgres:c3api@localhost:15432/postgres?sslmode=disable \
  go test ./internal/db/migrate/... -count=1
go run ./internal/db/migrate/gen/cmd -check
go run ./internal/db/migrate/gen/cmd -snapshot-head
```

- 0009（`group_price_overrides`）是分组价格覆盖特性：两张 raw SQL 表
  `group_price_overrides` / `group_price_override_rules`。`RequiredVersion` 随之
  抬到 9（定价快照装载在启动装配期无条件 JOIN 这两张表；head<9 的库会 42P01 ⇒
  快照 nil ⇒ 全部需计价模型 402，必须启动门拦成 readonly）。
- 0010（`probe_rule_threshold`，expand）给 `probe_rules` 加 `degraded_threshold`
  （`DEFAULT 3` + 一次回填把非 answer 行置 0 + 双向 CHECK）。**不建索引**（降智谓词的
  右值是 join 派生阈值，索引不会被选中）；**不登记 `postBaselineUpFiles`**（那是
  baseline 表加列的机制，probe_rules 是 raw SQL 面建的表）。
  阈值这三个数字有两条锚：repository 侧的 `TestProbeThresholdDefaults`（`DEFAULT` /
  `BETWEEN` ↔ `domain.ProbeDefault/MaxDegradedThreshold`）与本包的
  `TestProbeThresholdWebConstantsMatchMigration`（拿**前端** `web/src/lib/probe-rule-grid.ts`
  的 `DEFAULT/MIN/MAX_DEGRADED_THRESHOLD` 去要求 0010 出现同样的数字）。后者**必须留在
  Go 侧**：`Dockerfile` 的 web stage 只 `COPY web/ .` 就跑 `pnpm build`（内含
  `node --test`），从 web 测试里读 `internal/` 会让 web-only 树 ENOENT 而挂掉镜像构建
  （P6 复审 B-N1）；Go stage 是 `COPY . .`，两侧都能看见。
- 0011（`probe_legacy_contract`，**本树第一个 contract**）删 `probe_rule_state.outcome`/
  `.reason`、`probe_rules.group_id` 与旧的部分索引 `probe_rule_state_degraded`。
  `RequiredVersion` 随之抬到 **11**（`SaveState` 不再写 outcome，而 head=10 上该列仍是
  `NOT NULL` 无默认 ⇒ 每次探测写都 23502）。约定：
  1. contract 文件名的 `_contract` 后缀是闸门判据（`UpOptions.AllowContract`），
     默认拒跑且拒绝发生在**任何写入之前**；
  2. **down 只还原形状**：`ADD COLUMN` 只能追加 ⇒ `group_id`/`outcome`/`reason` 回滚后
     必然是**新 attnum**。任何跨删列/重建列的 down 比对都必须剥 `|attnum=\d+` 后
     **按行集合**（`catalog.Missing` 双向为空）比较，**不得**比 `Static` 字符串；本库
     走过 0011 的 down 之后，连 0008/0007 冻结快照的比对也必须是归一化的（0006 及以下
     才恢复逐字节——那时 probe 两表已被 0007 的 down 删掉）；
  3. contract 的执行是**一次性人工步骤**（`-migrate up -allow-contract`），不写进
     Job/chart 开关：见 `deploy/helm/README.md` 的三条后果与发布顺序。
- 0012（`price_cache_ttl`，**expand**）给 ent baseline 表 `price_entries` 加
  `cache_write_1h_per_m`（Anthropic 缓存写入 1h 单价，spec 2026-12-01-cache-ttl-billing）。
  **baseline 表加列** ⇒ 列登记 `repository.PostBaselineColumns()`（0001 生成器据此裁列）、
  迁移文件登记 `gen/request_patch_test.go` 的 `postBaselineUpFiles` 互锁。
- 0013（`usage_log_cache_ttl`，**expand**）给**分区父表** `usage_logs` 加
  `cache_creation_1h_tokens`（`NOT NULL DEFAULT 0`）与 `price_cache_creation_1h_millis`
  （可空）。与 0012 拆成两条是因为两种互锁不同：前者走 baseline 裁列清单，后者走
  0003 判例（列**不进** `PostBaselineColumns`、迁移**不**登记 `postBaselineUpFiles`；
  当前形状由 `repository/partition.go` 的 bootstrap-only 幂等 ALTER 补齐，与迁移文本
  逐字互锚在 `TestUsageLogCacheTTLAlterMatchesMigration`）。
- **`RequiredVersion` 已抬到 13**（0012 的 price_entries 列 + 0013 的 usage_logs 两列都是
  请求路径真的读写）。`head=10` 停在旧库、`head=12` 的库缺 0013 ⇒ 启动门均判 readonly
  （安全态，`-migrate up` 重跑补齐）。**`DBContract` 仍是 11**：0012/0013 都是 contract
  之后的连续 expand ⇒ `DBContract=11 ≠ DBHead=13`，兼容判定 `db_contract ==
  binary_contract` 不变；head 快照是 `testdata/0013.catalog.txt`（0012 的中间形状不冻结
  文件，由 `runner_pg_test.go` 的 `Up(Target:12)` 捕获）。
