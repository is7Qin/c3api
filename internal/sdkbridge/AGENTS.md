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
  - proxy 传入 `CallRequest`，由本层组装身份。HTTP 会话路径经 SDK 会话簿 `Prepare`，
    槽位路径由 `ThreadHandle.identity` 按 `Frame` 组装；WS 拨号
    `DialCall` 经 `wsIdentity` 传入 `WithConversation(book, req, frame)` 或 `WithFirstFrame(frame)`，
    `DialPrepared` 追加出口 `WithTransport`。只有网关 `relayWS` 定时发 Ping（30s，Pong 超时 10s）；
    原生 WS 每次 `Recv` 仍用 SDK 默认 300s 读空闲上限（客户端预算，不是服务端断开保证），Ping/Pong 不续期。
  - `clientOnEgress` 在构造时统一传 `WithWSGenerationDeadline()`，不覆盖读空闲上限。
    SDK 仅对 SIWC `StreamBody` 的 WS 臂生效：调用方 ctx 有截止时间且 `Done` 非 nil，首个
    `response.*` 为 `response.created` 且下一条数据是 `response.in_progress` 时，仅下一次
    取帧免读空闲上限，已排队的数据也会消耗这次机会。取消和原请求总期限不变；即使不是摘要
    请求，上游静默也可能占用连接直到该期限。HTTP（含回退）、聚合、预热和原生 WS 不变。
  - **会话簿的取舍在选号侧，不在本层**（spec `platform-session-sticky-slots` §2.4）：
    SIWC 打平台面（`store=false`，原生 WS 仅同连接临时续接），SDK 对「平台面 +
    WithConversation」是**显式拒绝**（`ErrSIWCProfileUnsupported`），且那个错误不是
    `*DialError` ⇒ 会被读成连接级失败 ⇒ 客户端 5xx。拦截点是
    `credential.SupportsConversationBook`（face == Codex 后端面）⇒ 调度层的
    `Selection.Conversation`，因此 SIWC 的 `CallRequest.Book` **恒为 nil**。
    适配层本身只判 `Book != nil`：`wsIdentity` 给 `WithConversation` 或
    `WithFirstFrame`、`httpIdentity` 在有 Book 时才 `Prepare`——**不再**读凭据类型
    （原 `Prepared.credType` + `IgnoresConversationBook()` 已删除：那是"身份装配点按
    凭据类型分支"的第二处判据，proxy 侧同款分支由 AST 门禁禁止）。判据唯一性由
    proxy 的负向用例钉住（`TestSIWCSelectedNeverBooks` / `TestSIWCWSSelectedNeverBooks`：
    siwc 选中 ⇒ `bookRequest` 为 false ⇒ `Book == nil` ⇒ 平台面照常拿到首帧）。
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
- **expiry 槽不许传 nil**：`RotationStore.WriteOAuthRotationCAS` 的 nil 语义是
  `ClearCodexOauthExpiresAt()`，而探测面把本地过期列当唯一过期判据 ⇒ 传 nil = 让账号
  立刻被判过期。槽只在"从未有过过期信息"时才为 nil；
  `storeRotatedExpiry`（零值 = 不覆盖）。
- **条目复用只在 `ClientTable.Entry` 的表锁内决定**。类型不同时不共享 Auth。
  `credSig`（RT / PAT / 上游账号 / `credentialDigest`）发布后只读；SIWC 单改登录子树
  或推进 K 仍复用，重登换 RT 才重建（`TestCodexSIWCEntryReuseFollowsCredSigOnly`）。
  普通 OAuth 在同实例、同账号与上游身份、同一正 K 内按租约的 `CredentialGeneration`
  比先后。代际或摘要为零即无序。命中也更新最高代际；一旦有序，旧租约或无序元数据的
  冲突材料不能顶掉它（包括换 RT），缺 RT 仍报错。真正更新的摘要要更换 Auth 和桶。
  没有有序来源时保持签名原语义。
  `credentialDigest` 是调度器随租借冻结的载荷摘要（`CredentialDigest`）。它的唯一
  职责是让**AT 换代**（哪怕 RT 逐字不变）也换条目——改前只看 RT，一旦上游不下发新
  RT，库里的新 AT 就会被旧 Auth 的 at 缓存永久盖住（生产 2026-12-17 的 403 长尾）。
  **零值 = 未知维度**（spec `credential-rotation-propagation` §D4），比较语义不在
  `credKey ==` 而在 `clients.go` 的两个判据：`credSigReusable`（条目非零 + 入参零 ⇒
  复用，保留权威摘要；条目零 + 入参非零 ⇒ 允许**一次**升级重建）与 `credSigDistinct`
  （任一侧为零 ⇒ 不判"不同"，来源门不得把零摘要判成更新）。成因：额度快照/健康探测/
  管理台这些**没有租借**的调用面摘要恒零，若当成"另一个签名"，同账号会在两个面之间
  反复重建条目，且旧条目上的轮转回写会被 `isCurrent` 静默丢弃（DB 停在旧 AT 上）。
  普通 OAuth 刷新无 `expires_in`，持久化的旧到期时刻仍保留。若该时刻已过期，重建时
  只有同一正 K 下非空 AT 相对初始值变化、到期时刻不变，并且有本地成功提交的同一 AT/RT
  或有序快照前进且摘要变化，才能把新 AT 预置进 SDK。冷启动和无证据的过期材料照常刷新。
  同 K 命中不比 AT/到期时刻，不做散列，`Prepare` 保持 **0 B/op、0 allocs/op**。
  门禁：`TestOAuthReadback` / `TestOAuthExpiryEvidence` / `TestOAuthLeaseOrder`、
  `TestATOnlyRotationRebuildsCodexEntry`（换条目 + 换 client 桶）、
  `TestATOnlyRotationWithoutDigestKeepsEntry`、`TestIdentityMatrixATRotationReusesEntry`
  （同为零摘要 ⇒ 复用）、`TestZeroDigestSurfaceReusesDataPlaneEntry`（两向：复用 /
  一次升级后稳定）、`TestRotationWritebackSurvivesZeroDigestSurface`（零摘要面调用后
  旧条目轮转仍落库）、`TestZeroDigestSurfaceDoesNotShieldConfigFailure`（**双向**：
  零摘要条目不放行数据面真失败 / 数据面条目不放行零摘要面构造失败——只钉单向时
  `credSigDistinct` 的单边实现仍全绿）、`TestCredentialDigestChangesOnATOnlyRotation`
  （调度器侧）。
