-- 0023_subscription_core.up.sql — 手写迁移（**非生成物**）。
--
-- 订阅制地基（设计 subscription-plans v11 §6.1/§6.2/§7.1/§7.2/§7.3；切片 D1）：
--   subscription_plans     套餐目录（可变、**只软删**）
--   subscriptions          一人一活跃订阅（当前条款 + 时间真值）
--   subscription_cycles    每周期一行（不可变的「这一期卖了什么」）
--   subscription_events    状态迁移审计（只增、带保留期）
--   orders                 追加 4 列（kind/subscription_id/cycle_index/segment）+ 一条窗口索引
--
-- # 为什么是手写 SQL（而不是 ent schema）
--
-- `0001_baseline` 是 ent 生成物（`internal/db/migrate/gen` 的
-- `entmigrate.NewSchema(drv).WriteTo(...)`）：给 `internal/ent/schema` 新增表/列会**重写
-- 0001** ⇒ 已应用库的 checksum 漂移 ⇒ 启动门 NotReady。仓库先例是 raw SQL 面
-- （0007/0009/0017/0019/0020/0021 都是这样落地的），四张订阅表与 orders 的新列走同一条路；
-- 切片 D2 的 repository 用 driver/pool 的 raw SQL 读写它们（照 `org_repo.go`/`partition.go`）。
-- ⚠ 因此本迁移**不进** `internal/ent/**`，也不要为了让 ent 认识这些列去改
-- `repository.PostBaselineColumns()`（那是 0001 生成器的裁列清单）。
--
-- # 不变量（D2 写面必须遵守，DB 只兜一部分）
--
--   ① **`subscription_plans` 只软删（`deleted_at`），永不硬删。** 这是
--      `subscriptions.plan_id` / `subscription_cycles.plan_id` 用 NO ACTION 外键的**前提**：
--      套餐行一旦被硬删，历史订阅/周期行就会 23503（或被迫级联改写历史条款）。
--      写面（D2）不得提供硬删入口——「删除套餐」= `deleted_at = now()`，存量订阅按已记录
--      条款继续（条款在 `subscriptions`/`subscription_cycles` 上是快照）。
--   ② 周期行的 `group_id` / `grant_temp_balance_id` **不建外键**：两列都是**条款/审计
--      快照**（不可变历史数据）。`groups` 硬删不得改写历史行；`temp_balances` 一侧则是
--      D9 的删用户路径：`temp_balances` 与 `subscriptions → subscription_cycles` 都按
--      CASCADE 走，NO ACTION 外键会 23503 挡住删用户，CASCADE 外键会误删审计周期行。
--      第三个**无外键**的引用列是 `order_id`：订单是**财务事实**，且订单删除不在产品
--      路径上（`orders` 不硬删，D9 删用户时也保留订单行、只由 `orders_subscription_fk`
--      断开关联）⇒ 既没有「父行消失留下悬空引用」的风险，也不必用级联/置空去改动财务
--      事实；周期 ↔ 订单的回溯走 `subscription_cycles_order_id` 这个部分唯一索引
--      （`WHERE order_id IS NOT NULL`，见 ③），不是外键。
--   ③ `subscription_cycles` 的 `(subscription_id, cycle_index, segment)` 唯一键是
--      **发放幂等闸门**（`INSERT … ON CONFLICT DO NOTHING RETURNING id`）；`order_id` 的
--      部分唯一是「一期一张付款单」的作用域。
--   ④ `subscriptions` 的部分唯一 `(user_id) WHERE status IN ('pending','active','grace')`
--      是「一人一活跃」（含排期未开始）的结构约束——放开多订阅只能走 `_contract` 删索引，
--      部分唯一索引不是 expand 变更。
--
-- # orders 的四列（为什么现在补 `segment`）
--
-- 设计 §6.1 的 `orders` 扩列清单原本只有 3 列，同时要求 0024 的两个部分唯一里有一个
-- `(subscription_id, cycle_index, segment)`——`segment` 缺列会让那条索引在 0024 才发现
-- 少一列（届时只能再加一条 expand 迁移补列）。本迁移**一次补齐 4 列**，0024 只需要建索引。
-- 0023 里 `orders` **只加列 + 普通索引**，**不加任何 UNIQUE**：既有表上的新 UNIQUE 索引
-- 是 `catalog.ExpandOnly` 判定的 tightening（`catalog.go` 的 ExpandOnly），只能随
-- `0024_subscription_contract` 落。
--
-- # 纯 expand（不需要停机、不需要 -allow-contract）
--
-- 只建新表/新列/新索引/新约束：既有表 `orders` 新增的是列（带 DEFAULT，PG 11+ 不重写
-- 表）、CHECK（`contype='c'`）、FK（`contype='f'`）与非唯一索引——`ExpandOnly` 只把
-- 已存在表上的**新 UNIQUE 索引**与 **UNIQUE/EXCLUDE 约束**判成收紧，这几类都不算
-- （stderr 记录的实测判据见 `internal/db/migrate/runner_pg_test` 的 at0022 → atHead 段）。
-- 既有代码在 D2 之前不读新表/新列 ⇒ 升级窗口安全；旧二进制跑 23 库走 expand-only 的
-- WARN+serve 路径（`migrate.Decide`）。
-- 四张表都是普通表 `relkind='r'`，**不**入 `catalog.PartitionParents` /
-- `repository.partPartitionedParents`（无日分区、无保留期 DROP 语义）；`subscription_events`
-- 的保留期清理是**有界 DELETE**（D2/切片 F），不是分区 DROP。
--
-- 金额列（`price`/`allowance`/`granted_amount`/`charged_amount`/`credit_discount`/
-- `unused_amount`）按**当前最小金额单位**解读（1 USD = 1e9 单位，`domain.MoneyUnitsPerUSD`；
-- 与 `usage_logs.cost`、`temp_balances.amount` 同口径）。本迁移只建表、无回填、无缩放。
-- `proration_bp` 是万分数（10000 = 整周期），**不是**金额。
--
-- # ⑤ 段在既有热表 `orders` 上的锁窗口（大库 runbook，照 0018:14-20、0019:40-43、
--   0022:24-31 的先例）
--
-- `orders` 是既有表，而迁移**逐条单事务**（`migrate.go` 包注释）⇒ ⑤ 段任何一句取到的
-- 最强锁都持到 COMMIT，这段时间里 `orders` 的读写都被压住：
--   - `ADD COLUMN … DEFAULT` 只改元数据（PG 11+ 把默认值存进 `pg_attribute`，不重写表），
--     但取 **ACCESS EXCLUSIVE**——⑤ 段第一句就是它，窗口从这里开始计时；
--   - 三条**带校验**的 CHECK（`orders_kind_check` / `orders_cycle_index_check` /
--     `orders_segment_check`）各做**一次全表扫描**（锁级别同 ACCESS EXCLUSIVE；写成
--     `NOT VALID` 只写目录、不扫表，锁级别一样但窗口几乎为零）；
--   - `orders_subscription_fk` 校验时再扫一遍 `orders`（实测取 SHARE ROW EXCLUSIVE，
--     同时对被引用的 `subscriptions` 取同一把锁——新表为空，代价可忽略）；
--   - `orders_kind_status_created_at` 是**非并发** btree（取 SHARE，堵写不堵读；但本事务
--     已握着 ACCESS EXCLUSIVE）。
-- 量级锚：0018 实测 1.2 亿行 ≈28 s/条全表校验扫描 ⇒ 本段 ≈ 4 次扫描（3 CHECK + 1 FK）
-- 加一次索引构建（`orders` 是事务表、不分区，规模通常远小于 `usage_logs`，别照搬
-- 0018 的秒数）。
--
-- 两条运维路线（**迁移正文保持这个简单版本**：不写 `NOT VALID` / `VALIDATE` /
-- `CONCURRENTLY`——`CONCURRENTLY` 被 `forbiddenSQLPattern` 拒在 up 正文之外，`VALIDATE`
-- 被 `Test0023UpDownSQLPinned` 的「纯 expand」判据拒；且 `VALIDATE` 与 `NOT VALID` 必须
-- 分在两个事务里才有意义）：
--
--   (a) 默认：把上面的窗口排进低峰变更，一次性升到 23；迁移 Job 的
--       `activeDeadlineSeconds` 按数据量调大（见 `deploy/helm/README.md`）。
--   (b) `orders` 已经很大时：把 ⑤ 段拆成**两条迁移**（0018 → 0019 的先例）——第一条
--       只落四列 + 三条 `ALTER TABLE public.orders ADD CONSTRAINT … CHECK (…) NOT VALID`
--       （只写目录、不扫表），索引带外预建
--
--         CREATE INDEX CONCURRENTLY orders_kind_status_created_at
--           ON public.orders (kind, status, created_at);
--
--       （`CONCURRENTLY` 不能在迁移事务里跑），再由下一条迁移在独立事务里
--       `VALIDATE CONSTRAINT`（实测只取 ShareUpdateExclusive，不堵读写）。
--       ⚠ 本文件**不是幂等文本**（既没有 `IF NOT EXISTS`，`ADD COLUMN`/`ADD CONSTRAINT`
--       也没法重放）：带外预建同名对象会让本迁移 42701 / 42710 / 42P07，所以 (b) 必须
--       落在**新的迁移文件**里，不能「先带外建、再跑本文件」。0018/0022 之所以能
--       「先带外建、再跑迁移」，正是因为它们用了 `NOT VALID` 与 `CREATE INDEX IF NOT
--       EXISTS`。
--
-- ⚠ 已应用迁移不可变；本文件一经合并即冻结（checksum 漂移会让二进制 NotReady）。
--
-- 回滚（0023_subscription_core.down.sql）：精确逆序——先拆 `orders` 的索引/约束/4 列，
-- 再按依赖倒序 DROP 四张新表（events → cycles → subscriptions → plans）。down 之后
-- catalog 必须**逐字节**回到 0022 的形状（`runner_pg_test` 的 0023 down 段按运行期捕获的
-- at0022 比较）；丢的是订阅事实（不是可重建的派生数据），down 之后新二进制按启动门
-- （`RequiredVersion=23`）判 readonly。
SET search_path = public;

