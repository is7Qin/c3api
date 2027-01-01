-- Stop all old writers first. Existing tombstones have no proof of quota availability.
SET search_path = public;

ALTER TABLE public.accounts ADD COLUMN quota_unblocked_at_delete boolean NOT NULL DEFAULT false;
ALTER TABLE public.accounts ADD CONSTRAINT accounts_quota_unblocked_at_delete_check
    CHECK (NOT quota_unblocked_at_delete OR deleted_at IS NOT NULL);

CREATE TABLE public.account_set_watermark (
    id smallint PRIMARY KEY CHECK (id = 1),
    revision bigint NOT NULL CHECK (revision >= 0)
);
INSERT INTO public.account_set_watermark (id, revision) VALUES (1, 0);

CREATE INDEX accounts_live_id ON public.accounts (id) WHERE deleted_at IS NULL;