- **兼容复用时单调抬升 K 与 E**：`codexEntry.srcRev`（来源身份代际 K）与
  `codexEntry.failureEpoch`（判决代际 E）均为 `atomic.Int64`。
  - 普通 OAuth 推进 K（含 0→已知）还要核对当前 AT、RT 与到期时刻。匹配时只认
    新 K 自己的静态代际；不匹配则重建，旧 Auth 不能按新 K 回写。更低的 K 不推进任何
    水位，冲突时只构造分离句柄，不替换表项或摘桶（`TestOAuthRevisionRejectsChangedMaterial`、
    `TestOAuthPromotionKeepsCASButResetsOrder`）；
  - 只有 E 前进 = `/recover`（凭据内容不变 ⇒ 条目复用），**必须**让条目看见新判决环境，
    否则 Auth 回调级判决永远带着 recover 之前的 E 撞 `FailAccountCAS` 的 E guard，
    该失效的账号永远失效不了（fail-closed 方向的漏判）。
  **请求级证据仍用冻结值**：`Prepared.srcRev` / `Prepared.failureEpoch` 在准备时定格，
  `errors.As` 补报与构造失败走它们；只有**凭据自身**的证据（Auth 判死回调、轮转回写）
  读条目当前值（`atomic.Load`）。两条方向相反的读法各有回归钉，都在门禁
  `TestClientTableRaisesFailureEpochOnReuse` 里：
  - `auth_callback_reads_current_entry_epoch`——条目当前值（Auth 回调读复用抬升后的 E）；
  - `request_level_evidence_stays_frozen`——**刷新派生** fatal 的请求级冻结值（条目 E 被
    抬到 2 之后，请求句柄的 fatal 仍上报 1）；该形状只能直接调翻译层观测，因为 SDK 在
    交回 fatal 前已触发 Auth 回调并独占 CAS（R3）；
  - `real_dial_reports_frozen_epoch`——**升级响应**判死（402 +
    `deactivated_workspace`，走 `dialUpgradeError → upstreamTerminalVerdict`）**不**触发
    Auth 回调 ⇒ 冻结 E 在真实 `DialPrepared` 上可观测（恰一次上报 `SourceFailureEpoch=1`）。
  三条入口的覆盖由源码门 `TestCodexPreparedRequestLevelEpochStaysFrozen` 负责：
  `ResponsesPrepared`/`streamBodyPrepared`/`translateDialError` 的 `translateError` 第 3
  实参必须是 `p.failureEpoch`；`StreamBodyCall` 经 `StreamBodyPrepared`，`StreamBodyCallOnce`
  和 `StreamBodyCallOrdered` 直接转发到 `streamBodyPrepared`。这些入口都只转发冻结句柄，
  出现任何 `*.failureEpoch.Load(...)` 即红。
- **轮转回写（`rotation.go`）：CAS(K + 旧 AT) → 本地标记 → 组级广播 → 其他实例组重载**
  （spec `credential-rotation-propagation` §N1/§N3/§N4）：
  - `RotationStore.WriteOAuthRotationCAS(ctx, domain.RotationWrite)`：谓词
    `account_id AND identity_revision = K AND COALESCE(codex_oauth_token,'') = 旧 AT`。
    CAS **用旧 AT、不用旧 RT**（同一 RT 下 AT 也会换代）；命中
    0 行 ⇒ 仓储侧**窄读**（`AccountExtRepo.readRotationState`：**只取
    `identity_revision`**——AT/RT 在分类上没有读者，取来只会变成第二个真相来源；
    **不 JOIN templates**，§D6）区分 `ErrStaleIdentityRevision`（管理面推进了 K）与
    `storeerr.ErrStaleCredential`（同身份下别的实例已轮转）。窄读是硬
    要求：`GetOwnedAccountCredential` 依赖模板行，模板缺失时会把"陈旧轮转"升级成
    SDK 侧的 panic/重试/判死。**语句字面量必须留在 `readRotationState` 函数体内**
    （外提成包级 const ⇒ `repository` 的 `pg_scope_fence_test` 扫不到谓词，删谓词也
    不红）：站点 `ext_codex_repo.readRotationState/sql` 已登记，行为行经导出面
    `WriteOAuthRotationCAS` 驱动（越域/不存在 ⇒ `ErrNotFound`，**不是**任何一枚
    陈旧哨兵）。两枚都是**陈旧事件**：不 panic、不判死、不广播，只做
    本地失效采纳（reason `rotation_superseded_identity` /
    `rotation_superseded_credential`）。
  - 成功后先原子发布提交时的 K 与 AT/RT（`rotation`，未提交为 nil，取构造时材料）。
    匹配抬升 K 后，回写 CAS 仍用最近提交的 AT，但旧提交不能作为新 K 的刷新证据。
    `Codex` 只持有一份 `RotationDeps`。先经 `InvalidateSnapshot` 标记本地账号（生产接
    `Debouncer.Rotation`，不在 SDK 单飞内等组重载），再以 `publishAccountGroups` 尽力通知
    其它实例。回写 2s，**写后新建** 1s 供组查询与发布共享，都是协作式预算，不承诺
    墙钟时长（`TestRotateWritebackSlowWriteStillBroadcasts`）。组端口缺席、空组或查询
    失败都不影响本地标记；查询错误在本层 Warn，发布错误由 `notify.Publisher` 内部 Warn。
    接收端沿用 `Change{Groups}` → `Accounts(gids,false)` → `Debouncer`，与本地轮转账号
    合并为一次 `InvalidateTargets`。失效链复用同一组发布函数，但主链沿原 ctx 查询、
    仅发布脱离取消，重试则查询与发布都脱离取消。
  - **刷新终态每条目一次裁决**（`decideCredentialVerdict`，在 `reported` CAS **之前**）：
    只对 `*codexsdk.RefreshOAuthError` / `*codexsdk.AuthPermanentlyRevokedError` 生效；
    `rotationVerdict` 0/1/2/3 原子单飞，DB 的 (K, AT, RT) 任一异于本地 ⇒ 置 2 + evict
    + 本地失效（reason `credential_superseded`，**不判死、不消耗 `reported`**）；三值
    全同 ⇒ 置 3 走现有判死链；读失败/缺失 ⇒ 置 3 + reason `credential_verdict_unavailable`
    （fail-closed）。`ReadPersistedCredential == nil` ⇒ 不触碰裁决位（旧行为）。
    并发约束：state=1 的 owner 用 `defer` 兜底推进到 2/3，**不得**留下永久 1（那会让
    该条目此后所有 fatal 被静默丢弃 = fail-open）。SDK 回调、错误补报和 `FatalPrepared`
    共用 `reportCredentialEvent`：只有上报胜者或采纳换代的裁决者能摘除来源条目。
    败者直接返回，不能在裁决者读库期间抢先摘除，导致唯一一次上报被 `isCurrent` 拒绝。
- **失效链的两个可选当面**（`failure.go` / `warngate.go`）：
  - `FailureDeps.Invalidator AccountInvalidator`：K 陈旧或 `FailAccountCAS` 命中 0 行时
    **先失效调度快照再上抛** `ErrStaleFailureRevision`，让下一轮选号读到库里的真值；
    **不重试当前判决、不写库**。这里仍接同步的 `sched.InvalidateAccount`，不能换成
    轮转的异步标记。nil = 旧行为。
  - `WarnGate`（`warngate.go`，唯一实现）：日志面限频门，按 `(accountID, reason)` 每窗口
    一条；`NewWarnGate(interval, now)`（now nil ⇒ `time.Now`）、`Allow`、`Reset`
    （测试复位，不用 sleep）。**实例字段、无包级可变全局**；**nil 接收者 ⇒ `Allow` 恒
    true**（空门 = 不节流，未装配的失效链不会 panic）。装配点（`cmd/server/wiring_codex.go`）
    构造**一个**实例，同时注入 `FailureDeps.WarnGate` 与 `NewCodex(..., Options{WarnGate})`；
    `NewCodex` 在未注入时自建 `NewWarnGate(credentialWarnInterval, nil)`，既有调用点
    行为不变。判死观测（`platform_generic_400`）与丢弃留痕（`dropped_*`）共用这门，
    **reason 进键**所以互不抑制。
