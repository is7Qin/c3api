# PROJECT KNOWLEDGE BASE — c3api

**Generated:** 2026-08-24 · **Commit:** b8a6477（合入） · **Branch:** main
**Deep-dive memory:** `.omo/memory/MEMORY.md`（主题蒸馏 + 历史裁决，本地不入 git）

## OVERVIEW

自托管 AI 网关：单 Go 二进制（内嵌 React 控制台）统一暴露七种请求格式——OpenAI Responses（REST+WS）、Anthropic Messages、Chat Completions、Images、Codex search、模型列表（`/v1/models` + gemini 发现面 `/v1beta/models`、`/v1beta/models/{model}`）、Gemini（`/v1beta/models/{model}:generateContent`、`:streamGenerateContent`、`:countTokens`）。无状态网关 + 双必需依赖：PostgreSQL 18（全部持久状态）+ Redis 8（实例发现心跳 + 短时验证码 + Responses 续接绑定 + Codex 会话簿 `codex:conv:*`/`codex:turn:*` + 槽位会话 `codex:slot:v1:*`，非缓存层）；跨实例失效走 NOTIFY `c3api_invalidate`。schema/config 无迁移路径，升级=全新部署。

## STRUCTURE

```
cmd/server/       # 组合根：main.go 全部装配顺序；dispatcher(NOTIFY→invalidate)；auth_sync worker；go:embed dist
internal/
  proxy/          # 热路径：guardPipeline→failoverLoop→caller_*；不变量：零 DB、零每请求锁
  handler/        # /api/admin(oapi-codegen 生成路由) + /api/user(JWT) + /api/user/org(第 6 个生成包，整组 OrgScope)
  httpface/       # HTTP 报文面收敛点：错误写出+严格解码+分页窗口参数（叶子包，三方共用）
  service/        # 业务逻辑；errors 叶子包=8 哨兵错误；publish/reload 用 WithoutCancel；探测准入+唯一期限
  probe/          # 单账号单模型探测执行：纯执行已准入 ctx；origin 锁定+不跟随重定向+2 MiB 上限+固定分类；文本/images/search 200-only 安全预览（只读）；custom request_patch 与 proxy 共用 domain 核心，残余失败 WARN 由组合根注入、自身不写日志
  repository/     # pgx+ent 数据访问；日分区引导(usage_logs/err_logs/usage_stats)
  ent/            # GENERATED——禁止手改
  scheduler/      # 选号快照；copy-modify-Store 不可变视图
  rule/           # 规则引擎；Kind 五值 ok/429/4xx/5xx/network
  billing/        # 计费游标消费者(ledger-cursor)：Cost 纯函数、Balances 快照、FlusherStats(lag 族)
  usage/          # usage_logs 唯一写点(InsertBatch)+在线配额累加+watermark 离线聚合
  pricing/ notify/ invalidate/ credential/ sdkbridge/ protoconv/ domain/ config/ worker/ snapshot/ auth/ server/
pkg/              # 可复用层：aiclient(上游原始出栈+decorate 装饰缝)、sserelay(SSE 中继)、httpx、headervalid(头 wire 判据叶子包)、logx、cryptox
web/              # React+TS+Vite+shadcn 控制台（见 web/AGENTS.md）
tools/            # e2e(build tag e2e)、loadtest(+setup)、fakeupstream
openapi/ deploy/ scripts/build.sh   # 无 Makefile
```

## WHERE TO LOOK

