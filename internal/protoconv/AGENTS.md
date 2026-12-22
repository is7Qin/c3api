# internal/protoconv — 协议转换（只补差语义）

> 根 `AGENTS.md` 覆盖项目级约定与方向边界细节；`internal/AGENTS.md` 是分层地图（"协议转换"
> 一行指向这里）。本文件只讲**改这个包时必须知道的结构与陷阱**。
>
> **方向全集 = 12**（`domain.AllProtocolConverts()`）：既有 6 方向 + `gemini_to_chat`
> （spec `gemini-client-chat` T1，客户端 Gemini 原生 → 上游 chat）+ `gemini_to_resp`
> （spec `gemini-to-resp` T2a，客户端 Gemini 原生 → 上游 Responses）+ `gemini_to_mess`
> （spec `gemini-to-mess` T2b，客户端 Gemini 原生 → 上游 Anthropic Messages）+ gemini 作为**上游**的
> 三个源：`chat_to_gemini`（spec `chat-to-gemini`，基座首例）+ `resp_to_gemini` / `mess_to_gemini`
> （spec `resp-mess-to-gemini` T3-1/T3-2，同一基座的两个读侧适配器）。新增方向必须同时补 `dirCaps`、
> `capabilityRequestBodies` 最小体夹具、`convertedRoute` 匹配、`convCallers` 接线与 `usage`/丢弃计数的落点测试；
> `Map` 若属 gemini 上游族，具名分派必须插在 `Target()==FormatGemini` 早返回**之前**。

## 职责 / 入口

| 入口 | 位置 | 说明 |
|---|---|---|
| `ConvertRequest(dir, body)` | `protoconv.go` | 客户端协议请求体 → 模板协议请求体 |
| `ConvertResponse(dir, body)` | `protoconv.go` | 模板协议响应 → 客户端响应（**非流式** JSON） |
| `NewStreamMapper(dir, ...)` / `StreamMapper.Map` / `.FinishOnce` | `protoconv.go` | **流式** SSE 事件映射；`.Finish` 是纯构造、`.FinishOnce` 才算幂等门（见下"终态与幂等"） |
| `Capability(dir)` / `dirCaps` | `protoconv.go` | 方向能力三元组 `{Request, Response, Stream}`，未登记 → 零值 → **fail-closed** |
| `RespSourceTerminal(name)` / `RespSourceStatus` | `protoconv.go` | **RESP 源终态判据在 chat/mess 客户端侧的唯一一处**（事件名 → `Alive`/`Completed`/`Incomplete`/`Failed`）；这两个方向的流式收尾都只问它（见下"RESP 源终态判据在「chat/mess 客户端侧」唯一一处"；`gemini_to_resp` 自持一份，见那里的口径边界） |
| `noteReqDrop` / `noteRespDrop` | `dropsink.go` | 丢弃计数（见下"丢弃必须计数"） |
| `SetDropSink` / `ResetDropCounts` / `DropCounts` | `dropsink.go` | 可观测面与测试复位 |

`ErrUnsupportedDirection` 是"方向未接线"的**唯一 sentinel**：调用方一律 `errors.Is`，
**禁止字符串匹配**（service 配置校验、proxy 流式 fail-closed 守卫都靠它区分"未支持方向"与"输入非法"）。

## 不变量

- **零 SDK 耦合**：只用 `encoding/json`，不 import OpenAI/Anthropic SDK。缺名帧的事件名推断与
  `pkg/sserelay.InferEventName` 共用（热路径零分配锚定 + 回退全量解码）。
- **off 方向不经过本包**：热路径分支在 `internal/proxy` 判定（`groups.protocol_convert` 快照值）。
- **WS 帧流不做转换**：`resp-ws` 是 1:1 透传范围。
- **能力表 fail-closed**：新方向按里程碑逐项打开（请求面 → 响应面 → 流式）。未 GA 时配置层
  400、流式入口在**写 SSE 头之前** 400——宁可不支持，也不给客户端 `200 + 空流`。
- **请求侧全部字节级（gjson），响应侧只有 chat→resp 字节级**：其余响应方向是 `decodeObj` 的
  map-based。**响应侧不对称是有意的，别"统一"**（见根 `AGENTS.md` CONVENTIONS）。
- **Chat → Responses 的显式缓存参数**只看顶层，按解码后的键名精确匹配。`prompt_cache_key`
  是非空字符串（空白不裁剪），`prompt_cache_retention` 只认字符串 `in-memory` / `24h`。各自唯一才
  按原始 JSON token 写出，重复（含转义混写）或非法只省略该项。其余旧字段仍是 last-wins。
  不推导、不加默认值、不转 `prompt_cache_options`。静态上游保留两键，SIWC 平台只保留显式 key，
  Codex 后端由 SDK 按会话重建 key（无身份不发）。这些协议参数不保证命中。
  `chatToRespRequest` 在同步调用内只读借用输入。不得把 `Raw` / `Str` 传给持久状态、计数器或异步任务，
  返回的 JSON 必须独立拥有全部字节（`TestChatCacheOutputOwnsBytes`）。
- **丢弃必须计数（三元组：方向 + 面 + 字段）**。面不能省——`domain.ProtocolConvert` 表达的是
  **协议对**（`mess_to_chat` 既是"客户端 mess 请求 → chat 请求"，也是"chat 响应 → mess 响应"），
  少了面这一维就分不清"客户端传的文档被丢"还是"上游返回的文档被丢"。
  - 面的归属由**调用点所在文件职责**决定：请求转换文件（`mess_chat_req.go` / `resp_chat_req.go`）
    调 `noteReqDrop`；响应转换文件（`chat_stream.go` / `chat_upstream_resp.go`）调 `noteRespDrop`。
  - 编译器只能强制"必须二选一"，**拦不住选错面** ⇒ 真正的守卫是文件归属 + 落点测试
    （`dropsink_test.go` 的 `|req|` / `usageclamp_test.go` 的 `|resp|` 断言）。
  - 计数键用**可比较的事件值**而不是拼接字符串（逐块热路径，拼串每次都要分配）。