- **判决丢弃点的日志契约**（B3，每个丢弃落点一条 Warn，文案固定 `credential failure dropped`）：
  字段集固定 `account_id` / `source_identity_revision` / `source_failure_epoch` / `reason`
  ——K 与 E 都要打（它们合起来才是这条判决的身份），不打上游原文/凭据文本。reason 取值
  与落点：

  | reason | 落点 | 含义 |
  |---|---|---|
  | `dropped_already_failed` | `failure.go` | 账号已失效（性能短路，失效是终态） |
  | `dropped_not_responses_provider` | `failure.go` | 凭据类型不是 responses provider（无账号级动作可用） |
  | `dropped_duplicate` | `codex.go` `reportCredentialEvent` | 同一条目的同一 fatal 已上报（CAS 去重败者） |
  | `dropped_entry_superseded` | `codex.go` `reportCredentialEvent` | 来源条目已不是当前条目（`isCurrent` 门） |
  | `dropped_entry_superseded` | `codex.go` `FatalPrepared` | 判死帧来自旧条目（`isCurrent` 门） |
  | `dropped_entry_superseded` | `codex.go` `reportConfigFailure` | 表里已有更新的身份/另一份构造成功凭据（`supersededBy`） |
  | `dropped_stale_retry` | `failure_retry.go` | 重试车道的冻结 K 与库里当前 K 不等 |
  | `rotation_superseded_identity` | `rotation.go` `rotateWriteback` | 回写被**身份**围栏拒（`storeerr.ErrStaleIdentityRevision`：K 已被管理面推进）——陈旧事件，采纳 DB 真值 |
  | `rotation_superseded_credential` | `rotation.go` `rotateWriteback` | 回写被**凭据**围栏拒（`storeerr.ErrStaleCredential`：同身份下别的实例已轮转出新的 AT）——同上 |
  | `credential_superseded` | `rotation.go` `decideCredentialVerdict` | 刷新终态裁决发现 DB 凭据已换代 ⇒ 采纳 DB、不判死（不消耗 `reported`） |
  | `credential_verdict_unavailable` | `rotation.go` `decideCredentialVerdict` | 裁决读不到 DB 凭据 ⇒ fail-closed 走判死链 |

  统一实现是 `warnCredentialFailureDropped`（限频 + 字段 + 文案唯一），
  **不改变控制流/返回值**；日志走 `logger.Warn(...)`（`logx` nil 接收者本就静默），
  **不得**新增任何小写 log 判空守卫（`cmd/server` 的 `TestLogGuardManifest` 会打红）。
  门禁：`TestCredentialFailureDroppedWarns`（逐落点/逐 reason 驱动子用例 + 限频与 reason
  键隔离；新增丢弃落点必须补子用例）。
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
- **Codex Responses 输入拒绝**：REST 读到完整候选帧后才调 `ResponsesStreamRejection(resp, event, data)`，SDK 认实际来源（含惰性回退）。`ResponsesCallRejection(resp, err)` 只接本次调用直接返回的信封（`resp=nil`）或 SDK 管理的 WS 读错（含实际回退 POST）；普通 HTTP 读错、旧错误链和公开正文不证明来源。`ResponsesRejection` / `InputCorrection` 是 SDK 值别名。聚合、守卫、已消费事件和精确命名的 POST 拒绝只投影固定码、状态和安全文案；有无修正能力不改变脱敏，普通 POST 及升级仍保留原语义。HTTP（含 426 和惰性 1009 回退）此前已有数据（含暂存和映射丢弃）即否决修正；仅读后 `ManagedWSBody(resp.Body)` 确认实际为受管 WS 时，才由 SDK 判定此前消息是否允许修正。下游已提交一律否决修正，能力本身不是重发许可。原生 WS 仍只调 `ResponsesInputRejection(event, data)` 按码分类；普通 WS 读错用 `MarkWSReadError`，转换错误沿用 `ResponsesWSAttempt` 区分 HTTP 回退。
- **上游错误码 → HTTP 等价状态**（`upstream_status.go`，spec
  `inband-input-error-kind` + `siwc-quota-error-semantics` + `upstream-failure-faces`）：
  `UpstreamStatusFrom(code, typ string) (int, bool)` 是「上游错误载荷 → HTTP 等价状态」的
  **唯一归因入口**：先查 `code`，未命中时 `typ` **只查耗尽族**（`usage_limit_reached` 的
  实证承载就是 `error.type`，`error.code` 为空；把 `typ` 扩成全码表会把 `rate_limit_error`
  之类静默升格成 429）。仅查码用 `UpstreamStatusFrom(code, "")`。
  本包（以及 proxy）**禁止**持有任何码集副本、禁止自己写 status↔
  档位的第二套映射——码表只有 SDK 里的一份，现在是**两族**
  （`upstreamInputStatusCodes`：13 个输入内容类码（含订阅能力拒绝和 6 个音频输入码）⇒ 400；
  `upstreamQuotaStatusCodes`：**8** 个配额/限流族码 ⇒ 429，内含**耗尽族 4 码**），网关只
  消费结论。
  `QuotaCodes() []string` 是同一张表配额族的**只读枚举转发**（排序副本）。
  `internal/domain` 的 `TestUsageFaceCodeParity` 双向一致门禁靠它遍历 SDK 侧，因此
  门禁本身**不需要** import `codexsdk`，`boundary_gate_test.go` 的白名单不变。
  `QuotaRejection` 与输入拒绝分开：只由 SDK 确认本次调用、受管读或明确失败事件的耗尽原因与等待提示。
  `InspectResponsesFailure` 不检查普通内容帧。`HTTPError.Code` 仍为首帧守卫的来源标记，
  不从错误链上单独取码推断耗尽。`ResponsesCallEvent` 仅在 Responses 调用失败时接受直接的
  `*EnvelopeError → *codexsdk.HTTPError`，通过 SDK `ResponsesEventPayload()` 借用守卫/WS
  的事件原文或聚合器选定的裸错误对象；普通 HTTP 非 2xx、升级拒绝及嵌套历史错误均不算。
  读体期只认 `MarkWSReadError` 的当次直接标记，`ResponsesReadPayload` 区分事件与惰性 HTTP 回退。
  `ok=false` = `code` 未命中且 `typ` 也未命中耗尽族；**表内码的大小写变体照常命中**
  （SDK 侧只做 `strings.ToLower` 归一，别把 `ok=false` 读成「大小写不同就不命中」——
  但也**只有**大小写变体命中：`RateLimitExceeded` 归一成 `ratelimitexceeded`，与表内
  `rate_limit_exceeded` 是两个键，照旧 `ok=false`）。
  `ok=false` 由调用方兜底：流内载荷归因中 SSE 按 5xx 处理，原生 WS 可先用顶层
  `status`（400..599）。不得把 0 当成功状态或从未知码猜测 4xx。生产代码仅本包
  可 import `codexsdk`（`internal/sdkbridge/boundary_gate_test.go`）。

