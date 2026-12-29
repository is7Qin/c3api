-- 0026_stream_observation: expand err_logs only. No backfill, defaults or indexes.
-- NULL signals = not observed; 0 = observed without any of the following signals.
-- Append-only bit positions (domain.StreamSignals); no causal order or attribution:
-- 0 request_canceled, 1 request_deadline, 2 downstream_io_error,
-- 3 write_budget_claimed, 4 sdk_read_canceled, 5 source_read_canceled,
-- 6 gateway_budget_expired. Only known bits are written.
-- Business bytes exclude preludes, heartbeats and errors; NULL = not measured.
-- Source terminal seen is not a delivery guarantee; NULL = unknown/not applicable.
-- The parent ALTER propagates to existing partitions. Keep the runner lock budget.
SET search_path = public;

ALTER TABLE public.err_logs ADD COLUMN stream_signals smallint NULL;
ALTER TABLE public.err_logs ADD COLUMN stream_business_bytes bigint NULL;
ALTER TABLE public.err_logs ADD COLUMN stream_source_terminal_seen boolean NULL;
