# internal/scheduler — 选号快照、预留与 Codex 槽位身份

> 根 `AGENTS.md` 覆盖项目级约定；`internal/AGENTS.md` 是分层地图。本文件只讲调度器
> 的入口、快照纪律与 Codex 相关的预留语义。

## 职责 / 入口

- 内存优先的账号调度：规则事件投递（`internal/rule` 的 typed Throttle/FailAccount）、
  预编译路由计划执行、账号并发槽、静态快照（`StaticView`）与出口解析。
- 选号入口：`Scheduler.NewAttemptPlan(identity, route, execution, eligibility)`（`attempt_plan_reservation.go`）
  → `ReserveAttempt(plan)` 返回 `*Selection` + `Attempt`；proxy 失败转移靠计划推进。
  身份只绑定请求、用户、实际命中路由类、请求模型和唯一根代际；`Execution` 管预算、映射、亲和与
  会话意图。亲和槽位只看 `HasAffinity`，零哈希或没有可用路由环都不抹掉槽位意图。
- **质量先分档，再在档内选域**：证据按路由和候选指纹隔离。五分钟 `Current` 的尝试和 TTFT 各满 30 时用短窗；
  不足且无失败才可整份改用达标 `Support`，绝不相加。仅在 UTC 五分钟边界复用成功读到的 settled 格，
  最多一小时、12 格、65536 行。缺格不补，实例重启重新积累，PG 读取失败的分钟只用 live。
  合格短窗优先定比较锚；无短窗合格者才用支持样本定锚。
  历史不喂给事件判定、不代替即时健康；仅由历史变化触发的路由刷新继承事件，不推进恢复时钟。
- 静态全集共享一个缓存域环；按 Primary 非空选 Primary，否则选 Explore，顺时针查本档首个有效域。
  显式亲和不改变主动探索抽样：有主档时至多一个中奖样本先试，再首选域主档、其余主档、未试探索、降级；
  无主档时先在探索内应用亲和或合格前缀，再降级。硬钉跨档精确过滤。软域会随新版虚节点位置重新映射，
  `CacheAffinityHash`、槽位和硬绑定身份不变。`FirstRouteReason()` 取成功预留的首派片段，不由推进后的游标推断。
- 首次派发可用 `ReserveFirst(plan, first)`：与 `ReserveAttempt` 共用 `reserveOnView` 的
  候选门、占槽与装配，**调度器不等待**。`Busy` 只报告全部其它门已过、正上限本地或集群
  并发拒绝的失败扫描；CAS 竞争至多重试一次，单纯失手不算满。`Prefer` 只在首选档的首选域有
  容量拒绝且同域同档无可用账号时停止溢出并报告 `PreferredBusy`；试选探索可被订阅但不能独立触发宽限。
  `Preferred` 只报告成功命中该域该档。`Pin` 优先，按账号、指纹、身份代际 K 在占槽前精确过滤。有效钉选连续 CAS 失手
  但仍有余量时只报 `Contended`（可重试，不是陈旧绑定，也不订阅）。
  `CanonicalClass()` 取实际命中的桶，`BindingOnly()` 仅在
  冷路径检查三条车道是否都必须查绑定（未知凭据仍 fail-closed）。
- 快扫不传 `Watch`；冷扫由 proxy 传已占等待名额的 `admission.Ticket`，订阅后须建新计划复查，
  任何出口均由调用方关闭票据。失败扫描不消耗 ordinal，不回卷游标。成功后普通重试用
  `ReserveAttempt` 继续遍历，`ReservePrevious` 仅对上次成功预留的候选按当前视图复核并重新占槽，
  两者共用原计划的尝试预算。`sharedRuntime.availability` 随并发计数跨重载共享；幂等 Release 必须
  **先还会话、再减并发、最后 Released**，无等待者只读一个原子指针。