- **终态与幂等：门只有 `FinishOnce` 一处**（spec `backlog-behavior-fixes` S1）。
  `Finish()` 按方向构造收尾字节（空 mapper 有 11 条非 nil；`chat_to_mess` 仅在收到
  `message_delta` 后补终态），**不承担通用幂等**——`ChatToResp` 无条件返回 `data: [DONE]`、
  `MessToResp` 自身不置 `m.done`，连调两次就产两帧。`FinishOnce()` =
  `if m.done { return nil }` + `Finish()` + 置位，是**唯一**幂等门：代理的
  `sserelay.Config.Terminal` 装配点与 codex 转换适配层一律接它，
  **禁止**各写一版 `if Done() { return nil }`。`Done()` 只是谓词（"已交付过终态"，
  `terminalCloseOut` / `writeClientStreamError` 的 bool 形参用途），不是门。
  置位**必须在 `Finish()` 之后**：`messChatTerminal` / `respTerminal` / `chatTerminal` /
  `geminiChatFinish` / `geminiChatClientTerminal` / `geminiRespClientTerminal` /
  `geminiMessClientTerminal` 自己检查 `m.done`，提前置位会让它们在干净 EOF 处一律返回 nil。
  真值表 = `finish_once_test.go` 的 `TestFinishOnceTwelveDirections`（12 方向 × 产/不产
  + 幂等），`TestFinishOnceIsTheOnlyGate` 钉住"Finish 不幂等"这半边。**"要不要补终态"
  不再有第二张需求表**：新增方向只在这里裁决，proxy 侧不需要改安装规则。
  **附带效应（spec §4 S1 要求登记）**：`FinishOnce` 首调即置 `m.done`，此后 `Done()` 恒真。
  **发出终态时只有 `chat_to_resp` / `mess_to_resp` 靠这次置位才得到 `done`**——它们的
  `Finish()` 分支不置位（`MessToResp` 直接拼 `message_delta` + `message_stop`、`ChatToResp`
  无条件返回 `data: [DONE]`）；`chat_to_gemini` 则由 `geminiChatClientTerminal()` 自己置位。
  效应是：**终态已写出后同一尝试再报错（`err != nil`）时，这两个方向不再按「终态未交付」处理**——不翻失败、不补
  第二条终态，与其余方向一致。**别把 `DrainFlush` 失败当成这个场景**：`WriteFrame` /
  `DrainFlush` 的错误都经 `failLocked` 置 `writeFailed`（`pkg/sserelay/output.go:428`），而
  `terminalCloseOut` 的 `!writeFailed`（`internal/proxy/stream_exit.go:86`）先返回 false ⇒
  那条路径与 `Done()` 无关、恒走失败出口。
- **Messages 上游的三种客户端共用 `MapMessages`**：只在识别到 `message_stop` 或有效 `error`
  后、构造终态字节前同步冻结用量（`response.failed` 也带用量）。没有源终态时由代理在干净 EOF
  的 `FinishOnce` 前或失败出口冻结。`ApplyMessagesUsage` 接收计费同源的净输入、输出、读、写总量；
  1h 是写总量的子集，不再加一次。独立使用 `Map` 时仍从事件对象累计，库内不复制代理的 TTL 规则。
  `chat_to_mess` 的一个或多个 `message_delta` 仅更新用量和最后一个非空停因；`message_stop`
  或干净 EOF 经 `messChatTerminal` 依次发 finish、`choices:[]` 用量、`[DONE]`。没有 delta
  不补成功；流内错误只发原错误信封。源消息结束后不再采纳迟到的修正。
- **RESP 源终态判据在「chat/mess 客户端侧」唯一一处**（spec `backlog-behavior-fixes` S2；
  口径边界见末条）：上游是 Responses、
  客户端是 chat/mess 的两个方向（`chat_to_resp` / `mess_to_resp`）都要判"这一帧是不是
  这一轮的结尾"。判据曾是**两份字面量 switch**（`chat_resp.go` 一份、`mess_resp.go`
  一份），`response.incomplete` 就在两份里都漏了——上游截断时
  （`incomplete_details.reason = max_output_tokens` / `content_filter`，客户端侧完全
  合法的一轮）两个客户端都拿不到任何终止帧，只能等连接关闭。现在
  `RespSourceTerminal(eventName)` 是这两个客户端面的**唯一**判据，四个返回值一一对应四种处置：
  - `RespSourceCompleted` / `RespSourceIncomplete` → **同一条收尾路径**
    （`respTerminal`：停因按 `stopMapIncomplete` 换算，chat 侧 `length`/`content_filter`、
    mess 侧 `max_tokens`/`refusal`；usage 照给；终态帧恰好一次）。顺序不许颠倒：
    停因优先级 = 事件名 incomplete ＞ 帧体 `response.status` ＞ tool ＞ refusal ＞ stop
    ——事件名是权威，帧体漏写 `status` 时也不许把截断轮退化成 `stop`/`end_turn`。
  - `RespSourceFailed` → **语义不变**（chat 侧 data-only error 帧 + `[DONE]`；mess 侧
    `error` 事件）。S2 只把 incomplete 挪进正常收尾，不重写失败面。
  - `RespSourceAlive` → 逐帧映射（热路径主体）。
  `chat_resp.go` / `mess_resp.go` 里**禁止**再出现 `"response.completed"` /
  `"response.incomplete"` 字面量（否则又长出第二份判据）；两文的收尾分支都以
  `switch RespSourceTerminal(name)` 开头。跨包一致性（proxy 的
  `respFrameKind.terminal()`/`usageTerminal()` 与 `ws_relay` 的两个 oracle）由
  `internal/proxy/resp_source_terminal_parity_test.go` 的真值表钉住——
  注意**两条口径不同**：终态三值（含 `failed`）vs usage 两值（`completed|incomplete`，
  `failed` 的 `response.usage` 不计费），proxy 侧见其 `AGENTS.md`。
  **口径边界（别读成"全包唯一"）**：`gemini` 作为**客户端**的两个方向
  （`gemini_to_resp` 的 `gemini_resp_stream.go:120/127/139`）仍自持一份
  `response.completed/incomplete/failed` 字面量 `switch`——那是**后续项**
  （本条只覆盖 chat/mess 两个客户端方向；Gemini 客户端的终态词汇由它自己的源事件
  语义决定，不在本切片的授权路径内）。跨端一致性因此**只**由上面那条真值表承担，
  `gemini_to_*` 不在表里。
