-- 0016_money_unit_scale.up.sql — 手写迁移（**非生成物**；不改任何列定义，纯数据）。
--
-- 金额最小单位从「毫分」（1 USD = 100,000 毫分 = 1e-5 USD）升到 1e-9 USD
-- （1 USD = 1,000,000,000 单位，见 internal/domain/money.go 的 MoneyUnitsPerUSD）。
-- 本迁移把**已有数据**按 ×10000 原地缩放；新二进制只认新单位（spec
-- money-unit-scale §4 S2）。列名/标识符沿用历史命名（`*_millis`、`credit_milli`、
-- `amount_millis`），语义按新单位解读——改单位不动列名。
--
-- 为什么必须是一条迁移、不能是启动期回填（spec §4 S2.6 的「不做的替代」）：
--   ① 启动期缩放有旧实例盲区：旧二进制在缩放窗口里继续按旧单位写（`migrate.go`
--      的 db_head > binary_head ⇒ serve + WARN 就证明旧二进制会在新库上继续跑）；
--   ② 缩放是**写数据**，只能有一个执行者与一个事务边界（runner 每条迁移单事务，
--      DDL/DML/账本行同进同退）；
--   ③ 让 `pricing sync` 重放替代缩放不成立：`source='manual'` 永不被覆盖
--      （repository/litellm_upsert.go）、落榜模型不更新、`price_variant_repo` 只覆盖
--      出现的模型——手工价与历史快照会永久停在旧单位；
--   ④ 双单位并存标记位会污染每一处聚合 SQL（cost/raw_cost/Σ 分组全要分支）。
--
-- 为什么显式覆盖 runner 的 `lock_timeout`（runner.go setLockBudget = 3s）：
-- 金额单位变更必须**原子**——半缩放（一半表 ×10000、一半没动）比停机更危险，读者
-- 无法事后区分。宁可拿不到锁就无限等（运维看到的是 Job 挂着而不是半成功），也不
-- 允许「等锁超时 ⇒ 整条迁移回滚重试」之外的部分成功。整条迁移仍是单事务：要么全
-- 生效+记账，要么全不留痕。
--
-- 为什么发布必须先缩到 0（混合版本不可能安全）：Redis 心跳 member 只带
-- `hostname-pid-nonce`（discovery.go），不带版本，无法在迁移时区分新旧二进制 ⇒
-- 由 `-migrate up` 的 preflight 拒绝活跃 member（cmd/server/migrate_cli.go）。
-- 「老副本仍在服务」不是假想：`deploy/helm/templates/job-migrate.yaml` 是
-- `pre-install,pre-upgrade` hook，Job 跑的时候旧 pod 还在。发布流程见
-- deploy/helm/README.md。
--
-- 顺序：先 `usage_logs` 再 `supplier_reconciliation`——后者是供应商一致性校验的对照
-- 组，两张表必须同单位，否则校验全报差额。
--
-- 分区父表（usage_logs / usage_stats / usage_entity_stats）走**父表 UPDATE**：PG11+
-- 自动传播到既有与未来分区，不逐分区操作。`usage_stats`/`usage_entity_stats` 保留
-- 180d > usage_logs 的 30d ⇒ 源分区可能已被 DROP，**不可重算**，只能原地缩放。
--
-- NULL 列（价表 6+2 列、变体/覆盖规则 set_* 列）：`WHERE col IS NOT NULL`（0 值也
-- 缩放到 0，无害且保持「显式 0 价」与 NULL「未发布」的可判别性）；NOT NULL 列用
-- `col <> 0` 跳过零值行，少写无效行。
--
-- ⚠ 已应用迁移不可变；本文件一经合并即冻结（checksum 漂移会让二进制 NotReady）。
SET search_path = public;
SET LOCAL lock_timeout = '0';

-- 1) 用户余额与预警阈值（1 USD 从 100,000 变成 1,000,000,000）
UPDATE public.users SET balance = balance * 10000 WHERE balance <> 0;
UPDATE public.users SET balance_warning_threshold = balance_warning_threshold * 10000 WHERE balance_warning_threshold <> 0;

-- 2) key 额度上限与已用（0 = 不限，保持 0）
UPDATE public.keys SET quota = quota * 10000 WHERE quota <> 0;
UPDATE public.keys SET quota_used = quota_used * 10000 WHERE quota_used <> 0;

-- 3) 临时余额与余额流水（amount 有符号：临时余额的负扣减行也要缩放）
UPDATE public.temp_balances SET amount = amount * 10000 WHERE amount <> 0;
UPDATE public.balance_logs SET amount = amount * 10000 WHERE amount <> 0;
UPDATE public.balance_logs SET balance_after = balance_after * 10000 WHERE balance_after <> 0;

