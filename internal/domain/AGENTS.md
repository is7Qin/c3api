# internal/domain — 共享类型与纯规则

> 根 `AGENTS.md` 覆盖项目级约定；`internal/AGENTS.md` 是分层地图。本文件只讲
> domain 的边界与探测词表。

## 职责 / 入口

- 跨层共享的纯数据类型/常量/纯函数（`Template`、`Account`、`ProbeSpec/Result`、
  路由与模型映射、`ShallowJSON`、额度 admission 等）。
- **不做 IO**、不持有连接/缓存、不 import service/repository/probe。
- 探测固定结果词表：`ProbeError*` 常量是唯一来源；`ProbeContextError` 只把
  `context.Canceled/DeadlineExceeded` 归一到固定文案，其余返回 request failed；
  `ProbeTokenExpiredError(t)` 是「本地过期列已过期」这条结论的**唯一文案投影**
  （codex-oauth 与 siwc 静态探测同形、只有续期动作不同）。openapi 描述不是完整词表，
  不得作为第二份定义。
- 探测硬上限集中在 `domain/probe.go`：`ProbeMaxBodyBytes`（2 MiB 文本/SSE/search
  上游体）、`ProbeMaxImageResponseBytes`（8 MiB images 上游体；b64_json 正常结果
  会超过 2 MiB）、`ProbeMaxRequestBytes`（8 MiB 探测请求体）、`ProbeMaxInputLen`（8192 字节）、
  `ProbeMaxImageSourceBytes`（6 MiB image_url 字符串）、`ProbeMaxImageBytes`
  （4 MiB 取图/预览合计；单张预览复用 2 MiB 的 `ProbeMaxBodyBytes`）、`ProbePreviewMaxLen`（64 KiB）、`ProbeMaxImagePreviews`
  （4 张）、`ProbeDefaultOutputTokens`（32000：静态文本三格式的输出上限；codex 族
  无法设该值）、`ProbeTimeout`（120s：单次探测总期限，32000 输出 token 需要更长
  窗口）`/ProbeMaxConcurrency/ProbeMaxWaiters/ProbeMaxModelLen/
  ProbeMaxJSONDepth`。
- `ProbeImageModeGenerations/Edits` 与 `ProbeDefaultInput*` 是 image mode 与输入
  默认值的唯一常量来源（service 读取，prober 不复制）。
- `ProbeSpec` 携带已校验的 `Input/ImageMode/ImageURL`；`ProbeResult` 携带
  `OutputPreview`（≤64 KiB 脱敏文本）、`PreviewTruncated`（该 64 KiB 截断是否真的
  发生：规则据此降级为「不可判定」，与「body 溢出 2/8 MiB」无关）与
  `ImagePreviews`（校验后的 data URL 列表）。
- `upstream_paths.go`：出站路径的**唯一**权威——第 8 个键 `UpstreamPathGemini`、
  模板 `v1beta/models/{model}:{action}`、`ExpandUpstreamPathAction`（模板形态的单一
  展开器，动作由参数显式给出；无 error 返回 ⇒ 数据面 Release 计数不变）、
  `ExpandUpstreamPath`（既有 bool 入口，只做 `stream ⇒ UpstreamAction*` 归一后委托，
  保留是为了既有调用点零行为变化；热路径 1 次结果分配的口径不变）、
  `UpstreamPathExpandsAction`（模板里**有没有** `{action}`——countTokens 的 fail-closed
  判据，spec §14-E10：custom 模板写死动作/静态值时第三个动作无处展开，调用面必须
  拒绝而不是发成写死的动作；与展开器共用同一个私有模板决议 `geminiPathTemplate`，
  两份判据不可能读到不同模板）与写面校验
  `ValidateUpstreamPath`（长度上限 + 模板变量白名单「只许 {model}/{action}」+
  不覆盖 `alt=`）。**动作值域唯一声明**：`UpstreamActionGenerateContent`（默认）/
  `UpstreamActionStreamGenerateContent`（流式，`alt=sse` 仍由 proxy 追加）/
  `UpstreamActionCountTokens`（spec gemini-native-passthrough §5.3 的第三动作；
  不要给 bool 入口再加布尔——新动作直接调 action 入口）。
