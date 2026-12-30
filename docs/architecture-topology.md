# github.com/is7qin/c3api 架构拓扑（标准文档）

> 受众：vibecoding agent（改热路径/加表/加 worker/接线前必读）+ 新贡献者 onboarding。
> 基准：以 git 历史为准（本文不钉死 commit）。**锚点为尽力而为快照**——本文件随代码漂移；行号只作定位线索，**一律以符号名与包路径为准**。
> 约定：本文档只陈述 main 现状；快照注册表已合并，§7/§9 按合并后现状陈述。
> 详细 API 契约见 `docs/admin-api.md` 与 `openapi/openapi.yaml`，本文不重复。
> 溯源说明：文中「历史 spec <名称>」指未入库的 SDD spec 文档，无在线链接。

## 1. 系统概览

```mermaid
flowchart LR
    subgraph Client["客户端"]
        C1["OpenAI SDK / curl"]
        C2["Anthropic SDK / Claude Code"]
        C3["Codex CLI（resp-ws）"]
        W1["浏览器（SPA）"]
    end

    subgraph G1["网关实例 1（单二进制 server）"]
        direction TB
        S["chi 路由<br/>/healthz /api/admin /api/user /v1/* /assets + SPA / /user /app"]
        PX["proxy 热路径<br/>鉴权→组资格→门禁→选号→转发"]
        WH["常驻 worker 群<br/>billing/usage/errlog/retention/stats-agg/<br/>scheduler/notify/invalidate/<br/>pricing-sync/auth-sync/rule-engine"]
    end

    subgraph G2["网关实例 N（多实例，可选）"]
        direction TB
        S2["chi 路由"]
        PX2["proxy 热路径"]
        WH2["worker 群"]
    end

    PG[("PostgreSQL 18<br/>20 ent 表（含 4 分区表）+ 1 辅助表<br/>c3api_invalidate NOTIFY")]
    RD[("Redis 8<br/>实例发现心跳 + 短时验证码<br/>（非缓存层）")]
    UP1["上游 openai（REST + SSE）"]
    UP2["上游 anthropic（REST + SSE）"]
    UP3["上游 responses / resp-ws（WS）"]
    LLM["litellm 官方价格表<br/>（GitHub raw JSON）"]

    C1 -->|"POST /v1/chat/completions"| S
    C2 -->|"POST /v1/messages"| S
    C3 -->|"WS /v1/responses"| S
    W1 -->|"/ (SPA: / /user /app) + /api/* + /assets"| S
    C1 --> S2
    C2 --> S2
    C3 --> S2
    S --> PX
    S2 --> PX2
    PX --> UP1 & UP2 & UP3
    PX --> WH
    PX2 --> WH2
    WH --> PG
    WH2 --> PG
    G1 -.NOTIFY 广播.-> PG
    G2 -.NOTIFY 广播.-> PG
    G1 -.心跳注册.-> RD
    G2 -.心跳注册.-> RD
    WH -->|"price_sync_cron 拉取"| LLM
```

- **双必需依赖**：PostgreSQL 18（全部持久状态）+ **Redis 8**（实例发现心跳 + 短时验证码，**不是缓存层**）。Redis 缺席不是降级而是功能缺失：集群实例数 N 由心跳活体数推导（§10），并发份额与额度分摊都依赖它。

- 单二进制部署：前端 `web/` 构建产物经 `cmd/server/embed.go:14` 的 `go:embed all:dist` 内嵌进 Go 二进制；运行时 = `server` 进程 + 挂载 config（Dockerfile 三阶段：node → go → alpine 非 root）。
- 部署面（一句话带过）：
  - `compose.yml`：`db`（postgres:18-alpine，数据挂载 ./deploy/data/pg）+ `app`（单容器，`C3API_DB_DSN`/`C3API_AUTH_JWT_SECRET` 环境变量注入，config 只读挂载自 ./deploy/config.toml）。
  - `Dockerfile`：多阶段构建，`CGO_ENABLED=0` 静态单二进制。
  - `scripts/build.sh`：pnpm 构建 web → 拷入 `cmd/server/dist` → `go build -o bin/server`。
  - `tools/`：`tools/loadtest`（打压测，-mode stream/fill，交错跑 + 每请求 CPU）、`tools/fakeupstream`（假上游，chunks/latency 可配）、`tools/e2e`（端到端计费测试）。
- 运维观测面：/api/admin/ops/workers、/api/admin/overview、/api/admin/users-top 收敛进 handler 包（`internal/handler/ops.go:75`、`overview.go:26`、`users_top.go:20`），worker 观测聚合在 `cmd/server/main.go:570-609`；`internal/server` 已纯通用装配（Options 注入 AdminHandler/UserHandler/AIHandler/WebFS，`internal/server/server.go:25-36`）。

## 2. 模块地图

`internal/` 每包一行职责 + 依赖方向。**禁止反向**的约束单独标注。

| 包 | 职责 | 依赖（被谁依赖） |
|---|---|---|
| `internal/config` | TOML 加载 + env 覆盖（`C3API_*`） | main 入口 |
| `internal/server` | 纯通用装配：/healthz、/api/admin 鉴权中间件、/api/user 分流、AI 组、SPA fallback（业务 handler 由 Options 注入）。**AI 组是 `Handle("/v1/*")` 而非 `Mount("/")`**——通配挂载会吞掉 SPA 深链与未匹配路径（`internal/server/server.go:89-101` 注释），/api/admin 亦用 `Handle` 避开 chi v5.3.1 重复 Mount panic | main |
| `internal/handler`（+`/user`） | 管理面 API（openapi 生成，含 ops/overview/users-top）+ 用户面 API | 依赖 service/repository |
| `internal/service` | 业务层：settings/pricing 快照、变更发布 `publish` | 依赖 repository/notify/invalidate/rule |
| `internal/repository` | ent 持久化门面，只暴露 domain 类型（`internal/repository/repository.go:25`）；分区表 DDL 独占管理 | 被所有上层依赖 |
| `internal/domain` | 域类型 + 格式/错误分类常量（六格式 `types.go:22-37`）；request_patch 值类型 + **数据面执行核心**（`request_patch_headers.go` 的两层头/装饰器/格式层/body 入口，HTTP/WS/probe 三面唯一实现） | 各处 |
| `internal/ent` | ent ORM 生成代码 + schema（20 文件） | repository |
| `internal/proxy` | **请求热路径**：鉴权/门禁/选号/转发/用量路由 | 依赖 scheduler/rule/auth/credential/billing/usage/sdkbridge/protoconv |
| `internal/scheduler` | 账号调度：不可变 RoutingView 快照 + RoutingCompiler 编译道 + 质量/事故观测 + 并发槽 + 跨实例并发共识（`concsync.go`） | 依赖 rule/credential；**不 import notify**（发布面接口化，`cmd/server/dispatcher.go` 装配侧粘合） |
| `internal/discovery` | **Redis 实例发现**：心跳注册/续约/缩容 + 活体实例数 N（`ClusterInstances()`，proxy/scheduler 的 `InstancesProvider` 唯一实现） | main 装配 → proxy/scheduler |
| `internal/quality` | 路由质量观测：Recorder 内存归并 + `quality-sync` worker 落实例分钟表 | main 装配；scheduler 消费 |
| `internal/rule` | 规则引擎：事件队列 worker（Name="rule-engine"）+ 状态动作 apply | scheduler 注入 apply 回调 |
| `internal/credential` | 凭据类型词表：一张 `capsTable` 回答「这个类型能做什么」（`internal/credential/caps.go:42`），`ChannelOf` 是「怎么分发」的唯一答案（`:93`）；**不承载凭据取值**——static-key 三类型由 proxy 的 `credentialFor` 按 `UsesStaticKey()` 直读 `Selection.UpstreamKey`，codex-oauth/codex-pat/bps 由 sdkbridge 的 prepared 入口承载 | proxy/scheduler 消费 |
| `internal/auth` | JWT issuer/verify + RequireJWT/RequireIdentity 中间件 | server/user handler |
| `internal/billing` | 计费：价格矩阵纯函数、余额快照、批量扣费 Flusher | proxy/repository |
| `internal/usage` | 明细 Recorder、err_logs 落盘 worker、retention worker、**stats-agg 离线聚合 worker** | proxy/billing/repository |
| `internal/notify` | 多实例 NOTIFY 发布/监听（`Change` 载荷 + Dispatcher 接口） | main 装配（service/scheduler 发布） |
| `internal/invalidate` | 管理面变更去抖定向失效（Debouncer） | main 装配；service 作 Invalidator |
| `internal/pricing` | litellm 价格表拉取 + cron 同步 worker（落 `price_entries` + `price_variants` 双表；换算系 `×1e9`（金额单位）与 `×1e15`（价/1M 精度）**禁混用**，见 `internal/pricing/AGENTS.md`） | service/repository |
| `internal/protoconv` | 协议转换（六方向，纯标准库） | proxy（convertedCaller） |
| `internal/worker` | worker.Worker 契约 + Manager（顺序启动/反向排空/panic 栈日志/Go 托管） | cmd/server 装配 |
| `internal/snapshot` | 快照注册表（已合并）：Registry/ReloadAll/Status + scope 精确分发 | cmd/server 装配（dispatcher 消费） |
| `internal/sdkbridge` | SDK 适配层，两条 prepared 入口：codex（生图/Responses/StreamBody/WS/Search/Dial + 凭据派生 clientFor + 失效回调 + OAuth 轮转回写，`internal/sdkbridge/codex.go:27`）与 BPS（`Prepare` → `*BPSPrepared`，`internal/sdkbridge/bps.go:99,131`） | proxy |
| `pkg/aiclient` | openai/anthropic SDK 客户端懒构建工厂（**非唯一引用点**——proxy 各 caller 直接 import SDK 类型，第三 SDK codex-sdk 经 sdkbridge） | proxy |
| `pkg/headervalid` | 出站 HTTP 头 wire 合法性判据的唯一单源（`ValidHeaderName` / `ValidHeaderValue`；stdlib-only 中立叶子包）。消费者横跨值类型层与可复用层：`internal/domain` 的 `ParseRequestPatch` 与 `pkg/aiclient` 的 `RelayHeaders`——判据从 `pkg/httpx` 下沉，是为了不让 `net/http` 传输装配进入 domain 的依赖图 | `internal/domain`、`pkg/aiclient` |
| `pkg/httpx` | 共享上游 http.Transport（连接池参数；Proxy 默认 nil 直连） | main → aiclient/sdkbridge/pricing |
| `pkg/sserelay` | 字节级 SSE relay（统一 Output：帧原样透传/协议转换 + 静默保活 + 写出前采样 seam） | proxy 流式路径 |
| `pkg/redisx` | Redis 客户端（连接/哨兵/重连；**非缓存层**——只服务实例发现心跳与短时验证码） | main → discovery/proxy/scheduler |
| `pkg/cryptox` / `pkg/logx` | 客户端 key 生成（ck- 前缀随机 hex，明文落库，见 key_raw 设计） / 结构化日志 | 各处 |

装配链（`cmd/server/main.go` main 函数，现 803 行）：config → logx → `-pprof` 监听（`:92-93`，失败 Warn 不 fatal）→ PG 池（`OpenPG` + `stdlib.OpenDBFromPool` 桥接，`:126`）→ **四分区 bootstrap**（`:146,149,152,155`：usage_logs / err_logs / usage_stats / usage_entity_stats）→ codex-search 价格种子（`EnsureCodexSearchSeed` `:164`）→ notify Publisher（`:180`）→ **discovery**（`:184`，Redis 心跳，提供实例数 N）→ statsAgg/errlogW/retention（`:222-237`）→ proxy.Auth（`:243`）→ invalidate Debouncer（`:301`）→ service（`:335`）+ mailW（`:334`）→ **snapReg 注册**（`:354-366`）→ dispatcher（`:372`）→ notify listener（`:380`）→ authSync（`:389`）→ billing Flusher（`:403`，构造参数一次注入，禁事后回填）→ **codexAdapter**（`:437`）→ quality Recorder（`:464`）→ proxy.New（`:468`）→ `SetInstancesProvider(disco)`（`:500,503`——gate 与 scheduler 同一 N 源）→ concSync/accConcSync（`:508,512`）→ pricing SyncWorker（`:521`）→ qualitySync（`:546`）→ opsWorkers 观测聚合（`:570-609`）→ handler.New（`:608`）→ server.NewServer（`:628`）→ **snapReg.ReloadAll 统一首刷**（`:651`，全成功置位 bootLoaded）→ worker.Manager 注册 + StartAll（`:671-685`）→ HTTP 监听（`:698-723`）→ 优雅停机链（`:734-756`）。

