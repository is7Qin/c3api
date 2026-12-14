# internal/sdkbridge — Codex SDK 适配层

> 根 `AGENTS.md` 覆盖项目级约定；`internal/AGENTS.md` 是分层地图。本文件只讲
> sdkbridge 的职责与探测 seam。

## 职责 / 入口

- 生产 Codex 适配：`Codex`（`codex.go`）持有账号级 SDK client/Auth 缓存、fatal
  回调、轮转与 WS/HTTP 传输；`clients.go` 是 SDK 工厂接线。
  - Codex HTTP（`clientOnEgress` 的 `WithTransport`）与 WS 拨号（`DialPrepared`）都用出口
    池派生的 `eg.Codex.Transport`（关闭自动压缩的独立连接池，`egressCodexTransport`）；
    `eg.Codex == nil` 时回退 `eg.HTTP.Transport`——只为测试里手写的 `egress.Client`
    字面量，生产不会出现。
  - 每请求身份由 proxy 给出：`ResponsesPrepared`/`StreamBodyPrepared` 收 `codexsdk.Identity`
    （会话路径由 SDK 会话簿 `Prepare` 合成，槽位路径为 `Selection.IdentityFor`）；WS 拨号
    `DialPrepared` 透传 `WithConversation(book, req, frame)` 或 `WithFirstFrame(frame)`。
  - **SIWC 豁免会话簿**（`Prepared.IgnoresConversationBook()`）：proxy 的身份装配点只判
    「这是不是会话路径 ∧ 有没有对话标识」，**不**判凭据类型（`internal/proxy` 由 AST
    门禁禁止凭据类型分支）⇒ 带 `Session-Id`/`Thread-Id`/`prompt_cache_key` 的 SIWC 请求
    也会被装上 `CallRequest.Book`。而 SIWC 打平台面（`store=false`，没有平台侧的会话
    概念），SDK 对「平台面 + WithConversation」是**显式拒绝**（`ErrSIWCProfileUnsupported`），
    且那个错误不是 `*DialError` ⇒ 分类读成连接级失败 ⇒ 客户端 5xx。豁免只能落在身份装配
    点：`wsIdentity` 只给 `WithFirstFrame`、`httpIdentity` 连 `Book.Prepare` 都不调
    （零存储往返）。门禁：`TestCodexSIWCIgnoresConversationBook` /
    `TestCodexSIWCConversationBookHTTPIgnoresPrepare`（同输入 codex-oauth 对照臂仍走会话簿）。
    `translateError`/`translateDialError` 保留错误链（`EnvelopeError`、`DialError` 都实现
    `Unwrap`），proxy 才能 `errors.Is(err, codexsdk.ErrInvalidRequestBody)` 做本地拒绝。
  - WS 空闲连接上限 `codexWSConnCacheCapacity = 256`（每个 HTTPClient = 账号 × 出口；
    仅上限、不预分配）；`Options.WSConnCache` 只是可测性入口。
- **BPS 探测**：复用数据面同一 `BPS` 实例与同一 `(accountID, identityRevision)`
  TokenAuth（HTTP/WS client 共享，auth 缓存与 client 同锁）；`Probe:true` 时 prepared
  与 `Prepare` 两处 `reportFatal` 均跳过、传输取模板值（空=HTTP，不按 Format 推导）、
  `Detail=裸 code`/`OutputPreview=未脱敏`（由 service 收口）；AccountFatal 删除该代际
  auth 与全部共享 client（同 K 可重建）；探测可触发 token 轮换（写 Redis）。