-- ① 套餐目录。`name` 唯一（目录名是写面必填项）；`period_count` 的组合 CHECK 把
-- 「days ≤365 / months ≤36」写死在 DB（设计 §6.1）。`period_kind` 是**值域** CHECK
-- （`IN ('days','months')`），词表在 `domain.PeriodKind*` 常量——两边同步（设计 §6.1
-- 说「形状 CHECK、词表在 Go 常量」，这里同时落值域 CHECK 作兜底，属登记的轻微偏离）。
CREATE TABLE public.subscription_plans (
	id bigint NOT NULL GENERATED BY DEFAULT AS IDENTITY,
	name text NOT NULL,
	description text NOT NULL DEFAULT '',
	period_kind text NOT NULL,
	period_count integer NOT NULL,
	price bigint NOT NULL,
	allowance bigint NOT NULL,
	renew_at_current_price boolean NOT NULL DEFAULT false,
	group_id bigint NULL,
	concurrency_floor integer NOT NULL DEFAULT 0,
	grace_days integer NOT NULL DEFAULT 0,
	enabled boolean NOT NULL DEFAULT true,
	sort integer NOT NULL DEFAULT 0,
	deleted_at timestamptz NULL,
	created_at timestamptz NOT NULL DEFAULT now(),
	updated_at timestamptz NOT NULL DEFAULT now(),
	PRIMARY KEY (id),
	CONSTRAINT subscription_plans_name_key UNIQUE (name),
	CONSTRAINT subscription_plans_period_kind_check CHECK (period_kind IN ('days', 'months')),
	CONSTRAINT subscription_plans_period_count_check CHECK (
		(period_kind = 'days' AND period_count BETWEEN 1 AND 365)
		OR (period_kind = 'months' AND period_count BETWEEN 1 AND 36)),
	CONSTRAINT subscription_plans_price_check CHECK (price >= 0),
	CONSTRAINT subscription_plans_allowance_check CHECK (allowance >= 0),
	CONSTRAINT subscription_plans_concurrency_floor_check CHECK (concurrency_floor >= 0),
	CONSTRAINT subscription_plans_grace_days_check CHECK (grace_days BETWEEN 0 AND 30),
	-- 设计未写这条 FK，属本 spec 补充（组是软删，行恒在 ⇒ SET NULL 只在运维硬删组时兜底）。
	CONSTRAINT subscription_plans_group_fk FOREIGN KEY (group_id)
		REFERENCES public."groups" (id) ON DELETE SET NULL);

