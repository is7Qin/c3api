# internal/db/migrate — 版本化 schema

## 职责

- `migrations/NNNN_*.sql` 是 schema 唯一来源；runner 按版本执行并记账（checksum、
  `RequiredVersion`、adopt）。
- `gen/` 生成 0001 基线与 head 快照；`catalog/` 导出结构指纹与分区合法性。

## 不变量

- 已应用的 `migrations/*.sql` **不可变**（含注释），漂移会让二进制 NotReady。
  **唯一例外 = 尚未发布的迁移**：判据是「这条文件是否已存在于 `main`」（`git ls-tree
  main -- internal/db/migrate/migrations/ | grep <NNNN>`）；查不到就说明它只活在分支上、
  任何部署都不会被它的漂移伤到，此时可以改（本次 `money-unit-scale` 就据此刻改了 0016
  的 down：`trunc(...)::bigint` → `trunc(...)`，见下文 0016 第 8 条）。**发布之后**（文件
  进了 `main`）不得再改，只能新增迁移补偿——把「还没发布」当通例是最容易踩的坑：一个
  已上线库里那条迁移的 checksum 已经被记进账本，改一个字节就是 not ready。
- `testdata/0001.catalog.txt` 由 `gen` 重写；当前 head 的 `testdata/<tag>.catalog.txt`
  由 `-snapshot-head` 重写，禁止手改。历史版本（如 0002）已冻结，不随 head 重生成。
- 新增运行时分区父表必须登记 `catalog.PartitionParents`，否则真实库 adopt 会把分区
  报成 unexpected，gen 的 `unregisteredPartitionParent` 也会在生成时失败。同时登记
  `repository.partPartitionedParents` 的引入版本 `since`。CLI 按 `Up` 返回的 `res.To`
  补分区（含 no-op），不能按 `-target` 猜库版本或忽略应有父表缺失。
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
- 0010（`probe_rule_threshold`，expand）给 `probe_rules` 加**规则级降智阈值列**
  （`DEFAULT 3` + 一次回填把非 answer 行置 0 + 双向 CHECK）。**不建索引**（降智谓词的
  右值是 join 派生阈值，索引不会被选中）；**不登记 `postBaselineUpFiles`**（那是
  baseline 表加列的机制，probe_rules 是 raw SQL 面建的表）。
  ⚠ 这一列已由 **0013**（`probe_threshold_contract`）物理删除：它的语义现在就是每条
  规则 `labels` 里 `probe.quality` 那条 label 的 `when.min_consecutive_answer_failures`。
  0010 与 0013 的 down 互为逆操作（重建列 + 从 labels 反推阈值），**钳制必须在 numeric
  空间**（先转 int 会让合法大阈值在回滚时 `integer out of range`）。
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
- 0012（`probe_rule_labels`，**纯 expand**）给 `probe_rules` 加 `labels jsonb NOT NULL
  DEFAULT '{}'`（**单行** `ADD COLUMN`：gen 的 `addColumnRE` 逐行匹配）+ 只兜
  `jsonb_typeof(labels) = 'object'` 的 shape CHECK + 幂等回填（幂等键 `labels = '{}'`；
  把 0010 的阈值翻译成种子 label）。逐键形状**不进 DB**（键是动态的，静态 CHECK 表达
  不了；唯一校验在 `domain.ParseLabels` + service 400，先例 `template_exts.request_patch`）。
  0012 **没有独立快照**：形状由 0013 的 head 快照反向覆盖，单独跑完时的形状在 down 链里
  按运行期捕获比对。
- 0013（`probe_threshold_contract`，**本树第二条 contract**）删 0010 的阈值列与它的
  双向 CHECK。`RequiredVersion` 随之抬到 **13**（`db_contract(13) > binary_contract(11)`
  会让旧二进制重启后 readonly；`db_head=12 < 13` 会让新二进制 readonly ⇒ 发布顺序是
  「缩旧副本 → up -allow-contract → 起新副本」）。**DBContract 的终值是 13**：它由
  migrations 推导（0011 + 0013 两条 contract 中最高者），0014/0015 不改变它。
- 0014（`price_cache_ttl`，**expand**）给 ent baseline 表 `price_entries` 加
  `cache_write_1h_per_m`（Anthropic 缓存写入 1h 单价，spec 2026-12-01-cache-ttl-billing）。
  **baseline 表加列** ⇒ 列登记 `repository.PostBaselineColumns()`（0001 生成器据此裁列）、
  迁移文件登记 `gen/request_patch_test.go` 的 `postBaselineUpFiles` 互锁。
  原编号是 0012，与远端已发布的 `0012_probe_rule_labels` 撞车 ⇒ 合并时重编号为 0014
  （内容不变）。
- 0015（`usage_log_cache_ttl`，**expand**）给**分区父表** `usage_logs` 加
  `cache_creation_1h_tokens`（`NOT NULL DEFAULT 0`）与 `price_cache_creation_1h_millis`
  （可空）。与 0014 拆成两条是因为两种互锁不同：前者走 baseline 裁列清单，后者走
  0003 判例（列**不进** `PostBaselineColumns`、迁移**不**登记 `postBaselineUpFiles`；
  当前形状由 `repository/partition.go` 的 bootstrap-only 幂等 ALTER 补齐，与迁移文本
  逐字互锚在 `TestUsageLogBootstrapAltersMatchMigrations`）。原编号 0013，同样因撞车
  重编号为 0015（内容不变）。
