# pkg/sserelay — SSE 中继（池化 + 逐帧解析 + 增量行读取）

> 根 `AGENTS.md` 覆盖项目级约定。

## 职责

| 文件 | 内容 |
|---|---|
| `relay.go` | `Relay` / `RelayWithReadCause` / `RelayWithResult`（同一个中继内核）、`Config` / `Event` / `InferEventName`、`FrameState` 和 `relay.emit`（帧排序和暂存） |
| `output.go` | `Output` / `NewOutput` / `OutputOptions` / `SetSSEHeaders` / `FlushWriter`、批写、真实交付和写保护 |
| `payload.go` | `PayloadError`（`Type`/`Message`/`Code`） / `AsPayloadError` |

## 帧回调顺序和读因

- 组帧 → `BeforeEvent` → 可选 `FailOnErrorPayload`（含 `OnLargeErrorPayload`）→ `ProcessFrame(Event, FrameState) ([]byte, FrameAction, error)` → `relay.emit`。未装 `ProcessFrame` 则仍走 `Mapper` → `OnEvent` → 普通写出；被 Mapper 丢弃也要采样原帧。`ProcessFrame` **取代**这两个回调，调用方负责映射、原帧采样和本帧动作；没有第二个暂存判据。所有切片只在本次回调内有效。
- `BeforeEvent`、载荷检查或 `ProcessFrame` 报错立刻停止，不消费该帧的返回字节、不释放暂存、不调 `Terminal`。干净 EOF 仍派发末行或缺空行片段（`Residual=true`），不替调用方判断协议完整性。正常 EOF 的 `Terminal` 在最后一次 drain 之后、停 watcher 之前调用，协议转换仍可按需补尾。
- `RelayResult.Err` 是主错。`ReadErr` 只认**实际消费**的直接非 EOF 读错，即使被取消或写错遮蔽。`Read(n>0, err)` 必须先处理数据；中途退出不能认领后缀错误。读前取消、本地行长/前导上限、写错和回调错误都不是读因。`RelayWithReadCause` 的第二值仍是旧的被遮蔽读路径投影（含本地保护），不能拿 `ReadErr` 替换。
- `PayloadIntercepted` 只在 `FailOnErrorPayload` 实际截走当前帧时置位；reader、writer 或任一回调返回同型 `PayloadError` 都不算。

## 前导帧动作和上限

`FrameState` 为按值的帧前快照。`Phase` 表示排序阶段，不证明交付；`Pending` 表示有不能提前给出的帧。协议、展示资格与业务语义归调用方，不在本包解析。`FrameState.FitsPrelude(n)` 检查当前槽；调用方只保留前缀计数时，用同一判据 `FitsPrelude(frames, used, n)` 检查再加一帧，不依赖槽是否已释放。

- `Drop` 和空输出不写、不占槽。前导动作遇纯注释只转 `Output.Heartbeat()`，不改阶段、不占槽；普通 `Write`（含转换和未装策略）不改注释。`holdComment` 判据只有 `len(Event.Data) == 0 && len(Event.Event) == 0`；切片跨帧复用，不能判 nil。`id:`/`retry:`-only 和空值 `data:` 算注释，具名 `event:`-only 不算。
- `Holding` 中 `Hold` 复制暂存；`Publish` 同步按序写出槽和当前帧，非业务批次只显式 flush 一次，成功才进 `Published`。此后 `Hold` 是可合并的进度，最迟在下次可能阻塞的读、业务或可写错误组前排出；不是逐帧强刷。
- `Defer` 起当前和后续前导一起暂存，`Hold`/`Publish` 均不得越过它。按**映射后**长度用 `FitsPrelude` 共用 64 帧、256 KiB 上限，等于可用。可展示前导越界同步按序公开（大触发帧不扩槽），不计业务。含待决片段越界则丢未发片段、返回 `ErrPreludeLimit`，只有这条本地路径置 `RelayResult.PreludeLimit`；同名 reader、writer 或回调错误都不置位。
- `Write` / `WriteThrough` 释放所有暂存并进入 `Streaming`，之后不再暂存。`Write` 保留首业务即时刷新和后续批送；`WriteThrough` 还要求当前帧完整写出、flush 成功且未输掉写保护，才置 `RelayResult.Through`。既往业务正字节、成功进缓冲或 nil 错误都不是凭据。允许合法尾帧，后到写败和取消仍要处理。
- `hold` 由 relay goroutine 独占，只写有效范围 `slots[:frames]`；未获释放的片段在错误、取消、EOF 一律丢弃。每次清空时所有槽（含未用尾槽）总容量 **>64 KiB** 即清引用。槽按需扩容，预热后的暂存、复用和批写零分配。

## 写边界和生命周期

