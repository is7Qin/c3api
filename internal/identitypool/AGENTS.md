# internal/identitypool — codex 会话池（账号级 K 会话）

> 根 `AGENTS.md` 覆盖项目级约定；`internal/AGENTS.md` 是分层地图。

## 职责

一个会话 = 一条上游线程的完整生命周期（installation / thread / window 计数 / 连接身份）。
身份不再是客户端的构造期配置，而是**请求数据**：池把会话摊开成 `Identity` 交给一次调用。

## 并发模型（关键，别改成 channel/mutex）

- 认领 = **旋转游标 + 逐槽 CAS**；归还 = `Store(false)`。**无 channel、无 mutex、请求路径零每请求锁**。
- 会话状态字段是**普通字段**：`busy` 独占保证租借期内只有一个读者/写者，所以不再套 atomic。
- ⇒ **租借之外可读的字段必须不可变**：轮换策略属于池的构造参数，`policy` 只是建会话时抄下的
  只读副本。`Resize` **不写**已发布的会话（容量变化只迁移会话指针；策略变化开新会话并回收旧线程）。
  兜底临时身份也只读池字段，不读 slot。

## 导出面纪律

**不导出任何可写状态。** `Session` 的所有字段不导出，对外只有生命周期方法（`Step` / `Release`）
与只读派生值（`Key` / `Thread` / `Policy` / `Busy`）。**没有** `SetBusy` / `Slots()` 之类写入口
——独占协议只能经 `Claim` / `Release`，调用方无法在 API 层绕过。

## 槽位会话（spec platform-session-sticky-slots）

- **端口即别名**：`SlotSessionStore` / `SlotKey` / `SlotSession` 是 `sdkbridge`（⇒
  `codexsdk`）类型的别名——本包是会话生命周期的所有者，所以装配面只说本包的拼写。
- `NewSession(installationID, sessionID, policy)`：sessionID 为空 ⇒ SDK 生成本地随机
  **持久** session（降级路径与 r8 之前逐字等价）。有效 session 恒非空 ⇒ 连接键
  （`installation|session|thread`）与平台面两个头从不缺席。
- `Sync/Resize` 收 `(ctx, store, onFail)` 三个**参数**（不进 `Pool` 布局）：
  - `Sync` 复用路径**零 store 调用**；`Resize` 只对**未复用**位次批量 `GetOrCreateBatch`
    （≤1000 键/批、整批一个 ctx 预算）。
  - `store == nil` 或 `installationID == ""` ⇒ 连调用都不发（空 installation 在 SDK 侧
    是 fail-closed 的 `ErrSlotKeyEmpty`）；**这一条也是 r8 之前分配形态的守卫**：
    `TestPoolBuildAllocCeilings` 的 58/7170 只在无 store 快路径上成立。
  - 失败 = 该批整批降级为本地随机 session + 逐槽位回调（限频与文案在调度器），不重试。
- `ClaimAffine(hash)`：从 `hash % K` 起逐槽 CAS；全忙返回 nil（调用方顺延到 `Claim` 或
  临时身份）。请求路径仍是 0 Redis / 0 alloc。
- 调度器侧的续期 worker 在 `internal/scheduler/slot_session_worker.go`（本包不跑循环）。

## 与调度器的三处缝

`Spec`（构造参数）、`Pool.Claim`（领取）、`Reclaimer`（锁内只收集退役）。
池**不知道**账号配置、出口 client、资源批次——那些属调度器的 `poolReclaim`；池只知道
"某账号某线程该退役了"。

## 验证

```bash
go test ./internal/identitypool/ -count=1
# 槽位会话 + 亲和（spec platform-session-sticky-slots）
go test ./internal/identitypool/ -run 'TestSlotSession|TestClaimAffine|TestEmptyInstallation' -count=1 -v
go test ./internal/identitypool/ -run 'TestPoolBuildAllocCeilings|TestPoolBuildWithStoreAllocCeilings' -count=1 -v
go test -tags perf -p 1 -timeout 20m -run '^TestPoolBuildPerSessionCost$' ./internal/identitypool -count=1 -v
```

建池**耗时**判据（`TestPoolBuildPerSessionCost`）在 `//go:build perf` 后面：默认遍只判与负载无关的
分配/字节上界（`TestPoolBuildAllocCeilings`），耗时门必须 `-p 1` 单跑（`scripts/test.sh` 末尾那一行
已经这么做），判据是「每会话成本与 K 无关（比值 ≤2）」+ 6 µs/session 的量级 tripwire。