## Codex Responses 重放与拒绝来源

- `ResponsesRetryAdvice` 只读本跳 SDK 建议。真实业务帧进入底层 Write 后报错，或写后在读流、
  渲染或聚合时失败且没有明确业务拒绝，SDK 用 `ReplayForbidden` 否决重放。写前失败与 SDK
  自动预热不能据此否决；零值也不是 `ReplayUnsent`。`backpressureError` 用 `Is` 匹配领域
  哨兵，保留单条 `Unwrap` 链到 SDK 原因；背压本身不证明已写。重试决策仍归 proxy。
- `ResponsesReadAdvice` 不能授予重放。只有 `ResponsesWSBody` 确认本次读体是 WS 且未回退 HTTP，
  宿主读失败（网关预算中断或中继行超限）才补否决。`MarkWSReadError` 区分 WS 事件与惰性 HTTP
  拒绝。非流式转换在聚合成功、输出失败时用 `ConvertedWSResponse` 核实来源：复用本跳
  `ResponsesWSAttempt`，实际 POST（含回退）不算 WS；不按模板或线程的回退状态猜测。
- `IsWSReadRejection` 只接受当次已消费的直接 SDK 拒绝（包括惰性 POST 开启失败）。回退 POST 200
  的 `fallbackResponseBody` 给外部读者返回的裸判死或旧隔离标记各加一层。`ResponsesExternalRead`
  只在即时回退体或 SDK `ResponsesBusinessStream` 确认已开流的惰性回退上去掉本跳这一层；普通
  HTTP 读错上的旧标记原样保留，不能透过旧包装取内层状态。
  `IsAttemptAccountFatal` 是账号重试分类与外来读错否决共享的判据，绝不授予判死回调、耗尽或更正能力。
- 原生 WS 的 `translateDialError` 为 `DialError` 保留状态和错误链，`EnvelopeError.Body` 为空，
  不把诊断当拒绝体。REST 的真实 HTTP 拒绝与 `ConvertedWSFrame` 识别的事件仍按各自协议处理；
  账号级终止走失效链，不向网关合成的错误通知提供原文或输入码。

## SIWC 独立资格复核

- `SIWCEligibilityWorker`（`siwc-eligibility`）只接收冻结票据，不接收客户请求或身份。每实例最多 4 个在途、滚动一分钟最多 64 次、每账号一分钟一次且在途不重入，不排队。服务取消或 Close 后拒收，Close 在调用方期限内等在途退出。`eligibility_admitted` / `eligibility_suppressed` / `eligibility_inflight` / `eligibility_stale` / `eligibility_confirmed` / `eligibility_unconfirmed` 是本 worker 的独立数值键，不计入会话簿。
- 两次核对共用 8s：`MatchesAccount` 验库中账号与出口，单行读取静态 AT + K/E，再由调度器复核当前视图；只走原出口 `NoCompression().Transport`。一次性 `SIWCToken` + 新身份发固定 HTTP POST，不复用或刷新生产 Auth，不装首帧守卫；200 直接关体。WS 1011 本身不是判死证据。
- 只有实际 403、完整且无歧义的 ≤64 KiB 拒绝体、SDK **直接**返回且原体相同的 `AccountTerminalIneligible`，复查 AT 未变且任务仍有效，才用原 K/E 和去掉 Raw/Detail 的错误交 `HandleFailure`（独立 5s，复核副本的组发布另限 1s）。确认不表示已落库；WARN 只记固定结果、账号、状态与异常标志，不输出 panic 值、凭据、正文或原始错误。回归：`go test -race -count=1 -run '^TestSIWCReview' ./internal/sdkbridge`。

## Codex Responses 403 诊断

- 进程 WARN `codex responses 403 evidence`：用网关生成的 `request_id` 关联原错误行；
  每个 `instance_src` 内按 `(account_id, entrypoint, stage)` 每分钟最多一条。
  无记录不等于成功，不能用采样数统计请求。只看 SDK 调用返回的错误：REST 流式开启、
  非流式（均含协议转换）和 WS 拨号；不观察后续读流、调用返回时已取消的请求、本地拒绝或账号判死。
  REST 在尝试耗时采样、分类与失败明细投递点之后才观测；WS 在拨号失败时冻结资格，
  等终态错误帧和关闭处理完成后才观测。均不改变处置。
- `entrypoint` = `rest_stream|rest_nonstream|ws_dial`。`selected_transport` 是调用选项
  （REST 直连与协议转换均取本跳模板，入站 WS 拨号固定 `ws`），不是实际链路。
  `stage=ws_upgrade` 仅当错误链有 403 DialError；`dial_refreshed=yes|no` 仅指 SDK
  重试标志，不代表刷新成功。`sdk_http_error` 可来自 HTTP（含 SDK 回退），也可能是
  升级后 SDK 在预热或非流式调用中翻译的错误帧，不能推断物理传输，刷新标志 `unknown`。
- `source_identity_revision` / `source_failure_epoch` 冻结在请求的 Prepared；
  `entry_current` 是观测时来源条目指针是否仍在表中，`entry_rotation_committed` 是该条目
  是否已有本地轮转提交，都不能证明上游收到哪个令牌。`snapshot_row_xid` 是所选快照
  ext 行的 PostgreSQL xmin（0 未知；复用旧叶时仍是旧叶的值）。只在同库、同账号、短时间内
  比较相等性：XID 可回绕，同一事务多次写可共用，非凭据编辑也能改变它。不同不证明令牌不同，
  相同也不证明 SDK 鉴权或连接新鲜。即使两个实例的 `dial_vs_snapshot` 都是 `same`，
  相等的非零 xmin 也只能佐证，不能单独证明跨实例 AT 相同。禁止用 xmin 排序或推定轮转时刻。
- 只有未重定向的普通 OAuth WS 握手（含协议转换）返回 403 时，才能提供七个 `dial_*` 新字段的实际值。
  其它场景均为 `unknown`。SDK 以最后一次物理握手为准（包括 401 后重拨），能核实的边界止于 Go 请求。
  `dial_vs_sdk` 比较握手 AT 与拒绝时的 SDK 缓存。`dial_vs_snapshot` 比较原租约冻结的 AT，
  旧租约可能正由更新的条目服务。`dial_vs_local_commit` 比较来源条目在桥接层比对时已发布的
  同 K 本地提交，空槽不回退到初始 AT。三项只比较 AT 字节，取 `same|different|unknown`。
  缓存与签发值不符或比对前已重新发布时，后两项未知。`different` 本身不能判断令牌过期。
  CAS 可能在升级被拒后、比对前才发布。比对在租约释放前完成，只传递 SDK 枚举；限频与 WARN
  仍在收尾后执行，`entry_current` 和 `entry_rotation_committed` 可反映更晚的状态。
- `dial_auth_hint` 与 `dial_error_hint` 由 SDK 对响应头做有限分类。`absent` 表示缺少该头，
  `unknown` 表示无法判断。`dial_challenge` 仅记录挑战标记，`neither` 不能排除中间层。
  `dial_length` 为 `zero|positive|unknown`，声明长度未知或与保留字节数不符时为 `unknown`。
  空体和缺失标记都不能解释拒绝原因，任何提示均不参与重试、判死或计费。