- `Output` 是唯一写者。`Output.State()` 在 `StopTimer` 汇合心跳后一次读取 `DeliveryNone < DeliveryEnvelope < DeliveryPrelude < DeliveryBusiness` 和真实写错。可能隐式写头前先保护信封，正字节以底层 writer 实际接受为准，不是客户端确认。心跳、Commit、合成错误组不晋升前导或业务。只有明确不支持 flush 的兼容 writer 允许按完整接受降级，真实 `FlushError` 不得吞掉。
- `writeBatch` 只持一次原写锁和连续写预算。前导切业务先排空 bufio、复核写权、合用一次 wire flush，不混写两个类别。`settleWireLocked` 按操作前缓冲 + 本次接受 − 操作后缓冲计算，含隐式 flush、部分写和失败路径。`DrainFlush`、心跳和 `WriteError` 都须先排已有类别。
- `OutputState.BusinessBytes` 只在 `settleWireLocked` 累加当前 `DeliveryBusiness` 段的正差；即使已交付业务，后续心跳或错误组也不计。`DownstreamIOError` 只记实际写或刷失败；`WriteBudgetClaimed` 只记 `endWriteLocked` 未收回 stamp。两者可并存；合成超期仍置 `WriteFailed`、`IOErr`，不算真实写错。三项只供观察，不参与写权或交付裁决。
- `WriteFrame` 的纯缓冲快路只适用于当前已是业务段、整帧放得下且累计仍低于阈值的续帧。只累加 bufio 接受量，不碰 wire 或交付状态；其余仍走同一换段、写保护和实际接受量结算。恰好填满缓冲不自动刷，恰好达到阈值则刷。
- `sealLocked` 在禁写的同一锁内发布 managed stop，锁外 `joinWatcher`。同时可见的外部取消不能抢过已发布的 stop；已认领的超时、已经进入的 setter 必须等到结束。仅 `WriteError` 自身最后一次真实 flush 成功时，期间的单纯外部取消不改变其 nil 返回；写入中或排前一段时失权不得继续，真实写错、超时认领和 panic 不能当成功。错误通知不产生 `Through`。
- 已成功 `WriteThrough` 后，空闲取消不能破坏 HTTP/1.1 最终 chunk；watcher 和下一次真实尾部写/刷竞争同一空闲令牌，正在阻塞的写仍须解阻。普通 relay 在收尾汇合 watcher；有 `WriteTimeout` 的 `Output` 从创建一直持有 watcher 到终写、`Finish` 或 `Release`，禁止另起 watcher 或按槽续期。归池前先汇合、读 `ReleaseAndReportDeadline` 返回的真实过期事实，归池后不再访问。
- 普通外置 `Output` 允许 `Ctx` 为空或与 relay 不同。首次读前 drain 在现有锁内借用不同的 relay 取消信号；批内换段、真实写和 flush 后必须同时保有两方写权。汇合普通 watcher 后随最终快照归还该信号。归还前 relay 已取消则该 Output 禁补写，即使不支持写期限；归还后才发生的 relay 取消不影响外置 owner。`ReleaseAndReportDeadline` 仍只报告实际设置成功的立即过期期限。带 `WriteTimeout` 的 relay 仍要求两者共用非空 `Done`。
- `WriteBoundedError` 是 relay 之后的冷终写，复用 `WriteError` 内核。已有连续写预算则仍由原 watcher 保护；普通输出只设一次不晚于存活期限和既有保护的写期限。只有本次确实安装、终写真正 flush 成功、写权及期限仍有效时才归还本次期限；空操作、失败或失权不得复活 wire。

## 不变量

- **`InferEventName` 与 `internal/protoconv` 共用**：缺名帧的事件名推断是同一份实现 + 回退全量解码。
  不要在别处写第二份。
- `readBuf.next` 只切行，`fill` 才读上游；跨 chunk 续片和读前 drain 在这里，改了要跑全量中继测试。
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
  零额外分配」读成「所有路径都零增长」。
- **`PayloadError.Code` 是上游声明的错误码**：取值是内层
  `error.code` 优先、缺失回退顶层 `code`（与 type/message 同一条回退口径），**不参与命中
  判定**（内层只有 code 的空对象仍判 nil——判据与 BASE 逐字一致）。本包**不持有任何码集**、
  也不把码换算成状态：查表与映射在 `internal/proxy`（经 `internal/sdkbridge` 转发 SDK 的
  `UpstreamStatusForCode`）。`RawJSON()` **恒不含 code**；只有网关直连 Responses 流式
  客户端错误写出面可从 `PayloadError` 取码，验证输入族后再构造信封。
- 本包只依赖 stdlib，**不依赖任何 `internal/*`**。

## 验证

```bash
go test ./pkg/sserelay/ -count=1
go test ./pkg/sserelay/ -run 'TestPayloadCode|TestAsPayloadError' -count=1
go test ./pkg/sserelay/ -run 'TestRelay(Prelude|Hold|Pending|Through)|TestProcessFrame|TestOutputBatch' -count=1
```
