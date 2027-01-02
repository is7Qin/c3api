# internal/repository — 持久化门面

## 职责

- 所有 SQL/PG 访问的唯一入口；service/proxy 只拿 Repository 或窄接口。
- 账号身份组查重：`FindAccountExtByCodexKey(..., credType)` 按 `credential.IdentityGroup`
  限定作用域，codex-oauth/codex-pat/siwc 同组、BPS 独立；越组即视为不存在。
- 版本化 schema 变更只走 `internal/db/migrate`；运行时的幂等分区/价格 bootstrap DDL
  （`partition.go`、`price_bootstrap.go`）是本目录的既有例外，不 auto-migrate。

## 不变量

- `Repository` 的写方法必须在调用方事务/失效链路内；不得在探测/只读路径调用写方法。
- 事务归属：仓储写方法接收调用方事务（ent tx 或 `pgx.Tx`）；`txDriver` 只服务 ent
  分区路径，不要把「必须走 txDriver」推广到所有仓储。
- `account_exts` 的凭据类型与父模板必须**同上游面**（`credential.Type.SameUpstreamFace`，
  P6b 之前是「只需 BPS 位一致」）：模板是 Responses provider（codex/bps）时是硬约束
  （不一致的账号装载时跳过 + 计数 + ERROR 日志）；静态通道模板（api_key/custom/
  responses-special）下的 ext 行是遗留行，**读面**不断言、不改行为。
  `ext.CredentialType` 始终是列布局的权威（同面内 oauth/pat 取不同的凭据列）。
  BPS 行 `upstream_key` 恒为空。
- **「同上游面」是三条围栏共用的唯一判据**，不要再写位比较：`mapping.go` 的
  `assertExtCredentialType`（行 vs 模板）、`batch.go` 的 `UpdateAccountsBatch` 与
  service 的 `PatchAccount`（账号换模板）、`template_repo.go` 的 `UpdateTemplate`
  （模板改型）。三处问的是不同问题（行与模板是否共处 / 两个模板能否换 / 模板能否
  改型），但**答案同源**，所以只有一个消费形状。
  被它取代的两条位比较各有盲区：`IsBPS()==IsBPS()` 放行同通道跨面
  （`codex-oauth ↔ siwc`）与异通道跨面（`bps ↔ siwc`）；`LoginOnly()!=LoginOnly()`
  挡住前者却仍放行后者。新增凭据类型时只需在 `credential/typeCapsTable` 的 `face`
  列上给个归属，三条围栏自动正确——**不要**在任何一侧复写这条判断。
- 「同上游面」是**写面**判据；**读面**只在 `tplType.IsResponsesProvider()` 时才调用它
  （`projectExtIdentity`），所以静态模板下的遗留 codex/bps ext 行照旧读得出来。把这条
  守卫搬进助手 = 读面对遗留行重新开始断言，禁止。
- **`codex_identity` 的写入只有一个合并点**：`mergeIdentityForWrite(cur, next)`，四步
  **独立应用**（不是 else-if 链）：① BPS 合并 `bps` 子树；② SIWC 合并 `siwc` 子树
  （`next.SIWCProfile == nil` ⇒ 保留存量）；③ `next.CodexIdentity != nil` ⇒ 合并
  `installation_id`；④ 否则**仅当类型既非 BPS 也非 SIWC** 才删除 `installation_id`。
  第 ④ 步的 SIWC/BPS 豁免不是优化：重登时调用方可能传 nil `CodexIdentity`
  （登录材料在 `siwc` 子树里），而 `validateAccountExtTemplate` **不拦**空
  `installation_id`——少了豁免，一次重登就静默删掉安装位（域不变量）。落盘判据是
  **合并后的 envelope**（`identity != nil` 才 Set，否则 Clear），不是
  `next.CodexIdentity`；两个写入口（`UpsertAccountExt` / `AdminUpsertAccountExtCAS`）
  都把它交给 `upsertAccountExtRow`。`AdminReimportAccountExtCAS` 只更新既有匹配行，
  SIWC/BPS 同样按锁内信封合并 profile，其余类型不写信封。账号锁后比较 C 和原 `deleted_at`，
  换凭据与清软删同事务；C 只推进一次、K 按值、失效状态与 E 不动。门禁：`TestMergeIdentityForWriteSIWC*`。
- **`identityenv` 子树的投影是纯读**：`projectCodexIdentity` 把 `installation_id` 与
  `siwc` 子树一起投影到 `domain.AccountExt`（`SIWCProfile` 保留原始字节，结构校验留到
  `domain.CredentialFromExt`）。脏 `siwc` 值的表现是「登录材料缺失 ⇒ 凭据不完整」，
  与 BPS 的 fail-closed（profile 是唯一凭据来源，直接报错）不同——别把两者统一。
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
  `'org'`+组织 id=组织付款），值域/成对性由 `0018_usage_log_payer` 的一条合并
  **NOT VALID** CHECK 承载（VALIDATE 属 0019）。列由迁移 + `usageLogPayerDDLs`
  （bootstrap-only 幂等 ALTER，紧跟 0015 组之后执行）提供；冻结的
  `usageLogColumnDefs` / `usageLogCopyColumns` 一个字不动。写面
  `buildUsageLogCreate` 用 `SetNillablePayerKind/PayerID` 显式声明这两列（nil ⇒ ent
  不落该列 = DB NULL；值只来自出生定态盖章 `proxy.logWithCtx`，P2 恒 nil）；**结算侧
  永不重写**（K2）。ent 实体的 SELECT 展开全部 schema 列 ⇒ 这两列也是抬 `RequiredVersion`
  到 17 的原因。列集锚：`internal/db/migrate` 的
  `TestUsageLogEntColumnsCoveredByMigrations`（`usageLogAddColumnsMigrations={15,17}`
  并集双向）与 `TestUsageLogBootstrapAltersMatchMigrations`（逐版本分组）。
- **组织资金面（0019，P3）**：`org_wallets`/`org_balance_logs` 与成员四列是 **raw SQL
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
  0019 down 的前置检查唯一在 `internal/db/migrate/runner.go`（持锁事务内检查 active
  组织数和未结算 org 行数均为 0），仓储不另设回滚入口。
- **结算车道按 payer 正面白名单取批**（K7）：`settleBalanceSQL` / `settleFefoSQL` 的
  batch 谓词都有 `payer_kind IS NULL`——用户两车道只结算个人付款行，组织付款行属 P3
  的独立 org 车道。**不要**改成 `IS DISTINCT FROM 'org'`：新 kind 出现时必须显式决定
  归属，宁滞留未结算也不错扣成员个人余额。`billableSQL` / 零价扫（`FetchUnbilledBatch`
  + `MarkBilledBulk`，按 `cost<=0` 过滤）不动。标记守卫 `requireAllMarked(batch, marked)`
  是两车道**共用唯一实现**（`errConcurrentMark`），P3 的 org 车道复用同一守卫。
- **钱包装载与授信谓词**（spec `wallet-spendable-followups`）：「该 `user_id` 在
  `temp_balances` 有未过期正额授信」的谓词只有一处文本 = `temp_balance_sql.go` 的
  `activeGrantPredicate`（`amount > 0 AND (expires_at IS NULL OR expires_at > now())`，
  不带表别名）；四条消费 SQL 都拼它：`settleBalanceSQL` 的 `NOT IN`（1 处）、
  `settleFefoSQL` 的 `IN` + `temp_pool`（2 处）、`loadWalletsSQL` 的授信聚合（1 处，同
  文件 const；`UserRepo.LoadWallets` 函数体无 SQL 字面量）。**改它 = 同时改请求期可花与
  结算取批判据**。CI 结构性门 = `TestActiveGrantPredicateSingleSource`
  （`temp_balance_sql_internal_test.go`：运行期 1/2/1 计数 + AST 字面量集合里含谓词片段的
  恰好 1 条且等于 const；复用 `repoStringLiterals`）——**只钉单一来源，不钉计划**。
  **实测（`//go:build walletplan`，跑法
  `TEST_DATABASE_URL=<测试库> go test -tags walletplan ./internal/repository -run TestWalletPlanVerify -count=1 -v -timeout 40m`；
  `wallet_plan_verify_test.go`，每档 `pgtest.CloneEmpty` + `migrate.Up` + `NewWithoutMigrate`
  的隔离库——不用 `g0InternalDB`（ent 自动迁移没有 0022 索引）；结算两车道只
  `EXPLAIN (FORMAT JSON)`，绝不 `ANALYZE`）**：
  - **口径限定（空 `usage_logs`）**：脚本只造 `users` / `temp_balances` 夹具，**不插
    `usage_logs`** ⇒ 结算两车道的 `EXPLAIN` 是在空 `usage_logs` 下做的（`batch` 取批 CTE 估计
    1 行）⇒ 结算车道的数字**只验 `temp_balances` 子查询的访问路径，不代表满批取批成本**；
    取批访问路径已由 CI 门 `TestSettleLaneBatchPlanUsesUnbilledPartialIndex` 钉住（2.5 万行
    当日分区命中 `usagelog_unbilled_id` 部分索引、无 Seq Scan）。
  - **C-1**：`history_dominant`（20k 在用正额 + 1k 过期正额 + 300k `amount<=0`）两条车道都走
    `tempbalance_active_grant`（`Index Only Scan`，balance 侧 `rows=20484 cost=3460`；FEFO 侧
    `temp_pool`/`batch` 同为该索引），无 `Seq Scan on temp_balances`；`active_dominant`
    （20k 在用 + 500 过期 + 500 非正）balance 侧是 `Seq Scan on temp_balances`
    （`rows=20012 cost=542`）——总行数 ≈ 在用行数 ⇒ 全扫亦 ∝ 在用行，脚本只记录不断言。
    **索引收益的边界**：0022 的索引谓词**只有** `amount > 0` ⇒ **过期正额行也在索引里、不提供
    选择性**，选择性只来自 `amount <= 0` 的行 ⇒ 索引收益 ∝ `amount <= 0` 的占比
    （`active_dominant` 档的 Seq Scan 也 ∝ 在用行，**不是退化**）。
  - **A11**（`EXPLAIN (ANALYZE, BUFFERS)`，buffer = 全树节点合计；本次 `read=0` 全在缓存）：
    `loadWalletsSQL` 13.5ms / shared_hit=2239（`history_dominant`；`active_dominant` 13.2ms /
    1585）；结算只读镜像子查询（`SELECT user_id FROM temp_balances WHERE ` +
    `activeGrantPredicate`，**省略外层 `COALESCE(user_id,0) % $2 = $3` / `NOT IN` 上下文**）
    2.03ms / hit=393。无索引对照（`DROP INDEX tempbalance_active_grant` → 同条 EXPLAIN →
    立即按 0022 同定义重建）：balance 侧退化 `Seq Scan on temp_balances`
    （`rows=20484 cost=8292`）、`loadWalletsSQL` 27.6ms / hit=14085、镜像 10.4ms / hit=2675；
    FEFO 侧退回既有 `tempbalance_user_id_expires_at` 索引（不 Seq Scan）。
  - **C-5**（`loadWalletsSQL` vs 旧形态 `SELECT id, balance FROM users`，六档 ANALYZE 后）：
    1k users 0.98ms（×8.2，1k 授信）/ 13.7ms（×149，100k 授信，绝对量可忽略）；100k users
    19.7ms（×2.11）/ 61.9ms（×8.15）；1M users 160.2ms（×2.20）/ 201.3ms（×2.72）——全部在
    刷新预算内（100k 档 <200ms、1M 档 <2s）⇒ **按设计关闭 C-5，不降级**（不拆授信分量降频
    刷新，仍单 SQL / 单发布者 / 单视图 / 一个指针）。
