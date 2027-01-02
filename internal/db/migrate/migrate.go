// Package migrate 是版本化 schema 迁移的 runner：嵌入 SQL 文件、逐条单事务执行、
// 记录 checksum 与账本，并用 pg_try_advisory_lock 保证多实例串行。
//
// 设计边界（spec 2026-11-18-schema-migrations §2.1）：
//   - 迁移不可变：checksum = 文件 sha256，已应用版本内容变化即报错；改错只能新增迁移。
//   - 逐条单事务：DDL 与账本记账同事务，失败只回滚该条并报版本号。
//   - 锁用两参 pg_try_advisory_lock + 轮询 + 超时（默认 60s），持在专用连接上——
//     池复用即丢锁，与 repository.go 的既有铁律同源。
//   - Down 默认拒绝：必须显式 AllowDestructive；origin='adopted' 的行永久拒绝 down。
//   - 每条迁移在事务里先 `SET LOCAL lock_timeout = '3s'`（§2.10）：拿不到锁就快速
//     失败，绝不排队堵表。
//
// 运行时边界：app 进程**永不**执行迁移。启动只调 Verify（算水位、不写库）与
// Decide（折成 serve/readonly），`up`/`down`/`adopt` 只经命令行显式触发。
package migrate

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"embed"
	"errors"
	"fmt"
	"io/fs"
	"path"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"github.com/is7qin/c3api/internal/db/migrate/catalog"
)

//go:embed migrations/*.sql
var migrationFS embed.FS

//go:embed testdata/*.catalog.txt
var snapshotFS embed.FS

// migrationDir 是 go:embed 的目录前缀（文件命名 NNNN_name.up.sql / .down.sql）。
const migrationDir = "migrations"

// 迁移阶段。文件名以 _contract 后缀结尾的版本属于收缩阶段，其余是 expand 阶段。
const (
	PhaseExpand   = "expand"
	PhaseContract = "contract"
)

// 账本来源：executed = 本 runner 执行；adopted = 收养来的既有库（永久禁止 down）。
const (
	OriginExecuted = "executed"
	OriginAdopted  = "adopted"
)

// 文件名后缀。
const (
	upSuffix   = ".up.sql"
	downSuffix = ".down.sql"
)

// Migration 是一个迁移版本（up/down 成对出现，down 可缺——缺则 down 报错）。
type Migration struct {
	// Version 是文件名的四位数字前缀。
	Version int64
	// Name 是去掉版本号与后缀的名字，例如 `baseline` / `attempt_logs_contract`。
	Name  string
	Phase string
	// UpSQL / DownSQL 是文件内容（DownSQL 为空表示没有 down 文件）。
	UpSQL   string
	DownSQL string
	// Checksum 是 UpSQL 的 sha256（账本里记的就是它）。
	Checksum []byte
}

// Head 返回二进制内嵌迁移的最高版本与它的阶段。
func Head() (version int64, phase string) {
	all, err := loadMigrations(migrationFS)
	if err != nil || len(all) == 0 {
		return 0, PhaseExpand
	}
	last := all[len(all)-1]
	return last.Version, last.Phase
}

