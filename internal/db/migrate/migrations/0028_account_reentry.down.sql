-- ROLLBACK DROPS: accounts_live_id, account_set_watermark and accounts.quota_unblocked_at_delete.
-- Only before reopening traffic or writes. A zero revision does not prove the system was idle.
SET search_path = public;
LOCK TABLE public.accounts, public.account_set_watermark IN ACCESS EXCLUSIVE MODE;

DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM public.accounts WHERE quota_unblocked_at_delete) THEN
        RAISE EXCEPTION 'cannot roll back 0028: quota_unblocked_at_delete evidence exists';
    END IF;
    IF NOT EXISTS (SELECT 1 FROM public.account_set_watermark WHERE id = 1 AND revision = 0) THEN
        RAISE EXCEPTION 'cannot roll back 0028: account_set_watermark is missing or no longer at zero';
    END IF;
END $$;

DROP INDEX public.accounts_live_id;
DROP TABLE public.account_set_watermark;
ALTER TABLE public.accounts DROP COLUMN quota_unblocked_at_delete;