- **孤儿授信回收**（spec `temp-grant-reclaim` 切片 C；设计 §7.4）：`temp_reclaim.go` 的
  `reclaimExpiredTempBalancesSQL` 是回收语句的**唯一文本**（`WITH gone AS (SELECT t.id FROM
  temp_balances t WHERE t.amount > 0 AND t.expires_at IS NOT NULL AND t.expires_at < now()
  ORDER BY t.expires_at LIMIT $1 FOR UPDATE SKIP LOCKED) UPDATE temp_balances t SET amount = 0
  FROM gone WHERE t.id = gone.id`）；单参数 `$1` = 批上限（调用常量 5000）；方法
  `(*Repository).ReclaimExpiredTempBalances(ctx, batchLimit)`（`batchLimit <= 0` 直接报错、
  不静默默认；错误只包 `reclaim expired temp balances: %w`，**不含 SQL/表名/参数**；返回
  `RowsAffected()`）。**不进 `billing_settle*.go`**（结算 SQL 冻结）；worker/测试/脚本不得
  复制这段 SQL（`billing.TempReclaimWorker` 经窄端口 `TempBalanceReclaimer` 调它）。
  它只置 `amount = 0`：**不删行、不碰 `amount <= 0`、不碰 `expires_at IS NULL`、不碰未过期
  行**。与 `activeGrantPredicate` 是**互补关系**（不是第二份判据）：可花/结算取
  `expires_at IS NULL OR expires_at > now()`，回收取 `expires_at IS NOT NULL AND
  expires_at < now()`；边界 `expires_at == now()` 两边都不含（下一 tick 才回收）。**别宣称
  「回收与 FEFO 行集天然不相交」**——两条语句各用自己的事务 `now()`，诚实并发口径见
  `internal/billing/AGENTS.md` 的「孤儿授信回收」节。
  - **未收口周期排除（已落地）**：0023 建出 `subscription_cycles` 之后，该 const 的 CTE
    WHERE 含 `AND NOT EXISTS (SELECT 1 FROM subscription_cycles c WHERE
    c.grant_temp_balance_id = t.id AND c.settled_at IS NULL)`（**同一行字面**——前瞻门按字面
    子串断言，换行/多空格会红）。语义：一个未收口周期（`settled_at IS NULL`）通过
    `grant_temp_balance_id` 认领的授信行**不由回收器零化**——`closeCycle`（D2）要读剩余额写
    `unused_amount` 报表快照，抢跑会让快照恒 0（设计 §7.4 / F5）。`closeCycle` 与
    `unused_amount` 本身仍在切片 D2；本切片只补排除（行为在 D2 写入 cycle 行之前是 no-op）。
    `subscription_cycles` 的存在性由 `RequiredVersion=23` 保证（head<23 的库走启动门
    ModeReadonly），所以本 SQL 引用它是安全的（与 D2 的 raw SQL 面同一条水位保证）。
    前瞻门 `TestPGReclaimSQLExcludesOpenCyclesOnceCyclesTableExists`
    （`temp_reclaim_pg_test.go`）：表不存在 ⇒ `t.Skip` 带理由；存在 ⇒ 按**最终 SQL 值**断言
    含 `NOT EXISTS` / `subscription_cycles` / `settled_at IS NULL`（把排除拆 const 拼接也不
    误红）。门**必须**用已跑内嵌迁移的库（`pgtest.CloneEmpty` + `migrate.Up`，
    `newReclaimMigratedDB`）——未迁移空库 `to_regclass` 恒 NULL 会让门永不生效。**0023 落地
    后本门已转 PASS（不再 skip）**。
  - **行为门**（同文件；内部测试包要读 const 值 ⇒ 不能用 `pgtest.Clone`，照 `openWalletPlanDB`
    走 `CloneEmpty`+`migrate.Up`）：`TestPGReclaimExpiredTempBalances`（过期正额 → `amount=0`
    且 `COUNT(*)` 不变；未过期/永久/过期负额/零额**逐列原样**；返回行数 = 置零行数；二次调用
    返回 0；`batchLimit=2` 分批 2/2/1/0 清完）；`TestPGReclaimErrorsDoNotLeakSQL`
    （`batchLimit <= 0` 与驱动错误都只包前缀、不透出 SQL）；
    `TestPGReclaimSkipsOpenCycles`（**未收口周期排除的行为证据**：A 被 `settled_at IS NULL`
    的 cycle 认领 ⇒ 第一阶段不回收、幂等重跑仍返回 0；B 无 cycle ⇒ 回收；C 被已收口 cycle
    认领 ⇒ 回收；`RowsAffected` 只计被回收行；把 A 的周期 `UPDATE … SET settled_at = now(),
    close_reason = 'expire'`（**必须成对写**，`subscription_cycles_settled_check` 要求）之后再
    回收 ⇒ A 被置 0。夹具是 raw SQL 造 0023 四表，三条坑：一人一活跃订阅要用两个 user、
    同订阅第二条 cycle 要换 `cycle_index`、`order_id` 留 NULL）。
  - **计划实测**（`-tags walletplan` 的 `TestWalletPlanVerify/reclaim`，`wallet_plan_verify_test.go`；
    夹具 20,000 在用正额 + 300,000 `amount<=0` + 20,000 过期正额 + 50 永久，`ANALYZE` 后；
    PG 18.7 本机实测；**这是唯一会真的执行 UPDATE 的段**）。
    **⚠ 未收口周期排除（0023 + 本切片）落地后计划多了一个 Anti 连接节点**：`subscription_cycles`
    为空/未 ANALYZE 时是 `Nested Loop (Anti)`，内侧 `Materialize → Seq Scan on
    subscription_cycles`（行数估计 1）；有真实 cycle 行（spec 的 A/B 档：20k cycles / 10k 未收口）
    时退化为 `Hash Join (Right Anti)`。**索引腿的计划行数不变**（同库 A/B 实测
    40,500 → 40,500）——排除只加了一个空表的检索引擎节点，不改位图腿的选择性。本节的数字是
    **排除落地后的一次复测**（下面括号里同时给出排除前的 4 次运行区间，两者互相覆盖）：
    - **有索引 `EXPLAIN (FORMAT JSON)`**（`$1=5000`）：`ModifyTable → Limit → LockRows → Sort →
      Bitmap Heap Scan on temp_balances（Filter: expires_at IS NOT NULL AND expires_at < now()）
      → Bitmap Index Scan on tempbalance_active_grant`，堆节点下再挂一个 **Anti 连接**（内侧
      `Seq Scan on subscription_cycles`，空表时是 `Materialize` 包着的 `Nested Loop (Anti)`）；
      **无 `Seq Scan on temp_balances`**。位图索引腿 `Plan Rows` 39,854（排除落地后 1 次运行；
      排除前 4 次区间 39,786–40,761；≈ `amount > 0` 基线 40,050；断言 ≤1.5× 且 <0.25× 总行
      340,050）——父 `Bitmap Heap Scan` 的 `Plan Rows` 是过滤后的 2,296（排除前区间
      2,295–2,453），**不是**这个数。
    - **执行一次**（`EXPLAIN (ANALYZE, BUFFERS, FORMAT JSON)`）：排除落地后实测 28.94 ms
      （`execution_ms` 口径的**复现边界**：28.94 ms 是**空载**值；并发负载下同一腿可到数百
      ms 至 ~2 s（31.67 ms 与 1,984.86 ms 都有实测）⇒ **时间不作阈值**）/
      shared_hit=145,450（**逐位可复现**：这条索引腿的 buffer 数逐位一致）/ shared_read=0 /
      `Rows Removed by Filter`=20,050 / Sort `quicksort`
      `Memory` 1,550 KB（排除前 4 次：28.2–33.0 ms、shared_hit=144,818 恒定——**多出的
      ~630 buffers 就是那个 Anti 节点的空表 Seq Scan**，行过滤与排序面不变）。**`EXPLAIN (ANALYZE)` 不返回 affected /
      `UPDATE n` 标签**（无 RETURNING 时 Update 节点 rows=0.00）⇒ 事后 `SELECT count(*)`
      断言：`amount=0` 且过期的行恰 5,000、过期仍正额恰 15,000、在用/永久/非正三类**整行
      md5 指纹原样**、过期行除 amount 外各列指纹原样、`COUNT(*)` 不变。
    - **重置夹具**（两次 ANALYZE 执行之间必须重置，否则第二批只有 15k 过期正额、buffer 不可
      比）：`UPDATE temp_balances SET amount = 500 WHERE amount = 0 AND expires_at IS NOT NULL
      AND expires_at < now() - interval '30 minutes'`（断言 `RowsAffected == 5000`）+ `ANALYZE`。
      前提：`amount <= 0` 的 300k 夹具行必须**未过期**（`now()+24h`）或 NULL——单独造「零额
      且已过期」行会被这句重置改回 500，破坏「非目标行逐列原样」断言。
    - **无索引对照**（`DROP INDEX` → 同条 `EXPLAIN (FORMAT JSON)` 只断言不含
      `tempbalance_active_grant` → 再 `EXPLAIN (ANALYZE, BUFFERS)` 执行一次并同样事后断言 →
      立即按 0022 DDL 重建并核 `indexdef`）：计划回落 `Bitmap Index Scan on
      tempbalance_user_id_expires_at`（`Index Cond: expires_at IS NOT NULL AND expires_at <
      now()` 落在 `(user_id, expires_at)` 第二列，PG 18 skip scan），**不是 Seq Scan**；位图
      索引腿 `Plan Rows` 19,807（排除落地后 1 次运行；排除前 4 次区间 19,694–20,318）、堆
      `Filter: amount > 0`、`Rows Removed by Filter`=0；执行 30.91 ms /
      shared_hit=148,046（**单次观测，区间 148,046–187,674**：并发负载下同一腿实测到
      187,674，只作量级参考、不作阈值）/ shared_read=0（排除前 4 次：29.6–44.0 ms / 147,180）；
      事后同样 5,000 置 0 / 15,000 正额。**不对 buffers 做严格数值断言**（受缓存状态影响）
      ——判别靠「索引名 == tempbalance_active_grant」+「索引腿 Plan Rows ∝ amount>0」。
    - **两条解读提示**：① **Sort 是全量排序不是 top-N**（`Limit → LockRows → Sort`：行锁之后
      才截断，20k 行必须全排，1,550 KB；每次批量成本 O(过期正额积压)；没有 `expires_at` 首列
      索引，这是现状不是失败）；② 无索引对照的 `tempbalance_user_id_expires_at` 腿走 skip
      scan，其节点行数覆盖**所有过期行**（不看 amount 符号，堆再 `Filter: amount > 0`），
      **不是**过期正额数——别拿它当「回收目标行数」读。