依赖约束（改代码前先看）：
- **notify 不 import invalidate/service**（`internal/notify/listener.go:15-16`）；**scheduler 不 import notify**（`cmd/server/dispatcher.go:17-25`）——跨层发布全部接口化，由 cmd/server 装配侧粘合。
- **proxy 不 import server/handler**；handler 不 import proxy（AI 端点经 `proxy.AIRouter` 在 main 装配）。
- **repository 不依赖任何业务包**（domain 类型下沉）。
- ent schema 文件名 snake_case 对照（勿混淆）：`internal/ent/schema/account_ext.go`↔包 `accountext`、`group_assignment.go`↔`groupassignment`、`template_ext.go`↔`templateext`、`redemption_code.go`↔`redemptioncode`、`redemption_use.go`↔`redemptionuse`、`temp_balance.go`↔`tempbalance`、`usagelog.go`↔`usagelog`、`usagestat.go`↔`usagestat`、`usageentitystat.go`↔`usageentitystat`、`errlog.go`↔`errlog`、`priceentry.go`↔`priceentry`、`pricevariant.go`↔`pricevariant`、`emailtemplate.go`↔`emailtemplate`（`internal/ent/schema/` 共 20 个文件）。

## 3. 请求热路径

**入口**：`internal/server/server.go:89-101` AI 组 `Handle("/v1/*")`（inflightLimiter :90；**非 `Mount("/")`**）→ `internal/proxy/router.go:19-57` 路径决定格式（**8 端点**：chat/completions、responses×2（HTTP+WS）、messages、images generations/edits、alpha/search、models；responses 带 upgrade 头 → WS 编排 `internal/proxy/caller_responses_ws.go`）。

**骨架**（`internal/proxy/pipeline.go:79` `guardPipeline` + `internal/proxy/caller.go:126` `handleFormat`，顺序即纪律）：

```mermaid
flowchart LR
    A["Authenticate<br/>internal/proxy/auth.go:146"] --> G0["组资格<br/>!meta.GroupEntitled → 403<br/>internal/proxy/pipeline.go"]
    G0 --> B["QuotaExhausted<br/>本地预算快读 internal/proxy/gate.go:331"]
    B --> C["可花预检<br/>SpendableOf 快照 internal/proxy/pipeline.go:143"]
    C --> D["Acquire 两级并发门禁<br/>internal/proxy/gate.go"]
    D --> F["读体 + json.Valid +<br/>gjson 提 stream/model/tier"]
    F --> G["sched.Select 选号<br/>（含协议转换补差）"]
    G --> H["failover 循环<br/>每轮缺价预检 + codex 分流<br/>credentialFor + caller.Call"]
    H --> I["finish/record：<br/>Release + DeductQuota +<br/>计费 + routeLog 路由"]
```

每个决策点：
- **鉴权**（`internal/proxy/auth.go:146`）：`Authorization: Bearer` 或 `x-api-key`（Anthropic 口径）→ 快照按明文等值查（零 DB）；key 或归属用户禁用 → 401 即时失效。
- **认证**（`internal/server/middleware.go` adminAuth + `internal/server/server.go` /api/admin 组 Handle）：/api/admin 组 = platform_admin 身份（platform_admin JWT 或该身份的管理 key mk-：`JWTIssuer.Verify`/`AuthenticateManagement` + 快照 role==platform_admin + 状态 active 校验；注入 `adminUserIDKey` + FundsActor）；/api/user 组 = 内部公开分流（`internal/handler/user/router.go`：register/login/register-code/forgot-password/reset-password 公开，其余 RequireIdentity——JWT 或管理 key）；AI 组 = key 鉴权（无 JWT）。
- **组资格**（`internal/proxy/pipeline.go` 的 `if !meta.GroupEntitled` 分支；spec group-entitlement）：判据 = 公开（public） || 直接授予（group_assignments） || active 组织授予（成员 active 且组织 active），组软删 ⇒ false；由 `repository.KeyRepo.LoadKeys` 在装载期折叠进 `KeyMeta.GroupEntitled`（**零值 = 拒绝 fail-closed**），本实例写路径由 `service.upsertKeyMetaInMemory` 算好。请求期只有一次 bool 读 + 一个分支（零 DB/零分配/零锁），位置在**鉴权后、配额前**（未授权 key 无论额度是否耗尽、可花是否为 0 都是 403，不漏成 429/402）。拒绝 = 403 `group not entitled`（OpenAI wire `type=gateway_error` / gemini `PERMISSION_DENIED`），`error_type=auth` 落 err_logs（403 与 401 同桶）；`/v1/models` 与 gemini 发现面（`lookupGroupModels`）用同一个 bool 同判 403（不落 err_logs）。**403/404 分工**：未授予私有组 / 软删组键 → 403；已授权但调度器快照缺失/未加载 → 404 `group not found`（软删组键不再走 404）。判据输入的写路径（6 处）本地 `inv.Keys()` + 跨实例 `publish(Keys:true)` ⇒ 收敛上界 = 去抖窗口 + 一次 `Auth.Reload`（兜底 auth-sync 60s，不承诺固定毫秒数）。
- **配额**：`quotaExhausted`（`internal/proxy/gate.go:331`）本地预算两原子读；耗尽才触发 DB 复核认领（`reclaim` `internal/proxy/gate.go:384`，慢路径单飞 + 10s 失败退避）；复核公式 `budget = consumed + ceil(remaining_eff/N)`（`allocBudget` `gate.go:439`；收敛修正，防复核无限续额）。
- **可花预检**（`internal/proxy/pipeline.go:132-168`，`SpendableOf` 读点在 `:143`）：BillingCapture 门控快照读零 DB（滞后 ≤ balance_refresh_interval）；判据是**可花 = 余额 + 未过期授信**（`Balances.SpendableOf`）——快照缺失或可花 ≤0 且非免费组 → 402（负可花同拒）；免费组（EffectiveMultiplier==0）放行；预检与低余额并发钳制共用同一次读值，付款主体决议 `ResolvePayer` 也在同一块（每请求恰一次，写 `reqMeta.payerID`）。授信到期在下一刷新窗口生效（请求期不查 `expires_at`），结算侧 FEFO 不再选中过期行 ⇒ 落余额车道。判据全文见 `internal/proxy/AGENTS.md` 的「边界」钱包判据段（这里只给结论，不复制第三份）。
- **并发门禁**：user → key 两级 CAS（`internal/proxy/gate.go:282-291`），key 失败回滚 user 计数；跨 reload 在途值继承。
- **拒绝与退避**：key/user 两级并发门禁；账号 `max_concurrency` 归 scheduler；429 冷却与错误退避由规则引擎（种子 + `/api/admin/rules` 自定义）接管。
- **选号**：`internal/scheduler/selection.go` + `attempt_plan*.go` 执行后台 RoutingCompiler 预编译的不可变计划（Primary/Degraded 按编译序、Explore 按累计权重 + 完整 fallback tail），逐项 RuntimeHealth 有效态 + 并发 CAS 准入；`AttemptPlan` 固定 [8] attempted-ID 集跨账号去重（failover_attempts 1..8）。请求路径零质量计算/零排序/零分配/零远程访问；协议转换只补差（`internal/proxy/caller.go:47` `convertedRoute`，off 零开销）。
- **缺价预检**：failover 循环内每轮调用 `precheckPrice`（`internal/proxy/caller.go:417`）——images 查 `price_entries` 的 image 分量、其余查 token 分量，缺价 402 释放槽。
- **codex 分流**（`internal/proxy/caller.go:344-358`）：按 `sel.CredentialType` 换 codexImagesCaller（:353 codex 类型跳单字符串凭据走 sel.Ext → AccountCredential 直供适配层）。
- **流式透传**：所有 SSE 路径（五路 caller + 协议转换 + codex responses）经 `pkg/sserelay` 字节级 relay + 统一下行 owner `sserelay.Output`；TTFT/usage/图像计数/轮次钩子与续接入队统一在**唯一写出前 seam** `OnEvent`（`Mapper` 变换 → `OnEvent` 见原始事件 → 写出；drop 帧也回调——取代旧 post-write `Observer` 旁路）；`Output` 负责自有写缓冲/自适应批量 Flush/静默保活（心跳恒 `: keepalive\n`，间隔 `proxy.stream_keepalive_interval`，默认 10s）/提交态与终态错误帧，出口判定统一 `classifyStreamExit`（`internal/proxy/stream_exit.go`）。批次能力：EOF 末帧 flush（无末尾空行上游丢 completed 帧 → cost=0 修复）、deadline watcher、normalize 错误分类（三态可分）、relayBufio 池（均见 `pkg/sserelay/relay.go`）；WS 1:1 透传（`internal/proxy/ws_relay.go:54`）。
- **usage 计费**：`finish`（`internal/proxy/forward.go:189`）→ `routeLog`（`forward.go:420`）分表路由——放行行（error_type ∈ {none, abort}）billed → Flusher / 非 billed → rec.Record；拒绝路径走 `recordRejected`（`forward.go:375`——401/429/402 → err_logs 不进 usage_logs）；images/search 按次计费 `applyImageBilling`/`applyFunctionBilling`（`forward.go:266,293`，call_count）。

**热路径纪律**（改这里先读）：
1. 热路径**零 DB、零 per-request 锁**（`internal/proxy/forward.go:5` 包注释）；所有快照读 = 内存原子（atomic.Pointer / RWMutex 读锁 / CAS）。
2. **开关关闭 = 快照读 + 分支**：`protocol_convert=off` 不触达 protoconv（`internal/proxy/caller.go:244-260`）、`strip_image_tools` 关 = 布尔读 + 分支（`internal/proxy/caller_responses.go:37`、`internal/proxy/usage_extract.go:293`）、billing off = `BillingCapture` 恒 false（跳过可花预检 + billable 行出生即 `billed=true` 吸收态，`internal/proxy/forward.go:42` 注释——单写点后不再路由分流）。
3. **开关开启 = bytes.Contains 预筛零解析**：图像 tool 剥离 `internal/proxy/strip_scan.go` 预筛（无 "image" 子串零解析，压测 ~1.5% QPS 差异）；转换走 gjson 预筛 + Raw 零拷贝（`internal/protoconv/jsraw.go:7-11`）。
4. **永不阻塞投递**：usage.Record（`internal/usage/usage.go:157`）为无 channel 的锁内归并；**billing 已无内存 pending 队列**——改为账本游标消费（`usage_logs` 的 `billed=false` 行即队列，DB 即队列）；errlog 投递 select-default 非阻塞丢弃（`internal/usage/errlog.go:169-171`）。
5. **出站修饰是最后一步、无配置零成本**：custom 模板的 `request_patch` 在既有头/body 变换之后、真正出网之前应用（`internal/proxy/request_patch.go`）；无配置 helper 返回 nil / 原切片（零闭包、零解析、零分配），有配置每 attempt 至多 1 枚闭包；出站 `Accept-Encoding` 由保存期 400 + 运行期跳过/剔除双保险（响应编码不变量）；成功路径零 patch 日志，残余失败 WARN 也只有一份实现（HTTP/WS 直接调用、probe 由组合根注入同一回调，见 §4）。详见 §4「出站请求修饰器 request_patch」。

## 4. 协议适配面

六格式（`internal/domain/types.go:22-37`）：`openai-chat` / `openai-responses` / `openai-responses-ws` / `anthropic` / `openai-images`（generations/edits 双端点）/ `openai-search`（按次计费）。

| 格式 | 入口 | caller | 流式 |
|---|---|---|---|
| chat | `POST /v1/chat/completions` | `internal/proxy/caller_chat.go` | SSE relay |
| responses | `POST /v1/responses` | `internal/proxy/caller_responses.go` | SSE relay |
| responses-ws | `WS /v1/responses`（upgrade 头判定，`internal/proxy/router.go:19-57`） | `internal/proxy/caller_responses_ws.go` | 原生 WS 1:1 |
| anthropic | `POST /v1/messages` | `internal/proxy/caller_anthropic.go` | SSE relay |
| images | `POST /v1/images/generations` / `/edits` | `internal/proxy/caller_images.go`（双调用器，注册表 `forward.go:76-80,151-152`）+ codex 变体 `caller_images_codex.go`/`caller_images_stream.go` | SSE relay |
| search | `POST /v1/alpha/search` | `internal/proxy/forward_search.go:105`（独立编排：**独立 search 路由桶**选号 + 四类型分派 + 按次计费） | unary |