- **工具结果配对只有一个裁决点**（spec `backlog-behavior-fixes` S4）：三条 chat→X 请求路径
  （`chat_to_resp` / `chat_to_mess` / `chat_to_gemini`）共用 `toolpair.go` 的
  `toolPairIndex` + `toolPairRefsOf` + `pairToolResult`。chat 的 tool 消息只有**引用**
  （`tool_call_id`，或 legacy `role:"function"` 的 `name`＝**函数名**），函数名/id 在
  **前面的** assistant `tool_calls[]` 里。
  - **引用抽取是单点 `toolPairRefsOf(msg)`**（B 裁 A-Minor-1）：返回
    `(tool_call_id, name)` 两个**字段**，三条路径都只调它。引用是**字段事实、与角色无关**：
    `tool_call_id` 权威、`name` legacy 兜底，两者都有时 id 优先且**不**回退按名查。
    此前三面各判一次（gemini 无条件传两个字段、mess/resp 按 `role == "function"` 二选一）
    ⇒ 混合形状（`role:"tool"` 带 `name` 无 id、`role:"function"` 带 `tool_call_id` 无 name）
    在同一份请求上三面行为不同。按角色收窄会更糟：客户端明确给出的引用被判孤儿
    （计 `tool_result_orphan` 且丢弃），而引用唯一的验证点是"是否已声明过"——字段来自
    哪一行不改变这条安全属性。`TestToolPairRefsOfShapes` 用 **3 种引用形状 × 3 面**
    （+ 未声明对照）钉住逐格同值。
  - **索引是请求级的**：**每请求至多一次**扫 `messages`（`walkToolDecls`，唯一抽取点），
    与工具结果条数无关；**惰性**——没有工具结果的请求一次都不扫、也不额外分配
    （索引是**值**，跟着遍历闭包的环境走）。三条路径**禁止**各写一份配对逻辑：
    此前 chat→gemini 有 `callNames` map、chat→mess 每条结果重扫一遍
    （`chatDeclaresToolCall`，O(n²)）、chat→resp 根本不查——**前两份实现已删除**
    （名字只作历史，别按它们去找代码）；chat→resp 的「发 `call_id` = 引用原文」也
    一并消失。
  - **声明数 > 内联容量（8）只搬存储、不搬查询方式**（B 裁 I2）：第 9 条起进 `spill`
    切片（**首次溢出才分配**，首块容量 = 内联容量），`refByID`/`refByName` 扫
    inline + spill。**两条禁令**：① **不许**回退成"查不到就重扫 `messages`"——那是每条
    工具结果重扫一遍声明（BASE 的 O(n²) 形态），实测让 k=8/50/100/200 从
    19.2µs/322µs/1.15ms/4.32ms 涨到 474µs/1.63ms/6.24ms+，比 BASE 更慢而头注释还写着
    "与条数无关"；② **不许**把内联数组取切片（`inline[:n]`）——那会让整个索引被判
    「内容逃逸」⇒ 单独上一次堆 ⇒ 热路径 +1 分配（`TestHotPathAllocs` 会红）。
    结构面判据：`TestToolPairIndexOverflowSpill` 传**零值** `gjson.Result` 仍能配对
    （证明 `build` 之后不再读 messages）；耗时面判据是一对基准
    `BenchmarkToolPairDeclScale`（k=8/50/100/200，**同一份夹具**在 BASE 与 HEAD 上跑，
    只比数字）。实测（三次中位数；夹具 = k 条声明 + k 条结果，`-benchmem -count=3`）：
    `chat_to_mess` 19.3µs/325µs/1.155ms/4.33ms → 13.9µs/92µs/189µs/355µs（0.72×→0.08×）；
    `chat_to_gemini` 13.5µs/104µs/181µs/404µs → 18.5µs/95µs/209µs/342µs（≈1×）；
    `chat_to_resp` 10.4µs/58µs/107µs/225µs → 13.8µs/84µs/176µs/313µs（**+33%~64%**）。
    resp 这个方向**不可能** ≤ BASE：BASE 的 chat→resp 根本不做配对（它把引用原文照写成
    `call_id`，正是 S4 修掉的缺陷），任何正确实现都要付一遍索引；两个 k 下的绝对量
    （≤313µs @ k=200，病理请求）与"没有 gjson 重解析"是这条的取舍说明。**别把
    「每请求一遍」读成「总成本与 k 无关」**：查找是线性扫，k 极大时是 O(k²) 次**短字符串
    比较**（k=200 多 6 次 spill 增长，`chat_to_resp` 只读借用输入后为 2→8，历史为 3→9）。
  - **未声明的引用（孤儿）三面一致**：丢弃 + 计**请求面** `tool_result_orphan`
    （`toolResultOrphanKey` = `geminiReqDropToolResultOrphan` 同一个字面）。此前 mess 静默丢、
    resp 照发引用原文（legacy 时写的是函数名 ⇒ 上游 400）、gemini 自算一份。
  - **legacy `role:"function"` 按名字回配**：`name` 是函数名（不是 call id）⇒ 命中后写
    **声明里的** call id（mess `tool_use_id` / resp `call_id`）或**声明里的**函数名
    （gemini `functionResponse.name`，gemini 没有 call id 载体）。
  - **配对是整请求视图**：结果出现在声明**之前**也配上（不回退成"只看前面的消息"）。
  - **声明没有 call id ⇒ 不进索引**（三个目标协议的引用位都是 id，无法被引用）；
    **没有函数名的声明在 gemini 面同样无载体**（按 name 回配）⇒ 计同一个键，mess/resp 照常按 id 配对。
  - **不做 assistant 侧 `function_call` 兼容（档 A，有意不做）**：只认 chat 规范的
    `tool_calls[]`；chat 客户端若把调用写成 assistant 的 `function_call` 字段（既有协议残留），
    其结果仍是孤儿——补兼容会引入第二套声明形状，与"配对单点"直接冲突。
- **有状态字段判 `polReject` 整请求 400**（如 `previous_response_id`），不许静默丢。
- **宿主工具 item 的丢弃单独归因**（spec `hosted-tool-call-billing` R4.8）：
  `web_search_call` / `file_search_call` / `image_generation_call` 三类 item 在目标协议
  （chat / mess）无载体时，必须以 `tool_item_<type>` 字段名计入**响应面**丢弃
  （`noteToolItemDrop(dir, itemType)`，`toolItemDropFields` 是唯一登记表；非这三类返回 false，
  不计——避免把 message/function_call 的正常重组当丢弃刷屏）。方向取**转换器实际值**
  （`ChatToResp` / `MessToResp`，即"客户端协议 → 上游协议"），**不得**按数据流函数名
  （`respToChatResponse`）推导——那会写成反方向键，线上永为 0。四个落点：
  `chat_resp.go` 的 `appendChatMessageBody` default + `response.output_item.done`、
  `mess_resp.go` 的 `respOutputToMessBlocks` default + done 分支。
  内容模型判 `polDrop` 的块（document 非纯文本源、search_result、redacted_thinking、file 图片、
  input_file、加密思考）走 `note*Drop`。