- **SIWC 数据面（`siwc_cred.go`）**：`siwc` 凭据的 domain→SDK 映射与 Auth 装配
  （`buildSIWCAuth`）。三件事：`SIWCWithRotation` 由 **Auth 自报平台面 profile**
  （`api.openai.com/v1`，平台头集合、`platformBody`、不发 `Chatgpt-Account-Id`），
  网关不传 URL/头；`WithOnTokenRotatedExpiry` 把**真实**到期时刻写进条目槽
  （`codexEntry.expiresAt`，`atomic.Pointer[time.Time]`），`rotateWriteback` 只读槽；
  `WithOnAuthFatal` 与 codex 共用同一判死回调。字段分区（`oauth` 三列是 at/rt/expiry
  的运行时真值，`codex_identity.siwc` 子树是登录材料）只在本文件合并一次。
  **首帧守卫只在这一支打开**（`e.firstFrameGuard = true` → `codex.go` 的
  `clientOnEgress` 调 `EnableFirstFrameGuard()`）：平台面的「200 之后、内容帧之前」
  错误声明必须在承诺 200 之前折成真实状态码；codex 面不透传上游帧（没有这条数据面
  形状），WS 臂**不得**装（预读会先置 `done` 让 1009 惰性回退永久失效）。在 main 的
  pre-delivery hold 契约下（`codexDirectStreamPlan` 的 `holdPrelude=true`），
  `event: error` 的已知配额码在无守卫车道也落未提交 429/换号（与守卫同客户端结论）；但
  `response.failed` 载荷不在 `sserelay` 的失败载荷判据里（无守卫时只是流内终态帧 ⇒
  200 已交付、不换号），守卫仍把它折成 `*HTTPError{429}`——这是守卫作用域的可观察
  差异（`internal/proxy` 的 `TestSIWCFirstFrameGuardWiring` 的 `response.failed`
  一对子用例钉住）。
- **SIWC 登录面（`codex_siwc_login.go`）**：`CodexSIWCLogin` 只做 domain⇄SDK 翻译，
  协议决策（authorize URL 参数、回环回调校验、换码表单、再授权）全在 SDK：
  `Start` 生成 pending（**agent_name 固定 `c3api`**，生产端点常量由 SDK 默认值给出）、
  `AuthorizeURL` 由 pending 现算（**无状态**，网关不存会话）、`Complete` 一次换码并
  返回三态。错误映射是本文件唯一的判断逻辑：`ErrSIWCCallbackState` → 包
  `domain.ErrSIWCCallbackInvalid`（保留 `errors.Is` 链）⇒ service 映射 400；
  `ErrSIWCScopeMissing` → `domain.ErrSIWCScopeMissing`（⇒ 502 + 可操作提示）；
  `*codexsdk.SIWCError` → `*domain.SIWCError{Op,StatusCode,RequestID}`，
  **上游 Body 逐字段丢弃**（它会带 code/verifier 等凭据材料）。未知状态字符串 = 错误
  （绝不默认成某个终态）。pending 逐字段显式翻译，不做结构体转换——SDK 加字段时
  漏翻译是编译期可见的。
- **expiry 槽不许传 nil**：`RotationStore.WriteOAuthRotation` 的 nil 语义是
  `ClearCodexOauthExpiresAt()`，而探测面把本地过期列当唯一过期判据 ⇒ 传 nil = 让账号
  立刻被判过期。槽只在"从未有过过期信息"时才为 nil；
  `storeRotatedExpiry`（零值 = 不覆盖）。
- **条目换代判据只有 `credSig`**（oauth refresh / pat key / codex account id）：
  `siwc` 子树变化或 K 前进都**不**换代（Auth 的 at 缓存/单飞/轮转状态必须连续），
  重登靠 oauth refresh 列换代。门禁：`TestCodexSIWCEntryReuseFollowsCredSigOnly`。
- 诊断/探测 seam（`stream_body_once.go` / `one_shot.go`）——全部只做一次临时
  **静态凭据** client + `WithTransport`（不传 `WithTimeout`；期限只由 ctx 决定），
  **不取** ClientTable/Auth 缓存、**不装** fatal 回调、**不轮转**、**不写日志**；
  身份恒为匿名（`codexsdk.Identity{}`），**不经会话簿**（不读写 Redis）；探测 payload
  自带 `model`，不会触发 SDK 本地拒绝：
  - `StreamBodyOnce(ctx, cred, token, accountID, transport, payload, readBody)`：
    `StreamBody` 的 200/非 200 状态与 raw 搬运；**凭据类型决定鉴权入口**——
    `credential.TypeSIWC` → `SIWCToken(token)`（平台面静态令牌，不发
    `Chatgpt-Account-Id`），其余 → `PAT(token, WithPATAccountID(accountID))`；
    `AuthPermanentlyRevokedError` 记 401；200 body 在 `BodyReader` 返回后恰好
    关闭一次；`BodyReader` 禁止 Close。
  - `GenerateImageOnce(ctx, token, accountID, transport, params)`：SDK
    `GenerateImage`；外层 `oneShotTransport` 捕获最后一次 HTTP 状态与响应体读出
    字节数，**typed success 返回真实状态**（201/204/206 不得冒充 200）+
    `MarshalImageResponse` 生成的 wire body；`*HTTPError` → 真实 status + raw；
    `AuthPermanentlyRevokedError` → 401 + raw；其他错误 → 捕获 status（无则 0）+
    err；200 读出 >8 MiB（含 typed success / parse 失败）→ `ErrBodyTooLarge`。
  - `SearchOnce(ctx, token, accountID, transport, payload)`：SDK `Search`；真实
    status + raw；revoked → 401 + raw；传输错误 → 0 + err；200 且 len(raw) >
    2 MiB → `ErrBodyTooLarge`（非 200 由调用方 cap 截断到恰好 2 MiB，不判溢出）。