pkg 职责边界：
- `pkg/aiclient`（`pkg/aiclient/aiclient.go:5-13`）：**openai/anthropic 官方 SDK 客户端懒构建工厂**——鉴权头注入（格式决定头名：openai → `Authorization: Bearer`、anthropic → `x-api-key`）+ typed 面非流式超时（UpstreamTimeout）；**非唯一引用点**——proxy 各 caller 直接 import openai-go/anthropic-sdk 类型（`caller_chat.go`、`caller_anthropic.go`、`caller_responses.go`、`caller_converted.go`），第三 SDK codex-sdk 经 sdkbridge 适配。
- `internal/sdkbridge`（`internal/sdkbridge/codex.go:27`）：**codex-sdk 唯一适配层**——GenerateImage/GenerateImageStream/Responses/StreamBody/Search/Dial + 凭据派生 clientFor + 失效回调 + 轮转回写 WriteOAuthRotationCAS；codex 非流式超时各自包 ctx WithTimeout（`codex_responses_http.go:90-92`、`caller_images_codex.go:107-112`——HTTPClient.Timeout 不可用，流式/非流式四方法共享，`forward.go:38` 注释）。
- `pkg/httpx`：共享 `http.Transport`（连接池参数：max_idle_conns 8192、per_host 2048、force_http2、http2_shards 1（代码默认/部署模板；样例给 8；>1 且 force_http2 时按 `pkg/httpx/shard.go` 分片到 N 个独立连接池）、idle_conn_timeout 90s、dial_timeout 10s，`config.example.toml`）；openai-go/anthropic-sdk 共用同一 `*http.Client`（`cmd/server/main.go:244`）；**codex SDK 不另建 transport**：HTTP 与 WS 两条路径都注入出口池的 `eg.HTTP.Transport`（`internal/sdkbridge/codex.go`），故 `http2_shards`（以及代理出口）对它们同样生效；**httpx.Proxy 默认 nil 直连**（`pkg/httpx/httpx.go:24-28,33`——不再隐式 ProxyFromEnvironment 防 HTTP_PROXY 静默改道）。
- `pkg/sserelay`：字节级 SSE relay——`Relay` 读循环（增量读帧/`Mapper` 挂载/写出前 `OnEvent` 采样 seam）+ 统一下行 owner `Output`（`pkg/sserelay/output.go`：自有写缓冲 + 自适应批量 Flush + 静默保活 `: keepalive\n` + 提交态/写失败/自取消态 + 终态错误帧 + 可返错 Flush）+ EOF 末帧 flush + deadline watcher（取消/超时联动写侧 deadline）+ `Config.Terminal`（正常 EOF 在 watcher 存活期内补写协议终止帧）+ normalize 错误分类 + relayBufio 池。
- 凭据词表 `internal/credential`：只有类型 + 能力表（`Type` / `capsTable` / `ChannelOf`），**不承载凭据取值**；静态通道的 key 由 `internal/proxy` 的 `credentialFor` 按 `UsesStaticKey()` 直读 `Selection.UpstreamKey`，表外类型先按 `Valid()` 显式报错（不静默 fallback）；**codex/bps 复合凭据不走单字符串路径**——走 `sel.Ext` → AccountCredential 直供适配层（`caller.go:344-358` 注释，单字符串表达不了）。

**出站请求修饰器 request_patch（custom 专用）**（历史 spec `custom-request-patch`；契约见 `docs/admin-api.md`）

- 配置面：`template_exts.request_patch`（可空 jsonb）承载全局头 + 八键格式层的头/body `set`/`delete`；wire 合法性唯一入口 `domain.ParseRequestPatch`（头名规范形、同层歧义、`Accept-Encoding` 硬拒、八键、path 文法、三态归一、set 值深归一保大整数），service 只补 custom-only 策略面。读路径脏值视为未配置。
- 快照面：repository 的 custom 门一次构造 `domain.TemplateUpstream{Paths, Patch}`（非 custom 或无 ext 行 ⇒ nil，Paths 与 Patch 同门）；`scheduler.digestTemplateUpstream` 把二者拼进既有 `upstreamPathsKey` 32B 槽（tplDigests 仍 5 项）⇒ 配置任一变化换 planKey 叶子；`api.Selection.Upstream` 是同一 8B 指针（Selection 仍 264B），数据面只读不复制不修改。
- HTTP 数据面：`pkg/aiclient` 6 个 HTTP 出站方法 + `ResponsesWSDial` 末参是 decorate 装饰缝（nil = 快路径）；`rawPostCT` 的顺序为 `RelayHeaders → Content-Type → 鉴权头 → 缺省 Accept / Anthropic-Version → decorate → 强制 Del Accept-Encoding`。proxy 15 个接线位点（11 个 aiclient 出站调用 + 4 个 `rawJSON` 第 8 参；`rawJSON` 内部的 `RawPost` 原样透传装饰器、计入前述 11 个接线点）全部传非 nil 装饰器（`egress_call_sites_gate_test.go` 按「方法枚举 + 计数 golden」机械钉住）。body 面唯一入口 `domain.ApplyRequestPatch`（选择 + 执行；域内执行器仍是 `ApplyRequestBodyPatch`：sjson 字节级 splice、delete 排序 → set 排序、set 胜、非 JSON 结构性跳过、残余失败原 body 返回），在既有变换之后最后一步。头装饰的**唯一构造**是 `domain.RequestPatchHeaderDecorator`——proxy 的 `headerDecorator` 只是一行 `api.Selection` → `*domain.TemplateUpstream` 投影，与 probe 共用同一份两层/Host/Del/AE/`{api_key}` 判据。
- WS 数据面：握手装饰 `wsHeaderDecorator`（两层头 + Host + `{api_key}`）在网关写完 Authorization / Responses-Websockets 之后执行；`relayWS` 增加 `clientFrameHook`，仅 patch 客户端→上游的 `response.create` 帧（零分配首键扫描），`response.cancel` 等控制帧原样转发；静态车道首帧只经 `relayWS` 写出。生产 3 个 `relayWS` 调用点显式 nil/hook，由 `relayws_call_sites_gate_test.go` 钉住。
- probe 数据面：`ProbeSpec.Upstream` 由 service 与逐格式路径同一处装填；5 个静态 key 工厂调用（`probe.go` ×3、`content.go` ×2）的头装饰器由 `domain.RequestPatchHeaderDecorator` 构造（`probeHeaderDecorator` 零逻辑投影，apiKey 固定取 `spec.Credential` 原始裸 key），body 经 `(*Prober).applyBodyPatch` → `domain.ApplyRequestPatch` 在既有合成体之后、出站之前应用——层选择/逐层判据/执行器与 proxy 共用**唯一实现**，probe 只做零逻辑委托。格式键与上游路径同键（`openai-responses-ws` 探测实际走 HTTP responses 语义但键与 path 一致），images 按 `ImageMode` 取 `openai-images.generations` / `.edits`，edits multipart 只注入头（结构性跳过、不触告警）。**残余失败可观测性（P5 fix1）**：JSON 脏值 sjson 残余失败 ⇒ 原 body 裸透传、探测不中止/不分类失败，并调用构造期注入的 `Options.PatchWarn(templateID, format)` 恰好一次（nil = 静默）；`PatchWarn` 由组合根注入 `proxy.PatchWarnFunc(log)`——与 HTTP/WS 同一份固定文案 + 同一张 `template_id+format` 1min 限频表，probe 包仍不写日志、不 import logx、零新增架构边。origin 锁定/不跟随重定向/2 MiB·8 MiB 上限/固定分类/只读预览等既有不变量不变；无配置 ⇒ nil 装饰器 / 原 slice（0 alloc）。
- 语义：两层头（格式层覆盖全局层，`""` = Del）、Host 三态（HTTP `req.Host` / WS `DialOptions.Host`；只改 Host 头，不改 TLS SNI / 连接目标）、`{api_key}` 仅 header 值且来自当次 attempt 原始 cred（failover 每 attempt 重算）、body 值不做替换。
- 两条边界别混：`relayDeny` 只约束**入站客户端头**（不可被配置穿透）；`request_patch` 是**可信配置面**的模板声明，执行在 deny 之后。出站响应编码不变量独立成立——出站 `Accept-Encoding` 非空保存期 400，运行期即使读到脏值也跳过（不依赖 relayDeny 那份清单）。`{api_key}` 只在内存展开，永不写日志 / `err_logs` / `usage_logs`，展开后的 key 永不回显（GET 原样返回占位符）；上游回显的 key 在日志落库前按行级 attempt key 精确替换为 `[redacted]`，客户端 4xx 原文面沿用既有 `transmit` 语义。
- 失败降级（历史 spec §7.4/§8）：body 非 JSON 是设计性跳过（不 WARN、请求不中止）；JSON 但 sjson 残余失败 = 裸透传 + 固定文案限频 WARN，**唯一实现**在 `internal/proxy`：`emitBodyPatchWarn`（文案 + 仅 template_id/format 两字段 + 绝不打印 path/value/body）+ 进程内 `bodyPatchWarnGate`（键 template_id+format，1min）+ 导出的 `PatchWarnFunc(log)`。HTTP/WS 经 `warnBodyPatchFailure` 直接调用；probe 由组合根 `Options.PatchWarn = proxy.PatchWarnFunc(log)` 注入**同一实现** ⇒ 三面共用同一张限频表、不因出站面不同重复刷屏。成功路径零 patch 日志、无计数器；无配置零新增分配（bench 见 §14）。
- 机械门禁：出站 AST 门禁（aiclient 出站方法动态枚举，扫描 **`internal/proxy` + `internal/probe`**：proxy 11 出站调用 + 4 `rawJSON`、probe 5 个 factory 调用，显式 nil 白名单为空集）、relayWS 调用点门禁（生产 3 处 = 2 nil + 1 hook）、`datapath_contract_gate_test.go` 的 Selection 读位点账面（P5 由 94→93，纯账面同步非语义）、`TestPatchWarnFuncFixedMessageAndRateLimit` 与跨面共享限频表用例、以及 P2 既有尺寸门禁（264/288/328B、392/760B、tplDigests 5、22/7 项）均必须保持绿。

加新格式 = 1 个 caller 文件 + `internal/proxy/forward.go:76-80,151-152` 注册表一行（callers + convCallers 六方向 + images/codexImages 双调用器）+ router.go 一个端点（现 8 端点，`router.go:19-57`）；images 同格式双端点 + codex 双调用器为既有格局之外的特例。

## 5. 协议转换层（internal/protoconv）

- 边界（`internal/protoconv/protoconv.go:5-13` 包注释）：**纯标准库**（encoding/json），与 OpenAI/Anthropic SDK 零耦合；按 `groups.protocol_convert` 快照值分派（off 不经过本包——热路径分支在 proxy 判定）；WS 帧流转换不做（resp-ws 1:1 透传）。
- 六方向（`internal/protoconv/protoconv.go`）：`ConvertRequest`（chat→resp / mess→resp / resp→mess / chat→mess / mess→chat / resp→chat）+ `ConvertResponse`（非流式）；`NewStreamMapper`（流式 SSE 事件映射）+ `StreamMapper.Done()/Finish()`（目标终止帧查询与流末补发——codex converted 适配层在源协议仅 `[DONE]` 或无 `[DONE]` 正常 EOF 时按方向镜像补发；mess→chat / resp→chat 的 `Finish` 接在 `sserelay.Config.Terminal` 上，与上游 `[DONE]` 恰好二选一）；方向常量在 `domain/types.go`。
- **字节级纪律**（`internal/protoconv/jsraw.go:20-25`）：gjson 预筛（`gjsonKeyEq` 长度校验 + 逐字节比较零分配）→ `gjson.Result.Raw` 零拷贝切片直接拼入输出 → 单缓冲复用（`StreamMapper` 的 buf/dbuf，`internal/protoconv/protoconv.go:84`；帧返回后下一帧覆盖，调用方不得跨帧保留）；chat→resp 方向字节级组装，其余方向 map 组装（`EncodeFrame`）。
- 缺名帧处理（教训）：无 `event:` 名帧从 data 的 `type` 字段推断（**已上提到共享实现** `pkg/sserelay/relay.go:46` `InferEventName`，protoconv 在 `internal/protoconv/protoconv.go:120` 调用），无法推断原样透传。
- 转换 on/off 开销实证（`历史 spec 2026-08-11-w3-loadtest` §二 与 `历史 spec 2026-08-11-protoconv-opt-loadtest` §一，均压测机（内部环境，IP 存部署清单） 实证）：
  - w3 历史：on 相对 off = QPS **-16.4%**、每请求 CPU **+32%**（+71.5µs）、首字节 **+34ms**。
  - 字节级优化后（请求 274→6 allocs、流式逐帧 59→1.1 的 benchmark 声明）：QPS 差距收敛至 **-10.9%**（52.3k→46.6k）、CPU **+17.8%**（+41.4µs）、首字节 **+21ms**；pprof 转换路径占比 22.6% → 8.5%。
  - off 基线无回退（52.3k / 232.8µs，与 w3 off 同量级）——"off 热路径零开销"保持成立。

## 6. 数据模型