- `account-conc-sync` 同步上轮成功上报的正值账号：归零或消失后在原 pipeline 补一次 0，失败冻结旧视图、下轮重试。成功发布后用前后两轮的 ID 并集定位资源，按当前静态叶的并发上限、实例数、新视图和本地在途数限量唤醒（含首轮、同值轮及归零条目消失）。N=1 和条目缺失时恢复完整本地上限。已发出但尚未重试的提示（含释放提示）也占一份通知预算。`FirstReservation.Grant` 在命中或确认仍满时清空，由调用方结清该提示；未使用则由调用方转交。视图自然过期不唤醒，故同步故障时等待者仍可能超时。
- `Selection`（`selection.go`）提供选中账号的只读视图。`Handle` 指向私有 `*selection`，
  公开契约的所有副本共享同一份内联 `leaseToken`。私有包装不可复制，`lease.acc == nil`
  表示无租约。`Release` 只在首次 CAS 成功后归还会话，再减原账号的并发计数。Codex 相关：
  - 槽位路径：`IdentityFor(first)` 取槽位会话身份（`first` = `!AnalyzeConversationInput(payload).FollowUp()`；
    `Sink=nil`、`Turn.State=""`，不带也不捕获 turn-state）；`StepIdentity()` 仅在成功取到
    usage 且上游连接已归还后调用一次；
  - 会话路径：`Conversation`（凭据能力收窄后的 `Execution.Conversation`）、
    `CacheDomain`（生效缓存域，私有域 = `private:<账号ID>`）、`InstallationID`。
- 槽位池：`identity_pool.go`（`claimCodexSession`、上界 `maxIdentityPoolSlots` 1024）；
  跨实例账号并发视图：`concsync.go`；槽位会话续期 worker：`slot_session_worker.go`
  （每 1h 一个 tick、每批 ≤ `identitypool.SlotSessionBatch`（1000）、**整个 tick 一个
  2s 预算**、只收集 `installationID != ""` 的池；`tick(ctx)` 可直调，不用 sleep）。
  空 tick（没有可续期的池）也记 `last_tick_ok=true` 并清计数——否则无 codex 池的部署
  在 `/ops/workers` 上永久红灯（红灯该表示"续期坏了"）。
- 槽位会话（spec platform-session-sticky-slots）：`Config.SlotSessions` 由组合根注入，
  `buildIdentityPools` 只把它当**参数**下传给 `identitypool.Sync/Resize`（池不持有它、
  `Pool/Session/Spec` 布局 golden 不变）。store 预算**一个 publisher.mu 临界区一个**：
  `reloadLocked` 在入口派生一次 `batchStageTimeout`（无期限时），invalidate 批透传它
  已有的那一个；失败走 `slotSessionFailed`（按账号 1/min），退化账号一次性 warn。
- `PreferPrefix` 仅在未开始遍历且无显式亲和、无会话标识的 Responses 计划上接受一次提示。
  哈希只在私有计划中保存，不改 `Identity()`，不启用缓存域分段和 `Preferred` / `PreferredBusy`。
  编译器在装配三条车道时折叠 `prefixEligible`。非空 Responses 路由的全部候选都必须有指纹、
  凭据类型有效且属静态或 Codex 通道。任一车道含 BPS 即保留原顺序，槽位仍可接受提示。
  仅已验证且合格、无 Primary、有多个有效 Explore 候选的计划会前置一个账号。以哈希与总权重
  乘积的高 64 位查原累计表，首选与原样本不同时先尝试首选，再接原样本及完整尾部。
  游标按片段去重，不依赖有限尝试历史；忙、冷却、放弃或重试均不重扫首选。构造时已指定 `Execution.HasAffinity`
  的计划即使哈希为零或域环不可用也不接受前缀提示。
  默认模型桶按请求投影时，映射前后同名共用质量键，异名分别计算。
- 槽位认领只在成功预留后执行。显式 `HasAffinity` 按 `Execution.AffinityHash` 经 `ClaimAffine` 环扫一周，
  全忙再 `Claim` 接住刚归还的会话。前缀提示只 `TryClaimSlot` 一次，失手立即 `Claim`。
  其它请求直接 `Claim`。普通轮转仍全忙才退临时身份。

## 关键不变量

