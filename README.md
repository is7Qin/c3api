<div align="center">

# ⚡ c3api

**A lightweight AI gateway** — one entry point for the OpenAI Responses API, the Anthropic Messages API, and the OpenAI Chat Completions API, with a built-in admin console, usage tracking, and billing.

[English](./README.md) | [中文](./README_zh.md)

[![Release](https://img.shields.io/github/v/release/is7Qin/c3api?color=2563eb)](https://github.com/is7Qin/c3api/releases)
[![Stars](https://img.shields.io/github/stars/is7Qin/c3api?color=2563eb)](https://github.com/is7Qin/c3api)
[![License](https://img.shields.io/badge/license-AGPL--3.0--or--later%20%2B%20Commercial-2563eb)](./LICENSE)
[![Go](https://img.shields.io/badge/Go-1.27-2563eb)](https://go.dev/)

[![OpenAI Responses API](https://img.shields.io/badge/OpenAI%20Responses%20API-✓-10a37f)](https://platform.openai.com/docs/api-reference/responses)
[![Anthropic Messages API](https://img.shields.io/badge/Anthropic%20Messages%20API-✓-d97757)](https://docs.anthropic.com/en/api/messages)
[![OpenAI Chat Completions API](https://img.shields.io/badge/OpenAI%20Chat%20Completions%20API-✓-10a37f)](https://platform.openai.com/docs/api-reference/chat)

</div>

**c3api** is a self-hosted AI gateway that fronts multiple upstream providers with one unified entry point. It speaks all six request formats — OpenAI Responses API (including its WebSocket variant), Anthropic Messages API, OpenAI Chat Completions API, OpenAI Images API, Codex web search, and an OpenAI-compatible model list — and maps them onto your configured upstream accounts with model routing, quotas, usage accounting, and an embedded admin console.

## Features

| | |
|---|---|
| **Six formats, one gateway** | OpenAI Responses API (REST + WebSocket), Anthropic Messages API, OpenAI Chat Completions API, OpenAI Images API, Codex web search, and the OpenAI-compatible model list — each with its own upstream orchestration and protocol conversion |
| **Template & account management** | Model templates, upstream accounts, groups, credentials, and per-template format/model allowlists |
| **Admin console** | React web UI embedded in the binary (`/app`), plus a full OpenAPI-defined admin API (`/api/admin`) |
| **Billing & usage** | Per-user balance with pre-check deductions, FEFO temporary quotas, per-model pricing synced from litellm, daily-partitioned usage logs and statistics — billing is enabled by default (`config.example.toml` billing.enabled=true) |
| **Intelligent routing** | A background compiler turns durable per-attempt quality statistics (Wilson-bounded success + log-TTFT), procurement cost multipliers, cache domains, and runtime health into immutable routing plans (Primary / Explore / Degraded lanes); a small steady-state exploration share (1–5%) keeps sampling non-primary candidates; selection is plan-only (no off-plan fallback; AI traffic answers 503 until the first compiled plan publishes), executing the precompiled plan with distinct replay-safe failover (1–8 attempts); requests carrying `prompt_cache_key` / `conversation_id` / `session_id` get soft cache-domain affinity. No manual weights |
| **Rules engine** | Typed `throttle` (transient runtime health) and `fail_account` (terminal) actions with count/ratio windows, plus response shaping — replaces the old hardcoded backoff; customizable via `/api/admin/rules` |
| **Multi-instance ready** | PostgreSQL-based state, `NOTIFY`-based cross-instance invalidation, Redis-heartbeat instance discovery (cluster size auto-detected) — zero-config horizontal scaling |
| **Single binary** | Go binary with embedded frontend, non-root Docker image, drop-in deployment |

### Request formats

| Format | Endpoint | Upstream |
|---|---|---|
| OpenAI Responses API | `POST /v1/responses` | OpenAI Responses (REST) |
| OpenAI Responses API — WebSocket | `WS /v1/responses` (GET with upgrade header) | OpenAI Responses WebSocket (e.g. Codex client) |
| Anthropic Messages API | `POST /v1/messages` | Anthropic Messages (REST + SSE) |
| OpenAI Chat Completions API | `POST /v1/chat/completions` | OpenAI Chat Completions (REST + SSE) |
| OpenAI Images API | `POST /v1/images/generations` / `POST /v1/images/edits` | OpenAI Images (JSON + multipart, REST + SSE) |
| Codex web search | `POST /v1/alpha/search` | Codex SDK Search (Codex client only) |
| OpenAI model list | `GET /v1/models` | In-memory scheduler snapshot (zero DB) |

## Quick Start

### Option A: Docker Compose (recommended)

**Run the prebuilt image (pull)** — for production, remove the `build:` block in `compose.yml` so `up` runs the pulled image instead of building:

```bash
cp .env.example .env        # fill in AUTH_JWT_SECRET
docker compose pull
docker compose up -d
```

**Self-build** — compose builds the image locally (`image` and `build` coexist, `build` wins):

```bash
cp .env.example .env        # fill in AUTH_JWT_SECRET
docker compose up -d --build
```

The gateway listens on `http://127.0.0.1:18080` — admin console at `/app`, user console at `/user`, health check at `/healthz`.

**First admin user (bootstrap)** — the first user to register on a fresh database automatically becomes a `platform_admin` and can sign into the admin console (`/app`) right after startup; later signups get the regular `user` role.

Prebuilt images are published to GHCR (`ghcr.io/is7qin/c3api`): `:latest` tracks the most recent release, and version-pinned tags such as `:v0.0.1` are also available. Pull standalone: `docker pull ghcr.io/is7qin/c3api:latest`.

### Option B: Local development

```bash
# 0. Inject local dev secrets once (config.toml keeps empty values; placeholder
#    values like change-me are rejected by config.Load)
export C3API_AUTH_JWT_SECRET=$(openssl rand -hex 16)

# 1. Start the gateway (default :18080)
go run ./cmd/server -config config.toml

# 2. Start the frontend dev server (:5173, proxies /api to 18080)
cd web && pnpm install && pnpm run dev
```

Point any OpenAI/Anthropic-compatible SDK at the gateway URL — the request format is selected by path, so a single base URL serves all six request formats.

## Sponsors

| Sponsor | About |
| --- | --- |
| [**ForZTN**](https://sponsorship.forztn.com/github.com/is7Qin/c3api) | Next-gen VPC-based IDC cloud panel · network/VM exchange |

## Architecture

```
                    ┌───────────────────────────────┐
 OpenAI SDK / curl ─▶│   c3api gateway (1 binary)    │
 Anthropic SDK ─────▶│  ┌─────────────────────────┐  │
 Codex client ──────▶│  │ chi router              │  │──▶ OpenAI upstream (REST + SSE)
   Browser (SPA) ───▶│  │ /healthz /api/admin /api/user + SPA / /user /app │  │──▶ Anthropic upstream (REST + SSE)
                    │  │ /v1/*                    │  │──▶ Responses / resp-ws upstream
                    │  │ proxy: auth → gate →     │  │
                    │  │         route → forward  │  │
                    │  └──────────┬──────────────┘  │
                     │   workers: billing / usage /  │
                     │   errlog / scheduler / notify │
                     │   retention / stats-agg /     │
                     │   pricing-sync / rule-engine  │
                     │   quality-sync                │
                     │   auth-sync / invalidate /    │
                     │   discovery                   │
                    └───────┼───────────────┼──────┘
                            ▼               ▼
              PostgreSQL 18 (state + NOTIFY) │
                                             ▼
                        Redis 8 (ephemeral: coordination +
                        short-lived verification codes)
```

- **Single binary**: the frontend is built and embedded via `go:embed`, so the runtime is one `server` process plus a mounted config file.
- **Stateless gateway, stateful DB**: all shared state lives in PostgreSQL; instances coordinate through `NOTIFY` on the `c3api_invalidate` channel. The cluster instance count for multi-instance budget sharing is auto-discovered via Redis heartbeats — scale horizontally by just adding instances (no manual setting).
- **Persistent workers**: billing deduction, usage/statistics flushing, error-log auditing, partition retention, offline stats aggregation, price sync, realtime quality sync (`quality-sync`), and the rule scheduler run as long-lived workers with graceful shutdown draining. The routing plan compiler is not a separate worker: it runs as a serial compile lane inside the scheduler, with freshness surfaced through the scheduler's ops stats.

## Performance

A 30 s CPU profile of the gateway (`go tool pprof -http=:8081 <profile.pprof>`):

![CPU flame graph](docs/images/pprof-flamegraph.png)

The hot spots are I/O and garbage collection, not request-path logic:

- **~23%** `syscall` — network reads/writes (upstream connections, pgx)
- **~15%** GC — allocation-heavy paths (span class sizing + object/span scanning)
- **~4%** `selectgo` — concurrency wait; **~1%** `memmove` — data copies

The request path itself (JSON parsing, routing, quota/billing) stays a single-digit share of total CPU, leaving headroom for higher throughput. GC tuning hooks (`GOGC` / `GOMEMLIMIT`) are wired through the compose stack — see `.env.example`.

## Configuration

The gateway loads `config.toml` (see `config.example.toml`), overlaid by `C3API_`-prefixed environment variables (the prefix must be **uppercase**):

| Variable | Description |
|---|---|
| `C3API_AUTH_JWT_SECRET` | JWT signing secret for user auth (required; stable across restarts and instances) |
| `C3API_DB_DSN` | PostgreSQL DSN |
| `C3API_REDIS_ADDR` | Redis address (required; e.g. `127.0.0.1:6379` — instance discovery, short-lived verification codes and other ephemeral state) |
| `C3API_SERVER_TIME_ZONE` | Deployment timezone for pricing time/day-of-week conditions (IANA name, e.g. `Asia/Shanghai`; empty = process local) |

See `config.example.toml` for the full schema (server, log, auth, db, redis, proxy, upstream, scheduler, usage, billing, routing, supplier).

- **The app no longer migrates the schema** (since this release): startup only reads the schema watermark — it never creates or alters tables. Schema changes belong to the versioned migrations behind `-migrate up`. See [Upgrades and migrations](#upgrades-and-migrations).
- **Env-only deployments** (e.g. K8s): pass `-config ""` to skip the config file entirely — the flag defaults to `config.toml`, and a missing file is a startup error.
- **Config is read once at startup** — changes require a rolling restart (no hot reload).
- **Invalid config fails fast at startup** with the offending key: non-positive durations/intervals, unknown keys (typos, removed keys), missing required secrets, and placeholder values (`change-me`, `dev-jwt-secret-for-local`, …) are all rejected.
- **`proxy.behind_cdn` defaults to `true`**: the `client_ip` column (usage and error logs) trusts `CF-Connecting-IP` → `True-Client-IP` → `X-Real-IP` (first non-empty) and falls back to `RemoteAddr`. This assumes the origin receives traffic only through a CDN or reverse proxy; if the gateway is exposed directly to the internet, set it to `false`, because those headers are then client-forgeable (the column is a best-effort troubleshooting identifier, not a security boundary).

## Deployment

- `compose.yml` — production stack: one `db` (postgres:18-alpine, bind-mounted data under `deploy/data/pg`) + one `redis` (redis:8-alpine, ephemeral coordination + short-lived verification codes — no persistence) + one `app` container (non-root, read-only config mount from `deploy/config.toml`, healthcheck).
- `Dockerfile` — three-stage build (node → go → alpine), producing a single static binary with the UI embedded.
- **Dual required dependencies**: PostgreSQL 18 (all durable state, source of record) + Redis 8 (ephemeral coordination + short-lived email verification codes — instance discovery heartbeats and verification codes; never a cache layer). Both are startup-mandatory. Do not set an eviction policy (`allkeys-lru` etc.) for this instance: an evicted code is benign (the user just re-requests one), but keep it out of the configuration.

### Upgrades and migrations

**Single host (compose), three steps** — if the middle one fails, stop there: the old container is still serving.

```bash
docker compose pull
docker compose run --rm app -migrate up   # one-shot; non-zero = failed
docker compose up -d
```

**k8s (Helm)**: `migrations.job.enabled: true` (the default) runs a `-migrate up` Job on
`pre-install,pre-upgrade`, so a failed migration makes `helm upgrade` fail *before* the
Deployment is touched. Turning it off (`--set migrations.job.enabled=false`) means you
**must** run the same command yourself before `helm upgrade`. The migration Job never
passes `-allow-contract`: shrinkage is irreversible and stays an explicit operator action.

**Forgetting the migration is not silent**: the new container still answers `/healthz` 200
(liveness), `/readyz` 503, every business/write surface 503, and the log says
`run c3api -migrate up`. That is why there are two probes: liveness → `/healthz`,
readiness → `/readyz`.

**Migration files are immutable, byte for byte**: the ledger stores a checksum of the SQL
each applied version ran, so any edit — including a comment-only one — is a drift and the
binary reports NotReady (`-migrate status` prints recorded vs current). Restore the file or
add a new version; the process never accepts a drifted file. `go run
./internal/db/migrate/gen/cmd -check` is the CI check that keeps the generated artifacts
byte-identical.

**A NotReady process does not heal itself**: the gate is a startup verdict, and the NotReady
server runs no retention (old partitions are not dropped), no NOTIFY consumer and no
discovery heartbeat. Fix the schema and **restart the pod** — the fresh snapshot at startup
is what restores cache consistency, and the skipped invalidations cannot be replayed. If it
stays NotReady, watch disk (nothing is reclaiming old partitions) and the capacity estimate
N (it deliberately does not count itself in, so N reads low instead of routing traffic to a
pod that cannot serve).

**One-time adoption of an older database** (a database created before this release has an
empty ledger): `-migrate up` refuses and points at `-migrate adopt`. First upgrade to the
last release that still created the schema at startup, then:

```bash
docker compose run --rm app -migrate adopt --snapshot 0001
```

and only then upgrade to this release. Adoption is always explicit; the process never adopts
a database on its own.

**Rollback**: `helm rollback` / redeploying the previous image rolls back code only, never
the schema. For *schema* migrations that is safe: expand-only keeps the old binary able to
read the new database. Dropping schema needs `-migrate down -allow-destructive` (the data
goes with it), and every old pod must be gone first.

> ⚠ **Data migrations are the exception — never roll the image back before `-migrate down`.**
> A release whose migration rescales existing data (e.g. `0016_money_unit_scale`, which
> moved every amount column from 1e-5 to 1e-9 USD) leaves the schema *byte-identical*, so
> nothing rejects the old binary: it starts, `/readyz` is green, and it reads every amount in
> the old unit — every balance, order and cost off by 10000×, silently. `kubectl rollout undo`
> and `helm rollback --no-hooks` are exactly that rollback. Order matters: scale to 0 →
> `-migrate down -allow-destructive` → old image, or simply deploy the newer image instead.
> See [the rollback prohibition in the chart README](deploy/helm/README.md#rollback) for the
> signal to look for and the full procedure.

### GC tuning (optional, default off)

Under high concurrency (25k+ concurrent streams) the default Go GC becomes a measurable cost. A/B-tested at 50k concurrency on a 24-core box, `GOGC=off` + `GOMEMLIMIT=17179869184` (16 GiB — plain bytes, the env var rejects unit suffixes like `16G`) measured:

- Throughput **+14.5%** (25.1k → 28.75k req/s)
- Per-request CPU **-27.7%** (331 → 239 µs)
- First-byte latency **-21%** (1103 → 873 ms); p99 first-byte **-36%** (5785 → 3705 ms)

Trade-off: the heap grows to the limit (~13 GiB with a 16 GiB cap) and GC fires roughly every ~10 s instead of every ~2-3 s — fine on a 64 GiB box; raise `GOMEMLIMIT` to cut the frequency further at the cost of memory. Set both in `.env` (empty values keep Go defaults):

```env
GOGC=off
GOMEMLIMIT=17179869184
```

## License

c3api is open source under the **GNU AGPL v3.0-or-later** (`LICENSE`) — free to use, modify, and deploy, **including for commercial and hosted services**, with the single obligation that modifications are contributed back under the same terms. **No purchase is required.**

Need **closed-source deployment** (exempt from the AGPL obligations on your deployment)? A commercial license (`LICENSE.commercial`) is available — it waives the AGPL obligations for your deployment.

External code contributions require a CLA (contributor license agreement) so that contributed code can be merged under this dual-license scheme — see [CLA.md](./CLA.md) and [CONTRIBUTING.md](./CONTRIBUTING.md).

## Contact

- GitHub: [is7Qin/c3api](https://github.com/is7Qin/c3api)
- Issues: open a GitHub issue for bugs, questions, or feature requests
- Security: report vulnerabilities via [SECURITY.md](./SECURITY.md) (private report)
- Changelog: [CHANGELOG.md](./CHANGELOG.md)