- **reasoning input item 必带 `summary`**（mess→resp 请求侧回放思考块；空数组合法）：
  `summary` 是 Responses ReasoningItem 的必填键，缺了严格上游 400（code
  `missing_required_parameter` / message `Missing required parameter: 'input[N].summary'`；
  续接历史里每个 reasoning item 都撞）。
  本仓响应侧对 reasoning item 本就是「恒带 summary、无摘要时 `[]`」（`resp_mess.go` 的
  `reasoningSummary`：空文本 → `[]any{}`，`StreamMapper.reasoningItem` 恒写 summary；
  `chat_stream.go` 的 `"summary": []any{}`）⇒ 请求侧写它是内部一致性修正，不是新形状。
  **唯一点是 `reasoning.go` 的 `appendReasoningRefItem`**（`req_fast.go` 的
  `appendMessInput` assistant 分支是唯一调用点）；改它必须同步改三个测试文件的 input
  item 期望：`reasoning_test.go`（`TestReasoningMessToRespArmRoundTrip` /
  `TestReasoningRefItemSummary`）、`reasoning_e2e_test.go`（`TestReasoningE2ERound4ArmReplay`）、
  `reasoning_response_test.go`（`TestReasoningMessToRespArmRoundTripThroughResponse`），
  外加 `contentmodel_rows_test.go` 的 `m_thinking` / `m_redacted_thinking` 行 must-contain。
  **禁止**顺手补 `id`（信封无 id 时不写）或回放摘要文本（信封不存 summary），
  也不写 `content:[]`（`resp_mess.go` 产出的 reasoning item 同样不带 `content[]`）；
  `status` 亦不写——请求侧 input item 没有上游要求该字段的证据（响应侧投影
  `resp_mess.go` / `chat_stream.go` / `resp_gemini_client_resp.go` 写它是出站展示语义，
  与输入 item 无关），取舍登记在 spec `reasoning-replay-summary` 的 §11 backlog
  （`content[]` 的必要性等上游实证）。
- **gemini→chat 的响应帧面口径（spec `gemini-client-chat` §5.4 / P6 评审）**：
  `finishReason` 与 `usageMetadata` **只在终止帧给一次**（`[DONE]` 与正常 EOF 共用
  `geminiChatFinish`）——中途的 chat `finish_reason` 帧只记 `m.stopReason`、不产帧，
  否则会产出伪造的 `usageMetadata{0,0,0}` + 重复 `finishReason`；`usageMetadata` 仅在
  `it+ot > 0` 时写（0 值等于告诉客户端「零消耗」）。**空 `parts: []` 一律不写**：无内容
  时省略整块 `content`、保留 `index`（与非流式兜底同理，空数组客户端渲染不出东西）。
- **gemini→resp 的响应帧面（spec `gemini-to-resp` §4.6 / A8–A10）**：上游是 resp 事件
  （`response.*`），**12 类**有意面，其余静默丢弃**不计数**（事件名由上游控制，拼进键会让包级
  计数表无界）。工具分片按 `output_index` 归并、终止帧按 `key` 升序输出（`slices.SortStableFunc`，
  非 `sort.SliceStable`——后者每帧反射构造 swapper，+2 allocs/终止帧，bench
  `BenchmarkGeminiChatFinish`；并行调用不许乱序）；
  `function_call_arguments.done` 是**权威** args（覆盖已拼分片，其后再来 delta 不再拼接），
  `output_item.done` 只作兜底；`response.failed` **不**发明信封、不补假成功终态（置 `m.done`）；
  `finishReason` 由 `m.gemFinish` 直给（已是 gemini 词汇，`MAX_TOKENS` 喂 chat 词表会掉成 OTHER），
  `Finish()` 在缺终态时补一次 `OTHER`；`usageMetadata` 仅在 `it+ot>0` 时写。