// RequiredVersion 是本二进制**真正依赖**的最低 expand 版本（spec §2.13）。
//
// 它是**代码常量**，不是从迁移文件头推断出来的：仓库里没有「在线二进制版本
// 注册表」，任何从文件头/文件名推断「最老在线二进制」的机制都是假精度，只会多
// 出一处需要同步的真相。代码开始依赖新列/新表时，人跟它一起改：
//
//   - `0001_baseline` 是建表基线 ⇒ 1；
//   - `0002_account_ext_identity_group` 把导入幂等键按凭据类型收窄（同一
//     ChatGPT 账号可以同时是 Codex 与 BPS 账号）⇒ 2。没有这条索引，BPS 导入
//     会撞 0001 的两列唯一索引，功能在旧库上直接不可用，所以它是硬要求。
//   - 3 = `0003_attempt_logs`（attempt_logs 表 + err_logs.attempt_ordinal）。
//     写路径真的依赖这两处结构，缺了就是 42P01（表不存在）/ 42703（列不存在）
//     ——那是**启动期就该拦住**的失败，不是运行期 500。注意判据的方向：仓库里
//     多一条 expand 迁移本身并不提高水位（旧代码照样能跑新 schema），这里提高
//     是因为本二进制真的开始依赖它。
//   - 4 = `0004_custom_request_patch`（template_exts.request_patch）。理由与 3
//     同一判据：ent client 恒带 request_patch 列（P1 起读写该列；即使只读其它列，
//     ent 的 SELECT 也展开全部 schema 列），head=3 的库一旦触达 template_ext 就
//     42703。缺它必须 fail-fast 成 ModeReadonly，而不是运行期 500。注意 0001 冻结：
//     本列不进 baseline（见 repository.PostBaselineColumns），只能靠本迁移补。
//   - 5 = `0005_failure_epoch`（accounts.failure_epoch）。判据同上：ent client 恒带
//     failure_epoch 列（FailAccountCAS 的 guard/自增与全部账号 SELECT），head=4 的库
//     一旦触达 accounts 就 42703。缺它必须 fail-fast 成 ModeReadonly。注意 0001 冻结：
//     本列不进 baseline（见 repository.PostBaselineColumns），只能靠本迁移补。
//   - 6 = `0006_group_service_tier_force`（groups.service_tier_force）。判据同上：
//     ent client 恒带 service_tier_force 列（组 CRUD 与鉴权快照的组 SELECT 都展开
//     全部 schema 列），head=5 的库一旦触达 groups 就 42703。缺它必须 fail-fast 成
//     ModeReadonly。注意 0001 冻结：本列不进 baseline（见
//     repository.PostBaselineColumns），只能靠本迁移补。
//   - 7 = `0007_probe_rules`（probe_rules / probe_rule_state 两张表）。判据同上：
//     探测规则的 HTTP 面是**常驻路由**（生成的路由表无条件绑定
//     /probe-rules 与 /probe-rules/{id}/run，handler 已实现并挂在管理面与供应商面），
//     Repository 构造期也无条件构造 ProbeRules / ProbeRuleStates 两个子仓库。
//     head=6 的库一旦有人访问探测规则页就 42P01。这是**请求路径**真的读写新表，
//     不是「多了一条 expand 迁移」——按上面 3/4/5 的判据必须抬水位。
//     注意本迁移不建 ent 实体（raw SQL 面），ent 自动迁移看不到这两张表，
//     所以「二进制需要的表」与「ent 知道的表」在这里第一次分叉：水位是唯一保证。
//     版本号取 7 而不是 6：main 的 `0006_group_service_tier_force` 先占用了 6。
//     迁移号全局串行，同一个 version 在 ledger 里只能对应一种 schema 变更——两条
//     互不相干的变更都叫 0006，已部署库跑过 main 那条之后再跑本支那条会被判
//     checksum 漂移或直接跳过，probe_rules 表就永不创建。所以本支让位到 0007：
//     本二进制依赖 probe_rules 表 ⇒ 要求 head ≥ 7（不是 ≥ 6，6 在合并后的历史里
//     是 tier-force，建不出这两张表）。
//   - 8 = `0008_probe_observer`（probe_rules 的 targets/format/kind/latency_budget_ms、
//     probe_rule_state 的七个观测事实列、account_conditions 表）。判据同上，且比
//     0007 更强：这三处都是**请求路径 + worker 每 tick** 真的读写，不是可选面。
//     raw SQL 面没有 ent 自动迁移兜底（ent 看不到这些表/列），所以水位是唯一保证：
//     head=7 的库上跑新二进制必然 42703（探测规则列表/保存）与 42P01（条件投影），
//     那是启动期就该拦住的事。旧二进制跑 head=8 的库仍然可用（新列/新表它不读），
//     这正是 expand-only 的意义——水位只拦「新代码 + 旧库」这一个方向。
//   - 9 = `0009_group_price_overrides`（group_price_overrides / group_price_override_rules
//     两张 raw SQL 表）。判据与 7/8 同型：它们同样不建 ent 实体（raw SQL 面、无 ent
//     schema），ent 自动迁移看不到这两张表。定价快照装载会在启动装配期无条件查询这
//     两张表（group_price_overrides INNER JOIN group_price_override_rules）；该装载代码
//     与本迁移处于同一发布序列，head=8 的库上就是 42P01 ⇒ loadPricingSnapshot 失败 ⇒
//     价格快照 nil ⇒ 所有需计价模型 402。因此迁移与版本水位必须同发布序列落地：先
//     `-migrate up` 再上新二进制，绝不允许「起来了但价格全 402」。版本号取 9 而不是 8：
//     main 的 `0008_probe_observer` 先占用了 8；迁移号全局串行，同一个 version 在
//     ledger 里只能对应一种 schema 变更——两条互不相干的变更都叫 0008，已部署库跑过
//     main 那条之后再跑本支那条会被判 checksum 漂移或直接跳过，覆盖表就永不创建。
//   - 10 = `0010_probe_rule_threshold`（`probe_rules.degraded_threshold` + 双向 CHECK）。
//     probe 状态格的读面按**该行规则的阈值**派生 `degraded`（`service`/`repository`
//     与本迁移同发布序列），head=9 的库上就是 42703。
//   - 11 = `0011_probe_legacy_contract`（删 `probe_rule_state.outcome`/`.reason`、
//     `probe_rules.group_id` 与旧的部分索引）。判据比 expand 强一档：`SaveState` 不再
//     写 outcome，而该列在 head=10 上仍是 `NOT NULL` **无默认** ⇒ 每次探测写都 23502。
//     注意这只拦「新二进制 + 旧库」；反方向（旧二进制 + contract 后的库）由
//     `db_contract > binary_contract` 拦（旧二进制读已删列会 42703，所以发布顺序必须
//     是「缩旧副本 → 跑 contract → 起新副本」，见 deploy/helm/README.md）。
//   - 12 = `0012_probe_rule_labels`（`probe_rules.labels` jsonb + shape CHECK + 种子回填）。
//     判据同上：探测面（规则 CRUD、worker 每 tick、条件投影的 labels 行源、states 列表）
//     全部读写这一列，head=11 的库上就是 42703。这是**请求路径**真的依赖新列。
//   - 13 = `0013_probe_threshold_contract`（删 `probe_rules.degraded_threshold` 与它的
//     双向 CHECK）。判据比 expand 强一档：`CreateProbeRule`/`UpdateProbeRule` 显式绑定
//     整组列而不再绑 `degraded_threshold`，读面也不再投影它——真正的约束方向是
//     「**反向**」：新二进制在 head=12 的库上能跑，但会在 `db_contract < RequiredVersion`
//     上被启动门判 readonly。把 13 写进 `RequiredVersion` 的意义正是让 contract 成为
//     **强制前置**：先 `-migrate up -allow-contract`，再起新副本。
//   - 14 = `0014_price_cache_ttl`（`price_entries.cache_write_1h_per_m`）。判据同上：
//     ent client 恒带该列（定价快照装载/手工价读写的 price_entries SELECT 都展开全部
//     schema 列），head=13 的库一旦触达 price_entries 就 42703。缺它必须 fail-fast 成
//     ModeReadonly。注意 0001 冻结：本列不进 baseline（见
//     repository.PostBaselineColumns），只能靠本迁移补。
//   - 15 = `0015_usage_log_cache_ttl`（`usage_logs.cache_creation_1h_tokens` +
//     `price_cache_creation_1h_millis`）。usage_logs 是 0001 里的**分区父表**，列由
//     0015 + bootstrap-only 幂等 ALTER 提供（0003/err_logs 判例）。判据：usage 写入面
//     恒落这两列、读面（QueryUsages/日志 API）恒映射它们——head=14 的库上插入即
//     42703，这是请求路径真的读写新列，必须抬水位拦在启动期。
//     0014/0015 都是 contract(0011/0013) 之后的 expand ⇒ `DBContract` 停在 13、
//     `DBHead` 前进到 15；兼容判定 `db_contract == binary_contract` 仍成立（见 Verify）。
//     迁移号让位说明：本功能原编号 0012/0013 与远端已发布的 probe 迁移撞车，合并时
//     统一重编号为 0014/0015（内容不变）——迁移号全局串行，同一个 version 在 ledger
//     里只能对应一种 schema 变更。
//   - 16 = `0016_money_unit_scale`（**纯数据迁移**：金额最小单位 1e-5 USD → 1e-9 USD，
//     全部金额列原地 ×10000）。判据与前 15 条不同一档：它不改 schema，但**改了既有
//     数据的语义**——本二进制（S1 起）把 `users.balance` 等列按 1e-9 解读，head=15 的
//     库上这些列还是 1e-5 口径 ⇒ 读出来的余额/价格/成本全部是 **1/10000**。那是资损
//     级错误，所以必须拦在启动门（`db_head < 16` ⇒ readonly + 打印 run `-migrate up`），
//     不能靠运行期换算兜底（双单位并存会污染每一处聚合 SQL，spec §4 S2.6）。
//     这条迁移是**唯一**的单位升级动作：不允许进程内启动期回填，也不允许靠
//     `pricing sync` 重放替代（手工价 `source='manual'` 永不被覆盖、落榜模型不更新）。
//     发布顺序：`replicas=0` → 等 ≥20s（discovery keyTTL）→ `-migrate up`（preflight
//     拒绝活跃 member）→ 恢复副本，见 deploy/helm/README.md 与 internal/db/migrate/AGENTS.md。
//   - 17 = `0017_org_policy`（`organizations` / `org_members` /
//     `org_group_assignments` 三张表，组织政策轴）。判据与 7/8/9 同型：三张表是
//     raw SQL 面（**不建 ent 实体**），ent 自动迁移看不到它们 ⇒ 水位是唯一保证。
//     请求路径的倍率装载在**启动装配期**无条件读 `org_group_assignments` /
//     `org_members`（billing 的政策域**只在 `ReloadMultipliers` 里装载**：装配期
//     显式调一次，此后由 KindMultipliers 失效触发；既有的 Reload 按 spec §10 不查
//     org SQL）。head<17 的库上就是 42P01 ⇒ 政策域装载失败 ⇒ 沿用空政策视图 ⇒
//     组织专属倍率静默失效（用户覆盖与组默认还在，症状是「配了组织倍率但一点效果
//     没有」）。因此必须启动门拦成 readonly，而不是运行期静默降级。
//     0017 是 0013 contract 之后的连续 expand ⇒ `DBContract` 仍停在 13、`DBHead`
//     前进到 17；兼容判定 `db_contract == binary_contract` 不变（见 Verify）。
//   - 18 = `0018_usage_log_payer`（`usage_logs.payer_kind` / `payer_id` 两列 +
//     一条合并的 NOT VALID CHECK；spec 2026-12-12-org-shared-balance §4.3，P2）。
//     判据与 4/5/6/14 同型（ent client 恒带该列）：usage_logs 是 0001 的分区父表，
//     列由 0018 + bootstrap-only 幂等 ALTER 提供；ent 生成的 UsageLog 实体的 SELECT
//     展开**全部** schema 列 ⇒ head<18 的库上 QueryUsages / 任何 ent UsageLog 查询
//     都是 42703（写面 buildUsageLogCreate 显式 SetNillable 两列，P2 值为 nil ⇒
//     列不落库 = NULL）。这是请求路径真的依赖新列，必须在启动期拦成 readonly。
//     0018 同样是 0013 contract 之后的连续 expand ⇒ `DBContract` 仍停在 13、
//     `DBHead` 前进到 18；兼容判定 `db_contract == binary_contract` 不变（见 Verify）。
//     两列在 P2 恒 NULL（组织付款决议 P3 才接线）；结算侧的用户两车道已按
//     `payer_kind IS NULL` 正面白名单取批——滚动窗口内 P2 实例只会让 org 行滞留
//     未结算（不会错扣到成员个人余额），见 spec §14 残余风险。
//   - 19 = `0019_org_funds`（`org_wallets` / `org_balance_logs` 两表 +
//     `org_members` 的付款开关/额度四列 + 组织车道部分索引；spec
//     2026-12-12-org-shared-balance §4.4，P3）。判据与 7/8/9/17 同型：两表是 raw
//     SQL 面（**不建 ent 实体**），ent 自动迁移看不到它们 ⇒ 水位是唯一保证。请求
//     路径真的读写这些结构：资金域装载器（`LoadOrgFunds` / `LoadOrgWallets`）在
//     启动装配期无条件读两表与四个新列（此后 10s 独立循环 + KindMultipliers
//     触发）；credit/debit/write_off 与 admin 资金面写两表；org 结算车道写
//     `org_wallets` / `org_balance_logs` / 成员额度列。head<19 的库上就是
//     42P01/42703 ⇒ 必须启动门拦成 readonly。
//     本条迁移**不再对 usage_logs 取 AccessExclusive**：只做 0018 的
//     `VALIDATE CONSTRAINT`（第一条语句，独立事务只持 ShareUpdateExclusive）+
//     一个部分索引。0019 同样是 0013 contract 之后的连续 expand ⇒ `DBContract`
//     仍停在 13、`DBHead` 前进到 19；兼容判定 `db_contract == binary_contract`
//     不变（见 Verify）。
//   - 20 = `0020_org_invites`（`org_invites` / `org_audit_log` 两表 + 三个索引；
//     spec 2026-12-12-org-shared-balance §4.5，P4）。判据与 7/8/9/17 同型：两表是
//     raw SQL 面（**不建 ent 实体**），ent 自动迁移看不到它们 ⇒ 水位是唯一保证。
//     请求路径真的读写这些结构：`/api/user/org/invites*` 与
//     `/api/user/me/invitations*` 读写 `org_invites`；转账/成员软删/额度重置/
//     组织改名在事务内写 `org_audit_log`（审计行是资金命令的唯一 actor 事实）。
//     head<20 的库上就是 42P01 ⇒ 必须启动门拦成 readonly。
//     0020 同样是 0013 contract 之后的连续 expand ⇒ `DBContract` 仍停在 13、
//     `DBHead` 前进到 20；兼容判定 `db_contract == binary_contract` 不变（见 Verify）。
//   - 21 = `0021_org_reports`（`usage_org_group_hourly` 组织×分组×UTC 小时桶 +
//     `org_balance_logs` / `org_audit_log` 的普通 `(org_id)` 索引；
//     spec 2026-12-12-org-shared-balance §4.1 / §12-P5）。
//     判据与 7/8/9/17/19/20 同型：新表是 **raw SQL 面（不建 ent 实体）**，ent 自动
//     迁移看不到它 ⇒ 水位是唯一保证。请求路径真的读写它：组织用量报表
//     （admin `/organizations/{id}/usage/by-group`、owner `/api/user/org/usage`）读
//     `usage_org_group_hourly`，head<21 的库上就是 42P01 ⇒ 必须启动门拦成 readonly。
//     写入方是 stats-agg worker（每周期聚合，与水面无关；本迁移**也**只加对象）。
//     `usage_org_group_hourly` **按天分区**（PARTITION BY RANGE (bucket_time)；P5 fix
//     round1 F1）：保留期由 retention worker 按 `usage.stats_retention_days` DROP
//     过期日分区（O(1)，与 usage_stats/usage_entity_stats 同一循环）——非分区 +
//     有界 DELETE 的旧方案删除吞吐只有 12 万行/天，约 50 个满活跃组织处饱和。
//     迁移只建**父表**，日分区由启动/迁移后的 `EnsurePartitionsAtVersion` 预建
//     （父表已登记 `partPartitionedParents` 与 `catalog.PartitionParents`）。
//     两个索引只影响查询延迟，
//     但**随表一起**抬水位（同一条迁移）：报表是请求路径的一部分，缺表的后果是 42P01。
//     0021 同样是 0013 contract 之后的连续 expand ⇒ `DBContract` 仍停在 13、
//     `DBHead` 前进到 21；兼容判定 `db_contract == binary_contract` 不变（见 Verify）。
//     （0022_wallet_active_grant_index 在此之后把 `DBHead` 推到 22，但**不抬
//     `RequiredVersion`**：它只加一条 temp_balances 的未过期正额部分索引（钱包「可花」
//     装载的单 SQL 路径），缺了只是该查询慢，不是请求路径的 42P01/42703——水位仍 21。）
//   - 23 = `0023_subscription_core`（订阅制地基：`subscription_plans` /
//     `subscriptions` / `subscription_cycles` / `subscription_events` 四张表 +
//     `orders` 的 kind/subscription_id/cycle_index/segment 四列 + 索引/CHECK/部分唯一）。
//     判据与 7/8/9/17/19/20/21 同型：四张表是 **raw SQL 面（不建 ent 实体）**——0001
//     baseline 是 ent 生成物，给它加表会重写 0001 ⇒ checksum 漂移 ⇒ 已应用库 NotReady
//     （见 0023 up 文件头）。D2 起请求路径真的读写这四张表与 orders 的四列
//     （套餐 CRUD、订阅管理面、用户面、发放/收口、sweep worker），head<23 的库上就是
//     42P01/42703 ⇒ 必须启动门拦成 readonly。0023 是 0013 contract 之后的连续 expand
//     ⇒ `DBContract` 仍停在 13、`DBHead` 前进到 23；兼容判定
//     `db_contract == binary_contract` 不变（见 Verify）。`needsZeroInstances()` 不变
//     （`{16}`：0023 是纯 DDL、无数据回填、无需停机滚升）。
//   - 24 = `0024_subscription_contract`（契约步：`temp_balances → users` 外键改
//     ON DELETE CASCADE + `orders` 的两条部分唯一 + 一条同槽部分索引）。
//     **不抬 `RequiredVersion`**（仍 23）：0024 只收紧约束、不加表/列，head=24 的二进制在
//     head=23 / contract=13 的库上**静默** serve，两条判据分开读——head 闸门是
//     `db_head < RequiredVersion`，`db_head(23) >= 23` 通过（`db_head(23) <
//     binary_head(24)` 本身**不**判 readonly，head=22 才 readonly）；contract 闸门
//     只拦 `db_contract > binary_contract`，`db_contract(13) < binary_contract(24)`
//     不触发收缩判定，且 `db_head` 不超前 `binary_head` ⇒ **静默** serve，连
//     expand-only WARN 都不打。反过来**旧二进制**（`BinaryContract` 停在 0013 = 13）
//     在 24 库上会被判 readonly（`db_contract(24) > binary_contract(13)`）——
//     非对称只朝一个方向，发布顺序见 `deploy/helm/README.md`。`DBContract` 因此
//     **前进到 24**（第一条 0013 之后的 contract）：`DBContract` 与 `DBHead` 在这个
//     版本上恰好都是 24，那只是巧合——判据仍是 `db_contract == binary_contract`，
//     下一个 expand 版本会让两者重新分叉。
//     `needsZeroInstances()` 仍 `{16}`：0024 不是数据缩放（`decide_test.go` 要求停机
//     清单里的版本必须是 **expand** 阶段，而 contract 的闸门是 `-allow-contract`）。
//   - 25 = `0025_account_egress`（expand）：ent 查询账号时会读 additional_proxy_ids 和
//     bps_auth_epoch，head<25 会报 42703。contract 仍为 24；旧实例不认识尾项与独立
//     凭据代际，需停机切换。
//   - 26 = `0026_stream_observation`（expand）：ent 查询 err_logs 时读取三列流式观测，
//     head<26 会报 42703。旧写者三列均为 NULL，不变更 contract 或停机清单。
//   - 27 = `0027_order_checkout_expiry`（expand）：ent 与订阅订单查询都读取
//     orders.checkout_expires_at，head<27 会报 42703。既有订单仍为 NULL。
//   - 28 = `0028_account_reentry`（expand）：账号读取需要 quota_unblocked_at_delete，
//     全集装载需要 account_set_watermark。旧实例仍会原地复活账号，不能混跑。
//   - 29 = `0029_order_admin_actions`（expand）：管理订单详情和人工操作依赖这张 raw 表。
//     旧实例允许无口令强关，升级期间必须暂停管理订单写入，见 deploy/helm/README.md。
//
// 「保留期要删 attempt_logs 的分区」**不算**依赖新结构：少删一张不存在的表只是
// 清理少一项，请求路径不会崩。水位只跟着**请求路径**真正读写的表/列走——所以
// 0003 的写点（往 attempt_logs 写、往 err_logs 写 ordinal）落地之后，这个水位
// 才名副其实。
//
// 将来某个二进制读了新迁移建的列，它必须把这行改成那一版，否则
// `db_head < RequiredVersion` 的库会被误判成「可服务」，然后在查询里报 42703。
const RequiredVersion int64 = 29