| 任务 | 位置 |
|---|---|
| gemini 作为**客户端**（原生直通 `:generateContent` / `:streamGenerateContent` / `:countTokens` + 发现面 `GET /v1beta/models[/{model}]`） | `internal/proxy/gemini.go`（鉴权归一 + 读后处理 + 帧编码唯一）→ `internal/proxy/caller_gemini.go`（`geminiNativeCaller`：零转换直通，复用 `geminiUpstreamPath`/`stripGeminiEnvelope`/`geminiUsage`/`geminiFrameWriter` + `p.rawJSON`（非流式）/`p.clients.RawPost`（流式；`handleGeminiCountTokens` 也在这里——**不计费**、在 `scheduler.reserveOnView` 预留前按 `{action}` 资格过滤、仅真实尝试走 failover 骨架，fail-closed 计数见 `cap_count_tokens_unsupported`（日志值仍是 `count_tokens_unsupported`））→ `internal/proxy/gemini_models.go`（发现面，与 `/v1/models` 共用 `lookupGroupModels` 的内存快照数据源）→ 车道优先级沿用 `caller.go` 的「直连优先、`convertedRoute` 只补差」（有 gemini 模板 ⇒ 直通；只有 `gemini_to_*` 方向 ⇒ 转换，日志字段 `gemini_lane=native|converted`） |
| gemini 作为**上游**（chat/resp/mess → gemini） | `internal/domain/upstream_paths.go`（`ExpandUpstreamPath` 单一展开器）→ `internal/protoconv/gemini_req.go`（请求构造器）+ `gemini_source.go`（响应源适配器）→ `internal/proxy/caller_converted.go`（两条 gemini 传输分支：`x-goog-api-key` / `alt=sse` / 出网前剥离 model+stream） |
| 改 AI 格式路径 | `internal/proxy/forward_*.go`(HTTP 面) → `caller_*.go`(上游策略) → `pipeline.go`(守卫骨架) |
| 协议转换 | `internal/protoconv`（十二方向：chat↔resp/mess 四方向 + mess→chat / resp→chat + gemini→chat / gemini→resp / gemini→mess + gemini 作为**上游**的三个源 **chat→gemini / resp→gemini / mess→gemini**；请求侧全字节级，响应侧除 chat→resp 外是 map-based；gemini 请求侧是**一次映射遍历 + 每目标一个发射器**，gemini 作上游侧是**一个共享构造器（`gemini_req.go`）+ 每源一个适配器**（响应侧同理：`gemini_source.go` 共享源解码 + 每客户端一个摆放/流式叶子）） |
| 上游客户端/鉴权注入 | `pkg/aiclient`（Factory 双缓存；`rawPostCT` 收 `in http.Header` 走 `RelayHeaders`，唯一剔除清单在 `relay.go` 的 `relayDeny`） |
| 出站请求修饰（custom `request_patch`） | `internal/domain/request_patch.go`(唯一解析/Canonical) + `request_patch_headers.go`(头/body 选择判据，三面唯一实现) + `request_patch_apply.go`(body 执行器) → `internal/proxy/request_patch.go`(Selection 投影/WS hook/WARN 单一实现+probe 注入构造) → `pkg/aiclient`(decorate 缝) → `internal/probe`(6 个工厂调用，经 domain 核心与注入的 `PatchWarn`) |
| 新增管理端点 | `openapi/openapi.yaml` → 重生成 → `internal/handler/*.go` 实现 → `web` 跑 `pnpm gen:api` |
| 扣费链路 | `internal/proxy/pipeline.go`(guardPipeline：`ResolvePayer` 入口决议，`rm.payerID` / `rm.freeOnly` 唯一写点) → `internal/proxy/forward.go`(logWithCtx 盖章 `payer_kind/payer_id` + 内存 `FreeOnly`；applyMultiplierLog 对仅限免费请求保留 RawCost、Cost=0；routeLog 定态 `billed` 并分表) → `internal/repository/billing_cursor.go`(游标消费) → `internal/billing`(Cost 纯函数 / Balances 双域快照) + `internal/repository/billing_settle.go`(三车道语句化结算 balance/fefo/org) |
| 组织 owner 面 | `openapi/openapi.yaml`(tag=org) → `internal/handler/org/`(第 6 个生成包，整组 `RequireOrgOwner`；`/api/user/me/*` 在 user tag) → `internal/service/org_owner.go`·`org_transfer.go`·`org_invites.go` → `internal/repository/org_*_repo.go`；成员资格是 `internal/auth` 的**独立快照**（不进 `UserSnapshot`），写命令在事务内二次校验 owner；新增入口：用户自建组织 `POST /api/user/me/org`（tag=user，identity-only）、**成员自退 `POST /api/user/me/org/leave`（tag=user，identity-only；owner ⇒ 409、软删 + 审计 `member_leave`）**、管理台组织列表 `GET /api/admin/organizations` 支持 `search`/`status`/`limit`/`offset` 且响应 `{items,total}`、owner 审计 `GET /api/user/org/audit` |
| 定价 | `internal/pricing`（金额单位常量唯一在 `domain.MoneyUnitsPerUSD` = 1e-9 USD；`×1e15` 只属于价/1M 的存储精度，bp 换算是 `×1e4`——三套比例禁混用，见 `internal/pricing/AGENTS.md`） |
| 用量/统计（写侧） | `internal/usage`：`usage_logs` 唯一写点 `InsertBatch` + 日分区 + watermark 离线聚合；stats-agg 每周期**同一事务**写三张桶 `usage_stats` / `usage_entity_stats` / `usage_org_group_hourly`（小时存、日读） |
| 统计面/报表（读侧，**K15–K18**） | 只读**聚合桶**（不触达 `usage_logs`）：`internal/repository/stat_org_query_repo.go`（org/key 报表）·`stat_repo.go`/`stat_entity_agg.go`（cube/entity 写侧）·`org_reports_repo.go`（对账）→ `internal/service/stat.go`·`org_reports.go`（**唯一窗口入口 `orgReportWindow`**，上限 = 运行时 `usage.stats_retention_days`）→ `internal/handler/stat.go`·`organization_reports.go` + `handler/org/api_reports.go` + `handler/user/stats.go` → `web` 统计页（选择器从 capabilities 的 `max_days` 派生）。**K15 只读聚合桶 / K16 维度预算（单桶≤2 维、高基数不互交、新桶必须登记+基数用例）/ K17 窗口来自配置 / K18 不回填**；**新增一个统计切片要改哪些文件（读切片 ≈12–16 / 新桶表 ≈23）、门禁地图与分区固定税**见 `internal/usage/AGENTS.md`「统计面设计原则」节 |
| 规则/限流/选号 | `internal/rule` + `internal/scheduler` |
| 凭据轮转传播（SDK 自刷新 → CAS 回写 → 组广播 → 其他实例组重载） | `internal/sdkbridge/codex.go`（`rotateWriteback`：CAS(K **+ 旧 AT**) → 本地失效 → `GetAccountGroups`+`PublishGroups`；`decideCredentialVerdict` 每条目一次的陈旧凭据裁决）→ `internal/repository/ext_codex_repo.go`（`WriteOAuthRotationCAS` 是**唯一**轮转写入口，恒带 K + 旧 AT 双围栏 / `ErrStaleCredential`）→ `cmd/server/wiring_codex.go`（`RotationDeps` **六件** = 五个业务依赖 + `Log`：`Store` nil = 不回写，`GroupSource`/`Publisher` nil = 不广播；回写 2s / 广播 1s 两段**独立**预算）→ `cmd/server/dispatcher.go`（**既有** `Change{Groups}` 链，接收端零新增） |
| 配置项 | `config.example.toml` + `internal/config/config.go`（fail-fast 校验） |

