# internal/ — Go 后端分层地图

> 根 AGENTS.md 覆盖项目级约定/命令；本文件只讲 internal 各包职责与接线。深度主题见 `.omo/memory/topics/`。

## 包职责一览

| 包 | 职责 |
|---|---|
| `ent/` | **生成物**。手写 schema 在 `ent/schema/*.go`（19 实体）；usage_logs/err_logs/usage_stats 三表被 migrate hook 排除，DDL 归 PartitionRepo 管 |
| `repository/` | Repository 门面实现 service.Store；`WithTx`(txDriver) 让 ent 构建器与裸 SQL 同事务；OpenPG 自动补 `lock_timeout=5s`、MaxConnLifetime=30m |
| `proxy/` | /v1/* 网关热路径（见根 CODE MAP） |
| `handler/` | 根包=管理面(/api/admin, oapi-codegen)；`user/`=用户面(/api/user)；`org/`=组织 owner 面(/api/user/org, 第 6 个生成包，整组 OrgScope)。**没有 v1 子包——/v1 在 proxy** |
| `httpface/` | HTTP 报文面收敛点：错误信封/JSON 写出 + 分页与统计窗口参数解析。叶子级（只依赖 `domain` 与 `service/errors`），由 handler、server、auth 三方共用 |
| `service/` | 一资源一文件；`errors/` 叶子包 8 哨兵；探测准入（4 执行+16 等待）与唯一 30s 期限在本层 |
| `probe/` | 单账号单模型探测执行（account-model-test/account-probe-content）：纯执行已准入 ctx；origin 锁定（codex 通道按凭据类型派生 chatgpt.com / api.openai.com）、不跟随重定向、2 MiB 响应体上限、固定分类+有限错误码；文本/images（generations/edits）/search 200-only 安全预览（output_preview/image_previews）、图片取图与脱敏；只读 |
| `codexproto/` | codex 协议的**纯数据与纯解析**（零内部依赖叶子包）：`DeriveAccountID`（JWT claims → `chatgpt_account_id`）+ 用量查询失败的类型化分类 `Error{Kind, Err}`。让 handler 解 account id、认用量错误而不必 import `sdkbridge` |
| 领域件：`billing` `scheduler` `domain` `rule` `usage` `protoconv` `sdkbridge` `pricing` `notify` `server` `auth` `invalidate` `credential` `config` `snapshot` `worker` | 各自职责见上表与包内 AGENTS.md |

## 包内 AGENTS.md 索引

大部分包有自己的 `AGENTS.md`（"为什么有这个包 / 职责入口 / 不变量 / 验证"四段）。
下表只列**改动前该先读**的那几个；其余同名文件在包目录下直接可读。

| 你想改… | 先读 |
|---|---|
| **任何跨包 import** | `architecture/AGENTS.md` — allow 矩阵 / 加债四步 / 三本账 / 指纹 / 中性叶子包范式 |
| 值类型层（`Selection` / `AttemptPlan` 契约） | `api/AGENTS.md` |
| 认证 / 鉴权 / ctx 里的用户 id | `auth/AGENTS.md` |
| 计费（成本纯函数 / 余额快照 / 游标） | `billing/AGENTS.md` |
| 协议转换（十二方向 / 能力表 / 丢弃计数） | `protoconv/AGENTS.md` |
| 质量折叠 | `quality/AGENTS.md` |
| 供应商收益 / 解冻 | `supplier/AGENTS.md` |
| `usage_logs` 写入 / 分区 / 离线聚合 | `usage/AGENTS.md` |
| 定价与换算系 | `pricing/AGENTS.md` |
| 价格同步/预览的**结果值**（handler 侧消费方接口、`FetchError` 谓词） | `pricingresult/AGENTS.md` + `handler/AGENTS.md` |
| PostgreSQL 事务可重试错误分类（SQLSTATE） | `pgretry/AGENTS.md` |
| 实体状态枚举（active/disabled）的权威定义 | `statusenum/AGENTS.md` |
| 供应商记账/解冻/视图链的**存储契约**（worker 声明、repository 实现） | `supplierport/AGENTS.md` |
| codex 协议的**纯解析/纯数据**（account id 派生、用量错误分类类型） | `codexproto/AGENTS.md` + `handler/AGENTS.md` |
| 规则引擎 | `rule/AGENTS.md` |
| 路由装配 / 中间件 | `server/AGENTS.md` |
| 多实例广播 | `notify/AGENTS.md` |
| 去抖失效 | `invalidate/AGENTS.md` |
| codex 会话池 | `identitypool/AGENTS.md` |
| **ent schema（唯一该手改的 ent 位置）** | `ent/schema/AGENTS.md` |
| **跑 PG 集成测试** | `testsupport/AGENTS.md` + `testsupport/pgtest/AGENTS.md` |
| 迁移 DDL 生成器 | `db/migrate/gen/AGENTS.md` |
| 错误哨兵归属（该进哪个包） | `storeerr/AGENTS.md` / `paymenterr/AGENTS.md` |

**中立叶子包**（只依赖 stdlib，`to: []string{}`）：`modelmap` / `identityenv` / `pkg/headervalid`（头 wire 判据，`pkg/*` 不受 legacy 通道管辖）/ `pricingresult` / `codexproto`。
**只依赖第三方驱动的叶子**：`pgretry`（只 import `pgconn，零内部依赖）、
`statusenum`（零 import）。
**只依赖 domain 的契约叶子**：`supplierport`、`loadport`。
⚠ `codexproto` **禁止** import 任何 `internal/*` 或 `pkg/*`（尤其禁止"薄包 sdkbridge"——那会带进 218 个传递依赖，中立叶子失效）；它的 JWT 解析与第三方 `codexsdk.AccountIDFromToken` 是**两份实现**，一致性由 `codexproto_test.go` 的对照用例钉住。
**测试夹具特权**（`testFixtureAllow`，跨层是允许的）：`testsupport/`、`ent/`、`db/migrate`、
`repository`、`rulepersist`、`sdkbridge`、`server`、`billing`。

## BPS 接入边界

- **独立 provider**：BPS 的端点、凭据、device profile、Responses/WS 车道全归 `bps-sdk`；c3api 只在 `internal/sdkbridge` 适配。`boundary_gate_test.go` 守门：proxy/service/repository 不得直接 import SDK。
- **Redis 归 SDK**：`NewBPS(rdb, failureHandler)` 只接收现有 `redis.Client`；token record、key hashing、CAS/fence 在 `bps-sdk/redisstore`。c3api 不写 BPS token key，也不保存登录会话。
- **profile 只写**：授权成功后由 SDK 生成并随 identity envelope 持久化；请求、响应、日志都没有 raw profile。
- **身份组**：`credential.Type.IdentityGroup()` 是查重作用域的唯一来源（codex-oauth/codex-pat/siwc 同组，bps 独立）；`account_ext` 的唯一性由 `migrations/0002_account_ext_identity_group` 的部分唯一索引承载，Go 侧不再复制第二套类型判断。
- **迁移**：已应用迁移不可变；schema 变更只新增 `internal/db/migrate/migrations/NNNN_*`，版本水位与 head 快照以迁移包自身为准，不在别处复写。**baseline 表加列**还要登记 `repository.PostBaselineColumns()`（gen 的 `MigrateHookForBaseline` 据此从 0001 生成物裁列，物理列由新 NNNN 迁移 ADD COLUMN 补——0001 不重生成、runtime automigrate 仍建全列），并随依赖一起抬 `migrate.RequiredVersion`；先例见 `template_exts.request_patch` / `0004_custom_request_patch`（架构文档 §6）。
- **出站传输**：`template_ext.codex_responses_transport` 对 Responses 原生 provider（codex 通道（oauth/pat/siwc）+ bps）同义；`ws` 只改上游车道，客户端 HTTP 仍收 SSE；catalog 恒为 HTTP，不是传输的前置条件。
- **本地拒绝**：`sdkbridge.BPSLocalRejectMessage` 是唯一文案映射；只输出固定句或字段名，SDK 错误原文与上游 body 不出适配器。

## SIWC（`siwc`）接入边界

- **第四种 codex 通道类型**：`siwc` 与 codex-oauth/codex-pat 同一身份组（同一上游 ChatGPT
  身份命名空间）、同一 `account_ext` 列组，但打 **OpenAI 平台面**（`api.openai.com/v1`）而不是
  codex 后端面；平台面由 SDK 的 Auth 自报 profile（`codexsdk.SIWCWithRotation` /
  `SIWCToken`），网关不传 URL/头。
- **数据面全在 SDK**：authorize URL / 回调校验 / 换码 / 再授权 / 刷新 / 轮转 / 判死分类都在
  `codex-sdk`；c3api 只做端点、持久化（oauth 三列 + `codex_identity.siwc` 子树）、控制台与调度。
  `internal/sdkbridge/siwc_cred.go` 是 domain→SDK 材料的**唯一**映射点。
- **无服务端登录会话**：pending（含 PKCE verifier）由浏览器持有并回传，网关不落中转状态
  （因此不需要 Redis/TTL）；登录状态走返回值（`authorized`/`reauth_required`/`denied`）。
- **能力与创建面**：`siwc` 在 `credential.typeCapsTable` 里是 `loginOnly=true` +
  `supportsContinuation=false` 的**反例**（平台面 `store=false`）——任何"能力=通道"或
  "创建面=通道"的推导都会在 `TestTypeBehaviorFrozen` / `TestContinuationCapabilityIsNotChannel` 上红。

## 分层与请求流

```
chi(internal/server/server.go)
 ├─ /api/admin/* → adminAuth(静态token或platform_admin JWT，快照角色覆盖claims) → handler.AdminAPI
 ├─ /api/user/org/* → org.Router(RequireIdentity → RequireOrgOwner；越域404) → handler/org.UserAPI
 ├─ /api/user/*  → user.Router(register/login公开，其余RequireJWT) → user.UserAPI
 └─ /v1/*        → inflightLimiter → proxy.AIRouter → guardPipeline(key快照鉴权零DB)
三面共用 httpface.WriteJSON/WriteServiceErr ←→ service.Service(哨兵错误) ←→ repository.Store
写库成功后 → inv.*(本地去抖) + publish(NOTIFY c3api_invalidate)
```

- **domain 是万能依赖汇**：60+ 文件引用，业务层(scheduler/proxy/service)只依赖它取共享类型
- **Service 注入模式**：不逐仓注入——一个复合 `Store` 接口(repository.Repository 实现)；构造 `New(store, sched, inv, pub, ruleReload, keys, log)`；**禁止新增 Set* 事后回填**（构造环结构性消除：抽组件按序构造或走既有直连路径；settings 本地生效已回归 invalidate KindSettings，`svc.SetLocalDispatcher` 已删），存量回填（SetUsageSnapshotter 等）在清理队列；读路径状态=4 个 atomic.Pointer 快照(settings/pricing/imagePrice/functionPrice)
- **角色模型三级** platform_admin|supplier|user（spec 2026-10-09：`supplier` 为消费能力超集，供应商面可达集单一事实源 `domain.SupplierSurfaceRoles()={supplier,platform_admin}`；`supplier` 不得访问 `/api/admin/*`）；空表首个注册者自动 platform_admin；JWT HS256 TTL 24h，快照 status fail-closed

## 常驻 Worker（注册序=反序排空序，main.go:476-486）

| Worker | 循环/配置键(默认) | 要点 |
|---|---|---|
| invalidate | 200ms 窗口(硬编码) | trailing-edge 合并脏标记；reloadAll 矩阵在 invalidate.go:12-27 |
| scheduler | `scheduler.sync_interval`(30s) | 选号快照重建 |
| rule-engine | 事件通道+1min 窗口清理 | 有界 chan 满则丢弃计数 |
| usage | `usage.flush_interval`(500ms)+`quota_flush_interval`(10s) | 按 userID 分片 8 worker；毒行二分隔离 |
| errlog | `usage.errlog_flush_interval`(500ms) | exemptQ(必存)/rejectQ(风暴采样)双队列，来源不可串 |
| cont-bind | 批节奏内部默认(2ms 凑批/256 条) | REST 流式续接异步绑定；停机先禁入队再排空 |
| codex-conversation | 50ms 节拍(内部默认，无配置键) | Codex 会话簿 `book.Flush` 批量落 Redis；紧跟 cont-bind 注册，停机预算内最后 Flush 一次；Stats 暴露 conv_*/shape_* |
| slot-session-touch | 每小时（内部默认，**无配置键**） | 槽位会话续期：每 tick 收集已发布视图里 `installationID != ""` 的池的全部槽位键，按 ≤`identitypool.SlotSessionBatch`（1000）键/批 `Touch`，**整个 tick 一个 2s 预算**（1h 相对 24h TTL 有 24 次余量；失败不重试、下一 tick 重投）；空 tick（无可续期池）也记成功（`last_tick_ok=true`，否则无池部署永久红灯）；缺键/失败按账号 1/min WARN。请求路径零 Redis 不变 |
| pricing-sync | settings `price_sync_cron`(默认 0 3 * * *) | 启动即拉一次+gronx cron |
| retention | 每小时 | DROP 过期日分区+预建今明；redemption_uses 有界 DELETE≤5000/轮 TTL 固定 90d；P5 起 `usage_org_group_hourly` **按天分区**（F1），与 usage_stats/usage_entity_stats 共用 `stats_retention_days` cutoff 走**分区 DROP+预建**（同一循环、逐表错误隔离） |
| stats-agg | `usage.stats_agg_interval`(5m，0=禁用) | 双区间分离：watermark 只推进到 T=now−lag，绝不推进到重算上界 R1；advisory lock 单写者；P5 起同一事务写三桶（cube + entity 含 `entity_type='org'` + 组织×分组×UTC 小时桶，与 cube/entity 同一窗口/覆盖写入幂等；日粒度读时合成） |
| billing(条件) | `billing.flush_interval`(1s)+`balance_refresh_interval`(10s) | 账本游标消费（三语句结算车道）：排空式循环+单取批面（零价行内存路由）；`consumeBatchFiltered` 依次跑 Balance/Fefo **两用户车道** + **org 车道（第三 phase，`HasOrgFunds()` 门控，未启用零成本；视图 nil = 停摆打一次 WARN）** + 零价扫；每车道 K=4 桶级并行（桶键 `user_id%K` / `payer_id%K`，`SET LOCAL sync_commit=off`）；org 车道独立 summary/`SetOrg`、`orgCtl` 封顶 **8000**（64000 行 org 批 = 10–21s 持锁 > lock_timeout=5s）；**K7′ 锁序** `org_wallets → organizations(FOR KEY SHARE) → org_members → users`（详见 `internal/billing/AGENTS.md`）；batchController 以实测语句时长自适应批规模（[500,64000]，种子 8000，时间预算 8s=0.8×repo settleTimeout，见 batch_controller.go）；结算失败保持 unbilled，失败桶本周期抑制、下周期重放；lag ≥1s 节流（Close 排空绕过） |
| notify | 阻塞 LISTEN | **专用 pgx.Conn 非池连接**(池回收会静默丢订阅)；断线退避 1s→30s，重连必 FullRefresh |
| auth-sync | 60s 兜底 Auth.Reload | cmd/server/auth_sync.go |