- **组资格（`KeyMeta.GroupEntitled`）+ 并发下限（`KeyMeta.UserMaxConc`）在
  `KeyRepo.LoadKeys` 装载期折叠，输入由本方法自装**（spec bucket：group-entitlement
  → subscription-entitlement E1）：每次 `LoadKeys` 恰跑**三条批量查询**（不在 key
  分块循环内——不随 key 数增长，不是 N+1；**key 集为空 ⇒ 早返回空 map，三条都不跑**，
  见 `TestPGLoadKeysSubscriptionQueryFailure`）：
  1. 直接授予全量 `(user_id, group_id)`（`loadDirectGrantPairsSQL`）；
  2. 组织授予全量折叠（`loadOrgGrantPairsSQL`，active 成员 × 组织授予）；
  3. 订阅授予候选行（`loadSubscriptionEntitlementRowsSQL`，`WHERE status IN
     ('pending','active','grace')`、无 DISTINCT——每用户 ≤1 行由
     `subscriptions_one_active_user` 保证）。
  任一失败 → 返回 error，第三条的前缀是 `load keys (subscription entitlement)`
  （fail-safe：`Auth.Reload` 保留旧快照）。判据一句话：组存在且未软删 &&
  （`visibility=public` || 直接授予命中 || active 组织授予命中 || 订阅授予命中）；
  **组软删 ⇒ false（即使已授予或已订阅）**。
  - **订阅授予是装载期派生，不在 SQL 里派生**：候选行的 `status` 只是"仍占用一人一
    活跃名额"的粗筛，真值由 Go 侧 `domain.EffectiveSubscriptionStatus` 逐行派生一次
    （`now` 每次 `LoadKeys` 取一次），再由 `domain.SubscriptionGrantsEntitlement` 判
    授予面（`active`/`grace` 才折叠；**判据只有 domain 那一份**，本文件/service 都
    不得复写 `st == active || st == grace`）。`pending`（待支付 / 排期未到）、
    `expired`、`canceled` 一律不授予，**`floor` 同样受该状态门控**（不授予就不抬
    并发）。存储 `status` 滞后于真值（唯一落库写点是 sweep 的 `recomputeStatusTx`）
    是这条设计的前提：E1 不写 `status`，装载期自己降权。
  - **`UserMaxConc` 语义 max、0 = ∞**：`userMax != 0` 才与 `floors[user_id]` 取
    `max`；`users.max_concurrency == 0`（不限）保持 0——**不是** `max(0, floor)`。
  - 结构断言：`TestLoadKeysSubscriptionQueryCallSite`（源码 AST）钉住 `LoadKeys` 里
    恰 3 处批量查询调用（2 × `loadGroupPairs` + 1 × `loadSubscriptionEntitlementRows`）
    且全部早于 key 分块循环。
  - **性能口径（lead 裁决 2026-12，E1 评审 A/B 后）**：判据是**绝对预算**——
    `TestPGLoadKeysSubscriptionCost` 用与既有 `TestPGLoadKeysGroupEntitledCost` 同体量
    夹具 + 1,000 订阅行，只断言**同夹具**的 `t1 - t0 < 50ms`（1,000 订阅行 vs 0 订阅行，
    不与他用例的基线相减）；同用例另钉一条基线自检 `t0 < 100ms`——基线自己异常时红在
    基线那一条，不让 `t1 - t0` 被静默压小。
    **相对口径已实测越线**：该差的**分母是 0 订阅基线的全程时长**，实测
    **124%–301%**（**相对 0 订阅基线 ≥124%，本机复测约 301%**；> spec §11
    的 10% 读法），lead 裁定**接受**——绝对成本 < 50ms、`LoadKeys` 只在 60s
    `auth_sync`/失效 Reload 路径上跑，不是请求热路径。
    **E1b 触发条件**（满足任一就开扫描优化切片）：`LoadKeys` 单次 > 500ms，或生产订阅
    规模下第三条查询成为主导成本。改造方向（已测量，未实施）：第三条查询是**全表扫**
    （`WHERE status IN (...)` 无 key 属主过滤），且 `timestamptz` 三列经 database/sql
    （ent `Rows`）扫描比经 pgx 原生慢约 4×（1,000 行约 9ms vs 0.5ms）——可换 pgx 原生
    扫描或按 key 属主过滤，属新 slice。
  - **组织授予活性谓词单一来源**：`orgGrantActivePredicate`（`group_entitlement_sql.go`）
    被单用户读面 `listOrgGrantsForUserSQL`（`OrgRepo.ListOrgGrantsForUser`）与全量折叠
    `loadOrgGrantPairsSQL` 共用——改谓词只改 const。门禁：
    `TestOrgGrantPredicateSingleSource`（运行期 Count + 源码 AST 两层；改回内联字面量必红）。
  - **发布前置只读审计**：`privateGroupUngrantedAuditSQL`（同一文件，仓库里该 SQL 的
    **唯一文本**——本文件不抄全文）列出「绑定非 public 组、且既无直接授予也无 active 组织
    授予」的 active key（输出 key/user/group id 与名称，按 `user_id, id` 排序）。用途 =
    升级前查存量（未授予私有组 key 在新版本请求期 403，**不回填**）；结果非空 ⇒ 三种补救：
    补 `group_assignments`（直接授予）/ 把组改 `public` / 补 `org_group_assignments`
    （组织授予，需 active 成员 + active 组织）。用例 `TestPrivateGroupUngrantedAudit`
    （九类夹具逐列断言）。

- 分区父表（`partitionedCreateDDL`）的新增必须同步 `catalog.PartitionParents` 与
  `partPartitionedParents.since`（建父表的版本）。启动时补齐全部；迁移 CLI 只补齐实际水位应有的父表。
- **价格种子只 INSERT + `ON CONFLICT (model) DO NOTHING`**（`EnsureCodexSearchSeed`、
  `EnsureToolCallPriceSeeds`）：保留键（`codex-search` / `web_search` / `file_search` /
  `web_fetch`）被既有行占用时**一律不覆盖**，读回报警字符串（组合根只 WARN 不 fatal）。
  三类工具种子恒为 `mode=call` + `source=manual` + `price_per_call` 非 NULL（含 0 价
  `web_fetch`）——"0 价"与"无价(nil)"是两种语义，不许用 NULL 表达免费。litellm 同步守卫
  `WHERE source != 'manual'` 保护这些行不被整批覆盖；模板库（`testsupport/pgtest`）与
  `cmd/server` 启动都会调用，**两处必须同时存在**，否则新库与既有库的价格面分叉。

## 最近变更

- 2026-12（`credential-rotation-propagation`，spec §N3）：
  - **轮转回写只有一个入口**：`AccountExtRepo.WriteOAuthRotationCAS(ctx,
    domain.RotationWrite)`（K + **旧 AT** 双围栏，`COALESCE(codex_oauth_token,'')`
    与调度器 `derefString` 的 nil→"" 投影逐字对齐；0 行**窄读** `readRotationState`
    ——**只取 `identity_revision`**、**不 JOIN templates**（AT/RT 在分类上没有读者：
    CAS 已用旧 AT 作谓词，回读再取令牌只会变成第二个真相来源）——区分身份陈旧/凭据
    陈旧）。结构性收口时删掉了**不带旧 AT
    谓词**的历史变体、以及 `Repository` 与 `service.AccountExtStore` 上的门面转发——
    轮转写面不再有第二条更宽的门可走；`write_surface_gate_test.go` 的 `AccountExtRepo`
    方法面只登记这一个名字，`TestWritePATKeyRemoved` 的"必须保持删除"名单钉住那条旧
    签名不复活。私有实现层也一并删除：CAS 方法自身就是唯一实现。
  - **0 行分类不依赖模板行**（spec §D6）：`GetOwnedAccountCredential` 为投影凭据类型
    必须 `LEFT JOIN templates`，模板行缺失时它会报错——把它放在 0 行分支上就把一次
    **陈旧轮转**翻译成 DB 故障（SDK panic → 重试 → 判死摘账号）。故 CAS 的回读面是
    窄读（只取 K），N4 的采纳读面（`ReadPersistedCredential`）另走宽读，
    两条读面刻意分开。**窄读语句的字面量必须留在 `readRotationState` 函数体内**：
    `pg_scope_fence_test.go` 的 rawSQL 站点判据只扫 FuncDecl 体内的字符串字面量，语句
    外提成包级 const 会让作用域谓词脱离门禁见证面（删谓词也不红）。门禁：
    `TestWriteOAuthRotationCASWithoutTemplateRow`（真 PG，关掉 RI 触发器构造模板行
    缺失）+ `TestScopeFence*`（站点 `ext_codex_repo.readRotationState/sql` 已登记：
    admin/owner/foreign/nonexistent 四行经导出面 `WriteOAuthRotationCAS` 驱动，越域/
    不存在 ⇒ `ErrNotFound` 而非任何一枚陈旧哨兵）。
  - **新哨兵 `storeerr.ErrStaleCredential`**（`%w: stale oauth credential`，`ErrConflict`
    派生）+ 本包同值别名 `repository.ErrStaleCredential`（登记在
    `storeerr_alias_gate_test.go` 的名字表、canonical 形状表与文案/`errors.Is` 链）。
    与 `ErrStaleIdentityRevision` **不合并**：一个是"身份被管理面替换"，一个是"同身份
    下凭据被别的实例换代"，行为一致但运维语义不同。
  - **探针注释改真**（`group_repo.go` 的 `compileStalenessSQL`）：SDK 自刷新不推进 C/K，
    `account_exts` 无时间列 ⇒ 探针元组**看不见轮转**；凭据收敛只走 NOTIFY（写者
    `Change{Groups}`，接收端组重载），丢通知由监听器重连 FullRefresh 兜底，**不是**这个
    探针。不要再声称"每次 ext 写都 co-bump 父行 lifecycle_revision"。
  - 门禁：`TestWriteOAuthRotationCAS` / `TestWriteOAuthRotationCASLegacyNullAT` /
    `TestWriteOAuthRotationCASMissingRow` / `TestWriteOAuthRotationCASWithoutTemplateRow`
    （真 PG）、`TestRepositoryAliasesStoreerrSentinels`、
    `TestStoreerrHoldsCanonicalSentinels`、`TestWritePATKeyRemoved`。
