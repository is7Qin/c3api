-- The cashier cutoff is separate from the order lifetime. Local checkouts keep NULL.
SET search_path = public;

ALTER TABLE public.orders ADD COLUMN checkout_expires_at timestamptz NULL;