## CODE MAP（热路径核心符号）

| 符号 | 类型 | 位置 | 职责 |
|---|---|---|---|
| `guardPipeline` | method | internal/proxy/pipeline.go:84 | auth→组资格→quota→付款决议与可花预检→两级并发门→限流 骨架 |
| `handleFormat` | method | internal/proxy/caller.go:126 | 4 种 REST 格式共享入口（scanKeys 单遍提取） |
| `UpstreamCaller` | iface | internal/proxy/caller.go:98 | 一格式一实现； owns 记录/failover 分类 |
| `RequestPatch` / `TemplateUpstream` | struct | internal/domain/request_patch.go / request_patch_headers.go / template_upstream.go | custom 出站修饰值类型（头 + 八键 body 面）+ **数据面执行核心**（`RequestPatchHeaderLayers`/`ApplyRequestPatchHeaderLayers`/`RequestPatchHeaderDecorator`/`RequestPatchFormat`/`ApplyRequestPatch`，HTTP/WS/probe 三面唯一实现）；`ParseRequestPatch` 唯一 wire 入口；快照里只读共享指针 |
| `headerDecorator` / `bodyPatch` / `wsHeaderDecorator` / `wsClientFrameHook` / `PatchWarnFunc` | func/method | internal/proxy/request_patch.go | Selection 形态薄适配（判据全在 domain）+ proxy 独有 WARN 单一实现：`emitBodyPatchWarn` + `bodyPatchWarnGate`（template+format 1min）+ 导出 `PatchWarnFunc(log)` 供 probe 注入；无配置 nil/原切片（生产口径 0 alloc，有配置 forced-escape 48B/1） |
| `decorate` 参数 | param | pkg/aiclient/aiclient.go / responses_ws.go | 6 个 HTTP 出站方法 + `ResponsesWSDial` 的装饰缝：在网关默认头之后、强制 `Del Accept-Encoding` 之前执行（nil = 快路径） |
| `digestTemplateUpstream` | func | internal/scheduler/static_key.go | `TemplateUpstream`（Paths + Patch）合并进既有 32B 摘要槽（tplDigests 仍 5 项，planKey 392B 不变） |
| `relayWS` / `wsRelayTransport` | method/iface | internal/proxy/ws_relay.go:54/:35 | WS 双向中继合一；5 方法隔离 responses vs codex |
| `ConvertRequest`/`StreamMapper` | func/struct | internal/protoconv/protoconv.go | 请求转换十二方向分发；流式逐帧零分配映射（chat 源两方向 + gemini 的帧由 `chat_stream.go`/`gemini_chat_stream.go`/`gemini_resp_stream.go`/`gemini_mess_stream.go`/`resp_gemini_client_stream.go`（resp 客户端）/`mess_gemini_client_stream.go`（mess 客户端）自解析；`Map` 的 resp/mess 具名分派**必须在** `Target()==Gemini` 早返回之前） |
| `Factory` / `rawPostCT` | struct/method | pkg/aiclient/aiclient.go | 模板级客户端缓存+URL 缓存；HTTP 面走 `RelayHeaders`（default-allow + `relayDeny`） |
| `Relay`/`InferEventName` | func | pkg/sserelay/relay.go | 池化 SSE 中继；inLine 续片状态机 |
| `Codex` | struct | internal/sdkbridge/codex.go:27 | codex SDK 适配：账号级缓存+fatal 回调+轮换；出站走 `egress.Client.Codex`（关自动 gzip）。有对话标识 → SDK 会话簿（`proxy.Deps.Conversations`，`codexRequestPrep`/`dialCodexWS`）合成身份，否则槽位身份（`Selection.IdentityFor`）；SDK 本地拒绝 `ErrInvalidRequestBody` → 客户端 400（`codex_local_reject.go`） |
| `SettleBalanceBatch` / `SettleFefoBatch` | method | internal/repository/billing_settle.go:60/:67 | 双车道语句化结算：扣减+billed 标记同事务原子（每窗口一次往返）；`runSettleStmt` 的 marked==batch 比对守卫 → `errConcurrentMark` 堵锁丢失双扣 |
| `SettleOrgBatch` | method | internal/repository/billing_settle.go:93 | org 车道结算（K7 第三个 phase，`settleOrgSQL` 唯一语句）：A′ 部分覆盖+应收、`budgeted` 成员额度累加、`settle_arrears` 欠款流水；**K7′ 锁序** `org_wallets → organizations(FOR KEY SHARE) → org_members`，`org_lock_anchor AS MATERIALIZED` 是 `settle × ReplaceOrgMembers` 无环的唯一锚（见 `internal/billing/AGENTS.md` 锁序段） |
| `ResolvePayer` | method | internal/billing/payer.go:63 | 全仓唯一 payer 决议（政策、资金各取一次快照）：`(0,true)` 个人 / `(orgID,true)` 组织 / `(0,false)` 组织不可用或成员错位 ⇒ 付费 402、仅免费放行；成员开关先于 kill switch；政策严格首载，运行期刷新失败在资金周期重试 |