排空惯用法（billing 与 usage 两包各自声明，有意重复）：loopDone + baseCtx/baseCancel + flushMu 作在途屏障 + inflightAbandonGrace 500ms。

## Goroutine 监督契约（2026-08-26）

生产代码**禁止裸 `go` 起常驻循环**——统一走 `internal/worker`：可重启循环 `worker.GoLoop`/`Loop`（panic→Error 日志带栈→5s 重启，尊重 ctx 取消）；一次性收尾 goroutine `worker.GoRecover`；既有 defer 形态的单点兜底用 `worker.CatchPanic`。可预期的失败一律 error 化（comma-ok 断言、nil 守卫），监督者只兜真正的异常残渣——panic 是 bug 的症状，别让重启掩盖该修的错误处理。

## NOTIFY 失效流

`c3api_invalidate` 单通道；Change 九字段(users/templates/clients/multipliers/keys/settings/rules/groups[]/src)。发布端 >6KB 降级(丢 Groups 置 Templates=true)；Src=hostname-pid-6B随机数 防容器 pid 撞车自吞。cmd/server/dispatcher.go 做 Change→Debouncer 映射；**settings 例外走同步 ReloadSettings**（预算要读到新 N）。计费扣费路径永不发 NOTIFY。

## 数据不变量（动 repository/billing/usage 前必读）

