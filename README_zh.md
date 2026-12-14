<div align="center">

# ⚡ c3api

**轻量 AI 网关**——一个入口统一接入 OpenAI Responses API、Anthropic Messages API 与 OpenAI Chat Completions API，内置管理台、用量统计与计费。

[English](./README.md) | [中文](./README_zh.md)

[![Release](https://img.shields.io/github/v/release/is7Qin/c3api?color=2563eb)](https://github.com/is7Qin/c3api/releases)
[![Stars](https://img.shields.io/github/stars/is7Qin/c3api?color=2563eb)](https://github.com/is7Qin/c3api)
[![License](https://img.shields.io/badge/license-AGPL--3.0--or--later%20%2B%20Commercial-2563eb)](./LICENSE)
[![Go](https://img.shields.io/badge/Go-1.27-2563eb)](https://go.dev/)

[![OpenAI Responses API](https://img.shields.io/badge/OpenAI%20Responses%20API-✓-10a37f)](https://platform.openai.com/docs/api-reference/responses)
[![Anthropic Messages API](https://img.shields.io/badge/Anthropic%20Messages%20API-✓-d97757)](https://docs.anthropic.com/en/api/messages)
[![OpenAI Chat Completions API](https://img.shields.io/badge/OpenAI%20Chat%20Completions%20API-✓-10a37f)](https://platform.openai.com/docs/api-reference/chat)

</div>

**c3api** 是自托管的 AI 网关，用一个统一入口对接多个上游供应商。它原生支持六种请求格式——OpenAI Responses API（含 WebSocket 变体）、Anthropic Messages API、OpenAI Chat Completions API、OpenAI Images API、Codex 网页搜索与 OpenAI 兼容模型列表——并映射到所配置的上游账号，提供模型路由、配额、用量计费与内嵌管理台。

## 特性

| | |
|---|---|
| **六格式一网关** | OpenAI Responses API（REST + WebSocket）、Anthropic Messages API、OpenAI Chat Completions API、OpenAI Images API、Codex 网页搜索与 OpenAI 兼容模型列表——各自独立的上游编排与协议转换 |
| **模板与账号管理** | 模型模板、上游账号、分组、凭证，以及按模板的格式/模型白名单 |
| **管理台** | React 前端内嵌进二进制（`/app`），另有 OpenAPI 契约定义的管理 API（`/api/admin`） |
| **计费与用量** | 可花（余额 + 未过期授信）预检扣费、FEFO 临时额度、litellm 价格同步的按模型计费、按日分区的用量日志与统计——计费默认开启（`config.example.toml` billing.enabled=true） |
| **智能路由** | 后台编译器把逐 attempt 的持久质量统计（Wilson 置信成功 + 对数 TTFT）、采购成本倍率、缓存域与运行时健康编译成不可变路由计划（Primary / Explore / Degraded 车道）；稳态保留 1–5% 探索份额持续采样非 Primary 候选；选号 plan-only（无计划外车道，冷启动计划未发布窗口 AI 流量 503），执行预编译计划并做跨账号去重的 replay-safe failover（1–8 次尝试）；请求携带 `prompt_cache_key` / `conversation_id` / `session_id` 时按缓存域软亲和。无手工权重 |
| **规则引擎** | typed 的 `throttle`（瞬时运行时健康）与 `fail_account`（终态判死）动作，支持计数/比例窗口与响应塑形——取代旧硬编码退避，可经 `/api/admin/rules` 自定义 |
| **多实例就绪** | 状态全在 PostgreSQL，`NOTIFY` 跨实例失效广播，Redis 心跳实例发现（集群规模自动感知）——水平扩容零配置 |
| **单二进制** | Go 二进制内嵌前端，非 root 容器镜像，即插即用部署 |

### 请求格式

| 格式 | 端点 | 上游 |
|---|---|---|
| OpenAI Responses API | `POST /v1/responses` | OpenAI Responses（REST） |
| OpenAI Responses API — WebSocket | `WS /v1/responses`（带 upgrade 头的 GET） | OpenAI Responses WebSocket（如 Codex 客户端） |
| Anthropic Messages API | `POST /v1/messages` | Anthropic Messages（REST + SSE） |
| OpenAI Chat Completions API | `POST /v1/chat/completions` | OpenAI Chat Completions（REST + SSE） |
| OpenAI Images API | `POST /v1/images/generations` / `POST /v1/images/edits` | OpenAI Images（JSON + multipart，REST + SSE） |
| Codex 网页搜索 | `POST /v1/alpha/search` | Codex SDK Search（仅 Codex 客户端） |
| OpenAI 模型列表 | `GET /v1/models` | 调度器内存快照（零 DB） |

## 快速开始

### 方式 A：Docker Compose（推荐）

**跑预构建镜像（pull）**——生产推荐：删除 `compose.yml` 里的 `build:` 块后 `up` 直接运行拉取的镜像：

```bash
cp .env.example .env        # 填写 AUTH_JWT_SECRET
docker compose pull
docker compose up -d
```

**自建镜像（build）**——compose 本地构建（`image` 与 `build` 并存时 `build` 优先）：

```bash
cp .env.example .env        # 填写 AUTH_JWT_SECRET
docker compose up -d --build
```

网关监听 `http://127.0.0.1:18080`——管理台 `/app`，用户台 `/user`，健康检查 `/healthz`。

**首个 admin 用户（bootstrap）**——新库上第一个注册的用户自动成为 `platform_admin`，启动后即可登录管理台（`/app`）；之后的注册都是普通 `user` 角色。

预构建镜像发布在 GHCR（`ghcr.io/is7qin/c3api`）：`:latest` 跟随最新正式版本，另有版本固定 tag（如 `:v0.0.1`）。单独拉取：`docker pull ghcr.io/is7qin/c3api:latest`。

### 方式 B：本地开发

```bash
# 0. 注入本地开发密钥（config.toml 留空值；占位符如 change-me 会被 Load 拒绝）
# 管理面鉴权：首个注册用户自动成为 platform_admin（bootstrap 后登录即可），
# 或自签发管理 key（mk- 前缀）。
export C3API_AUTH_JWT_SECRET=$(openssl rand -hex 16)

# 1. 启动网关（默认 :18080）
go run ./cmd/server -config config.toml

# 2. 启动前端 dev server（:5173，代理 /api 到 18080）
cd web && pnpm install && pnpm run dev
```

任意兼容 OpenAI/Anthropic 的 SDK 指向网关地址即可——请求格式由路径决定，一个 base URL 同时服务六种请求格式。

## 赞助

| 赞助方 | 简介 |
| --- | --- |
| [**ForZTN**](https://sponsorship.forztn.com/github.com/is7Qin/c3api) | VPC 架构 IDC 云面板 · 网络/VM 交易所 |

## 架构

```
                    ┌───────────────────────────────┐
 OpenAI SDK / curl ─▶│   c3api 网关（单二进制）        │
 Anthropic SDK ─────▶│  ┌─────────────────────────┐  │
 Codex 客户端 ──────▶│  │ chi 路由                │  │──▶ OpenAI 上游（REST + SSE）
   浏览器（SPA） ───▶│  │ /healthz /api/admin /api/user + SPA / /user /app │  │──▶ Anthropic 上游（REST + SSE）
                    │  │ /v1/*                    │  │──▶ Responses / resp-ws 上游
                    │  │ proxy：鉴权 → 门禁 →      │  │
                    │  │         选号 → 转发       │  │
                    │  └──────────┬──────────────┘  │
                     │   workers：billing / usage /  │
                     │   errlog / scheduler / notify │
                     │   retention / stats-agg /     │
                     │   pricing-sync / rule-engine  │
                      │   quality-sync                │
                      │   auth-sync / invalidate /    │
                      │   discovery                   │
                    └───────┼───────────────┼──────┘
                            ▼               ▼
                  PostgreSQL 18（状态 + NOTIFY）│
                                             ▼
                      Redis 8（易失状态：协调 + 短时效验证码）
```

- **单二进制**：前端经 `go:embed` 内嵌，运行时 = 一个 `server` 进程 + 挂载的配置文件。
- **网关无状态、状态在 DB**：共享状态全部在 PostgreSQL，实例间经 `c3api_invalidate` 通道 `NOTIFY` 协调；多实例预算分摊基数 N 经 Redis 心跳自动发现——加实例即扩容（无手工设置）。
- **常驻 worker**：计费扣减、用量/统计落库、错误审计、分区保留、离线聚合、价格同步、实时质量同步（`quality-sync`）与规则调度均为长驻 worker，支持优雅停机排空；路由计划编译器不是独立 worker，它是 scheduler 内的串行编译道，成功/失败新鲜度经 scheduler 观测面上报。

## 性能

网关 30 秒 CPU profile（`go tool pprof -http=:8081 <profile.pprof>`）：

![CPU 火焰图](docs/images/pprof-flamegraph.png)

热点集中在 IO 与 GC，而非请求路径逻辑：

- **~23%** `syscall`——网络读写（上游连接、pgx）
- **~15%** GC——分配密集路径（span 分级 + 对象/span 扫描）
- **~4%** `selectgo`——并发等待；**~1%** `memmove`——数据拷贝

请求路径本身（JSON 解析、路由、配额/计费）只占 CPU 个位数百分比，吞吐留有富余。GC 调优钩子（`GOGC` / `GOMEMLIMIT`）已接入 compose 栈——见 `.env.example`。

## 配置

网关加载 `config.toml`（模板见 `config.example.toml`），`C3API_` 前缀环境变量可覆盖（前缀**必须大写**）：

| 变量 | 说明 |
|---|---|
| `C3API_AUTH_JWT_SECRET` | 用户鉴权 JWT 密钥（必填；跨重启与多实例须稳定） |
| `C3API_DB_DSN` | PostgreSQL 连接串 |
| `C3API_REDIS_ADDR` | Redis 地址（必填；如 `127.0.0.1:6379`——实例发现、短时效验证码等易失状态） |

完整配置项（server / log / auth / db / redis / proxy / upstream / scheduler / usage / billing / routing / supplier）见 `config.example.toml`。

- **迁移不再由 app 自动执行**（本版起）：进程启动只读 schema 水位，不建表、不改表；表结构只归版本化迁移 `-migrate up` 管。升级三步见下方「升级与迁移」。
- **纯 env 部署**（如 K8s）：传 `-config ""` 完全跳过配置文件——flag 默认 config.toml，无文件即启动失败。
- **配置仅启动时读取**，变更需滚动重启（无热更新）。
- **非法配置启动即报错**（含字段名）：duration/间隔 ≤0 或 <1ms、未知键（拼写错误/已移除旧键）、必填密钥缺失、占位符（change-me、dev-jwt-secret-for-local 等）一律拒绝。

## 部署

- `compose.yml` — 生产编排：`db`（postgres:18-alpine，数据挂载在 `deploy/data/pg`）+ `redis`（redis:8-alpine，易失状态（协调 + 短时效验证码）——不持久化）+ `app`（单容器，非 root、配置只读挂载自 `deploy/config.toml`、健康检查）。
- `Dockerfile` — 三阶段构建（node → go → alpine），产出内嵌 UI 的静态单二进制。
- **双必需依赖**：PostgreSQL 18（全部持久状态，唯一真相源）+ Redis 8（可丢的易失状态——实例发现心跳与短时效邮箱验证码；永不作为缓存层）。二者均为启动强制项；勿配 `allkeys-lru` 等淘汰策略——验证码被淘汰仅致用户重发，无害但应避免。

### 升级与迁移

**单机（compose）三步**——中间那步失败就停在这里，老容器还在跑：

```bash
docker compose pull
docker compose run --rm app -migrate up   # 一次性；非 0 = 失败
docker compose up -d
```

**k8s（Helm）**：`migrations.job.enabled: true`（默认）会在 `pre-install,pre-upgrade` 跑一个
`-migrate up` 的 Job，失败即让 `helm upgrade` 在动 Deployment 之前失败。关掉它
（`--set migrations.job.enabled=false`）就**必须**自己在 `helm upgrade` 前跑同一条命令。
迁移 Job 永不带 `-allow-contract`：收缩阶段不可逆，只能由人显式确认。

**忘了迁移不会静默出错**：新容器 `/healthz` 仍 200（存活），`/readyz` 503，所有业务/写面
503，日志写 `run c3api -migrate up`。探针因此分成两个：liveness → `/healthz`，
readiness → `/readyz`。

**迁移文件逐字节不可变**：账本记录每个已应用版本实际执行 SQL 的 checksum，任何改动——
哪怕只改注释——都算漂移，二进制会判 NotReady（`-migrate status` 打印记录值 vs 当前值）。
恢复原文件或新增版本；进程永不接受漂移的文件。`go run ./internal/db/migrate/gen/cmd
-check` 是 CI 上保证生成产物逐字节一致的那道门。

**NotReady 不会自愈**：闸门是启动期一次判定，NotReady 的进程不跑 retention（旧分区不
DROP）、不消费 NOTIFY、也不发发现心跳。修好 schema 后**必须重启 Pod**——启动时的快照/
重载才是缓存一致性的补偿，期间跳过的失效通知无法重放。长期 NotReady 要盯两件事：磁盘
（没有东西在回收旧分区）与容量估算 N（它有意不把自己计入，N 只会偏低，而不会把流量导
给一个不能服务的 pod）。

**老库一次性收养**（M0b 之前建的库账本为空）：`-migrate up` 会拒绝并提示 `-migrate adopt`。
先升到「最后一个启动期自动建表的版本」把 schema 追平，再：

```bash
docker compose run --rm app -migrate adopt --snapshot 0001
```

然后才升到本版。收养是显式动作，进程永不自动收养。

**回滚**：`helm rollback` / 换回旧镜像只回代码、不回库。对**只扩 schema** 的迁移这是
安全的（expand-only 保证旧代码能读新库）；要拆 schema 才需要 `-migrate down
-allow-destructive`（数据随之丢弃），且执行前先确认旧版本 pod 已全部退出。

> ⚠ **数据迁移是例外：`-migrate down` 之前禁止回镜像。** 有的迁移不改变 schema、只把
> 存量数据换算到新口径（如 `0016_money_unit_scale` 把每个金额列从 1e-5 抬到 1e-9 USD）：
> 旧二进制不会被任何检查拦住——它照常启动、`/readyz` 绿、把每个金额按旧单位读出来，全部
> 余额/订单/成本静默差 10000 倍。`kubectl rollout undo`、`helm rollback --no-hooks` 都算
> 「回镜像」。顺序：缩到 0 → `-migrate down -allow-destructive` → 旧镜像；或者干脆直接上
> 新镜像。判据与完整流程见
> [chart README 的回滚禁令](deploy/helm/README.md#rollback)。

## 许可

c3api 以 **GNU AGPL v3.0-or-later**（`LICENSE`）开源——可自由使用、修改与部署，**包括商用与托管服务**，唯一义务是修改以相同条款回馈社区，**无需购买**。

需要**闭源部署**（豁免部署上的 AGPL 义务）？可获取商业授权（`LICENSE.commercial`）——付费获得对部署的 AGPL 义务豁免。

外部代码贡献需签署 CLA（贡献者版权转让协议），以便贡献代码并入本双许可体系——详见 [CLA.md](./CLA.md) 与 [CONTRIBUTING.md](./CONTRIBUTING.md)。

## 联系

- GitHub：[is7Qin/c3api](https://github.com/is7Qin/c3api)
- 问题：欢迎通过 GitHub issue 提交 bug、咨询或功能建议
- 安全：漏洞请经 [SECURITY.md](./SECURITY.md) 私有报告
- 发布说明：[CHANGELOG.md](./CHANGELOG.md)
