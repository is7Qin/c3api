# internal/scheduler — 选号快照、预留与 Codex 槽位身份

> 根 `AGENTS.md` 覆盖项目级约定；`internal/AGENTS.md` 是分层地图。本文件只讲调度器
> 的入口、快照纪律与 Codex 相关的预留语义。

## 职责 / 入口

- 内存优先的账号调度：规则事件投递（`internal/rule` 的 typed Throttle/FailAccount）、
  预编译路由计划执行、账号并发槽、静态快照（`StaticView`）与出口解析。
- 选号入口：`NewAttemptPlan` / `NewAttemptPlanWithCacheAffinity`（`attempt_plan_reservation.go`）
  → `ReserveAttempt(plan)` 返回 `*Selection` + `Attempt`；proxy 失败转移靠计划推进。
- `Selection`（`scheduler.go`）：选中账号的只读视图 + 租约。Codex 相关：
  - 槽位路径：`IdentityFor(first)` 取槽位会话身份（`first` = `!AnalyzeConversationInput(payload).FollowUp()`；
    `Sink=nil`、`Turn.State=""`，不带也不捕获 turn-state）；`StepIdentity()` 仅在成功取到
    usage 且上游连接已归还后调用一次；
  - 会话路径：`Conversation`（= `AttemptPlanIdentity.Conversation`）、
    `CacheDomain`（生效缓存域，私有域 = `private:<账号ID>`）、`InstallationID`。
- 槽位池：`identity_pool.go`（`claimCodexSession`、上界 `maxIdentityPoolSlots` 1024）；
  跨实例账号并发视图：`concsync.go`。

## 关键不变量

- 已发布快照只能 copy-modify-Store；disabled 账号不得被在途事件复活。
- 选号路径 100% 本地判定、**零 Redis**（Redis 只被后台 worker 读写：concsync 每 tick 一条
  pipeline、runtime-health 健康同步）；零 DB、零每请求锁。
- 预留分配上限：`conversation_selection_test.go` 的 `TestReserveConversationNoNewAllocs`
  钉住 `NewAttemptPlan + ReserveAttempt + Release` ≤ `reserveConversationBaseAllocs`
  （BASE 实测 5 次分配），带不带 `Conversation` 都不得超过（C3-15）。
- `AttemptPlanIdentity.Conversation=true` 时 `reserveOnView` **不认领** Codex 槽位：槽位池
  无占用、无推进，`IdentityFor` 返回零值。会话路径的身份由 SDK 会话簿合成，所以
  installation 只能从 `Selection.InstallationID` 取，不得复用 `IdentityFor`（零值语义是
  “匿名”，复用会静默变成不带身份）。
- `cacheDomain` / `installationID` 在快照构建期（`newSnapshotStatic`）一次定型，**仅 Codex
  凭据**填，非 Codex 为空；预留只做字段拷贝（私有域拼接放进预留会每次分配）。源字段已在
  静态键里，换值即换叶子。
- `MaxConcurrency=0`（无池）时预留不 panic，按现状零身份。
- **健康面里 `PROBING` 只能由 Sync 的保留转换产出**（OPEN/RETRY_AFTER 自然到期），
  任何同步写面都不得直接创建它。选号门要求 `EffectiveState == StateReady`，而
  PROBING 的离开条件完全在探针环手里——探针环是**可选组件**（可能没 `Start`、
  `rendezvous` 没选到本实例、`permit` 饥饿、或返回 `ErrProbeStaleRevision`）。
  一旦某个同步写面能造出 PROBING，「该写面是否生效」就绑死在一个可选项上，形成
  无界等待。人工恢复正是因为写了通配 PROBING 而把账号永久禁用过。
- **「无记录」与「READY」在选号语义上等价**（`EffectiveState` 把查不到的键当
  READY）。恢复/清除类动作因此只需「清空」，不需要写一条"更好"的记录。
- `identityAny`（`"*"`）只是 `EffectiveState` 枚举通配组合用的常量；写入面仅剩
  Sync 保留转换。规则引擎的 throttle 永远写具体指纹。
- **代际符号门禁（`generation_symbol_gate_test.go`）是「新增即失败」的相等断言**：全枚举面
  （`scanDirs`）任何一处新增 C 字段读取（`LifecycleRevision`/`ExpectedRevision`/
  `MaxLifecycleRevision`）都必须**有意**登记到 `cReadWhitelist`（`dir/file#func` +
  前置条件/回显/水位 的理由）；在途包（`inFlightDirs`）的 C 读取只能等于
  `cReadsAllowedInFlight`（编译水位）。条目变陈旧（读取被修掉）同样红——收缩也要显式改常量。
  新增 service/repository 侧的 C 读（如导入面的复活 CAS 令牌）漏登记 = CI 红，不是"门禁太严"。

- **新格式若可作「上游目标」，必须同时登记 `formatSpecs`**（`routing_compiler_support.go`）：
  该表是「格式 ⇒ caller kind + 上游动作」的唯一派发表，编译车道按它的 `operation` 扇出
  route class，选号时 `RouteRefFor` 也按它填 `OperationTag`。缺条目 ⇒ 该格式不编译任何路由、
  且 `selectSessionForView` 因 `OperationTag == ""` 恒返 `ErrFormatUnavailable`（404）。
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
go test ./internal/scheduler/ -run 'TestConversationSkipsSlotClaim|TestReserveConversationNoNewAllocs' -count=1
```