- `ErrBodyTooLarge` 是本包导出的 200 溢出哨兵；probe 用 `errors.Is` 映射固定
  文案：StreamBodyOnce/SearchOnce 为 `response exceeds 2 MiB`，
  GenerateImageOnce 为 `response exceeds 8 MiB`。body 由 SDK 读取/关闭；调用方
  cap transport 保证对应上限（2 MiB / 8 MiB）。
- **上游错误码 → HTTP 等价状态**（`upstream_status.go`，spec
  `inband-input-error-kind` + `siwc-quota-error-semantics` + `upstream-failure-faces`）：
  `UpstreamStatusFrom(code, typ string) (int, bool)` 是「上游错误载荷 → HTTP 等价状态」的
  **唯一归因入口**：`code` 查两张既有表，`typ` **只查耗尽族**（`usage_limit_reached` 的
  实证承载就是 `error.type`，`error.code` 为空；把 `typ` 扩成全码表会把 `rate_limit_error`
  之类静默升格成 429）。`UpstreamCodeStatus(code)` 保留为 `typ` 空载的旧名（薄包装，
  签名与语义零变化）。本包（以及 proxy）**禁止**持有任何码集副本、禁止自己写 status↔
  档位的第二套映射——码表只有 SDK 里的一份，现在是**两族**
  （`upstreamInputStatusCodes`：6 个输入内容类码 ⇒ 400；
  `upstreamQuotaStatusCodes`：**8** 个配额/限流族码 ⇒ 429，内含**耗尽族 4 码**），网关只
  消费结论。
  `QuotaCodes() []string` 是同一张表配额族的**只读枚举转发**（排序副本），唯一消费者是
  `internal/domain` 的 `TestUsageFaceCodeParity`——双向一致门禁靠它遍历 SDK 侧，因此
  门禁本身**不需要** import `codexsdk`，`boundary_gate_test.go` 的白名单不变。
  `QuotaExhaustionCodes() []string` / `IsQuotaExhaustion(code)` 转发 SDK 的**耗尽族子枚举**
  （4 码；两组不交、并集 == `QuotaCodes()` 全集，由 SDK 侧分区用例钉住）。它同时驱动
  「429 归因」与「相对冷却下限 10m」两件事——一个枚举两处消费，宿主不得自建码集。
  `HTTPErrorCode(err) string` 是**首帧守卫路径的码回读口**：`errors.AsType[*codexsdk.HTTPError]`
  沿 `EnvelopeError.Unwrap` 链取 `HTTPError.Code`（无则空串）。`Code` 只在守卫路径非空——
  守卫把失败声明的码折算成等价状态后错误链上没有 `*sserelay.PayloadError`，这是网关
  唯一能回读该码的转发点；其余构造点（非 2xx / WS 升级失败 / 错误事件帧 / 合成失败终态）
  恒空 ⇒ 调用方按「无码」退回 BASE 规则档位冷却。
  `ok=false` = 空码 / 未知码 / 任何不在表内的输入；**表内码的大小写变体照常命中**
  （SDK 侧只做 `strings.ToLower` 归一，别把 `ok=false` 读成「大小写不同就不命中」——
  但也**只有**大小写变体命中：`RateLimitExceeded` 归一成 `ratelimitexceeded`，与表内
  `rate_limit_exceeded` 是两个键，照旧 `ok=false`）。
  `ok=false` 是**正常返回值**，
  调用方必须退回 BASE 口径（5xx + 保留换号），**不得**把 0 当成功状态、也不得把未知码
  猜成 4xx。这是本包存在的结构性理由：`internal/proxy` 的 `boundary_gate_test.go` 只
  允许本包 import `codexsdk`，proxy 要查码表只能经这里。

