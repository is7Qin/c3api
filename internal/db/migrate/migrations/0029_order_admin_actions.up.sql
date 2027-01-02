-- Append-only evidence. The order remains the sole source of payment and subscription state.
SET search_path = public;

CREATE TABLE public.order_admin_actions (
    order_id bigint NOT NULL REFERENCES public.orders (id) ON DELETE RESTRICT,
    action text NOT NULL,
    actor_id bigint NOT NULL CHECK (actor_id > 0), -- historical ID, not a live user reference
    from_status text,
    reason text NOT NULL CHECK (
        char_length(reason) BETWEEN 1 AND 256
        AND reason COLLATE pg_unicode_fast !~ '^[[:space:]]|[[:space:]]$|[[:cntrl:]]'
    ),
    receipt_ref text UNIQUE CHECK (
        receipt_ref COLLATE "C" ~ '^[A-Z0-9][A-Z0-9_-]{0,15}:[A-Z0-9][A-Z0-9._/-]{0,79}$'
    ),
    balance_log_id bigint UNIQUE REFERENCES public.balance_logs (id) ON DELETE RESTRICT,
    override_used boolean,
    created_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (order_id, action),
    CONSTRAINT order_admin_actions_shape CHECK (
        (action = 'close' AND from_status IS NOT NULL AND from_status = 'pending'
            AND receipt_ref IS NULL AND balance_log_id IS NULL AND override_used IS NOT NULL)
        OR (action = 'force_pay' AND from_status IS NOT NULL AND from_status IN ('pending', 'closed')
            AND receipt_ref IS NOT NULL AND balance_log_id IS NULL AND override_used IS NULL)
        OR (action = 'manual_credit' AND from_status IS NULL
            AND receipt_ref IS NOT NULL AND balance_log_id IS NULL AND override_used IS NULL)
        OR (action = 'manual_link' AND from_status IS NULL AND receipt_ref IS NOT NULL
            AND balance_log_id IS NOT NULL AND balance_log_id > 0 AND override_used IS NULL)
    )
);

CREATE UNIQUE INDEX order_admin_actions_one_payment
    ON public.order_admin_actions (order_id) WHERE action <> 'close';