- 0016（`money_unit_scale`，**纯数据迁移、无 DDL**）把金额最小单位从 1e-5 USD 抬到
  1e-9 USD：spec §3.2 表里每一列 `UPDATE … SET col = col * 10000`（NOT NULL 列用
  `col <> 0` 跳零值、NULL 列用 `col IS NOT NULL` 保「未发布 ≠ 0 价」）。要点：
  1. **手写文件、不改 0001**：它不是 schema 变更，`gen` 的产物（0001 与 head 快照）
     只需要重跑 `-snapshot-head` 得到 `testdata/0016.catalog.txt`——它与 0015 快照
     **逐字节相同**（数据迁移不产生新对象），这正是「0016 里混进一条 ALTER 就红」的判据。
  2. **`SET LOCAL lock_timeout = '0'` 覆盖 runner 的 3s**：单位缩放必须原子，半缩放比
     停机更危险——拿不到锁就无限等，宁可让 Job 挂着也不允许「超时回滚后部分成功」。
     整条迁移仍是单事务（DDL/DML/账本行同进同退）。
  3. **顺序有意义**：先 `usage_logs` 再 `supplier_reconciliation`——后者是供应商一致性
     校验的对照组，两张表不同单位会把「单位不一致」报成「差额」。
  4. **分区父表 UPDATE**（`usage_logs`/`usage_stats`/`usage_entity_stats`）自动覆盖既有
     与未来分区；`usage_stats`/`usage_entity_stats` 保留 180d > logs 30d ⇒ 源分区可能
     已被 DROP，**不可重算**，只能原地缩放。
  5. **`redemption_uses` 没有 `type` 列** ⇒ 用 `EXISTS (… redemption_codes … type IN
     ('balance','temp_balance'))` 限类型；`concurrency` 是计数，永远不缩放。
  6. **`settings` 两个金额键**按整数串 ×10000（`numeric` 中转，避免超界脏值 22003 拖垮
     整条迁移）；非整数串**一个字节都不改**。迁移里**不能** `RAISE NOTICE`——迁移文本
     lint 禁 `DO $…`（见下一节），提示改由 `-migrate up` 的 preflight 在 Go 侧打印。
  7. **停机 preflight**：`migrate.NeedsZeroInstances()` 列出「必须先把实例缩到 0」的版本
     （当前只有 16），`cmd/server/migrate_preflight.go` 读 Redis discovery 心跳
     （`discovery.LiveMembers`，与剪除同口径）并拒绝活跃 member，除非显式
     `-allow-live-members`；Redis 不可达 fail-closed。这是 `-migrate up`「只开 DB：不连
     Redis」不变式的**唯一**破例（且只在「0016 待应用 + 未承认」时发生）。
     发布流程（`replicas=0` → 等 ≥20s → `helm upgrade` → 恢复）写在
     `deploy/helm/README.md`；反例（`job-migrate.yaml` 是 pre-upgrade hook、旧 pod 仍在
     服务；`db_head > binary_head ⇒ serve + WARN` 证明旧二进制会在新库上继续写）也记在
     0016 的文件头里，别改成「启动期缩放」。
     ⚠ **「Redis 空」≠「没人在写库」**：preflight 的唯一事实源是 discovery 心跳
     （`keyTTL` 20s / `memberTTL` 15s），一个丢了 Redis 连接却仍在服务的实例心跳已经
     消失、它照旧读写数据库，preflight 会放行。而 0016 刻意 `SET LOCAL lock_timeout='0'`
     （半缩放比停机更危险），于是 `UPDATE` 会**无限期等**那个实例的行锁——实操上的表现
     是 Job 挂到 `activeDeadlineSeconds` 被杀、单事务回滚（无半缩放），窗口一直关着。
     所以流程要求的是 `replicas=0` 把 pod **清干净**，不是「等一会没动静」。
     第二种（更安静）的半缩放面不需要行锁：僵尸实例只 **INSERT** `usage_logs` / 只写
     `0016` 不 UPDATE 的行时不会阻塞缩放事务 ⇒ 0016 正常提交并「成功」，而 0016 提交
     之后落进来的行是**旧单位**写进新单位表（同一张表混两种单位）。这种行没有任何错误
     信号，只在日后变成解释不清的营收缺口——所以前置条件与锁无关，是「不许有活实例」。
     ⚠ **禁止在 `-migrate down` 之前回旧镜像**（含 `kubectl rollout undo`、
     `helm rollback --no-hooks`）：0016 之前的二进制 head=15、**根本没有
     `needsZeroInstances` 这个概念**，而 `Decide`（`migrate.go`）只在「库落后于二进制」
     时判 readonly；`db_head > binary_head` 恰恰是它**故意放行**的 k8s 回退态
     （WARN + `/readyz` 绿）。又因 0016 无 DDL，**没有任何 42703/checksum 报错能拦** ⇒
     旧二进制照常把每个金额列读成 1/10000。**唯一判据是启动日志那一行**：

     ```json
     {"level":"warn","msg":"schema gate: serving on the expand-only guarantee","detail":"database schema head 16 is ahead of this binary's head 15 (contract watermarks equal: 13); serving on the expand-only guarantee"}
     ```
     （旧二进制只打 `msg` + 一个 `detail` 串——`logx` 是 JSON 编码，没有别的字段。
     **本分支起**这条日志额外带 `db_head`/`binary_head`/`binary_required` 结构化字段，
     但那对已在跑的旧二进制无效。）
     **为什么不做代码层信号**：`Decide` 判不出「库领先的版本是纯 expand 还是停机型
     数据迁移」——不知道那个版本就意味着不知道它改了什么；而已经跑在错单位数据上的
     那一版二进制更不可能被将来的代码救。所以控制点是发布/回滚顺序本身
     （`deploy/helm/README.md` 的 Rollback prohibition + 本节），不是运行期检查。
     处置：停机并确认实际水位，优先向前修复或从已核验备份恢复。`down` 一次只退一版
     （24→23、23→22、21→20 均未撤销 0016），禁止据此启动 15 的镜像。只有核实账本已到 15 且
     数据为旧单位，才可用对应旧镜像。
  8. **down** 同表同列 `/10000`：整数截断是**声明过的**损失（`ROLLBACK DROPS:` 行写明），
     只用于回滚到旧二进制且同样要求停机；执行前在同一事务内先锁 `keys`，若存在
     `0 < quota < 10000` 则拒绝，防止有限额度被截为 0（不限）。`supplier_settlements`/`supplier_frozen_chunks`
     的 `CHECK (> 0)` 在 1..9999 行上会让整条 down 回滚（有意：不留 0 金额行）。
  9. 钉住它的用例：`money_unit_scale_pg_test.go`（A5/A6 逐列 ×10000、不该动的列、
     down 截断）、`runner_pg_test.go`（catalog 逐字节不变、0016 待应用清单）、
     `cmd/server/migrate_preflight_pg_test.go`（A7 退出码 + 账本不动）。