## CONVENTIONS

- **字节级(gjson)边界按请求/响应分开看**：**请求侧十二方向全部字节级**（`internal/protoconv/req_fast.go` 的 `chatToMessRequest`/`messToRespRequest`/`respToMessRequest`，`chat_resp.go` 的 `chatToRespRequest`，`mess_chat_req.go` 的 `messToChatRequest`，`resp_chat_req.go` 的 `respToChatRequest`，`gemini_in.go` 的**一次映射遍历** + `gemini_chat_req.go` 的 `geminiChatSink` / `gemini_resp_req.go` 的 `geminiRespSink` / `gemini_mess_req.go` 的 `geminiMessSink`，以及反向共用的 `gemini_req.go` 构造器 + `chat_gemini_req.go` / `resp_gemini_req.go` / `mess_gemini_req.go` 三个源适配器）；**响应侧只有 chat→resp 字节级**（`respToChatResponse`），`respToMessResponse`/`messToRespResponse`/`messToChatResponse`/`chatToMessResponse`/`chatToRespResponse` 仍是 `decodeObj` 的 map-based——响应侧不对称是有意的，别"统一"
- **chat 源两方向（mess→chat / resp→chat）的丢弃必须计数**：内容模型判 `polDrop` 的块（document 非纯文本源、search_result、redacted_thinking、file 图片、input_file、加密思考）在转换里走 `noteReqDrop(dir, field)` / `noteRespDrop(dir, field)`（**按面选入口**：请求转换文件用前者、响应转换文件用后者），键是 `"<方向>|<面>|<字段>"`（面 ∈ `req`/`resp`）；有状态字段（`previous_response_id` 等）判 `polReject`，**整请求 400**，不许静默丢
- **方向命名双轨**：`ProtocolConvertXToY`=客户端说 X 上游说 Y；转换函数按数据流命名(`respToChatResponse`)
- **base_url 可带协议前缀**（如 `/zen`），但拒绝以 `/v1` 结尾（防 `/v1/v1/...` 404）；openai 族自动补 `/v1`
- **配置 fail-fast**：未知键、时长<1ms、受控整数<1、占位密钥(change-me 等)全部启动即炸；改 TOML 键名=故意破坏性变更
- **测试**：testify **只 require 不 assert**；PG 测试真实 PostgreSQL（pgxmock 仅 5 个遗留/冒烟文件勿扩展：repository_test/rule_repo_test/pg_account_groups_test/signup_bootstrap_pg_test/notify publisher）；全仓 `t.Parallel()`=0 串行；固定 `time.Date(2026,8,...)` 注入时间；channel 屏障替代 sleep（参考 codex_test.go runWave）
- **出站请求修饰（custom `request_patch`）= 可信配置面，不是入站透传**：`relayDeny` 只剔除客户端入站头；`request_patch` 执行在它之后（出网前最后一步），可覆盖网关默认头与 JSON body，唯一硬边界是出站 `Accept-Encoding`（保存期 400 + 运行期跳过——上游响应必须是明文，否则 relay/usage/转换静默拿压缩字节）。`{api_key}` 只在 header 值展开、来自当次 attempt 原始 cred（failover 每 attempt 重算）、**永不写日志/err/usage、GET 原样回显占位符**；无配置必须零新增分配（helper 返回 nil/原切片）。改出站调用点必须同步 AST 门禁（`egress_call_sites_gate_test.go` / `relayws_call_sites_gate_test.go`）。三面判据/执行核心唯一在 `internal/domain/request_patch_headers.go`（proxy/probe 禁止复制）；body sjson 残余失败 WARN 也只有一个实现（`emitBodyPatchWarn` + 共享 `template_id+format` 限频表），probe 经组合根注入 `proxy.PatchWarnFunc(log)`、自身不 import logx/不写日志。分配验收按 **forced-escape 口径**（生产路径有配置 48B/1 alloc、无配置 0；`BenchmarkRequestPatchConfiguredHeader` 的 +1 alloc 是跨包内联边界 artifact，不作回归口径）。
- **前端**：pnpm only（本机须 `--config.node-linker=hoisted`）；schema.d.ts 由 `pnpm gen:api` 生成禁手改
- **金额单位（spec money-unit-scale）：最小金额单位 = 1e-9 USD，常量唯一在 `domain.MoneyUnitsPerUSD`**（`1 USD = 1e9` 单位 = 100 分 × `MoneyUnitsPerCent`）。历史名字 `*_millis`/`*_milli`/`credit_milli` 与「毫分」措辞一律**按新单位解读**（列名不改，改列名是另一件事）。四条硬约束：
  1. **禁止**在任何包内再写 `1e5`/`100_000` 做金额换算（USD ↔ 单位只走 `internal/httpface/convert.go` 的 `USDToUnits`/`UnitsToUSD`；前端只走 `web/src/components/fmt.ts`）。A4 门禁用 grep 钉住。
  2. **单位变更只能走迁移**（`internal/db/migrate/migrations/NNNN_*`，一条 SQL 把每个金额列 ×N），**禁止**进程内启动期缩放或读路径乘系数——两个实例用不同系数读同一行就是静默错账。
  3. **金额变更必须停机滚升**（`replicas=0` → 等心跳过期 → `helm upgrade` → 恢复）；`migrate.NeedsZeroInstances()` + `-migrate up` 的 preflight 会拒绝有心跳实例时的升级（详见 `deploy/helm/README.md` 与 `internal/db/migrate/AGENTS.md`）。迁移 Job 的 ceiling 按**数据量**定，不按「卡锁」定：0016 是单事务全表 UPDATE，1e6 行 `usage_logs` 实测 545/634 s（空闲实例）到 1083/1105 s（实例仍在清理上一轮死元组时），预算按 **545–1105 s/1e6 行**，默认 `migrations.job.activeDeadlineSeconds=3600` 在**最差**速率下覆盖 ~3.3e6 行、最好速率下 ~6.6e6 行（CLI 自己的 2h 上限对应 ~6.5e6–1.3e7 行），大库 `--set migrations.job.activeDeadlineSeconds=<更大>`；超时**只回滚不半缩放**，脚本契约 `verify-helm-render.sh` 的 l) 钉住下限。
  4. **倍率是 basis points 的业务语义（`×1e4`，10000 = ×1）与最小金额单位无关**；`0 < 倍率 < 0.0001` 无法用 bp 表示 ⇒ 400（`httpface.NormalToMultBPChecked`），**不得**静默舍成 0（0 = 免费）。