## BPS 文案表

- `BPSLocalRejectMessage` 是唯一文案映射：只输出固定句或 `invalid request body: <field>`，
  SDK 原文不出适配器。保留 `ErrModelNotAllowed`（`model not allowed: <id>`）、
  `ErrToolCatalogInvalid`（固定前缀 + `bpsErrorDetail`）与 `*ValidationError`。
- 不支持参数改为**默认丢弃**后，`ErrPreviousResponseUnsupported`/`ErrItemReferenceUnsupported`/
  `ErrBackgroundUnsupported`/`ErrUnsupportedTextFormat` 不再有生产者（bps-sdk legacy
  sentinel）；适配器不再为它们保留文案。`ErrUnsupportedInput` 仍可能来自 malformed
  输入（非对象 item/part、非 string/array content、保留 part 缺 text）。

## worker 统计键分区（`/ops/workers` 契约）

- `ConversationWorker.Stats()` 是 `handler.StatsProvider` 形态的**扁平数值快照**，
  json 键即前端 `ops.stats.<键>` 的 i18n key（缺 key 兜底显示原始字段名），也写在
  `openapi/openapi.yaml` 的 `WorkerStatus.stats` 注释里——三处必须同时更新。
- **三个语义前缀**（`cmd/server/ops_stats_wiring_test.go` 的前缀门机械钉住，新键必须
  落进其中之一）：
  - `conv_*` = SDK 会话簿计数（`BookStats`）+ `conv_local_rejects`（转换面本地拒绝，
    计数所有权在 proxy 的转发面，经 `ConversationWorkerConfig.LocalRejects` 注入）；
  - `shape_*` = 进程级整形计数（`ShapeStats`）；
  - `cap_*` = **端点能力边界拒绝**（spec `backlog-cleanup-2` §4 S2）：
    `cap_count_tokens_unsupported` 来自 `ConversationWorkerConfig.
    CountTokensUnsupported`（读口 `proxy.GeminiCountTokensUnsupported`），表示
    「请求正确、组里没有能承载该动作的模板」——既不是转换面拒绝（`conv_`），也不是
    上游故障（`error`）。
- 键集合由 `book_stats_contract_test.go` 的**集合相等**门钉死（`want` 表里每个键
  都要在，多一个少一个都红）；新增计数器必须同时改 `want` 表、openapi 注释与
  `web/src/locales/{en,zh}.ts`。

## 最近变更

- 2026-12（`upstream-failure-faces`）：
  - `upstream_status.go` 新增 `UpstreamStatusFrom(code, typ)`、`QuotaExhaustionCodes()`、
    `IsQuotaExhaustion()`（耗尽族 4 码，配额族 8 码）与 `HTTPErrorCode(err)`（首帧守卫
    路径的码回读口，取 `*codexsdk.HTTPError.Code`，只在守卫路径非空）；
    `UpstreamCodeStatus` 成为 `typ` 空载的薄包装。
  - `siwc_cred.go` 在 `buildSIWCAuth` 里给条目置 `firstFrameGuard = true`（**唯一置位
    点**：凭据类型在那里已经定了），`codex.go` 的 `clientOnEgress` 据此对 SDK 客户端
    调 `EnableFirstFrameGuard()`——平台面的「200 之后、内容帧之前」错误声明因此在
    `StreamBodyCall` 处折成 typed error（配额族 ⇒ 429）而不是先承诺 200 再在正文里报错。
    **只 HTTP 臂**：WS 臂不预读（惰性 1009 回退依赖 `done` 标志，且回退是整请求重发，
    无法 exactly-once 回放已交付帧）；探测 seam（`stream_body_once.go`）不装守卫。
  - `failure.go` 新增 `failureSourceOf(cause)`：`*AccountDisabledError` 且类别为
    `AccountTerminalIneligible` ⇒ `domain.FailureSourceIneligible`，其余 ⇒
    `domain.FailureSourceSDK`；CAS 与瞬时重试任务都用它（`failure_retry.go` 的
    `failureRetryTask` 冻结来源，重试车道不再把新来源拍回 `sdk`）。
  - `failure_retry.go` 的 `handleRetryOnce` 对空 `source` fail-closed（丢弃任务并
    Warn，不调 CAS、不落库、不重投，也不回退缺省 `sdk`）。
  - 门禁：`TestFailureRetryFreezesFailureSource` / `TestFailureSourceOf` /
    `TestFailureRetryWorkerRejectsEmptySource` / `TestQuotaExhaustionCodes` /
    `TestUpstreamStatusFrom`。