**21 张 ent 表**（`internal/ent/schema/` 21 个文件；ent migrate 清单 22 张 = 18 普通 + 4 分区，`internal/ent/migrate/schema.go`；另非 ent 辅助表 `stats_agg_watermark`，**总账 23 张**）：

| 表 | schema 文件 | 说明 |
|---|---|---|
| accounts | account.go | 上游账号（enabled/failed_at/failure_source/lifecycle_revision/identity_revision/upstream_cost_multiplier_bp/cache_domain/max_concurrency + template_id；生命周期两轴正交，两个代际 C/K 的分工见 admin-api「生命周期模型」） |
| account_exts | account_ext.go | 账号类型化扩展（codex oauth/pat 凭据；`(codex_email, codex_account_id)` 组合幂等键） |
| balance_logs | balance_log.go | 余额变动记录（永久余额的非用量变动：注册默认/管理面创建/管理面调整/兑换码；`(user_id,id)` 索引；**普通表无保留期**，与余额变更同事务写） |
| email_templates | emailtemplate.go | 邮件模板覆盖（purpose/subject/body_text；缺行回退内置默认） |
| groups | group.go | 组（倍率、protocol_convert、key 限制） |
| group_assignments | group_assignment.go | 用户-组关联（专属倍率） |
| keys | key.go | 网关 key（key_raw/quota/quota_used/max_concurrency） |
| **price_entries** | priceentry.go | 模型价格主表（model 唯一 + `mode` token/call/image + 各分量单位列（1e-9 USD，列名历史 `*_per_m` 不表单位）+ source 行级互斥 manual > litellm） |
| price_variants | pricevariant.go | 条件价格变体（seq 升序首中即停；`mult_bp` 整单倍率或绝对覆盖列） |
| redemption_codes / redemption_uses | redemption_code.go / redemption_use.go | 兑换码 + 使用记录（`(code_id,user_id)` 唯一 + user_id 前缀索引；90 天 TTL 有界批删 ≤5000 行/轮，`internal/usage/retention.go` + `internal/repository/partition.go`） |
| rules | rule.go | 规则引擎表（种子 + 自定义） |
| settings | setting.go | 内置设置注册表（`internal/domain/settings.go:13-45` 类型化 key） |
| temp_balances | temp_balance.go | 临时额度（FEFO 扣费） |
| templates / template_exts | template.go / template_ext.go | 模板 + 类型化扩展（strip_image_tools 等开关；custom 的 `upstream_paths` 与 `request_patch` 两个可空 JSON 列，后者由 0004 迁移加列） |
| users | user.go | 用户（balance/balance_warning_threshold/token_version/status/max_concurrency） |
| **usage_logs** | usagelog.go | 计费明细（**分区表**；瘦身——无 status_code/error_message；含价格快照 `Price*Millis` + `billed` 出生定态列） |
| **err_logs** | errlog.go | 错误审计明细（**分区表**；status_code integer + error_message） |
| **usage_stats** | usagestat.go | 分组×模型小时桶聚合（**分区表**） |
| **usage_entity_stats** | usageentitystat.go | 实体（account/user/key）×模型小时桶卷积（**分区表**；服务 `/stats/entity-trend` 与 `/stats/top`） |

另：`accounts`↔`groups` 多对多隐式 join 表 `account_groups`（`internal/ent/account/account.go:67`）。价格面为 `price_entries`（每模型一行，`mode` 声明主计费方式）+ `price_variants`（条件变体，seq 升序首中即停）双表。

**四表分区**（`internal/repository/partition.go`，单一实现四表共用）：
- 分区键：usage_logs/err_logs = `created_at`；usage_stats/usage_entity_stats = `bucket_time`（小时桶 24 桶/日分区）。主键 `(id, 分区键)`（分区表硬约束），id 走专用序列 `{table}_id_seq`，DROP TABLE 级联回收（`internal/repository/partition.go:83-91` `partitionCol`）。
- 保留期：usage_logs **30 天**、err_logs **7 天**（错误审计短保留）、usage_stats / usage_entity_stats **180 天**（聚合长保留，两表共用 `StatsRetentionDays`）——**全部 DROP 分区 O(1)**（PG DELETE 不释放空间），retention worker 每小时巡检按名 DROP + 预建当日/明日分区。
- ent migrate 跳过分区表（`migrateHookExcludesPartitioned` `internal/repository/partition.go:660-676`——atlas 对分区表 diff 规划期必失败，真实 PG 实测结论）；表 DDL/索引由 bootstrap 独占管理（`ensureTablePartitioned` 族 `partition.go:469-503,566-571`：未分区 → DROP 重建表/序列/OWNED BY/索引，已分区 → 仅补当日/明日分区；幂等 + 42P07/42710/23505/42P01 容忍多实例并发）；**无补列路径**——表恒从零创建，schema 变更即全新建库（多实例并发 bootstrap 竞态由 `isBootstrapRaceError` `partition.go:404-416` 容忍）。
- 关键索引（`internal/repository/partition.go:158-173`）：usage_logs `(created_at)` + `(group_id/account_id/user_id/key_id, created_at)` + **`usagelog_request_id_created_at` 唯一索引**（幂等键）+ **`usagelog_unbilled_id` 部分索引**（`WHERE NOT billed`——结算游标取批）；err_logs `(created_at)` + `(group_id/user_id, created_at)`；usage_stats 唯一索引 `(bucket_time, group_id, model)`（Upsert 冲突目标）；usage_entity_stats 唯一索引 `(bucket_time, entity_type, entity_id, model)` + 覆盖索引 `(entity_type, entity_id, bucket_time)`。
- **stats_agg_watermark 辅助表**（`partition.go:481-491` DDL + `EnsureUsageStatsPartitioned` 内建）：单行 watermark（`CHECK (id = 1)`）——stats-agg worker 每周期读聚合位置、推进与 DELETE+INSERT 同事务。

**schema 迁移水位与 baseline 冻结（`0004_custom_request_patch`）**：
- `template_exts.request_patch jsonb NULL` 是 request_patch 的物理列。`0001_baseline` 一旦发布即不可变（checksum 漂移 ⇒ 启动门 `ModeReadonly`），所以 ent schema 加字段后**不重生成 0001**：手写 `internal/db/migrate/migrations/0004_custom_request_patch.{up,down}.sql`（expand-only 可空列；down 是 destructive，需 `-allow-destructive`，且只在旧版本 pod 全部退出后执行），head 快照 `testdata/0004.catalog.txt` 用 `-snapshot-head` 生成，0003 快照保留为历史冻结。
- `repository.PostBaselineColumns()` 是「baseline 之后才加的列」的**唯一清单**；gen 的 `MigrateHookForBaseline()`（= 分区表过滤 ∘ 删列）据此从 0001 生成物裁列。两个 hook 必须分开：私有 `migrateHookExcludesPartitioned` 语义不变、继续服务 runtime automigrate（`NewWithPG(migrate=true)` 建**全列**，否则测试/demo/seed 的 `UpsertTemplateExt` 直接 42703）；只有 baseline 生成器用组合 hook。hook 用 ent 的 `schema.CopyTables` 在副本上裁列 ⇒ 幂等、不污染进程级 `ent/migrate.Tables`（两次 Run 输出逐字节一致）。
- `migrate.RequiredVersion` 3 → **4**：ent client 恒带 `request_patch` 列，head=3 的库一触达 template_ext 就 42703 ⇒ 启动门 `Decide` 返回 `ModeReadonly`（进程存活但业务/写面全拒），fail-fast 而不是运行期 500。反向互锁：从 0004 up 解析出的 ADD COLUMN 集必须双向等于 `PostBaselineColumns()`，0001 逐字节不变由 `gen -check` 保证。
- **gen 漂移检查是人工门**：CI 的 contract-gen 只跑 `go generate ./internal/handler/ ./internal/ent/`；`go run ./internal/db/migrate/gen/cmd -check`（含 baseline 逐字节比对与 0004 catalog）需要真实 PG，属本地/PR 必跑门。迁移文件（含注释）不可变：已应用文件的 checksum 漂移同样使二进制退出服务。

**首个 `*_contract` 迁移与 expand→contract 两段式（`0010_probe_rule_threshold` / `0011_probe_legacy_contract` / `0012_probe_rule_labels` / `0013_probe_threshold_contract`）**：
- 文件名以 `_contract` 结尾即被 `phaseOf` 判为 contract 段：`UpOptions.AllowContract=false`（默认）的 `-migrate up` 在**写入前**整批拒绝，错误里点出 `-allow-contract`。因此 `deploy/helm/templates/job-migrate.yaml` 的 Job **永远**只带 `-migrate up`，contract 是一次性人工步骤（见 `deploy/helm/README.md` 与 `NOTES.txt`）——空库全新安装同样需要它（`TestMigrateUpBootstrapsEmptyDatabasePG` 是这条的反证）。
- `migrate.RequiredVersion` **11**（0011 时；0013 抬到 13，合入 cache-TTL 分价的 0014/0015 后最终是 **15**；`DBContract` 由 migrations 推导 = 最高 contract 版本 = **13**）：head=10 的库跑新二进制 ⇒ 启动门 `Decide` 返回 `ModeReadonly`（`/readyz` 503、业务面 503、后台写者不启动），所以顺序必须是**先把旧副本缩到 0 → 跑 contract → 再滚动新镜像**（旧 pod 的 schema 判定是启动期一次的，不会自动转 readonly，而旧代码读已删列会 42703 ⇒ 跳过第一步就有「旧 pod 带着 42703 继续服务」的窗口；详见 `deploy/helm/README.md` 与 `templates/NOTES.txt`）；反向（`db_contract > binary_contract`）同样是 readonly，即旧二进制遇到收缩后的库。
- 0010 是 expand：给 `probe_rules` 加规则级降智阈值列（`integer NOT NULL DEFAULT 3`）→ 回填 `kind <> 'answer'` 行为 0 → 加双向 CHECK（answer 1..100，其它必须 0）。**回填必须在 CHECK 之前**，否则存量非 answer 行被 DEFAULT 填成 3 会 23514 整条回滚。**不加索引**：判据的右值是 join 派生值，索引不会被选中，只会给每次探测写加写放大。
- 0011 是 contract：`DROP INDEX probe_rule_state_degraded` + 删 `probe_rule_state.outcome/reason` 与 `probe_rules.group_id`；表级 CHECK `probe_rule_state_outcome_chk` 与外键 `probe_rules_group_fk` 随列自动消失（PG 语义，由 `information_schema` 正向断言钉住）。
- **0012 是 expand**（`probe_rule_labels`）：给 `probe_rules` 加 `labels jsonb NOT NULL DEFAULT '{}'` + 只兜 `jsonb_typeof(labels)='object'` 的 shape CHECK + 幂等回填（把 0010 的阈值就地翻译成 `probe.quality` 的 `when.min_consecutive_answer_failures`，幂等键 `labels='{}'`）。逐键形状**不进 DB**（键是动态的，静态 CHECK 表达不了），唯一校验在 `domain.ParseLabels` + service 400（先例 `template_exts.request_patch`）。
- **0013 是 contract**（`probe_threshold_contract`）：物理删除 0010 的阈值列与它的双向 CHECK——留着它就是一个能与 `labels` 分叉的第二真值源。`migrate.RequiredVersion` 随之抬到 **13**：`db_contract(13) > binary_contract(11)` 让旧二进制**重启后** readonly，`db_head=12 < 13` 让新二进制 readonly ⇒ contract 是强制前置。它的 down 从**当前 labels** 反推一个近似阈值（历史值随 DROP COLUMN 丢弃），**钳制必须在 numeric 空间**（`GREATEST(1, LEAST(100, x::numeric))::int`；先转 int 会让合法大阈值在回滚时 `integer out of range`）。
- down 只还原**形状**不还原数据，且**不恢复列位置**：`ADD COLUMN` 只能追加，而 catalog 指纹刻意含 `attnum`（行序也由含 attnum 的整行文本决定）⇒ 跨「删列 + 重建列」的 down 比对必须**剥 `|attnum=` 后按行集合**比（`requireSameShapeIgnoringAttnum`），不得声称逐字节相等。实测 down 0011 后三列 attnum 变成 18/19/18、down 0013 后阈值列同样拿到新 attnum，故 0013/0012/0011/0010/0009/0008 六步都用归一化比较，0007 及以前仍逐字节。
- **0014/0015 是 0013 之后的连续 expand**（cache-TTL 分价，spec `2026-12-01-cache-ttl-billing`；原编号 0012/0013 与上面两条 probe 迁移撞车，合入时让位重编号，**SQL 内容不变**）：0014 给 ent baseline 表 `price_entries` 加 `cache_write_1h_per_m bigint NULL`（baseline 表加列 ⇒ 列登记 `repository.PostBaselineColumns()`）；0015 给**分区父表** `usage_logs` 加 `cache_creation_1h_tokens bigint NOT NULL DEFAULT 0` 与 `price_cache_creation_1h_millis bigint NULL`（列由迁移 + bootstrap-only 幂等 ALTER 提供，**不**进 baseline 裁列清单）。两条都是纯 expand ⇒ `migrate.RequiredVersion` 最终抬到 **15**、`DBContract` 停在 **13**；head 快照是 `testdata/0015.catalog.txt`（0014 的中间形状不冻结文件，由 `runner_pg_test.go` 的 `Up(Target:14)` 捕获），0013 快照保持冻结。

