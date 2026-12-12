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
- **labels 的判据是「一份 Go 实现 + 两段 SQL 表述」**（spec probe-labels-picker §4.3）：
  Go 侧唯一实现是 `domain.ProbeLabels.Match`；SQL 侧有两处，各自只服务一个行源——
  (a) states 列表的过滤谓词 `probeLabelFilterPredicate`（`probeRuleStateWhere` 里拼，
  `(key, value)` 走参数、谓词本体是常量），(c) `/accounts/{id}/conditions` 的
  `probeConditionsLabelsSQL`（fresh 片段 + `CROSS JOIN LATERAL jsonb_each(f.labels)`）。
  两段共用**四道硬门**（**SQL 侧的逐条 spec 形状门**），但**失效模式分两族**：①②③ 缺了
  是**静默 fail-open**（脏行照样命中、不报错），④ 缺了是**整页 500**（不是 fail-open）。
  ① `jsonb_typeof(l.spec) = 'object'`；② `jsonb_typeof(l.spec->'when') = 'object'`
  （缺 ② 时 `when` 是字符串/数组的脏行会**命中所有行**：三个 `NOT (… ? …)` 恒真）；
  ③ `min_consecutive_answer_failures` 的 **`f.kind = 'answer'` 前置项**（非 answer 规则上
  该计数**保持前值**，删掉它陈旧计数就命中一条不该命中的 label——这是上一单
  `threshold > 0` 的等价物，真库实测 t → f）；
  ④ 阈值先过 `jsonb_typeof(...)='number'` 再 `::numeric`：`'abc'::numeric` 抛 22P02 ⇒
  states 列表**整页失败**、conditions 查询同样报错（永远到不了 `labels_corrupt`）。
  杀手：②③ 由 `TestLabelsSQLMatchesDomain`（(a) 面）与
  `TestProbeLabelsAnswerCounterNeedsAnswerKind`（(c) 面）红；④ 的 (c) 面由后者第二个子用例
  的 `min_latency_ms: "abc"` 变体红，**(a) 面**由 `TestLabelsSQLMatchesDomain` 的 `wDirtyNum`
  格红（P7 整支评审 O-1 补的夹具：④ 的后果是 500 而不是伪命中，所以只断言「命中集合」的
  用例天然看不见它——此前删掉这道门整包照旧绿）。
  ⚠ 这四道门**不等于** Go 侧的判据：SQL 是**逐条 spec** 求值（只兜形状与类型），
  `domain.ParseLabels` 是**整块** fail-closed（任一键未知/任一 value 非法/超 8 条 ⇒ 整份
  声明读不出来）。因此在「顶层 object、但含未知事实键/非法 value/超 8 条」这类脏值上
  **两面会分叉**：states 面 `labels={}` + `labels_corrupt`（`Match` 一个都不产），
  conditions 面仍按门内的 spec 产出 label。**不要**为此改判据（SQL 表达不了封闭词表，
  硬塞进去就是第二套判据）：A7 的等价性只对**可解析**的声明成立。**`label=` 过滤面
  同样如此**——顶层 object 但含未知事实键的行会被 `label=probe.quality=degraded` 命中
  （未知键不参与三个 `?` 检查 ⇒ 那道 spec 在 SQL 侧成立），而该行的 `labels` 投影是
  `{}`（`ParseLabels` 整块拒绝）。判据**不改**。
  不得改用「只有计数、没有 fresh 判据」的 states 过滤做 conditions 面：规则停用/编辑
  （revision+1）后投影删行而过滤仍命中旧格，`probed_at IS NULL` 的 0008 遗留格同理
  ⇒ labels 与 items 永久错位。账号级聚合（`AccountConditionLabels`）取**最小 `rule_id`**
  的声明（`ORDER BY … f.rule_id` + 先到者占位，spec §11 U2 的确定性 tie-break）。
  门禁：`TestLabelsSQLMatchesDomain`（SQL 两个行源 vs Go `Match` 逐行对撞）、
  `TestConditionsLabelsAggregate`（聚合三条语义）、`TestProbeStateLabelFilter`（列表语义）、
  `TestProbeThresholdColumnRefsAbsent`（残留引用归零）、
  `TestProbeRuleLabelsCorruptRow`（脏值可达 → `LabelsCorrupt`）。
