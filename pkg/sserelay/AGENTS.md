# pkg/sserelay — SSE 中继（池化 + 逐帧解析 + inLine 续片状态机）

> 根 `AGENTS.md` 覆盖项目级约定。

## 职责

| 文件 | 内容 |
|---|---|
| `relay.go` | `Relay` / `Config` / `Event` / `OnEvent` / `InferEventName`（池化中继）+ `HoldPrelude`（前导帧暂存，见下「前导帧暂存」） |
| `output.go` | `Output` / `NewOutput` / `OutputOptions` / `SetSSEHeaders` / `FlushWriter` |
| `payload.go` | `PayloadError`（`Type`/`Message`/`Code`） / `AsPayloadError` |

## 帧回调顺序

`Config.BeforeEvent` 可选，组帧后、`FailOnErrorPayload` / `Mapper` / `OnEvent` / `HoldPrelude` 之前调用。返回错误立即终止：不消费该帧、不释放暂存、不补 `Terminal`。nil 或放行不改变旧顺序，Mapper drop 仍调用 `OnEvent`。所有回调只在调用期间借用切片；EOF 残帧也会到达回调，完整性与协议判据归调用方。

## 前导帧暂存（`Config.HoldPrelude`，spec `sse-predelivery-failover`）

`HoldPrelude func(Event) bool` 是**通用**缝：本层不解析协议语义，判据由调用方闭包提供
（Responses 车道 = `!sawContent && !terminalSeen`，复用 `OnEvent` 已维护的事实；本层
不做二次解析）。nil = 关闭（默认；写路径只多一次布尔判定，`TestRelayHoldOffZeroAllocs`
钉 `AllocsPerRun == 0`）。

- **调用点**：`flushFrame` 内 `OnEvent` 之后、写缓冲之前（`relay.emit`）。参数视图同
  `OnEvent`。**Mapper drop 帧（`out == nil`）不暂存、不写出、也不调判据**，仍触发 `OnEvent`。
  暂存的是 **Mapper 之后**的字节（`out`）。
- **暂存必须 copy**：`frame` / Mapper 返回值生命周期仅限本帧（根 `AGENTS.md` 反模式 #8）；
  `hold.stage` 逐槽复制到 `relayBufio` 自有缓冲，只按 `slots[:n]` 的顺序逐帧写出。
- **释放时机只有一处**：首个返回 false 的帧（含终态帧）⇒ 先按到达顺序写出暂存、再写当前
  帧；此后本流不再暂存（判据不再被调用）。**读错误 / 取消 / 写失败 / 干净 EOF 无 false 帧
  一律丢弃暂存**（`Relay` 在 `run()` 之后、`DrainFlush`/`Terminal` 之前 `hold.reset()`）；
  **禁止**在 EOF 处 flush 暂存——那会把零语义交付的失败写成业务帧（spec R2-C1：既失去换号
  资格，又让该跳从不可计费变可计费）。
- **纯注释帧判据唯一在 `holdComment`**：`len(Event.Data) == 0 && len(Event.Event) == 0`。
  切片跨帧复用（`data[:0]`/`event[:0]`），**必须用 len 而非 nil 判断**；只认 `data`/`event`
  两个字段，`id:`/`retry:`-only 等退化帧按本字面判据算注释（Responses 上游不产这类帧）。
  `event:`-only 帧（`len(Event) > 0`）**不算**注释、仍按判据暂存。**空值 `data:` 帧**
  （字段存在但值为空）同样被 `len` 判据按注释处理（W5 登记；Responses 上游不产这种帧）。
- **注释帧转心跳**：暂存期内的纯注释帧不暂存、也不原样转发，改写为 `Output.Heartbeat()`
  （`Interval<=0` 时也有保活）：只置 `Committed`、不计业务字节（不置
  `BusinessFrameSent`）；`Heartbeat()` 的错误按 relay 写失败返回（`finished`/`writeFailed`
  时它返回 nil，保持既有语义）。
- **暂存帧不写出 ⇒ 不置 `BusinessFrameSent`**。
- **分配代价**：槽按需增长，冷启动或扩容仍有分配；同一 owner 预热后暂存两帧再丢弃为
  **0 B / 0 allocs**（`TestRelayHoldReuse`）。64 个 delta 的 Responses 成功样本中，两帧暂存
  从 124 降至 120 allocs/op，与提前释放对照相同。`reset` 清空有效帧数和字节数，所有槽
  （含未用尾槽）总容量超过 64 KiB 即丢弃字节缓冲，避免大帧常驻池。