-- 4) 价表：单位/1M tokens（token 模式）与 单位/单元（call、image 模式）
UPDATE public.price_entries SET input_per_m = input_per_m * 10000 WHERE input_per_m IS NOT NULL;
UPDATE public.price_entries SET output_per_m = output_per_m * 10000 WHERE output_per_m IS NOT NULL;
UPDATE public.price_entries SET cache_read_per_m = cache_read_per_m * 10000 WHERE cache_read_per_m IS NOT NULL;
UPDATE public.price_entries SET cache_write_per_m = cache_write_per_m * 10000 WHERE cache_write_per_m IS NOT NULL;
UPDATE public.price_entries SET cache_write_1h_per_m = cache_write_1h_per_m * 10000 WHERE cache_write_1h_per_m IS NOT NULL;
UPDATE public.price_entries SET img_in_tok_per_m = img_in_tok_per_m * 10000 WHERE img_in_tok_per_m IS NOT NULL;
UPDATE public.price_entries SET img_out_tok_per_m = img_out_tok_per_m * 10000 WHERE img_out_tok_per_m IS NOT NULL;
UPDATE public.price_entries SET price_per_call = price_per_call * 10000 WHERE price_per_call IS NOT NULL;
UPDATE public.price_entries SET price_per_image = price_per_image * 10000 WHERE price_per_image IS NOT NULL;

-- 5) 价表变体（set_* 覆盖列；mult_bp 是万分数，与金额单位无关，不动）
UPDATE public.price_variants SET set_input_per_m = set_input_per_m * 10000 WHERE set_input_per_m IS NOT NULL;
UPDATE public.price_variants SET set_output_per_m = set_output_per_m * 10000 WHERE set_output_per_m IS NOT NULL;
UPDATE public.price_variants SET set_cache_read_per_m = set_cache_read_per_m * 10000 WHERE set_cache_read_per_m IS NOT NULL;
UPDATE public.price_variants SET set_cache_creation_per_m = set_cache_creation_per_m * 10000 WHERE set_cache_creation_per_m IS NOT NULL;
UPDATE public.price_variants SET set_img_in_tok_per_m = set_img_in_tok_per_m * 10000 WHERE set_img_in_tok_per_m IS NOT NULL;
UPDATE public.price_variants SET set_img_out_tok_per_m = set_img_out_tok_per_m * 10000 WHERE set_img_out_tok_per_m IS NOT NULL;
UPDATE public.price_variants SET set_price_per_call = set_price_per_call * 10000 WHERE set_price_per_call IS NOT NULL;
UPDATE public.price_variants SET set_price_per_image = set_price_per_image * 10000 WHERE set_price_per_image IS NOT NULL;

-- 6) 组覆盖价规则（0009 的 raw SQL 面，同样 8 列；mult_bp 不动）
UPDATE public.group_price_override_rules SET set_input_per_m = set_input_per_m * 10000 WHERE set_input_per_m IS NOT NULL;
UPDATE public.group_price_override_rules SET set_output_per_m = set_output_per_m * 10000 WHERE set_output_per_m IS NOT NULL;
UPDATE public.group_price_override_rules SET set_cache_read_per_m = set_cache_read_per_m * 10000 WHERE set_cache_read_per_m IS NOT NULL;
UPDATE public.group_price_override_rules SET set_cache_creation_per_m = set_cache_creation_per_m * 10000 WHERE set_cache_creation_per_m IS NOT NULL;
UPDATE public.group_price_override_rules SET set_img_in_tok_per_m = set_img_in_tok_per_m * 10000 WHERE set_img_in_tok_per_m IS NOT NULL;
UPDATE public.group_price_override_rules SET set_img_out_tok_per_m = set_img_out_tok_per_m * 10000 WHERE set_img_out_tok_per_m IS NOT NULL;
UPDATE public.group_price_override_rules SET set_price_per_call = set_price_per_call * 10000 WHERE set_price_per_call IS NOT NULL;
UPDATE public.group_price_override_rules SET set_price_per_image = set_price_per_image * 10000 WHERE set_price_per_image IS NOT NULL;

-- 7) 供应商账户资金（available 有非负 CHECK，缩放保号）
UPDATE public.supplier_balances SET available = available * 10000 WHERE available <> 0;
UPDATE public.supplier_balances SET lifetime_credited = lifetime_credited * 10000 WHERE lifetime_credited <> 0;
UPDATE public.supplier_balances SET lifetime_paid = lifetime_paid * 10000 WHERE lifetime_paid <> 0;

-- 8) 供应商结算/冻结（amount_positive CHECK 恒 > 0，缩放保号）
UPDATE public.supplier_settlements SET amount_millis = amount_millis * 10000 WHERE amount_millis <> 0;
UPDATE public.supplier_frozen_chunks SET amount = amount * 10000 WHERE amount <> 0;

