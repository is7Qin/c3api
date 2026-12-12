# internal/testsupport/pgtest — PG 集成测试的隔离数据库夹具

> 根 `AGENTS.md` 覆盖项目级约定。**跑 PG 测试前必读**。

## 职责

`pgtest.go` 的 `Clone` / `CloneEmpty` / `DSN` / `OpenPool` / `Precheck` / `RegisterDataLayerHooks` /
`SweepStaleTemplates` / `TemplateName`：给每个 PostgreSQL 集成测试**它自己的隔离库**，从单一已迁移
模板用 `CREATE DATABASE ... TEMPLATE` 克隆。

租一个小库是**文件级拷贝**，比每个测试重放整套 ent 迁移便宜得多，也消除了过去逼整个套件串行
（`go test -p 1`）的共享 schema 争用。

## 正确用法

```bash
export TEST_DATABASE_URL='postgres://postgres:c3api@localhost:15432/c3api_test?sslmode=disable'
export TEST_REQUIRE_PG=1

go run ./internal/testsupport/pgtestctl precheck    # 连接 / 权限 / 模板检查
go run ./internal/testsupport/pgtestctl sweep       # 清理残留模板库（失败后可重跑）
go test -p 8 -timeout 25m -count=1 ./internal/... ./cmd/... ./pkg/...
```

## 不变量 / 陷阱

- **`TEST_DATABASE_URL` 必须是完整 DSN**。缺变量时 `internal/testsupport/pgtest` 自身会红
  （`TEST_DATABASE_URL is not a full DSN`）——这是**前置条件缺失**，不是代码 bug。
- **`*_test.go` 里连这个变量名都不许出现（注释也算）**：唯一入口是 `pgtest.DSN(t)` /
  `Clone(t)` / `CloneEmpty(t)`（`TestPGTestsReadDSNOnlyThroughPgtest` 的文本 + 常量折叠
  双重门禁）。要写「怎么跑」的 shell 示例，把它放进本文件或包文档（非 `_test.go`），
  用例里只写 `go test …`（先例：`internal/db/migrate/bench_0016_pg_test.go` 指向
  `internal/db/migrate/AGENTS.md` 的命令）。例外只有 `//go:build e2e` 的手工 e2e
  （`dsn_source_gate_test.go` 的 allowlist，逐文件登记，无通配）。
- **并行度 `-p 8` 可用**：`TestPoolBuildAllocCeilings` 的耗时判据已经搬进 `//go:build perf` 的
  `TestPoolBuildPerSessionCost`（`scripts/test.sh` 末尾以 `-p 1` 单跑），默认遍只剩与负载无关的
  分配/字节上界 ⇒ 默认遍并行跑不再需要对症降并行度；仍旧怀疑时单跑该包是最快的定位手段。
- **残留模板要 sweep**：异常中断会留下 `c3api_test_template_<hash>`。
- 子包 `pgrepo` 注册数据层钩子；`pgtestctl` 是 CLI 入口。

## 验证

```bash
go run ./internal/testsupport/pgtestctl precheck
go test ./internal/testsupport/pgtest/ -count=1
```