- 2026-12（`subscription-contract` 0024，spec §1.1 + 复核轮 F1/L1/L6/L8）：
  `CancelAbandonedPurchasePendings` 改数据修改 CTE（判定 + 取消订阅行 + **关掉那张过期单**
  + **关掉挂在终态订阅上/无订阅的孤儿未决单**）；`ClosePendingSubscriptionOrders` 支持
  `-1` 全槽哨兵（接口注释写明语义，service 侧 fake 同步镜像），终止路径（吊销/到期/折算
  不足）全部改用全槽；`orders` 两条部分唯一与一条部分索引落地；23505 与 23503 的区分
  由 `IsUniqueViolation` 提供（`subscriptionWriteErr` 归一化时保留原始错误链，且 409
  文案只带 curated detail——`conflictError` 的 `Unwrap() []error` 把 PG 主消息/约束名
  留在链上而不进响应体，复核轮 B2）。
  见上文「订阅制」与「sweep 候选集与指标」两节。
- 2026-12（`subscription-sweep` E2，整支评审 L1/L2）：新增
  `ClosePendingSubscriptionOrders`（进 `SubscriptionTxStore`，见上文 sweep 节）——
  `sweep` 的终止收口把该订阅的未决续费单置 `closed`（0024 起**全槽**；条件迁移、
  不写 `fail_reason`、`closed` 是终态）。锁序残留一节补上这条 UPDATE 与
  `MarkOrderPaidNoCode` 同属 S→O 逆序（已由 `withSubscriptionWriteRetry` 兜住）。
- 2026-12（`subscription-entitlement` E1）：`KeyRepo.LoadKeys` 的组资格折叠加**第三条**
  批量查询 `loadSubscriptionEntitlementRowsSQL`（`group_entitlement_sql.go`）+ 装载期
  状态派生（`domain.EffectiveSubscriptionStatus`）+ 授予面判定
  （`domain.SubscriptionGrantsEntitlement`，2026-12 E1 复评后抽取的单一判据），并折叠
  订阅授予的 `group_id` 与 `concurrency_floor`（floor 受状态门控；`UserMaxConc` 语义
  max、0=∞）。性能按**绝对预算**裁定（同夹具 < 50ms），相对 0 订阅基线 124%–301%
  由 lead 接受、扫描优化归 E1b（见上文「性能口径」）。
  新增 `pg_subscription_entitlement_test.go`：`TestPGLoadKeysSubscriptionGrant`（E1-1
  八格：active/purchase-pending/admin-pending/grace/expired/canceled/active+canceled_at/
  组软删）、`TestPGLoadKeysSubscriptionFloor`（E1-2 七格 + 多 key 一致）、
  `TestPGLoadKeysSubscriptionQueryFailure`（E1-3：表改名后空 key 集仍 NoError、有 key
  时 `load keys (subscription entitlement)`）、`TestPGLoadKeysSubscriptionCombination`
  （E1-6）、`TestPGLoadKeysSubscriptionCost`（§11 成本实测）、
  `TestLoadKeysSubscriptionQueryCallSite`（三处查询的结构断言）。

- 2026-12（`temp-grant-reclaim` 切片 C）：新增 `temp_reclaim.go`（`reclaimExpiredTempBalancesSQL`
  唯一文本 + `ReclaimExpiredTempBalances`）与 `temp_reclaim_pg_test.go`（行为门 + 错误面门 +
  切片 D 前瞻门，均用 `CloneEmpty`+`migrate.Up` 的已迁移库）；`wallet_plan_verify_test.go`
  新增 `TestWalletPlanVerify/reclaim` 段（`walletNode` 加 `Rows Removed by Filter` / Sort 三
  字段 / `Filter` / `Index Cond`，`seedWalletPlanGrants` 加 `permanent` 类别）。计划实测：
  有索引侧走 `tempbalance_active_grant`（索引腿 Plan Rows ≈40k ∝ amount>0、执行 28.2–33.0 ms /
  hit=144,818 / read=0 / Rows Removed by Filter=20,050），无索引侧回落
  `tempbalance_user_id_expires_at` skip scan（执行 29.6–44.0 ms / hit=147,180），两侧都不
  Seq Scan；数字与提示见上「孤儿授信回收」节。

- 2026-12（`group-entitlement`）：`KeyRepo.LoadKeys` 装载期折叠 `KeyMeta.GroupEntitled`
  （+ 两条批量查询：直接授予全量 + 组织授予全量折叠，各恰一次）；`OrgRepo.
  ListOrgGrantsForUser` 的 SQL 文本移到 `group_entitlement_sql.go` 的
  `listOrgGrantsForUserSQL` 并改用 `orgGrantActivePredicate`（语义/结果逐字等价）；
  新增 `privateGroupUngrantedAuditSQL` 只读审计 + `TestOrgGrantPredicateSingleSource` /
  `TestPrivateGroupUngrantedAudit` / `TestPGLoadKeysGroupEntitled*` /
  `TestPGLoadGroupPairs`（包内 `loadGroupPairs` 失败分支 + 组织折叠行数）。
  LoadKeys 实测：2,000 key + 500 直接授予 + 组织折叠 1,000 行（200 active 成员 × 5
  组织授予组）= 9.2–11.1ms（预算 500ms）。

- 2026-12（`codex-siwc-login` P6-F4）：`UpdateAccountsBatch` 的模板切换围栏从
  `IsBPS() != IsBPS()` 改为 `LoginOnly() != LoginOnly()`（BPS 与 SIWC 都是登录专属），
  错误文案点名登录专属类型；`mapping.go` 的「只比 BPS 位…唯一有行为意义的那一位」注释
  补上「这是行/模板一致性轴，不是模板切换轴」。谓词预算因这对成对调用消掉 2 处选择器
  而收缩（`batch.go` 6→4、`internal/repository` 28→26、全局 54→50）。
- 2026-12（`codex-siwc-login` P6b）：三处围栏统一收敛到 `credential.Type.SameUpstreamFace`
  ——`mapping.go` 的 `assertExtCredentialType`（行 vs 模板）、`batch.go` 的
  `UpdateAccountsBatch`、`template_repo.go` 的 `UpdateTemplate` 不再各自写位比较；
  错误文案统一带 `credential.FaceBoundaryHint`（「static-key / codex backend / BPS /
  SIWC platform」）。`ext_codex_repo.go` 的三处写入（`UpsertAccountExt` /
  `TryInsertAccountExt` / `AdminUpsertAccountExtCAS`）随之收紧：**无类型模板**（
  `credential_type` 为空串）现在会拒绝任何 ext 行——生产里 `validateTemplate` 把空串
  归一成 api_key，无类型模板只存在于本包的历史夹具，因此夹具改走新增的
  `seedPGTemplateOfType`（`pg_account_groups_test.go`），而不是给助手加豁免。
  谓词预算因消掉 3 处 `IsBPS()` 选择器再收缩（`mapping.go` 6→4、
  `template_repo.go` 4→3、`internal/repository` 26→23、全局 50→47）。G-B 注册表仍留 1
  行占位（`assertExtCredentialType` 已不再读 BPS 位，但删行会让活性锚点恒 false）。

## 验证

```bash
go test ./internal/repository -count=1
go test ./internal/repository -run 'TestPGBatch|TestBatch' -count=1
```