- `format_policy.go` 的两视图不可混用：`FormatsAllowedFor`（fail-closed，写面/校验用）与
  `FormatAllowedFor`（表外类型放行，路由用）；`RoutableFormats()` 是「可作路由格式」的全集
  （含 gemini——它既能是客户端协议也能是**上游**目标）。`RoutableFormats()` 现在也包含
  `openai-search`（曾是唯一例外：它此前按 responses 桶选号，导致 siwc/BPS 这类只声明 responses
  的模板被 search 选中）——**凡能被选号的格式都必须在本表内**，格式能力仍由
  `FormatAllowedFor` × `SupportedFormats` 判（不新增第三处判据）。`siwc` 行只有 Responses
  两种格式（平台面 `api.openai.com/v1` 没有 images/search 端点语义），由本表在**选号阶段**
  挡掉，而不是等上游 404。
- `siwc_login.go`：SIWC 登录的跨层契约（`SIWCPending` / `SIWCCredential` /
  `SIWCLoginStatus` / `SIWCError` + 两个哨兵）。**无服务端会话**——pending（含 PKCE
  verifier）由浏览器持有并回传，网关不落中转状态（所以没有 Redis 依赖/TTL/跨实例原子
  消费）。状态走返回值（`authorized` / `reauth_required` / `denied`），`error` 只承载三类
  真实失败（回调非法 400 / scope 缺 502+提示 / 上游 502+status+request_id）；
  `SIWCError` **不含 body**（凭据边界 §6）。
- `AccountCredential` 的**派生字段**（不落库、不序列化）：`CredentialDigest [32]byte`
  = 调度器随租借冻结的 OAuth 载荷摘要（`scheduler.payloadDigest`），由
  `scheduler.selection.Credential()` 填充；零值 = 未由租借填充（无 Selection 的调用面）。
  它只入 sdkbridge 的重建签名（`credKey.credentialDigest`），让"AT 换代（哪怕 RT 不变）"
  也能换条目；**不得**写进 DB/HTTP 响应/日志。`domain.RotationWrite`（同文件）是 SDK
  轮转回写的**值对象**：`AccountID / ExpectedIdentityRevision / ExpectedAccessToken /
  AccessToken / RefreshToken / ExpiresAt`——CAS 的两个期望值与三个新值必须一起传，
  位置参数会让"少传一个期望值/新旧 AT 顺序"在调用点读不出来。`ExpectedAccessToken`
  是**产生这次轮转的**旧 AT；`ExpiresAt == nil` ⇒ 写 NULL（"未知过期"，不得发明新值）。
- `AccountExt.SIWCProfile`（`json:"-"`）是 `codex_identity.siwc` 子树的**原始投影**，
  解码点唯一在 `CredentialFromExt`（⇒ `AccountCredential.SIWC`）。at/rt/expires_at 的运行时
  真值在 oauth 三列，子树里的同名字段只是登录当次材料——两边**不许**都当真值
  （映射点唯一在 `sdkbridge/siwc_cred.go`）。
- `routing.go` 的 `OperationTag` 是上游动作词表：gemini 既作**客户端协议**（原生直通
  `caller_gemini.go` 记录的就是这个词）也作**上游目标**（T3-1/T3-2/T3-3 三个转换方向），
  两处都用 `OpGeminiGenerate`（不借 `OpChatCompletions`——客户端不是 chat）。同时它是
  `formatSpecs[FormatGemini]` 的 operation（编译期身份），`route.caller == nil` 那条
  fail-closed 守卫只是通用防御，不再是「gemini 没有原生 caller」的断言。