- **0016 的耗时是外部上限的输入**（`bench_0016_pg_test.go`，`//go:build pgbench`，默认不跑）：
  Job 的 `activeDeadlineSeconds` 与 CLI 的 `migrateTimeout` 都必须大于实测耗时，否则
  「k8s/二进制在迁移中途杀进程」（单事务回滚、副本仍是 0 = 升级失败 + 服务不可用）。
  报告里的数字必须是可复跑的：
  `TEST_DATABASE_URL=… go test -tags pgbench -run TestBenchRun0016MillionRowsPG -timeout 40m -v ./internal/db/migrate`
  → 一行 `BENCH0016 rows=… wall=… ledger_execution_ms=… max_cost_after=…`。**这条带 DSN 的
  命令只能写在这里**：`TestPGTestsReadDSNOnlyThroughPgtest` 禁止任何 `*_test.go`（含注释）
  拼写那个环境变量名，所以 `bench_0016_pg_test.go` 的注释只写 `go test …` 并指回本节；
  用例本身经 `pgtest.Clone(t)` 取库（模板库已迁移 + 已种子，无需自读 DSN）。实测 1e6 行
  `usage_logs` = 545/634 s（空闲 PG）与 1083/1105 s（同一实例还在清上一轮 1e6 死元组，
  autovacuum 抢 I/O），故预算按 **545–1105 s/1e6 行**（Job 默认 3600 s ⇒ 最差 ~3.3e6 行、
  最好 ~6.6e6 行；CLI 的 2h ⇒ ~6.5e6–1.3e7 行）。harness 会先关掉 `usage_logs`
  各分区的 autovacuum 再测（否则测的是 autovacuum 调度，且它的连接会让 pgtest 的
  `DROP ... WITH (FORCE)` 撞 55006），跑完恢复。两个上限的一致性由
  `cmd/server/TestDeployMigrateJobAndProbes`（CLI ≥ Job，两边任何一个改小都会红）与
  `scripts/verify-helm-render.sh` 契约 l)（Job ≥ 3600s）钉住。
- **adopt 不能跨停机型迁移**：0016 是纯数据迁移，catalog 指纹与 0015 **逐字节相同**
  ⇒ 「形状对得上」证明不了数据已缩放。`adopt` 对 `needsZeroInstances()` 里的版本一律
  拒绝（文案指向「先 adopt 前一版再 `-migrate up`」），判据在 `runner.adopt` 的最前面、
  任何写入之前（`TestAdoptRefusesZeroInstanceDataMigration`）。
- 0017（`org_policy`，**expand**）建组织政策轴三表 `organizations` / `org_members` /
  `org_group_assignments`（spec 2026-12-12-org-shared-balance §4.2，P1）。与 0007/0009
  同型：**raw SQL 面、不建 ent 实体**，ent 自动迁移看不到它们 ⇒ 水位是唯一保证。
  **为什么抬水位**：政策域装载在**启动装配期**无条件读后两张表（`billing` 的
  `loadMultiplierView(loadPolicy=true)`，唯一调用者是 `ReloadMultipliers`：
  装配期显式跑一次、此后由 KindMultipliers 失效触发；既有 `Reload` 不查 org SQL），
  head<17 的库上就是 42P01 ⇒
  政策快照 nil ⇒ 组织专属倍率静默失效（用户覆盖与组默认还在，症状是「配了但不生效」）。
  三张表都是普通表 `relkind='r'`，**不**入 `catalog.PartitionParents`。
  两个**部分**唯一索引是结构约束：`org_members_active_user`（V1 单组织——放开多组织
  只能走 `_contract` 删索引，部分唯一索引不是 expand 变更）与 `org_members_one_owner`
  （一个组织同时只有一个 active owner）；两个 PK 是表约束，不另建索引。
  ⚠ `"status"` 列名**必须带双引号**：`internal/ent/schema/status_literal_gate_test.go`
  的 `gateStatusDefaultRe` 逐字要求引号形态，登记进 `gateStatusEntities`（新增
  `statusenum.OrgStatus{active,disabled}` / `OrgMembershipStatus{active,removed}`）之后
  不带引号「登记即红」；`gateAlterStatusDefaultRe` 用的是可选形态，两者别混。