// LegacyFixture 是「老路径建出来的 schema」冻结快照的文件名（testdata/legacy 下）。
// 它不是内嵌资源：只在 PG 用例里由 database/sql 直接执行，不进二进制。
const LegacyFixture = "aba8042e.sql"

// Snapshot 返回内嵌的静态指纹快照（testdata/<tag>.catalog.txt）。tag 是四位版本号：
//   - "0001" 是 0001 单独建出来的老库基线（legacy 收养用）；
//   - "0002" 是 0002 跑到 head 的形状（0001 + 身份组索引拆分，用户那条独立迁移）；
//   - "0003" 是 0003 跑完时的历史冻结 shape（0001 + 0002 + 0003）；
//   - "0004" 是 0004 跑完时的历史冻结 shape（0001 + 0002 + 0003 + 0004）；
//   - "0005" 是 0005 跑完时的历史冻结 shape（0001 + 0002 + 0003 + 0004 + 0005）；
//   - "0006" 是 0006 跑完时的历史冻结 shape（0001 + 0002 + 0003 + 0004 + 0005 + 0006）；
//   - "0007" 是 0007 跑完时的历史冻结 shape（0001 … + 0007，probe_rules 两表）；
//   - "0008" 是 0008 跑完时的历史冻结 shape（0001 … + 0008，probe 观测事实列与 account_conditions）；
//   - "0009" 是 0009 跑完时的历史冻结 shape（0001 … 0009，含 group_price_overrides 两表）；
//   - "0010" 是 0010 跑完时的历史冻结 shape（0001 … 0010，probe_rules.degraded_threshold）；
//   - "0011" 是 0011 跑完时的历史冻结 shape（0001 … 0011，contract 之后的 probe 面）；
//   - "0013" 是 0013 跑完时的历史冻结 shape（0001 … 0013，labels 落库 + 阈值列已被
//     contract 删除）。0012 没有独立快照：它是纯 expand，形状由 0013 的历史快照反向
//     覆盖（0013 的 down 链回到 0012 时按 atExpand12 运行期捕获比对，见 runner_pg_test.go）。
//   - "0016" 是 0016 跑完时的历史冻结 shape，与 "0015" **逐字节相同**：0016 是纯数据
//     迁移（金额最小单位 1e-5 USD → 1e-9 USD，全部金额列原地 ×10000），不产生任何
//     DDL 对象。两个文件都必须在——「0016 与 0015 逐字节相同」本身就是它的判据（有人
//     往 0016 里混进一条 ALTER，这里立刻红）。
//   - 组织功能迁移 0017_org_policy / 0018_usage_log_payer / 0019_org_funds /
//     0020_org_invites **没有独立快照**：它们是尚未随任一发布冻结的连续 expand，中间
//     形状由 runner_pg_test 的 `Up(Target:17..20)` 运行期捕获、down 链按捕获的形状比对；
//     只有当过 head 的版本才有快照。
//   - "0021" 是上一版 head 的历史 shape（0001 … 0021：0021 的组织报表面
//     usage_org_group_hourly 的**分区父表**（relkind=p，PARTITION BY RANGE
//     (bucket_time)，不含具体日分区——分区实例走 Dynamic 视图）+
//     org_balance_logs_org_id / org_audit_log_org_id 两个 `(org_id)` 索引）。
//   - "0022" 是上一版 head 的历史 shape（0001 … 0022：在 0021 之上只多一条
//     temp_balances 未过期正额部分索引 tempbalance_active_grant =
//     (user_id) INCLUDE (expires_at, amount) WHERE amount > 0）。
//   - "0023" 是上一版 head 的历史 shape（0001 … 0023：在 0022 之上多订阅制四表
//     `subscription_plans` / `subscriptions` / `subscription_cycles` /
//     `subscription_events`（含两条部分唯一索引与五个普通索引）与 `orders` 的
//     kind/subscription_id/cycle_index/segment 四列 + 三条 CHECK + 一条 FK +
//     一条 (kind, status, created_at) 索引）。
//   - "0024" 是上一版 head 的历史 shape（0001 … 0024：在 0023 之上把
//     `temp_balances → users` 外键改成 ON DELETE CASCADE，并给 `orders` 加两条部分唯一
//     （orders_one_pending_subscription_per_user / orders_one_pending_segment）与一条
//     部分索引 orders_subscription_slot）。这是**第一份记录 contract 之后形状的 head
//     快照**：它比 0023 快照少了旧外键定义、多了三条索引——逐字节比对因此是「契约真的
//     落地」的机械证据。
//   - "0025" 是历史 shape：accounts 新增出口尾项与 BPS 凭据代际列和约束。
//   - "0026" 是历史 shape：err_logs 新增三列可空流式观测。
//   - "0027" 是历史 shape：orders 新增可空的 checkout_expires_at。
//   - "0028" 是历史 shape：账号删除时额度证明、账号集合水位与活号 id 部分索引。
//   - "0029" 是当前 head：人工订单凭证表及其约束、索引。
func Snapshot(tag string) (catalog.Manifest, error) {
	body, err := snapshotFS.ReadFile(path.Join("testdata", tag+".catalog.txt"))
	if err != nil {
		return catalog.Manifest{}, fmt.Errorf("migrate: snapshot %q: %w", tag, err)
	}
	return catalog.Manifest{Static: string(body)}, nil
}