-- ② 订阅（一人一活跃）。`status` 是**派生载体**（唯一写点是 sweep 的 recomputeStatus），
-- 派生规则见 `domain.SubscriptionStatusOf`；这里落值域 CHECK 兜底。
-- `price` 是**成交锁定价**（D6：`renew_at_current_price=false` 时续费按它）。
-- `anchor_day` 是 `day(started_at)`，**永不改写**（`months` 分支每次拿它钳制）。
-- `source`：`purchase`（付款）/`admin`（管理员发放，到期免单续发）——没有 trial。
CREATE TABLE public.subscriptions (
	id bigint NOT NULL GENERATED BY DEFAULT AS IDENTITY,
	user_id bigint NOT NULL,
	plan_id bigint NOT NULL,
	period_kind text NOT NULL,
	period_count integer NOT NULL,
	price bigint NOT NULL,
	allowance bigint NOT NULL,
	group_id bigint NULL,
	concurrency_floor integer NOT NULL DEFAULT 0,
	grace_days integer NOT NULL DEFAULT 0,
	status text NOT NULL,
	source text NOT NULL,
	started_at timestamptz NOT NULL,
	period_start timestamptz NOT NULL,
	period_end timestamptz NOT NULL,
	anchor_day smallint NOT NULL,
	auto_renew boolean NOT NULL DEFAULT false,
	canceled_at timestamptz NULL,
	created_at timestamptz NOT NULL DEFAULT now(),
	updated_at timestamptz NOT NULL DEFAULT now(),
	PRIMARY KEY (id),
	CONSTRAINT subscriptions_user_fk FOREIGN KEY (user_id)
		REFERENCES public.users (id) ON DELETE CASCADE,
	-- NO ACTION（不是 CASCADE/SET NULL）：套餐只软删，见文件头不变量 ①。
	CONSTRAINT subscriptions_plan_fk FOREIGN KEY (plan_id)
		REFERENCES public.subscription_plans (id),
	CONSTRAINT subscriptions_group_fk FOREIGN KEY (group_id)
		REFERENCES public."groups" (id) ON DELETE SET NULL,
	CONSTRAINT subscriptions_period_kind_check CHECK (period_kind IN ('days', 'months')),
	CONSTRAINT subscriptions_period_count_check CHECK (
		(period_kind = 'days' AND period_count BETWEEN 1 AND 365)
		OR (period_kind = 'months' AND period_count BETWEEN 1 AND 36)),
	CONSTRAINT subscriptions_price_check CHECK (price >= 0),
	CONSTRAINT subscriptions_allowance_check CHECK (allowance >= 0),
	CONSTRAINT subscriptions_concurrency_floor_check CHECK (concurrency_floor >= 0),
	CONSTRAINT subscriptions_grace_days_check CHECK (grace_days BETWEEN 0 AND 30),
	CONSTRAINT subscriptions_status_check CHECK (
		status IN ('pending', 'active', 'grace', 'expired', 'canceled')),
	CONSTRAINT subscriptions_source_check CHECK (source IN ('purchase', 'admin')),
	CONSTRAINT subscriptions_anchor_day_check CHECK (anchor_day BETWEEN 1 AND 31));