- 0018（`usage_log_payer`，**expand**）给**分区父表** `usage_logs` 加付款主体两列
  `payer_kind character varying(8) NULL` / `payer_id bigint NULL` + **一条合并的**
  `NOT VALID` CHECK `usage_logs_payer_check`（成对 `(payer_kind IS NULL) =
  (payer_id IS NULL)` + 值域 `payer_kind='org'` + `payer_id > 0`；spec
  2026-12-12-org-shared-balance §4.3，K2 冻结形状）。
  **为什么抬水位**：ent 生成的 `UsageLog` 实体恒带这两列——读面（QueryUsages/计数/
  任何 ent 查询）的 SELECT 展开全部 schema 列，head<18 的库上触达即 42703；写面
  `repository.buildUsageLogCreate` 也显式声明 SetNillable 两列（P2 值为 nil ⇒ 列不落库
  = DB NULL，所以本阶段**写入**在 head<18 上不报错、但**读面**会）。两列在 P2 恒 NULL
  （组织付款决议 P3 才接线），本阶段**零行为差异**。
  **为什么只 `NOT VALID` 不 VALIDATE**：`ADD COLUMN` 已在分区父表持
  AccessExclusive，同事务 `ADD CONSTRAINT`（不带 NOT VALID）会立即全表校验、把锁持到
  commit（1.2 亿行 ≈28s，连 SELECT 都堵）；NOT VALID 只写目录。`VALIDATE CONSTRAINT`
  在 **0019**（独立事务只持 ShareUpdateExclusive）。**当前阶段验收判据 =
  `convalidated = false`**（`runner_pg_test` 的 `TestUpToHeadIsBaselineSupersetAndHeadRollsBack`
  + `cache_ttl_pg_test` 同族的列/约束断言钉住），提前 VALIDATE 即红。
  **不建索引**：P2 两列无消费者（用户两车道用 `payer_kind IS NULL` 正面白名单，谓词由
  既有 `usagelog_unbilled_id` 承担）；org 车道的部分索引属 P3。
  自举侧：`repository.usageLogPayerDDLs`（在 `usageLogCacheTTLDDLs` 之后执行）+ 迁移
  **不**登记 `postBaselineUpFiles`（分区父表加列走 0003/0015 判例）。门禁泛化：
  `usageLogAddColumnsMigrations = []int64{15, 18}` 驱动
  `TestUsageLogEntColumnsCoveredByMigrations`（并集双向覆盖）与
  `TestUsageLogBootstrapAltersMatchMigrations`（逐版本分组锚定）。
- 0019（`org_funds`，**expand**）建组织资金面：`org_wallets`（钱包行恒存在，迁移末尾
  回填存量组织 + P3 起建组织同事务插入）、`org_balance_logs`（资金流水；`settle_arrears`
  是结算路径唯一写入，`request_key` 唯一索引幂等）、`org_members` 的付款开关/额度四列、
  组织车道部分索引 `usagelog_org_unbilled_id`。**第一条语句必须是**
  `ALTER TABLE public.usage_logs VALIDATE CONSTRAINT usage_logs_payer_check`（0018 的
  NOT VALID 在此补校验）。**为什么必须在这里且必须是首句**：0018 的 `ADD COLUMN` 在分区
  父表上持 `AccessExclusive` 并**持到 commit**（所以 0018 只敢 `NOT VALID`，校验会全表扫
  1.2 亿行）；0019 若先做任何持强锁的 DDL 再 `VALIDATE`，`VALIDATE` 的
  `ShareUpdateExclusive` 锁请求会排在已持强锁之后（同事务内锁升级/排队语义），相当于再把
  强锁拖到 COMMIT、把 `lock_timeout=5s` 打穿。首句 `VALIDATE` 则只持 ShareUpdateExclusive，
  `ADD COLUMN` 的强锁早已在 0018 的独立事务里释放。本迁移**不再对 usage_logs 取
  AccessExclusive**。
  钱包回填：`INSERT INTO public.org_wallets (org_id) SELECT id FROM public.organizations
  ON CONFLICT DO NOTHING`（存量组织在升级瞬间就有钱包行——否则 org 车道把它们当幽灵、
  资金域预检读到「无钱包」⇒ 组织付款 fail-closed）；P3 起 `CreateOrganization` 在同一
  数据修改 CTE 里插入钱包行，回填只服务升级前的存量行。
  水位 18→19 的判据：资金域装载器在启动装配期无条件读两表与四个新列（此后 10s 独立
  循环 + KindMultipliers kick）、credit/debit/write_off 与 org 结算车道写它们，head<19
  就是 42P01/42703。**0019 down**：停用全部组织、排空组织车道后停机并核验备份。
  `runner.rollback` 按 advisory lock 内实际待退的版本检查；同一事务中按既有 3s 锁预算
  锁定 `organizations`、`usage_logs`（含分区）再计数，仍有 active 组织或未结算 org 行则
  拒绝，不删账本。**down 不还原 VALIDATE**（PG 没有 un-validate）——down 文件头注明，
  down 链对该步用「剥 validated= 位 + NOT VALID 后缀」的行集合比较（runner_pg_test 的
  `requireSameShapeIgnoringConstraintValidation`）。自举侧与冻结清单的边界：
  **新索引**走 `usageLogExpandIndexDDLs`（在 `usageLogPayerDDLs` 之后执行——先补列后建
  索引，否则 42703），**新列**走 `usageLogPayerDDLs`；冻结的
  `usageLogColumnDefs` / `usageLogCopyColumns` / `usageLogIndexDDLs` 一个字不动
  （`TestUsageLogOrgIndexMatchesBootstrap` 钉迁移↔自举逐字同源）。