- **commit**：标题一行英文(conventional 前缀)+正文中文；不擅自 push

## ANTI-PATTERNS（本项目明令禁止）

1. 业务代码直接 import zap——日志只走 `pkg/logx`（logx.go:5）
2. 网关做**配置驱动**的「客户端头→上游头」映射——透传 = default-allow + 全仓唯一一份 `relayDeny`（详见 `pkg/aiclient/relay.go`，不可被配置穿透，扩容须过同级评审）；必剔**凭据组四种写法** `Authorization`/`X-Api-Key`/`X-Goog-Api-Key`/`Cookie`（凭据/跨租户态）+ `Accept-Encoding`（gzip 漏计费）与入站足迹族（`X-Forwarded-*`/`Forwarded`/`Via` 等——描述**入站**连接，网关亦不追加自身观测；写清单须用规范形 `X-Real-Ip`/`Cf-Connecting-Ip`/`True-Client-Ip`，常见写法能编译但永不命中）及 `Expect`（入站 100-continue 协商，客户端可注入的延迟放大器）/`X-Request-Id`（网关自己写过，递上游=泄漏内部关联 id 或让客户端注入未校验值）。凭据组**只能靠这份清单收口**：gemini 面的 `normalizeGeminiAuth` 只覆盖 `/v1beta/*`，非 gemini 路由上没有第二道删除（`X-Goog-Api-Key` 就是这样漏了整整一个切片）。deny-list 不是安全边界（`X-Client-IP` 等自定义键照旧达上游，不得宣传为「防 IP 泄漏」）。codex WS 面不喂任何客户端头（握手头仅来自 SDK，spec §12）。**例外边界**：custom 模板的 `request_patch` 是可信配置面的出站声明（不读客户端输入、无 passthrough 规则），执行在 `relayDeny` 之后，不属于本条禁止的「客户端头→上游头映射」（见 #12）。
3. 未知账号类型静默 fallback 到 api_key——显式报错（forward.go:736）
4. 裸写 scheduler 已发布快照视图——必须 copy-modify-Store（scheduler.go:921）；disabled 账号不得被在途事件复活
5. 响应后副作用跑在请求 ctx 上——NOTIFY 发布/规则重载必须 `context.WithoutCancel`；但裸 WithoutCancel 无界，本地 Apply 包 30s 超时（setting.go:79）
6. 客户端断连当上游错误冷却账号——记 499，不进 failover 分类（forward.go:604）
7. 上游错误原文/内部 ID/key 明文透给客户端——未识别错误归一化 502 "upstream rejected request"（rule/engine.go:414）
8. 复用缓冲切片跨帧/跨回调保留——scanner/relay 缓冲仅回调期内有效（relay.go:23、codex.go:232）
9. 测试 time.Sleep 掩盖竞态——用屏障/watchdog；CI 无 -race，别赌
10. 手改生成物：`internal/ent/**`、`handler/*/api.gen.go`、`web/src/lib/api/schema.d.ts`
11. 破坏 usage_logs 单写点——INSERT 仅 usage flusher InsertBatch（billing worker 只 UPDATE 标记）；`billed` 出生定态仅 `proxy.routeLog` 一处判定（forward.go:663-670），**付款主体出生盖章仅 `proxy.logWithCtx` 一处**（forward.go:816+：`rm.payerID > 0` 才写 `payer_kind='org'`+`payer_id`，结算侧永不重解析）；`rm.payerID` 的唯一写点是 `guardPipeline`（`ResolvePayer` 每请求恰一次）；扣费标记必经结算语句的 marked==batch 比对守卫（`errConcurrentMark`，billing_settle.go:222-240），绕开=丢并发双扣防御
12. 把入站 `relayDeny` 与出站 `request_patch` 混为一谈，或把 `request_patch` 当「客户端头→上游头」透传 DSL——前者约束客户端头（不可被配置穿透），后者是可信配置面的模板声明（执行在 deny 之后；无客户端数据、无 passthrough/表达式规则，`{api_key}` 是唯一占位符）。同样禁止：热路径打印 patch 的 key/value/body、把 `{api_key}` 展开值或上游回显 key 写进日志/`err_logs`/`usage_logs`、无配置路径新增分配、出站 `Accept-Encoding` 放行（响应编码不变量，保存期必须 400）。也不得在 probe/service/其它包复制 request_patch 的头/body 判据或 WARN 文案/限频表（判据唯一在 `internal/domain/request_patch_headers.go`、WARN 唯一在 `internal/proxy`），不得为让 bench 数字复现把装饰器构造复制回 proxy；probe 的「不 import logx/不写日志」不变量不得被 WARN 需求打破。