-- 一人一活跃（**含排期未开始**的 pending：否则同一用户可排两张）。终态行
-- （expired/canceled）不占名额 ⇒ 重购/重建是合法的新行。
CREATE UNIQUE INDEX subscriptions_one_active_user ON public.subscriptions (user_id)
	WHERE status IN ('pending', 'active', 'grace');
-- sweep 两个分支的载体：到期/宽限（status × period_end）与排期开通（status × started_at）。
CREATE INDEX subscriptions_status_period_end ON public.subscriptions (status, period_end);
CREATE INDEX subscriptions_status_started_at ON public.subscriptions (status, started_at);

-- ③ 每周期一行：条款快照 + 发放幂等闸门 + 收口唯一记法。
-- `group_id` 与 `grant_temp_balance_id` **不建外键**（见文件头不变量 ②）。
CREATE TABLE public.subscription_cycles (
	id bigint NOT NULL GENERATED BY DEFAULT AS IDENTITY,
	subscription_id bigint NOT NULL,
	cycle_index integer NOT NULL,
	segment integer NOT NULL DEFAULT 0,
	plan_id bigint NOT NULL,
	period_kind text NOT NULL,
	period_count integer NOT NULL,
	price bigint NOT NULL,
	allowance bigint NOT NULL,
	group_id bigint NULL,
	concurrency_floor integer NOT NULL DEFAULT 0,
	grace_days integer NOT NULL DEFAULT 0,
	period_start timestamptz NOT NULL,
	period_end timestamptz NOT NULL,
	granted_amount bigint NOT NULL DEFAULT 0,
	proration_bp integer NOT NULL DEFAULT 10000,
	charged_amount bigint NOT NULL DEFAULT 0,
	credit_discount bigint NOT NULL DEFAULT 0,
	change_kind text NULL,
	unused_amount bigint NOT NULL DEFAULT 0,
	grant_temp_balance_id bigint NULL,
	order_id bigint NULL,
	issued_at timestamptz NOT NULL DEFAULT now(),
	settled_at timestamptz NULL,
	close_reason text NULL,
	PRIMARY KEY (id),
	CONSTRAINT subscription_cycles_subscription_fk FOREIGN KEY (subscription_id)
		REFERENCES public.subscriptions (id) ON DELETE CASCADE,
	-- NO ACTION：套餐只软删，见文件头不变量 ①。
	CONSTRAINT subscription_cycles_plan_fk FOREIGN KEY (plan_id)
		REFERENCES public.subscription_plans (id),
	CONSTRAINT subscription_cycles_cycle_index_check CHECK (cycle_index >= 0),
	CONSTRAINT subscription_cycles_segment_check CHECK (segment >= 0),
	CONSTRAINT subscription_cycles_period_kind_check CHECK (period_kind IN ('days', 'months')),
	CONSTRAINT subscription_cycles_period_count_check CHECK (
		(period_kind = 'days' AND period_count BETWEEN 1 AND 365)
		OR (period_kind = 'months' AND period_count BETWEEN 1 AND 36)),
	CONSTRAINT subscription_cycles_price_check CHECK (price >= 0),
	CONSTRAINT subscription_cycles_allowance_check CHECK (allowance >= 0),
	CONSTRAINT subscription_cycles_concurrency_floor_check CHECK (concurrency_floor >= 0),
	CONSTRAINT subscription_cycles_grace_days_check CHECK (grace_days BETWEEN 0 AND 30),
	CONSTRAINT subscription_cycles_granted_amount_check CHECK (granted_amount >= 0),
	CONSTRAINT subscription_cycles_proration_bp_check CHECK (proration_bp BETWEEN 0 AND 10000),
	CONSTRAINT subscription_cycles_charged_amount_check CHECK (charged_amount >= 0),
	CONSTRAINT subscription_cycles_credit_discount_check CHECK (credit_discount >= 0),
	CONSTRAINT subscription_cycles_change_kind_check CHECK (
		change_kind IN ('initial_partial', 'upgrade')),
	CONSTRAINT subscription_cycles_unused_amount_check CHECK (unused_amount >= 0),
	CONSTRAINT subscription_cycles_close_reason_check CHECK (
		close_reason IN ('expire', 'revoke', 'upgrade')),
	-- 收口的唯一记法：时间与原因同生同灭（重放靠 `settled_at IS NULL` 谓词判幂等）。
	CONSTRAINT subscription_cycles_settled_check CHECK (
		(settled_at IS NULL) = (close_reason IS NULL)),
	-- 发放幂等闸门：同一个 (订阅, 边界槽号, 段) 只能有一行。
	CONSTRAINT subscription_cycles_slot_key UNIQUE (subscription_id, cycle_index, segment));