**金额单位（两个面，勿混）**：
- **明细/计数面恒为整数「单位」**（1 USD = `domain.MoneyUnitsPerUSD` = **1e9 单位** = **1e-9 USD**；spec `money-unit-scale` 后旧「毫分」口径作废，`*_millis`/`*_milli` 列名沿用历史命名）——`usage_logs.cost` / `raw_cost`、`price_*_millis` 价格快照列（每 M token 单位）、`keys.quota` / `quota_used`、routing frontier 的 `input_unit_cost`（单位/1M 输入侧 token）；API 边界**原样下发不换算**。
- **聚合/账户面分为两种**：`users.balance` / `balance_warning_threshold`、`temp_balances.amount`、兑换码 `value` 与新单位同样落库（**整数单位**）；只有 `/stats/*` 与 `/overview` 的 cost 族是 **USD float64**，由 handler 按 `单位 / 1e9` 换算（单一换算点 `internal/httpface/convert.go` 的 `UnitsToUSD`，handler 侧包装为 `internal/handler/convert.go:323` `millisToUSD`，反向 `:327` `usdToMillis`）。
- 换算系三处并存、**禁混用**：余额/成本 `×1e9`（金额单位）；token 单价 `×1e15`（单位/1M token，即 USD/token × 1e6 × 1e9 —— 只属「价 / 1M」这条存储精度）；倍率 `×1e4`（basis points，`10000 = ×1`，与金额单位无关）。出参 `/1e9`。

**key 额度语义**（`internal/repository/key_repo.go` + `internal/service/key.go`）：
- `quota` / `quota_used` 均为单位（1e-9 USD）int64；`quota = 0` = **不限**（此时 `quota_used` 恒 0）；上限 `9007199254740991`（2^53−1 = JS `Number.MAX_SAFE_INTEGER`，按 UI 承载能力裁定；越界 → 400，`internal/service/key.go:25`）。
- **`quota` 显式设为 `0` 会在同一 UPDATE 内清零 `quota_used`**（`key_repo.go:192-204`）——不限额度下"已用"无意义（否则 UI 显示"已用 $X / 不限"），且它是**累计**上限，不清零则历史消耗会带进下一次设额。这是 `quota_used` 的唯一服务端写点。
- 增量回写 `AddQuotaUsed` 带 `WHERE "quota" > 0` 守卫（`key_repo.go:347-351`）：无额度 key 恒不累计，同时封死"额度刚被清零、本实例或他实例在途的迟到回写把已用量带回来"的复活路径。

**账号写面的"存在性"语义**（`internal/domain/types.go` + `internal/service/account.go`）：
- `upstream_cost_multiplier_bp` 是 `*int`，读走自由函数 `domain.MultBp(v)`（nil → 10000 = ×1，`types.go:419-425`）——**显式 ×0（免费）与"未提供"可区分**，创建 / PATCH / 批量三面同语义（`internal/service/account.go:54-65`、`internal/handler/convert.go:88`）。`MultBp` 刻意是**自由函数而非方法**：scheduler 的静态读闭包门按 AST 枚举字段选择器，方法调用会隐藏读路径。
- codex 批量导入（`/accounts/batch-import-codex-oauth|pat`）与设备码登录完成体的 `enabled` / `cache_domain` / `upstream_cost_multiplier` / `proxy_id` 是 **body 级**字段，**仅对本次新建行生效**——命中幂等键的已存在行只更新凭据列，不覆盖这四项配置（`internal/service/ext_codex_import.go`，与 `max_concurrency` 同款"仅创建生效"语义）。`proxy_id` 的绑定谓词与创建面同源（越界 404），且在设备码登录里先于上游轮询（授权码一次性）。

## 7. 快照与注册表层级

**main 现状（已合并）**：快照注册表 `snapshot.Registry`（`internal/snapshot/snapshot.go`：`Register` :161、`ReloadAll` :216、`Reload` :229、`Status` :341）只持有 Name/Scope/LastReload 元数据，**不接管模块 ticker、不缓存快照数据、不进请求热路径**（用户拍板 2026-08-11，包注释）。快照数据形态与周期刷新仍各模块自管（atomic.Pointer 整表换入或 RWMutex + 锁内换 map）：

| 快照 | 实现 | 刷新源 |
|---|---|---|
| auth（key/user 元数据 + gate 计数） | `internal/proxy/auth.go:68` Reload，锁内整体换 | invalidate Users/Keys + authSync 60s 周期兜底 + 启动 ReloadAll |
| scheduler（RoutingView：静态 + 编译决策 + 并发槽） | `internal/scheduler/scheduler.go` atomic.Pointer[RoutingView] 单根（copy-modify-Store） | invalidate 全量/组级 + 30s syncLoop ticker + 静态重载尾部 RequestCompile（200ms 去抖编译道） |
| rules（规则表） | `internal/rule/engine.go:253` Reload（`:368` ReloadRules 别名） | invalidate Rules + 启动 ReloadAll |
| pricing（`price_entries` + `price_variants` 双表） | `internal/service/pricing.go:33` ReloadPricingAndNotifyCompiler + `:59` ReloadPricingCtx | ReloadPricing（sync 成功 / 管理端改价后）+ NOTIFY Pricing → dispatcher 同步 ReloadPricingCtx（settings 同款，跨实例失效） |
| balances（余额 + 倍率） | `internal/billing/balances.go:47`（atomic.Pointer，`Set` :132 原地 Store） | invalidate Users/Multipliers + BalanceRefreshInterval ticker（`internal/billing/flusher.go` `refreshLag`） |
| settings | `internal/service/setting.go:109` ReloadSettings | invalidate Settings + 启动（**自身不进注册表**） |

**custom 上游修饰进快照**：`domain.Template.Upstream`（`TemplateUpstream{Paths, Patch}`，custom 门内一次构造）随模板快照定型，非 custom ⇒ nil；`scheduler.digestTemplateUpstream` 把 Paths（键排序 + 长度前缀）与 `RequestPatch.CanonicalBytes()` 拼进既有 `upstreamPathsKey` 32B 槽（tplDigests 仍 5 项，planKey 392B / snapshotStatic 760B 不增）⇒ 任一变化 ⇒ planKey 变化 ⇒ 新计划叶子，旧计划不会继续带着旧 patch。
`api.Selection.Upstream` 是同一对象的只读指针（8B，Selection 仍 264B）；failover 每次 attempt 读当次 selection，**不在 pipeline 一次性改写**（`{api_key}` 因此换号换值）。digest 必须用**读回/解析后**的 `CanonicalBytes`（jsonb 会把指数写法规范化，写入前字节与快照期字节可能不同；Parse 的深归一是幂等前提），否则同一配置会抖动换叶。

**注册表装配**（`cmd/server/main.go:354-366` + `cmd/server/snapshots.go`）：五路注册 auth/scheduler/rules/pricing/balances（billing 关不注册 balances）；**启动首刷 = ReloadAll 单一入口**（`main.go:651`）。

**启动双刷**：ReloadAll 返回空 errs（全成功）置位 `bootLoaded`（`main.go:655-663`）；dispatcher 首连 `FullRefresh` CAS 消费后**跳过五路 ReloadAll 仅补 ReloadSettings**；部分失败不置位 → 首连仍全量。

**notify.Dispatcher 接口**（`internal/notify/listener.go:26`）：`Apply(Change)` + `FullRefresh()`；实现放装配侧 `cmd/server/dispatcher.go`（notify 不 import invalidate 的依赖环约束）。settings 变更 → 同步 ReloadSettings + 注册表 ScopeSettings 精确重载 auth（预算即时重算）。

## 8. worker 拓扑

统一契约 `worker.Worker`（`internal/worker/worker.go:21-25`：Name/Start/Close 均幂等，Close 未 Start 也安全）；`worker.Manager` 顺序启动、**反向排空**、panic 捕获（`internal/worker/worker.go:30-138`；批次：panic 栈入日志 :127-134、Shutdown 等 Go 托管 goroutine（WaitGroup）:88-116、StartAll 启动期无锁 :57-66、单次生命周期（started atomic.Bool，Register 在 StartAll 后报错）:43-51、Go 托管命名 goroutine :123-138）。

注册顺序与反向排空（`cmd/server/main.go:590-591,671-684`）：`mailW → warningWorker → billingWorker → inv → schedW → ruleEngine → retryWorker → healthW → rec → errlogW → pricingSync → retention → statsAgg → qualityFlowOwner → qualitySync` → `concSync → accConcSync → disco` → `listener, authSync`。停机时**反向**（后注册先关）：listener/authSync 先停接收 → disco（ZREM 自身缩容）→ 并发共识 → 质量 sync → statsAgg → retention → pricingSync → errlogW → rec → healthW/retryWorker → ruleEngine → schedW → inv → billingWorker（游标扫尾，扣费全量落库）。