- `template_upstream.go` / `request_patch.go` / `request_patch_apply.go` / `request_patch_headers.go`：custom 模板出站请求修饰器的**值类型与唯一实现**——`TemplateUpstream{Paths, Patch}`（`NewTemplateUpstream` 是唯一装配/归一入口；custom 门内一次构造，非 custom ⇒ nil）、`RequestPatch` / `FormatPatch`、`ParseRequestPatch`（wire 唯一解析入口：头名规范形/同层歧义/`Accept-Encoding` 硬拒/八键/path 文法/三态归一并保留大整数）、`CanonicalBytes`（写库与 scheduler digest 共用的确定性字节；digest 必须用**读回/解析后**的值）、`ApplyRequestBodyPatch`（纯函数执行器：delete 排序 → set 排序、非 JSON 结构性跳过、失败原 body 返回）。**数据面执行核心**（`request_patch_headers.go`，P5 起 HTTP/WS/probe 三面唯一实现）：`RequestPatchHeaderLayers`（层选择）、`ApplyRequestPatchHeaderLayers`（两层 Set/Del + Host 三态 + 运行期跳 `Accept-Encoding` + `{api_key}` 展开）、`RequestPatchHeaderDecorator`（HTTP 装饰器唯一构造，proxy 与 probe 共用）、`RequestPatchFormat`（值拷贝取格式层）、`ApplyRequestPatch`（body 选择+执行唯一入口；返回 err 由调用面处理）。本包只做保存期校验与纯数据变换（不写日志/不做 IO）：残余失败的固定文案限频 WARN 是 `internal/proxy` 的实现，HTTP/WS 直接调用、probe 由组合根注入 `proxy.PatchWarnFunc`——**domain 不 import logx、不认识「日志」**；头 wire 判据在 `pkg/headervalid`（全仓单源）。
- `price_entry.go` / `price_resolve.go`：`PriceEntry.CacheWrite1hPerM` 与
  `ResolvedPrices.CacheWrite1hPerM` 是 Anthropic **1h 缓存写价**（单位（1e-9 USD）/1M tokens，
  `nil` = 未发布 → 成本回退 5m 价；`0` = 手工显式免费）。解析核只在
  `ResolveEntryPrices` 的基座字面量复制它；**变体与组覆盖共用的
  `applyEffect`、组自立价都不扩 1h**（spec `2026-12-01-cache-ttl-billing` N4 的已知
  取舍：同一混合行可能「5m 折后价 + 1h 基础价」）。`PriceVariant` 不得新增任何 1h
  `set_*` 字段。解析失败时 `ok=false`，`ResolvedPrices.Overflow` 区分倍率后单价溢出与缺价，
  溢出不得按缺价回退、缓存为有效价或展示为基底价。`PrecheckEntryPricesForGroup` 与结算
  共用首中、叠层和取整逻辑，只投影 `PriceStatus`；未知长度时只要一个可达区间能计价就
  等待实际用量。`priceProbe` 仅预检期栈上复用，不能把临时价格指针写入快照或用量行。
- **内置按次价的数值只有一个守卫**：`price_entry.go` 的
  `DefaultWebSearchToolCallPriceMillis`（10,000,000 单位 = $0.01/次 = $10/1K）/
  `DefaultFileSearchToolCallPriceMillis`（2,500,000 = $0.0025/次 = $2.50/1K）/
  `DefaultWebFetchToolCallPriceMillis`（0 = 计次不收费）/
  `DefaultCodexSearchPricePerCall`（10,000,000 = $0.01/次）由
  `price_entry_test.go` 的 `TestToolPriceDefaultsPinUSD` **钉住数值 + USD 语义**
  （用 `MoneyUnitsPerUSD` 做整数换算成「美分/1K 次」）。为什么必须钉在这里：
  repository 的种子 DDL（`price_bootstrap.go` 的 `toolCallSeedsDDL`，由常量
  `fmt.Sprintf` 出来）与 proxy 的 PG 计费用例都引同一批常量 ⇒ 只改常量**不会**
  打红任何一处，全仓静默降价（改单位不同批改数值同理）。改这四个数必须同批改该
  用例与 `internal/db/migrate/migrations` 里的存量缩放（若有新单位）。
- `types.go` 的 `UsageLog`：`CacheCreation1hTokens`（1h 明细子集，≤
  `CacheCreationTokens`）与 `PriceCacheCreation1hMillis`（1h 审计价快照，NULL/0 语义见
  字段注释）——采集在 proxy、落库/读映射在 repository、投影在 handler。