- 0020（`org_invites`，**expand**）建组织 owner 面全量的两张 raw SQL 表
  `org_invites` / `org_audit_log`（spec 2026-12-12-org-shared-balance §4.5 / §9.3，P4）。
  与 0007/0009/0017/0019 同型：**raw SQL 面、不建 ent 实体**，ent 自动迁移看不到它们 ⇒
  水位是唯一保证。**为什么抬水位**：`/api/user/org/invites*` 与
  `/api/user/me/invitations*` 读写 `org_invites`；转账/成员软删/额度重置/组织改名在
  事务内写 `org_audit_log`（资金命令的唯一 actor 事实）。head<20 的库上就是 42P01。
  三条结构约束：`org_invites_token_hash` 唯一索引（**按 token accept** —— 按自增 id
  accept 等于枚举即抢他人邀请，review-authz S3）；部分唯一
  `org_invites_pending (org_id, email_normalized) WHERE status='pending'`（resend 复用
  行、并发重复邀请撞 23505 ⇒ 409）；`org_audit_log_request_key` 部分唯一
  （`(org_id, request_key) WHERE request_key IS NOT NULL`，转账幂等作用域）。
  `org_invites` **不存 role 列**（邀请恒为 member：消灭「造 owner 邀请」的越权面，
  也免掉一个值域枚举的 contract 债）；`org_audit_log.action` 是**形状** CHECK
  （`^[a-z_]{1,32}$`），词表由 `domain.OrgAuditAction*` 常量收敛（与
  `org_balance_logs.kind` 同一纪律）。两表都是普通表 `relkind='r'`，**不**入
  `catalog.PartitionParents`。
- 0021（`org_reports`，**expand**）建 `usage_org_group_hourly` 的**分区父表**
  （组织 × 分组 × UTC **小时**；PARTITION BY RANGE (bucket_time)，按天分区；spec
  2026-12-12-org-shared-balance §4.1 / §12-P5，P5）+
  `org_balance_logs` / `org_audit_log` 的普通 `(org_id)` 索引。与 0007/0009/0017/… 同型：
  **raw SQL 面、不建 ent 实体**，ent 自动迁移看不到它 ⇒ 水位是唯一保证。**为什么抬水位**：
  组织用量报表（admin `/organizations/{id}/usage/by-group`、owner `/api/user/org/usage`）
  读该表，head<21 的库上就是 42P01。**为什么是一张新表**：两套既有桶都装不下
  「组织×分组」——`usage_stats` 无 payer、`usage_entity_stats` 只有一条实体轴（无
  group 列），而 `(org, model, group)` 三维交叉是 K16-① 明令禁止的爆炸形态；把
  `(org, group)` 编码进 `entity_id` 是 K16-⑤ 的禁止写法。
  **为什么是小时桶（「小时存、日读」，K16-③；round-1 修正）**：写侧必须与
  `usage_stats` / `usage_entity_stats` 同形——DELETE+INSERT 范围 = 聚合窗口
  `[delFrom, delTo)`（默认 5 分钟一轮只重算 `[trunc_hour(W), trunc_hour(T)+1h)`，
  每轮成本有界、增量可重算、崩溃重放幂等）；**日粒度只在读取面**由 ≤24 个小时桶求和
  合成（谓词写在小时间列上、`::date` 只做输出分组）。若写日桶，部分日无法被
  DELETE+INSERT 覆盖 ⇒ 每轮必须重算「今天 00:00 → now」（20:00 时每轮 20 小时，
  288 轮/天 ≈ **240× 当日数据重复扫描**，round-1 评审否决的形态）。
  行数上界 = 活跃 (org,group) 组合 × **24 × 天数**（≤100 组来自 `PUT group-assignments`
  的结构性上限，K16-④；GROUP BY 天然稀疏，不是笛卡尔积）。**为什么按天分区（P5 fix
  round1 F1）**：非分区 + 有界 DELETE 的删除吞吐上限只有 12 万行/天（5000 行/时 ×
  1 轮/时），约 50 个满活跃组织（×100 组）即饱和，`stats_retention_days` 调 7 或 400
  都挡不住无界增长；分区后保留 = **O(1) DROP 过期日分区**（与 `usage_stats` /
  `usage_entity_stats` 同一 `StatsRetentionDays` 循环 DROP+预建）。迁移**只建父表**，
  日分区由 `EnsurePartitionsAtVersion` 预建；父表已登记 `catalog.PartitionParents`
  与 `repository.partPartitionedParents`——**allowlist 现为 8 张**（4 张有 ent 实体的
  分区父表 + 4 张 raw SQL 面：`routing_quality_fact` / `routing_flow_fact` /
  `attempt_logs` / 本表），本表属后者。本表**无 id 列/序列**（唯一键就是业务键
  `(org_id, bucket_time, group_id)`，已含分区键）。`group_id` 有
  `→ groups(id)` 外键 ⇒ 写侧只收 `group_id IS NOT NULL` 的真实分组行（不 COALESCE
  成 0）；组织/组都是软删（行恒在）⇒ 外键成立。**不回填**（K18）：桶是前向聚合，
  组织分组统计自上线起；UI 不提示该事实。