- **规则删除门面是纯委托**：`Repository.DeleteProbeRule` 只返回「删规则 + 同一条语句
  取回删除前的历史命中集」（`ProbeRuleRepo.DeleteProbeRuleWithHistory`），**不**刷新
  条件投影。刷新是派生数据的 best-effort 后续（失败不影响已提交的删除、脱离请求
  取消、计入 service 九计数），三条纪律只有 service 的 `refreshProbeConditions`
  一处实现——在数据层再放一份，删除驱动的刷新就会三条全丢。
- 加新迁移建的对象**不改 PARENT 表**；`0008_probe_observer` 只 ADD COLUMN / CREATE TABLE
  （`0010_probe_rule_threshold`、`0012_probe_rule_labels` 同理；`0011_probe_legacy_contract`
  与 0013 的阈值列收缩是**收缩**，只在 `-allow-contract` 下执行）。0012 加的
  `probe_rules.labels` 与 0013 删掉的规则级阈值列**都不登记** `postBaselineUpFiles`：
  那会把它们拉进 baseline 裁列语义，而 `probe_rules` 不是 baseline 表。
- **`usage_logs` 缓存写 1h 两列（spec `2026-12-01-cache-ttl-billing`）**：列由
  `0015_usage_log_cache_ttl` 迁移 + `partition.go` 的两条 bootstrap-only 幂等 ALTER
  （`EnsureUsageLogPartitioned`，与 0003/err_logs 同一判例）提供；`usageLogColumnDefs` /
  `usageLogCopyColumns`（35 列）/ `0001_baseline` 是**冻结 0001 形状**，两列不得加入
  （`TestUsageLogColumnDefsStopAtBaseline` / `TestUsageLogCopyColumnsFrozen` 钉住）。
  写面 `buildUsageLogCreate` 增 `SetCacheCreation1hTokens`（恒落，ent 字段名字母序在
  `cache_creation_tokens` **之前**）+ `SetNillablePriceCacheCreation1hMillis`（nil→不落列
  = NULL）；读面 `QueryUsages` 显式映射两字段（漏映射 = API/前端恒 0/NULL 且无编译错）。
  `PostBaselineColumns` 只登记 `price_entries.cache_write_1h_per_m`（迁移 `0014_price_cache_ttl`），
  **不**登记 usage_logs 两列。pgxmock 的 INSERT 位置参数按 ent 字母序
  （`price_cache_creation_1h_millis` 在 `price_cache_creation_millis` 之前），由
  `repository_test.go` fail-loud 正锚。
- **`usage_logs` 付款主体两列（spec `2026-12-12-org-shared-balance` §4.3，K2）**：
  `payer_kind varchar(8) NULL` / `payer_id bigint NULL`，可空**成对**（NULL=个人付款，
  `'org'`+组织 id=组织付款），值域/成对性由 `0017_usage_log_payer` 的一条合并
  **NOT VALID** CHECK 承载（VALIDATE 属 0018）。列由迁移 + `usageLogPayerDDLs`
  （bootstrap-only 幂等 ALTER，紧跟 0015 组之后执行）提供；冻结的
  `usageLogColumnDefs` / `usageLogCopyColumns` 一个字不动。写面
  `buildUsageLogCreate` 用 `SetNillablePayerKind/PayerID` 显式声明这两列（nil ⇒ ent
  不落该列 = DB NULL；值只来自出生定态盖章 `proxy.logWithCtx`，P2 恒 nil）；**结算侧
  永不重写**（K2）。ent 实体的 SELECT 展开全部 schema 列 ⇒ 这两列也是抬 `RequiredVersion`
  到 17 的原因。列集锚：`internal/db/migrate` 的
  `TestUsageLogEntColumnsCoveredByMigrations`（`usageLogAddColumnsMigrations={15,17}`
  并集双向）与 `TestUsageLogBootstrapAltersMatchMigrations`（逐版本分组）。