- 已发布快照只能 copy-modify-Store；disabled 账号不得被在途事件复活。
- 选号路径 100% 本地判定、**零 Redis**（Redis 只被后台 worker 读写：concsync 每 tick 一条
  pipeline、runtime-health 健康同步、slot-session-touch 每小时一批 `Touch`；池构建/`Sync`/
  `Resize` 也在控制面读一次 store）；零 DB、快路径零每请求锁。只有冷扫注册和有等待者时的
  通知才短锁本地队列元数据，绝不持锁选号。
- 预留分配上限：`conversation_selection_test.go` 的 `TestReserveConversationNoNewAllocs`
  钉住 `NewAttemptPlan + ReserveAttempt + Release` ≤ `reserveConversationBaseAllocs`
  （BASE 实测 5 次分配），带不带 `Conversation` 都不得超过（C3-15）。
- `Eligibility` 按值绑定 `Scope`（模板范围）与 `Required`（正向传输能力集），零值不限制。
  `newSnapshotStatic` 从 `planKey` 覆盖的凭据类型和上游配置经 `domain.TransportFor` 一次派生供给；
  `planKeyManagedFiles` 独立记录模板安全性与账号 URL 继承，覆盖值即使相同也要换叶。
  `reserveOnView` 在**当前叶通过 planKey 围栏后、默认桶模型投影与动态门前**先判断模板范围，再做
  能力子集判断，不按协议分支、不另建桶。钉选过滤后非空且全部已核实在范围外才返回
  `api.ErrTemplateExcluded`；范围内非空且均已核实缺能力才返回 `api.ErrTransportUnsupported`；
  过期叶、空扫描、可兼容但忙/冷却或已有预留（含已放弃）都不能推断。证据只属于当次扫描。
  拒选不写 LastUsedAt、不订阅、不占尝试预算和 ordinal、不覆盖 `CurrentAttempt`。
- `Selection.Conversation=true` 时 `reserveOnView` **不认领** Codex 槽位：槽位池
  无占用、无推进，`IdentityFor` 返回零值。会话路径的身份由 SDK 会话簿合成，所以
  installation 只能从 `Selection.InstallationID` 取，不得复用 `IdentityFor`（零值语义是
  “匿名”，复用会静默变成不带身份）。
- **`Selection.Conversation = Execution.Conversation ∧ 凭据面可参与会话簿`**
  （`credential.SupportsConversationBook` ⇒ face == Codex 后端面）。收窄只发生在 codex
  通道：非 codex 类型保持计划原值。后果是 siwc **恒认领**槽位——它带对话标识时也不能走
  会话簿（平台面 + `WithConversation` 会被 SDK 拒绝）。此时有显式粘性键走
  `ClaimAffine(hash)`，无键走旋转游标 `Claim`。无对话标识时也可接受前缀提示。
- `cacheDomain` / `installationID` 在快照构建期（`newSnapshotStatic`）一次定型，**仅 Codex
  凭据**填，非 Codex 为空；预留只做字段拷贝（私有域拼接放进预留会每次分配）。源字段已在
  静态键里，换值即换叶子。
- `MaxConcurrency=0`（无池）时预留不 panic，按现状零身份。
- `InvalidateTargets` 在一次 `publisher.mu` 临界区内解析本地轮转账号的组归属，
  与显式组一起交给 `invalidateGroupsLocked` 排序去重、装载和暂存。**有 pending 就只读
  pending**，账号缺席也不回查旧视图。轮转走现有去抖器，陈旧失效判决仍同步调
  `InvalidateAccount`；组装载后由编译车道发布配对视图。