- **gemini→mess 的三面（spec `gemini-to-mess` §4 / A5–A12）**：
  - 请求侧复用**同一次映射遍历**（`gemini_in.go` walker + `geminiMessSink`），**不许**再写第二套
    content 遍历；`systemInstruction` 折叠成 **JSON 字符串**（不是块数组，`TestGeminiToMessRequestText`
    钉字节）；messages[] 元素**懒开**——角色一变才切断，所以"全被丢弃的一轮"不产元素（永不出现
    `content: []`）；`stop_sequences` **不截断**（`geminiStopSequences` 是 chat 的 4 条上限 +
    `stop_truncated`，本方向禁用）；`max_tokens` 走 `maxTokensField` 的 4096 缺省；
    `thinking.budget_tokens` 由 `max_tokens` 钳（≥1024、≤max-1，区间空 ⇒ 不发 + 计
    `thinkingBudget`）；`output_config.format` 只在**有 schema** 时写（mess 没有
    `json_object` 等价物 ⇒ 要 JSON 无 schema = 计 `responseSchema`）。
  - **`tools[].input_schema` 是必填**：零参 gemini 工具（没有 `parameters`）必须发
    `emptyObjectSchema`（`{"type":"object"}`，与 `chat→mess`/`resp→mess` 逐字一致）——
    整键不发会让 Anthropic 400（P6 评审 Important；`TestGeminiToMessZeroArgToolParity`
    跨三方向对照）。
  - **权威 args 之后的分片不拼接但要计数**：`content_block_start.content_block.input` 给了
    **非空对象** ⇒ 置 `argsDone`（其后 `input_json_delta` 不再拼，否则拼坏权威值），
    被覆盖的分片计 `frame_after_terminal`（同族先例 `gemini_resp_stream.go` 的
    `function_call_arguments.delta`，同键同口径；静默 `return` 是错的——
    `TestGeminiToMessStreamDeltaAfterAuthoritativeInput` 两个方向都钉）。
  - **`messages` 非空是硬约束**：`contents` 非空但整轮无可承载 part（如只有 `fileData`）
    ⇒ `finish()` 返回 `errGeminiRequest`（本地 400 INVALID_ARGUMENT），不产
    `messages: []` 去换上游 400（P6 评审 Minor；`TestGeminiToMessRequestEmptyMessagesRejected`）。
  - 响应侧 `messToGeminiResponse`：块序 thoughts → texts → calls（与既有 chat/resp 目标同序），
    `stop_reason` 走 `messStopToGemini` 表（**不经 chat 词表**：`max_tokens` 喂 chat 会掉成
    OTHER），`tool_use→functionCall` 但**丢弃 id**（gemini 无该位，计 `tool_call_id`），8 类服务端
    工具块 + 未知块**全部**归固定族键 `server_tool_use`（每型一条，不是每型一键）。
  - `MapMessages` 按已归一的事件名分派到 `mapMessToGemini`；缺名帧的 `data.type` 由
    `Map` 或代理复用 `sserelay.InferEventName` 推断一次。推断不出（`[DONE]`/非 JSON）
    **丢弃**，不能把 SSE 片段塞进 JSON 数组。**先判终态再丢缺名帧**：已 `m.done` 的缺名帧
    同样计 `frame_after_terminal`。`message_stop` 与干净 EOF 共用 `Finish()` 构造终态，
    `gemFinish == ""` 时落 `OTHER`（否则"正常结束"反而缺 `finishReason`）。
  - usage 两套口径：客户端 `usageMetadata.promptTokenCount` 必须是 **gross**
    （`respInputGross`：net + cache_read + cache_creation）；`m.it` 也保持 gross，落账侧
    （`usageTuple.it`）才是 net——`message_delta` 的累计 usage **不带** `input_tokens` 时
    不得把 cache 分量加第二次（`absorbMessUsageGross` 的 `respInputNet` 反向还原，
    `TestGeminiToMessStreamUsageGrossOnce` 是变异靶）。
  - `signature_delta` **不产帧但按事件计数**（gemini 响应面没有签名载体；不累积状态——没有
    消费者，累积是死状态）。`redacted_thinking` 在 `content_block_stop` 计一次（重复 stop 不重复计）。
  - 新键**只属于本方向**：5 个请求面（`thinkingBudget`/`responseSchema`/`seed`/
    `presencePenalty`/`frequencyPenalty`）+ 2 个响应面（`server_tool_use`/`citations`），
    `TestGeminiNewDropKeysExclusiveToMess` 钉住既有两方向的键集合零变化。