// ErrDestructiveDenied 是 Down 未显式允许破坏性操作时的拒绝原因。
var ErrDestructiveDenied = errors.New("migrate: down is destructive and requires explicit AllowDestructive (CLI: -migrate down -allow-destructive)")

// ErrAdoptedBaseline 是 origin='adopted' 的版本被要求 down 时的拒绝原因。
var ErrAdoptedBaseline = errors.New("migrate: adopted baseline versions can never be rolled back")

// Result 是一次 Up 的结果。
type Result struct {
	// From 是执行前的最高已应用版本（0 = 空账本）。
	From int64
	// To 是执行后的最高已应用版本。
	To int64
	// Applied 是按序实际执行的版本。
	Applied []AppliedMigration
}

// AppliedMigration 是一个已应用的版本。
type AppliedMigration struct {
	Version     int64
	Name        string
	Phase       string
	Origin      string
	Checksum    []byte
	AppliedAt   string
	ExecutionMS int
}

// DownOptions 是 Down 的闸门（默认全部关闭）。
type DownOptions struct {
	// AllowDestructive 必须显式置 true——down 会 DROP 掉 up 建的东西（数据随之丢弃）。
	AllowDestructive bool
}

// DownResult 是一次 Down 的结果。
type DownResult struct {
	// Rolled 是按序实际回滚的版本（由新到旧）。
	Rolled []AppliedMigration
	// SQL 是每一步执行的 down 文件内容（供 CLI 打印后 WARN）。
	SQL []string
	// Head 是回滚后库里剩下的最高已应用版本（0 = 账本已空）。
	//
	// 它与 Rolled 不是冗余：调用方要回答的问题是「这次回滚把这个库留在哪一版」，
	// 而答案不需要再查一次库——同一把锁内刚读过的账本减去 Rolled 就是它。
	Head int64
}