- **上限降级**：`holdMaxFrames`(64) / `holdMaxBytes`(256 KiB) 超限即按序写出已暂存帧 +
  **永久停用**暂存（降级为逐帧直写；代价是放弃本流换号资格），不得无界增长、不得重复
  下发前导帧。
- **注释帧不计 `holdMaxFrames`**（B4 登记）：纯注释帧不进 `stage`（不占暂存槽位、不占
  内存），每帧触发一次 `Output.Heartbeat()`（一次 write/flush）；因此「前导窗口」的帧数
  上界是**流预算**而不是 64 帧——64 帧上限只约束被暂存的非注释前导帧，别误以为它也
  覆盖注释帧形态。
- **并发/生命周期**：暂存状态 `relay.hold` 只由 relay goroutine 独占，**不新增锁**；写边界
  仍由 `Output` 既有互斥覆盖。`DrainFlush`/`Terminal` 收尾路径不参与暂存排序（暂存必已在
  EOF 前丢弃）；每次尝试独立 `Relay`/`Output`。

## 不变量

- **`InferEventName` 与 `internal/protoconv` 共用**：缺名帧的事件名推断是同一份实现 + 回退全量解码。
  不要在别处写第二份。
- **`inLine` 续片状态机**：跨 chunk 的事件行拼接在这里；改了要跑全量中继测试。
- **池化复用 buffer**，热路径零额外分配为目标。
- `OutputOptions.EmptyHeartbeat` 由调用方按客户端选择，每次取池都在启动定时器前赋值。
  默认 `: keepalive\n`，开启后只写 `\n\n`；定时和显式 `Heartbeat()` 共用同一写锁与
  `writeHeartbeatLocked`，先排空业务再独立 flush。心跳可置 `Committed`，不计
  `BusinessFrameSent`，不占首帧即时 flush。`interval<=0` 只关定时器，不禁显式心跳。
- **`PayloadError` 命中路径不是零增长**：新增 `Code` 字段让 `PayloadError` 结构体
  **32 → 48 B**（`unsafe.Sizeof` 实测；**+16 B/次分配**）。命中路径的每 op 增量 = 该路径上
  **发生尺寸增长的那几次**分配 × 16 B ⇒ **+32…+48 B/op**（实测 `Nested`/`Empty`/`Nested4K` **+32**、
  `TopLevelType`/`AzureMessageOnly`/`LargeHit` **+48**；以
  `BenchmarkAsPayloadErrorLargeHit` 为锚：8328 → 8376 B/op）。
  **分配事件数不变**（`TestAsPayloadErrorHitAllocs` 五档 BASE=HEAD=`2/3/3/4/5`）。
  **未命中路径仍是 0 B/0 allocs**（`TestAsPayloadErrorMissAllocs` 三例）——别把「热路径
  零额外分配」读成「命中路径也零增长」。
- **`PayloadError.Code` 是上游声明的错误码**：取值是内层
  `error.code` 优先、缺失回退顶层 `code`（与 type/message 同一条回退口径），**不参与命中
  判定**（内层只有 code 的空对象仍判 nil——判据与 BASE 逐字一致）。本包**不持有任何码集**、
  也不把码换算成状态：查表与映射在 `internal/proxy`（经 `internal/sdkbridge` 转发 SDK 的
  `UpstreamStatusForCode`）。`RawJSON()` **恒不含 code**；只有网关直连 Responses 流式
  客户端错误写出面可从 `PayloadError` 取码，验证输入族后再构造信封。
- 本包只依赖 stdlib（`bufio` / `bytes` / `context` / `encoding/json` / `errors` / `fmt` / `io` /
  `net/http` / `sync` / `time`），**不依赖任何 `internal/*`**。

## 验证

```bash
go test ./pkg/sserelay/ -count=1
go test ./pkg/sserelay/ -run 'TestPayloadCode|TestAsPayloadError' -count=1
go test ./pkg/sserelay/ -run 'TestRelayHold' -count=1   # 前导帧暂存 + hold 关闭零分配门禁
```