- 0022（`wallet_active_grant_index`，**expand、纯加一条索引、不抬水位**）给
  `temp_balances` 加未过期正额部分索引 `tempbalance_active_grant ON public.temp_balances
  (user_id) INCLUDE (expires_at, amount) WHERE amount > 0`（spec `wallet-spendable`）。服务
  钱包「可花 = 余额 + 未过期授信」装载（`internal/repository/user_repo.go` `LoadWallets`
  的单 SQL 内层聚合）。**谓词只含 `amount > 0`**：`now()` 不是 immutable，进不了部分索引
  谓词；过期过滤留在查询侧 `expires_at IS NULL OR expires_at > now()`。**纯 expand、不删
  任何既有对象**：0001 的 `tempbalance_user_id_expires_at (user_id, expires_at)` 索引与
  `temp_balances → users` 外键（ON DELETE NO ACTION）原样保留。**不抬 `RequiredVersion`**
  （仍 21：缺索引只是装载慢，不是请求路径的 42P01/42703）；`DBHead` 前进到 22、
  `DBContract` 仍停在 13。大库 runbook = 带外 `CREATE INDEX CONCURRENTLY`（只能写在 up
  文件头的 `--` 注释里：正文出现会被 `forbiddenSQLPattern` 拒）。
- 0023（`subscription_core`，**expand、抬水位到 23**）建订阅制地基：四张 **raw SQL 表**
  `subscription_plans`（套餐目录）/ `subscriptions`（一人一活跃）/ `subscription_cycles`
  （每周期一行）/ `subscription_events`（状态迁移审计），外加**既有表** `orders` 的四列
  `kind`（DEFAULT `'topup'` + 值域 CHECK）/`subscription_id`（FK `ON DELETE SET NULL`）/
  `cycle_index`/`segment`（nullable CHECK）与一条 `(kind, status, created_at)` 索引
  （spec `subscription-schema` D1；设计 `subscription-plans` v11 §6.1/§6.2/§7.1–§7.3）。
  **为什么是手写 SQL（不是 ent schema）**：`0001_baseline` 是 ent 生成物
  （`gen.go` 的 `entmigrate.NewSchema(drv).WriteTo(...)`），给 `internal/ent/schema` 加表
  会**重写 0001** ⇒ 已应用库 checksum 漂移 ⇒ 启动门 NotReady。与 0007/0009/0017/0019/0020
  同型：D2 的 repository 走 raw SQL（照 `org_repo.go`/`partition.go`），
  `internal/ent/**` **零改动**，`repository.PostBaselineColumns()` 也**不得**登记这四列
  （那是 0001 生成器的裁列清单；`repo` 的 orders 实体保持原样 ⇒ 订阅订单的读写走 raw SQL）。
  **为什么抬水位**：D2 起请求路径真的读写这四张表与 orders 的四列（套餐 CRUD、订阅管理面/
  用户面、发放与收口、sweep worker），head<23 的库上就是 42P01/42703。
  **两个不变量（写进 up 文件头，D2 写面必须遵守）**：① `subscription_plans` **只软删**
  （`deleted_at`）、永不硬删——这是 `subscriptions.plan_id` / `subscription_cycles.plan_id`
  用 NO ACTION 外键的前提；② `subscription_cycles.group_id` 与 `grant_temp_balance_id`
  **不建外键**（前者是条款快照，组硬删不得改写历史行；后者是审计引用，D9 删用户时
  NO ACTION 会 23503、CASCADE 会误删审计周期行）。
  **唯一性/索引**：`subscriptions` 的部分唯一 `(user_id) WHERE status IN
  ('pending','active','grace')`（一人一活跃，**含排期未开始**）、`subscription_cycles` 的
  `UNIQUE (subscription_id, cycle_index, segment)`（发放幂等闸门）与部分唯一
  `(order_id) WHERE order_id IS NOT NULL`（一期一张付款单）都在**新表**上 ⇒ 属 expand；
  `orders` 上的两个部分唯一（`kind='subscription' AND status='pending'` 等）是既有表的
  tightening ⇒ **只能随 `0024_subscription_contract`** 落，0023 里一个都没有。
  **大库锁窗口**：`orders` 是既有热表 + 迁移逐条单事务 ⇒ ⑤ 段取到的最强锁持到 COMMIT，
  三条带校验 CHECK 的**全表扫描**与那条非并发 btree 索引把 `orders` 的读写都压住（实测
  锁级：`ADD COLUMN`/`ADD CONSTRAINT CHECK` = AccessExclusive、`CREATE INDEX` = Share、
  FK 校验 = ShareRowExclusive）；带外 runbook（`NOT VALID` → 独立事务
  `VALIDATE CONSTRAINT` + `CREATE INDEX CONCURRENTLY`，或择低峰升级）写在 up 文件头，
  口径同 0022——`CONCURRENTLY` 只能出现在 `--` 注释里（正文会被 `forbiddenSQLPattern` 拒），
  且 0023 不是幂等文本 ⇒ 带外预建只能配**新迁移**，不能「先带外建、再跑本文件」。
  四张表都是普通表 `relkind='r'`，**不**入 `catalog.PartitionParents` /
  `repository.partPartitionedParents`（无日分区；`subscription_events` 的保留期是有界
  DELETE，不是 DROP 分区）。**down 是精确逆序**（先拆 orders 的索引/约束/四列，再按
  依赖倒序 DROP 四表）⇒ down 后 catalog **逐字节**回到 at0022。