// NeedsReadonlyWarning 报告回滚后的库是否低于本二进制**真正依赖**的版本水位
// （RequiredVersion，spec §2.13）。为 true 时，随后的启动门会把这个库判成
// ModeReadonly：进程活着、业务写面全拒。
//
// 为什么这个判断留在**这个包**里：判据 `head < RequiredVersion` 的唯一定义就在
// Decide（同一个文件、同一个常量）。放到 CLI 里重述一次，就多出一处会在提水位时
// 忘记同步的真相；而放进 DownResult 让调用方只负责"怎么说"，不负责"是不是"。
func (r DownResult) NeedsReadonlyWarning() bool {
	return r.Head < RequiredVersion
}

// ReadonlyReason 是人话版本的水位陈述（CLI 直接打印，不重述判据）。
func (r DownResult) ReadonlyReason() string {
	return fmt.Sprintf("schema head %d is behind this binary's required version %d", r.Head, RequiredVersion)
}

// LedgerStatus 是账本视图（Status 函数返回它）。
type LedgerStatus struct {
	Applied []AppliedMigration
	Pending []Migration
	// Mismatches 是「已应用但文件内容变了」的版本。
	Mismatches []ChecksumMismatch
}

// ChecksumMismatch 描述一个 checksum 不一致的已应用版本。
type ChecksumMismatch struct {
	Version int64
	Name    string
	// Recorded / Current 是 hex 编码的 sha256。
	Recorded string
	Current  string
}