- **组织 owner 面（0020，P4）**：`org_invites` / `org_audit_log` 是 raw SQL 面（无 ent
  实体），持久面在 `org_invites_repo.go`（邀请 + `InsertOrgAudit` 唯一实现）与
  `org_owner_repo.go`（组织摘要/roster/成员软删/成员本人面/授权快照装载/转账）。
  **`org_audit_log` 写点共三处**：`org_invites_repo.go` 的 `InsertOrgAudit`（邀请 +
  `org_owner_repo.go` 的资金/成员动作都经它，含 `Action.Valid()` 形状校验）；
  `org_owner_repo.go` 的 `PatchOrganizationAudited` CTE 直写 INSERT（`org_patch`，
  原语自身执行 `if !action.Valid()`）；第三处是 `org_repo.go` 的
  `CreateOrganizationForOwner` CTE 直写 INSERT（`org_create` 编译期常量，不过
  `Valid()`——三处里唯一不过校验的，由 `domain.TestOrgAuditActionVocabularyShape`
  钉住形状）。
  三条结构约束：
  **邀请的定位与授权是两回事**（`token_hash` 唯一索引；明文 token 只在邮件里，service
  生成 `sha256` 后落库——`org_invites` **不存 role 列**，邀请恒为 member）：定位可以走
  `{token}`（邮件链接）或 `{id}`（本人面列表 → `GetOrgInviteRef` 只读 `(org_id,
  token_hash)`，**无锁、无授权判定**），授权判据只有一条——service 事务闭包内的
  `orgInviteRecipient`（登录邮箱折叠匹配，不符 404、大小写变体歧义 409）；部分唯一
  `(org_id, email_normalized) WHERE status='pending'` 让 resend 复用同一行、并发重复
  邀请撞 23505 ⇒ 409；`org_audit_log.action` 是形状 CHECK（词表在
  `domain.OrgAuditAction*`），`(org_id, request_key)` 部分唯一承载转账幂等。
  **转账锁序（K7′ 权威序）**：`TransferOrgFunds` 的前两条语句就是
  `org_wallets(FOR UPDATE) → organizations(FOR KEY SHARE)`（之后才 `org_members →
  users`）；**不预锁 organizations**（钱包类事务先锁组织行会与结算车道反向成环）。
  `LockOrgOwner` 复核 active owner（含转账重放；非 owner = ErrNotFound ⇒ 404）。
  `orgFundReplay` 在钱包锁内核对同一组织/键的动作、金额、可空 actor；转账还须同动作、
  同 actor 的审计证明规范化目标，不符或缺失 ⇒ ErrConflict（409）。重放复用已锁钱包。
  `RemoveOrgMember` 软删 + 审计、`AcceptOrgInviteMembership` removed 行原地再激活。
  **成员自退是独立原语 `LeaveOrgMember`**（spec org-member-selfservice S2）：首语句
  `LockOrganization` → `LockOrgMember` → `role='owner' ⇒ ErrConflict`（409，**不需要**
  `LockOrgOwner`——actor 就是目标行本人）→ `UPDATE status='removed'` → 审计
  `member_leave`（actor = target = 本人）。不复用 `RemoveOrgMember`：那个的 action 固定
  `member_remove` 且要求 owner 复核，两件事混用会让审计分不清「被移除」与「自己走的」。
  `ActiveOrgMembership(ctx, userID) → (orgID int64, role domain.OrgRole, ok bool, err error)` 是它的前置读（带 org_id；契约投影
  `GetMyOrgMembership` 按 K10 不含 org_id）。
  `balance_logs` 的 `org_transfer` 分录仍经 ent 构建器（`OrgRepo.client`，同一事务
  client）：列是 `character varying`，ent 侧枚举值必须与 `domain.BalanceLogSource`
  词表逐字一致。

- **组织管理面读写的两条新增形态（spec org-admin-completeness S1/S2/S3）**：
  - **自建组织 = 单条数据修改 CTE**（`org_repo.go` 的 `CreateOrganizationForOwner`）：
    一次往返原子完成 `organizations` + `org_wallets` + `org_members(role='owner',
    use_org_balance=true, fallback_personal=true)` + `org_audit_log('org_create')`；
    该审计 INSERT 是第三处写点（SQL 直写，不走 `InsertOrgAudit`；三处里只有它不过 `Valid()`）。
    **它是与管理面 `CreateOrganization` 并列的两个方法，不是就地扩展**：admin 那条
    「`created_by` 只做记录、不建成员行」，扩了会把 platform_admin 锁进
    `org_members_active_user`（第二次建组织 23505 ⇒ 管理面当场不可用）。两开关显式
    写 `true/true` 是**本单裁决**（列默认 `false/false` ⇒ 创建者会立刻走个人余额）。
    单语句 ⇒ 不新增 TxStore 原语、不进 K7′ 锁序族（无自有行锁；409 的唯一判据是
    部分唯一索引）。
  - **搜索/分页的单一事实源**：管理面列表的 WHERE 只由 `orgListWhere` 构造（组织名
    `ILIKE` **或** `EXISTS(org_members JOIN users … email ILIKE)` —— owner 也是成员行，
    一条 EXISTS 同时覆盖两者），`items` 与 `total` 共用同一片段与同一参数切片（手抄
    两份 WHERE 会分叉，这里连抄的机会都没有）。LIKE 转义只在 `orgSearchPattern` 一处
    （`\` / `%` / `_`）：不转义时 `%` 就是「匹配一切」的假筛选、`_` 是单字符通配，
    两者都不是可见故障形态。roster 的 `q` 复用同一函数（`orgRosterSQL` 的 `$4`，
    `NULL` = 不过滤），`orgRosterCountSQL` 与它同谓词 ⇒ `total` 是**过滤后**计数。
    三处 ILIKE（组织名 / 成员邮箱 / roster）都显式写 `ESCAPE '\'`（与 PG 缺省等价，
    写出来是模式构造器与 SQL 的成对约定，防后人改构造器时静默失配）。
    `ListOrganizationsPage` 对 `limit <= 0` 取缺省 50（openapi 缺省；service 恒给
    [1,200]，repository 层不再有无界 SQL）；旧无参 `ListOrganizations` 已**无调用点**
    （只剩冻结的 repository.go 门面转发），别再新增调用。items 与 total 是**两次往返**
    （不是 `COUNT(*) OVER ()` 单语句）：窗口函数值只存在于返回行上，OFFSET 越界时
    空页会把 total 一并吞成 0（页面把「有数据」错报成空态）；回归锚是
    `server.TestAdminOrganizationSearchA5` 的越界 offset 断言。
  - **审计读面** `ListOrgAudit`（`org_owner_repo.go`）：本组织、`id DESC`、limit/offset，
    列清单 = `orgAuditLogColumns`（既有列，不新增审计表）；**不返回 total**（翻页回看，
    与 ledger 同构）。新增审计动作（如 `org_create`）只是词表事实，`action` 列是
    **形状** CHECK ⇒ 无需迁移。
  - **门面落点**：本单新增的 `Repository` 门面方法写在 `org_repo.go` /`org_owner_repo.go`
    里（`repository.go` 不在允许路径内，且它那两条既有门面签名被冻结）。

## 组织报表与统计面规模（P5，spec K15–K18 / §12-P5）

- **报表是纯只读派生，用量读聚合桶（K15）**：
  - 对账（R4 恒等式，`org_reports_repo.go`）只读 `org_wallets` + `org_balance_logs`；
    **对账不读 usage_logs**（30d 日分区会被 retention DROP ⇒ Σcost 从结构上不可对）——
    形状门 `TestOrgReportSQLKeepsOrgPayerFilter` 直接钉住 `orgReconciliationSQL` 不含
    `usage_logs` 字样。
  - 组织用量（`stat_org_query_repo.go`）读 **`usage_entity_stats` 的
    `entity_type='org'` 桶**（总量 + 按模型，读时折 UTC 日）与
    **`usage_org_group_hourly`**（组织×分组×UTC 小时桶；0021 新表，**按天分区**，读时合成日）；用户 key 用量读既有
    `entity_type='key'` 桶。**任何用量查询都不触达 `usage_logs`**（单组织独占 300 万行时
    现聚合实测 0.88–1.08s/请求，spec K15 的裁决依据）。
  - **K15 门禁**：`TestStatsSurfacesIgnoreUsageLogs`（AST：统计面查询文件的字符串字面量
    不得出现 usage_logs；豁免清单只有写侧聚合源 `stat_repo.go`/`stat_entity_agg.go`、
    存量 raw 降级 `stat_raw_read.go`/`stat_raw_expr.go` 与 P1–P4 的
    `stat_ttft_exact.go`，每项都带理由且必须真的仍引用它）+ 
    `TestOrgUsageReportPlanUsesEntityStatsPartitions`（真库 EXPLAIN：relation 集只含
    usage_entity_stats 分区、窗口外分区被裁掉、不出现 usage_logs）。
  - 报表查询各自带**查询级** deadline（`orgReportQueryTimeout=5s`，
    `context.WithTimeout`；**不是**全局 `statement_timeout`——那会杀 admin 面 ScanStats
    大窗口聚合）。
- **roster 是 O(成员) 分页读面，绝不聚合 usage_logs**（P5 S1/S2）：`ListOrgRoster` 的
  计划门 `TestOrgRosterPlanTouchesNoUsageLogs`（真库 EXPLAIN 遍历 relation 名：出现
  `usage_logs*` 即红）——**带 `q` 与不带 `q` 两种形态都被 EXPLAIN 覆盖**（S3 起
  `$4` = email 子串模式，`NULL` = 不过滤）。1k 成员实测（LIMIT 100）：planning 0.50ms /
  execution 0.73ms（`Limit → Sort → Hash Join(org_members, users)`）。P4 的「全员 30d
  用量聚合」= 每次翻页扫 30 分区（1k 成员 × 100 请求/天 ≈ 300 万行）——**不要再加回来**；
  用量走 `/api/user/org/usage`（单组织窗口报表）。`total` 用 `COUNT(*)` 走 `org_members`
  PK `(org_id,user_id)` 前缀范围（只数不扫行）；**S3 起 `q` 非空时 total 是过滤后计数**
  （`orgRosterCountSQL` 与 `orgRosterSQL` 同谓词、同转义函数）。
- **写侧：stats-agg 三桶同事务（P5）**：`LoadAggRange` 返回 cube + entity（含新
  `entity_type='org'`）+ 组织**小时**桶三份结果；`AggregateRange` 在**同一事务**里
  DELETE+INSERT 三张表并推进 watermark（失败整体回滚 ⇒ 重算不双计）。三张桶表的
  DELETE 范围都是**聚合窗口 `[delFrom, delTo)`**（`aggOrgGroupHourlySQL` 的桶表达式与
  `aggEntityDimCols` 同形：`date_trunc('hour', created_at AT TIME ZONE 'UTC')`）⇒ 每轮
  成本有界、增量可重算；写入用 `INSERT … ON CONFLICT (org_id, bucket_time, group_id)
  DO UPDATE` **覆盖**（= EXCLUDED.\*，不是累加）⇒ 幂等门
  `TestOrgGroupHourlyAggregateIdempotent`。
  **round-1 修正（必读）**：写侧**不得**存日桶——日桶一行汇总整天、部分日无法被
  DELETE+INSERT 覆盖 ⇒ 每轮必须重算「今天 00:00 → now」（20:00 时 20 小时/轮，
  288 轮/天 ≈ **240× 当日数据重复扫描**）。K16-③ 的「组织切片用日聚合」落点是
  **读时对 ≤24 个小时桶求和**（`OrgUsageByGroup` / `TestOrgUsageByGroupFoldsUTCDays`），
  不是写侧存日。**成本门** `TestOrgGroupHourlyAggregateWindowBounded`：输入的桶时间
  必须恰是窗口覆盖的那个小时桶、桶值只含窗口内行（把 loader/删除范围扩成整天 ⇒ 红）；
  **基数上界门** `TestOrgStatsBucketCardinalityBound`（100 组 × 24 小时 ⇒ 小时桶行数
  ≤ 活跃组合 × **24 × 天数**（K16-④ 小时桶公式）、org 实体桶 ≤ 模型数×小时数；结构上
  无 model/key/user 列、`bucket_time` 是 timestamptz 且整点对齐、
  PK = (org_id,bucket_time,group_id)）。