| worker | Name | 类型 | 节奏/背压 | 排空/停机语义 |
|---|---|---|---|---|
| billing.Flusher | "billing"（`internal/billing/flusher.go`） | ticker 账本游标消费 | `flush_interval`（250ms）+ `balance_refresh_interval`（10s）；会话级 advisory lock 互斥取批，Balance/FEFO 双车道语句化结算 + 零价标记，无内存 pending 队列 | Close：等在途周期（flushMu）→ 预算内持续消费至游标清空；超时 Cancel baseCtx，未结算行留在 DB 供下次启动续传 |
| usage.Recorder | "usage"（`internal/usage/usage.go`） | 双 loop（`logWriterLoop` :193 + `quotaFlushLoop` :435） | `flush_interval` 500ms / `quota_flush_interval` 10s（统计面为**离线聚合**：stats-agg worker 每周期从明细重算落盘）；swap 换批 + 按 userID 取模分片 N worker；毒丸行止损 **poisonBisect 二分隔离**（隔离行回灌不丢）；flushLogs 与 flushQuota 共用 flushMu | 同 Flusher 模式：等在途 → 预算排空 → 截断 Warn（`Close` :525） |
| usage.StatsAggWorker | "stats-agg"（`internal/usage/stats_agg.go:141`，`Start` :145） | ticker | 每周期单事务 DELETE+INSERT+watermark 重建 usage_stats（:47,152）；advisory lock 防多实例并发；`stats_agg_interval` 默认 5m、0=禁用 | 无资源需排空，Close nil（禁用/正常均安全） |
| usage.ErrLogWorker | "errlog"（`internal/usage/errlog.go:105`） | 双队列 + ticker | 有界队列（reject 4096 / exempt 1024）+ select-default 非阻塞投递（满→丢弃计数，`internal/usage/errlog.go:147,161`）；豁免队列恒落盘；单批 500 行 / 500ms，单批超时 5s 失败即丢弃（`errlog.go:47-49,58,184-190`） | Close：置位 closed（无尾窗口静默丢）→ 等 loop → 预算内排空，超时截断并入丢弃计数（`internal/usage/errlog.go:236-287`） |
| usage.RetentionWorker | "retention"（`internal/usage/retention.go:87`） | ticker 1h | 三张用量表独立 cutoff 各自 DROP + 预建当日/明日，**并对路由两张事实表按 `routing.observation_retention_days` 同一 cutoff DROP 日分区 + 清理 `routing_flow_snapshot_state`**；逐表错误隔离（`internal/usage/retention.go:147-294`）；**另含 redemption_uses 90 天 TTL 有界批删**（≤5000 行/轮，普通表无分区可 DROP，`retention.go:44,50,234` + `partition.go:587`）；启动即巡检 runOnce（:123）；观测面 lastPatrol/lastDrop* + **oldest_partition_unix_ms/partition_count（聚合告警）+ quality/flow 分表计数与最老（故障定位）+ last_dropped_routing_quality/flow_partitions（DROP 进度）+ snapshot_state_rows（交接状态行数）+ undated_partition_count（无名分区数）+ partition_stats_stale（过期值标记）+ routing_observation_retention_days（cutoff 解释口径）；保留期兜底：路由最老分区早于 cutoff ⇒ Warn，`retention.go:97-105,271-291`）** | 无排空需求（DROP/预建/批删均幂等），Close 直接 nil（`internal/usage/retention.go:296`） |
| scheduler | "scheduler"（`internal/scheduler/scheduler.go:238`） | syncLoop 单 goroutine（:271）+ 编译道 | sync `sync_interval` 30s；路由编译由 `RequestCompile` 去抖触发（:848-862）；质量/事故观测归 `internal/quality` worker | Close 取消 + 等 goroutine（`Close` :258） |
| **discovery** | "discovery"（`internal/discovery/discovery.go:111`） | ticker 心跳 | Redis 注册/续约活体实例数 N（`ClusterInstances()` :172）；**在业务 worker 之后、listener/authSync 之前注册**（反向排空时 listener 先停接收、discovery 随即 ZREM 自身缩容） | Close：ZREM 自身 + 等 goroutine |
| **proxy.ConcSyncWorker** | "conc-sync"（`internal/proxy/concsync.go:133`） | ticker 500ms | 受限层级在途量跨实例双向同步 → gate 第二快照（clusterView），请求路径零 Redis | Close 取消 + 等 goroutine |
| **scheduler.AccConcSyncWorker** | "account-conc-sync"（`internal/scheduler/concsync.go:122`） | ticker | 账号并发份额 + 借用跨实例共识 | Close 取消 + 等 goroutine |
| **quality.SyncWorker** | "quality-sync"（`internal/quality/sync.go:229`） | 串行 loop | 质量行逐行 UPSERT 进质量事实表（`routing_quality_fact`——唯一质量存储）；flow 快照**直写**（`routing_flow_fact`，按 `instance_src` 分片、整分片替换，无下游重算） | Close 取消 |
| **quality.FlowOwner** | "quality-flow-owner"（`internal/quality/fold_owner.go:112`） | loop | 跨请求 flow 累计器的唯一 state owner（请求结算仅一次不可变非阻塞 Submit，归并与消费全在 owner 循环） | Close 取消 |
| notify.Listener | "notify"（`internal/notify/listener.go:123`） | 事件驱动（阻塞 WaitForNotification） | 独立单连接 LISTEN c3api_invalidate；断线指数退避 1s→30s + 重连全量刷新 | Close 取消 + 等 goroutine（阻塞点均响应 ctx，`internal/notify/listener.go:161-175`） |
| invalidate.Debouncer | "invalidate"（`internal/invalidate/invalidate.go:230`） | 事件驱动单 goroutine | 200ms 去抖窗口 + 后沿语义（执行期新变更立即再执行，`invalidate.go:262-302`）；重载串行不重叠；**规则重载 Background ctx 不随请求取消**（:347-354，规则快照无周期兜底，事件驱动全量重载必须无条件完成） | Close nil（停机不补最后 flush——DB 权威，`invalidate.go:249`） |
| pricing.SyncWorker | "pricing-sync"（`internal/pricing/worker.go:81` 构造，`Start` :97） | 启动异步一次 + cron | `price_sync_cron`（默认 `0 3 * * *`）gronx 调度；每轮现读 settings；落 `price_entries` + `price_variants` 双表；非法 cron 1h 重试 | 无资源需排空，Close nil（`Close` :114） |
| cmd/server.authSync | "auth-sync"（`cmd/server/auth_sync.go:38`） | ticker 60s | 周期全量 Reload auth 快照（NOTIFY 丢失兜底，`auth_sync.go:13-16`）；**per-attempt 30s 超时**（:26,80-84，DB 挂起不卡死循环）+ **托管 goroutine**（:57,70，panic 不崩进程）+ 观测面 running/lastReload/failures/lastFailure（:44-48，失败不前移 lastReload :93） | Close nil（循环随 ctx 退出，`auth_sync.go:64`） |
| rule.RuleEngine | "rule-engine"（`internal/rule/worker.go:15`） | 事件队列 | 有界 channel 满则丢弃（dropped 计数 + **阈值告警边沿回落**——每风暴恰好一次，`worker.go:103-122`；resetDropWarnIfDrained :71-75） | Flush 同步排空（测试/优雅关闭用，`worker.go:52-64`） |

**usage.flush_workers 分片语义**（`config.example.toml` + `cmd/server/main.go`）：`flush_workers=8`——usage 批内按 userID 取模分片，**同 key 恒同桶**（分片确定性）；分片并行非常驻 goroutine（每批新建，wg.Wait 收尾），**不是**常驻 worker。billing 走三车道语句化结算，无 worker 数配置。

## 9. 事件流（main 现状链）

```mermaid
flowchart LR
    SVC["管理面落库成功<br/>service/scheduler 发布点"] -->|"SELECT pg_notify('c3api_invalidate',$1)"| PG[("PostgreSQL")]
    PG -->|"NOTIFY（紧凑 JSON Change）"| L["每实例 Listener<br/>internal/notify/listener.go:239-258"]
    L -->|"Src 自播跳过"| D["装配侧 Dispatcher<br/>cmd/server/dispatcher.go:72-110"]
    D -->|"非 settings：Mark 合并脏状态"| INV["invalidate.Debouncer<br/>200ms 窗口 + 后沿"]
    D -->|"Settings：同步 ReloadSettings"| R5["settings ReloadSettings"]
    INV -->|"reloadAll 合并重载"| R1["auth Reload"]
    INV --> R2["balances Reload"]
    INV --> R3["sched InvalidateAll / InvalidateGroup"]
    INV --> R4["clients InvalidateAll"]
    INV --> R6["rules ReloadRules"]
    R5 -->|"ScopeSettings 精确重载"| R1
```

- **发布**（`internal/notify/publisher.go:133` `Publish`）：DB 写成功后发布；载荷守卫——marshal >6KB 丢 Groups 降级 Templates（full 重载），**routing dirty 不丢**：账号静态变更是 routing dirty 载体，降级后 Templates=true 经 sched 全量重载尾部武装 RequestCompile（全量 ⊇ 组级，`internal/scheduler/routing_dirty_test` 钉死）；**计费扣费路径绝不发布 NOTIFY**（每 flush 即风暴，`publisher.go` 注释）；scheduler 状态回写成功后发组级 NOTIFY（`cmd/server/dispatcher.go` adapter）。
- **监听**（`internal/notify/listener.go` `Start` :149 / `run` :200 / `consume` :256）：独立单连接（非池连接——池连接会被 idle 回收导致订阅静默丢失）；消费 → Unmarshal → Src 自播跳过 → `Dispatcher.Apply`；断线指数退避重连（1s→30s，`sleep` :278）+ 连接成功立即 `FullRefresh`（覆盖断连期间丢失，是否跳过五路由由 dispatcher bootLoaded 裁决）。
- **分发映射**（`cmd/server/dispatcher.go`）：Users → auth+余额全量；Templates → sched 全量 + clients 失效；Groups(±Clients) → sched 组级定向（upstream_key 变更带 clients 失效）；Clients 独立 → 仅客户端工厂失效；Multipliers → 余额倍率定向；Keys → auth 全量；Settings → 同步 ReloadSettings + **注册表 ScopeSettings 精确重载**（预算即时重算）；Rules → 规则表全量重载（重载清窗口计数，全实例同步语义）。
- **去抖**（`internal/invalidate/invalidate.go`）：Mark 路径零锁零 DB（atomic CAS 合并 + 非阻塞唤醒）；200ms 窗口自首次变更计时，到点 flush 一次合并重载；后沿语义（完成后再脏立即再执行）。读端永不阻塞：重载单 goroutine 串行。
- **多实例广播语义**：每实例一个 Listener，同一 NOTIFY 全实例接收 → 各自去抖窗口执行（含发布实例自身，自播仅跳过 Src==自己）；全实例最终收敛（幂等重载 + DB 权威）。
- **启动双刷**：main 侧 `snapReg.ReloadAll` 统一首刷（`main.go:651`，全成功置位 bootLoaded）→ dispatcher 首连 FullRefresh CAS 消费后跳过五路仅补 ReloadSettings；部分失败不置位 → 首连仍全量。
- **停机链**：10s shutdown 预算（`main.go:734-756`）→ `Shutdown(2s)` 优雅窗口 → `Close` 强断 → waitForInflight 100ms 轮询 → `wm.Shutdown` 反向排空；就绪和未就绪的 HTTP 服务均设 `ReadTimeout=min(proxy.upstream_timeout, 120s)`（只限请求头和请求体读取）/ `IdleTimeout=60s` / 不设 `WriteTimeout`（`cmd/server/wiring_run.go`、`cmd/server/notready.go`）。

## 10. 多实例一致性

- **并发扣费（v2 三车道结算）**（`internal/repository/billing_settle.go` + `billing_cursor.go`）：扣减与标记由**结算语句一体完成**（每窗口一次往返）——`SettleBalanceBatch`（Balance 车道：余额-only 用户，batch 谓词 NOT-IN temp-active）与 `SettleFefoBatch`（Temp 车道：temp-active 用户，集合化 FEFO + 差额透支补刀 + 标记一体，谓词 IN temp-active）。两车道 batch 谓词**互斥** → 同用户同周期不跨车道；车道间在会话锁内**顺序**执行（跨道并行即成环），车道内 **K 桶并行**。结算失败按 lane/bucket 独立闭合：失败桶本周期跳过、下周期重放（at-least-once，行保持 unbilled）。全按单位直接扣减（1 USD = 1e9 单位，零换算零取整）。游标取批/纯标记/lag/会话锁见 `billing_cursor.go`（`FetchUnbilledBatch` / `MarkBilledBulk` / `UnbilledLag` / `AcquireBillingLock`）。`usage_logs` 明细的唯一写者仍是 usage flusher（`InsertBatch`），billing 只标记/消费、不插日志。
- **多实例取批互斥**：`AcquireBillingLock` 会话级 advisory lock 是**唯一防线**——整周期（含全部车道结算事务 COMMIT）后解锁释放。行锁仲裁跨实例天然串行（`历史 spec 2026-08-10-multi-instance-design` §1 表）。
- **NOTIFY 跨实例**（§9 全链）：实例 ID = **hostname-pid-nonce**（crypto/rand 6B 随机，`cmd/server/main.go` 装配 + `instanceSrc`）——修复：容器化多实例同 hostname、pid namespace 各自 pid 1 → 纯 hostname-pid 互相碰撞 → 互把对方 NOTIFY 当自播跳过 → 失效静默全灭；自播判等 = 全串相等 `ch.Src == l.cfg.Src`（`internal/notify/listener.go` 注释）。**同一 `instanceSrc` 也是 discovery 心跳与 concSync 的 self 标识**（不自造第二套 ID）。
- **额度预算分摊**（`internal/proxy/gate.go:434-447` `allocBudget`）：`budget = consumed + ceil(remaining_eff/N)`，**N = Redis 心跳活体实例数**——`internal/discovery` 实现 `InstancesProvider.ClusterInstances()`，gate 与 scheduler 在**每次预算分配时现读** provider，心跳计数变化 ≤1 tick 天然生效，**无需任何 reload 触发**。N **不是配置项**（config 文件可漂移，Redis 心跳是唯一共识源）。并发份额（`concShare`）同源同 N（gate.go:282,291）。
- **分区 DROP 幂等**（`internal/repository/partition.go:404-416`）：IF NOT EXISTS / IF EXISTS + 撞名 42P07/42710/23505（`isDuplicateObject`）+ **42P01 stale-DROP 窗口**（`isMissingObject`、`isBootstrapRaceError`——并发实例基于过期"未分区"判定 DROP 误删对方刚建表，由最后执行 DROP 的实例补建收敛，已接受）；retention DROP 需 ACCESS EXCLUSIVE 锁与在途插入串行（`internal/usage/retention.go` 注记）。
- **失效分发兜底面**：auth-sync 60s 兜底 + per-attempt 30s 超时 + 托管 goroutine（`cmd/server/auth_sync.go`）；规则重载 Background ctx 不随请求取消（`internal/invalidate/invalidate.go`）。
- **已知接受的竞态**（`历史 spec 2026-08-10-multi-instance-design` §R2）：NOTIFY 重复投递 → mark 幂等合并；`UpdateAccountStatus` 并发 → last-writer-wins；stats Upsert 同桶累加精确；规则种子双写 → 唯一约束幂等；pricing sync 每实例独立 cron 重复 fetch（v1 接受）。

## 11. API 面

路由清单（详细契约见 `docs/admin-api.md` + `openapi/openapi.yaml`，不重复）：