1. FEFO：temp_balances 按 expires_at ASC(NULLS LAST=永久最后)；行级条件 UPDATE→余额条件扣→无条件透支→用户缺失跳过但仍记日志
2. `cost == Σ logs.Cost` 经分块保持：逐行累加，禁止按比例公式(整数截断会归零)
3. 幂等键 `(request_id, created_at)` 唯一索引；COMMIT 孤儿重试撞 23505 = 成功；检测必须 errors.As 全链匹配
4. lock_timeout=5s 的由来：一次 pg_dump 长事务卡死 FEFO UPDATE→8 个 flush worker 全挂→全局计费停摆；statement_timeout 故意不设(杀 ScanStats 大窗口)
5. ent 迁移永不做分区表 DDL(atlas 无法 diff)；列定义 Go 事实由 TestUsageLogColumnDefsMatchCreateDDL 家族锚定
6. 新鲜库 watermark 初始=now−lag 而非 epoch（防全史扫描+撞已 DROP 分区）

## 配方：新增管理端点

1. `openapi/openapi.yaml` 加路径（勿打 user tag）
2. `go generate ./internal/handler` 重生成 api.gen.go
3. AdminAPI 方法实现：严格 decode → svc 调用 → httpface 写出；列表参数过 ClampLimit(200)
4. service 层：校验返回哨兵；写成功后 inv.* + publish；repo 错误走 mapRepoErr
5. 需新持久化：扩 service.go 对应 Store 子接口 → repository/<x>_repo.go 实现
6. 路由与鉴权零代码（HandlerWithOptions BaseURL=/api/admin 自动挂载）
7. 测试：handler 用 fakestore fakes；PG 测试按根 COMMANDS 起 test-compose