- **`usage_org_group_hourly` 只收真实分组行**：`group_id → groups(id)` 外键 ⇒ 写侧
  `group_id IS NOT NULL` 且不 COALESCE 成 0（未分组请求不出现在「按分组」切片；组织
  总量/按模型仍由 entity 桶全量覆盖）。groups 是软删（行恒在）⇒ 外键成立。
- **这套写侧原语的唯一调用方是 stats-agg worker**：`Stats.AcquireStatsAggLock`（与
  worker **同一把** `pg_try_advisory_lock`，会话级、专用连接持有整周期）、
  `Partitions.Ensure{UsageStats,UsageEntityStats,UsageOrgGroup}Partitions(ctx, from, to)`、
  `Stats.LoadStatsAggWatermark` / `InitStatsAggWatermark`（zero ⇒ `now − lag`，**绝不**
  把水位写成零值）、`Stats.LoadAggRange` + `Stats.AggregateRange(delFrom, delTo,
  当前 watermark, …)`（watermark 不变，只做窗口覆盖写 ⇒ 幂等）。
  ⚠ **原「运维一次性回填工具」已按用户裁决整体删除（2026-12-14，spec
  org-member-selfservice S0）**：不要再为「运维回填」加回调用点或第二个 `main`——
  `cmd/` 下只允许存在 `cmd/server` 这一个装配点（`TestImportGraphSingleCompositionRoot`
  钉住），产品路径仍不回填（K18）。这些导出面保留是因为 worker 在用，不是因为留给工具。
- **保留期**：`usage.stats_retention_days` 同时决定三张统计桶（`usage_stats` /
  `usage_entity_stats` / `usage_org_group_hourly`）的**分区 DROP**，同一个 retention
  循环、逐表错误隔离——P5 r2 的「新表非分区 + 有界 DELETE」已删除（F1：删除吞吐上限
  12 万行/天会在约 50 个满活跃组织处饱和，保留期配置再调大也挡不住无界增长）——
  报表窗口上限 `max_days` 与桶清理水位同源（K17）。
- **迁移 `0021_org_reports`**：`usage_org_group_hourly` 的**分区父表**（PARTITION BY
  RANGE (bucket_time)，按天分区；迁移只建父表、日分区由 `EnsurePartitionsAtVersion`
  预建）+ 两个 `(org_id)` 索引，**抬 `RequiredVersion` 到 21**（报表读新表，raw SQL
  面无 ent 兜底）；已登记 `catalog.PartitionParents` 与 `partPartitionedParents`。
- **有界读面的截断必须显式（P5 G3/D4）**：by-group 默认读面 `ORDER BY group_id LIMIT
  100`，窗口总额由 SQL 窗口函数 `SUM(SUM(x)) OVER ()` 在 **LIMIT 之前**求精确值 +
  `count(*) OVER ()` 求分组总数（`domain.OrgUsageGroupWindow`）；`?group_id=` 模式由
  同一份日行折叠。**禁止**「LIMIT 后各行相加当总额」（窗口内历史分组累积 >100 时会
  静默少算）。my-key 的 >200 key 由 service 用 `ListKeysByUser` 的 total 显式标记。
- **组织授予规模上限唯一事实源 = `domain.OrgMaxGroups`（100）**：service 写面校验
  （`PUT group-assignments` 整体替换超限 400）与这里 by-group 读面的防御性 `LIMIT`
  引用同一常量；**不得**再定义第二份（曾有 `orgReportMaxGroupRows`/`orgMaxGroups`
  双份）。门禁：`domain.TestOrgMaxGroupsSingleSource`（全仓仅 1 处定义）。
- **K16 维度预算的通用结构门（P5 G2）**：`pg_stats_bucket_budget_internal_test.go` 的
  `statsBucketAllowlist` 是「桶表允许清单」——新桶表必须登记维度集 + 基数用例名，
  否则 `TestStatsBucketDimensionBudget` 红；同时断言每桶业务维度 ≤2、高基数轴
  （user/key/entity_id）不互交、列必须被分类为度量/维度。新增一张桶表的完整固定税
  （bootstrap/retention/adopt/快照/pgtest 夹具）与「读切片 vs 桶表」文件清单见
  `internal/usage/AGENTS.md` 的「统计面设计原则」节。
- **口径备忘**（细节与出处见 `internal/usage/AGENTS.md`）：聚合扫描放大**均值 13×**
  （312 窗口小时/天 ÷ 24h）、**24× 只是每轮都 2h 的最坏上界**；`GROUPING SETS` 合并
  实测更慢 8% ⇒ **不合并**，保留两条独立查询；`error_count` = 已交付失败子集
  （`count(*) FILTER (error_type <> 'none')`），组织桶只有 usage_logs 源（err_logs 无
  payer 列，纯拒绝行不可归属组织）；日桶 = UTC 日历日，读面对 ≤24 个小时桶求和合成。

## 订阅制（`subscription_repo.go` / `subscription_order_repo.go`，spec `subscription-service` D2a）

- **ent 外键与 DB 外键的已知分歧（0024 起）**：`internal/ent/schema` 的
  `TempBalance.UserID` 边仍声明 `ON DELETE NO ACTION`，而 DB 在 `0024_subscription_contract`
  之后是 **`ON DELETE CASCADE`**（D9：删用户必须级联清授信行，否则 23503）。这不是遗漏：
  `0001_baseline` 是 ent 生成物，改 schema 会重写 baseline/checksum ⇒ 已应用库 NotReady。
  生产唯一入口是 `repository.NewWithoutMigrate`（不跑 ent 的 `Schema.Create`），ent 的
  DDL 只出现在测试里 ⇒ **DDL 真值在迁移文件**。不要为了「看起来一致」改 ent schema，也
  不要写测试专用 DDL 补丁。同类先例：`orders` 的四个订阅列（下面那条）。
- **写面的冲突错误只带 curated detail（0024 复核轮 B2）**：`subscriptionWriteErr` 把
  23505/23503 归一成 `*conflictError`，`Error()` 只有 `repository: conflict: <what>`——
  **不带** PG 主消息与约束名。理由：`httpface` 对 `ErrConflict` 直接
  `WriteErr(w, 409, err.Error())`，service 的 `mapRepoErrCore` 只剥哨兵前缀，PG 原文会
  原样成为 409 响应体。原始 PG 错误以 `Unwrap() []error` 的第二项留在链上
  （`[]error{ErrConflict, cause}`）：`errors.Is(…, ErrConflict)` 仍是 409 判据，
  `IsUniqueViolation` 的 23505/23503 区分与 `pgconn.PgError` 的约束名仍可从链上取到
  （日志/诊断）。**不要**改回 `fmt.Errorf("%w: %s: %w", …)`——那正是泄漏路径。
- **四表 + `orders` 四列是 raw SQL 面，没有 ent 实体**（0023 是手写迁移）。方法**直接挂在
  `*Repository` 上**（不像 `OrgRepo` 那样拆子结构体）：这些表没有常驻状态，子结构体只会是
  一个只含 `driver` 的空壳 + 三十多个转发方法；而 `WithTx` 注入的 tx 版 `*Repository` 的
  `r.driver` 就是 `txDriver` ⇒ 同一个接收者同时满足常驻面与事务面（`SubscriptionTxStore`）。
- **`orders` 的四个订阅列（`kind`/`subscription_id`/`cycle_index`/`segment`）ent 读不到**：
  `toDomainOrder` 里它们恒为零值。任何按 `kind` 分支或按槽号定位订单的路径**必须**走
  `SubscriptionOrderMeta` 或 `orderRawColumns` 整行投影，**不得**相信 `GetOrderByID`/`ListOrders` 的返回值。
  反过来，`OrderRepo.CreateOrder`（ent）也无法写这四列（`kind` 取列 DEFAULT `'topup'`）。
- **人工订单（0029）**：`GetAdminOrder` 单语句取 raw 订单和最多两条凭证（关单在先）；
  `GetOrderReceipt` 只取指定收款凭证。事务内先锁订单，再按订阅原锁序锁既有行，最后按 id
  升序锁操作者和受益人。`ClaimOrderAction` 唯一冲突须整事务回滚，不能留下人工未决单。
  `CloseOrder` 返回本次 UPDATE 快照；迟到的非 paid 查单只写 pending。`closed` 对网关和
  订阅仍是终态，仅未处置的外部充值单可凭 `force_pay` 经 `MarkManualPaid` 从 closed 补收。
- **`MarkOrderPaidNoCode` 不能用 `MarkOrderPaid`**：后者走 ent 的 `SetRedemptionCodeID(codeID)`，
  订阅单没有兑换码，传 0 会与 `orders_redemption_code_id_key` 冲突 ⇒ 第二张订阅单永远写不进
  `paid`（网关无限重试）。订阅履约因此用 raw SQL 显式置 `redemption_code_id = NULL`。
- **锁序（冻结）**：`subscription_cycles → temp_balances → users → subscriptions`。
  具体原语：`GetOpenCycleForUpdate`/`GetCycleForUpdate` → `LockTempBalanceAmount` →
  `DebitUserBalanceIfEnough` → `UpdateSubscription*`/`SetAutoRenew`/`SetCanceledAt`。
  **禁止**在锁过 users 之后**反向加锁既有行**（再对既有 temp/cycles 行取 `FOR UPDATE` 或
  `UPDATE … WHERE id=`），**禁止**先锁 temp 再锁 cycle（与 FEFO 结算语句的
  `temp_balances → users` 交叉成 40P01）。**新行 `INSERT` 不构成反向锁**：升级在扣完 users
  之后才 `INSERT` 新授信行（`CreateTempBalanceReturningID`），那一行在提交前对其它事务不可见，
  不与 FEFO 成环。`closeCycle` 的四条调用路径（下一期发放前 / 到期 / 吊销 / 升级）都按这个序。
- **`SetCanceledAt` 同时写 `status='canceled'`**：`canceled_at != nil ⇒ 派生状态恒为 canceled`，
  而 `subscriptions_one_active_user` 的部分唯一谓词看的是 **status**。只写时间会让被吊销/弃单的
  行继续占名额 ⇒ 紧接着的 checkout 插入 23505。