// Verdict 是启动门需要的版本水位（spec §2.5）。
type Verdict struct {
	// BinaryHead / BinaryContract 是二进制内嵌迁移的最高版本 / 最高收缩版本。
	BinaryHead     int64
	BinaryContract int64
	// DBHead / DBContract 是库里已应用的最高版本 / 最高收缩版本。
	DBHead     int64
	DBContract int64
	// Ahead 是「已应用、但本二进制没有」的版本（> BinaryHead）。这是 k8s 回退
	// 场景下的正常状态（expand-only 保证旧二进制能跑新库），所以它是 WARN 而不是
	// 问题。低于 BinaryHead 的未知版本仍是问题（有人删了迁移）。
	// ⚠ 含停机型数据迁移（如 0016 的单位缩放）时「expand-only」不成立，但那在本层
	// 判不出来也救不了：见 Decide 的注释。
	Ahead []int64
	// Problems 非空表示不可服务（缺版本、收缩超前、checksum 不一致、未知版本）。
	Problems []string
}

// Compatible 表示按 expand-only 承诺可以服务当前库。
func (v Verdict) Compatible() bool { return len(v.Problems) == 0 }

// 进程级服务模式（spec §2.6）：readOnly 只由 Verify 决定，不由配置开关决定。
const (
	// ModeServe 正常服务（含「库比二进制新、contract 水位相同」的 WARN 态）。
	ModeServe = "serve"
	// ModeReadonly 不可服务：进程存活但业务/写面全拒（NotReady，不是 CrashLoop）。
	ModeReadonly = "readonly"
)

// Decision 是启动门的判定：Mode + 人话原因 + 需要 WARN 的兼容态说明。
type Decision struct {
	Mode string
	// Reason 非空 = 不可服务的原因（逐条拼接，含下一步该做什么）。
	Reason string
	// Warnings 是可以服务但必须被看见的兼容态（库比二进制新）。
	Warnings []string
}

// Ready 表示可以服务。
func (d Decision) Ready() bool { return d.Mode == ModeServe }

// Decide 把 Verify 的水位折成进程级模式（spec §2.5）：
//
//	db_head < RequiredVersion            ⇒ readonly（缺本二进制必需的列/表）
//	contract 水位超前 / checksum 漂移     ⇒ readonly（收缩已发生，本二进制真不兼容）
//	db_head > binary_head，contract 相同 ⇒ serve + WARN（k8s 回退靠这条）
//	  这条 WARN 只对**纯 expand** 成立；停机型数据迁移（0016 的单位缩放）不在此列，
//	  而代码层无法补救（旧二进制不含该迁移的知识）⇒ 见下面 Decide 里的注释与
//	  deploy/helm/README.md 的「Rollback prohibition」
//	相等                                 ⇒ serve
//
// 迁移永不在这里执行：本函数只判「能不能服务」。
func Decide(v Verdict) Decision {
	var reasons []string
	if v.DBHead < RequiredVersion {
		reasons = append(reasons, fmt.Sprintf(
			"database schema head %d is behind this binary's required version %d: run `c3api -migrate up`",
			v.DBHead, RequiredVersion))
	}
	reasons = append(reasons, v.Problems...)
	d := Decision{Mode: ModeServe}
	if len(reasons) > 0 {
		d.Mode = ModeReadonly
		d.Reason = strings.Join(reasons, "; ")
		return d
	}
	if v.DBHead > v.BinaryHead {
		// 注意：判据是「纯 expand」——本函数**不**排除停机型数据迁移（0016 这类）。
		// 为什么不做代码层信号：旧二进制不含未来迁移的知识（它连 needsZeroInstances
		// 这个概念都没有），任何在这里写的判断都只对本分支之后的二进制生效，救不了
		// 已经跑在错单位数据上的那一版。唯一的防线是发布/回滚顺序，写在
		// deploy/helm/README.md 的「Rollback prohibition」与 internal/db/migrate/AGENTS.md。
		// （本分支起的二进制会给这条 WARN 附带 db_head/binary_head/binary_required 字段，
		// 便于事故中 grep；旧二进制只打 WARN 那一行 + detail。）
		d.Warnings = append(d.Warnings, fmt.Sprintf(
			"database schema head %d is ahead of this binary's head %d (contract watermarks equal: %d); serving on the expand-only guarantee",
			v.DBHead, v.BinaryHead, v.DBContract))
	}
	return d
}

// AdoptOptions 是 baseline 收养的参数（spec §2.8）。
type AdoptOptions struct {
	// Snapshot 是已知发布版本的指纹 tag（"0001" 老库基线、"0002" 0002 head、
	// "0003" … "0028" 历史冻结、"0029" 当前 head；停机清单里的版本不可收养；"0012"/"0014" 与
	// "0017"…"0020" 不冻结快照文件，中间形状由 runner_pg_test 的
	// `Up(Target:…)` 捕获）：账本空 + 有 schema 时，当前 catalog
	// 必须与该快照逐对象相等。
	Snapshot string
	// SchemaVersion 是 settings.schema_version 的期望值。非空且库里存了别的值
	// 即判定「账本丢失」并拒绝。
	SchemaVersion string
	// Tolerate 是「已知且可解释的静态差异」白名单：每一项必须是**一条完整的
	// 规范化指纹行**（与 catalog.Manifest.Lines 的字节逐字相等），比较用 `==`。
	// 一行 = 一个完整对象（表 / 列 / 约束 / 索引 / sequence / enum），所以
	// 「同名但 type/validated/def 不同」是另一行，命中不了白名单——不能靠名字
	// 冒充成兼容基线。它**只**放宽「库里多出的行」；基线对象缺失永远算错
	// （库不是这个版本的指纹）。命中项会回显在 AdoptResult.Tolerated，不允许
	// 静默通过。
	Tolerate []string
}