- 2026-12（`siwc-quota-error-semantics`）：新增 `QuotaCodes()`（转发 SDK 配额族枚举，
  排序副本；唯一消费者是 `internal/domain` 的双向一致门禁）；`upstream_status.go` 的
  契约注释与本节从「输入内容类码 ⇒ 400」改为「输入族 400 + 配额族 429」。
  `UpstreamCodeStatus` 签名与语义零变化（仍然只转发、不持有副本）。
- 2026-12（`codex-siwc-login` S2a）：新增 `siwc_cred.go`（SIWC domain→SDK 映射 +
  `buildSIWCAuth`）；`codexEntry.expiresAt` 从裸字段改为 `atomic.Pointer[time.Time]`
  槽，`rotateWriteback` 读槽（codex 面仍是构造期旧值，SIWC 面是最近一次轮转的真实
  到期时刻）；`StreamBodyOnce` 增加 credential-type 入参。
- 2026-12（`codex-siwc-login` S2b）：新增 `codex_siwc_login.go`（`NewCodexSIWCLogin` +
  `Start`/`AuthorizeURL`/`Complete` 三方法端口 + 错误映射：回调形状错→
  `domain.ErrSIWCCallbackInvalid`、缺 scope→`domain.ErrSIWCScopeMissing`、
  `*SIWCError` 只留 Op/StatusCode/RequestID）。门禁：
  `TestCodexSIWCLoginStartAndAuthorizeURL` / `TestCodexSIWCLoginCompleteCallbackShape` /
  `TestMapSIWCLoginError` / `TestSIWCCredentialFromSDKKeepsEveryField`。
- 2026-12（`codex-siwc-login` P6-F1）：`Prepared` 增 `credType` + `IgnoresConversationBook()`；
  `wsIdentity`/`httpIdentity` 收 `Prepared` 并在 SIWC 上跳过会话簿（平台面 `store=false`，
  SDK 会以 `ErrSIWCProfileUnsupported` 拒绝「平台面 + WithConversation」⇒ 非 `*DialError`
  ⇒ 5xx）。判据只在适配层：`internal/proxy` 的类型分支被 AST 门禁禁止。

## 不变量

- 不记录/不回显 token、payload、上游原文；SDK error 文本不进入结果。
- 生产 Codex 与 one-shot seam 分离：seam 不取 ClientTable、不装 fatal 回调、不轮转；
  两次调用之间没有共享账号状态（不缓存 fatal、不刷新）。
- 非 200 body 由 SDK 读尽并关闭；调用方 cap transport 负责对应上限。
- codex WS 面不喂任何客户端头（spec §12）；HTTP 面头策略仅在 `pkg/aiclient` 维护。
- Codex 出站不带 Go 自动加的 `Accept-Encoding: gzip`：只能用 `eg.Codex`，不得改回
  `eg.HTTP`（`TestCodexEgressTransportNoAutoGzip`）。
- 生成物不手改；日志只走 `pkg/logx`。

## 验证

```bash
go test ./internal/sdkbridge/ -count=1
go test ./internal/sdkbridge/ -run 'TestCodexSIWC|TestSIWCRotateWriteback' -count=1 -v
go test ./internal/sdkbridge/ -run TestSDKImportsOnlyInBridge -count=1
go test ./internal/sdkbridge/ -run TestStreamBodyOnce -count=1
go test ./internal/sdkbridge/ -run 'TestGenerateImageOnce|TestSearchOnce|TestOneShot' -count=1
go test ./internal/sdkbridge/ -run TestCodexEgressTransportNoAutoGzip -count=1
go test ./internal/sdkbridge/ -run 'TestUpstreamCodeStatus|TestUpstreamStatusFrom|TestQuotaExhaustionCodes' -count=1
go test ./internal/sdkbridge/ -run 'TestFailureRetryFreezesFailureSource|TestFailureSourceOf|TestFailureRetryWorker' -count=1
```