- **`ZeroTempBalance` 同时置 `expires_at = now()`**：升级要求旧授信"立即失效"（`amount=0` 且
  `expires_at=now`），吊销只要求零化——把两列一起写对两者都成立，且让行在任何读者眼里都立刻失效。
- **`InsertEvent` 拒绝空 `actor_kind`**：`subscription_events.actor_kind` 有值域 CHECK
  （user/admin/worker），空串插进去是 23514（500 形态）。仓储返回 `ErrInvalidInput`（service 归到
  400）而不是静默降级成 `worker`——审计行一旦把"谁做的"记错，事后无法从数据里分辨（用户自助动作
  与后台 sweep 混账）。
- **弃单清理只有一条 SQL**（`CancelAbandonedPurchasePendings`）：数据修改 CTE——
  `WITH abandoned AS (UPDATE subscriptions … WHERE source='purchase' AND status='pending'
  AND NOT EXISTS (SELECT 1 FROM orders o WHERE o.subscription_id=s.id AND
  o.kind='subscription' AND o.status='pending' AND o.user_id=s.user_id AND
  o.expires_at > now()) RETURNING id), closed AS (UPDATE orders SET status='closed'
  WHERE kind='subscription' AND status='pending' AND subscription_id IN (SELECT id FROM
  abandoned)), stale AS (UPDATE orders SET status='closed' WHERE user_id=$1 AND
  kind='subscription' AND status='pending' AND (subscription_id IS NULL OR EXISTS
  (SELECT 1 FROM subscriptions s WHERE s.id=o.subscription_id AND s.status IN
  ('canceled','expired')))) SELECT id FROM abandoned`——判定与迁移同语句（spec §1.1），
  `status`/`canceled_at` 成对写（理由同 `SetCanceledAt`），`o.user_id` 让子查询命中
  `orders (user_id, id)` 索引并排除错绑订单。**第二半（`closed`）是 0024 的必需件**：
  被取消的订阅名下必然挂着一张**已过期**的 pending 单，不关掉它就会撞
  `orders_one_pending_subscription_per_user`，用户再也下不了单。**第三半（`stale`，
  0024 复核轮 F1）** 覆盖第二半够不到的那一类：订阅**早已** `canceled`/`expired`
  （吊销、到期、旧版本的弃单清理），名下那张 pending 单同样占名额 ⇒ 该用户下一次
  checkout 在 ④d 撞 23505、永久 409。谓词只认存储列 `status IN ('canceled','expired')`
  与孤儿（`subscription_id IS NULL`）：`pending` 是当前这次 checkout 的单，
  `active`/`grace` 是仍在授予的订阅、其未决单是用户正在付的钱（派生式 expired 的行由
  sweep 的终态收口负责）。两条 orders UPDATE 的谓词**不相交**（`closed` 只碰本语句刚
  取消的 `pending` 订阅，`stale` 只碰快照里的终态订阅）——PG 不承诺「同语句两次更新同一行」
  的结果，不相交是正确性前提。数据修改 CTE 在 PG 里一定执行完（不因未被外层引用而跳过），
  各半共享同一语句快照 ⇒ 无「清了订阅没关单」的中间态。返回值只有被取消的订阅 id
  （service 据此补 `checkout_abandoned` 事件；`stale` 关掉的单没有事件——它不是订阅状态
  迁移）。
- **`InsertCycle` 返回 `(id, inserted)`**：`ON CONFLICT (subscription_id, cycle_index, segment)
  DO NOTHING RETURNING id` 的 0 行是**正常路径**（该槽已发放），不是错误。
- **`SetCycleSettled` 是收口的唯一写**：`WHERE id=$1 AND settled_at IS NULL RETURNING …`；0 行 ⇒
  同一连接回读既存 `granted_amount/close_reason/unused_amount` 并返回 `Applied=false`
  （重放不二次零化授信、不改写报表快照）。
- **时间戳用 SQL `now()`，业务判据用 service 传入的 `now`**：`created_at/updated_at/settled_at/
  paid_at/事件 created_at` 是审计列；周期折算 bp、边界比较、过期判定一律由调用方给（"repo 不取 now"
  指的是后者）。
- **滚动升级窗口的已知瞬态**：旧 pod（0023 之前）仍 serve 时，旧的孤儿授信回收 SQL 没有
  `NOT EXISTS(未收口周期)` 排除，可能把新写的未收口周期的授信行零化 ⇒ `unused_amount` 快照可能
  为 0（**仅报表口径**，不产生错账）；部署完成后自愈。
- **PG 用例**：`internal/repository/subscription_pg_test.go`（计划 CRUD / 一人一活跃 / 槽唯一
  （含 8 并发）/ 一单两周期 23505 / 收口幂等 / 授信原语与条件扣款 / orders raw 列与 ent 陷阱 /
  事件 jsonb 与 action 形状 CHECK）。
- **「聚合根先锁」不违反上面那条全序**：`GetSubscriptionForUpdate` 将同一订阅的写入
  串行化（吊销、履约可先锁订单，见下文），之后才按 `cycles → temp_balances → users →
  subscriptions` 的序取其余锁。全序约束的是**这些原语之间**的相对顺序（尤其 closeCycle 必须周期行先于授信行
  ——否则与 FEFO 结算语句的 `temp_balances → users` 成 ABBA），不是"事务第一句必须是
  周期行"。**禁止**在任一方向上的反向重取：锁过 users 之后不得回头**加锁既有** temp/cycles
  行（新行 `INSERT` 不算——见上面那条注记）。


## sweep 候选集与指标（spec `subscription-sweep` 切片 E2）

- **三条候选集 + 一条弃单候选**（`ListSweepActivationIDs` / `ListSweepRenewals` /
  `ListSweepExpiryIDs` / `ListSweepAbandonedUserIDs`）：单趟 `LIMIT`（`clampSweepLimit`
  把 ≤0 落成 200、超大钳到 1000），**轮内不循环翻页**。它们只决定「这一轮该看哪些 id」，
  真正的判据在 service 的**每订阅事务**里复核一次——跨实例并发的防线是行锁 + 事务内复核
  + 周期唯一键，不是这些 SELECT。**改谓词必须同时改 service 的事务内复核**
  （`sweepActivationCandidate` / `sweepRenewalCandidate` / `sweepExpiryCandidate`），
  两处分叉会让候选集与复核互相打架。
- **B/C 分工**：`sweepDue` 下，`sweepRenewalOwner` 把有周期（含已结清）的 active/grace
  自动续费行交给 B；C 排除同一谓词，不抢未扫到或续费失败的行。
  `sweepRenewalsSQL` 按 `(status='grace', period_end, id)` 返回 `SweepRenewalKey`：首批 active
  优先，后续从上轮末键之后取，不足时回卷补齐，不依赖末行仍在；C 保持 `period_end, id` 顺序。
- **弃单谓词是单源常量** `subscriptionAbandonedPendingPredicate`：`CancelAbandonedPurchasePendings`
  与 `ListSweepAbandonedUserIDs` 共用。**禁止**再抄一份 `NOT EXISTS(orders …)`——
  两份谓词分叉时，sweep 会一直选中一个清理语句认为「不需要清理」的用户，形成空转。
  谓词里的时钟是**库时钟** `o.expires_at > now()`（spec v6 口径）：`ListSweepAbandonedUserIDs`
  的形参 `now` 只为接口一致而保留、**不使用**——拿 Go 侧时间比 `timestamptz` 会把
  「谁的时间」变成第二个判据（多实例时钟漂移时两个实例对同一行给出不同答案）。
- **`GetPendingOrderForSlot` / `ListPaidOrdersForSlot` 在事务面**（`SubscriptionTxStore`），
  两者的**用户过滤方向刻意相反**（评审 B 的 M2 / Low 2）：
  - `GetPendingOrderForSlot(subID, userID, cycle, segment)` **按用户过滤**
    （`AND user_id = $4`，最早一张）：未决单是「谁在付款」的载体，只允许复用**将被扣款
    的那个用户**自己的单；别人的未决单不构成扣本用户余额的授权。
  - `ListPaidOrdersForSlot(subID, cycle, segment)` **不按用户过滤**、返回同槽同段
    **全部**已付单（`ORDER BY id`，最早在前）：发放决策必须看得见「别人的单」——只取
    最早一张会让 A 的订阅挂着一张更早的跨用户脏单时，本用户那张已付单**永远**发不出去
    （每 tick 只写 `user_mismatch`）。sweep 自己挑「本用户最早一张」发放，其余写审计
    （同用户多余 ⇒ `double_pay`、跨用户 ⇒ `late_payment_manual(user_mismatch)`）。
    **不要**在仓储里加用户过滤，也**不要**在这里合并多张单的金额（那会把两张单的实收
    算到一张周期行上）。
- **`TryLockForeignPendingForSlot`** 仅用于零宽限同槽唯一冲突回滚后的复核。持订阅锁时，
  `EXISTS` 内对该槽他人未决单 `FOR UPDATE SKIP LOCKED`，不返回他人订单；忙则留给下轮，
  取到则持锁至收口事务结束，防止不锁订阅的 `CloseOrder` 在复核后抢先关单。
- **`ClosePendingSubscriptionOrders(subID, cycle, segment)` 是终止收口的关单口**（整支评审
  L9-2，`SubscriptionTxStore`）：`UPDATE orders SET status='closed' WHERE subscription_id=$1
  AND kind='subscription' AND status='pending' AND ($2 < 0 OR cycle_index = $2)
  AND ($3 < 0 OR segment = $3)`。
  **`cycle`/`segment` 传负值 = 该维度不过滤（全槽）**（0024 契约步）：终止路径（吊销 /
  到期 / 折算不足）一律用 `-1, -1`——落终态之后**任何**槽的未决单都不可能再被发放，
  按槽关单会在用户列表里留下别的槽（续费槽的余额不足单、升级段的历史单）的永久
  「待支付」。签名不变（避免接口/fake 扩散），`0` 仍是真实槽号。
  **锁序提醒**：`RevokeSubscription` 在 `GetSubscriptionForUpdate` 前关既有未决单（与
  `CompleteOrder` 同向），拿锁后以新语句再关全槽，覆盖等待期间才提交的续费单。
  新单与其余终止路径仍可能形成「订阅 → 订单」逆序，靠 `withSubscriptionWriteRetry`
  （sweep 的 `subTx` 也走它）的 40P01/55P03 有界重试兜底。
  三条语义要点：
  - **不按用户过滤**（与 `ListPaidOrdersForSlot` 同向、与 `GetPendingOrderForSlot` 反向）：
    终止是订阅级事实，该订阅**任何槽**里、任何人的未决单都不该再被支付；
  - `status='pending'` 是条件迁移 ⇒ 命中 0 行不是错误（已被付款回调置 paid 的单**不得**
    被关闭：钱已收，归人工）；
  - 只改 `status`，**不写** `fail_reason`——那是通知失败面的字段（付款回调对 closed 单走
    fail+closed），终止是业务决定，混用会让对账把两类单算在一起。
  `closed` 是订阅单终态：之后的通知一律 `ErrOrderClosed`（fail+closed，
  不复活、不入账）。sweep 在 B/C 自然到期或 lag、折算不足终止时关全槽，
  余额不足那一轮留下的 pending 单**不**关（宽限内用户还能外部渠道补付）。