- 0024（`subscription_contract`，**第三条 contract、不动水位**）是订阅契约步
  （spec `subscription-contract`；设计 `subscription-plans` v14 §16 + E2 修复轮）：
  ① D9 的 `temp_balances → users` 外键动作 `NO ACTION` → **ON DELETE CASCADE**；
  ② `orders` 的**两条部分唯一**（`orders_one_pending_subscription_per_user`
  `(user_id) WHERE kind='subscription' AND status='pending'`、
  `orders_one_pending_segment` `(subscription_id, cycle_index, segment) WHERE
  subscription_id IS NOT NULL AND status='pending'`）；③ 一条**部分**普通索引
  `orders_subscription_slot` `(subscription_id, cycle_index, segment, status) WHERE
  subscription_id IS NOT NULL`（E2 批准的第 3 条：sweep 每轮对 A/B 各 200 个订阅查同槽
  订单，0024 之前是 `O(订阅数 × orders)` 顺序扫描）。**为什么必须是 contract**：
  `catalog.ExpandOnly` 把「既有表上新增 UNIQUE」与「既有对象定义变更（外键动作）」判成
  tightening；三条新索引里两条唯一 + 外键 `def=` 行改写，都是 0022 → head 超集断言的
  反向。**零事实丢失**：只建索引 + 换外键动作，不删表/列/行。
  **执行是一次性人工步骤**（不进 helm Job）：缩旧副本到 0 → 新镜像
  `-migrate up -allow-contract` → `helm upgrade`；裸 `-migrate up` 会被 contract 闸门
  拒绝并且**发生在任何写入之前**。`RequiredVersion` **仍是 23**（只收紧约束、不加
  列/表 ⇒ 新二进制在 **head=23 / contract=13** 的库上静默 serve：head 闸门是
  `db_head < RequiredVersion`，`db_head(23) >= 23` 通过——`db_head(23) <
  binary_head(24)` 本身**不**判 readonly，head=22 才 readonly；contract 闸门只拦
  `db_contract > binary_contract`，`db_contract(13) < binary_contract(24)` 不触发收缩
  判定 ⇒ **静默** serve，连 expand-only WARN 都不打），`DBContract` 从 13 **前进到 24**
  （**旧**二进制的 `BinaryContract` 停在 0013 = **13**，它在 24 库上重启后
  `db_contract(24) > binary_contract(13)` ⇒ readonly；非对称只朝一个方向，见
  `deploy/helm/README.md`）。
  `needsZeroInstances()` 仍 `{16}`——停机清单里的版本必须是 **expand** 阶段
  （`decide_test.go` 的判据），contract 的闸门是 `-allow-contract`，不是停机。
  **前置清理 SQL 写在 up 文件头**（**升级前必须执行**，迁移正文刻意不做 preflight）：
  一人多张未决订阅单、同槽多张未决单、**挂在终态订阅上/无订阅的孤儿未决单**各一条
  `UPDATE orders SET status='closed'`
  （保留最新一张，**不删行**——订单是财务事实）；不清理则 up 以 **23505 +
  `DETAIL: Key (…) is duplicated`** 失败、整条事务回滚、库仍停在 23。
  **锁窗口**：`DROP/ADD CONSTRAINT FOREIGN KEY` 在 `temp_balances` 上取 AccessExclusive
  （并对 `users` 取 ShareRowExclusive，ADD 会全表扫描校验存量行）；三条非并发
  `CREATE INDEX` 各取 `orders` 上的 Share（堵写不堵读：Share 与 AccessShare 兼容；
  Share 与外键校验的 ShareRowExclusive **互斥**，但后者只落在 `temp_balances`/`users`、
  与 `orders` **不同表** ⇒ 两段之间不争用）并各做一次全表构建。大库 runbook = 三条索引
  带外 `CONCURRENTLY`（只能写在 `--` 注释里：正文会被 `forbiddenSQLPattern` 拒）+ 择
  低峰跑本文件；本文件**不是幂等文本**（刻意不写 `IF NOT EXISTS`）⇒ 带外预建必须落在
  **新迁移**里。**down** = 先拆三条索引、再把外键动作改回 `NO ACTION`（同名约束
  `DROP` + `ADD`，不重建列 ⇒ attnum/indkey 不漂移）⇒ catalog **逐字节**回到 at0023。
  **业务侧已同步收口**（否则唯一索引在真实数据上就是「用户永久 409」）：checkout 用
  `CancelAbandonedPurchasePendings` 的单条三 CTE 语句关掉旧未决订阅单**与它的过期单**、
  **以及该用户名下挂在终态订阅（canceled/expired）上/无订阅的孤儿未决单**、吊销/
  终止按**全槽**关单（`ClosePendingSubscriptionOrders(…, -1, -1)`）、sweep 把
  `CreateSubscriptionOrder` 的 23505 当可预期失败 `Warn` 掉（不计 `Failures`、不计
  money 错；外键 23503 与其它 conflict **不**误标成该 Warn，仍计 `Failures`）。
  细节在 `internal/repository/AGENTS.md` 与 `internal/service/AGENTS.md`。
  **弃单的迟到付款口径**：被关掉（`closed`）的单若仍收到成功回调，走既有
  「已关单收到成功通知」分支（`fail_reason='closed'`）——**不建周期、不发授信、不写
  余额流水/账务行**，钱留在渠道侧等人工退款；`closed` 永不进
  `Σ orders(kind='subscription', status='paid').credit_milli` 的现金流快照。