## COMMANDS

```bash
# 本地开发（:18080 网关 + :5173 前端代理 /api）
# 管理面鉴权：首个注册用户自动成为 platform_admin（bootstrap 后登录即可），
# 或自签发管理 key（mk- 前缀）。
export C3API_AUTH_JWT_SECRET=$(openssl rand -hex 16)
go run ./cmd/server -config config.toml
cd web && pnpm install --config.node-linker=hoisted && pnpm run dev

# 测试（镜像 CI；PG 测试需 TEST_DATABASE_URL，缺省 skip）
docker compose -f deploy/test-compose.yml up -d        # 本地 PG :15432
export TEST_DATABASE_URL="postgres://postgres:c3api@localhost:15432/c3api_test"
go vet ./... && go build ./... && scripts/test.sh -count=1   # 每个 PG 测试克隆一个私有库（模板库 + CREATE DATABASE ... TEMPLATE），不再需要 -p 1

# 代码生成漂移检查（CI contract-gen 同款）
go generate ./internal/handler/ ./internal/ent/ && git diff --exit-code
cd web && pnpm gen:api && git diff --exit-code

# 构建（web/dist → cmd/server/dist → go:embed 单二进制）
bash scripts/build.sh
# 或手动： cd web && pnpm build && cp -r dist cmd/server/ && CGO_ENABLED=0 go build -o bin/server ./cmd/server

# E2E（独立 CI job "e2e"，需 docker compose；本地先起 base PG/Redis）
docker compose -p deploy -f deploy/test-compose.yml up -d --wait
TEST_DATABASE_URL="postgres://postgres:c3api@localhost:15432/postgres?sslmode=disable" \
  C3API_REDIS_ADDR="127.0.0.1:16379" \
  go test -tags e2e -count=1 -timeout 20m ./tools/e2e
# 细节（资源隔离/专用栈/registry 回收/基线更新规则/单机边界）见 tools/e2e/AGENTS.md

# 压测三件套
go run ./tools/fakeupstream -addr :9100 -chunks 100 -latency 20ms
# 该桩同时模拟 chat/responses/messages/images 与 **gemini 原生端点**
# （`[v1beta/]models/{model}:generateContent|:streamGenerateContent|:countTokens`；
# 流式恒带 `?alt=sse` 时回 SSE 帧、否则回官方 JSON 数组；countTokens 回确定性
# `{"totalTokens":N}`；注入面认 `Authorization`/`x-api-key`/`X-Goog-Api-Key` 三类凭据头）
go run ./tools/loadtest/setup -addr http://127.0.0.1:8080 -admin-jwt <platform_admin JWT> -upstream http://127.0.0.1:9100 -users 5000 -accounts 5000 -groups 20 -keys-out keys.txt
go run ./tools/loadtest -mode stream -addr http://127.0.0.1:8080 -key ck-xxx -concurrency 10000 -duration 5m

docker run --rm --entrypoint sh -v "${PWD}:/repo:ro" -w /repo alpine/helm:3.16.3 scripts/verify-helm-render.sh   # helm chart 契约门（同 CI helm job，helm v3.16.3；本机无 bash）
```