- `probe_rule.go`：探测规则的**共享类型与唯一判定实现**——`ProbeTargets`+`ParseTargets`+`CanonicalTargets`+`MarshalTargets`（三维选择器的解析/规范形/落库字节；空维度省略键，绝不写 `null`；**未知键与类型错误都算脏值**，解析失败必须上报而不是折成「全部账号」）、`Observe(rule,res,prev) Observation`（**唯一**判定：availability/assertion 事实 + `error_class` + `preview_truncated` + 两个计数；**没有** outcome/reason——`0011_probe_legacy_contract` 删了那两列；`Observation.ApplyTo` 是唯一投影，**不**产出 label——结论在读取时由规则声明的 label 派生）、`ProbeErrorAvailability`（27 条固定错误分类 → availability 三态；`false` 集合只装「确定性账号/端点事实」，表外一律 `unknown`）、`ProbeKind*`（answer/reachability/latency）、`ProbeConditionType*`/`ProbeConditionStatus*`（账号级条件词表 = 迁移 CHECK 的 Go 侧唯一来源）、`AccountCondition`。`domain.Judge`/`ProbeVerdict` 已删除，**不得复活**（会造出与 Observe 分叉的第二条判定路径）。
- `probe_label.go`（spec probe-labels-picker）：**规则声明的 label** 的共享类型与两个唯一实现。`ProbeLabels`（key → `ProbeLabelSpec{Value, When}`，key 文法 `^[a-z][a-z0-9]*(\.[a-z0-9]+)+$`、value `^[a-z][a-z0-9_-]{0,31}$`、≤ 8 条）、`ProbeLabelWhen`（**封闭词表**三条事实，AND 关系，1..3 条，阈值 `int64` ≥ 1：`min_consecutive_failures` / **`min_consecutive_answer_failures`（判据带 `kind = 'answer'` 前置项——非 answer 规则上该计数**保持前值**，缺前置项陈旧计数就命中）** / `min_latency_ms`）。`ParseLabels` 是**唯一** wire 解析/校验入口（fail-closed：非 object、未知事实、未知字段、阈值 < 1 或非整数、非法 key/value、`when` 空或非 object、> 8 条一律报错，**绝不**折成 `{}`）；`MarshalLabels` 是落库规范形（空声明写 `{}`，绝不写 `null`）；`NormalizeLabels` = Marshal+Parse 往返（写面校验）；`ParseLabelKeyValue` 是 states 过滤参数 `key=value` 的唯一解析（与声明面**同一份正则**）；`ProbeLabels.Match(state)` 是**唯一**求值实现（SQL 侧有两段等价表述，见 repository）。**不得**在别处复制「事实比较」或「kind 前置项」——那是第二份判据。
- **订阅权益的两条领域语义**（spec `subscription-entitlement` E1，2026-12）：
  - `KeyMeta.GroupEntitled`：**四来源并集**——public 可见性 / 直接授予
    （`group_assignments`）/ active 组织授予 / **订阅授予**；组软删 ⇒ false。零值 =
    拒绝（fail-closed），装载期（`repository.KeyRepo.LoadKeys`）与本实例写路径
    （`service.upsertKeyMetaInMemory`）各写一次，判据实现分居两包但**只有一份 Go
    判据**（`service.groupEntitled`）与**一份 domain 状态判据**（下条）。
  - `KeyMeta.UserMaxConc`：**语义 max、0 = ∞**——`max(users.max_concurrency, 授予期订阅
    的 concurrency_floor)`；`users.max_concurrency == 0`（不限）时 floor **不生效**
    （保持 0，**不是** `max(0, floor)`）。"只抬不压"：它不是硬保证——低余额窗口
    `proxy.capLowBalanceUserConc` 会压低快照值、多实例 `concShare` 按实例数分摊，
    floor 只是装载期抬高的输入。
- `EffectiveSubscriptionStatus(status, source, startedAt, periodEnd, autoRenew, graceDays,
  canceledAt, now)`（`subscription.go`）是**权益口径**的状态判据：唯一例外是
  `source='purchase' AND status='pending'`（**待支付**，由订单驱动、不由 `started_at`
  派生）原样返回存储状态，其余一律按 `SubscriptionStatusOf` 的真值五元组派生。存储的
  `status` 列会滞后于真值（唯一落库写点是 sweep 的 `recomputeStatusTx`），所以
  「此刻算不算授予」必须走本函数、**不得**直接读 `status` 列。三处共用、禁止复制
  四分支：装载期折叠（`LoadKeys`）、写路径快照与用户可见组列表
  （`service.grantingSubscription`，被 `groupEntitled` / `ListGroupsForUser` 共用）、
  状态落库（`service.recomputeStatusTx`）。