- `body_shape` = `empty|json|html|other|oversize`，只看 SDK 提供的字节（空白也算空，
  不证明线上无体）；超过 8192 字节不解析，JSON 深度上限 32。`declared_family` =
  `credential|endpoint|capacity|not_included|request|server|unknown`，仅按已知 JSON 字符串
  `error.code`（缺失或空串才回退 `code`）及 `error.type` 判定，不从 403 猜原因。
  此 WARN 不写报文、头、错误原文、凭据、摘要或进程内凭据代际。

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
- **四个语义前缀**（`cmd/server/ops_stats_wiring_test.go` 的前缀门机械钉住，新键必须
  落进其中之一）：
  - `conv_*` = SDK 会话簿计数（`BookStats`）+ `conv_local_rejects`（转换面本地拒绝，
    计数所有权在 proxy 的转发面，经 `ConversationWorkerConfig.LocalRejects` 注入）；
  - `shape_*` = SDK 进程级整形计数（`ShapeStats`）。`shape_siwc_tool_drops`、
    `shape_siwc_harness_conversions` 分别记录工具过滤、输入转换；`shape_siwc_choice_rejects`、
    `shape_siwc_search_rejects` 分别记录工具选择、工具发现历史拒绝。`shape_siwc_agent_history_losses`
    记录智能体消息被剔除或只留标记，`shape_siwc_shell_history_losses` 记录旧 shell 历史被剔除。
    两种损失只在整形成功时各计至多一次，可同时发生；标记也算转换，单纯删除不算转换。
    六键逐项读同一份 SDK 快照，零值也返回，不等于请求、派发、计费次数或 `conv_local_rejects`；
  - `ws_fallback_*` = SDK 进程级 WS → HTTP 决策（`WSFallbackStatsSnapshot`，零值也返回）。
    每次选用 WS 的 `StreamBody` / `Responses` 调用至多计一次：`local_oversize` 写前
    本地判定超限，`peer_1009` 本条消息首个文本帧前对端以 1009 关闭，`upgrade_426`
    本次握手返回 426，`cooldown_bypass` 命中 426 冷却而跳过握手。不是 HTTP 实发或
    成功次数；网关只读快照，不按回调或 HTTP 重发另计；
  - `cap_*` = **端点能力边界拒绝**（spec `backlog-cleanup-2` §4 S2）：
    `cap_count_tokens_unsupported` 来自 `ConversationWorkerConfig.
    CountTokensUnsupported`（读口 `proxy.GeminiCountTokensUnsupported`），表示
    「请求正确、组里没有能承载该动作的模板」——既不是转换面拒绝（`conv_`），也不是
    上游故障（`error`）。
- 键集合由 `book_stats_contract_test.go` 的 SDK 反射与固定键表双向核对；新增计数器必须同步
  固定键表、组合根接线测试、OpenAPI 注释、`web/src/locales/{en,zh}.ts` 与 `locales.test.ts`
  的 `DYNAMIC_SENTINELS`。`TestConversationWorkerSIWCShapeDeltas` 经真实整形调用核对增量。

## 最近变更

- 2026-12（`credential-rotation-propagation`）：
  - **轮转传播**：`rotateWriteback` 成功后走既有 `Change{Groups}` 广播（新增
    `RotationDeps.GroupSource` / `Publisher`，任一 nil ⇒ 不广播），其他实例由
    `cmd/server` 的现成 dispatcher 链收敛。`group_repo.go` 的探针注释同步改真：
    SDK 轮转**不**推进 C/K，探针看不见轮转；本机靠异步标记，跨实例走 NOTIFY。
  - **回写 CAS 加旧 AT 维**（`WriteOAuthRotationCAS` + `domain.RotationWrite`）与
    新哨兵 `storeerr.ErrStaleCredential`；**轮转写面只有一个入口**——收口时删除了不带
    旧 AT 谓词的历史变体与 `Repository`/`service.AccountExtStore` 门面转发（行为未变，
    契约面只是少了一条更宽的路）。
  - **AT 换代入重建签名**：`credKey.credentialDigest` ← `domain.AccountCredential.CredentialDigest`
    （调度器 `selection.payloadDigest` 随租借冻结）。
  - **刷新终态陈旧凭据采纳**：每条目一次 DB 裁决（见上方不变量）；新增丢弃 reason
    `credential_superseded` / `credential_verdict_unavailable` 与回写陈旧 reason
    `rotation_superseded_identity` / `rotation_superseded_credential`（仍复用
    `warnCredentialFailureDropped`，未新增 Warn 实现）。
  - 门禁：`TestRotateWritebackPublishesGroups` / `TestRotateWritebackStaleAdopts` /
    `TestFatalVerdict*` / `TestATOnlyRotation*` / `TestTwoCodexInstancesConvergeAfterRotation`。
- 2026-12（原生 SIWC WS，SDK `219a51ca8d17`）：仅原生 WS 保留本连接最新可用响应的
  `previous_response_id` 与已提交的配置覆盖；HTTP 与 HTTP→WS 仍过滤，SIWC 不入会话簿。
  同连接后续 create 只沿用首帧的客户端模型与映射，`response.interrupt` 由 SDK 校验。
  `CodexLocalReject` 只将两种 SDK 本地拒绝转成固定码与文案（`previous_response_not_found`
  / `unsupported_request`），均仍满足 `IsInvalidBody`，其它错误不按文本推断。
- 2026-12（SIWC 历史兼容）：SDK 将合法明文任务与可配对旧 shell 历史转作 user 数据，处理
  namespace 子工具的 `defer_loading`。密文任务仅留 `content_unavailable` 标记，畸形消息和
  无法表示的旧 shell 历史剔除；标记不能还原任务，仍可能调用工具或计费。非法工具发现历史和
  无法保真的显式工具约束仍本地拒绝；未重发工具定义时不删支持的选择。优先于下述历史版本的
  工具选择与 namespace 说明。
- 2026-12（`siwc-platform-normalization` 的 c3api 重钉片，SDK pin → `fcb18446`）：
  - **平台体归一化全家桶落在 SDK**：`platformBody` 按冻结顺序做 N1 字符串 `input`
    包装（用原 token 拼接，不解码重编码；空串同样包装）、N2 剥 item 顶层 `id`
    （保留集 `item_reference`/`reasoning`/`compaction`/`compaction_summary`/
    `web_search_call`）、N3 删 `metadata`、N4 `reasoning_effort` →
    `reasoning.effort`（canonical 优先，`null` 视为已存在）、N7 平台面
    `ultra` → `xhigh`（codex 面保持 `ultra`）、N5 工具成员白名单
    （`function`/`custom`/`namespace` 各一份；**仅当存在越界成员时**按成员重建，
    元素内空白/键序/重复键一律不动 ⇒ 幂等）、N6 带任意非 `type` 成员的
    `web_search` **整工具删除**、对象形 `{"type":"web_search"}` 的 `tool_choice`
    按**最终工具集合真值**清理（`tools[]` + `additional_tools[].tools[]` 里都没有
    web_search 工具 ⇒ 删键；裸 `{"type":"web_search"}` 工具在 ⇒ 保留）。
    `namespace.tools[]` **不递归**（残余，登记在 spec R3）；`max_output_tokens < 16`
    按用户裁决不处理。
  - c3api 侧仍然**无生产代码改动**（判据唯一在 SDK，适配层不得复制）：
    `TestSIWCPlatformBodyToolChoiceWhitelist` 的 `web_search_kept` 拆成
    `web_search_kept_with_bare_tool`（payload 带 `[{"type":"web_search"}]` ⇒ 保留）
    与 `web_search_dropped_without_tool`（不带 `tools` ⇒ 删键），真值表 14 → 15 格，
    注释改「最终工具集合真值」口径；`TestSIWCPlatformBodyFiltersUnsupportedItemsAndTools`
    **无需改动**（它的保留集里就是裸 `web_search`，`tool_choice` 指向闭集外类型）。
  - `go.mod` 只动 SDK 一行、`go.sum` 只增两行、无 `replace`。
