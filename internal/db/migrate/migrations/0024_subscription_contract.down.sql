-- 0024_subscription_contract.down.sql — 回滚 0024（逆序；先拆三条索引，再把外键动作改回去）。
-- ROLLBACK DROPS: `orders` 的两条部分唯一（orders_one_pending_subscription_per_user /
-- orders_one_pending_segment）与部分索引 orders_subscription_slot ——只丢约束与查询计划
-- 结构，**零事实丢失**（不改表、不删列、不动任何行）；`temp_balances → users` 的
-- ON DELETE CASCADE 恢复成 0001 的 ON DELETE NO ACTION（同样不改数据）。
--
-- 顺序是 up 的精确逆序：索引先（它们依赖 `orders` 的列与谓词），FK 动作后。
--
-- ⚠ 回滚之后**删用户重新被挡住**（NO ACTION + 授信行 ⇒ 23503）：这正是 0024 之前的
-- 契约（0001 的形状），也是切回旧二进制时必须接受的代价。形状必须**逐字节**回到
-- at0023（`runner_pg_test.go` 的 down 链按运行期捕获的 at0023 比对）：`DROP INDEX` 与
-- 同名的 `DROP`/`ADD CONSTRAINT` 不重建列 ⇒ attnum 与 indkey 不漂移，FK 的
-- `confdeltype` 回到 `a`（`pg_get_constraintdef` 对 NO ACTION 不渲染动作文本，与 0001 同形）。
--
-- ⚠ 回滚期间仍然**不可能**有重复的未决订阅单（DB 不再拦，但业务侧已收口：checkout 先关
-- 旧单、吊销/终止关全槽、sweep 见 23505 只 Warn）⇒ 回滚不会把"曾经被拦住的数据"变成
-- 静默双开。
SET search_path = public;

-- ① 三条索引（up 的 ②③，顺序倒过来）。
DROP INDEX IF EXISTS public.orders_subscription_slot;
DROP INDEX IF EXISTS public.orders_one_pending_segment;
DROP INDEX IF EXISTS public.orders_one_pending_subscription_per_user;

-- ② 外键动作回到 0001 的 NO ACTION（约束名不变）。
ALTER TABLE public.temp_balances DROP CONSTRAINT IF EXISTS "temp_balances_users_temp_balances";
ALTER TABLE public.temp_balances ADD CONSTRAINT "temp_balances_users_temp_balances"
	FOREIGN KEY (user_id) REFERENCES public.users (id) ON DELETE NO ACTION;