- **载荷摘要与静态代际随租借冻结**：预留时从当前叶取 `curAv.payload.payloadDigest`，
  并取同一视图 `v.static.Generation()`（不是计划代际，也不是可单独刷新的决策代际）。
  `Handle.Credential()` **只读冻结的 `CredentialDigest` 和 `CredentialGeneration`**，
  绝不再读 `accountSnapshot.static`——认领之后组重载可能把叶换掉，现读会让"凭据内容"
  与"这份内容属于哪一版"分属两代（SDK 会按旧摘要复用条目、旧 AT 继续出网）。
  代际只在本实例同一正 K 内比较；零代际或零摘要表示无序。
  amd64 上公开契约 264B、私有包装 352B，稳态 `Select` 为 2 allocs/op、368 B/op。
  `selection_contract_test.go` 按相等断言守住尺寸和分配预算，`-race` 仅豁免精确 B/op。
  空 OAuth 三元组也会在建快照时计算摘要。零值或分离句柄返回零值摘要。
  静态读闭包门把该读点登记为
  `$S.payload.payloadDigest`（derived：读的是已折叠的摘要，不是凭据原文）。
  门禁：`TestSelectionCredentialUsesFrozenPayloadDigest`、
  `TestCredentialDigestChangesOnATOnlyRotation`、`TestStaticReadClosureCoversEveryConsumerPath`。
- **健康判决由 Redis 原子确认，唯一读面是 `RuntimeHealth.view`**。写成功返回前按记录版本发布（已被更新判决覆盖除外），不能按调用参数推算 Redis 实际截止/TTL；按账号分片 copy-modify-Store，发布锁内不做 IO。`Sync` 每 500ms 分批复核活动、墓碑和本地键，观察到缺失用批读代际排序，活记录只用自己的代际。`Stats.generation` 是完整成功一轮的**起始**水位，非最后写入版本；无关写入不阻断发布。`run_id` 与 `c3api:health:epoch` 一起区分重启和同进程重置，旧回执不能反向切换世代。
- **探针只处理当前 epoch 的 `PROBING`**。同一运行期的 OPEN/RETRY_AFTER 经 Redis 确认自然过期即清除，不靠本地墙钟提前放行；**重启丢失**的键才按原截止保留，到期由 Sync 转 PROBING，直至观察到新记录或明确清除。`ClearAccount` 即使命中零条也写 30s 账号墓碑；漏掉全部清除证据的旧运行期保留键仍需再次清除。
  活动 ZSET 缺项本身不能清除仍在的 HASH；同账号、当前完整 epoch 且 `记录代际 < 账号墓碑代际 ≤ 全局代际` 才能覆盖它。写入时视其为缺失；Sync 用整轮证据（含补读），在发布锁外每批最多 100 条复核并删除仍未入索引且五字段未变的记录，不截断总数。
  选主前和拨号前都要核对发布视图的完整 epoch（`run_id` + token），在途写回仍走 Lua CAS。旧 epoch 的保留键不探测、不放行。
  选号门要求 `EffectiveState == StateReady`。任何同步写面都不得直接创建 PROBING：
  探针环是**可选组件**（可能没 `Start`、`rendezvous` 没选到本实例、`permit` 饥饿、或返回
  `ErrProbeStaleRevision`）。人工恢复正是因为写了通配 PROBING 而把账号永久禁用过。
- **「无记录」与「READY」在选号语义上等价**（`EffectiveState` 把查不到的键当
  READY）。恢复/清除类动作因此只需「清空」，不需要写一条"更好"的记录。
- 健康键固定 `account:quality:identity:revision`：只有 quality 可取 `*`（同指纹 I、
  同代际 K 的所有路由），身份必须具体。Sync 跳过无法解析的索引成员，不读其内容、
  不回收，故无效索引可能残留。合法键的记录必须有规范正十进制的绝对截止 `until`，
  坏记录冻结整轮；补拉不延长截止无效或已到期的记录。有效记录的截止与 Redis PTTL
  分别取最大值，防止跨实例时钟偏差缩短冷却（上限 31d）。
- **代际符号门禁（`generation_symbol_gate_test.go`）是「新增即失败」的相等断言**：全枚举面
  （`scanDirs`）任何一处新增 C 字段读取（`LifecycleRevision`/`ExpectedRevision`/
  `MaxLifecycleRevision`）都必须**有意**登记到 `cReadWhitelist`（`dir/file#func` +
  前置条件/回显/水位 的理由）；在途包（`inFlightDirs`）的 C 读取只能等于
  `cReadsAllowedInFlight`（编译水位）。条目变陈旧（读取被修掉）同样红——收缩也要显式改常量。
  新增 service/repository 侧的 C 读（如导入面的复活 CAS 令牌）漏登记 = CI 红，不是"门禁太严"。