- `SubscriptionGrantsEntitlement(st SubscriptionStatus) bool`（`subscription.go`）是
  **授予面**的唯一判据：`st == active || st == grace`（grace 只保留权益，设计 §7.1）。
  入参必须是 `EffectiveSubscriptionStatus` 的返回值。三个消费方都调它、**不得**复写
  这个比较：装载期折叠（`repository.KeyRepo.LoadKeys`）、写路径快照
  （`service.groupEntitled`）、用户可见组列表（`service.ListGroupsForUser`）。
  把它改坏（改成 active-only 或把 pending 也算授予）`TestSubscriptionGrantsEntitlement`
  必红（五态逐格 + 零值 fail-closed）。
- `service_tier_force.go`：分组级 service_tier 强制覆盖的值类型与唯一 matcher——`ServiceTierForce`（档位 → 精确模型名 allowlist；nil/空 = 无配置）与 `ServiceTierForceMatcher`（`Compile` 按固定顺序 priority→ultrafast→flex 建 map，DB 手改跨档重复时确定性首中；`Resolve` 精确匹配、nil receiver 不命中、热路径零分配）。`Group.ServiceTierForce` 是配置值、`KeyMeta.ServiceTierForce` 是只读编译产物（快照内共享指针）；档位词表/模型名合法性校验在 service 层，domain 只承载纯查找。

## 不变量

- 新增/修改字段先登记 openapi/生成物流程；生成物不手改。
- 热路径共享类型保持值语义/零分配友好；不得引入每请求锁或 DB 依赖。
- `TemplateUpstream` / `RequestPatch` 在快照内构造后**只读**：数据面只拿指针、不复制不修改；`RequestPatch` 的解析/序列化判据只有 `request_patch.go` 一份，数据面头/body 判据只有 `request_patch_headers.go` 的五个函数一份——proxy/probe 都只做零逻辑委托，不得复制。
- `ShallowJSON` 必须在任何递归 JSON 解析前拦截上游可控深层数据。
- **`RuleKind`（`rulekind.go`）的数值与顺序不可变**：它是「规则事件类别」的
  canonical 定义，`internal/rule` 用 `type Kind = domain.RuleKind` 别名继续对外
  提供 `rule.Kind`/`rule.Kind*`，全仓 19 个既有引用点因此零改动。把它放在
  domain 而**不是** rule，是因为用户面 handler 也要做「错误类型 → 类别」的映射，
  却不该 import 整个规则引擎（含匹配/惩罚/持久化，属执行面）；类别是纯枚举，是
  两面共享的最小事实。`String()` 随类型一起在这里（别名类型不能在外部包定义
  方法）。**新增只能追加到末尾**——rule 侧有 `f.Kind == 0` 这类判据（0 = 不投递
  健康），中间插入会让它错；rule 的 `kindFromString` 解析表与本表逐值互逆，改值
  等于改线缆/日志格式。
- 文案变更属于 API 契约变更；必须逐字保留既有值，除非用户明确裁决。

## 最近变更

- 2026-12（`credential-rotation-propagation`）：`AccountCredential` 新增派生字段
  `CredentialDigest [32]byte`（见上方职责节；不落库/不序列化，只在内存缓存键里）；
  `accountcred.go` 新增值对象 `RotationWrite`（轮转回写的 K + 旧 AT 双期望值）。
  两处都**不改变**任何 HTTP/配置/schema 契约。门禁：
  `internal/scheduler/TestSelectionCredentialUsesFrozenPayloadDigest`（冻结语义）、
  `internal/sdkbridge/TestATOnlyRotationRebuildsCodexEntry`（换代语义）、
  `internal/repository/TestWriteOAuthRotationCAS`（CAS 谓词语义）。
- 2026-12（`subscription-email` E3，续费失败/宽限邮件提醒）：`EmailTemplatePurpose` 新增
  `EmailTemplateSubscriptionRenewalFailed = "subscription_renewal_failed"`（`Valid()` 与
  `DefaultEmailTemplate` 各一个 switch 分支）。默认英文模板 subject
  `Your subscription renewal failed`，正文含五个占位符
  `{{app_name}}/{{plan_name}}/{{period_end}}/{{grace_days}}/{{amount}}`。渲染是
  **purpose-scoped**（唯一实现在 `service.RenderMailTemplate`）：别的 purpose 模板里的同名
  字面量**不被清空**，所以新增占位符必须同时加自己的 case，不能复用默认分支。**事件词表
  没有新增常量**——续费失败仍写既有 `SubscriptionEventRenewalFailed`（邮件与事件同一判据：
  「本次新建了 pending 续费单」那一轮）。
