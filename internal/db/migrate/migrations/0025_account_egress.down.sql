-- ROLLBACK DROPS: accounts.additional_proxy_ids and accounts.bps_auth_epoch only when redundant.
-- Stop all instances before rollback; the lock protects both checks through the column drops.
SET search_path = public;
LOCK TABLE public.accounts IN ACCESS EXCLUSIVE MODE;

DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM public.accounts WHERE additional_proxy_ids <> '[]'::jsonb) THEN
        RAISE EXCEPTION 'cannot roll back 0025: reduce each account to one proxy or direct access before dropping additional_proxy_ids';
    END IF;
    IF EXISTS (SELECT 1 FROM public.accounts WHERE bps_auth_epoch <> identity_revision) THEN
        RAISE EXCEPTION 'cannot roll back 0025: independent bps_auth_epoch still in use; reauthorize affected accounts first';
    END IF;
END $$;

ALTER TABLE public.accounts DROP COLUMN bps_auth_epoch, DROP COLUMN additional_proxy_ids;