- **`orders` 的订阅索引/唯一（0024 之后，`0024_subscription_contract` 落地）**：
  - `orders_subscription_slot` `(subscription_id, cycle_index, segment, status) WHERE
    subscription_id IS NOT NULL`（**部分**普通索引）：上面两条查询与
    `ClosePendingSubscriptionOrders` 的载体；`WHERE` 把充值单（`subscription_id IS NULL`）
    排除在索引外。`ListPaidOrdersForSlot` 的 `ORDER BY id` **仍可能走 Sort**（索引不排序
    id；读面有界，别为它加第 5 列）。
  - `orders_one_pending_segment` `UNIQUE (subscription_id, cycle_index, segment) WHERE
    subscription_id IS NOT NULL AND status='pending'`：把「同槽双 pending 单」从
    「锁订阅行 + 事务内查重」升级成 **DB 约束**。谓词只覆盖 `pending` ⇒ 同槽可以有多张
    `paid`（重复付款的 `double_pay` 审计）与 `closed`。
  - `orders_one_pending_subscription_per_user` `UNIQUE (user_id) WHERE
    kind='subscription' AND status='pending'`：一人一未决订阅单（A9 的 DB 级闸门）。
  **由此产生的两条业务纪律**（否则唯一索引 = 用户永久 409）：① 同槽**不复用他人单**的
  E2 裁决与槽级唯一正面相撞 ⇒ sweep 建单的 23505 是**可预期失败**（Warn，见 service 侧）；
  ② 终止/吊销必须关该订阅**全槽**的未决单（`-1` 哨兵，见下面那条）。测试里也**不能**再
  用正常写路径造「同槽两张 pending」：那是 DB 现在拒绝的状态（旧用例已按新语义改写）。
- **四条指标**（`SubscriptionIssueLagSeconds` / `ReclaimBacklogRows` /
  `RenewalPendingOrderCount` / `WalletCreditAgeSeconds`）都是只读计数，每轮一次：
  - `issue_lag_seconds` 只统计 `auto_renew AND canceled_at IS NULL AND status IN
    ('active','grace') AND period_end < now`（把「不再续订」的历史订阅算进去会让 lag 恒真；
    **终态排除**是对设计 §12 字面的有意偏离——`expired` 行的 `period_end` 恒在过去，计入后
    面板值随历史单调增长，「0 = 无积压」永远不成立）；
  - `reclaim_backlog_rows` **复用** `temp_reclaim.go` 的 `reclaimCandidatePredicate`
    （与回收语句同一文本；分叉会让面板长期显示空转的积压）；
  - `renewal_pending_orders` 用 `cycle_index > 0` 排除 checkout 首单，并 `JOIN
    subscriptions … status NOT IN ('expired','canceled')`（终态订阅的未决单永远不会再被
    推进，计入同样会让计数只增不减；内连接顺带排除 `subscription_id IS NULL` 的行）；
  - `wallet_credit_age_seconds` **没有覆盖索引**（0022 的部分索引谓词只有 `amount > 0`），
    大表上是一次回表扫描。实测（4 行夹具，`TestSweepMetrics_PG`）≈ 0.6–1.3 ms；
    真库放量后若逼近 spec §11 的 **100ms** 上限，停下来报告而不是默默压在门禁里。
- **「聚合根先锁」的第三处（登记）**：sweep 的每订阅事务第一句是
  `GetSubscriptionForUpdate`（动作 D 例外：按 userID 的单条 UPDATE，不锁订阅行）。
  它与履约分支同形——`repository.go` 的 `SubscriptionTxStore` 注释里登记的是
  「履约是唯一例外」，sweep 加入后应理解为**三处**（履约 / 升级 / sweep），
  全部遵守「先拿订阅行、之后不再反向重取既有行」的同一条约束。
- **已接受的锁序残留（thread 之间的 `orders ↔ subscriptions` 双向）**：这个环有四个
  来源，必须全部登记（评审 B 的 L7）——处置统一是 `withSubscriptionWriteRetry`
  （40P01/55P03，总尝试 3 次）+ 下一 tick / 下一次请求重试（所有动作幂等），
  **不**为此改任何一条路径的锁序（那会与履约的既有形态冲突）：
  1. **履约 / 收款**（`CompleteOrder`）：`LockOrderByOutTradeNo` → `GetSubscriptionForUpdate`
     ⇒ `(orders, subscriptions)`；
  2. **sweep 的终止收口**：持订阅行锁时 `MarkOrderPaidNoCode` /
     `ClosePendingSubscriptionOrders`（全槽）更新 `orders` ⇒ `(subscriptions, orders)`；
  3. **checkout 的 ④a 清理**（`CancelAbandonedPurchasePendings`）：同一条语句先
     `UPDATE subscriptions` 再 `UPDATE orders`（数据修改 CTE 的书写序；PG 不承诺 DML CTE
     的执行顺序，所以这里登记的是**逻辑方向**）⇒ `(subscriptions, orders)`；
  4. **吊销**（`RevokeSubscription`）：既有未决单 → 订阅 → 等锁期间新提交的未决单。
     两次 `ClosePendingSubscriptionOrders` 均只关本订阅各槽的 pending 单。
  吊销对既有订单与履约同向，但在订阅锁内补关新单时，仍可能与先锁新单的付款回调
  成环。部分唯一索引限制未决单数量，不能消除这种争锁。
- **PG 用例**：`subscription_pg_test.go` 的 `TestSweep*Candidates_PG`（四条候选谓词与
  排序）/ `TestSweepMetrics_PG`（四条指标口径 + `wallet_credit_age_seconds` 耗时）/
  `TestSweepMetricsEmpty_PG`（空库返回 0 而不是 NULL）；关单口的语义（不按用户过滤、
  只命中 pending、`closed` 是终态）由 `internal/service` 的
  `TestSweepTerminationClosesPendingOrders_PG` 从使用面钉住（四条终止路径 + 用户订单列表
  + 付款回调 fail+closed）。

## 订阅运营报表读面 + 事件保留期清理（spec `subscription-reports` 切片 F）

- **入口**：`SubscriptionReportFacts(ctx, from, to)`（`subscription_report_repo.go`）一次装配
  七段只读事实；SQL 文本**全部**在 `subscription_report_sql.go`（唯一文本，改谓词只改那里）。
  服务层唯一消费者是 `service.GetSubscriptionReport`（窗口判定在服务层，repo 不取 now、
  不夹窗口）。七段 = 现金流（`orders` 日桶）/ MRR（未收口周期价优先）/ 套餐分布 /
  授信使用率（只算已收口）/ 收口原因 / 状态计数 / 终止+期初分母。
- **只读运营表（K15/A15 的第四条）**：只碰 `orders` / `subscriptions` /
  `subscription_cycles` / `subscription_plans`（仅名称列）；**不读用量明细、不读聚合桶、
  不写任何表**。两个新文件已登记进 `pg_stats_org_buckets_internal_test.go` 的扫描面与
  「必须覆盖」清单（`TestPGSubscriptionReportNoUsageLogs` 同时断言登记与洁净）——
  **新增/改名报表文件必须同步登记**，否则 K15 的门禁对它静默失效。
- **四段窗口谓词是半开区间**（`period_end ∈ [from, to)`）：`from` 侧含、`to` 侧不含。
  期初分母是 `period_start <= from AND from < period_end`（`period_end == from` **不算**
  覆盖）——两条边界都有真库用例（`TestPGSubscriptionReportWindowBoundaries`）。
- **MRR 的价**：`LEFT JOIN LATERAL` 取该订阅**未收口周期**的 `price`（`settled_at IS NULL`，
  `ORDER BY cycle_index DESC, segment DESC LIMIT 1` 只是脏数据兜底），缺失回退
  `subscriptions.price`。整数换算（`mrrX10000` + `math/big.Int`）在 service，SQL 不做乘除。
- **授信使用率只统计已收口周期**（`settled_at IS NOT NULL`）：未收口周期的 `unused_amount`
  恒为 0，计入会把使用率假报成 100%（spec §5 的硬口径）。
- **无新索引/迁移**：`orders (kind,status,created_at)` 与 `subscription_cycles
  (plan_id,period_end)` 都是 0023 已建的；`period_end` 单列没有索引 ⇒ 两段窗口查询是
  「周期表当日量级」的扫描。**>2s（365 天窗口）即停下来报告**（spec §11：加索引需要新迁移
  slice）。实测（48 行夹具）毫秒级；量级结论写在实现报告里。
- **套餐名软删可读**：`LEFT JOIN subscription_plans` **不过滤** `deleted_at`；行缺失时
  service 回填 `#<id>`（repo 只给空串）。
- **事件保留期清理**：`PruneSubscriptionEvents(ctx, cutoff, batch)`（`subscription_repo.go`）
  是唯一语句——删 `created_at < cutoff` 的**最老 N 行**（`ORDER BY id LIMIT $2`，缺省 500 /
  硬上限 5000），走 0023 的 `subscription_events_created_at`。**只删事件**（账本表永不按
  保留期删）；返回 `batch` 即「还没删完」，下一轮继续。
- **PG 用例**：`pg_subscription_report_test.go` 的 `TestPGSubscriptionReportFacts`（七段口径 +
  空数据）/ `...WindowBoundaries`（半开区间四端 + 期初分母两侧严格）/ `...PruneEvents`
  （保留期内不删、有界批、账本不动）/ `...NoUsageLogs`（A15）。