- 2026-12（`subscription-sweep` E2，两条 lag 终止的权益回收）：**只改注释**——
  `SubscriptionEventExpired` 的词表说明从「`proration_zero` 是唯一一条终止后行落
  `canceled`」改为「`proration_zero` / `activation_lag` / `renewal_lag` 三条是终止词（行落
  `canceled`），`period_end` / `grace_exhausted` 是自然到期（行落 `expired`）」。原因：服务侧
  `activationLagTx` / `renewalLagTx` 已从 `UpdateSubscriptionStatus(expired)` 改为
  `SetCanceledAt`（`canceled_at` + `status='canceled'`）——lag 的触发只保证「整期已过」，
  而 `grace_days` 与周期长度是两个独立条款，宽限窗口内 `status='expired'` 的行仍派生
  `grace` ⇒ 权益没回收、付款回调能把 grace 写回 `status`。判据/词表**没有任何行为改动**
  （事件词仍是 `expired(reason=*_lag)`）。
- 2026-12（`subscription-sweep` E2，rebase 复核的 Low「权益回收」）：**只改注释**——
  `SubscriptionEventExpired` 的 `proration_zero` 条目补上「终止后行落 `canceled` +
  `canceled_at`」的说明。原因：`status` 单落 `expired` 时本包的
  `EffectiveSubscriptionStatus` 在 `period_end + grace` 之内仍派生出 `grace` ⇒
  `SubscriptionGrantsEntitlement` 为真（权益没回收），且付款回调的 `recomputeStatusTx`
  会把 grace 写回 `status` 让行重回 sweep 候选。判据/词表**没有任何行为改动**：事件词仍是
  `expired(reason=proration_zero)`，只是与 `status='canceled'` 成对出现（服务侧见
  `service.terminateSkippedSlotTx`，PG 判据 `TestSweepProratedTerminalReclaimsEntitlement_PG`）。
- 2026-12（`upstream-failure-faces` 路由片）：`CandidateFingerprint` 的空
  `effectiveBaseURL` 豁免改为按**通道**判定（`credential.ChannelOf(k.CredType) !=
  credential.ChannelCodex` ⇒ 报错），siwc 与 codex-oauth/codex-pat 同为合法的空
  baseURL 形态（端点归 SDK 官方默认），静态通道（api_key/responses-special/custom）
  仍拒绝；`stableCredentialDigest` 新增 `TypeSIWC` 分支 ⇒ 32B
  `sha256("siwc-stable-v1")`，与 codex-oauth 同形（轮换 at/rt 不进身份，稳定身份由
  `CodexAccountID`/`InstallationID` 承担）。固定向量把它与既有 oauth/pat 值钉死；
  `TestCandidateFingerprintEmptyBaseURLByChannel` 是逐通道表驱动的门禁。
- 2026-12（`upstream-failure-faces`）：容量族改为 **11 键含 `usage_limit_reached`、不含
  `usage_not_included`**；`usage_not_included` 升级为**独立类** `DeclNotIncluded`（新族表
  `declNotIncludedCodes`，`Class()` 优先序 = 容量 → 未包含 → 请求）⇒ 族表 **6 张**、
  共 **29** 键，`ProbeErrorUpstreamNotIncluded`（`upstream plan does not include this
  model`）进词表（27→28 条，false 集合 8 条不变，availability 表 19→20）；`Class()` 的判据序
  注释相应改为「容量族（序 7）→ 计划未含族（序 8）→ 请求族（序 9）」。`usage_face_gate_test.go` 的例外
  清单 4→**3** 条（`usage_not_included` 不再是例外——它现在有自己的类）。
- 2026-12（`siwc-quota-error-semantics` D5/D6）：`declCapacityCodes` 加
  `subscription_sharing_usage_limit_exceeded`（10→11 键，五张族表共 **28** 键，逐键落位表
  同步）；`Class()` 的**容量族前移**到请求族之前——上游真实载荷同时带
  `code=subscription_sharing_usage_limit_exceeded` 与 `type=invalid_request_error`，
  不前移则具体配额码永远输给泛型 `type`（接受的副作用
  `{content_policy_violation, rate_limit_error}` 从 rejected 翻成 rate-limited，已加反例
  用例钉住）；文件头「四条排序约束」补一条、序注释改「序 2–4 先于序 5–8」。新增
  `export_test.go` 的 `DeclCapacityCodes()`（只给测试读族键集）与
  `usage_face_gate_test.go` 的双向一致门禁 `TestUsageFaceCodeParity`（Gate A：SDK 配额族
  ⇒ `DeclRateLimited`；Gate B：容量族 − 4 条例外 ⇒ SDK 配额族；含双向差集）。族表仍是
  包级私有，`UpstreamDecl.Code/Type` 的 exact-match 口径不变。
