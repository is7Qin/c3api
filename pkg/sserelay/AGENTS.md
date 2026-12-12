# pkg/sserelay — SSE 中继（池化 + 逐帧解析 + inLine 续片状态机）

> 根 `AGENTS.md` 覆盖项目级约定。

## 职责

| 文件 | 内容 |
|---|---|
| `relay.go` | `Relay` / `Config` / `Event` / `OnEvent` / `InferEventName`（池化中继） |
| `output.go` | `Output` / `NewOutput` / `OutputOptions` / `SetSSEHeaders` / `FlushWriter` |
| `payload.go` | `PayloadError`（`Type`/`Message`/`Code`） / `AsPayloadError` |

## 不变量

- **`InferEventName` 与 `internal/protoconv` 共用**：缺名帧的事件名推断是同一份实现 + 回退全量解码。
  不要在别处写第二份。
- **`inLine` 续片状态机**：跨 chunk 的事件行拼接在这里；改了要跑全量中继测试。
- **池化复用 buffer**，热路径零额外分配为目标。
- **`PayloadError` 命中路径不是零增长**：新增 `Code` 字段让 `PayloadError` 结构体
  **32 → 48 B**（`unsafe.Sizeof` 实测；**+16 B/次分配**）。命中路径的每 op 增量 = 该路径上
  **发生尺寸增长的那几次**分配 × 16 B ⇒ **+32…+48 B/op**（实测 `Nested`/`Empty`/`Nested4K` **+32**、
  `TopLevelType`/`AzureMessageOnly`/`LargeHit` **+48**；以
  `BenchmarkAsPayloadErrorLargeHit` 为锚：8328 → 8376 B/op）。
  **分配事件数不变**（`TestAsPayloadErrorHitAllocs` 五档 BASE=HEAD=`2/3/3/4/5`）。
  **未命中路径仍是 0 B/0 allocs**（`TestAsPayloadErrorMissAllocs` 三例）——别把「热路径
  零额外分配」读成「命中路径也零增长」。
- **`PayloadError.Code` 只服务网关侧归类**（spec `inband-input-error-kind`）：取值是内层
  `error.code` 优先、缺失回退顶层 `code`（与 type/message 同一条回退口径），**不参与命中
  判定**（内层只有 code 的空对象仍判 nil——判据与 BASE 逐字一致）。本包**不持有任何码集**、
  也不把码换算成状态：查表与映射在 `internal/proxy`（经 `internal/sdkbridge` 转发 SDK 的
  `UpstreamStatusForCode`）。`RawJSON()` **恒不含 code**（客户端错误体不扩面）。
- 本包只依赖 stdlib（`bufio` / `bytes` / `context` / `encoding/json` / `errors` / `fmt` / `io` /
  `net/http` / `sync` / `time`），**不依赖任何 `internal/*`**。

## 验证

```bash
go test ./pkg/sserelay/ -count=1
go test ./pkg/sserelay/ -run 'TestPayloadCode|TestAsPayloadError' -count=1
```
