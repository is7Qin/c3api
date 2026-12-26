-- Stop all older instances first: they understand only proxy_id and use K for BPS ownership.
-- The first binding stays in proxy_id. Existing rows need no backfill.
SET search_path = public;

ALTER TABLE public.accounts ADD COLUMN additional_proxy_ids jsonb NOT NULL DEFAULT '[]'::jsonb;
ALTER TABLE public.accounts ADD COLUMN bps_auth_epoch bigint NULL;

ALTER TABLE public.accounts
    ADD CONSTRAINT accounts_additional_proxy_ids_check CHECK (
        jsonb_typeof(additional_proxy_ids) = 'array'
        AND jsonb_array_length(additional_proxy_ids) <= 15
        AND (proxy_id IS NOT NULL OR additional_proxy_ids = '[]'::jsonb)
    ),
    ADD CONSTRAINT accounts_bps_auth_epoch_check CHECK (
        bps_auth_epoch IS NULL OR bps_auth_epoch BETWEEN 1 AND identity_revision
    );
