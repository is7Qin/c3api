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
- **`RequiredVersion` 已抬到 20**（0014 的 price_entries 列 + 0015 的 usage_logs 两列 +
  0016 的组织政策轴三表 + 0017 的 usage_logs 付款主体两列 + 0018 的组织资金面两表/
  成员四列/组织车道索引 + 0019 的组织邀请/审计两表 + 0020 的 `usage_org_group_hourly`
  都是请求路径/启动装配期真的读写）。
  `head<20` 的库一律启动门判 readonly（安全态，`-migrate up` 重跑补齐）。
  **`DBContract` 停在 13**：0014…0020 都是 0013 contract 之后的连续
  expand ⇒ `DBContract=13 ≠ DBHead=20`，兼容判定 `db_contract == binary_contract` 不变；
  head 快照是 `testdata/0020.catalog.txt`（0014 的中间形状不冻结文件，由
  `runner_pg_test.go` 的 `Up(Target:14)` 捕获；0015…0019 的形状自本版起成为
  **历史冻结**快照，down 链按它们比对）。
- 0020（`org_reports`，**expand**）建 `usage_org_group_hourly` 的**分区父表**
  （组织 × 分组 × UTC **小时**；PARTITION BY RANGE (bucket_time)，按天分区；spec
  2026-12-12-org-shared-balance §4.1 / §12-P5，P5）+
  `org_balance_logs` / `org_audit_log` 的普通 `(org_id)` 索引。与 0007/0009/0016/… 同型：
  **raw SQL 面、不建 ent 实体**，ent 自动迁移看不到它 ⇒ 水位是唯一保证。**为什么抬水位**：
  组织用量报表（admin `/organizations/{id}/usage/by-group`、owner `/api/user/org/usage`）
  读该表，head<20 的库上就是 42P01。**为什么是一张新表**：两套既有桶都装不下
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
  日分区由 `EnsureAllTablePartitions` 预建；父表已登记 `catalog.PartitionParents`
  与 `repository.partPartitionedParents`。本表**无 id 列/序列**（唯一键就是业务键
  `(org_id, bucket_time, group_id)`，已含分区键）。`group_id` 有
  `→ groups(id)` 外键 ⇒ 写侧只收 `group_id IS NOT NULL` 的真实分组行（不 COALESCE
  成 0）；组织/组都是软删（行恒在）⇒ 外键成立。**不回填**（K18）：桶是前向聚合，
  组织分组统计自上线起；UI 不提示该事实。
- 0019（`org_invites`，**expand**）建组织 owner 面全量的两张 raw SQL 表
  `org_invites` / `org_audit_log`（spec 2026-12-12-org-shared-balance §4.5 / §9.3，P4）。
  与 0007/0009/0016/0018 同型：**raw SQL 面、不建 ent 实体**，ent 自动迁移看不到它们 ⇒
  水位是唯一保证。**为什么抬水位**：`/api/user/org/invites*` 与
  `/api/user/me/invitations*` 读写 `org_invites`；转账/成员软删/额度重置/组织改名在
  事务内写 `org_audit_log`（资金命令的唯一 actor 事实）。head<19 的库上就是 42P01。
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
- 0016（`org_policy`，**expand**）建组织政策轴三表 `organizations` / `org_members` /
  `org_group_assignments`（spec 2026-12-12-org-shared-balance §4.2，P1）。与 0007/0009
  同型：**raw SQL 面、不建 ent 实体**，ent 自动迁移看不到它们 ⇒ 水位是唯一保证。
  **为什么抬水位**：政策域装载在**启动装配期**无条件读后两张表（`billing` 的
  `loadMultiplierView(loadPolicy=true)`，唯一调用者是 `ReloadMultipliers`：
  装配期显式跑一次、此后由 KindMultipliers 失效触发；既有 `Reload` 不查 org SQL），
  head<16 的库上就是 42P01 ⇒
  政策快照 nil ⇒ 组织专属倍率静默失效（用户覆盖与组默认还在，症状是「配了但不生效」）。
  三张表都是普通表 `relkind='r'`，**不**入 `catalog.PartitionParents`。
  两个**部分**唯一索引是结构约束：`org_members_active_user`（V1 单组织——放开多组织
  只能走 `_contract` 删索引，部分唯一索引不是 expand 变更）与 `org_members_one_owner`
  （一个组织同时只有一个 active owner）；两个 PK 是表约束，不另建索引。
  ⚠ `"status"` 列名**必须带双引号**：`internal/ent/schema/status_literal_gate_test.go`
  的 `gateStatusDefaultRe` 逐字要求引号形态，登记进 `gateStatusEntities`（新增
  `statusenum.OrgStatus{active,disabled}` / `OrgMembershipStatus{active,removed}`）之后
  不带引号「登记即红」；`gateAlterStatusDefaultRe` 用的是可选形态，两者别混。
