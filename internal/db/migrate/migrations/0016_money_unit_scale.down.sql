-- 0016_money_unit_scale.down.sql — 回滚 0016。
--
-- ROLLBACK DROPS: 不删表/列，但**会丢精度**：新单位下记账的尾数（1e-9 USD 级）在
-- /10000 时被整数截断丢掉（最多每行 9999 单位 ≈ $0.000009999）。因此 down 只用于
-- 「回滚到旧二进制」这一个场景，且必须在那之前先把实例缩到 0（与 up 的 preflight
-- 同因：混合单位无法事后区分）。
--
-- 为什么不做「四舍五入」补偿：down 的语义是恢复旧库形状给旧二进制用，任何补偿都会
-- 让回滚后的账目与回滚前对不上（且补偿本身也是猜测）。整数截断是**声明过的损失**。
--
-- 只还原数据，不改形状（本迁移没有 DDL）；与 0016 up 逐表逐列同集，反方向 /10000。
SET search_path = public;
SET LOCAL lock_timeout = '0';

UPDATE public.users SET balance = balance / 10000 WHERE balance <> 0;
UPDATE public.users SET balance_warning_threshold = balance_warning_threshold / 10000 WHERE balance_warning_threshold <> 0;

UPDATE public.keys SET quota = quota / 10000 WHERE quota <> 0;
UPDATE public.keys SET quota_used = quota_used / 10000 WHERE quota_used <> 0;

UPDATE public.temp_balances SET amount = amount / 10000 WHERE amount <> 0;
UPDATE public.balance_logs SET amount = amount / 10000 WHERE amount <> 0;
UPDATE public.balance_logs SET balance_after = balance_after / 10000 WHERE balance_after <> 0;

UPDATE public.price_entries SET input_per_m = input_per_m / 10000 WHERE input_per_m IS NOT NULL;
UPDATE public.price_entries SET output_per_m = output_per_m / 10000 WHERE output_per_m IS NOT NULL;
UPDATE public.price_entries SET cache_read_per_m = cache_read_per_m / 10000 WHERE cache_read_per_m IS NOT NULL;
UPDATE public.price_entries SET cache_write_per_m = cache_write_per_m / 10000 WHERE cache_write_per_m IS NOT NULL;
UPDATE public.price_entries SET cache_write_1h_per_m = cache_write_1h_per_m / 10000 WHERE cache_write_1h_per_m IS NOT NULL;
UPDATE public.price_entries SET img_in_tok_per_m = img_in_tok_per_m / 10000 WHERE img_in_tok_per_m IS NOT NULL;
UPDATE public.price_entries SET img_out_tok_per_m = img_out_tok_per_m / 10000 WHERE img_out_tok_per_m IS NOT NULL;
UPDATE public.price_entries SET price_per_call = price_per_call / 10000 WHERE price_per_call IS NOT NULL;
UPDATE public.price_entries SET price_per_image = price_per_image / 10000 WHERE price_per_image IS NOT NULL;

UPDATE public.price_variants SET set_input_per_m = set_input_per_m / 10000 WHERE set_input_per_m IS NOT NULL;
UPDATE public.price_variants SET set_output_per_m = set_output_per_m / 10000 WHERE set_output_per_m IS NOT NULL;
UPDATE public.price_variants SET set_cache_read_per_m = set_cache_read_per_m / 10000 WHERE set_cache_read_per_m IS NOT NULL;
UPDATE public.price_variants SET set_cache_creation_per_m = set_cache_creation_per_m / 10000 WHERE set_cache_creation_per_m IS NOT NULL;
UPDATE public.price_variants SET set_img_in_tok_per_m = set_img_in_tok_per_m / 10000 WHERE set_img_in_tok_per_m IS NOT NULL;
UPDATE public.price_variants SET set_img_out_tok_per_m = set_img_out_tok_per_m / 10000 WHERE set_img_out_tok_per_m IS NOT NULL;
UPDATE public.price_variants SET set_price_per_call = set_price_per_call / 10000 WHERE set_price_per_call IS NOT NULL;
UPDATE public.price_variants SET set_price_per_image = set_price_per_image / 10000 WHERE set_price_per_image IS NOT NULL;

UPDATE public.group_price_override_rules SET set_input_per_m = set_input_per_m / 10000 WHERE set_input_per_m IS NOT NULL;
UPDATE public.group_price_override_rules SET set_output_per_m = set_output_per_m / 10000 WHERE set_output_per_m IS NOT NULL;
UPDATE public.group_price_override_rules SET set_cache_read_per_m = set_cache_read_per_m / 10000 WHERE set_cache_read_per_m IS NOT NULL;
UPDATE public.group_price_override_rules SET set_cache_creation_per_m = set_cache_creation_per_m / 10000 WHERE set_cache_creation_per_m IS NOT NULL;
UPDATE public.group_price_override_rules SET set_img_in_tok_per_m = set_img_in_tok_per_m / 10000 WHERE set_img_in_tok_per_m IS NOT NULL;
UPDATE public.group_price_override_rules SET set_img_out_tok_per_m = set_img_out_tok_per_m / 10000 WHERE set_img_out_tok_per_m IS NOT NULL;
UPDATE public.group_price_override_rules SET set_price_per_call = set_price_per_call / 10000 WHERE set_price_per_call IS NOT NULL;
UPDATE public.group_price_override_rules SET set_price_per_image = set_price_per_image / 10000 WHERE set_price_per_image IS NOT NULL;