- 2026-12（`codex-siwc-login` S2a）：`ProbeErrorSIWCTokenExpired` 进词表（26→27 条；
  false 集合 7→8 条，与 `ProbeErrorCodexTokenExpired` 等长 47 字节，`ProbeRuleReasonMaxLen`
  口径不变）；`allowedFormats` 加 `siwc` 行；新增 `siwc_login.go`；`AccountExt.SIWCProfile`
  + `CredentialFromExt` 的 SIWC 分支。
- 2026-12（`codex-siwc-login` P6-F3）：新增 `ProbeTokenExpiredError(t credential.Type)
  string`——登录专属两类的过期文案投影唯一在这里（`service` 的凭据分支因此合并成一个
  `case TypeCodexOAuth, TypeSIWC`）。返回 `string` 而不是新类型：`ProbeResult.Error`
  是 `string`，仓内没有 `ProbeErrorCode` 这样的类型，新增它会要求调用面转换（偏离
  任务书的 `ProbeErrorCode` 签名，理由记录在 P6 报告里）。
- 2026-12（`codex-siwc-login` P6e）：新增 `probe_token_expired_test.go` 的
  `TestProbeTokenExpiredProjection`——钉住 `ProbeTokenExpiredError` 的**分支形状**
  （只有 `siwc` 走自己那句；codex-oauth / codex-pat 与表外类型都落 codex 文案）与
  两句文案等长 47 字节这个前提（`ProbeRuleReasonMaxLen` 的最长一条口径）。
- 2026-12（`subscription-schema` D1）：新增 `subscription.go`——订阅制的**词表 + 纯函数**，
  也是周期数学/折算/派生状态的唯一实现（与 `probe.go`/`request_patch_headers.go` 同一条
  「单一实现」纪律）：`AdvanceBoundary`（锚点网格：`days` 用 `time.Date` 归一化，`months`
  先归一化 `(y,m)` 再按 `anchorDay` 钳制；`loc == nil` 按 UTC，返回恒 `.UTC()`）、
  `ProrationBP`（判定顺序是契约：退化区间 → **整周期已过 → 0** → 未迟到/容差内 → 10000 →
  公式；`sweep_interval_seconds` 无上限 ⇒ 容差可能 ≥ 周期，过期必须先生效）、
  `GrantedUnits`（`q/r` 拆分防 int64 溢出，`bp>10000` 截断）、`ShouldSkipCycle`、
  `EffectiveEnd`、`SubscriptionStatusOf`（五态，`canceled_at` 优先于一切）。
  **无 IO / 无全局状态 / 时钟与容差由调用方传 / 无浮点**：`ProrationBP` 的四舍五入走
  `math/bits` 的 128 位中间量——`time.Duration` 是纳秒，`period × 10000` 在超过
  **10.6 天**的周期上就溢出 int64（比任何真实计费周期都短），所以不能直接乘。
  词表常量（`PeriodKind*` / `SubscriptionStatus*` / `SubscriptionSource*` /
  `SubscriptionCloseReason*` / `SubscriptionChangeKind*`）与迁移 0023 的 DB 值域 CHECK
  必须同步；`subscription_events.action` 只有**形状** CHECK，词表由 D2 的 Go 常量收敛。
  同时新增 4 个设置键常量（`SettingSubscription*`）并登记进 `DefaultSettings`：
  `subscription.enabled`（switch，默认 false = 现状行为不变）、
  `subscription.sweep_interval_seconds`（60，Min 10、无 Max）、
  `subscription.events_retention_days`（365，Min 30）、`subscription.report_max_days`
  （365，Min 1）；越界 400 由 `service.UpdateSetting` 从注册表 Min 派生（本切片不改
  `service/setting.go`）。单测 `subscription_test.go` 钉 A1/A19 锚点网格全清单（含
  `America/New_York` 跨 DST 的墙钟保持）、A20 金标准（**4516/5806**——设计 §17 A20 的
  「bp≈4500」与 §7.2 的公式不自洽，按公式修正）与判定顺序、floor/溢出、五态边界、
  以及固定 seed 的属性测试（严格单调、墙钟恒定、`bp ∈ [0,10000]`、`granted ≤ allowance`）。

