# c3api Helm chart

Deploys the [c3api](https://github.com/is7qin/c3api) gateway on Kubernetes.

The chart deploys **only the application**. PostgreSQL and Redis are **not
bundled** — you must point the chart at external instances.

## Requirements

- Kubernetes 1.25+ (uses `apps/v1`, `networking.k8s.io/v1`, `policy/v1`)
- Helm 3
- An external PostgreSQL and Redis reachable from the cluster

## Installing

```bash
helm install c3api ./deploy/helm \
  --set externalDatabase.dsn='postgres://user:pass@db:5432/c3api?sslmode=disable' \
  --set externalRedis.addr='redis:6379' \
  --set secrets.jwtSecret='<random-long-string>'
```

`externalDatabase.dsn`/`externalRedis.addr` and `secrets.jwtSecret` are
**required**; rendering fails with a `required` error if they are missing.

## Upgrading

**Before upgrading to 0029, [block and drain admin order writes](#manual-order-actions-0029).**
Older servers accept a forced close without a password.

**Crossing schema 0028 requires downtime.** Follow the [account re-entry steps](#account-re-entry-0028)
before running the upgrade, including when crossing [0025](#account-egress-0025)
in the same window. Neither boundary permits a rolling upgrade or automatic rollback.

```bash
helm upgrade c3api ./deploy/helm -f my-values.yaml
```

Changing `config.content` (or `secrets.jwtSecret` when
`secrets.create=true`) updates a checksum annotation and triggers a rolling
restart.

**The app no longer creates its schema at startup.** `migrations.job.enabled`
(default `true`) renders a `pre-install,pre-upgrade` hook Job that runs the same
image with `-migrate up`, so a failed migration stops `helm upgrade` before the
Deployment rolls and old pods keep serving. With it disabled you must run that
command yourself first:

```bash
kubectl run c3api-migrate --rm -it --restart=Never \
  --image=<same image> -- -config "" -migrate up
```

The Job never passes `-allow-contract` (schema shrinkage is irreversible and
stays an explicit operator action). A pod that finds an unusable schema stays
alive and NotReady: `/healthz` 200, `/readyz` 503, business surfaces 503, and
the log says `run c3api -migrate up`.

This image requires schema **0029**. `-migrate up -target N` stops at N (0 =
image head); it never downgrades a newer database. Even when nothing is applied,
the CLI provisions daily partitions for the version **actually reached**: six
parents from 0001, `attempt_logs` from 0003 and `usage_org_group_hourly` from
0021. A missing required parent is an error. Check `-migrate status` before
retrying: completed migrations have already committed.

### Manual order actions (0029)

`0029_order_admin_actions` adds an empty audit table without changing orders
or the 0024 contract. The migration does not enforce a shutdown when upgrading
from 0028. Readiness alone cannot tell you whether a server still accepts
passwordless forced closes.

1. Block all writes under `/api/admin/orders` at every entry point, including
   direct API clients. Drain in-flight admin order requests. **If you cannot
   isolate these writes, stop the service for the upgrade.** If crossing 0028,
   follow the [downtime procedure](#account-re-entry-0028) as well.
2. Run `-migrate up` with the 0029 image or its Helm hook. Check `-migrate status`
   and `-migrate verify`: head **0029**, contract **0024**, no pending migrations
   or checksum mismatches, serve mode.
3. Replace every old server and the console UI. Keep writes blocked until an
   authenticated admin check against the new release confirms that the old
   `{"force":true}` close request is rejected with **400** without changing an
   order. Use a test order, not a customer's order. Then reopen writes.

**Do not roll back to the old binary**: that restores passwordless forced
closes. An explicit destructive down locks `order_admin_actions` and can drop
it only while empty. Once any evidence exists, **fix forward only**. Never
clear the table to force a rollback; it protects against duplicate credits.

### Account re-entry (0028)

The version numbers below describe an upgrade **ending at 0028**. For a
direct upgrade from an earlier version to 0029, keep the downtime and account
checks, but migrate to 0029, start only the 0029 image and complete the
[admin order checks](#manual-order-actions-0029) before reopening writes.

`0028_account_reentry` keeps the contract at 0024. An older instance can
still appear ready, revive a deleted account in place and use a different
concurrency key. **Never run old and new instances together.**

1. Verify a restorable backup including the migration ledger. Budget time
   for the account constraint check and the `accounts_live_id` index build:
   the migration scans existing accounts, including deleted rows, while
   holding the table lock. If GMPay is enabled, disable sales and keep
   processing signed notifications until outstanding hosted orders settle.
2. Block new traffic and management writes. Drain in-flight requests,
   WebSockets and background writes. Scale every deployment sharing the
   database to zero, stop all other old processes and prevent restarts.
3. Wait at least **20 seconds** after the last process stops. Confirm the
   discovery heartbeats (`c3api:cluster:members`, 20s key TTL) and old
   concurrency reports (`c3api:conc:*`, 16s key TTL) have expired. Do not
   clear Redis or delete history to simulate a drain. The `-migrate up`
   preflight checks discovery, not concurrency or actual process shutdown.
   If it reports live members or Redis is unavailable, keep the window
   closed and resolve the cause; do not bypass the check.
4. Run `-migrate up` with the new image, or use the Helm migration Job
   with replicas still at zero. For pending contract steps, follow their
   prerequisites below and run `-migrate up -allow-contract` manually.
   Check `-migrate status` and `-migrate verify`: expect head **0028**,
   contract **0024**, no pending or mismatched migrations and serve mode.
   If migration fails, keep all instances stopped and inspect the ledger.
5. Cold-start all replicas with **only the 0028 image**. Check `/healthz`,
   `/readyz`, the initial route load, account IDs, enabled states and
   bindings before reopening traffic, management writes and sales. Existing
   accounts keep their IDs and status. Deleted Codex accounts have no
   historical quota evidence: on re-entry the new account starts disabled.
   Verify eligibility and enable each one explicitly; this quota rule does
   not apply to BPS.

Codex accounts in a shared cache domain can keep the same thread and turn
IDs, but a replacement account does not inherit the previous account's
`turn-state` hint, even with identical credentials. Older hints cannot be
attributed to a gateway account. After upgrade, even unchanged accounts in
private domains may miss hints until they receive valid new ones. This can
happen more than once and does not mean every `previous_response_id` will
fail. Do not migrate or delete conversation records.

**Rollback to 0027 is only for the same maintenance window.** Confirm no
writes or traffic have resumed, drain and stop all processes again, then
run `-migrate down -allow-destructive` once with the 0028 image. The runner
locks both tables and refuses if `quota_unblocked_at_delete` is true on any
row or the `account_set_watermark` row is missing or nonzero. A refusal
preserves the index, data and ledger. All-false evidence and revision zero
do **not** prove the system stayed idle. Confirm head **0027** with
`-migrate status` and run `-migrate verify` with the 0027 image before
starting it. After writes or traffic resume, **fix forward only**. An image
rollback cannot undo new IDs, restore old bindings or merge billing history.
Do not move bindings back by hand, backfill evidence or overwrite financial
records.

### Hosted checkout (0027)

**Only for a 0026 → 0027 rollout**, run `-migrate up -target 27` before
rolling out the 0027 pods. The additive `0027_order_checkout_expiry`
migration adds nullable `orders.checkout_expires_at` without a backfill.
It does not change `orders.expires_at` or the contract watermark. The 0027
image stays NotReady at 0026. Wait until **every replica** is updated before
enabling GMPay.

**Application rollback:** Disable GMPay sales first. Keep the new pods serving
signed notifications until all outstanding orders settle. Only then roll back
to the previous 0026 image, leaving schema 0027 in place. The previous image
cannot verify GMPay callbacks. Do not run [the down migration](#rollback).

### Stream observations (0026)

**Only for a 0025 → 0026 rollout**, check the lock budget for `err_logs` and
its partitions, then apply `0026_stream_observation` with `-migrate up -target 26`
before rolling out the 0026 pods. At head 0025 they stay NotReady. The migration adds three
nullable columns without a backfill. Existing rows and writes from 0025 pods
leave them `NULL`. Finish the backend rollout before using the new console.

**Application rollback:** Keep schema 0026 and use only the previous
0025-compatible image. Do not run [the down migration](#rollback).

### Account egress (0025)

`0025_account_egress` adds columns but keeps the contract at 0024. An older
image can appear ready while ignoring all but the first proxy and looking up
BPS credentials by identity revision instead of the independent auth epoch.
**Never mix versions across 0025 or run a pre-0025 image on schema 0025 or later.**
The steps below target 0025. For 0028 follow the [account re-entry procedure](#account-re-entry-0028).

1. Verify a restorable backup. Drain traffic, scale **all** gateway deployments
   sharing the database to zero (`kubectl scale deploy/<name> --replicas=0`)
   and confirm the old pods have stopped. Keep them stopped.
2. Wait at least **20 seconds** for Redis discovery heartbeats to expire. If
   `-migrate up` reports live members or cannot reach Redis, resolve that
   before retrying. An empty heartbeat set alone does not prove pods stopped.
3. Migrate with the **new image**. From 0024, the `helm upgrade` pre-upgrade
   Job runs `-migrate up`. If an earlier contract is pending, complete its
   prerequisites below and run `-migrate up -allow-contract` manually first.
4. After migration succeeds, restore the desired replica count with **only the
   new image**. If the Job fails, keep replicas at zero, check `-migrate status`
   and fix the failure before retrying.

**Downgrading to 0024:** Prefer a forward fix or restore a verified pre-upgrade
backup. The down migration refuses to drop either column if any account has
nonempty `additional_proxy_ids` or a non-null `bps_auth_epoch` different from
`identity_revision`. A refusal leaves the data and migration ledger intact.
Use the **0025** application to reduce each account to one proxy or direct
access, then reauthorize affected BPS accounts. Do not overwrite epochs by
hand. Drain and stop all replicas again, run `-migrate down -allow-destructive`
with the 0025 image and confirm head **0024** with `-migrate status`. Run
`-migrate verify` with the intended image before starting it.

### One-time contract step (probe facts-only release)

The first `*_contract` migration in the tree
(`0011_probe_legacy_contract`) deletes
`probe_rule_state.outcome`, `probe_rule_state.reason` and
`probe_rules.group_id`. The Job above still runs a plain `-migrate up`, so the
contract must be executed by hand, **before** the new image rolls out. It is
also needed for a brand-new installation: a plain `-migrate up` against an empty
database is refused by the same gate (`--set migrations.job.enabled=false` is
not a migration).

Order matters, and it is not the usual one:

1. **Scale the old replicas to 0** (or stop the old Deployment).
2. Run the contract with the **new** image and the same configuration:

   ```bash
   # A (recommended): reuse the chart's Secret through --overrides
   kubectl run c3api-migrate-contract --rm -it --restart=Never      --image=<this release's image> --overrides='
   {"spec":{"containers":[{"name":"m","image":"<this release's image>",
     "args":["-config","","-migrate","up","-allow-contract"],
     "env":[{"name":"C3API_DB_DSN","valueFrom":{"secretKeyRef":{"name":"<release>-c3api","key":"db-dsn"}}},
            {"name":"C3API_REDIS_ADDR","valueFrom":{"secretKeyRef":{"name":"<release>-c3api","key":"redis-addr"}}},
            {"name":"C3API_AUTH_JWT_SECRET","valueFrom":{"secretKeyRef":{"name":"<release>-c3api","key":"auth-jwt-secret"}}}]}]}}'

   # B: literal env (`--env` cannot take secretKeyRef) — read the DSN with `read -s` first,
   # otherwise it lands in your shell history.
   read -rs C3API_DB_DSN; read -rs C3API_REDIS_ADDR; read -rs C3API_AUTH_JWT_SECRET
   kubectl run c3api-migrate-contract --rm -it --restart=Never      --image=<this release's image>      --env=C3API_DB_DSN="$C3API_DB_DSN"      --env=C3API_REDIS_ADDR="$C3API_REDIS_ADDR"      --env=C3API_AUTH_JWT_SECRET="$C3API_AUTH_JWT_SECRET"      -- -config "" -migrate up -allow-contract
   ```

   Compose instead of Helm: `docker compose run --rm app -migrate up -allow-contract`.
3. `helm upgrade` (or `docker compose up -d`) to start the new replicas.

Three consequences to plan for:

1. **A running old pod does not become readonly.** The schema verdict is a
   startup-only decision, so an old replica keeps serving against the shrunken
   schema and answers `42703` (500 on the probe rule/state surfaces) instead of
   a clean 503.
2. **Hence the order above.** Skipping step 1 opens a window where old pods
   serve `42703`; and an old pod that *restarts* after the contract is judged
   readonly by `db_contract(11) > binary_contract(old)`. Expect one controlled
   interruption during the window.
3. **The step is irreversible.** The dropped `group_id` values and the
   `outcome`/`reason` mirrors are discarded; `-migrate down` restores the
   *shape* only (and needs `-allow-destructive`), so do not plan a rollback to a
   pre-contract image.

### One-time contract step (subscription contract release, `0024`)

A later release carries `0024_subscription_contract` — the tree's **third**
`*_contract` migration (after `0011` / `0013`), and the first one that only
*adds* constraints to existing tables:

- `temp_balances.user_id → users.id` changes from `ON DELETE NO ACTION` to
  `ON DELETE CASCADE` (deleting a user must clear their credit rows);
- two partial uniques on `orders`: one pending subscription order per user
  (`orders_one_pending_subscription_per_user`) and one pending order per
  (subscription, cycle, segment) (`orders_one_pending_segment`);
- one partial index `orders_subscription_slot` used by the subscription sweep.

For the **0024 binary only**, `migrate.RequiredVersion` stayed 23 while
`DBContract` moved from 13 to 24. The following comparison describes that
release, not the current image, which requires 0029:

| binary \ database | head 23, contract 13 | head 24, contract 24 |
|---|---|---|
| old binary (contract 13) | serves | **readonly** after restart |
| new binary (contract 24) | **serves** (plain serve: `db_head(23) >= required(23)`, `db_contract(13) < binary_contract(24)`) | serves |

The two watermarks are judged separately, and only one of them can make this
release readonly:

- **head** — the gate is `db_head < RequiredVersion`, and `RequiredVersion` stays
  **23**: a head-23 database is exactly *at* the required version, so it serves.
  `db_head(23) < binary_head(24)` is **not** what decides this — head 22 (< 24,
  and below the required version) would be readonly.
- **contract** — only `db_contract > binary_contract` (a contraction this binary
  does not know) is readonly. `db_contract(13) < binary_contract(24)` is the
  normal "contract step not run yet" state ⇒ no readonly, and because `db_head`
  is also not ahead of `binary_head` there is no expand-only WARN either:
  **silent** serve.

So the window is the same shape as the `0011` step below — scale the old
replicas to 0, run the contract by hand with the **new** image, then
`helm upgrade` — but the *reason* is different: not "the old pod would read a
dropped column" but "a restarted old pod is judged readonly by
`db_contract(24) > binary_contract(13)`" (the previous release's binary derives
its `BinaryContract` from its highest contract migration, `0013`).

**Clean the duplicate pending orders first.** Creating the two partial uniques
fails with `23505` + `DETAIL: Key (…) is duplicated` if the database already
holds more than one pending subscription order per user (or per slot); the
migration is a single transaction, so it rolls back and the database stays at
23. The operator-only cleanup statements (close the older rows, keep the newest
— rows are never deleted) are in the header of
`internal/db/migrate/migrations/0024_subscription_contract.up.sql` and in
`internal/db/migrate/AGENTS.md`. They **must all three run before the migration**:
(a) closes the extra pending order per user, (b) the extra pending order per
(subscription, cycle, segment), and (c) every pending order left on a
**terminal** subscription (`canceled` / `expired`) or with no subscription at
all — those can never be fulfilled again and only occupy the new
one-pending-order-per-user slot, which would leave the affected users with a
permanent `409` checkout until the application cleans them up lazily. The
application side is already tightened in the same release (checkout closes the
previous pending order **and** the ones hanging on terminal subscriptions,
revocation closes every pending order of the subscription, the sweep treats the
new unique as an expected `Warn`), so the cleanup is a **one-time historical**
step.

A closed order that the user still pays gets the existing "success callback for
a closed order" treatment: `fail_reason='closed'`, no cycle, no credit and **no
ledger row** (the money stays at the payment provider and needs a manual
refund). A `closed` order never enters the `Σ paid.credit_milli` cash-flow
snapshot, so the reconciliation figure is "we never booked it", not "we booked
it and delivered nothing".

The Job still never passes `-allow-contract`, so a plain `-migrate up` against
an empty database is refused (that includes brand-new installations: run the
contract step by hand there too, exactly as for `0011`).

### One-time stop-the-world step (money unit 1e-9 release)

`0016_money_unit_scale` changed the money unit at schema version 16.
It is a **data-only** migration with no DDL: it multiplies every amount column
in place by 10000, because the minimum money unit goes from `1e-5` USD ("毫分")
to `1e-9` USD. From this release on, one unit is `1e-9` USD
(`domain.MoneyUnitsPerUSD`); column names such as `*_millis` / `credit_milli`
are unchanged.

Unlike a contract migration this one is **not** opt-in: a plain `-migrate up`
applies it. What it needs instead is a **stopped cluster**, because a
mixed-version window cannot be told apart afterwards (an old pod reads the new
units as `x10000` balance, a new pod reads old units as `1/10000`). The migrate
Job therefore runs a preflight: it reads the discovery heartbeat set
(`c3api:cluster:members`) and **refuses** while any member is alive:

```
migrate up: preflight: refusing to apply [16] while 1 instance(s) are still heartbeating: [...]
金额单位变更必须先把实例缩到 0: scale to replicas=0, wait >= 20s ...
```

So the upgrade window is:

1. **Scale to 0**: `kubectl scale deploy/<release>-c3api --replicas=0` (or
   `docker compose down` for compose deployments).
2. **Wait at least 20 s** so the discovery key expires (`discovery.go` `keyTTL`
   = 20 s; members are pruned after `memberTTL` = 15 s of silence).
3. **`helm upgrade`** — the pre-upgrade Job runs `-migrate up`, the preflight
   sees no live member and the scaling transaction runs.
4. **Scale back up** (the Deployment that comes with the release does this).

"Automatic" still means *no hand-written SQL*: the Job runs by itself, but the
window is down. If you know the heartbeats are stale (a killed pod, still
inside the 20 s key TTL) you can skip the wait: run the migration by hand with
`-migrate up -allow-live-members` (same `kubectl run` shape as the contract
step below) and let the Job find nothing left to apply. That flag is the only
way past the gate and it is deliberately **not** wired into the chart's Job. If
Redis is unreachable the preflight fails closed for the same reason — you
cannot prove "nobody is serving" without it.

**How long step 3 takes, and what to do about the ceiling.** `0016` is a
single-transaction `UPDATE` over every amount column, so its cost is the table
size, not the lock: measured on real PostgreSQL, **1e6 `usage_logs` rows took
545 s / 634 s** on a quiet instance and **1083 s / 1105 s** while that instance
was still chewing the previous runs' dead tuples. So budget **~545-1105 s per 1e6
`usage_logs` rows** (1e6 rows ≈ a month of traffic at ~33k requests/day). Raise
the Job ceiling if your table is bigger:

```bash
helm upgrade … --set migrations.job.activeDeadlineSeconds=7200
```

The default `3600` covers ~3.3e6 rows at the worst observed rate (~6.6e6 at the
best); the CLI's own 2 h cap covers ~6.5e6-1.3e7. Timing out is **safe but
unhelpful**: the whole migration is one transaction, so a `DeadlineExceeded`
kill rolls back cleanly — no half-scaled table, no "some columns x10000 and
some not". What it does leave you with is the pre-upgrade hook failed and the
replicas still at 0, i.e. the window stays down until you raise the ceiling and
re-run `helm upgrade`. Watch the Job (`kubectl logs job/<release>-migrate -f`)
rather than assuming silence means a stuck lock.

<a id="rollback"></a>

#### Rollback prohibition (data migrations)

**After reopening 0028, fix forward only.** For earlier releases prefer a
forward fix or restore a verified backup, especially after money, organization
or subscription writes. `-migrate down -allow-destructive` removes **one**
applied version. There is no `down -target`. From 0029 it reaches only
[0028, if the evidence table is empty](#manual-order-actions-0029); from 0028 only
[0027, before reopening traffic or writes](#account-re-entry-0028); from 0027 only
0026, from 0026 only 0025, from 0025 only [0024](#account-egress-0025), from
0024 only 0023, from 0023 only 0022, and from 0021 only 0020. **None of them
permits starting a head-15 image.**

Before considering a step, check `-migrate status` with the current image, read
that version's `ROLLBACK DROPS` and prerequisites, drain work, stop all replicas
and other writers, and verify a restorable backup including the ledger. `down`
does not check Redis. Check the applied head again after the step; a successful
exit is not proof that the intended image can serve. In particular:

- **0027 → 0026** drops `orders.checkout_expires_at` and all stored cashier
  deadlines. Disable sales and settle outstanding hosted orders before stopping
  the gateway. The current image cannot serve at 0026.
- **0026 → 0025** drops the three stream observation columns and their data
  from every `err_logs` partition. The current image cannot serve at 0025.
- **0024 → 0023** drops the two partial uniques and the slot index on `orders`
  and restores `temp_balances → users` to `ON DELETE NO ACTION`. No row, table
  or column changes, so no data is lost — but the database stops enforcing
  "one pending subscription order per user" (the application-side cleanup still
  closes the previous one) and deleting a user can fail again with `23503`
  while credit rows exist. The 0024 image can still serve at head 23; the 0025
  image cannot. A later re-run of the contract meets the same duplicate-row
  preconditions.
- **0023 → 0022** drops subscription history and the subscription fields on
  orders. Export active subscriptions, plans, cycles and events first. The
  current image will start read-only on 0022.
- **0021 → 0020** drops the organization report partitions. Preserve them if
  needed. **0020 → 0019** loses invites and the audit log; export both first.
- **0019 → 0018** drops wallets, balance logs and member funding settings.
  Disable every organization and let billing settle all organization usage
  **before stopping workers**. The runner refuses if any organization is active
  or any organization charge is still unbilled. Passing this check does not
  preserve balances or receivables.
- **Only 0016 → 0015** divides amounts by 10000, truncating sub-`1e-5` USD
  remainders. A key quota of 1–9999 would become unlimited; the runner refuses
  that step. Supplier amounts subject to positive-value checks can also prevent
  rollback. A failed step leaves its data and ledger entry intact; it does not
  undo any earlier successful steps.

> **Never start a pre-0016 image against a database at 0016 or later.** That includes
> `kubectl rollout undo`, `helm rollback` (with or without `--no-hooks`), and
> "just pin the old tag for a minute". A pre-`0016` binary (its head is 15, it
> has no `needsZeroInstances` list at all) facing a head-16 database is waved
> through by the schema gate: `internal/db/migrate/migrate.go` only makes it
> `readonly` when the database is *behind* the binary, and `db_head > binary_head`
> is the "k8s rolled the Deployment back" case it deliberately serves (WARN,
> `/readyz` stays green — `cmd/server/schema_gate.go`). Because `0016` touches
> no DDL at all, **no 42703 / missing column / checksum error can fire**: the
> old binary reads every amount column perfectly happily, in the *old* unit.
> That is every balance, order and cost off by 10000×, silently.
>
> - **Only signal that it happened** — this exact startup line, from a
>   pre-`0016` binary (`cmd/server/wiring_infra.go` on that tag):
>
>   ```json
>   {"level":"warn","ts":"…","caller":"cmd/server/wiring_infra.go:193","msg":"schema gate: serving on the expand-only guarantee","detail":"database schema head 16 is ahead of this binary's head 15 (contract watermarks equal: 13); serving on the expand-only guarantee"}
>   ```
>
>   `logx` renders JSON, so that tag emits exactly `msg` + one `detail` string —
>   grep `serving on the expand-only guarantee` (or `is ahead of this binary's
>   head` inside `detail`). Newer binaries also log structured `db_head`,
>   `binary_head` and `binary_required` fields. They cannot help an old image
>   that predates `0016`. `/readyz` will **not** tell you either way.
> - **Recovery**: stop all writers immediately. If a wrong-unit image has
>   already written, reconcile those writes or restore a verified backup;
>   dividing mixed units cannot repair them. Before starting a head-15 image,
>   verify the applied head is exactly **0015** and the data is in the old
>   unit. Check for checksum mismatches with `-migrate status` and verify
>   compatibility using the intended image's `-migrate verify`.
> - **Why there is no code-level signal**: the gate can only judge what a
>   binary knows. `migrate.Decide` has no way to distinguish "expand-only ahead"
>   from "data migration ahead" for versions it does not contain (that is what
>   `db_head > binary_head` *means*), and the binary that is already mis-reading
>   the data cannot be patched from the future. So the ordering above — a
>   documentation/spec invariant enforced by review — is the control, not a
>   runtime check.

**What the preflight actually proves, and what it does not.** Its only source
of truth is the Redis discovery heartbeat (`discovery.go`: `keyTTL` = 20 s,
`memberTTL` = 15 s). So **"Redis is empty" does not mean "nobody is writing to
the database"**: a pod whose Redis connection died keeps serving writes while
its heartbeat is gone, and the preflight will wave the migration through.
`0016` sets `SET LOCAL lock_timeout = '0'` on purpose (atomic scaling), so the
`UPDATE` then waits on that pod's row locks *without a timeout* — in practice
the Job sits there until `activeDeadlineSeconds` kills it, the single
transaction rolls back (still no half-scaled table), and the window stays down.
That is the reason the wait in step 2 exists and the reason the documented
flow is `kubectl scale --replicas=0` rather than "restart and hope": a scaled
Deployment has no pod left to lose its heartbeat. If you suspect a zombie (a
pod that lost Redis but still serves), make sure it is **gone** — not just
quiet — before running step 3.

There is a **second, quieter** shape of the same hazard, and it does *not* need
row locks: a zombie that only **inserts** `usage_logs` rows (or writes an order /
balance row in a table `0016` does not `UPDATE`) never blocks the scaling
transaction, so `0016` commits normally and *succeeds* — and the rows that
landed after 0016 committed are written in the **old** unit, into a table the
new binary reads in the new unit. Nothing errors, nothing logs, and the Job
looks green. Mixed-unit rows in one table are worse than a stuck Job: a stuck
Job is visible and rolls back, while these rows are silently 10000× too small
and only surface as an unexplainable revenue/usage gap. Same conclusion, and it
is not about lock contention at all: **no instance may be alive while `0016`
runs**.

Two things the preflight cannot fix for you: `settings.default_user_balance` /
`default_user_temp_balance` are scaled only when their value is an integer
string (a non-numeric value is left untouched and reported as a WARN — fix it
by hand to the new unit), and any hand-built reporting query outside this repo
that assumed 1 USD = 100000 units must be updated.

## Uninstalling

```bash
helm uninstall c3api
```

This removes only the chart-managed resources; your external PostgreSQL and
Redis are untouched.

## Testing

```bash
helm test c3api
```

Runs a pod that `wget`s `/healthz` from the Service.

## Using an existing Secret / env-only mode

```bash
helm install c3api ./deploy/helm \
  --set secrets.create=false --set secrets.existingSecret=c3api-secrets \
  --set externalDatabase.existingSecret=c3api-secrets \
  --set externalRedis.existingSecret=c3api-secrets \
  --set config.inline=false
```

- `secrets.existingSecret` expects key `auth-jwt-secret` (required).
- `externalDatabase.existingSecret` expects key `db-dsn`.
- `externalRedis.existingSecret` expects key `redis-addr`.
- `config.inline=false` renders no ConfigMap and starts the container with
  `-config ""` (env-only); `C3API_SERVER_ADDR` is always injected so the process
  still listens on `app.port`.

## Gateway API (HTTPRoute)

The chart can expose the gateway through the Kubernetes **Gateway API** instead of
(or next to) an `Ingress`. It does **not** install the Gateway API CRDs or a
`Gateway` — those are cluster infrastructure. Set `httpRoute.enabled=true` and
point `httpRoute.parentRefs` at an existing `Gateway`:

```yaml
httpRoute:
  enabled: true
  parentRefs:
    - name: traefik-gateway
      namespace: kube-system
      sectionName: websecure
  hostnames:
    - c3api.example.com
```

Rules are rendered verbatim, but a rule that omits backendRefs — or carries an
empty list — always gets this chart's Service, so a rule that should carry no
backend cannot be expressed. Example with two paths, where the first attaches a
gateway-specific extension (here a Traefik `Middleware` that rewrites the path):

```yaml
httpRoute:
  rules:
    - matches:
        - path: { type: PathPrefix, value: /responses }
      filters:
        - type: ExtensionRef
          extensionRef:
            group: traefik.io
            kind: Middleware
            name: c3api-responses-rewrite
    - matches:
        - path: { type: PathPrefix, value: / }
```

rules must be a non-empty list; rules: [] renders spec.rules: null.

parentRefs and hostnames entries are passed through verbatim; this chart only
checks that the lists are not empty. Rendering fails when `enabled=true` without
`parentRefs` or `hostnames`: an HTTPRoute with neither is silently useless, and
silent is the wrong failure mode for an ingress path.

## Values

| Key | Description | Default |
|---|---|---|
| `replicaCount` | Number of app replicas (ignored when `autoscaling.enabled`) | `1` |
| `autoscaling.enabled` | Render an HPA; the HPA then owns the replica count | `false` |
| `autoscaling.minReplicas` | HPA minimum replicas | `1` |
| `autoscaling.maxReplicas` | HPA maximum replicas | `5` |
| `autoscaling.targetCPUUtilizationPercentage` | HPA CPU target (needs CPU requests) | `80` |
| `autoscaling.targetMemoryUtilizationPercentage` | HPA memory target; `0` disables the metric (needs memory requests) | `0` |
| `image.repository` | Image repository | `ghcr.io/is7qin/c3api` |
| `image.tag` | Image tag (pin a version in production) | `v0.0.1` |
| `image.pullPolicy` | Image pull policy | `IfNotPresent` |
| `imagePullSecrets` | Pull secrets for the image | `[]` |
| `nameOverride` | Override chart name | `""` |
| `fullnameOverride` | Override fully qualified name | `""` |
| `secrets.create` | Create a Secret from values | `true` |
| `secrets.existingSecret` | Existing Secret name (when `create=false`) | `""` |
| `secrets.jwtSecret` | JWT secret (required when `create=true`) | `""` |
| `externalDatabase.dsn` | PostgreSQL DSN (or use existingSecret) | `""` |
| `externalDatabase.existingSecret` | Secret with key `db-dsn` | `""` |
| `externalRedis.addr` | Redis `host:port` (or use existingSecret) | `""` |
| `externalRedis.existingSecret` | Secret with key `redis-addr` | `""` |
| `config.inline` | Render config.toml ConfigMap; `false` = env-only | `true` |
| `config.content` | Free-form TOML; must keep `server.addr=":18080"` | `[server]` + `addr`, `time_zone`<br>`[scheduler]` + `default_max_concurrency = 8` |
| `app.port` | Container listen port (`C3API_SERVER_ADDR`) | `18080` |
| `app.env` | Extra container env; empty values are skipped | `{GOGC:"", GOMEMLIMIT:""}` (both empty) |
| `app.resources` | Resource requests/limits | see `values.yaml` |
| `app.podAnnotations` | Pod annotations | `{}` |
| `app.nodeSelector` | Node selector | `{}` |
| `app.tolerations` | Tolerations | `[]` |
| `app.affinity` | Affinity | `{}` |
| `app.readOnlyRootFilesystem` | Read-only root filesystem | `true` |
| `app.tmpVolume` | Mount emptyDir at `/tmp` | `true` |
| `app.securityContext` | Non-root / dropped caps | see `values.yaml` |
| `migrations.job.enabled` | Render the `pre-install,pre-upgrade` migration Job (`-migrate up`); disable only if you run the migration yourself | `true` |
| `migrations.job.backoffLimit` | Job retries — a migration is not retryable | `0` |
| `migrations.job.activeDeadlineSeconds` | Hard ceiling for the migration Job. Default sized for `0016_money_unit_scale` (single-transaction full-table UPDATE: 545/634 s quiet, 1083/1105 s loaded, on 1e6 `usage_logs` rows). Lock waits are the runner's business (advisory lock + `lock_timeout`, 0016 raises it to 0 to stay atomic) — a long run is data volume, not a hang. Covers ~3.3e6 rows at the worst rate, ~6.6e6 at the best; raise it for bigger tables (~545-1105 s per 1e6 rows) | `3600` |
| `app.probes.*` | startup/liveness probes on `/healthz`; readiness on `/readyz` | enabled |
| `app.terminationGracePeriodSeconds` | Graceful shutdown budget — must be >= `server.shutdown_drain` + 11s (8s main tail + 3s independent tail); e.g. drain `2s` => 13s | `60` |
| `app.lifecycle` | Container `lifecycle` block rendered verbatim (e.g. `preStop` sleep so endpoints drain before SIGTERM). Counted **inside** the grace period | `{}` |
| `app.strategy` | RollingUpdate `maxUnavailable`/`maxSurge` | `0` / `1` |
| `app.revisionHistoryLimit` | Old ReplicaSets kept | `3` |
| `app.minReadySeconds` | Seconds a pod must be ready before available | `0` |
| `service.type` | Service type | `ClusterIP` |
| `service.port` | Service port | `18080` |
| `ingress.enabled` | Render an Ingress | `false` |
| `ingress.className` | Ingress class | `""` |
| `ingress.annotations` | Ingress annotations | `{}` |
| `ingress.hosts` | Ingress hosts/paths | `c3api.example.com /` |
| `ingress.tls` | Ingress TLS | `[]` |
| `httpRoute.enabled` | Render a Gateway API `HTTPRoute` (instead of / alongside the Ingress) | `false` |
| `httpRoute.annotations` | HTTPRoute annotations | `{}` |
| `httpRoute.parentRefs` | Gateways to attach to; `group`/`kind` default to `gateway.networking.k8s.io/Gateway`. **Required** when enabled | `[]` |
| `httpRoute.hostnames` | Hostnames the route serves. **Required** when enabled | `[]` |
| `httpRoute.rules` | Rules rendered verbatim; `backendRefs` defaults to this chart's Service when missing or empty | one `PathPrefix /` rule |
| `podDisruptionBudget.enabled` | Render a PDB (fails if `replicaCount=1`) | `false` |
| `podDisruptionBudget.minAvailable` | PDB minAvailable | `1` |
| `serviceAccount.create` | Create a ServiceAccount | `true` |
| `serviceAccount.annotations` | ServiceAccount annotations | `{}` |
| `serviceAccount.name` | ServiceAccount name | `""` |

## Notes

- **Ports:** the application default listen address is `:8080`; the chart's
  default `config.content` sets `server.addr=":18080"` and always injects
  `C3API_SERVER_ADDR=":<app.port>"` to match the Service and probes. If you
  override `app.port`, keep `config.content` consistent.
- **Probes:** startup and liveness use `/healthz` (process liveness only, never
  DB/Redis — a schema mismatch must not restart the process); readiness uses
  `/readyz`, which reports the schema gate (`{schema:{db,db_contract,binary,mode}}`)
  and is the only signal that removes a pod from the Service. The app still
  fail-fasts on missing required configuration and on unreachable PostgreSQL/Redis.
- **PodDisruptionBudget:** enabling it with only one replica fails rendering
  (a PDB with `minAvailable=1` and a single replica blocks all voluntary
  evictions); use `replicaCount > 1` (or `autoscaling.minReplicas > 1`).
- **Autoscaling:** `autoscaling.enabled=true` renders a `HorizontalPodAutoscaler`
  and makes the Deployment omit its replica count so the HPA owns scaling. This
  requires a metrics API (metrics-server) and CPU/memory **requests** on the
  container (utilization targets are relative to requests). The memory target is
  **disabled by default** (`targetMemoryUtilizationPercentage: 0`): resident
  memory is dominated by the compiled routing plan, a per-pod fixed cost that
  every replica rebuilds, so it does not shrink with more replicas — scale on CPU.
- **Secrets:** `secrets.*` and a literal `externalDatabase.dsn` are injected as
  plain env values (visible via `kubectl describe pod`). For production prefer
  `existingSecret`, and pin `image.tag` to an immutable version.
- **Admin auth:** management surfaces accept a `platform_admin` identity — either
  a platform_admin JWT or a self-issued management key (mk- prefix). There is no
  static admin token.
- **Config content:** `config.content` is emitted verbatim — Helm does NOT
  re-template values, so `{{` inside it is safe. Prefer `-f values.yaml` over
  `--set` for multi-line TOML.
- **Redis:** do not configure an `allkeys-lru` eviction policy; eviction only
  forces verification-code re-issue (harmless).
- **First user:** the first registered user becomes `platform_admin`. Sync
  pricing (`POST /api/admin/pricing/sync`) after the first boot.