UPDATE public.supplier_balances SET available = available / 10000 WHERE available <> 0;
UPDATE public.supplier_balances SET lifetime_credited = lifetime_credited / 10000 WHERE lifetime_credited <> 0;
UPDATE public.supplier_balances SET lifetime_paid = lifetime_paid / 10000 WHERE lifetime_paid <> 0;

-- ⚠ 已知边界：`supplier_settlements.amount_millis` / `supplier_frozen_chunks.amount` 带
-- `CHECK (> 0)`，1..9999 单位的行 /10000 归 0 ⇒ 违反 CHECK ⇒ 整条 down **回滚并报 23514**。
-- 这是有意的：静默留下 0 金额行会让旧二进制把它当合法资金行读进去。真遇到就由运维先
-- 处理这批行（结清/删除），再重跑 down——单事务保证失败时库里一个字节都没改。
UPDATE public.supplier_settlements SET amount_millis = amount_millis / 10000 WHERE amount_millis <> 0;
UPDATE public.supplier_frozen_chunks SET amount = amount / 10000 WHERE amount <> 0;

UPDATE public.usage_logs SET cost = cost / 10000 WHERE cost <> 0;
UPDATE public.usage_logs SET raw_cost = raw_cost / 10000 WHERE raw_cost <> 0;
UPDATE public.usage_logs SET supplier_earn_millis = supplier_earn_millis / 10000 WHERE supplier_earn_millis <> 0;
UPDATE public.usage_logs SET price_input_millis = price_input_millis / 10000 WHERE price_input_millis IS NOT NULL;
UPDATE public.usage_logs SET price_output_millis = price_output_millis / 10000 WHERE price_output_millis IS NOT NULL;
UPDATE public.usage_logs SET price_cache_read_millis = price_cache_read_millis / 10000 WHERE price_cache_read_millis IS NOT NULL;
UPDATE public.usage_logs SET price_cache_creation_millis = price_cache_creation_millis / 10000 WHERE price_cache_creation_millis IS NOT NULL;
UPDATE public.usage_logs SET price_cache_creation_1h_millis = price_cache_creation_1h_millis / 10000 WHERE price_cache_creation_1h_millis IS NOT NULL;
UPDATE public.usage_logs SET price_per_call_millis = price_per_call_millis / 10000 WHERE price_per_call_millis IS NOT NULL;

UPDATE public.supplier_reconciliation SET gross_cost = gross_cost / 10000 WHERE gross_cost <> 0;
UPDATE public.supplier_reconciliation SET earned = earned / 10000 WHERE earned <> 0;

UPDATE public.usage_stats SET cost = cost / 10000 WHERE cost <> 0;
UPDATE public.usage_stats SET raw_cost = raw_cost / 10000 WHERE raw_cost <> 0;
UPDATE public.usage_entity_stats SET cost = cost / 10000 WHERE cost <> 0;
UPDATE public.usage_entity_stats SET raw_cost = raw_cost / 10000 WHERE raw_cost <> 0;

UPDATE public.orders SET credit_milli = credit_milli / 10000 WHERE credit_milli <> 0;

UPDATE public.redemption_codes
   SET value = value / 10000
 WHERE type IN ('balance', 'temp_balance')
   AND value <> 0;

UPDATE public.redemption_uses
   SET value = value / 10000
 WHERE value <> 0
   AND EXISTS (
       SELECT 1
         FROM public.redemption_codes c
        WHERE c.id = public.redemption_uses.code_id
          AND c.type IN ('balance', 'temp_balance')
   );

-- 与 up 同一条纪律：`numeric` 中转，**不要**在中途 `::bigint`。值形如
-- "5000000000"，但运维可能把它改成超出 int64 的合法数字串；`::bigint` 会在这种
-- 脏值上抛 22003 让整条 down 回滚——up 侧已刻意规避这个失败面（见 up 的第 15 段），
-- down 若把它请回来，rollback 会卡在一行运维手改过的设置上。trunc 保持 up 的
-- `col * 10000` 整数语义（除回来仍是整数，非整数串按下面的 WHERE 原样跳过）。
UPDATE public.settings
   SET value = trunc(value::numeric / 10000)::text,
       updated_at = now()
 WHERE key IN ('default_user_balance', 'default_user_temp_balance')
   AND value ~ '^-?[0-9]+$';