| 路由 | 鉴权 | 说明 |
|---|---|---|
| `GET /healthz` | 无 | inflight/goroutines/heap（`internal/server/server.go:61-69`） |
| `/api/admin/*` | platform_admin JWT OR platform_admin 管理 key（`internal/server/server.go:71-82` + `middleware.go:49`） | 管理面（chi `Handle`，不剥离前缀） |
| `/api/user/*` | `register`/`login`/`register-code`/`forgot-password`/`reset-password` 公开，其余 RequireIdentity（JWT 或管理 key；`internal/handler/user/router.go`） | 用户面 |
| `/v1/*` | AI key 鉴权（proxy） | 8 端点：chat/anthropic/responses + WS + images×2 + search + models（`internal/proxy/router.go:19-57`）。**用 `Handle("/v1/*")` 而非 `Mount("/")`**（`internal/server/server.go:89-101`）——通配挂载会吞掉 SPA 深链 |
| `/assets/*`、`/favicon.svg`、`/`、SPA fallback | 无 | 网关内嵌 web/dist（`internal/server/server.go:103-137` + `cmd/server/embed.go:15`） |

- admin 组（`internal/handler/api.gen.go`，openapi 生成；BaseURL `/api/admin`，路由区 `:5825-6047`）：`/accounts`（含 `usage`、批量 batch-delete/batch-update、`batch-import-codex-oauth|pat`、`{id}/ext`、`{id}/groups`、`{id}/recover`）、`/groups`（含 assignments）、`/users`（含 `{id}/groups`、`{id}/balance-logs`）、`/temp-balances`、`/templates`（含 batch、`{id}/ext`——custom 的 `upstream_paths` / `request_patch`）、`/keys`、`/prices`（`/prices/entry`、`/prices/variants`；model 在 query）、`/pricing/sync`（含 `/pricing/sync/preview`）、`/rules`、`/settings`、`/mail/templates`（含 `/mail/channel-test`）、`/redemption-codes`（含 batch-deactivate、`{id}/deactivate`、`{id}/uses`）、`/usage_logs`、`/err_logs`、`/stats/*`（trend/top/entity-trend/ttft）、`/routing/*`（plan/flow/frontier）、`/overview`、`/users-top`、`/ops/workers`（ops tag 契约化并入管理面，`internal/handler/ops.go:75`）。
- user 组（`internal/handler/user/api.gen.go`，路径自带 `/api/user` 前缀）：`/api/user/auth/login|register|me|change-password|register-code|forgot-password|reset-password`、`/api/user/keys`（含 `{id}`、`{id}/rotate`）、`/api/user/groups`、`/api/user/usage_logs`、`/api/user/err_logs`、`/api/user/stats`（含 `/stats/ttft`）、`/api/user/redemptions`、`/api/user/temp-balances`、`/api/user/balance-warning-threshold`。
- AI 组（`internal/proxy/router.go:19-57`）：`POST /v1/chat/completions`、`POST /v1/responses`（upgrade → WS）、`GET /v1/responses`（仅 upgrade 放行，否则 405）、`POST /v1/messages`、`POST /v1/images/generations`、`POST /v1/images/edits`、`POST /v1/alpha/search`（codex CLI web search 独立编排，`internal/proxy/forward_search.go:105`）、`GET /v1/models`（快照读零 DB，`internal/proxy/models.go:19`）。
- **路由观测读面分页契约**（`/api/admin/routing/{plan,flow,frontier}`，详细契约见 `docs/admin-api.md`）：三处表格各自服务端分页（`offset`/`limit`，缺省 **0/20**、上限 **200**，与库内其余 `limit` 端点同约定；`/routing/plan` 另有每路由候选轴 `candidates_offset`/`candidates_limit`）。**`/routing/flow` 的 `lanes` 只是一页**，而守恒计数、`total_edges`/`stale_generation_present` 与 `sankey` 恒在**完整边集**上算（与当前页无关——否则徽标会随翻页闪烁）；`accounts` 只作用于桑基每层 top-N 折叠，折叠层 `chain_count` 守恒。旧代际徽标由服务端**精确布尔** `stale_generation_present` 决定（前端不再算占比：合并层一行聚合多代际的链，链次占比只能给出上界）。窗口起点早于观测保留截止（`routing.observation_retention_days`）时两端点**整窗 400**，不静默截断。

## 12. 配置面

`config.example.toml`（**TOML `[section]` 段头风格，全量键、不混用内联表**）段落 → 模块映射（`internal/config/config.go` 加载 + fail-fast 校验，`cmd/server/main.go` 消费，现 803 行）：

| 段落 | 消费模块 | 关键项 |
|---|---|---|
| `server` | server.NewServer + http.Server | addr/read_header_timeout/max_header_bytes/time_zone（IANA 名，空 = 进程本地；非法名启动失败）/shutdown_drain（优雅停机窗口，默认 2s，合法域 1ms..10m；主 deadline = drain + 8s 尾部，编排器 grace 需 ≥ drain + 11s——尾部外还有实例除名 2s 与 quality 终态快照 1s 的独立收尾） |
| `log` | logx.New | level/output |
| `auth` | jwtauth.Issuer | jwt_secret（必填；`C3API_AUTH_JWT_SECRET` 亦可） |
| `db` | repository.OpenPG | dsn（必填）/max_conns（20 = billing 8 + stats 8 worker + 余量）；**OpenPG 自动补丁**：lock_timeout=5s 会话级 + 计费结算事务 per-tx 10s 超时 + MaxConnLifetime=30m 滚动轮换——DSN 无需手工配置，用户 DSN 显式同名参数时尊重不覆盖；**不设会话级 statement_timeout**（与 admin 面大窗口聚合实测冲突，降级为计费路径 per-query 超时；`internal/config/config.go:58-61` + `internal/repository/repository.go:855-873`） |
| **`redis`** | pkg/redisx → discovery / concSync | **必需依赖**（实例发现等易失协调态）：`addr` 必填，空/不可达启动即失败；env `C3API_REDIS_ADDR` / `C3API_REDIS_PASSWORD` / `C3API_REDIS_DB`；password 空 = 无鉴权（占位值被拒）；`db < 0` 非法 |
| `proxy` | proxy.New | max_body_size/max_inflight/upstream_timeout（非流式上游请求默认 600s，含完整响应体读取；入站读取和账号健康探测沿用该值但上限 120s）/upstream_stream_timeout（默认 30m）/failover_attempts（合法域 1..8，越界启动失败）/usage_capture/behind_cdn/low_balance_max_concurrency+low_balance_threshold_usd（低余额用户级并发钳制，0=关闭）/stream_keepalive_interval（客户端 SSE 保活注释间隔，默认 10s；0=关闭通用定时保活） |
| `upstream` | httpx.TransportConfig | 连接池参数（max_idle_conns 8192 / max_idle_conns_per_host 2048 / force_http2 / http2_shards 1（代码默认=部署模板默认；合法域 1..64，越界启动失败；样例给 8）/ idle_conn_timeout 90s / dial_timeout 10s） |
| `scheduler` | scheduler.Config | default_max_concurrency/sync_interval |
| `usage` | usage.Recorder + StatsAggWorker + ErrLogWorker + RetentionWorker | batch_size/flush_interval/log_retention_days=30/quota_flush_interval/stats_agg_interval（默认 5m，0=禁用聚合）/flush_workers=8/errlog_* 族（注释内默认 4096/500/500ms/7 天）/stats_retention_days=180 |
| `billing` | billing.NewFlusher + BillingHooks | enabled=true/flush_interval=250ms/balance_refresh_interval=10s |
| `routing` | RoutingCompiler + 保留 worker | 仅 `observation_retention_days`（默认 7、地板 2，低于地板启动失败）；策略参数不可配（下条） |
| `supplier` | supplier 收益链 + 付款风控 | enabled=false（总开关，开启前需先 bootstrap 建表）/freeze_enabled=true/freeze_hours=24/thaw_granularity=2h（≥ 1m 且整秒，跨字段上界 ≤ 64 桶）/share_bp_default=1000（bp，10000=100%）/payout_max_backlog_rows、payout_max_backlog_age、payout_max_observe_age、risk_review_max_age |

- **智能路由策略参数无配置段**（`config.example.toml` 的 `[routing]` 段前注释）：Primary/Explore/Degraded 分层、探索比例、成本序、事故判定全部由后台 RoutingCompiler 从持久质量统计 + 采购倍率 + 运行时健康派生，**无固定全局 SLO 阈值可配**；可调项在账号与规则面。可配的只有观测保留深度（`routing.observation_retention_days`——存储成本与可查深度的权衡，且低于地板会让编译器基线窗读到已 DROP 的分钟）。
- 必填校验（`internal/config/config.go` validate）：**必填字符串** = `auth.jwt_secret` / `db.dsn` / `redis.addr`（空 → fatal）；**占位值精确匹配拒绝** = `auth.jwt_secret` / `redis.password`（change-me / change-me-too / dev-jwt-secret-for-local）。duration 除 `stats_agg_interval`（0 = 禁用）外均须 ≥ 1ms；int 下限 1（scheduler.default_max_concurrency / db.max_conns / proxy.failover_attempts / proxy.max_body_size）；failover_attempts 上限 8。
- 分区/保留/倍率等策略参数在 **DB settings 表**而非 config（`internal/domain/settings.go:13-45`）：signup 默认资源、price_source_url/price_sync_cron、service_tier_policy_*、mail.* 族、balance_warning.enabled。实例数 N **不在** settings——由 Redis 心跳活体数提供（§10）。

## 13. 架构决策记录（ADR）

每条 = 定稿结论 + **为什么** + 来源锚点（代码注释位置或 plan 文件名）。

