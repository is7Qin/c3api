-- 0024_subscription_contract.up.sql — 手写迁移（**非生成物**）；本树第三条 *_contract 迁移。
--
-- 订阅契约步（设计 `subscription-plans` v14 §16「契约步」+ E2 修复轮批准的第 3 条索引；
-- spec `subscription-contract` §1/§4.1）。三件事：
--
--   ① D9：既有外键 `temp_balances → users` 的动作 NO ACTION → **ON DELETE CASCADE**
--      （删用户必须级联清掉授信行；NO ACTION 会让删用户 23503 直接失败）。
--   ② `orders` 的**两条部分唯一**——既有表上的 tightening，只能走 contract：
--        orders_one_pending_subscription_per_user  (user_id) WHERE kind='subscription'
--                                                  AND status='pending'
--        orders_one_pending_segment                (subscription_id, cycle_index, segment)
--                                                  WHERE subscription_id IS NOT NULL
--                                                    AND status='pending'
--      「一人一未决订阅单」+「一订阅一槽一段一未决单」。
--   ③ `orders` 的**部分索引**（E2 追加，普通索引、非唯一）：
--        orders_subscription_slot (subscription_id, cycle_index, segment, status)
--          WHERE subscription_id IS NOT NULL
--      sweep 每轮对 A 200 + B 200 个订阅各查一次同槽订单（`ListPaidOrdersForSlot` /
--      `GetPendingOrderForSlot` / `ClosePendingSubscriptionOrders`），0024 之前
--      `orders` 没有 `subscription_id` 索引 ⇒ 每次都是 `orders` 顺序扫描，
--      `O(订阅数 × orders)`。
--
-- # 为什么是 contract（不能写成 expand）
--
-- `catalog.ExpandOnly` 把「既有表上新增 UNIQUE/EXCLUDE」与「既有对象的定义变更」判成
-- tightening：0022 → head 的 catalog 超集断言会红（`runner_pg_test.go`）。改 FK 动作
-- 同理——`pg_get_constraintdef` 的 `def=` 行从 `FOREIGN KEY (user_id) REFERENCES users(id)`
-- 变成带 `ON DELETE CASCADE` 的形态，`before` 里那行就「缺了」。所以两条唯一 + FK 动作
-- 都只能是 contract；0011/0013 是同一判据的先例。
--
-- # 不进 helm 迁移 Job（**必须人工执行**）
--
-- helm 的 `pre-install,pre-upgrade` Job 跑的是**裸** `-migrate up`，contract 闸门会当场
-- 拒绝整批（`runner.go` 的 `blockedContracts`）。本迁移因此是一条**一次性人工步骤**：
--
--   1. 把旧副本缩到 0（旧二进制在 24 库上重启后会被判 readonly：`db_contract(24) >
--      binary_contract(23)`）；不缩就升级会有一段旧 pod 按旧契约写库的窗口；
--   2. 用**新镜像**执行 `-migrate up -allow-contract`（DBContract 24 的显式承认）；
--   3. 再 `helm upgrade` 起新副本。
--   新二进制在 head=23（契约未跑）的库上**照常 serve**：`RequiredVersion` 仍是 23、
--   `db_contract(23) == binary_contract(23)` ⇒ 非对称只朝一个方向（旧二进制遇到 24 库
--   readonly，新二进制遇到 23 库可服务）。顺序与三条后果见 `deploy/helm/README.md`。
--
-- # 前置清理 SQL（运维在 ① 之前执行；本迁移**故意不做 preflight**）
--
-- `CREATE UNIQUE INDEX` 自带可操作的失败信息（`DETAIL: Key (…) is duplicated`），而
-- 迁移正文不能写 `DO $$ … RAISE`（`migrate.go` 的 `forbiddenSQLPattern`）。重复数据只能
-- 由运维先清理——保留最早还是最新由运营裁决，SQL 只关单、**不删行**（订单是财务事实）：
--
--   -- (a) 一人多张未决订阅单：保留最新一张，其余关单。
--   UPDATE public.orders o SET status = 'closed'
--    WHERE o.kind = 'subscription' AND o.status = 'pending'
--      AND EXISTS (SELECT 1 FROM public.orders n
--                   WHERE n.kind = 'subscription' AND n.status = 'pending'
--                     AND n.user_id = o.user_id AND n.id > o.id);
--
--   -- (b) 同一订阅同一槽出现多张未决单：保留最新一张，其余关单。
--   UPDATE public.orders o SET status = 'closed'
--    WHERE o.kind = 'subscription' AND o.status = 'pending'
--      AND o.subscription_id IS NOT NULL
--      AND EXISTS (SELECT 1 FROM public.orders n
--                   WHERE n.kind = 'subscription' AND n.status = 'pending'
--                     AND n.subscription_id = o.subscription_id
--                     AND n.cycle_index IS NOT DISTINCT FROM o.cycle_index
--                     AND n.segment IS NOT DISTINCT FROM o.segment
--                     AND n.id > o.id);
--
-- 两条都很轻（`orders` 上的 `(user_id, id)` 与订阅单是小集合）。有重复时 up 会以
-- **23505 + DETAIL** 失败、**整条迁移事务回滚**，库仍停在 23——不存在"部分收紧"的中间态。
-- 业务侧已同步收口（spec `subscription-contract` §1.1）：checkout 先关该用户的旧未决订阅单、
-- 吊销/终止关闭该订阅**全槽**的未决单、sweep 把 23505 当可预期失败 Warn 掉 ⇒ 正常运行期
-- 不会再产生重复（本迁移是历史脏数据的最后一道闸门）。
--
-- # 锁窗口（大库 runbook）
--
-- 迁移逐条单事务（`migrate.go` 包注释）⇒ 下面每句取到的最强锁都持到 COMMIT：
--   - `DROP CONSTRAINT` + `ADD CONSTRAINT FOREIGN KEY … CASCADE`：`temp_balances` 取
--     **AccessExclusive**、被引用的 `users` 取 ShareRowExclusive；ADD 会**全表扫描**
--     `temp_balances` 校验存量行（NO ACTION 外键已保证没有孤儿行，扫描不会失败，但它要跑）。
--     量级锚：0018 实测 1.2 亿行 ≈28 s/条全表校验扫描；`temp_balances` 是逐周期一行的小表。
--   - 两条 `CREATE UNIQUE INDEX` + 一条 `CREATE INDEX`（**非并发**）：各取 Share 锁，
--     堵写不堵读，但本事务已握着 `orders` 上的 AccessExclusive（如果先做了 FK 段）⇒
--     `orders` 的读写在本事务内都被压住。三条索引各做一次全表构建。
-- 大库上更快的路线是**带外在线建索引**（`CONCURRENTLY` 不能出现在迁移正文里，
-- `forbiddenSQLPattern` 会拒；只能在注释里写）：
--
--   CREATE INDEX CONCURRENTLY orders_one_pending_subscription_per_user
--     ON public.orders (user_id) WHERE kind = 'subscription' AND status = 'pending';
--   CREATE INDEX CONCURRENTLY orders_one_pending_segment
--     ON public.orders (subscription_id, cycle_index, segment)
--     WHERE subscription_id IS NOT NULL AND status = 'pending';
--   CREATE INDEX CONCURRENTLY orders_subscription_slot
--     ON public.orders (subscription_id, cycle_index, segment, status)
--     WHERE subscription_id IS NOT NULL;
--
-- ⚠ 本文件**不是幂等文本**（刻意不写 `IF NOT EXISTS`：迁移账本保证只跑一次，而「带外
-- 预建同名对象后本文件仍要能跑」只能靠 `IF NOT EXISTS`——那会让「索引没建成」也静默通过）。
-- 所以带外预建必须落在**新的迁移文件**里，不能「先带外建、再跑本文件」（0018/0022 之所以
-- 能这么干，是因为它们用了 `NOT VALID` / `IF NOT EXISTS`）。三条索引的带外预建只需在
-- 极大规模 `orders` 上做；正常规模直接把本文件排进低峰变更。
--
-- # 两条唯一与第 ③ 条索引的互补关系
--
--   - 两条**唯一**是正确性闸门（并发双开/同槽双单在 DB 层就被拒），谓词**只覆盖
--     `status='pending'`**：`paid`/`closed` 的行可以有多条（历史付款、退款、重试）。
--     它们只对 `orders` 的**写**有约束，不服务读。
--   - 第 ③ 条**普通索引**服务读：sweep 的同槽查询谓词是
--     `subscription_id + cycle_index + segment + kind + status ∈ {paid,pending}`，前三个键
--     是等值，`status` 补足选择性；`WHERE subscription_id IS NOT NULL` 把充值单（NULL）
--     排除在索引外（充值单是绝对多数，索引因此小得多）。
--     `ListPaidOrdersForSlot` 的 `ORDER BY id` **仍可能走 Sort**——索引不排序 id；要消掉它
--     是加 `id` 做第 5 列，属另一件事（读面很小，排序在有界行数内）。
--   - 「一订阅一槽一段一未决单」与「同槽多条 paid」不冲突：付款把行迁出 pending 之后，
--     重试/重复付款可以再落一条 paid（`double_pay` 审计），唯一索引不拦。
--
-- # 与 ent 的已知分歧（登记在 `internal/repository/AGENTS.md`）
--
-- `internal/ent/schema` 的 `TempBalance.UserID` 边仍声明 NO ACTION，而 DB 在 0024 之后是
-- CASCADE。这不是遗漏：0001_baseline 是 ent 生成物，改 schema 会重写 baseline/checksum ⇒
-- 已应用库 NotReady。生产唯一入口是 `repository.NewWithoutMigrate`（不跑 ent 的
-- `Schema.Create`），ent 的 DDL 只出现在测试里；DDL 真值在迁移文件。**不要**为了让两者
-- 「看起来一致」去改 ent schema，也不要为此写测试专用 DDL 补丁。
--
-- ⚠ 已应用迁移不可变；本文件一经合并即冻结（checksum 漂移会让二进制 NotReady）。
SET search_path = public;