-- 9) 用量明细（分区父表；cost/raw_cost/supplier_earn_millis 是 NOT NULL，价快照 6 列可 NULL）
--    先 usage_logs：它是供应商收益的事实源，supplier_reconciliation 只是它的按日聚合对照。
UPDATE public.usage_logs SET cost = cost * 10000 WHERE cost <> 0;
UPDATE public.usage_logs SET raw_cost = raw_cost * 10000 WHERE raw_cost <> 0;
UPDATE public.usage_logs SET supplier_earn_millis = supplier_earn_millis * 10000 WHERE supplier_earn_millis <> 0;
UPDATE public.usage_logs SET price_input_millis = price_input_millis * 10000 WHERE price_input_millis IS NOT NULL;
UPDATE public.usage_logs SET price_output_millis = price_output_millis * 10000 WHERE price_output_millis IS NOT NULL;
UPDATE public.usage_logs SET price_cache_read_millis = price_cache_read_millis * 10000 WHERE price_cache_read_millis IS NOT NULL;
UPDATE public.usage_logs SET price_cache_creation_millis = price_cache_creation_millis * 10000 WHERE price_cache_creation_millis IS NOT NULL;
UPDATE public.usage_logs SET price_cache_creation_1h_millis = price_cache_creation_1h_millis * 10000 WHERE price_cache_creation_1h_millis IS NOT NULL;
UPDATE public.usage_logs SET price_per_call_millis = price_per_call_millis * 10000 WHERE price_per_call_millis IS NOT NULL;

-- 10) 供应商对账（与 usage_logs 同单位，否则一致性校验全报差额）
UPDATE public.supplier_reconciliation SET gross_cost = gross_cost * 10000 WHERE gross_cost <> 0;
UPDATE public.supplier_reconciliation SET earned = earned * 10000 WHERE earned <> 0;

-- 11) 日聚合桶（分区父表）；保留 180d > logs 30d ⇒ 源分区可能已 DROP，不可重算
UPDATE public.usage_stats SET cost = cost * 10000 WHERE cost <> 0;
UPDATE public.usage_stats SET raw_cost = raw_cost * 10000 WHERE raw_cost <> 0;
UPDATE public.usage_entity_stats SET cost = cost * 10000 WHERE cost <> 0;
UPDATE public.usage_entity_stats SET raw_cost = raw_cost * 10000 WHERE raw_cost <> 0;

-- 12) 支付订单入账快照（pay_minor 是**货币分**，不是金额单位，不动；rate_micro 是汇率，不动）
UPDATE public.orders SET credit_milli = credit_milli * 10000 WHERE credit_milli <> 0;

-- 13) 兑换码面值：只有 balance / temp_balance 两个类型是金额，concurrency 是计数
UPDATE public.redemption_codes
   SET value = value * 10000
 WHERE type IN ('balance', 'temp_balance')
   AND value <> 0;

-- 14) 兑换使用流水：redemption_uses **没有 type 列**（0001:71 只有 code_id）⇒ 靠
--     EXISTS 关联兑换码判类型；关联不上的行（理论上不存在，FK 保证）保持原值。
UPDATE public.redemption_uses
   SET value = value * 10000
 WHERE value <> 0
   AND EXISTS (
       SELECT 1
         FROM public.redemption_codes c
        WHERE c.id = public.redemption_uses.code_id
          AND c.type IN ('balance', 'temp_balance')
   );

-- 15) 设置项里的两个金额默认值（整数串）。用 numeric 中转：值形如 "500000"，
--     直接 ::bigint 在超界脏值上会 22003 让整条迁移失败，而这两行的语义是「运维
--     可改的金额默认值」——脏值不该阻断单位升级。非整数串一律**不动**（静默保留 =
--     该行仍是旧单位，运维按新单位人工修正；不猜、不四舍五入）。
UPDATE public.settings
   SET value = (value::numeric * 10000)::text,
       updated_at = now()
 WHERE key IN ('default_user_balance', 'default_user_temp_balance')
   AND value ~ '^-?[0-9]+$';

-- ⚠ 非法值的提示**不在这里**：本仓的迁移文本 lint 禁止 `DO $…` 块
-- （internal/db/migrate/migrate.go:568，理由：dollar-quoting 让 lint 出现盲区），
-- 而 `RAISE NOTICE` 只有 PL/pgSQL 里才有。等价提示由 `-migrate up` 的 preflight 在
-- Go 侧打印（cmd/server/migrate_preflight.go 的 reportUnscalableSettings）：迁移前
-- 扫这两个键，非整数串逐行 WARN「保留原值、请按新单位人工修正」。SQL 侧只保证
-- 「非法值一个字节都不改」这一条不变式。