1. **三词原则（性能 / 边界 / 优雅）**——所有方案取舍的评判标准。为什么：压测驱动演化（53k/s 目标）中每个"快"都要有边界（哪些路径不碰）与优雅（停机/失败不丢语义）。来源：`历史 spec 2026-08-11-errlog-task`。
2. **不计费不入 usage_logs**——usage_logs 成员资格按**放行路径语义（error_type ∈ {none, abort}）**判定，与 cost 无关。为什么：cost>0 判定会漏掉免费分组（倍率 0 成功行）与 0 token 成功行（空响应）；失败行（4xx/5xx/network）不入 usage_logs（拒绝风暴教训：每请求一条明细即无界积压与写放大源头），错误审计归 err_logs。来源：`internal/proxy/forward.go:377-391`（routeLog 注释）+ `历史 spec 2026-08-11-errlog-task`。
3. **表三分**——usage_logs（计费明细 30 天）/ err_logs（错误明细 7 天）/ usage_stats（聚合统计 180 天），三表独立保留期。为什么：错误审计与计费明细生命周期/查询面不同，混表使两边互相拖累（瘦身 + 短保留）。来源：`历史 spec 2026-08-11-errlog-task` + `internal/repository/partition.go:22-31`。
4. **分区 DROP 不 DELETE**——保留清理全部 DROP TABLE O(1)（比逐行 DELETE 快 5~6 个量级）。为什么：50k 并发量级 usage_logs ~4.3 亿行/天，逐行 DELETE 不可行；PG DELETE 不释放空间（usage_stats 180 天清理必须 DROP）。来源：`internal/repository/partition.go:22-31` + `internal/usage/retention.go:62` + `config.example.toml` 的 `usage.log_retention_days` 注释。
5. **双队列豁免采样**——err_logs 按来源（provenance）分队列：豁免队列（abort/failover 已计费错误）恒落盘，普通队列（401/429/402/400/404 拒绝）风暴采样丢弃。为什么：不可按 error_type 推断来源（Err429/ErrBilling/ErrAuth 在拒绝类与双轨类同时出现）；已计费错误审计价值最高。来源：`internal/usage/errlog.go:10-16` + `历史 spec 2026-08-11-errlog-task`。
6. **快照注册表边界（已合并）**——注册表不接管模块周期 ticker、不做数据缓存、不进入请求热路径。为什么：避免双 reload 竞争与热路径锁；快照数据形态与周期刷新保持各模块自管。来源：`internal/snapshot/snapshot.go:9-19` 包注释（用户拍板 2026-08-11）。
7. **单 worker 批量落盘（err_logs）**——无多 worker 并行必要。为什么：DB 写是瓶颈，写速率由 BatchSize/FlushInterval 钉死有界，采样兜底防积压。来源：`历史 spec 2026-08-11-errlog-task`。
8. **usage_logs 瘦身**——去 error_message + status_code（保留 error_type，值域收敛 none/abort）。为什么：错误排障列由 err_logs 承载（status_code integer + error_message），明细表瘦身降写放大。**无"存量库"概念**——schema 变更即全新建库，bootstrap 不做增量补列。来源：`internal/ent/schema/usagelog.go:33-39` + `internal/ent/schema/errlog.go:12,35`。
9. **锁顺序一致化防死锁**——批量 upsert 批内按 model 排序 + 40P01 重试。为什么：多实例并发同批 model 取锁顺序交错 → deadlock detected（压测启动期偶发）；排序消除主因，重试兜底残余。来源：`internal/repository/price_entry_repo.go:38`（sort.SliceStable）+ `internal/repository/litellm_upsert.go:94,103`（isDeadlock / litellmExecBatchWithRetry）。
10. **ent migrate 跳过分区表**——分区 DDL 由 bootstrap 独占管理。为什么：atlas 对分区表 diff 规划期必失败（真实 PG 实测，ent v0.14.6 + atlas v0.36.2 + PG18）。来源：`internal/repository/partition.go:660-676`。
11. **2026-08-14/15 批次裁决**——① billing 默认开启；② 使用量统计走离线聚合（stats-agg worker + stats_agg_watermark 表）；③ 价格内部统一按 per-million 毫分口径（**已被 `money-unit-scale` 取代**：最小金额单位 = 1e-9 USD，per-million 存储精度不变，口径见下文「金额单位」三条）；④ 额度回写周期键为 `quota_flush_interval`；⑤ `/stats` + `/user/stats` 计费字段以 USD 下发、TTFT 指标重写；⑥ 账号级 `base_url`。
12. **2026-08-23 ~ 09-23 批次裁决**——① **Redis 是必需依赖**：实例发现心跳 + 短时验证码，**非缓存层**；实例数 N 由心跳活体数提供；② `usage_entity_stats` 分区表承载实体维度 trend/top；③ 价格面为 `price_entries` + `price_variants` 双表；④ 计费结算为 **v2 三车道拓扑**（Balance/Temp 双车道语句化结算，扣减与标记一体）；⑤ 统计查询按形状分四个端点：`/stats/trend|top|entity-trend|ttft`；⑥ `upstream_cost_multiplier_bp` 用 `*int` 承载，以区分**显式 ×0** 与未提供；⑦ codex 批量导入支持 body 级账号配置（`enabled`/`cache_domain`/`upstream_cost_multiplier`，仅新建行生效）；⑧ key 额度设为 `0` 同步清零 `quota_used`（`AddQuotaUsed` 带 `WHERE "quota" > 0` 守卫）。
13. **2026-10-09/10 批次裁决 —— SSE 统一输出 + 续接异步绑定 + codex raw relay**：① 客户端 SSE 静默保活——无业务输出时网关按 `proxy.stream_keepalive_interval`（默认 10s）写心跳注释，字节恒 `: keepalive\n`（单换行，规避上层 SDK 对 `\n\n` 的解码错误）；② REST Responses 续接取消 **ACK-before-visible 闸门**：首个有效响应 id 在写出前 seam 快照、经常驻 worker 有界队列**异步绑定**（业务帧即刻可见；绑定失败仅观测，不回写当前响应）；WS 保留同步 ACK 门、非流式 Responses 保留同步绑定；③ 采样与出口统一——所有流式 caller 的 TTFT/usage/图像计数/轮次钩子收敛到**唯一写出前 seam**（`sserelay.Config.OnEvent`，取代 post-write `Observer`；drop 帧也采），出口判定收敛为单一 `classifyStreamExit`（取消/写失败不补写、未提交交 pipeline、已提交补客户端协议 error 帧）；④ codex responses 改由 SDK 返回 **raw body**（`StreamBody`：仅 200 接受、非 200 读尽关闭返 `*HTTPError`、禁跟随重定向、turn-state 取本次响应头），复用 native responses 流式（直连 verbatim / converted 经 `StreamMapper` 适配），删净流式手写重帧、保留非流式 renderer 与 codex 身份/轮次 hooks；⑤ `pkg/redisx` 启用 `ContextTimeoutEnabled`（Redis 超时硬生效）。来源：`pkg/sserelay/output.go`、`pkg/sserelay/relay.go`、`internal/proxy/stream_exit.go`、`internal/proxy/continuation_bind.go`、`internal/proxy/codex_responses_http.go`、`internal/sdkbridge/codex.go`、`pkg/redisx`。

## 14. 性能基准

- **目标与实测（w3 轮，2026-08-11）**（`历史 spec 2026-08-11-w3-loadtest` §一，压测机（内部环境，IP 存部署清单） / 24 逻辑 CPU / 62GB，DB postgres:18 同机，loadtest 工具交错跑 + 每请求 CPU 同口径）：
  - 目标 **53k/s**；实测 10k 并发 **56.3k** total QPS（billing off）/ 50.8k（billing on）、20k **53.3k**、25k **59.9k**——均 ≥ 历史峰值 52.3k，无吞吐塌陷（`历史 spec 2026-08-11-w3-loadtest`）。
  - 429 为种子 key 池在途门禁分摊（20k 并发 28.3%、25k 37.7%），非缺陷。
  - **时效注记**：上述数字为 w3 轮历史事实，基准后另有新轮次未收录（2026-08-13）：resp HTTP 10k 并发 33.5k→35.9k QPS、每请求 CPU -15~-17%；resp-ws 2000 连接 86k rounds/s、每轮 CPU 114µs、0 错误（`2026-08-13-resp-loadtest-retest.md`）；sdk-wiring chat 基线 51.5k QPS（落带 46.6-53.9k）、images 直连 70.0k/169µs、SDK 非流式 45-47k、流式 41k/344µs（`2026-08-13-sdk-wiring-loadtest.md`）。与 w3 数字不冲突（51.5k 落带含 w3 值），引用时勿当作最新。
- **转换成本数据**：见 §5（off 基线 52.3k / 232.8µs；on 差距收敛 -10.9% QPS / +17.8% CPU；pprof 转换路径 22.6%→8.5%）。strip 预筛 ≈1.5% QPS / ~1% CPU 差异（`历史 spec 2026-08-11-w3-loadtest`）。
- **request_patch 成本（P5 终态，AMD Ryzen 7 7840H / Go 1.27.3，`-bench -count=1`）**：无配置 HTTP helper 8.9 ns/op、0 allocs（WS 4.9 ns/op、0 allocs；无配置是**硬断言**，不靠 bench）；有配置头 326.5 ns/op、112 B/5 allocs，WS 握手 423.9 ns/op、112 B/5 allocs——这 +1 alloc/+48 B 是「闭包构造从 proxy 内联搬进 domain 跨包函数」的**内联边界 artifact**：生产口径（闭包赋给逃逸 sink = 真实交给 aiclient 的形态，`BenchmarkRequestPatchConfiguredHeaderForcedEscape`）BASE 与 P5 都恰好 **48 B/1 alloc**，`TestRequestPatchForcedEscapeOneAlloc` 已把该口径钉成硬断言，**验收以 forced-escape 为准，不把 `ConfiguredHeader` 的 +1 当回归**。有配置 body 2.7 µs/op、1433 B/17 allocs；WS 非 `response.create` 帧 19.5 ns/op、0 allocs，命中 create 帧 2.6 µs/op、897 B/10 allocs。**probe 终态**：无配置 19.8 ns/op、0 allocs（注入告警回调的生产形态下仍 0），有头配置 203.8 ns/op、48 B/1 alloc（每 probe ≤1 枚闭包），有 body 配置 4.2 µs/op、896 B/10 allocs。即：开关关闭与未引入本特性同档，只有配置存在且真正命中时才付解析成本。
- **风暴教训**（压测 2026-08-11 修复链，`internal/billing/flusher.go` / `internal/repository/partition.go` 注释 + `历史 spec 2026-08-11-errlog-task`）：
  - **分区漂移**：price 快照列/ttft_ms 合入后旧分区表缺列 → 新二进制连旧库 INSERT 42703 全停；根治 = **全新建库**（无补列路径，schema 变更即重建）——存量漂移面由此不存在。
  - **巨批**：单用户积压 1M+ 行 → 单事务 2000+ 分片串行 8 分钟（xact_age 08:02 实证）+ 堆涨 4.6GB；修复 = 单用户拆事务 ≤10k 行/事务（`internal/billing/flusher.go`）。
  - **缺名帧**：非规范上游缺 `event:` 行 → 流式转换断流；修复 = data `type` 字段推断事件名（现为共享实现 `pkg/sserelay/relay.go:46` `InferEventName`）。
  - **拒绝风暴**：单 key 限流 161k req/s → 60s 冲至 9.8M pending 行 / RSS 7.5GB；修复 = 拒绝行不入 usage_logs 明细 + err_logs 有界队列采样（`internal/proxy/forward.go:375` recordRejected）+ 计费改**账本游标消费**（无内存 pending 队列，积压即 DB 行——后续 v2 三车道结算把此面彻底消掉）。
  - **停机截断**：复测在途批次 Background ctx 令停机拖至分钟级；修复 = baseCtx 可取消 + Close 预算约束截断 Warn（`internal/billing/flusher.go:289`）。
- 测试基座：业务/集成测试全量真实 PostgreSQL（独立库命名 `c3api_test_*` 避开竞争）；pgxmock v4 仅存单测桥接与历史保留（`internal/repository/repository_test.go:21,33,43` + `pg_account_groups_test.go:24`），不用于业务/集成测试。

## 15. 给 agent 的纪律清单

改动前逐条对照：

1. **改热路径**（proxy 包）：先读 §3——热路径零 DB 零 per-request 锁；开关关闭 = 快照读 + 分支、开启 = 预筛零解析；投递永不阻塞；每加一步检查是否引入锁/DB/分配。改完必须跑 `go test ./internal/proxy/... -race` + 压测复测（转换 on/off 交错对比，见 §14 方法论）。
2. **加快照/改快照字段**：读 §7——快照形态 atomic 整表换入或 RWMutex 整体换 map；刷新源三选一（invalidate 事件 / 周期 ticker / 启动同步），新增字段必须接一个刷新源；**新快照走 snapshot.Registry 注册**（`cmd/server/main.go:354-366` Register + `:651` ReloadAll 统一首刷，scope 分发经 dispatcher）——注册表只持元数据，不接管 ticker/不缓存/不进热路径；快照数据实现与刷新源仍各模块自管。
3. **加表**：ent schema 新文件（snake_case 命名勿混）+ repository 子仓库 + service/handler 接线；**分区表**（usage_logs / err_logs / usage_stats / usage_entity_stats 同型）必须同时改 `internal/repository/partition.go` 列事实源 + **在场/取反断言锚测试**（`internal/repository/partition_internal_test.go:51` `TestUsageLogColumnDefsMatchCreateDDL`——DDL↔事实源列集合相等 + 新列在场 + 旧列取反）+ bootstrap 调用（`Ensure*Partitioned` 族）+ retention 配置（`Drop*PartitionsBefore`）。
4. **加 worker**：实现 `worker.Worker` 契约（幂等 Start/Close、Close 未 Start 安全）→ `cmd/server/main.go` 注册（注意注册顺序决定反向排空次序：产生流量的 worker 后注册先排空，旁观者最后注册最先关）→ 有背压面时声明背压/丢弃/观测语义（水线或丢弃计数）。
5. **接线（跨包发布/回调）**：读 §9——跨层一律接口化 + cmd/server 装配侧粘合（notify 不 import invalidate、scheduler 不 import notify 是硬约束）；NOTIFY 变更必须进 dispatcher 映射表 + 载荷守卫（>6KB 降级 full）。
6. **计费改动**：读 §10 + ADR 2/3——扣费恒条件 UPDATE（FEFO + 行锁），预检只是软门禁；usage_logs 只收放行路径行；billing.enabled=false 时 `invBalances` 必须保持 nil 接口（防 typed-nil panic，`cmd/server/main.go:217-221`）。
7. **测试基座**：repository/service 测试 = 真实 PostgreSQL（独立库命名 `c3api_test_<任务名>` 避开并行竞争），不用 sqlite/pgxmock（pgxmock 仅存单测桥接）；必须 `-race` + gofmt 干净。
8. **流程**：SDD 三件套——spec 先行（`.omo/plans/` 当日日期命名）→ spec review 通过才派实现 → 实现 → 内容评审（验收标准核对锚点/裁决清单）→ 合并 main（--no-ff）→ 清理 worktree/分支。commit 中文一句话。
9. **文档纪律**：本文档锚点随代码漂移——以代码为准，行号仅作定位线索；合并时若 main 已前进需重核锚点。
10. **改出站请求修饰（`request_patch`）**：读 §4——配置面唯一解析 `domain.ParseRequestPatch`、body 唯一执行器 `domain.ApplyRequestBodyPatch`、头 wire 判据唯一 `pkg/headervalid`、头装饰/帧 hook 只在 `internal/proxy/request_patch.go`；新增/删除出站调用点必须同步 `egress_call_sites_gate_test.go` 与 `relayws_call_sites_gate_test.go` 的计数；无配置零新增分配、出站 `Accept-Encoding` 不变量、`{api_key}` 永不落日志三条不得破。给 `template_exts` 加列走 §6 的 `PostBaselineColumns()` + 新 NNNN 迁移 + `RequiredVersion`，不重生成 0001。
