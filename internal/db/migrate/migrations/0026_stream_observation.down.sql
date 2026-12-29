-- ROLLBACK DROPS: err_logs stream_signals, stream_business_bytes, stream_source_terminal_seen and their evidence on all partitions.
-- Rolling back the application alone does not require dropping these columns.
SET search_path = public;

ALTER TABLE public.err_logs DROP COLUMN IF EXISTS stream_source_terminal_seen;
ALTER TABLE public.err_logs DROP COLUMN IF EXISTS stream_business_bytes;
ALTER TABLE public.err_logs DROP COLUMN IF EXISTS stream_signals;