-- 一期一张付款单（NULL = 非付款触发：管理员补发/免单续发）。
CREATE UNIQUE INDEX subscription_cycles_order_id ON public.subscription_cycles (order_id)
	WHERE order_id IS NOT NULL;
-- 报表：按套餐 × 期末窗口（设计未列，按 spec §12 口径补）。
CREATE INDEX subscription_cycles_plan_period_end ON public.subscription_cycles (plan_id, period_end);
-- 审计引用：按授信行回溯周期（无 FK，见不变量 ②）。
CREATE INDEX subscription_cycles_grant_temp_balance_id
	ON public.subscription_cycles (grant_temp_balance_id);

-- ④ 状态迁移审计（只增）。`action` 是**形状** CHECK（`^[a-z_]{1,24}$`：DB 只拦拼写形状，
-- 词表由 D2 的 Go 常量收敛，与 `org_audit_log.action` 同一纪律——写成值域枚举会把
-- 「Sweep 多一种跳过原因」变成一次 contract）；`actor_kind` 是值域 CHECK（三个生产者）。
CREATE TABLE public.subscription_events (
	id bigint NOT NULL GENERATED BY DEFAULT AS IDENTITY,
	subscription_id bigint NOT NULL,
	cycle_index integer NULL,
	action text NOT NULL,
	actor_kind text NOT NULL,
	actor_id bigint NOT NULL DEFAULT 0,
	detail jsonb NULL,
	created_at timestamptz NOT NULL DEFAULT now(),
	PRIMARY KEY (id),
	CONSTRAINT subscription_events_subscription_fk FOREIGN KEY (subscription_id)
		REFERENCES public.subscriptions (id) ON DELETE CASCADE,
	CONSTRAINT subscription_events_cycle_index_check CHECK (
		cycle_index IS NULL OR cycle_index >= 0),
	CONSTRAINT subscription_events_action_shape CHECK (action ~ '^[a-z_]{1,24}$'),
	CONSTRAINT subscription_events_actor_kind_check CHECK (
		actor_kind IN ('user', 'admin', 'worker')));