- **gemini 作为上游（`chat_to_gemini`，spec chat-to-gemini）的结构：一个共享构造器 + 每源一个适配器**。
  与 T1/T2a/T2b（gemini 是客户端，共用 `gemini_in.go` 的一次遍历）**镜像相反**：
  - `gemini_req.go` 是**发射器**（`geminiReqBuilder`：contents/轮次/part/tools/toolConfig/
    generationConfig，键按**字典序**发射；`finish()` 是唯一字节出口）。三个反方向的差异只在
    「从哪种客户端协议读字段」，所以 resp/mess 源只许再加一个**读侧适配器**，**不许**再写
    第二套发射器、第二份 schema 逆变换（`chatSchemaToGemini` 是唯一实现：20 键白名单 +
    21 键丢弃表）或第二份 finishReason 表。
  - **键前缀 `"key":`（含「首字段无逗号」）只有 `appendKey` 一处实现**：
    `appendField` / `appendFieldRaw` 都委托它（同一个 `first *bool` 语义），
    `appendIntField` 是**既有的 int 特化**（独立追加数字，不改写标志来源）。
    **禁止**手写 `"key":` 前缀——
    回归事件：`addToolDecl` 曾手写 `"name"` 而漏掉 `description` 之后的逗号 ⇒ 只要工具带
    description 出网体就是 `{"description":"x""name":…}`（非法 JSON ⇒ gemini 400），
    而字段级断言全绿（字段都在，只是整体不合法）。兜底是
    `gemini_req_json_test.go`：三源各一条「带非空 description + parameters」端到端
    `json.Valid`（`TestGeminiToolDeclWithDescriptionAllSources`）+ declaration 四种键组合的
    字节形态（`TestGeminiToolDeclByteShapes`，无 description 形态必须与修复前逐字节相同）+
    发射器每个片段的整体合法性（`TestGeminiReqBuilderJSONValid`，片段清单与手写 `append`
    位置一一对应，新增片段要同步加行）。
  - `gemini_source.go` 是**响应源适配器**：`parseGeminiSource`（一次 gjson 投影）+
    `decodeGeminiPart`（part 投影单点：text / `thought:true` / `functionCall` / 其余固定族键）+
    `geminiChatFinishOf`（chat 面的**唯一**投影：查 `contentmodel.go` 的唯一一张表
    `geminiFinishRows` 的 `chat` 列，`TestGeminiFinishTableShape` 钉住 23 行）+
    `chatTokenUsage`（**gross 入口**：只搬运上游四分量，`prompt` 含缓存、输出含 thoughts；
    净额折算不在这里，见下面 usage 两条口径）。`geminiToChatResponse` 只做「源 → chat 契约」
    的字段摆放。
  - **本切片（`resp_to_gemini` / `mess_to_gemini`）只加读侧**：`resp_gemini_req.go` /
    `mess_gemini_req.go` 是**源适配器**（从 resp 的 `input[]`/`instructions`、mess 的 `messages`/`system`
    逐项喂给同一个 `geminiReqBuilder`；零新发射原语），客户端叶是 `resp_gemini_client_{resp,stream}.go` /
    `mess_gemini_client_{resp,stream}.go`（读 `parseGeminiSource` 的同一个投影）。三源共用的新原语全部落在
    `gemini_req.go`：`geminiInlineImage`（`data:` 解析 + 4 种 mime 白名单 + 计数，chat 源已改调它）、
    `geminiClampBudget`（直传 budget 的唯一算式）、`setThinkingFromEffort`（effort 路径，两源共用）、
    `geminiReqIgnoredResp` / `geminiReqIgnoredMess`（每源一张无载体顶层键表）。`geminiCallID(n)` 是
    `call_<n>` 的**唯一**形状定义（非流式/流式、两个客户端面共用）。
  - **finishReason 只有一张表 + 三个投影**（spec `backlog-behavior-fixes` S3）：表在
    `contentmodel.go` 的 `geminiFinishRows`（23 行 × 五列 `{gem, chat, respStatus, respIncomp,
    messStop, drop}`），三个**单向**投影 `geminiChatFinishOf`（gemini_source.go）/ `geminiFinishToResp` /
    `geminiStopToMess` 互不调用、都只查这一张表（`geminiClientFinishRowOf` 是按 `gem` 键的唯一入口，
    `contentmodel_spec_test.go` 的 `TestContentModelProdSurface` 白名单同步到 19 项）。
    **新增枚举只改这张表**：三面的分族镜像（2 正常 + 10 拦截 + 3 工具异常 + 6 降级）是同一个事实，
    再写第二张表必然漂移（合并前就是两张 23 行表并存，末两行顺序还相反）。
    - **查表按 `gem` 键，行序不承载语义**（分组顺序只为人读）。
    - **`hasToolCall` 覆盖在计数之后**：先按表的 `drop` 计数，再把客户端可见值覆盖成
      `tool_calls`（chat）/ `tool_use`（mess）。`hasToolCall` 前置返回会把工具异常族 3 行 + 降级族
      6 行的计数整个吞掉（本切片修掉的缺陷）。resp 面**没有** `hasToolCall` 参数：工具调用由
      `output[]` 的 function_call 项表达，`status` 仍由表决定。
    - **未知值三面统一计 `finish_reason_unmapped`**（各落默认值 chat `stop` / resp `completed` /
      mess `end_turn`）；**空串（上游没给 finishReason）三面都不计数**——截断流不等于"未知枚举"，
      冒充 unmapped 会让每次上游截断都进告警。
    - chat 面的计数发生在投影内部（`noteRespDrop(dir, …)`，它有 `dir` 形参），resp/mess 面把
      `drop` 返回给叶子、由叶子 `if drop != "" { noteRespDrop(dir, drop) }` 计——**两种落点是最小
      改动下的既有分工，规则本身只有一份（在表里）**；改叶子时不许改成"看 hasToolCall 就不计"。
  - **请求侧丢弃键（两源，`req` 面）**——清单**只能按代码核**，且**两处**都要看：
    ① 每个源文件里的显式 `case` / 字面量 `noteReqDrop`；② `gemini_req.go` 的两张
    无载体顶层键表（`geminiReqIgnoredResp` / `geminiReqIgnoredMess`，由
    `ForEach` 循环 `noteReqDrop(s.dir, k.Str)` 计数）。**常数 grep 看不见表里的键**
    （表里是运行时 JSON 键名，不是 `geminiReqDrop*` 常量）——只 grep 常量会得出
    「resp 没有 `stream_options`」这种错结论。
    - resp 显式：`encrypted_content`、`reasoning_replay`、`reasoning_effort`、`role`、
      `part_type`、`image_file`、`input_file`、`item_unknown`、`text_format_invalid`、
      `tool_custom`、`tool_choice_unsupported`、`parallel_tool_calls`、
      `tool_result_orphan`、`tool_arguments_nonjson`、`prompt_rejected`（**`prompt` 存在
      且非 null 即计一次再整请求 400**，对象/字符串/数组一视同仁，只有 `null` 放行——
      errata E3；指针字段 `previous_response_id`/`conversation`/`context_management`
      只 400 不计数）；resp 表：`include`、`truncation`、`prompt_cache_key`、
      `max_tool_calls`、`background`、`store`、`metadata`、`service_tier`、`user`、
      `stream_options`。
    - mess 显式（**20** 键）：① `thinking_replay`（assistant 的 `thinking` 块）、
      ② `redacted_thinking`（assistant 的 `redacted_thinking` 块——**与 `thinking`
      是两个键**，`geminiReqDropRedactedThinking` 独立登记）、③ `system_block`
      （非首块 system 折叠）、④ `document`、⑤ `image_empty`、⑥ `image_file`
      （`source.type=file`）、⑦ `image_source`（未知 `source.type`）、⑧ `asst_image`、
      ⑨ `tool_result_block`、⑩ `tool_result_orphan`、⑪ `tool_arguments_nonjson`、
      ⑫ `server_tool_use`（非 custom 工具）、⑬ `tool_choice_unsupported`、
      ⑭ `stop_truncated`（`stop_sequences` 钳 5）、⑮ `messages_empty`、
      ⑯ `block_unknown`、⑰ `response_format`、⑱ **`top_k`**（§11-6 有意分叉：
      gemini 的 topK 是真载体，但只认 chat 源的语义）、⑲ **`parallel_tool_calls`**
      （`tool_choice.disable_parallel_tool_use` 无载体）、⑳ `reasoning_effort`；
      mess 表（6 键）：`mcp_servers`、`container`、`betas`、`service_tier`、
      `metadata`、`stream_options`。
    - **共享原语内的键（两源都会计）**：`geminiInlineImage` 的 `image_url_remote` /
      `image_data_mime`；`setThinkingFromEffort` + `geminiClampBudget` 的
      `thinking_budget_too_small` / `thinking_budget_clamped`；`chatSchemaToGemini` 的
      `schema.<key>`（20 键白名单外固定映射）/`schema.other`。
    - **哪些键属于哪个面，看代码别看直觉**：`top_k` = **chat + mess**（resp 无此键）；
      `stream_options` = **三源都计**（resp/mess 走忽略表、chat 走显式 case）；
      `parallel_tool_calls` = **三源都计**（chat 走 `geminiReqIgnoredTop`、resp/mess 显式）；
      `response_format` = **chat + mess**（resp 的结构化输出走 `text.format` ⇒
      `text_format_invalid`）；`tool_type` = chat 族键（resp 的非 function 工具归
      `tool_custom`、mess 归 `server_tool_use`）；`tool_choice`（chat，无后缀）与
      `tool_choice_unsupported`（resp/mess）是**同义不同字面**的既有事实（T3-0 冻结，
      本切片不改）。**把键归错面 = 让人按错方向查线上计数**。
    **键是固定字面量，客户端字节（角色名/块类型名/工具名）永不入键**。
  - **响应侧丢弃键（两源，`resp` 面）**：既有 `parts_*` / `thought_signature` /
    `prompt_feedback_block` / `done_marker` / `finish_reason_tool_anomaly` /
    `finish_reason_degraded` / `frame_after_terminal` / `frame_invalid_json` 之外，新增
    `candidates_nonzero`（多候选折叠 —— **不复用** chat 面的 `choices_nonzero`）与
    `finish_reason_unmapped`（未登记枚举）。`promptFeedback.blockReason` ⇒ resp
    `incomplete`/`content_filter`、mess `refusal`，且**不再**计 finishReason 族键。
  - **流式收尾两处必须在同一出口**：resp 的 `geminiRespClientTerminal`（逐项
    `response.output_item.done` → `response.completed`，回放 `gemRespItems`）与 mess 的
    `geminiMessClientTerminal`（未闭合块的 `content_block_stop` → `message_delta` →
    `message_stop`），都由 `finishReason` 到达或 `Finish()` 的 EOF 触发、`m.done` 保证恰好一次。
    mess 的块**必须顺序闭合**（`gemMessOpenBlock` 在 kind 切换时先 stop 上一块；别用 index 零值判
    「块未打开」——`ensureChat()` 的 `-1` 才是「无块」）。`message_start.message.usage` 恒 0，
    真值只在 `message_delta.usage`。
  - **请求体照既有口径带 `model` + `stream`**（proxy 的 `reqModel`/`validateNonStreamBody` 在
    转换**之后**读它们），出网前由 `caller_converted.go` 的 gemini 传输分支剥离——不许在转换里
    "顺手"删掉（会让计费/日志拿不到模型）。这是与 §11-4 早期写法相反的事实裁决，以传输层为准。
  - 请求侧丢弃键是 `<方向>|<面>|<字段>`（`req`）：`image_url_remote`（远端图需 Files API）、
    `image_data_mime`（非 4 种 `image/*` 的 data URL）、`tool_result_orphan`（`tool_call_id` 回配
    不到函数名的 tool 消息）、`tool_arguments_nonjson`、`stream_options`、`reasoning_effort`
    （不在档位表时）、`top_k`、`part_type`、`role`（未知角色整条跳过）、`tool_type`（非 function
    工具）、`response_format`（非 json_object/json_schema）、`schema.<key>`/`schema.other`。
    **禁止**把客户端字节（角色名/part 类型名/工具类型名或 schema 键）拼进键——族键是 precedent
    （同 `server_tool_use`）。
  - 响应侧丢弃键（`resp`）：`parts_inline_data` / `parts_file_data` / `parts_executable_code` /
    `parts_code_execution_result` / `thought_signature` / `prompt_feedback_block` / `done_marker`
    / `finish_reason_tool_anomaly` / `finish_reason_degraded` + 两个帧级族键
    `frame_after_terminal`（终态已交付后的帧）与 `frame_invalid_json`（非法 JSON 帧）——
    **静默丢是错的**：线上「换算错误 vs 上游异常」只能靠计数区分（同包先例
    `gemini_chat_stream.go`/`gemini_resp_stream.go`）。
  - **流式分派点是 `Map` 的前置分支**（`m.dir.Target() == domain.FormatGemini`）：gemini 帧是
    「每帧一个完整 GenerateContentResponse」，无 `event:`、无顶层 `type`、无 `[DONE]`，落到缺名
    推断必然失败并整帧透传。终态三帧序列（finish 帧 → usage-only 帧 `choices:[]` →
    `data: [DONE]`）由 `finishReason` 到达或 `Finish()` 的 EOF 收尾触发，`m.done` 保证**恰好一次**；
    多候选按 `choices[].index` 分片（`chatFrameAt` 只多一个 index 参数，既有 `chatFrame` 不动）。
  - usage 两套口径照旧：客户端面 `usage.prompt_tokens` 是 **gross**（`chatTokenUsage` 原样搬运
    `promptTokenCount`），落账面走 `internal/proxy/usage_extract.go` 的 `geminiUsage`
    （`deductCacheTokens` 折净额、输出含 `thoughtsTokenCount`、上游 `totalTokenCount` 不提取）。
  - **`usageMetadata` 是累计值 ⇒ 逐字段存在才覆盖**。三条客户端投影与代理计费共用
    `GeminiUsage.Merge`：prompt、cached、candidates、thoughts 独立更新，缺失保留、显式零覆盖。
    `Output()` 在输出时才合成 candidates + thoughts，Responses 另报 reasoning = thoughts。
    `promptFeedback.blockReason` 且无候选 ⇒ `BlockedGeminiUsage()` 显式清零所有分量，即便省略 usage。
  - **schema 白名单两份、方向不同**：出向 `geminiSchemaAllowed`（20 键）= 入向 `schemaKeepKeys`
    （16 键，T1 冻结）∪ `example/maxLength/minLength/pattern`；`TestGeminiSchemaWhitelistParity`
    钉 20/16/差集/不相交。出向是**单次 `ForEach` + 下标复位**（不是按白名单逐键 `Get`：20 键就是
    20 遍全对象扫描）。