- **新格式若可作「上游目标」，必须同时登记 `formatSpecs`**（`routing_compiler_support.go`）：
  该表是「格式 ⇒ caller kind + 上游动作」的唯一派发表，编译车道按它的 `operation` 扇出
  route class，选号时 `RouteRefFor` 也按它填 `OperationTag`。缺条目 ⇒ 该格式不编译任何路由、
  且 `Scheduler.NewAttemptPlan` 因 `OperationTag == ""` 恒返 `ErrFormatUnavailable`（404）。
  先例：`chat_to_gemini` 的 gemini 目标 —— `{callerKind: CallerConverted, operation: OpGeminiGenerate}`
  （`callerKind` 是**编译身份**的一部分：它同时喂 `QualityClassID` 的 caller 输入，
  **不是**「有没有直通车道」的判据。gemini 有原生直通 caller（proxy 的
  `geminiNativeCaller`），但 spec §5.2 冻结「不加新 CallerCategory」⇒ 直通车道与转换
  车道记同一类，车道差异只在日志字段 `gemini_lane=native|converted`；proxy 的
  `geminiNativeBaseOutcome` 与本表逐字一致，`TestGeminiLaneIdentityUnchanged` 遍历
  12 方向钉住）。

## 边界

- 会话簿（Redis 共享的对话身份）在 SDK 与 proxy，不在本包；本包只给出“是否走会话路径”
  与账号级事实。`Conversation` 由 proxy 入口置位（`rm.hasConv && p.conversations != nil`：
  会话簿为 nil 时回到槽位路径，避免匿名身份）。
- 出口的值类型来自 `pkg/egressapi`（快照解析成 `*egressapi.Client` 指针）；连接的
  持有者是 `pkg/egress.Pool`（实现），本包只经**消费方端口** `EgressPool`
  （`Config.Egress`，四方法）拿到它，回收在快照 reconcile。**本包不得直接 import
  `pkg/egress`**（硬规则）。出口解析只有一处：`egressClientFor`——未绑定账号 + 未接
  池 ⇒ 直连兜底（默认传输），绑定账号 + 未接池 ⇒ 装载期 `ErrEgressNotWired`，绝不
  静默退化成直连。

## 验证

```bash
go test ./internal/scheduler/ -count=1
go test -race -count=3 -run 'Admission|TestSelectConcurrentCASRace|TestReleaseFreesSession' ./internal/scheduler/
go test ./internal/scheduler/ -run 'TestConversationSkipsSlotClaim|TestReserveConversationNoNewAllocs' -count=1
# 槽位会话 / SIWC 收窄 / 亲和 / 续期 worker（spec platform-session-sticky-slots）
go test ./internal/scheduler/ -run 'TestSIWCSelectionNarrowedToSlotPath|TestAffinity|TestSlotSession|TestUnknownInstallation' -count=1 -v
# 续期 worker 的两条硬判据：分批（K=1024 ⇒ 恰 1000+24）与空 tick 记 ok
go test ./internal/scheduler/ -run 'TestSlotSessionWorkerSplitsAndWarnsMissing|TestSlotSessionWorkerEmptyTickIsOk' -count=1 -v
# 轮转传播：冻结的载荷摘要（V1/V2）+ 组重载扇出预算（V11）
go test ./internal/scheduler/ -run 'TestSelectionCredentialUsesFrozenPayloadDigest|TestCredentialDigestChangesOnATOnlyRotation|TestRotationFanoutBudget' -count=1 -v
go test ./internal/scheduler/ -run XXX -bench 'BenchmarkSelect5000Accounts|BenchmarkPayloadKeyOf|BenchmarkInvalidateGroupsStage/M1_A60' -benchmem -count=1
```