- **`RequiredVersion` 已抬到 23**（0016 改了既有金额数据的**语义**——本二进制按 1e-9
  解读全部金额列，head<16 的库上读出来是 1/10000，资损级错误必须拦在启动门而不是运行期
  换算兜底；0017–0021 的组织面五条同样是请求路径/启动装配期真的读写的连续 expand；0022
  只加一条 `temp_balances` 部分索引、不改语义 ⇒ **不抬水位**；**0023 抬到 23**：订阅四表与
  orders 四列是 D2 起请求路径真的读写的结构，raw SQL 面无 ent 自动迁移兜底）。
  `head<23` 的库一律启动门判 readonly（安全态，`-migrate up` 重跑补齐）。
  **`DBContract` 从 13 前进到 24**：0014…0023 都是 0013 contract 之后的连续 expand，
  0024 是**第三条 contract**（`0024_subscription_contract`）⇒ `DBContract=24`、
  `DBHead=24`（这个版本两者相等只是巧合，判据仍是 `db_contract == binary_contract`）。
  `needsZeroInstances()` 仍 `{16}`（0023/0024 都是纯 DDL、无数据回填、不需要停机滚升；
  0024 更是 contract，走 `-allow-contract` 而不是停机清单）。
  head 快照是 `testdata/0024.catalog.txt`（上一版 head 快照 `0023.catalog.txt` 与更早的
  `0022.catalog.txt` / `0021.catalog.txt` 保留为历史冻结）。**快照文件保留判据**（见上文第 2 条不变量：
  只有「当前 head」与「曾随发布冻结的历史版本」各留一份）：0015 快照是历史冻结，
  0016 是纯数据迁移、快照与 0015 **逐字节相同**（两个都留——「相同」本身就是它的判据）；
  组织五条 0017–0020 尚未随任何发布冻结 ⇒ **不生成中间快照文件**，中间形状由
  `runner_pg_test.go` 的 `Up(Target:17..20)` 运行期捕获、down 链按捕获的形状比对
  （0014 的中间形状同理，由 `Up(Target:14)` 捕获；0021/0022/0023 是历史 head，中间形状
  由 `runner_pg_test.go` 的 `Up(Target:21)`/`Up(Target:22)`/`Up(Target:23)` 运行期捕获为
  `at0021`/`at0022`/`at0023`，down 链比对的是该运行期形状；
  `0021.catalog.txt`/`0022.catalog.txt`/`0023.catalog.txt` 不参与 down 链，它们的逐字节
  锚是同段 `Snapshot("0021")`/`Snapshot("0022")`/`Snapshot("0023")` 的
  `want00NN.Static == at00NN.Static` 断言）。**0024 是第一份记录 contract 之后形状的
  head 快照**：它与 0023 快照的差异恰好是「旧外键定义消失 + 三条索引出现」，逐字节比对
  因此是「契约真的落地」的机械证据（`runner_pg_test.go` 的 0024 段与
  `subscription_contract_pg_test.go`）。

- 0029（`order_admin_actions`，**expand**）只建一张 raw 表，不回填、不改 `orders` 或 ent。
  管理订单详情和人工操作依赖该表，`RequiredVersion=29`，`DBContract=24`，
  `NeedsZeroInstances()` 仍是 `{16,25,28}`；head 快照 `testdata/0029.catalog.txt`。
  同单最多一次关单、一次收款，收款凭证号和关联调账流水分别全局唯一；操作人 ID 保留历史值。
  **升级须隔离管理订单写入**：旧实例可无口令强关；不能隔离就停服，跨 0028 仍必须停机。
  down 同事务先取 `ACCESS EXCLUSIVE` 锁，仅空表可退，非空必须向前修复。详见 `deploy/helm/README.md`。

## 迁移文本禁用构造（`migrate.go` 的 `forbiddenSQLPattern`）

所有 phase 的 **up.sql** 都禁 `DO $…` 块与 `CREATE INDEX CONCURRENTLY`：前者让文本
lint 出现盲区，后者与「单事务」互斥。**后果**：`RAISE NOTICE/EXCEPTION`（只有 PL/pgSQL
才有）在 up 迁移里不可用——需要「迁移时告诉运维一件事」时，正确做法是 Go 侧打印（先例：
0016 的 settings 提示在 `cmd/server/migrate_preflight.go`）。
`validateSQL` 只看 `m.UpSQL`（`forbiddenSQLPattern` 是对 up 文件跑的），所以 0002 的
**down** 至今保留着 `DO $$ … RAISE EXCEPTION` 的前置检查——那是合法的，别把它当成
「up 也能写 DO 块」的先例。
