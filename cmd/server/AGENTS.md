# cmd/server — 组合根

> 根 `AGENTS.md` 覆盖项目级约定；`internal/AGENTS.md` 是分层地图。本文件只讲
> 装配边界（`main.go` + `wiring_*.go`）。

## 职责 / 入口

- 装配分 6 个阶段（`wiring_{infra,health,notify,billing,codex,run}.go`，每文件一个
  构造函数），只允许"后阶段依赖前阶段"；`main.go` 只剩 flag/config/两个 protoconv
  sink/`run(ctx)`，配置 → PG/Redis/worker → repository → service → handler/router →
  HTTP/WS → 优雅退出这条链由阶段顺序表达。
- 阶段 2–5 **不再收整个 `*xxxFace`**，而是各收一个窄结构（`healthDeps` /
  `notifyDeps` / `billingDeps` / `codexDeps`）：字段集就是本阶段真实读到的字段，
  在 `main.go` 的调用点一行行投影出来。新增 infra 产物**默认对所有阶段不可见**，
  要让它可见必须改窄结构（`stage_deps_test` 会钉住字段数）。
- 唯一允许的前向引用是 `infraFace.supplierSnap`（billing 阶段写入、retention 回调
  运行期读）。窄结构里它必须是 `supplierSnapshotSlot`（保存字段地址）而不是
  `*SupplierSnapshot`：按值投影会在 billing 之前拷贝到 nil，磁盘满是保护静默失效。
  其余符号不许晚绑定，禁止服务定位器/聚合根。
- `defer` 只留在 `main`/`run` 这一层（阶段函数零 defer）：阶段返回后仍持有句柄，
  只有进程级生命周期能保证"最后一步释放"。
- 探测装配：`accountprobe.New(clients, egressPool, accountprobe.Options{PatchWarn: proxy.PatchWarnFunc(log)})` 只传执行依赖（aiclient Factory + 出口池）与一个**可选观测 seam**；准入（4+16）与 30s 总期限在 `internal/service`，不在本层创建 prober 超时/信号量。`PatchWarn` 是 request_patch body sjson 残余失败的唯一观测注入点：`proxy.PatchWarnFunc(log)` 与 HTTP/WS 面同一份固定文案 + 同一张 `template_id+format` 1min 限频表，probe 包因此仍不 import logx、不写日志；`cmd/server/probe_wiring_test.go` 钉住该装配（整包 `accountprobe.New(` 恰 1 次），改写法须同步。
- 依赖显式顺序构造；禁止事后 `Set*` 回填（构造环结构性消除）。
- worker 注册序 = 反序排空序；改顺序前读注释。槽位会话续期 worker（`slotSessions`）
  紧跟 `accConcSync` 登记（同为"周期 Redis 动作"段）：注册更晚 ⇒ 停机更早，续期是幂等
  周期动作、无排空义务。它**不可缺席**（store 未装配时 worker 自身 `Start` 空转），
  因此可缺席槽数量不变。
- 槽位会话存储：`sdkbridge.NewSlotSessionStore(d.rdb)` 在 `scheduler.New` **之前**构造，
  经 `scheduler.Config.SlotSessions` 注入；同一个实例也交给续期 worker
  （`scheduler.NewSlotSessionWorker`，在 `newHealthFace` 末尾构造）。TTL 取 SDK 的
  `StoreSlotSessionTTL`（24h）、续期周期 1h——两者都不是配置键。
- Codex 会话簿：`convBook := codexsdk.NewConversationBook(redisstore.New(rdb))` 恒构造（与
  续接 store 同一个 `rdb`，连接池生命周期归 redisx），经 `proxy.Deps.Conversations` 注入；
  `convW := proxy.NewConversationWorker(convBook, log, …)` 在 `managedWorkers` 里紧跟
  `contBindW`（`worker_order_test` 断言紧邻），反向停机时在 rec/errlogW 之前最后 Flush。
  其 `Stats()` 经 `statsProviders` 进 `/api/admin/ops/workers`（`ops_stats_wiring_test`）。

## 不变量

- 不在本层做业务判定/上游错误分类；错误归一在 service/probe/handler。
- 日志只经 `pkg/logx`；常驻 goroutine 只经 `internal/worker`。
- 生成物 `go:embed dist` 只由构建脚本更新；不手改。
- 关闭路径必须使用 `context.WithoutCancel` 的边界与现有总 deadline 语义。