- **组织资金面（0018，P3）**：`org_wallets`/`org_balance_logs` 与成员四列是 **raw SQL
  面**（无 ent 实体），持久面在 `org_funds_repo.go`（同一个 `*OrgRepo` 载体）：装载器
  `LoadOrgFunds` 必须 `org_members LEFT JOIN org_wallets` + `COALESCE`（内连接会把
  disabled/无钱包成员整行滤掉 ⇒ 组织拒付静默变成扣个人钱），`LoadOrgWallets` 是
  「任何组织记录」的见证与 SetOrg 定向刷新源。资金写原语（credit/debit/write_off/
  成员额度/reset）**只在 TxStore 面**：仓储不自开事务，锁序按 **K7′ 全序**
  `org_wallets → organizations(FOR KEY SHARE) → org_members → users`（P3 真库裁决，
  `users` 永远最后）。两种事务形态（service 层 `orgFundWalletTx` /
  `orgFundPolicyTx`）：动钱包的（credit/debit/write_off）**首锁钱包行**、organizations
  只靠流水外键在语句末尾取 KEY SHARE；动成员/审计行的（budget reset / 成员额度）
  **首语句 `LockOrganization`**，否则 `org_members → organizations` 与 P1 替换写
  （`organizations → org_members`）确定性 ABBA（真库 40P01）。**禁止**钱包事务先锁
  organizations（那是 credit × settle 的 ABBA 形态）。`org_balance_logs.amount` 一律非负
  绝对值、方向由 `kind` 编码（词表在 `domain.OrgBalanceKind*`，DB 只有形状 CHECK ⇒
  别处写字面量等于拼错没人拦）。**组织结算车道**（`SettleOrgBatch`）四条不可改的实测
  约束：`covered` 的 FROM 必须 `wallet_totals t JOIN wallet_pre p ON p.org_id = t.oid`
  （漏 JOIN = 42P01）、`wallet_pre` 必须 `FOR UPDATE`（不加锁并发 credit 造假阳
  `settle_arrears`）、shortfall 用 `GREATEST(t.delta - p.old_balance, 0)`（RETURNING
  的 balance 是更新后值）、`org_lock_anchor AS MATERIALIZED … FOR KEY SHARE` 必须存在且被
  `budgeted` 依赖（把 organizations 的锁提前到 members 之前 = settle × replace 无环的
  唯一落地形态）。幽灵（钱包行缺失）只标记+计数+WARN，绝不回落成员个人。
  `writeOrgWallet` 用 `RETURNING updated_at` 回填**本次写入后**的时间（admin wallet mutation
  响应的 `updated_at` 是 required 契约字段；exec 不 RETURNING 会让 credit 回旧值、debit 回零值）。
  `CheckOrgRollbackPrecondition` 是 0018 down 的**可执行**前置（active 组织数 + 未结算 org 行数都必须 0；
  只读，回滚 runbook 调用），不再是 down.sql 里的一句散文。
- **结算车道按 payer 正面白名单取批**（K7）：`settleBalanceSQL` / `settleFefoSQL` 的
  batch 谓词都有 `payer_kind IS NULL`——用户两车道只结算个人付款行，组织付款行属 P3
  的独立 org 车道。**不要**改成 `IS DISTINCT FROM 'org'`：新 kind 出现时必须显式决定
  归属，宁滞留未结算也不错扣成员个人余额。`billableSQL` / 零价扫（`FetchUnbilledBatch`
  + `MarkBilledBulk`，按 `cost<=0` 过滤）不动。标记守卫 `requireAllMarked(batch, marked)`
  是两车道**共用唯一实现**（`errConcurrentMark`），P3 的 org 车道复用同一守卫。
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

- **组织 owner 面（0019，P4）**：`org_invites` / `org_audit_log` 是 raw SQL 面（无 ent
  实体），持久面在 `org_invites_repo.go`（邀请 + 审计写点）与 `org_owner_repo.go`
  （组织摘要/roster/成员软删/成员本人面/授权快照装载/转账）。三条结构约束：
  **按 token accept**（`token_hash` 唯一索引；明文 token 只在邮件里，service 生成
  `sha256` 后落库——`org_invites` **不存 role 列**，邀请恒为 member）；部分唯一
  `(org_id, email_normalized) WHERE status='pending'` 让 resend 复用同一行、并发重复
  邀请撞 23505 ⇒ 409；`org_audit_log.action` 是形状 CHECK（词表在
  `domain.OrgAuditAction*`），`(org_id, request_key)` 部分唯一承载转账幂等。
  **转账锁序（K7′ 权威序）**：`TransferOrgFunds` 的前两条语句就是
  `org_wallets(FOR UPDATE) → organizations(FOR KEY SHARE)`（之后才 `org_members →
  users`）；**不预锁 organizations**（钱包类事务先锁组织行会与结算车道反向成环）。
  `LockOrgOwner` 是写命令的事务内二次校验（非 owner = ErrNotFound ⇒ 404）；
  `RemoveOrgMember` 软删 + 审计、`AcceptOrgInviteMembership` removed 行原地再激活。
  `balance_logs` 的 `org_transfer` 分录仍经 ent 构建器（`OrgRepo.client`，同一事务
  client）：列是 `character varying`，ent 侧枚举值必须与 `domain.BalanceLogSource`
  词表逐字一致。