- 2026-12（`upstream-error-attribution` 切片 B 修复，spec r10）：
  - **F1a 真实 Dial 面**：`clients_failure_epoch_test.go` 新增子用例
    `real_dial_reports_frozen_epoch`——httptest 上游对 `/backend-api/codex/responses`
    的 WS 升级回 402 + `deactivated_workspace`（`dialUpgradeError →
    upstreamTerminalVerdict`，**不**触发 Auth 回调）；`Prepare` 冻结 E=1 → 同签名复用
    把条目 E 抬到 2 → `DialPrepared` 判死恰一次上报 `SourceFailureEpoch=1`。同时把
    `request_level_evidence_stays_frozen` 里的理由改成事实版本：**刷新派生** fatal 才走
    Auth 回调独占 CAS（冻结 E 不可观测），升级响应判死不在此列。
  - **F1b 源码门**：`codex_prepared_gate_test.go` 新增
    `TestCodexPreparedRequestLevelEpochStaysFrozen`——AST 解析 `codex.go`，钉住
    `ResponsesPrepared`/`StreamBodyPrepared`/`translateDialError` 三处 `translateError`
    的第 3 实参是 `p.failureEpoch`，且三个函数体内不得出现 `*.failureEpoch.Load(...)`。
  - **F2 装配相邻性**：`cmd/server` 的 `TestCodexFailureChainWiring` 增加
    `Publisher` 序号断言（`pubIdx == latchIdx+1`）。相邻性只能由本字面量序号断言负责
    ——`internal/proxy` 的整包子串门会被 `wiring_billing.go` 的 BPS handler 满足，
    对调 `Latch`/`Publisher` 时它仍绿。
  - 变异自测：`codex.go:1273` 回读 `e.failureEpoch.Load()` ⇒ V11 ③④ 红；
    `codex.go:440` 或 `:485` 回读 `p.entry.failureEpoch.Load()` ⇒ 源码门红（两处各自
    单独验过）；`wiring_codex.go` 对调 `Latch`/`Publisher` ⇒ 相邻性断言红、proxy 子串门绿。
- 2026-12（`upstream-error-attribution` 切片 B，spec r8）：
  - **陈旧围栏 → 失效快照（B1）**：`FailureDeps` 新增可选 `Invalidator AccountInvalidator`
    （`InvalidateAccount(int64)`）。`HandleFailure` 的两条拒绝路径——来源 K 与库里当前 K
    不等、`FailAccountCAS` 命中 0 行（E 被 `/recover` 推进）——在返回
    `ErrStaleFailureRevision` **之前**调用它（nil-safe），让调度快照与请求级 E 收敛。
    **不重试当前判决、不写库、不摘内存**（判决本身没变，只是已不属于当前代际）。
    新字段在 `cmd/server` 的 `FailureDeps` 字面量里放在 `Latch` **之前**：装配门
    `internal/proxy` 的 `TestProductionWiresFailureFenceDeps` 钉的是
    `, Latch: latchStore, Publisher: schedGroupPub{pub}, }` 这段相邻序列。
  - **条目复用单调抬 E（B2，用户裁决）**：`codexEntry.failureEpoch` 改 `atomic.Int64`；
    `ClientTable.Entry` 同签名复用时在抬 `srcRev` 之旁按 `>` 抬 E；Auth 回调（`codex.go`
    的两条 `WithOnAuthFatal`/`WithPATOnAuthFatal`、`siwc_cred.go` 的一条）读
    `e.failureEpoch.Load()`——**条目当前**值，`reportCredentialEvent` 形参仍是 `int64`，
    请求级传 `Prepared.failureEpoch` 冻结值。`siwc_cred_test.go` 的条目字面量因此改为
    原子初始化（`newSIWCEntry`）。
  - **WarnGate + 丢弃留痕（B3）**：新增 `warngate.go`（`WarnGate` + drop reason 常量
    + 唯一 Warn 实现 `warnCredentialFailureDropped`）；`Codex` 删除内部的
    `warnGate sync.Map` 与 `warnNow`，改由 `Options.WarnGate` 接收**同一实例**
    （nil ⇒ 自建 `NewWarnGate(credentialWarnInterval, nil)`），
    `credentialWarnAllowed` 退役（改走 `WarnGate.Allow`，reason `platform_generic_400`）。
    各丢弃落点见「职责 / 入口」的 reason 表。
  - **装配（B4）**：`cmd/server/wiring_codex.go` 构造一次 `warnGate :=
    sdkbridge.NewWarnGate(time.Minute, nil)`，`Invalidator: sched` + `WarnGate: warnGate`
    进 `FailureDeps`，同一 `warnGate` 进 `NewCodex(..., Options{WarnGate: warnGate})`。
  - 门禁：`TestHandleFailureStaleRevisionInvalidatesSnapshot`（V9）/
    `TestHandleFailureStaleFailureEpochInvalidatesSnapshot`（V10）/
    `TestClientTableRaisesFailureEpochOnReuse`（V11，三个子用例）/
    `TestCredentialFailureDroppedWarns`（V12）/
    `cmd/server` 的 `TestCodexFailureChainWiring`（V13，`Invalidator` 与共享门实例 +
    `Invalidator`/`WarnGate` 的字段序号必须小于 `Latch` 的顺序断言——`internal/proxy` 的
    整包子串门同样会被 `wiring_billing.go` 的 BPS handler 命中，字段漂到 `Publisher`
    之后时那条门只会在**另一个消费者**上继续绿）。
    既有用例的适配面：`TestWarnPlatformGenericRevokedRateLimit`（时钟注入门）、
    `TestReportCredentialEventWarnOnlyOnCASWinner`（只数 `trigger=platform_generic_400`
    那条，丢弃 Warn 各有 reason 键）。