## 验证

```bash
go build ./...
go vet ./...
go test ./internal/service/ -run TestProbe -count=1
go test ./cmd/server/ -run 'TestSIWCWiring|TestCaptchaWiring|TestProbeWiring|TestCodexFailureChainWiring' -count=1
go test ./cmd/server/ -run 'TestDispatcherAppliesRotationGroups|TestTwoCodexInstancesConvergeAfterRotation' -count=1 -v
```

- **SIWC 登录适配器**：`SIWCLogin: sdkbridge.NewCodexSIWCLogin()` 与 `CodexLogin`/
  `BPSLogin` 并列在 billing 阶段的 `service.Deps` 字面量里（同一段注释解释"无服务端
  会话 ⇒ 只需协议面装配"）。漏接没有编译错误，只会让两个端点永久 503 +
  `Features()` 少一行 `siwc_login`；门禁 `TestSIWCWiring`（`cmd/server`，AST：
  构造函数恰一次 + `Deps.SIWCLogin` 必须直接接该调用，不得是变量/`nil`）。
- **BPS 适配器**：在 billing 阶段构造一次（failure handler 的 repos/sched/latch/pub/log
  都已就绪），经 `codexDeps.bps` 复用给数据面与探测；`bpsProber` 也在 `wiring_billing.go`
  内，**不得使用 `defer`**（关停链测试统计该文件的 defer）。
- **codex 轮转面装配**（`wiring_codex.go`，spec `credential-rotation-propagation`
  §N1/§N3/§N4）：`RotationDeps` 一次给齐**六件（五个业务依赖 + `Log`）**——
  `Store: repos.AccountExts`（满足 `sdkbridge.RotationStore` 的
  `WriteOAuthRotationCAS`）、`InvalidateSnapshot: sched.InvalidateAccount`、
  `GroupSource: repos.Accounts`、`Publisher: schedGroupPub{pub}`（**与失效链同一个
  notify.Publisher**）、`ReadPersistedCredential:
  repos.AccountExts.GetOwnedAccountCredential`、`Log: logger`。轮转成功后的传播链是
  **既有**的：`Change{Groups}` → 本包 `dispatcher.Apply` → `Accounts(gids,false)` →
  `Debouncer` → `InvalidateGroups`；本层**不新增**接收端接口/字段。
  **nil 语义按面分开**（缺任一项都没有编译错误，各自退化成不同的旧行为）：
  `Store` nil = **不回写**（轮转不落库）；`GroupSource`/`Publisher` 任一 nil =
  **不广播**（只失效本实例，别的实例拿着旧 AT 出网直到重启）；`Log` nil = 不记
  回写/组查询失败。两段预算也是装配契约：回写 2s、广播**独立** 1s（`rotateWriteback`
  里各自 `context.Background()+WithTimeout`，最坏 3s）。门禁：
  `TestTwoCodexInstancesConvergeAfterRotation`（两实例 + 真实 dispatcher/Debouncer +
  共享 fake store/upstream：A 轮转 → 广播 → B 组重载后用新 AT，且 B 零 refresh）、
  `TestDispatcherAppliesRotationGroups`（`notify.Change` 上无按账号的新字段）。
- **codex 失效链装配**（`wiring_codex.go`）：`FailureDeps` 里 `Invalidator: sched` +
  `WarnGate: warnGate` 排在 `Latch` **之前**，且 `Latch` / `Publisher` 必须**相邻**
  （Latch 在前）。这条顺序是契约而非风格：`internal/proxy` 的装配门
  （`TestProductionWiresFailureFenceDeps`）按整包源码扫描相邻子串
  `, Latch: latchStore, Publisher: schedGroupPub{pub}, }`，而 `wiring_billing.go` 的 BPS
  handler 有同样形状的字面量——字段漂到 `Publisher` 之后、或两字段被拆散，那条门会由
  BPS handler 继续满足（覆盖点静默漂走）。相邻性/序号由本包 `TestCodexFailureChainWiring`
  负责（`litKeyIndex(depLit,"Publisher") == litKeyIndex(depLit,"Latch")+1`）。