-- 订阅时间线（用户面/管理面回看）与保留期批量删（`created_at < now() - retention`，
-- 每轮有界 DELETE）。两个索引设计未列，按 spec §12 口径补。
CREATE INDEX subscription_events_subscription_created
	ON public.subscription_events (subscription_id, created_at);
CREATE INDEX subscription_events_created_at ON public.subscription_events (created_at);

-- ⑤ orders 扩列（既有表，**纯 expand**：只加列/CHECK/FK/非唯一索引，不加 UNIQUE）。
-- `kind` 带 DEFAULT 'topup' ⇒ 存量充值单语义不变（PG 11+ 的 ADD COLUMN DEFAULT 不重写表）。
ALTER TABLE public.orders ADD COLUMN kind text NOT NULL DEFAULT 'topup';
ALTER TABLE public.orders ADD COLUMN subscription_id bigint NULL;
ALTER TABLE public.orders ADD COLUMN cycle_index integer NULL;
ALTER TABLE public.orders ADD COLUMN segment integer NULL;
ALTER TABLE public.orders ADD CONSTRAINT orders_kind_check CHECK (kind IN ('topup', 'subscription'));
-- 两个 NULL 列用 0017/0022/`subscription_events` 同型的 nullable CHECK：它们同时是
-- 0024 部分唯一索引的键，负值必须被 DB 拒（不是只在 Go 侧校验）。
ALTER TABLE public.orders ADD CONSTRAINT orders_cycle_index_check CHECK (
	cycle_index IS NULL OR cycle_index >= 0);
ALTER TABLE public.orders ADD CONSTRAINT orders_segment_check CHECK (
	segment IS NULL OR segment >= 0);
-- 删用户时订阅订单**保留**、只断开关联（订单是财务事实，订阅四表才是被级联清掉的一侧）。
ALTER TABLE public.orders ADD CONSTRAINT orders_subscription_fk FOREIGN KEY (subscription_id)
	REFERENCES public.subscriptions (id) ON DELETE SET NULL;
-- 收入报表的有界窗口载体（§12：kind × status × created_at）。
CREATE INDEX orders_kind_status_created_at ON public.orders (kind, status, created_at);