## 验证

```bash
go test ./internal/domain/ -count=1
go test ./internal/domain/ -run 'TestObserveCoversProbeErrorVocabulary|TestFormatPolicyMatrix|TestEveryKnownTypeHasFormatPolicyRow' -count=1
go test ./internal/probe/ ./internal/service/ -run TestProbe -count=1
```

### E1 新增（spec `subscription-entitlement` §1.1/§4.1）

- `EffectiveSubscriptionStatus(...)`：**权益口径**的单一状态判据（见「职责 / 入口」）。
  实现是把「`source='purchase' AND status='pending'` ⇒ 原样返回」这一条例外包在
  `SubscriptionStatusOf` 外面，四分支**没有**第二份。单测 `subscription_test.go` 的
  `TestEffectiveSubscriptionStatus` 逐格钉住：purchase-pending（`started_at` 已过也
  仍是 pending）/ admin-pending（到点即 active）/ 存储 status 滞后（grace、expired）/
  `canceled_at` 优先。
- `SubscriptionGrantsEntitlement(st)`：**授予面**的单一判据（`active`|`grace`），2026-12
  E1 复评后从三处调用点抽出（评审 A/B 的「抽取单一授予判据」）。单测
  `TestSubscriptionGrantsEntitlement` 只调生产函数（**不自造闭包**）逐格钉五态 + 零值
  fail-closed ⇒ 把门改坏必红。

### D2a 新增（spec `subscription-service` §1/§4.1）

- `RemainingRatioBP(periodStart, periodEnd, now)`：升级的剩余比例（**floor**），分母是
  `subscriptions.period_start/period_end` 名义口径；`ProrationBP` 是同一个 128 位内核的 **round**
  出口——舍入模式是 `ratioBP` 的参数，**没有**第二份实现。
- `CeilUnitsByRatio(units, num, den)`：升级应收的**精确**上取整（128 位）。不要用 bp 算应收
  （floor 会少收）。
- `NominalDayCount` + `DowngradeNotAllowed`：归一化日价与降级判据（`newRate <= oldRate` ⇒ 400）。
  后者是**128 位交叉相乘**（`newPrice×oldDays <= oldPrice×newDays`）；先做整数除法会把
  1e15 与 1e15+1 判成相等 ⇒ 边界降级被静默放行。
- 四个 struct（`SubscriptionPlan`/`Subscription`/`SubscriptionCycle`/`SubscriptionEvent`）+
  `SubscriptionOrderMeta`（`orders` 四列的 raw 投影）+ `SubscriptionCycleSettlement`（收口结果）+
  事件词表常量（`SubscriptionEvent*`，**必须**满足 0023 的 `^[a-z_]{1,24}$`，
  `TestSubscriptionEventActionVocabulary` 逐条钉住形状/唯一性/长度）。词表里「改本期」
  （`cycle_override`）与「改条款」（`terms_override`）是**两个**词：报表要能区分一次性覆盖与
  后续每期的条款变更，禁止复用。`expired` 里 **`proration_zero` / `activation_lag` /
  `renewal_lag`** 三条是「发不出授信 ⇒ 终止」的词，落库时行是 `canceled`（`canceled_at`
  成对写）；`period_end` / `grace_exhausted` 是动作 C 的**自然到期**，行落 `expired`。
  事件词表表达「这条订阅到此为止」，`status` 列表达「权益此刻是否算数」
  （`EffectiveSubscriptionStatus` 的唯一真值），两者**不要求同名**——为对齐而改词表等于改
  报表口径（权益回收的实现见 `service.terminateSkippedSlotTx`）。
- `domain.BalanceLogSource` 增 `subscription_charge`（订阅扣款流水），
  `internal/ent/schema/balance_log.go` 的枚举 Values 必须同步（`TestBalanceSourceSubscriptionCharge`
  断言两边逐字一致；`balance_logs.source` 是 varchar 无 CHECK，故 0001 零 diff）。