- 0018（`org_funds`，**expand**）建组织资金面：`org_wallets`（钱包行恒存在，迁移末尾
  回填存量组织 + P3 起建组织同事务插入）、`org_balance_logs`（资金流水；`settle_arrears`
  是结算路径唯一写入，`request_key` 唯一索引幂等）、`org_members` 的付款开关/额度四列、
  组织车道部分索引 `usagelog_org_unbilled_id`。**第一条语句必须是**
  `ALTER TABLE public.usage_logs VALIDATE CONSTRAINT usage_logs_payer_check`（0017 的
  NOT VALID 在此补校验）。**为什么必须在这里且必须是首句**：0017 的 `ADD COLUMN` 在分区
  父表上持 `AccessExclusive` 并**持到 commit**（所以 0017 只敢 `NOT VALID`，校验会全表扫
  1.2 亿行）；0018 若先做任何持强锁的 DDL 再 `VALIDATE`，`VALIDATE` 的
  `ShareUpdateExclusive` 锁请求会排在已持强锁之后（同事务内锁升级/排队语义），相当于再把
  强锁拖到 COMMIT、把 `lock_timeout=5s` 打穿。首句 `VALIDATE` 则只持 ShareUpdateExclusive，
  `ADD COLUMN` 的强锁早已在 0017 的独立事务里释放。本迁移**不再对 usage_logs 取
  AccessExclusive**。
  钱包回填：`INSERT INTO public.org_wallets (org_id) SELECT id FROM public.organizations
  ON CONFLICT DO NOTHING`（存量组织在升级瞬间就有钱包行——否则 org 车道把它们当幽灵、
  资金域预检读到「无钱包」⇒ 组织付款 fail-closed）；P3 起 `CreateOrganization` 在同一
  数据修改 CTE 里插入钱包行，回填只服务升级前的存量行。
  水位 17→18 的判据：资金域装载器在启动装配期无条件读两表与四个新列（此后 10s 独立
  循环 + KindMultipliers kick）、credit/debit/write_off 与 org 结算车道写它们，head<18
  就是 42P01/42703。**down 不还原 VALIDATE**（PG 没有 un-validate）——down 文件头注明，
  down 链对该步用「剥 validated= 位 + NOT VALID 后缀」的行集合比较（runner_pg_test 的
  `requireSameShapeIgnoringConstraintValidation`）。自举侧与冻结清单的边界：
  **新索引**走 `usageLogExpandIndexDDLs`（在 `usageLogPayerDDLs` 之后执行——先补列后建
  索引，否则 42703），**新列**走 `usageLogPayerDDLs`；冻结的
  `usageLogColumnDefs` / `usageLogCopyColumns` / `usageLogIndexDDLs` 一个字不动
  （`TestUsageLogOrgIndexMatchesBootstrap` 钉迁移↔自举逐字同源）。
- 0017（`usage_log_payer`，**expand**）给**分区父表** `usage_logs` 加付款主体两列
  `payer_kind character varying(8) NULL` / `payer_id bigint NULL` + **一条合并的**
  `NOT VALID` CHECK `usage_logs_payer_check`（成对 `(payer_kind IS NULL) =
  (payer_id IS NULL)` + 值域 `payer_kind='org'` + `payer_id > 0`；spec
  2026-12-12-org-shared-balance §4.3，K2 冻结形状）。
  **为什么抬水位**：ent 生成的 `UsageLog` 实体恒带这两列——读面（QueryUsages/计数/
  任何 ent 查询）的 SELECT 展开全部 schema 列，head<17 的库上触达即 42703；写面
  `repository.buildUsageLogCreate` 也显式声明 SetNillable 两列（P2 值为 nil ⇒ 列不落库
  = DB NULL，所以本阶段**写入**在 head<17 上不报错、但**读面**会）。两列在 P2 恒 NULL
  （组织付款决议 P3 才接线），本阶段**零行为差异**。
  **为什么只 `NOT VALID` 不 VALIDATE**：`ADD COLUMN` 已在分区父表持
  AccessExclusive，同事务 `ADD CONSTRAINT`（不带 NOT VALID）会立即全表校验、把锁持到
  commit（1.2 亿行 ≈28s，连 SELECT 都堵）；NOT VALID 只写目录。`VALIDATE CONSTRAINT`
  在 **0018**（独立事务只持 ShareUpdateExclusive）。**当前阶段验收判据 =
  `convalidated = false`**（`runner_pg_test` 的 `TestUpToHeadIsBaselineSupersetAndHeadRollsBack`
  + `cache_ttl_pg_test` 同族的列/约束断言钉住），提前 VALIDATE 即红。
  **不建索引**：P2 两列无消费者（用户两车道用 `payer_kind IS NULL` 正面白名单，谓词由
  既有 `usagelog_unbilled_id` 承担）；org 车道的部分索引属 P3。
  自举侧：`repository.usageLogPayerDDLs`（在 `usageLogCacheTTLDDLs` 之后执行）+ 迁移
  **不**登记 `postBaselineUpFiles`（分区父表加列走 0003/0015 判例）。门禁泛化：
  `usageLogAddColumnsMigrations = []int64{15, 17}` 驱动
  `TestUsageLogEntColumnsCoveredByMigrations`（并集双向覆盖）与
  `TestUsageLogBootstrapAltersMatchMigrations`（逐版本分组锚定）。
