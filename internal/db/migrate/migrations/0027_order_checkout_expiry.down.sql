-- ROLLBACK DROPS: hosted checkout deadlines. Disable sales and settle outstanding orders first.
SET search_path = public;

ALTER TABLE public.orders DROP COLUMN checkout_expires_at;