- 2026-12（`platform-session-sticky-slots`，SDK pin → `a956b14`）：
  - **槽位会话端口**（`slots.go`，新）：`SlotKey`/`SlotSession`/`SlotSessionStore` 三个
    别名 + `NewSlotSessionStore(rdb)`（`redisstore.NewSlotSessionStore` 且 TTL 钉在 SDK 的
    `StoreSlotSessionTTL`）与 `NewMemorySlotSessionStore()`（包装 SDK 内存实现；
    **生产导出、测试专用**：`identitypool` 的跨包用例要共享同一份 store，而
    `export_test.go` 跨包不可见）。
  - **持久 session**（`threads.go`）：`Threads.Open(installationID, sessionID)` 空值由
    SDK 的 `NewIdentityStateWithSession` 归一为**本地随机持久 session**（SDK 内部回落
    `NewIdentityState`，空值不是匿名、也不带进状态）、非空则同一槽位跨实例共享；
    `threadState` 存 `st`（session 唯一源 = `st.SessionID`）与**预计算的 `windowID`**
    （r9 §2.2：`"{thread}:{window}"` 的派生值，**不含 session**，因此不是第二来源；
    `Open` 写入、`Step` 在窗口推进与退休两处刷新）——`identity()` 读预计算值因此回到
    **0 alloc**（现算 = 每请求 ≥1 alloc）；连接键 `key` 不再预计算，`Key()`/`threadKeyOf`
    转发 `codexsdk.ThreadKeyOf`（`installation|session|thread`）；`identity()` 的
    `Session.SessionID` 取 `st.SessionID`（不再错取 `ThreadID`）；`Step` 用**旧**键退休。
  - **删除 SIWC 会话簿豁免**：`Prepared.IgnoresConversationBook()`、`Prepared.credType`、
    `wsIdentity`/`httpIdentity` 的两处守卫与 `siwc_conversation_book_test.go` 全部删除；
    负向回归改在 proxy 侧（见上）。门禁：`TestThreadOpenUsesGivenSession` /
    `TestThreadKeyMatchesSDK`（键与 SDK 逐字节一致、退休用旧键、空 session 入参键非空）、
    `TestThreadIdentityZeroAlloc`（`identity()` 0 alloc + `windowID` 副本在
    Open/窗口推进/退休三个写入点与 `st` 同步）。
- 2026-12（`siwc-platform-tool-whitelist`，SDK commit `278e91e` 引入；仓库最终 pin = `4971ca2`）：
  - **平台面 `tools[]` 由黑名单改为闭集白名单** `{function, custom, web_search,
    namespace}`（SDK `platformToolTypeAllowed`）：闭集外一律删（`tool_search` /
    `programmatic_tool_calling` / `image_generation` / `computer` / `shell` /
    `apply_patch` / `mcp` / `file_search` / `code_interpreter`，**未知类型同样删**），
    闭集内逐字节原样保留（`namespace` 是 Codex CLI 的形状依赖，带 `description` 时平台
    回 200）。判据的取向变了：留错 = 整请求 400（客户端每次都失败），删错 = 静默能力
    丢失（可观测、可回滚）⇒ 闭集是「删疑」而不是「留疑」。
  - **`tool_choice` 判据随之收紧**（与 `tools[]` 元素同一份 `isDisallowedToolElement`）：
    对象形 `type` 不在闭集内 ⇒ 删键；对象形**没有字符串 `type`** 也删键（非法声明留着
    只会整请求 400）；字符串形态 `auto`/`none`/`required` 保留。
  - **`context_compaction` 从 `input[]` 白名单移除**：SDK 自己的压缩项判定认它，但平台
    API 枚举不接受（400 `Invalid value`）⇒ 必须删；`compaction` / `compaction_summary`
    仍保留（平台只回 `invalid_encrypted_content`，形状被接受）。
  - c3api 侧**无生产代码改动**（判据唯一在 SDK，`boundary_gate_test.go` 禁止适配层复制
    整形逻辑；SDK 的内部改名 `platformToolTypeDropped`→`platformToolTypeAllowed`、
    `isDroppedToolElement`→`isDisallowedToolElement` 不跨包）。断言面：
    `TestSIWCPlatformBodyFiltersUnsupportedItemsAndTools`（删/留两类 + 未知类型 + 两个
    压缩拼写 + codex-oauth 对照臂逐字节全留）与新增
    `TestSIWCPlatformBodyToolChoiceWhitelist`（`tool_choice` 的 14 格真值表）。
- 2026-12（`siwc-platform-input-normalization` + `siwc-expired-token-refresh` 的
  c3api 半边，SDK commit `7de9a5b` 引入——pin 血统上的同题 commit；`4bc4c44` 是
  同树的旧分支别名；仓库最终 pin = `4971ca2`）：
  - **平台体（SDK 侧）**：`codex-sdk` 的 `profileBody` 现在对 `input[]` 做**白名单
    过滤**（`message`/`item_reference`/`additional_tools`/`compaction`/
    `compaction_summary`/`context_compaction`/`reasoning`/`web_search_call`/
    `function_call`/`function_call_output`/`custom_tool_call`/`custom_tool_call_output`
    保留，其余 item 删；无 `type` 但有 `role` 的对象按 `message` 保留、非对象元素保留），
    并对 `tools[]` 做**黑名单删除**（`apply_patch`/`file_search`/`code_interpreter`/
    `mcp`）——**已被上一条取代**：`tools[]` 现在是闭集白名单，
    `tool_choice` 指向被删集合时删键。c3api 侧只钉版 + 加断言（判据唯一在
    SDK，`boundary_gate_test.go` 禁止 proxy 侧复制）：`TestSIWCPlatformBodyDropsConfigurationUpdate`
    与 `TestSIWCPlatformBodyFiltersUnsupportedItemsAndTools` 钉「删/留两类」。
  - **轮转 expiry + 平台面 generic-400 判死**：SDK 的轮转缓存 at **带 expiry**（临期
    主动单飞刷新；401 与平台面通用 400 是兜底），平台面对过期凭据回的**通用 400 信封**
    （`error.type/code/param` 三键皆 null + 顶层 `status:400`）⇒ 单飞刷新 + 重试一次
    ⇒ 二次同形判死 `*AuthPermanentlyRevokedError{Kind: PlatformGenericBadRequest,
    Code:"bad_request", Raw, RefreshAttempted}`。判据/码表在 SDK（`isPlatformGenericBadRequest`
    不入判死码表），本包**不**持有副本。
  - **判死 WARN**（`codex.go`，唯一实现 `warnPlatformGenericRevoked`）：落
    `reportCredentialEvent` 的 **CAS 胜者分支**（`codex.go` 的
    `e.reported.CompareAndSwap` 之后、`a.failure(...)` 之前；判死路径，非热路径）。
    **只**在 `errors.As` 到 `*AuthPermanentlyRevokedError` 且
    `Kind == PlatformGenericBadRequest` 时打——该分支被 3 条 fatal 路径共用（SDK 判死
    回调 / `errors.As` 补报 / WS 判死帧），401、RT 判死、回调投递失败**不得**带
    `trigger=platform_generic_400`。字段：`account_id`、`credential_type`
    （`codexEntry.credType`，由 `ClientTable.Entry` 与 Auth 同版定型）、`expires_at`
    （条目槽；未知写 `null`）、`refresh_attempted`（SDK 的**实测值**
    `RefreshAttempted`，不硬编码）、`expiry_unknown`、`trigger`。限频**按
    `(account_id, platform_generic_400)` 1/min**：表是 `WarnGate`（`warngate.go`）的
    **实例**字段（无包级可变全局），装配点把**同一实例**交给失效链与适配层；时间源是
    门的构造期依赖（`NewWarnGate(interval, now)`，测试注入时钟、不用 sleep）。只 WARN、
    不加计数器、不改响应/计费。**WARN 数可大于失效数**：WARN 在 CAS 胜者分支、`isCurrent` 门
    **之前**打，判决若被来源/身份围栏拒绝（`isCurrent` 假、`HandleFailure` 的
    `ErrMissingExpectedRevision`/`ErrStaleFailureRevision`、或存储 CAS 未命中）就
    **只剩 WARN**、账号不落 `failed_at` ⇒ 拿 WARN 条数当失效计数会高估。
    （这些被丢弃的判决如今另有 `dropped_*` 留痕，见上「判决丢弃点的日志契约」。）
  - 门禁：`TestWarnPlatformGenericRevokedFields` /
    `TestWarnPlatformGenericRevokedExpiryUnknown` /
    `TestWarnPlatformGenericRevokedOnlyForPlatformKind` /
    `TestWarnPlatformGenericRevokedRateLimit` /
    `TestReportCredentialEventWarnOnlyOnCASWinner`；端到端（真实 PG + 调度器 +
    适配层 + Proxy）在 `internal/proxy/pg_siwc_generic400_test.go`。