// LegacyTolerances 是「老路径独有、0001 尚未收敛」的已知结构差异。
//
// 目前只有一条：`price_variants_effect_at_least_one_v2` CHECK 由启动期
// `EnsurePriceVariantsEffectCheck`（DO $$ 块）创建，spec §3 明确把「price_variants
// CHECK 收敛进 0001」留到后续批次。收养老库时把它作为**显式**白名单传入。
//
// 这里写的是 catalog 规范化后的整行（pg_get_constraintdef 原文），name/type/
// validated/def 全参与比较：同名约束只要定义差一个字符就是另一行，Adopt 会把它
// 当漂移拒绝。跨 PG major 若 pg_get_constraintdef 的措辞变了，这一条会显式变红，
// 逼人重新审一次白名单——这是有意的（宁可要求人确认，也不静默接受不同定义）。
var LegacyTolerances = []string{
	`constraint|price_variants|name=price_variants_effect_at_least_one_v2|type=c|validated=true|def=CHECK (((mult_bp IS NOT NULL) OR (set_input_per_m IS NOT NULL) OR (set_output_per_m IS NOT NULL) OR (set_cache_read_per_m IS NOT NULL) OR (set_cache_creation_per_m IS NOT NULL) OR (set_price_per_call IS NOT NULL) OR (set_img_in_tok_per_m IS NOT NULL) OR (set_img_out_tok_per_m IS NOT NULL) OR (set_price_per_image IS NOT NULL)))`,
}

// AdoptResult 是收养结果。
type AdoptResult struct {
	// Adopted 是按序记为 applied 的版本（≤ 快照版本）。
	Adopted []AppliedMigration
	// Tolerated 是命中 AdoptOptions.Tolerate 的实际差异行（调用方必须打印）。
	Tolerated []string
}

// UpOptions 是 Up 的参数。
type UpOptions struct {
	// Target 是要升到的最大版本；<= 0 表示 Head。
	Target int64
	// AllowContract 允许执行 contract 阶段。缺省拒绝：contract 是不可逆收缩
	// （DROP TABLE / DROP COLUMN、数据随之丢弃），不能因为「Head 含它」就自动跑。
	AllowContract bool
}

// Up 把库升到 opts.Target（<= 0 表示 Head）。
//
// contract 阶段默认拒跑：任何待应用的 contract 都会让整个 up 在**写入之前**被拒，
// 并一次性列出全部被挡版本（见 UpOptions.AllowContract）。
func Up(ctx context.Context, db *sql.DB, opts UpOptions) (Result, error) {
	return UpFS(ctx, db, nil, opts)
}

// UpFS 是 Up 的「可注入迁移集」版本（fsys == nil ⇒ 内嵌迁移集，与 Up 等价）。
//
// 它存在只为造证据：生产迁移集当前**全是 expand**（0001/0002/0003/0004），而「contract 阶段
// 默认拒跑、且拒绝发生在任何写入之前」这条 CLI 级契约必须有一条真的 contract
// 迁移才能演出来。生产路径恒走 Up，命令行也只在拿不到内嵌集时才用本变体。
func UpFS(ctx context.Context, db *sql.DB, fsys fs.FS, opts UpOptions) (Result, error) {
	if fsys == nil {
		fsys = migrationFS
	}
	return newRunner(db, fsys, LockOptions{}).up(ctx, opts)
}

// Down 回滚**最后一个**已应用版本（必须显式 AllowDestructive）。
//
// 只有一步：没有 steps 参数，也没有「一次回滚多条」的路径——生产不该有这条路
// （spec §2.9 的闸门装在「会不会毁数据」上，而多步回滚把一次误操作放大成多次）。
func Down(ctx context.Context, db *sql.DB, opts DownOptions) (DownResult, error) {
	return newRunner(db, migrationFS, LockOptions{}).down(ctx, opts)
}

// Status 返回账本视图。
func Status(ctx context.Context, db *sql.DB) (LedgerStatus, error) {
	return newRunner(db, migrationFS, LockOptions{}).status(ctx)
}

// Inspect 返回当前库的结构指纹（catalog dumper）。
func Inspect(ctx context.Context, db *sql.DB) (catalog.Manifest, error) {
	return catalog.Dump(ctx, db)
}

// Verify 计算启动门四态所需的水位，不改变任何东西。
func Verify(ctx context.Context, db *sql.DB) (Verdict, error) {
	return newRunner(db, migrationFS, LockOptions{}).verify(ctx)
}

// needsZeroInstances 是「必须先把所有实例缩到 0 才能应用」的版本清单。
// 0025 加列虽属 expand，旧实例却只会使用首项、按 K 查找 BPS 凭据，不能混跑。
//
// 为什么是代码常量而不是从迁移文件头推断：与 RequiredVersion 同一条纪律——「这条
// 迁移要求在线实例数为 0」不是 schema 的形状，把它编码进文件名/SQL 注释只会多出一处
// 需要同步的真相；它必须与迁移实现同一处被评审。
//
// 为什么 0016 在内：它把**每一个金额列**原地 ×10000，而混合版本窗口不可事后区分
// （旧二进制把新单位读成 ×10000 的余额、新二进制把旧单位读成 1/10000）。Redis 心跳
// member 不带版本（discovery.go 的 hostname-pid-nonce），所以「有没有别人在跑」是
// 唯一可判的前置条件，由 cmd/server 的 `-migrate up` preflight 读 Redis 判定。
//
// 新增一条这样的迁移 = 在这里加一行 + 在 cmd/server/migrate_preflight.go 写明理由；
// TestNeedsZeroInstances 会钉住「清单里的版本真的存在、且不高于 head」。
func needsZeroInstances() []int64 { return []int64{16, 25, 28} }

// NeedsZeroInstances 返回「必须先把实例缩到 0 才能应用」的版本清单（拷贝，防调用方
// 改到内部清单）。给 `-migrate up` 的 preflight 用（cmd/server）。
func NeedsZeroInstances() []int64 { return append([]int64(nil), needsZeroInstances()...) }

// Adopt 把「账本空 + 已有 schema」的库收养为 baseline 版本。
func Adopt(ctx context.Context, db *sql.DB, opts AdoptOptions) (AdoptResult, error) {
	return newRunner(db, migrationFS, LockOptions{}).adopt(ctx, opts)
}