-- ① D9：删用户级联清授信行。
-- DROP IF EXISTS + ADD 无条件：约束名以 0001 的 catalog 为准
-- （`temp_balances_users_temp_balances`）；名字对不上应当**当场变红**（42704），
-- 而不是被 IF EXISTS 静默吞掉后留下一份没改动作的外键。
ALTER TABLE public.temp_balances DROP CONSTRAINT IF EXISTS "temp_balances_users_temp_balances";
ALTER TABLE public.temp_balances ADD CONSTRAINT "temp_balances_users_temp_balances"
	FOREIGN KEY (user_id) REFERENCES public.users (id) ON DELETE CASCADE;

-- ② 一人一未决订阅单（checkout 的 DB 级兜底：`subscriptions_one_active_user` 之外的第二道）。
CREATE UNIQUE INDEX orders_one_pending_subscription_per_user
	ON public.orders (user_id) WHERE kind = 'subscription' AND status = 'pending';

-- ② 一订阅一槽一段一未决单（sweep 的续费单/首期单：同槽永远只有一张能付款）。
CREATE UNIQUE INDEX orders_one_pending_segment
	ON public.orders (subscription_id, cycle_index, segment)
	WHERE subscription_id IS NOT NULL AND status = 'pending';

-- ③ sweep 同槽读面的载体（部分索引：充值单不入索引）。
CREATE INDEX orders_subscription_slot
	ON public.orders (subscription_id, cycle_index, segment, status)
	WHERE subscription_id IS NOT NULL;