- **gemini 请求侧的「载体判定」只有两个实现点**（P6 A#2/B#2：此前 chat 与 resp 各一份逐字重复）：
  `gemini_in.go` 的 `geminiSchemaCarrier(gc, dir)`（`responseMimeType` 门 + 双载体优先级 +
  「另一份无载体 ⇒ 计数」）与 `geminiCallMode(toolConfig)`（`functionCallingConfig.mode` 归一 +
  「单名单可收窄」）。发射器只做字节格式化：`responseMimeType=application/json` 且**无 schema**
  → `{"type":"json_object"}`（`json_schema` 缺必填 `schema` 非法）；两个载体
  `responseSchema`（优先）/`responseJsonSchema` 合并进同一个 `schema`，无法承载者计数。
  **计数与字节格式化不进这两点**：多名单在 resp 要计数（`allowedFunctionNames`）而 chat 退化成
  `"required"` 不计数——T1 冻结行为，别为了"统一"改输出字节（`TestGeminiSchemaCarrierPriority`
  用**两份内容不同**的 schema 钉住优先级，A1 golden 钉住字节）。
- **schema 清洗计数键前缀是 `schema.<key>`**（`geminiSchemaJSON` 同时服务工具参数与响应
  schema，写成 `responseSchema.<key>` 会把工具参数的丢弃误标成响应面）。
- **包级状态是串行的**：`ResetDropCounts` / `SetDropSink` 操作包级变量，测试**必须串行独占**，
  **禁 `t.Parallel()`**（本仓库全仓 `t.Parallel()` = 0）。

## 方向命名双轨（别混）

- `ProtocolConvertXToY` = **客户端说 X、上游说 Y**
- 转换函数按**数据流**命名（`respToChatResponse` = 把 resp 响应转成 chat 响应）

## 文件导航