// loadMigrations 解析 fs 里的迁移文件对，按版本升序返回。
func loadMigrations(fsys fs.FS) ([]Migration, error) {
	entries, err := fs.ReadDir(fsys, migrationDir)
	if err != nil {
		return nil, fmt.Errorf("migrate: read %s dir: %w", migrationDir, err)
	}
	byVersion := make(map[int64]*Migration, len(entries))
	for _, entry := range entries {
		name := entry.Name()
		var file string
		switch {
		case strings.HasSuffix(name, upSuffix):
			file = upSuffix
		case strings.HasSuffix(name, downSuffix):
			file = downSuffix
		default:
			return nil, fmt.Errorf("migrate: %s: unexpected file name (want NNNN_name.up.sql or .down.sql)", name)
		}
		stem := strings.TrimSuffix(name, file)
		version, migrationName, ok := parseStem(stem)
		if !ok {
			return nil, fmt.Errorf("migrate: %s: want NNNN_name%s", name, file)
		}
		body, err := fs.ReadFile(fsys, path.Join(migrationDir, name))
		if err != nil {
			return nil, fmt.Errorf("migrate: read %s: %w", name, err)
		}
		m := byVersion[version]
		if m == nil {
			m = &Migration{Version: version, Name: migrationName, Phase: phaseOf(migrationName)}
			byVersion[version] = m
		} else if m.Name != migrationName {
			return nil, fmt.Errorf("migrate: version %d has two names: %q and %q", version, m.Name, migrationName)
		}
		// 规范化后再使用：**执行的内容与 checksum 覆盖的内容必须是同一串字节**
		// （否则「记账的 checksum」与「跑过的 SQL」是两个真相）。
		canonical := canonicalSQL(body)
		if file == upSuffix {
			m.UpSQL = string(canonical)
			sum := sha256.Sum256(canonical)
			m.Checksum = sum[:]
		} else {
			m.DownSQL = string(canonical)
		}
	}
	out := make([]Migration, 0, len(byVersion))
	for _, m := range byVersion {
		out = append(out, *m)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Version < out[j].Version })
	return out, nil
}

// canonicalSQL 把迁移文件字节规范化为「与编辑器/检出设置无关」的形态：
//   - 去 UTF-8 BOM（Windows 编辑器与 PowerShell 重定向常带）；
//   - CRLF / 单独 CR 统一成 LF（core.autocrlf、CRLF 检出会让原始字节变、SQL 语义不变）。
//
// 只做这两件事：任何更强的重写（去尾随空格、改大小写）都会让「文件内容」与
// 「实际执行内容」不再一致，进而让 checksum 不再能证明跑过什么。
func canonicalSQL(body []byte) []byte {
	body = bytes.TrimPrefix(body, []byte{0xEF, 0xBB, 0xBF})
	if !bytes.ContainsRune(body, '\r') {
		return body
	}
	normalized := bytes.ReplaceAll(body, []byte("\r\n"), []byte("\n"))
	return bytes.ReplaceAll(normalized, []byte("\r"), []byte("\n"))
}

// parseStem 拆 `NNNN_name`（四位数字版本前缀）。
func parseStem(stem string) (version int64, name string, ok bool) {
	head, tail, found := strings.Cut(stem, "_")
	if !found || len(head) != 4 || tail == "" {
		return 0, "", false
	}
	version, err := strconv.ParseInt(head, 10, 64)
	if err != nil || version <= 0 {
		return 0, "", false
	}
	return version, tail, true
}

func phaseOf(name string) string {
	if strings.HasSuffix(name, "_contract") {
		return PhaseContract
	}
	return PhaseExpand
}

// forbiddenSQLPattern 是**所有 phase** 都禁的构造（spec §2.4 的兜底 lint）：
//   - `DO $$…$$` 让 lint 出现盲区；
//   - `CREATE INDEX CONCURRENTLY` 与「单事务」互斥（实测 cannot run inside a transaction block）。
var forbiddenSQLPattern = regexp.MustCompile(`(?i)\bDO\s*\$|CREATE\s+INDEX\s+CONCURRENTLY`)

// expandForbiddenSQLPattern 是 expand 阶段**额外**禁止的收缩动作。contract 阶段
// 存在的意义就是收缩（删旧表/旧列），所以它只对 PhaseExpand 生效——contract 的
// 破坏性由 AllowDestructive 与 contract 水位闸门把关，不由文本 lint 把关。
// 未知 phase 按 expand 从严（fail-closed）。
var expandForbiddenSQLPattern = regexp.MustCompile(`(?i)\bDROP\s+(?:TABLE|SCHEMA)\b|\bTRUNCATE\b`)

// commentLineRE 去掉行注释，避免注释里的字样被误判（down 文件头就有 ROLLBACK DROPS）。
var commentLineRE = regexp.MustCompile(`(?m)^\s*--.*$`)

// validateSQL 拒绝禁用构造：DO $$ 与 CREATE INDEX CONCURRENTLY 对所有 phase 生效；
// DROP TABLE|SCHEMA 与 TRUNCATE 是收缩动作，只在 expand 阶段被拒（contract 阶段
// 允许，见 expandForbiddenSQLPattern）。
func validateSQL(m Migration) error {
	body := commentLineRE.ReplaceAllString(m.UpSQL, "")
	if match := forbiddenSQLPattern.FindString(body); match != "" {
		return fmt.Errorf("migrate: %04d_%s.up.sql: forbidden construct %q (DO $$ / CREATE INDEX CONCURRENTLY are not allowed in any migration phase)",
			m.Version, m.Name, match)
	}
	if m.Phase != PhaseContract {
		if match := expandForbiddenSQLPattern.FindString(body); match != "" {
			return fmt.Errorf("migrate: %04d_%s.up.sql: forbidden construct %q in an expand migration (DROP TABLE/SCHEMA and TRUNCATE belong in a *_contract migration, guarded by AllowDestructive / the contract watermark)",
				m.Version, m.Name, match)
		}
	}
	return nil
}

// ensureControl 幂等创建账本表——它不属于任何迁移版本（由 runner 负责）。
func ensureControl(ctx context.Context, q execer) error {
	_, err := q.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS public.`+catalog.ControlTable+` (
	version bigint PRIMARY KEY,
	name text NOT NULL,
	checksum bytea NOT NULL,
	phase text NOT NULL,
	origin text NOT NULL,
	applied_at timestamptz NOT NULL,
	execution_ms int NOT NULL
)`)
	if err != nil {
		return fmt.Errorf("migrate: create %s: %w", catalog.ControlTable, err)
	}
	return nil
}

// execer 是 *sql.DB / *sql.Tx 的公共子集。
type execer interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
}

func isMissingRelation(err error) bool {
	var sqlState interface{ SQLState() string }
	if errors.As(err, &sqlState) {
		return sqlState.SQLState() == "42P01"
	}
	return strings.Contains(err.Error(), "42P01")
}