- 2026-12（`upstream-failure-faces`）：
  - `upstream_status.go` 的 `UpstreamStatusFrom(code, typ)` 复用 SDK 码表（耗尽族 4 码，配额族 8 码）。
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
  排序副本，供 `internal/domain` 的双向一致门禁使用）；`upstream_status.go` 的
  契约注释与本节从「输入内容类码 ⇒ 400」改为「输入族 400 + 配额族 429」。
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

- 不记录或回显 token、payload；本层不记录上游原文。SDK 错误链供分类与管理诊断，不能当作公开文案；
  保留按协议获准透传的真实拒绝体和已建立原生 WS 的逐帧中继，不做通用内容过滤。
- 生产 Codex 与 one-shot seam 分离：seam 不取 ClientTable、不装 fatal 回调、不轮转；
  两次调用之间没有共享账号状态（不缓存 fatal、不刷新）。
- 非 200 body 由 SDK 读尽并关闭；调用方 cap transport 负责对应上限。
- codex WS 面不喂任何客户端头（spec §12）；HTTP 面头策略仅在 `pkg/aiclient` 维护。
- Codex 出站不带 Go 自动加的 `Accept-Encoding: gzip`：只能用 `eg.Codex`，不得改回
  `eg.HTTP`（`TestCodexEgressTransportNoAutoGzip`）。
- 生成物不手改；日志只走 `pkg/logx`。
- **平台面判死判据只有一份**：`Kind` 枚举只用于宿主分流（WARN），**不得**参与
  `failureSourceOf`、`asFatal` 或任何状态折算；`failure_source` 取值仍只有
  `sdk`/`rule`/`ineligible` 三值（平台面判死 ⇒ `sdk`）。
- 判死 WARN 的字段是日志面契约：固定文案 + `trigger` 值由测试**字面量**断言（不从
  常量取）；限频门是**一个** `WarnGate` 实例（组装点注入同一实例给失效链与适配层），
  键含 reason，绝不跨实例共享、也绝不退化成包级可变全局。
- 判决丢弃留痕：每个丢弃落点一条 `credential failure dropped`，reason 取值以
  `warngate.go` 的 `warnReason*` 常量表为唯一权威，落点见「职责 / 入口」的 reason 表
  （`dropped_*` 与 `rotation_superseded_*` / `credential_superseded` /
  `credential_verdict_unavailable`）；字段集固定（含来源 K **与** E）。
  实现只有 `warnCredentialFailureDropped` 一处，日志只走 `logger.Warn`——新增落点必须
  复用它，不得复制文案/限频口径，也不得为此新增 log 判空守卫。
- 条目上的 E 与 K 一样**只单调抬升**（`ClientTable.Entry` 的同签名复用分支，
  `atomic.Load`/`Store`）：请求级证据仍用 `Prepared` 的冻结点，禁止在请求路径回读条目当前 E
  （机械门 `TestCodexPreparedRequestLevelEpochStaysFrozen` 钉住三条请求级入口的实参形态）。
- **平台面 body 整形只有一份**：字符串 `input` 包装、`input[]` 项过滤 / item `id`
  剥除、`metadata` 删除、`reasoning_effort` 映射、`reasoning.effort` 的 `ultra`→`xhigh`、
  工具与历史整形、显式选择校验全归 SDK；sdkbridge/proxy **不得**复制、枚举或缓存这些表，
  也不得改写 body。`boundary_gate_test.go` 钉住 import 边界，`TestSIWCPlatformBody*` 核对首发：
  - 裸 `tool_search` 过滤，不补 `execution`；合法 client 声明与配对的工具发现历史原样保留，
    结果可供 `allowed_tools` 限定选择。合法 `web_search.filters` 保留，未知扩展整项过滤，
    不降级成裸搜索；直接选择 `namespace` 或过滤后无法满足的显式约束本地拒绝。
  - `namespace` 缺说明补空串，保留子工具的 `defer_loading:true` 与 schema。明文任务样例的
    `input` 先是空增量 `additional_tools`，后是承载任务的 user 数据。整形拒绝不出网。

## 验证

```bash
go test ./internal/sdkbridge/ -count=1
go test ./internal/sdkbridge/ -run 'TestCodexSIWC|TestSIWCRotateWriteback' -count=1 -v
go test ./internal/sdkbridge/ -run TestSDKImportsOnlyInBridge -count=1
go test ./internal/sdkbridge/ -run TestStreamBodyOnce -count=1
go test ./internal/sdkbridge/ -run 'TestGenerateImageOnce|TestSearchOnce|TestOneShot' -count=1
go test ./internal/sdkbridge/ -run TestCodexEgressTransportNoAutoGzip -count=1
go test ./internal/sdkbridge/ ./internal/domain/ -run '^Test(UpstreamStatusFrom|QuotaCodes|QuotaExhaustionCodes|UsageFaceCodeParity)' -count=1
go test ./internal/sdkbridge/ -run 'TestWarnPlatformGeneric|TestSIWCPlatformBody' -count=1 -v
go test ./internal/sdkbridge/ -run 'TestHandleFailureStale|TestClientTableRaisesFailureEpochOnReuse|TestCredentialFailureDroppedWarns' -count=1 -v
go test ./internal/sdkbridge/ -run 'TestCodexUnprepared|TestCodexCredentialMethodsDoNotBypassPrepare|TestCodexPrepared' -count=1 -v
go test ./cmd/server/ -run 'TestCodexFailureChainWiring|TestLogGuardManifest' -count=1 -v
go test ./internal/proxy/ -run 'TestProductionWiresFailureFenceDeps' -count=1 -v
TEST_DATABASE_URL=... go test ./internal/proxy/ -run TestSIWCPlatformGeneric400PG -count=1 -v
go test ./internal/sdkbridge/ -run 'TestFailureRetryFreezesFailureSource|TestFailureSourceOf|TestFailureRetryWorker' -count=1
```