| 文件 | 内容 |
|---|---|
| `req_fast.go` | 请求侧字节级：`chatToMessRequest` / `messToRespRequest` / `respToMessRequest` |
| `toolpair.go` | 三个 chat→X 请求路径共用的**工具结果配对索引**（`toolPairIndex`（内联 8 + 溢出 `spill` 切片）+ **引用抽取单点** `toolPairRefsOf` + 唯一裁决点 `pairToolResult`；未声明的引用丢弃 + 计 `tool_result_orphan`） |
| `chat_resp.go` | `chatToRespRequest`（请求侧字节级） |
| `mess_chat_req.go` / `resp_chat_req.go` | chat 源两方向的请求侧 |
| `chat_upstream_resp.go` | `respToChatResponse`（**唯一**字节级响应转换） |
| `chat_stream.go` | chat 源的流式帧自解析 |
| `gemini_in.go` / `gemini_chat_req.go` / `gemini_resp_req.go` | gemini 方向请求侧（校验与映射分离：值只从映射层来；`gemini_in.go` 是**唯一**的 gemini 请求遍历 = 泛型 walker + `geminiReqSink`，每个目标一个发射器 `geminiChatSink`/`geminiRespSink`/`geminiMessSink`） |
| `gemini_mess_req.go` | gemini 请求侧第三发射器 `geminiMessSink`（Anthropic Messages 目标；复用 `gemini_in.go` 的同一次遍历） |
| `gemini_chat_resp.go` / `gemini_resp_resp.go` / `gemini_mess_resp.go` | gemini 方向非流式响应：上游 chat / **上游 Responses** / **上游 Messages** → GenerateContentResponse |
| `gemini_chat_stream.go` / `gemini_resp_stream.go` / `gemini_mess_stream.go` | gemini 方向流式：chat chunk / **resp 事件** / **mess 事件** → 帧；共用 `StreamMapper` 的 `gemTools`（`key` 排序）+ `geminiChatFinish`（终态恰好一次） |
| `gemini_req.go` / `gemini_source.go` | gemini 作为**上游**的共享基座：请求发射器（`geminiReqBuilder`，字典序发射、schema 逆变换、工具声明）+ 响应源适配器（part 投影单点、chat 面停因投影 `geminiChatFinishOf`、usage **gross 入口**：净额折算在代理层；唯一的 23 值 finishReason 表在 `contentmodel.go`） |
| `chat_gemini_req.go` / `gemini_chat_client_resp.go` / `gemini_chat_client_stream.go` | `chat_to_gemini` 三面：chat 源适配器（唯一读侧）+ 非流式响应摆放 + 流式帧（终态三帧序列、多候选 index） |
| `resp_gemini_req.go` / `resp_gemini_client_resp.go` / `resp_gemini_client_stream.go` | `resp_to_gemini`（T3-1）三面：resp 源适配器（`input[]`/`instructions` → builder）+ `output[]` 摆放（`resp_<id>`、`call_id`）+ `response.*` 事件流（逐项 added/done、终态一次） |
| `mess_gemini_req.go` / `mess_gemini_client_resp.go` / `mess_gemini_client_stream.go` | `mess_to_gemini`（T3-2）三面：mess 源适配器（`messages`/`system`/`tools`/`thinking` → builder）+ `content[]` 摆放（三块、`stop_sequence:null`）+ `message_start`/块 start-delta-stop/`message_delta`/`message_stop` |
| `contentmodel.go` | 内容模型判据（`polDrop` / `polReject`） |
| `dropsink.go` / `toolschema.go` | 丢弃与 schema 观测口径 |
| `reasoning.go` / `assemble.go` / `jsraw.go` | 思考块、响应重组、JSON 原始读写 |

## 验证

```bash
go test ./internal/protoconv/ -count=1                       # 全量（测试文件数不写死——增删文件不该改文档）
go test ./internal/protoconv/ -run "TestDropsAreVisible|TestNoteDrop" -count=1   # 丢弃计数落点
go test ./internal/protoconv/ -run "TestCapability|TestUnsupportedDirection" -count=1  # 方向能力表
go test ./internal/protoconv/ -run 'TestGemini|TestChatToGemini' -count=1             # gemini 请求/响应/流式（含三个目标）
go test ./internal/protoconv/ -run 'TestGeminiToMess|TestGeminiNewDropKeys' -count=1   # gemini→mess（三面 + 新键独占）
go test ./internal/protoconv/ -run 'TestChatToGemini|TestGeminiToChatResponse' -count=1   # chat→gemini（三面 + 23 值停因表 + 丢弃归因）
go test ./internal/protoconv/ -run 'TestRespToGemini' -count=1                          # resp→gemini（请求/非流式/流式 + 预算 fork + 23 值表）
go test ./internal/protoconv/ -run 'TestMessToGemini' -count=1                          # mess→gemini（同上 + 块顺序 + thinking 不回放）
go test ./internal/protoconv/ -run 'TestToolPair' -count=1                               # 工具结果配对：索引语义 / 溢出 spill / 引用抽取 3 形状 × 3 面 / legacy 三面 / 孤儿丢弃计数 / 分配不高于 BASE
go test ./internal/protoconv/ -run '^$' -bench 'BenchmarkToolPairDeclScale' -benchmem -count=3   # B 裁 I2 验收：k=8/50/100/200 耗时 ≤ BASE（同一夹具在 5604d131 上跑同一条命令）
go test ./internal/protoconv/ -run 'TestFinishOnce' -count=1                             # 终态幂等门 + 12 方向产/不产真值表
go test ./internal/protoconv/ -run 'TestRespSource' -count=1                            # RESP 源终态判据表 + incomplete 收尾（chat/mess 两客户端，各恰好一次）
go test ./internal/protoconv/ -run 'TestGemini(Finish|Stop)To|TestGeminiFinishTablesZeroAlloc|TestGeminiFinishFacesBaseParity' -count=1  # 唯一一张 23 值表 + 三投影（A5 BASE 对照）+ 0 alloc
go test ./internal/protoconv/ -run 'TestGeminiToolDecl|TestGeminiReqBuilderJSONValid' -count=1  # 发射器整体 JSON 合法性（三源带 description 的工具 + 每个手写片段）
go test ./internal/protoconv/ -run '^$' -bench 'GeminiToChatRequest|GeminiChatFinish' -benchmem  # 请求侧 + 终止帧分配面
```