## NOTES（踩坑即事实）

- **端口分裂**：单测 PG=:5432(CI)/15432(本地 compose)；e2e 由 harness 每 run 新建唯一 PG 库（c3api_e2e_*）+ Redis 逻辑库 1..15 + 动态端口，不再有固定 c3api_e2e 库
- **worker 注册序=反序排空语义**：billFlusher 在 listener/authSync 之前注册（main.go:485-491：首位注册→停机最后扫游标），动顺序前读注释
- **typed-nil 陷阱**：invBalances 声明为接口类型非具体指针（main.go:233，2026-08-10 真实 panic 事故）
- **凭据轮转对编译探针不可见（spec credential-rotation-propagation）**：SDK 自刷新只锁父行、不推进 C/K（身份中性是刻意的：推进 K 会让管理面 If-Match/失败围栏误判，并把 backstop 变回每 tick 全量），`account_exts` 又无时间列 ⇒ `compileStalenessSQL` 的九元组**看不见轮转**。凭据收敛只走 NOTIFY：写者 `Change{Groups}`、接收端组重载；丢通知由监听器重连 FullRefresh 兜底。别再在任何注释/文档里声称"每次 ext 写都 co-bump 父行 lifecycle_revision"。同一切片的另两条硬约束：**AT 换代由随租借冻结的 `CredentialDigest` 承载**（同 RT 也要换 `codexEntry`，否则旧 Auth 的 at 缓存让实例永久出旧 AT）；**刷新终态的陈旧凭据采纳**每条目最多一次 DB 读（原子裁决位 0/1/2/3，state=1 必须走到 2/3，否则 fail-open）；轮转写面**只有一个入口**（`WriteOAuthRotationCAS`）——不带旧 AT 谓词的历史变体、`Repository` 门面与服务接口上的轮转写方法都已删除，别再为「历史签名」加回第二条更宽的门
- **禁止新增事后回填（owner 2026-09-14 纪律）**：构造环必须结构性消除——把能力抽成独立组件按序构造，或走既有直连路径（dispatcher 直连 svc.ReloadSettings/ReloadPricingCtx；settings 本地生效走 invalidate KindSettings）。`svc.SetLocalDispatcher` 已按此拆除；存量 Set* 回填在清理队列
- **ent 迁移跳过 4 张「有 ent 实体的分区父表」**（`usage_logs` / `err_logs` / `usage_stats` / `usage_entity_stats`——atlas 无法 diff 分区键），分区由幂等 bootstrap 负责、失败即 fatal。**全仓按日分区父表共 8 张**：另 4 张没有 ent 实体（`routing_quality_fact` / `routing_flow_fact` / `attempt_logs` / `usage_org_group_hourly`）⇒ 不进该过滤集。两份 allowlist 必须同步：`repository/partition.go` 的 `partPartitionedParents`（bootstrap）与 `db/migrate/catalog/catalog.go` 的 `PartitionParents`（静态指纹/adopt）；漏登记 ⇒ 日分区进静态指纹 / adopt 报 unexpected
- **统计面（P5 K15–K18）**：报表的**任何**查询不得触达 `usage_logs`（只读聚合桶；现聚合实测单组织 300 万行时 0.88–1.08s/请求）；单桶 ≤2 个业务维度且高基数轴（user/key/entity_id）不互交——新桶表必须在 `repository/pg_stats_bucket_budget_internal_test.go` 的允许清单登记维度 + 基数用例（`TestStatsBucketDimensionBudget`）；窗口上限 = **运行时** `usage.stats_retention_days`（超限 400 回带 `max_days`，前端选择器从 capabilities 的 `max_days` 派生，禁写死天数）；**不回填**且 UI 不提示数据起点；日桶是 UTC 日历日（展示按 UTC 格式化）；有界读面（by-group ≤100 组 / my-key ≤200 key）的截断必须显式回传 `truncated`/`total`，禁止静默少算
- **chi v5.3.1 双 Mount panic**：/api/admin 用 Handle 不用 Mount；SPA NotFound 会传播进子路由需自行 404 API 前缀
- **http.Server 无 WriteTimeout**（SSE 保护）；上游传输 Proxy:nil 显式直连（HTTP_PROXY 防劫持）
- **env 覆盖只替换第一个下划线**：C3API_DB_DSN→db.dsn；前缀必须大写
- **billing 默认开启**：空价格表=所有模型 402，需先 POST /api/admin/pricing/sync
- CI 无 `-race`、无 GOMAXPROCS——这两条是已知取舍不是遗漏；e2e 已进独立 `e2e` CI job（docker compose 前置，dependabot 由 dependabot-ci.yml 接手）
- **`internal/proxy` 已知 flaky（2026-11-16 实测；均非某次改动引入，别为单次红灯改断言）**：
  - `TestRoundG16bNoSecondRowPerRound/unbillable_abort_is_err_only_once`——**已确定性化**（`round-billing-abort-determinism`）：测试改为先读 relay 的关闭帧（1011）再 `<-env.out`，不再用 `CloseNow` 抢先制造 clientErr/upErr 竞态。生产侧的首因竞态（`setErr` 首写生效、分类优先 clientErr）仍在，别在别处再制造同一竞态。
  - `TestStreamFailureH7DispatchedFailureOutcomesValidate/codex_HTTP_零帧写失败（网关超时）` 与 `TestStreamFailureH7ReverseCodexZeroFrameFailureOutcomeValidates`——**已确定性化**（`h7-budget-determinism`）：原失败面是「墙钟与上游首帧竞速」（预算建在请求 ctx 的 80ms `WithTimeoutCause` 上，预算先到期 ⇒ 代码从未尝试写首帧 ⇒ flow 捕获为空，红在 `Should NOT be empty, but was []`），现改为**首帧写事件触发**、注入点下沉到生产缝 `(*Proxy).streamBudgetCtx`（出口自己持有的那层 ctx，`p.streamBudget` 包内替换），上游首帧延迟 **0/20ms/150ms 三档都必须 PASS**；缝的唯一性由 `stream_budget_call_sites_gate_test.go` 的 AST 门钉住（裸写回 `WithTimeoutCause(…, UpstreamStreamTimeout, …)` 即红）。生产行为未变（默认分支逐字等价），**别在别处再按墙钟给流预算**，也别把「goroutine 传播」当生产真因（那是实验壳 artifact）。
  - `TestFoldProducer_concurrentRequestsConserveSameMinute`——守恒 8→6/7：只在 `-race` 全量下见过（分支 2/26，main 0/32，Fisher p≈0.2 无差异证据）。`-run` 单跑 60 次不复现，吃的是包级负载。
  - `TestCodexSlotPathStillWorks`——第三个请求偶发非 200（1 次，未捕获 body）。在 `HandleResponsesWS` 收尾插 50ms 探针后第三个请求照旧 200 ⇒ **「抢账号并发槽」假设不成立**，成因仍未定。
  - `TestAnthropicErrorFrameConsumedBySDK`、`TestSessionG6LeaseExclusiveAndCancelDoesNotAdvance`、SDK 的 3 个 shape/instructions-id 用例——历史观察，本次未复测。
  - 处置：红灯先 `-count=10 -run <name>` 复跑，再拿 main 对照，最后才怀疑改动。
