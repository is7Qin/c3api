-- ROLLBACK DROPS: the empty order_admin_actions table and its unique indexes.
SET search_path = public;
LOCK TABLE public.order_admin_actions IN ACCESS EXCLUSIVE MODE;

DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM public.order_admin_actions) THEN
        RAISE EXCEPTION 'cannot roll back 0029: order_admin_actions contains evidence; fix forward';
    END IF;
END $$;

DROP TABLE public.order_admin_actions;
