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
